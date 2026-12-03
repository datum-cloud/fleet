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

func enrollmentFixture(t *testing.T) (*site.Store, *runtimeproof.FileStore, site.Assignment, Boot, []byte) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := site.OpenStore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := runtimeproof.NewFileStore(filepath.Join(t.TempDir(), "receipts"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	spec := ops.DeviceInstallationSpec{BootInterface: "primary", Image: ops.ImageInput{Digest: runtimeproof.Hash([]byte("image"))}, RuntimeNetwork: &ops.RuntimeNetworkInput{Interface: "primary", InstallationIncarnation: "installation-example", ConfigDigest: runtimeproof.Hash([]byte("config")), Disk: "/dev/disk/by-id/example", Firmware: "uefi"}}
	inputs, _ := json.Marshal(spec)
	assignment := site.Assignment{Device: "provider/device", Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-example"}, Fence: 1, AdmittedAt: now.Add(-time.Minute), Deadline: now.Add(time.Minute), Inputs: inputs, Snapshot: ops.DeviceSnapshot{BootMACAddress: "02:00:00:00:00:01"}}
	if err := store.Raise(assignment.Device, assignment.Fence); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRecord(assignment.Device, assignment.Fence, "runtime-admissions", assignment.Key(), assignment); err != nil {
		t.Fatal(err)
	}
	boot := Boot{Purpose: BootPurposeRuntimeInstaller, Operation: assignment.Key(), Fence: 1, MAC: assignment.Snapshot.BootMACAddress, Token: strings.Repeat("a", 64), Expires: now.Add(time.Minute), Phase: "installer", Mode: "install"}
	if err := store.PutRecord(assignment.Device, 1, bootRecords, assignment.Key(), boot); err != nil {
		t.Fatal(err)
	}
	expected, err := RuntimeExpected(assignment)
	if err != nil {
		t.Fatal(err)
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	receipt := runtimeproof.Receipt{Schema: "fleet-installer-receipt/v1", InstallationIncarnation: expected.InstallationIncarnation, ImageDigest: expected.ImageDigest, ConfigDigest: expected.ConfigDigest, Disk: expected.Disk, NICMAC: expected.NICMAC, Firmware: expected.Firmware, HostPublicKey: string(ssh.MarshalAuthorizedKey(signer.PublicKey())), RootUUID: "12345678-1234-1234-1234-123456789abc", Readback: "verified", NextPowerAction: "Off"}
	raw, _ := json.Marshal(receipt)
	return store, receipts, assignment, boot, raw
}

func TestRuntimeEnrollmentBindsOpenBootAndImmutableWork(t *testing.T) {
	for _, scenario := range []string{"accepted", "wrong token", "no bearer", "no TLS", "closed", "expired", "new fence", "live authority unavailable", "receipt identity", "wrong phase", "no live authority", "legacy purpose", "unknown purpose"} {
		t.Run(scenario, func(t *testing.T) {
			store, receipts, assignment, boot, raw := enrollmentFixture(t)
			current := func(context.Context, site.Assignment) error { return nil }
			request := httptest.NewRequest(http.MethodPost, "https://example.invalid/runtime-enroll/"+Key(boot.Operation), bytes.NewReader(raw))
			request.TLS = &tls.ConnectionState{}
			request.Header.Set("Authorization", "Bearer "+boot.Token)
			switch scenario {
			case "legacy purpose":
				boot.Purpose = ""
			case "unknown purpose":
				boot.Purpose = "future-transport"
			case "wrong token":
				request.Header.Set("Authorization", "Bearer wrong")
			case "no bearer":
				request.Header.Set("Authorization", boot.Token)
			case "no TLS":
				request.TLS = nil
			case "closed":
				boot.Closed = true
			case "expired":
				boot.Expires = time.Now().Add(-time.Second)
			case "new fence":
				if err := store.Raise(assignment.Device, 2); err != nil {
					t.Fatal(err)
				}
			case "live authority unavailable":
				current = func(context.Context, site.Assignment) error { return errors.New("API unavailable") }
			case "no live authority":
				current = nil
			case "receipt identity":
				request = httptest.NewRequest(http.MethodPost, request.URL.String(), strings.NewReader(strings.ReplaceAll(string(raw), "installation-example", "other")))
				request.TLS = &tls.ConnectionState{}
				request.Header.Set("Authorization", "Bearer "+boot.Token)
			case "wrong phase":
				boot.Phase = "disk"
			}
			if scenario != "new fence" {
				if err := store.PutRecord(assignment.Device, 1, bootRecords, assignment.Key(), boot); err != nil {
					t.Fatal(err)
				}
			}
			response := httptest.NewRecorder()
			RuntimeEnrollmentHandler(store, receipts, current).ServeHTTP(response, request)
			accepted, err := receipts.Load(context.Background(), assignment.Key())
			if scenario == "accepted" {
				if response.Code != http.StatusOK || err != nil || !bytes.Equal(accepted.RawReceipt, raw) {
					t.Fatalf("not durably accepted: %d %v", response.Code, err)
				}
			} else if response.Code == http.StatusOK || err == nil {
				t.Fatalf("unsafe acceptance: %d %v", response.Code, err)
			}
		})
	}
}

func TestRuntimeAdapterRefusesMissingHardwareBeforeEffects(t *testing.T) {
	adapter := RuntimeAdapter{}
	if err := adapter.Prepare(context.Background(), &site.Work{}); err == nil {
		t.Fatal("prepared without hardware owner")
	}
	if _, err := adapter.Transition(context.Background(), &site.Work{}, ops.RuntimeNetworkInput{}); err == nil {
		t.Fatal("invented transition")
	}
	if _, err := adapter.ObserveTransition(context.Background(), &site.Work{}, ops.RuntimeNetworkInput{}); err == nil {
		t.Fatal("invented readback")
	}
	if err := adapter.VerifyRuntime(context.Background(), &site.Work{}, ops.RuntimeNetworkInput{}); err == nil {
		t.Fatal("verified without signer")
	}
}
