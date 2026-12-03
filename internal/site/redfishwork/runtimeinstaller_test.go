package redfishwork

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/runtimeproof"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/crypto/ssh"
)

func installerDeliveryFixture(t *testing.T) (RuntimeInstallerDelivery, site.Assignment, Boot, []byte) {
	t.Helper()
	store, _, assignment, boot, _ := enrollmentFixture(t)
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	config := []byte(`{"disk":"/dev/disk/by-id/example","firmware":"uefi","imageDigest":"` + runtimeproof.Hash([]byte("image")) + `","installationIncarnation":"installation-example","nicMAC":"02:00:00:00:00:01","verifierPublicKey":"` + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(verifier))) + `"}` + "\n")
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(assignment.Inputs, &spec); err != nil {
		t.Fatal(err)
	}
	spec.RuntimeNetwork.ConfigDigest = runtimeproof.Hash(config)
	assignment.Inputs, err = json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutRecord(assignment.Device, assignment.Fence, "runtime-admissions", assignment.Key(), assignment); err != nil {
		t.Fatal(err)
	}
	rootfs := filepath.Join(t.TempDir(), "rootfs.tar.gz")
	if err := os.WriteFile(rootfs, []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	return RuntimeInstallerDelivery{Store: store, Current: func(context.Context, site.Assignment) error { return nil }, VerifierPublicKey: verifier, RootFS: rootfs, Origin: "https://installer.example.invalid"}, assignment, boot, config
}

func TestRuntimeInstallerDeliveryAdmission(t *testing.T) {
	for _, resource := range []string{"config", "rootfs"} {
		for _, scenario := range []string{"accepted", "no TLS", "wrong token", "duplicate bearer", "closed", "expired", "new fence", "wrong phase", "wrong mode", "missing admission", "authority unavailable", "no authority", "config mismatch", "no verifier", "no origin", "http origin", "origin path", "relative artifact", "query", "post", "unknown resource"} {
			t.Run(resource+"/"+scenario, func(t *testing.T) {
				delivery, assignment, boot, config := installerDeliveryFixture(t)
				request := httptest.NewRequest(http.MethodGet, delivery.Origin+"/runtime-install/"+Key(boot.Operation)+"/"+resource, nil)
				request.TLS = &tls.ConnectionState{}
				request.Header.Set("Authorization", "Bearer "+boot.Token)
				switch scenario {
				case "no TLS":
					request.TLS = nil
				case "wrong token":
					request.Header.Set("Authorization", "Bearer "+strings.Repeat("b", 64))
				case "duplicate bearer":
					request.Header.Add("Authorization", "Bearer "+boot.Token)
				case "closed":
					boot.Closed = true
				case "expired":
					boot.Expires = time.Now().Add(-time.Second)
				case "new fence":
					if err := delivery.Store.Raise(assignment.Device, 2); err != nil {
						t.Fatal(err)
					}
				case "wrong phase":
					boot.Phase = "disk"
				case "wrong mode":
					boot.Mode = "wipe"
				case "missing admission":
					boot.Operation = "missing-operation"
					request.URL.Path = "/runtime-install/" + Key(boot.Operation) + "/" + resource
				case "authority unavailable":
					delivery.Current = func(context.Context, site.Assignment) error { return errors.New("unavailable") }
				case "no authority":
					delivery.Current = nil
				case "config mismatch":
					public, _, _ := ed25519.GenerateKey(rand.Reader)
					delivery.VerifierPublicKey, _ = ssh.NewPublicKey(public)
				case "no verifier":
					delivery.VerifierPublicKey = nil
				case "no origin":
					delivery.Origin = ""
				case "http origin":
					delivery.Origin = "http://installer.example.invalid"
				case "origin path":
					delivery.Origin += "/elsewhere"
				case "relative artifact":
					delivery.RootFS = "rootfs.tar.gz"
				case "query":
					request.URL.RawQuery = "token=ignored"
				case "post":
					request.Method = http.MethodPost
				case "unknown resource":
					request.URL.Path = strings.TrimSuffix(request.URL.Path, resource) + "seed.cpio"
				}
				if scenario != "new fence" {
					if err := delivery.Store.PutRecord(assignment.Device, assignment.Fence, bootRecords, boot.Operation, boot); err != nil {
						t.Fatal(err)
					}
				}
				response := httptest.NewRecorder()
				delivery.Handler().ServeHTTP(response, request)
				if response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), boot.Token) {
					t.Fatal("response cached or exposed boot token")
				}
				if scenario != "accepted" {
					if response.Code != http.StatusForbidden {
						t.Fatalf("unexpected admission: %d", response.Code)
					}
					return
				}
				if response.Code != http.StatusOK {
					t.Fatalf("valid request denied: %d", response.Code)
				}
				if resource == "rootfs" {
					if response.Body.String() != "image" {
						t.Fatal("incorrect artifact")
					}
					return
				}
				var document RuntimeInstallerDocument
				if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
					t.Fatal(err)
				}
				expected, _ := RuntimeExpected(assignment)
				if document.Schema != "fleet-runtime-install/v1" || document.Expected != expected || !bytes.Equal(append(document.Config, '\n'), config) || document.EnrollmentURL != delivery.Origin+"/runtime-enroll/"+Key(boot.Operation) {
					t.Fatal("document differs from immutable enrollment")
				}
			})
		}
	}
}

func TestRuntimeInstallerArtifactIntegrityAndRevalidation(t *testing.T) {
	for _, scenario := range []string{"wrong artifact", "missing artifact", "directory", "revocation", "purpose changed", "authority changed", "same open file"} {
		t.Run(scenario, func(t *testing.T) {
			delivery, assignment, boot, _ := installerDeliveryFixture(t)
			calls := 0
			delivery.Current = func(context.Context, site.Assignment) error {
				calls++
				if calls == 2 {
					switch scenario {
					case "purpose changed":
						boot.Purpose = ""
						return delivery.Store.PutRecord(assignment.Device, assignment.Fence, bootRecords, boot.Operation, boot)
					case "revocation":
						boot.Closed = true
						return delivery.Store.PutRecord(assignment.Device, assignment.Fence, bootRecords, boot.Operation, boot)
					case "authority changed":
						return errors.New("authority replaced")
					case "same open file":
						if err := os.Rename(delivery.RootFS, delivery.RootFS+".old"); err != nil {
							return err
						}
						return os.WriteFile(delivery.RootFS, []byte("replacement"), 0600)
					}
				}
				return nil
			}
			switch scenario {
			case "wrong artifact":
				if err := os.WriteFile(delivery.RootFS, []byte("wrong"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing artifact":
				delivery.RootFS += ".missing"
			case "directory":
				delivery.RootFS = filepath.Dir(delivery.RootFS)
			}
			request := httptest.NewRequest(http.MethodGet, delivery.Origin+"/runtime-install/"+Key(boot.Operation)+"/rootfs", nil)
			request.TLS = &tls.ConnectionState{}
			request.Header.Set("Authorization", "Bearer "+boot.Token)
			response := httptest.NewRecorder()
			delivery.Handler().ServeHTTP(response, request)
			if scenario == "same open file" {
				if response.Code != http.StatusOK || response.Body.String() != "image" || calls != 2 {
					t.Fatal("did not serve previously verified open artifact")
				}
			} else if response.Code != http.StatusForbidden || strings.Contains(response.Body.String(), "image") {
				t.Fatal("invalid or revoked artifact served")
			}
		})
	}
}
