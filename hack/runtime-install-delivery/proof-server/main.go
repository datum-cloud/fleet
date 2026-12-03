package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/runtimeproof"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/redfishwork"
	"golang.org/x/crypto/ssh"
)

type captureWriter struct {
	http.ResponseWriter
	body bytes.Buffer
}

func (writer *captureWriter) Write(raw []byte) (int, error) {
	written, err := writer.ResponseWriter.Write(raw)
	writer.body.Write(raw[:written])
	return written, err
}

func writeJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0600)
}

func serve() error {
	directory := flag.String("directory", "", "new private disposable evidence directory")
	rootfs := flag.String("rootfs", "", "existing immutable rootfs tarball")
	port := flag.Int("port", 18443, "loopback TLS port exposed to QEMU user networking")
	flag.Parse()
	if !filepath.IsAbs(*directory) || !filepath.IsAbs(*rootfs) {
		return errors.New("absolute paths required")
	}
	if err := os.Mkdir(*directory, 0700); err != nil {
		return err
	}
	artifact, err := os.Open(*rootfs)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	_, err = io.Copy(hasher, artifact)
	artifact.Close()
	if err != nil {
		return err
	}
	imageDigest := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	verifier, err := ssh.NewPublicKey(public)
	if err != nil {
		return err
	}
	config := map[string]string{"installationIncarnation": "iso-proof-20261201", "imageDigest": imageDigest, "nicMAC": "52:54:00:12:34:56", "disk": "/dev/disk/by-id/virtio-fleet-proof-target", "firmware": "uefi", "verifierPublicKey": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(verifier)))}
	canonical, err := json.Marshal(config)
	if err != nil {
		return err
	}
	configDigest := runtimeproof.Hash(append(canonical, '\n'))
	now := time.Now()
	spec := ops.DeviceInstallationSpec{BootInterface: "primary", Image: ops.ImageInput{Digest: imageDigest}, RuntimeNetwork: &ops.RuntimeNetworkInput{Interface: "primary", InstallationIncarnation: config["installationIncarnation"], ConfigDigest: configDigest, Disk: config["disk"], Firmware: "uefi"}}
	inputs, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	assignment := site.Assignment{Device: "disposable/iso-proof", Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: "iso-proof"}, Fence: 1, AdmittedAt: now, Deadline: now.Add(time.Hour), Inputs: inputs, Snapshot: ops.DeviceSnapshot{BootMACAddress: config["nicMAC"]}}
	if err := os.Mkdir(filepath.Join(*directory, "site"), 0700); err != nil {
		return err
	}
	store, err := site.OpenStore(filepath.Join(*directory, "site"), nil)
	if err != nil {
		return err
	}
	if err := store.Raise(assignment.Device, 1); err != nil {
		return err
	}
	if err := store.PutRecord(assignment.Device, 1, "runtime-admissions", assignment.Key(), assignment); err != nil {
		return err
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return err
	}
	boot := redfishwork.Boot{Operation: assignment.Key(), Fence: 1, MAC: config["nicMAC"], Token: hex.EncodeToString(token), Expires: assignment.Deadline, Phase: "installer", Mode: "install", Purpose: redfishwork.BootPurposeRuntimeInstaller}
	if err := store.PutRecord(assignment.Device, 1, "boot", assignment.Key(), boot); err != nil {
		return err
	}
	receipts, err := runtimeproof.NewFileStore(filepath.Join(*directory, "receipts"))
	if err != nil {
		return err
	}
	current := func(ctx context.Context, observed site.Assignment) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if observed.Key() != assignment.Key() || observed.Fence != assignment.Fence || !time.Now().Before(assignment.Deadline) {
			return errors.New("synthetic admission no longer current")
		}
		return nil
	}
	origin := fmt.Sprintf("https://10.0.2.100:%d", *port)
	certificateTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "disposable-fleet-proof"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IPAddresses: []net.IP{net.ParseIP("10.0.2.100")}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	certificate, err := x509.CreateCertificate(rand.Reader, certificateTemplate, certificateTemplate, public, private)
	if err != nil {
		return err
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})
	if err := writeJSON(filepath.Join(*directory, "medium-source.json"), map[string]string{"origin": origin, "operationKey": redfishwork.Key(assignment.Key()), "token": boot.Token, "caPEM": string(ca)}); err != nil {
		return err
	}
	delivery := redfishwork.RuntimeInstallerDelivery{Store: store, Current: current, VerifierPublicKey: verifier, RootFS: *rootfs, Origin: origin}
	mux := http.NewServeMux()
	mux.Handle("/runtime-install/", delivery.Handler())
	enrollment := redfishwork.RuntimeEnrollmentHandler(store, receipts, current)
	mux.Handle("/runtime-enroll/", http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		captured := &captureWriter{ResponseWriter: writer}
		enrollment.ServeHTTP(captured, request)
		var ack runtimeproof.Ack
		if json.Unmarshal(captured.body.Bytes(), &ack) != nil || !ack.Durable {
			return
		}
		accepted, err := receipts.Load(request.Context(), assignment.Key())
		if err == nil {
			if err := writeJSON(filepath.Join(*directory, "ack.json"), ack); err != nil {
				fmt.Fprintln(os.Stderr, "ack evidence export failed")
			}
			if err := writeJSON(filepath.Join(*directory, "accepted.json"), accepted); err != nil {
				fmt.Fprintln(os.Stderr, "evidence export failed")
			}
		}
	}))
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{certificate}, PrivateKey: private}}}}
	if err := writeJSON(filepath.Join(*directory, "ready.json"), map[string]any{"origin": origin, "authority": "synthetic retained local admission; not worker/live control plane", "operationUID": assignment.Key(), "imageDigest": imageDigest}); err != nil {
		return err
	}
	return server.ServeTLS(listener, "", "")
}

func main() {
	if err := serve(); err != nil {
		fmt.Fprintln(os.Stderr, "disposable TLS proof server failed")
		os.Exit(1)
	}
}
