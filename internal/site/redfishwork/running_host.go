package redfishwork

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/crypto/ssh"
)

//go:embed running_host.py
var runningWorkload string

func workloadDigest() string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(runningWorkload))) }

// RunningHost is one enrolled host a site commissions over SSH.
//
// A member of a physical cell names the Device lifetime in UID and serves its
// callback at CallbackOrigin. A site the coordinator reaches directly leaves
// both empty and names SystemUUID: it accepts the Device whose admitted
// snapshot carries that system, and receives the callback through the SSH
// connection it already holds, on a loopback port of the host.
type RunningHost struct {
	Device, UID, SystemUUID                                                 string
	Endpoint, HostKey, CallbackOrigin, Listen, CertFile, TLSKeyFile, CAFile string
	Signer                                                                  func(context.Context) (ssh.Signer, error)
}

// admits reports whether the assignment is for the enrolled host.
func (host *RunningHost) admits(work *site.Work) bool {
	if host == nil || host.Device != work.Device {
		return false
	}
	extra := work.Snapshot.Extra
	if host.UID != "" {
		// A cell member serves its callback at a configured origin. Without
		// one it refuses, rather than fall back to the forwarded port.
		return host.CallbackOrigin != "" && extra[custody.PhysicalDeviceUIDKey] == host.UID
	}
	return host.SystemUUID != "" && host.CallbackOrigin == "" && extra[custody.PhysicalRouteKey] == "" && strings.EqualFold(work.Snapshot.SystemUUID, host.SystemUUID)
}

// callback opens the listener the workload reports to. It returns the origin
// the host posts to, the certificate served there and the PEM the host
// trusts for it.
func (host RunningHost) callback(client *ssh.Client, now time.Time) (net.Listener, string, tls.Certificate, []byte, error) {
	if host.CallbackOrigin != "" {
		cert, err := tls.LoadX509KeyPair(host.CertFile, host.TLSKeyFile)
		if err != nil {
			return nil, "", cert, nil, errors.New("invalid callback server identity")
		}
		ca, err := os.ReadFile(host.CAFile)
		if err != nil {
			return nil, "", cert, nil, errors.New("callback CA unavailable")
		}
		listener, err := net.Listen("tcp", host.Listen)
		if err != nil {
			return nil, "", cert, nil, errors.New("callback listener unavailable")
		}
		return listener, host.CallbackOrigin, cert, ca, nil
	}
	cert, ca, err := loopbackIdentity(now)
	if err != nil {
		return nil, "", cert, nil, errors.New("callback identity unavailable")
	}
	// The host's sshd listens on its own loopback and carries each
	// connection back over this session's transport. No address of this
	// site has to be reachable from the host.
	listener, err := client.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", cert, nil, errors.New("callback listener unavailable")
	}
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || address.Port == 0 {
		listener.Close()
		return nil, "", cert, nil, errors.New("callback listener unavailable")
	}
	return listener, "https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(address.Port)), cert, ca, nil
}

// loopbackIdentity is a fresh certificate for 127.0.0.1 that is its own
// trust anchor. It lives for one execution and never leaves this process.
// The host checks it against its own clock, so the validity is wide: the
// key, not the dates, is what limits it to one run.
func loopbackIdentity(now time.Time) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "fleet commissioning callback"},
		NotBefore: now.AddDate(0, -1, 0), NotAfter: now.AddDate(0, 1, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func (worker Commissioning) runningBurnIn(ctx context.Context, work *site.Work, spec ops.DeviceCommissioningSpec) (any, error) {
	journal, err := work.Store().Journal(work.Device)
	if err != nil {
		return nil, err
	}
	for _, entry := range journal {
		if entry.Operation == work.Key() {
			return nil, errors.New("running-host execution already journaled; do not resend")
		}
	}
	evidence, phase, mismatches, err := worker.preflight(ctx, work, spec)
	if err != nil {
		return nil, err
	}
	if len(mismatches) > 0 {
		evidence.Result = ops.CommissioningFailed
		evidence.FailedPhase = phase
		evidence.Mismatches = bound(mismatches)
		return fit(evidence), nil
	}
	before, err := conn(work).Observe(ctx)
	if err != nil {
		return nil, err
	}
	if before.State != "On" {
		return nil, errors.New("running-host commissioning requires a powered-on system")
	}
	var burn ops.BurnInEvidence
	if err := work.Step(ctx, site.Step{Name: "ssh-burnin", Send: func(ctx context.Context) error {
		var err error
		burn, err = worker.RunningHost.execute(ctx, work, spec.Plan.Content.BurnIn.Duration.Duration, worker.now)
		return err
	}}); err != nil {
		return nil, err
	}
	if burn.Result == "" {
		return nil, errors.New("running-host workload result unavailable; do not resend")
	}
	if err := work.Step(ctx, site.Step{Name: "redfish-off", Payload: "GracefulShutdown", Send: func(ctx context.Context) error { return worker.gracefulShutdown(ctx, work) }}); err != nil {
		return nil, err
	}
	final, err := conn(work).Observe(ctx)
	if err != nil || final.State != "Off" {
		return nil, errors.New("final Redfish Off not confirmed")
	}
	burn.RedfishOff = true
	evidence.BurnIn = &burn
	for _, name := range []string{"ssh-burnin", "redfish-off"} {
		at, ok := work.JournaledAt(name)
		if !ok {
			return nil, errors.New("running-host journal incomplete")
		}
		evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: name, CompletedAt: metaNow(at)})
	}
	after, err := conn(work).BMC.Hardware(ctx, conn(work).System)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(after.UUID, evidence.SystemUUID) || !strings.EqualFold(after.SerialNumber, evidence.SerialNumber) {
		return nil, errors.New("final hardware identity differs")
	}
	evidence.Result = ops.CommissioningPassed
	if !after.Healthy || burn.Result != ops.BurnInPassed {
		evidence.Result = ops.CommissioningFailed
		evidence.FailedPhase = ops.PhaseBurnIn
		evidence.Mismatches = []string{"workload failed or final hardware unhealthy"}
	}
	return fit(evidence), nil
}

