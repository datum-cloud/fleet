package redfishwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.datum.net/fleet/internal/runtimeproof"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/crypto/ssh"
)

type RuntimeInstallerDelivery struct {
	Store             *site.Store
	Current           func(context.Context, site.Assignment) error
	VerifierPublicKey ssh.PublicKey
	RootFS            string
	Origin            string
}

type RuntimeInstallerDocument struct {
	Schema        string                `json:"schema"`
	Expected      runtimeproof.Expected `json:"expected"`
	Config        json.RawMessage       `json:"config"`
	EnrollmentURL string                `json:"enrollmentURL"`
}

func RuntimeInstallerConfig(expected runtimeproof.Expected, verifier ssh.PublicKey) ([]byte, error) {
	if err := expected.Validate(); err != nil {
		return nil, err
	}
	if verifier == nil || verifier.Type() != ssh.KeyAlgoED25519 || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`).MatchString(expected.InstallationIncarnation) || !regexp.MustCompile(`^/dev/disk/by-id/[A-Za-z0-9_.:+-]+$`).MatchString(expected.Disk) {
		return nil, errors.New("installer requires supported identity and Ed25519 verifier")
	}
	mac, err := net.ParseMAC(expected.NICMAC)
	if err != nil || mac[0]&1 != 0 || expected.NICMAC == "00:00:00:00:00:00" {
		return nil, errors.New("installer requires a unicast NIC")
	}
	config := map[string]string{
		"installationIncarnation": expected.InstallationIncarnation,
		"imageDigest":             expected.ImageDigest,
		"nicMAC":                  expected.NICMAC,
		"verifierPublicKey":       strings.TrimSpace(string(ssh.MarshalAuthorizedKey(verifier))),
		"disk":                    expected.Disk,
		"firmware":                expected.Firmware,
	}
	canonical, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	canonical = append(canonical, '\n')
	if runtimeproof.Hash(canonical) != expected.ConfigDigest {
		return nil, errors.New("installer configuration differs from admitted digest")
	}
	return canonical, nil
}

func (delivery RuntimeInstallerDelivery) Handler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		deny := func() { http.Error(writer, "runtime installer denied", http.StatusForbidden) }
		origin, err := url.Parse(delivery.Origin)
		parts := strings.Split(request.URL.Path, "/")
		if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" || !filepath.IsAbs(delivery.RootFS) || request.Method != http.MethodGet || len(parts) != 4 || parts[1] != "runtime-install" || (parts[3] != "config" && parts[3] != "rootfs") {
			deny()
			return
		}
		expected, err := authorizeRuntimeBoot(request, delivery.Store, delivery.Current, parts[2])
		if err != nil {
			deny()
			return
		}
		config, err := RuntimeInstallerConfig(expected, delivery.VerifierPublicKey)
		if err != nil {
			deny()
			return
		}
		var artifact *os.File
		var size int64
		var document []byte
		if parts[3] == "rootfs" {
			if err := http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(5 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				deny()
				return
			}
			artifact, err = os.Open(delivery.RootFS)
			if err != nil {
				deny()
				return
			}
			defer artifact.Close()
			info, err := artifact.Stat()
			if err != nil || !info.Mode().IsRegular() {
				deny()
				return
			}
			hash := sha256.New()
			size, err = io.Copy(hash, artifact)
			if err != nil || size == 0 || "sha256:"+hex.EncodeToString(hash.Sum(nil)) != expected.ImageDigest {
				deny()
				return
			}
			if _, err := artifact.Seek(0, io.SeekStart); err != nil {
				deny()
				return
			}
		} else {
			document, err = json.Marshal(RuntimeInstallerDocument{Schema: "fleet-runtime-install/v1", Expected: expected, Config: config, EnrollmentURL: delivery.Origin + "/runtime-enroll/" + parts[2]})
			if err != nil {
				deny()
				return
			}
			size = int64(len(document))
		}
		latest, err := authorizeRuntimeBoot(request, delivery.Store, delivery.Current, parts[2])
		if err != nil || latest != expected || request.Context().Err() != nil {
			deny()
			return
		}
		writer.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		if artifact != nil {
			writer.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.Copy(writer, artifact)
		} else {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write(document)
		}
	})
}