func (worker Commissioning) gracefulShutdown(ctx context.Context, work *site.Work) error {
	bound := worker.PowerOffBound
	if bound <= 0 {
		bound = defaultPowerOffBound
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	connection := conn(work)
	power, err := connection.Observe(ctx)
	if err != nil || power.State == "Off" {
		return err
	}
	if power.State != "On" {
		return errors.New("unexpected power state before graceful shutdown")
	}
	err = connection.Reset(ctx, "GracefulShutdown")
	if errors.Is(err, redfish.ErrUnauthorized) || errors.Is(err, redfish.ErrUnsupported) {
		return err
	}
	poll, _, _, _ := worker.durations()
	for {
		power, err = connection.Observe(ctx)
		if err != nil || power.State == "Off" {
			return err
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}

func (host RunningHost) execute(ctx context.Context, work *site.Work, duration time.Duration, now func() time.Time) (ops.BurnInEvidence, error) {
	var evidence ops.BurnInEvidence
	if !host.admits(work) {
		return evidence, errors.New("SSH enrollment differs from admitted Device lifetime")
	}
	if host.CallbackOrigin != "" {
		origin, err := url.Parse(host.CallbackOrigin)
		if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.Path != "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" {
			return evidence, errors.New("invalid callback HTTPS origin")
		}
	}
	if host.Signer == nil {
		return evidence, errors.New("SSH identity unavailable")
	}
	signer, err := host.Signer(ctx)
	if err != nil {
		return evidence, errors.New("invalid SSH identity")
	}
	client, err := site.DialSSH(ctx, host.Endpoint, "root", host.HostKey, signer)
	if err != nil {
		return evidence, err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	session, err := client.NewSession()
	if err != nil {
		return evidence, errors.New("SSH session unavailable")
	}
	defer session.Close()
	listener, origin, cert, ca, err := host.callback(client, now())
	if err != nil {
		return evidence, err
	}
	defer listener.Close()
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return evidence, err
	}
	token := hex.EncodeToString(secret[:])
	assignment, err := work.Assignment.Digest()
	if err != nil {
		return evidence, err
	}
	path := "/commission/" + assignment
	type receipt struct {
		result ops.BurnInResult
		at     time.Time
	}
	receipts := make(chan receipt, 1)
	server := &http.Server{ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 8192, Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != "POST" || request.URL.RequestURI() != path || subtle.ConstantTimeCompare([]byte(request.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			writer.WriteHeader(403)
			return
		}
		body, err := io.ReadAll(io.LimitReader(request.Body, 7))
		result := ops.BurnInPassed
		if string(body) == "failed" {
			result = ops.BurnInFailed
		} else if string(body) != "passed" {
			err = errors.New("invalid verdict")
		}
		if err != nil {
			writer.WriteHeader(400)
			return
		}
		select {
		case receipts <- receipt{result, now()}:
			writer.WriteHeader(204)
		default:
			writer.WriteHeader(409)
		}
	})}
	defer server.Close()
	go server.Serve(tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}))
	input, _ := json.Marshal(map[string]any{"seconds": int(duration / time.Second), "ca": string(ca), "url": origin + path, "token": token, "uuid": work.Snapshot.SystemUUID})
	session.Stdin = strings.NewReader(string(input))
	start := now()
	command := "exec /usr/bin/python3 -I -c '" + strings.ReplaceAll(runningWorkload, "'", "'\\''") + "'"
	if err := session.Run(command); err != nil {
		return evidence, errors.New("running-host workload did not confirm completion")
	}
	select {
	case got := <-receipts:
		if got.result == ops.BurnInPassed && got.at.Sub(start) < duration {
			return evidence, errors.New("callback arrived before admitted duration")
		}
		return ops.BurnInEvidence{Method: ops.RunningHostSSH, WorkloadDigest: workloadDigest(), Result: got.result, StartedAt: metaNow(start), CompletedAt: metaNow(got.at)}, nil
	default:
		return evidence, errors.New("missing authenticated workload callback")
	}
}
