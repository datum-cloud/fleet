package redfishwork

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/guestinstall"
	"go.datum.net/fleet/internal/hostnetwork"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"go.datum.net/fleet/internal/site"
)

type runtimeFixtureV2 struct {
	delivery   RuntimeInstallerDeliveryV2
	adapter    RuntimeAdapterV2
	assignment site.Assignment
	boot       Boot
	receipt    []byte
	root       string
	receipts   string
}

func installerFixtureV2(t *testing.T) runtimeFixtureV2 {
	t.Helper()
	raw, err := os.ReadFile("../../runtimeproofv2/testdata/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var config v2.Config
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	identity := func(name string) hostnetwork.Identity {
		return hostnetwork.Identity{Authority: "https://provider.example", Project: "provider", Namespace: "provider", Name: name, UID: name + "-uid", Revision: "1"}
	}
	device, network, claim, allocation := identity("device"), identity("network"), identity("claim"), identity("allocation")
	input := hostnetwork.Input{
		Device: device, Site: "site", BootInterface: "port0", AllocationBootInterface: "port0",
		Ports:            []hostnetwork.Port{{Name: "port0", PermanentMAC: config.BootPermanentMAC}},
		Network:          hostnetwork.DeviceNetwork{SchemaVersion: "v1", PhysicalLinks: []hostnetwork.PhysicalLink{{Name: "uplink0", InventoryInterface: "port0", MTU: 1500}}, Bindings: []hostnetwork.Binding{{Name: "public", Scope: "ProviderHost", Link: hostnetwork.LinkRef{Kind: "Physical", Name: "uplink0"}, Network: &hostnetwork.BindingNetwork{PhysicalNetworkRef: hostnetwork.Ref{Name: network.Name}, IPv4: &hostnetwork.AddressPolicy{Mode: "Static"}}}}},
		Networks:         []hostnetwork.PhysicalNetwork{{Identity: network, SiteRef: hostnetwork.Ref{Name: "site"}, IPv4: &hostnetwork.Family{Subnet: "192.0.2.0/24", Gateway: "192.0.2.1", IPAM: hostnetwork.IPAM{ClassName: "public"}}}},
		ExpectedNetworks: []hostnetwork.Identity{network},
		Assignments:      []hostnetwork.Assignment{{Binding: "public", Family: "IPv4", Claim: claim, Allocation: allocation, BoundAllocationUID: allocation.UID, Phase: "Bound", Ready: true, Address: "192.0.2.10", NetworkUID: network.UID, ClassName: "public", OwnerUID: device.UID, GrantRef: "protected-grant"}},
	}
	input.Network.Bindings[0].Network.IPv6 = &hostnetwork.IPv6Policy{Mode: "Enabled", RouterAdvertisements: "Ignore", LinkLocal: "Enabled", Addresses: []hostnetwork.AddressPolicy{{Mode: "Static"}}}
	input.Networks[0].IPv6 = &hostnetwork.Family{Subnet: "2001:db8::/64", Gateway: "2001:db8::1", IPAM: hostnetwork.IPAM{ClassName: "public6"}}
	allocation6 := identity("allocation6")
	input.Assignments = append(input.Assignments, hostnetwork.Assignment{Binding: "public", Family: "IPv6", Claim: identity("claim6"), Allocation: allocation6, BoundAllocationUID: allocation6.UID, Phase: "Bound", Ready: true, Address: "2001:db8::10", NetworkUID: network.UID, ClassName: "public6", OwnerUID: device.UID, GrantRef: "protected-grant"})
	rootfs := []byte("synthetic v2 rootfs bytes")
	config.ImageDigest = v2.Hash(rootfs)
	config, err = v2.CompileConfig(input, config)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = config.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	networkRaw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	spec := ops.DeviceInstallationSpec{BootInterface: "port0", TargetDisks: []string{"disk0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}, BootNetwork: &ops.BootNetworkInput{}, Image: ops.ImageInput{Name: "go-live-boot", Digest: v2.Hash([]byte("boot payload"))}, RuntimeV2: &ops.RuntimeInstallationV2Input{ConfigDigest: v2.Hash(raw), Config: string(raw), NetworkInput: string(networkRaw), ProofAddress: "192.0.2.10"}}
	inputs, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := custody.SpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	assignment := site.Assignment{Device: "provider/device", Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-v2"}, Fence: 1, AdmittedAt: now.Add(-time.Minute), Deadline: now.Add(time.Minute), Inputs: inputs, InputDigest: digest, Snapshot: ops.DeviceSnapshot{BootMACAddress: config.BootPermanentMAC, BMCEndpoint: "https://bmc.invalid", SystemUUID: "synthetic-system", BMCPublicKeySHA256: "synthetic-pin"}}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := site.OpenStore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Raise(assignment.Device, assignment.Fence); err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(t.TempDir(), "receipts")
	receipts, err := v2.NewFileStore(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	current := func(context.Context, site.Assignment) error { return nil }
	adapter := RuntimeAdapterV2{Store: store, Receipts: receipts, Current: current}
	if err := adapter.Retain(context.Background(), assignment); err != nil {
		t.Fatal(err)
	}
	boot := Boot{Purpose: BootPurposeRuntimeInstallerV2, Operation: assignment.Key(), Fence: assignment.Fence, MAC: config.BootPermanentMAC, Token: strings.Repeat("a", 64), Expires: assignment.Deadline, Phase: "installer", Mode: "install"}
	if err := store.PutRecord(assignment.Device, assignment.Fence, bootRecords, assignment.Key(), boot); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rootfs.tar.gz")
	if err := os.WriteFile(path, rootfs, 0600); err != nil {
		t.Fatal(err)
	}
	receipt, err := json.Marshal(v2.Receipt{Schema: "fleet-installer-receipt/v3", InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: spec.RuntimeV2.ConfigDigest, HostPublicKey: config.ManagementPublicKeys[0], RootUUID: "12345678-1234-1234-1234-123456789abc", Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware, Installation: v2.InstallationFlushedUnmounted, NextPowerAction: "Off"})
	if err != nil {
		t.Fatal(err)
	}
	return runtimeFixtureV2{delivery: RuntimeInstallerDeliveryV2{Store: store, Current: current, RootFS: path, Origin: "https://installer.invalid"}, adapter: adapter, assignment: assignment, boot: boot, receipt: receipt, root: root, receipts: receiptPath}
}

func (fixture runtimeFixtureV2) request(method, path string, body []byte) *http.Request {
	request := httptest.NewRequest(method, fixture.delivery.Origin+path, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+fixture.boot.Token)
	return request
}

func TestRuntimeV2DeliveryRequiresCurrentRetainedPurpose(t *testing.T) {
	for _, resource := range []string{"config", "rootfs"} {
		for _, scenario := range []string{"accepted", "no TLS", "wrong token", "duplicate bearer", "empty query", "query", "v1 purpose", "v2 purpose", "legacy purpose", "closed", "expired boot", "expired assignment", "wrong mode", "wrong phase", "new fence", "no current", "revoked", "revoked after hash", "image drift", "missing admission", "assignment digest drift", "MAC mismatch"} {
			t.Run(resource+"/"+scenario, func(t *testing.T) {
				fixture := installerFixtureV2(t)
				request := fixture.request(http.MethodGet, "/runtime-install-v3/"+Key(runtimeOperationUIDV2(fixture.assignment))+"/"+resource, nil)
				switch scenario {
				case "no TLS":
					request.TLS = nil
				case "wrong token":
					request.Header.Set("Authorization", "Bearer "+strings.Repeat("b", 64))
				case "duplicate bearer":
					request.Header.Add("Authorization", "Bearer "+fixture.boot.Token)
				case "empty query":
					request.URL.ForceQuery = true
				case "query":
					request.URL.RawQuery = "token=x"
				case "v1 purpose":
					fixture.boot.Purpose = BootPurposeRuntimeInstaller
				case "v2 purpose":
					fixture.boot.Purpose = "protected-runtime-installer-v2"
				case "legacy purpose":
					fixture.boot.Purpose = ""
				case "closed":
					fixture.boot.Closed = true
				case "expired boot":
					fixture.boot.Expires = time.Now().Add(-time.Minute)
				case "expired assignment":
					fixture.assignment.Deadline = time.Now().Add(-time.Second)
				case "wrong mode":
					fixture.boot.Mode = "wipe"
				case "wrong phase":
					fixture.boot.Phase = "disk"
				case "new fence":
					if err := fixture.delivery.Store.Raise(fixture.assignment.Device, 2); err != nil {
						t.Fatal(err)
					}
				case "no current":
					fixture.delivery.Current = nil
				case "revoked":
					fixture.delivery.Current = func(context.Context, site.Assignment) error { return errors.New("revoked") }
				case "revoked after hash":
					calls := 0
					fixture.delivery.Current = func(context.Context, site.Assignment) error {
						calls++
						if calls > 1 {
							return errors.New("revoked")
						}
						return nil
					}
				case "image drift":
					if err := os.WriteFile(fixture.delivery.RootFS, []byte("changed"), 0600); err != nil {
						t.Fatal(err)
					}
				case "assignment digest drift":
					fixture.assignment.InputDigest = strings.Repeat("b", 64)
				case "MAC mismatch":
					fixture.boot.MAC = "02:00:00:00:00:99"
				}
				if scenario != "new fence" {
					if err := fixture.delivery.Store.PutRecord(fixture.assignment.Device, fixture.assignment.Fence, bootRecords, fixture.boot.Operation, fixture.boot); err != nil {
						t.Fatal(err)
					}
					if err := fixture.delivery.Store.PutRecord(fixture.assignment.Device, fixture.assignment.Fence, runtimeAdmissionsV2, fixture.assignment.Key(), fixture.assignment); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "missing admission" {
					if err := fixture.delivery.Store.DeleteRecord(fixture.assignment.Device, runtimeAdmissionsV2, fixture.assignment.Key()); err != nil {
						t.Fatal(err)
					}
				}
				response := httptest.NewRecorder()
				fixture.delivery.Handler().ServeHTTP(response, request)
				want := http.StatusForbidden
				if scenario == "accepted" || (scenario == "image drift" && resource == "config") {
					want = http.StatusOK
				}
				if response.Code != want {
					t.Fatalf("status=%d want=%d: %s", response.Code, want, response.Body.String())
				}
				if strings.Contains(response.Body.String(), fixture.boot.Token) {
					t.Fatal("capability disclosed")
				}
				if response.Code == http.StatusOK && resource == "config" {
					var document guestinstall.Document
					if err := guestinstall.Decode(response.Body.Bytes(), &document); err != nil {
						t.Fatal(err)
					}
					bootstrap := guestinstall.Bootstrap{Origin: fixture.delivery.Origin, OperationKey: Key(runtimeOperationUIDV2(fixture.assignment)), Token: fixture.boot.Token, CAFile: "/synthetic-ca.pem"}
					if _, err := document.Validate(bootstrap); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestRuntimeV2EnrollmentDurableRetryAndFence(t *testing.T) {
	fixture := installerFixtureV2(t)
	path := "/runtime-enroll-v3/" + Key(runtimeOperationUIDV2(fixture.assignment))
	for attempt := 0; attempt < 2; attempt++ {
		response := httptest.NewRecorder()
		RuntimeEnrollmentHandlerV2(fixture.delivery.Store, fixture.adapter.Receipts, fixture.delivery.Current).ServeHTTP(response, fixture.request(http.MethodPost, path, fixture.receipt))
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d: %s", response.Code, response.Body.String())
		}
		var ack v2.Ack
		if err := json.Unmarshal(response.Body.Bytes(), &ack); err != nil || !ack.Durable || ack.ReceiptSHA256 != v2.Hash(fixture.receipt) {
			t.Fatalf("invalid ack: %v", err)
		}
		if err := fixture.adapter.Installed(context.Background(), fixture.assignment); err != nil {
			t.Fatal(err)
		}
		store, err := site.OpenStore(fixture.root, nil)
		if err != nil {
			t.Fatal(err)
		}
		receipts, err := v2.NewFileStore(fixture.receipts)
		if err != nil {
			t.Fatal(err)
		}
		fixture.delivery.Store, fixture.adapter.Store, fixture.adapter.Receipts = store, store, receipts
	}
	if err := fixture.delivery.Store.Raise(fixture.assignment.Device, fixture.assignment.Fence+1); err != nil {
		t.Fatal(err)
	}
	if err := fixture.adapter.Installed(context.Background(), fixture.assignment); err == nil {
		t.Fatal("stale receipt accepted")
	}
	response := httptest.NewRecorder()
	RuntimeEnrollmentHandlerV2(fixture.delivery.Store, fixture.adapter.Receipts, fixture.delivery.Current).ServeHTTP(response, fixture.request(http.MethodPost, path, fixture.receipt))
	if response.Code == http.StatusOK {
		t.Fatal("stale retry acknowledged")
	}
}

func TestRuntimeV2EnrollmentRechecksAuthorityBeforeCommit(t *testing.T) {
	for _, scenario := range []string{"revoked", "closed", "new fence", "revoked inside commit guard"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := installerFixtureV2(t)
			calls := 0
			current := func(context.Context, site.Assignment) error {
				calls++
				if scenario == "revoked inside commit guard" && calls == 3 {
					return errors.New("revoked inside commit guard")
				}
				if calls == 2 {
					switch scenario {
					case "revoked":
						return errors.New("revoked")
					case "closed":
						fixture.boot.Closed = true
						return fixture.delivery.Store.PutRecord(fixture.assignment.Device, fixture.assignment.Fence, bootRecords, fixture.boot.Operation, fixture.boot)
					case "new fence":
						return fixture.delivery.Store.Raise(fixture.assignment.Device, fixture.assignment.Fence+1)
					}
				}
				return nil
			}
			response := httptest.NewRecorder()
			RuntimeEnrollmentHandlerV2(fixture.delivery.Store, fixture.adapter.Receipts, current).ServeHTTP(response, fixture.request(http.MethodPost, "/runtime-enroll-v3/"+Key(runtimeOperationUIDV2(fixture.assignment)), fixture.receipt))
			if response.Code == http.StatusOK {
				t.Fatal("revoked commit acknowledged")
			}
			if _, err := fixture.adapter.Receipts.Load(context.Background(), runtimeOperationUIDV2(fixture.assignment)); !os.IsNotExist(err) {
				t.Fatalf("receipt persisted: %v", err)
			}
		})
	}
}

func TestRuntimeV2EnrollmentRevokedWhileFenceLocked(t *testing.T) {
	fixture := installerFixtureV2(t)
	locked := make(chan struct{})
	release := make(chan struct{})
	lockDone := make(chan error, 1)
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)
	go func() {
		lockDone <- fixture.delivery.Store.WithFence(fixture.assignment.Device, fixture.assignment.Fence, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("could not acquire device fence lock")
	}
	beforeCommit := make(chan struct{})
	var calls atomic.Int32
	var revoked atomic.Bool
	current := func(context.Context, site.Assignment) error {
		call := calls.Add(1)
		if call == 2 {
			close(beforeCommit)
			return nil
		}
		if revoked.Load() {
			return errors.New("operation cancelled while fence locked")
		}
		return nil
	}
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		RuntimeEnrollmentHandlerV2(fixture.delivery.Store, fixture.adapter.Receipts, current).ServeHTTP(response, fixture.request(http.MethodPost, "/runtime-enroll-v3/"+Key(runtimeOperationUIDV2(fixture.assignment)), fixture.receipt))
	}()
	select {
	case <-beforeCommit:
	case <-time.After(5 * time.Second):
		t.Fatal("enrollment did not reach commit guard")
	}
	revoked.Store(true)
	unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("enrollment did not finish after releasing fence lock")
	}
	if err := <-lockDone; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 || response.Code != http.StatusServiceUnavailable {
		t.Fatalf("calls=%d status=%d: %s", calls.Load(), response.Code, response.Body.String())
	}
	if _, err := fixture.adapter.Receipts.Load(context.Background(), runtimeOperationUIDV2(fixture.assignment)); !os.IsNotExist(err) {
		t.Fatalf("revoked receipt persisted: %v", err)
	}
}

func TestRuntimeV2CannotUseLegacyBootOrRuntimeRoutes(t *testing.T) {
	fixture := installerFixtureV2(t)
	server := BootServer{Store: fixture.delivery.Store, Origin: "http://public.invalid"}
	if _, open := server.open(Key(fixture.boot.Operation), fixture.boot.Token); open {
		t.Fatal("v2 capability accepted by public boot server")
	}
	response := httptest.NewRecorder()
	RuntimeInstallerDelivery{Store: fixture.delivery.Store, Current: fixture.delivery.Current, RootFS: fixture.delivery.RootFS, Origin: fixture.delivery.Origin}.Handler().ServeHTTP(response, fixture.request(http.MethodGet, "/runtime-install/"+Key(fixture.boot.Operation)+"/config", nil))
	if response.Code != http.StatusForbidden {
		t.Fatal("v2 interpreted as v1")
	}
	fixture.boot.Purpose = ""
	if err := fixture.delivery.Store.PutRecord(fixture.assignment.Device, fixture.assignment.Fence, bootRecords, fixture.boot.Operation, fixture.boot); err != nil {
		t.Fatal(err)
	}
	if _, open := server.open(Key(fixture.boot.Operation), fixture.boot.Token); open {
		t.Fatal("v2 retained admission downgraded to legacy boot")
	}
}

func TestRuntimeV2RetentionCannotRewriteOrTrustMissingAuthority(t *testing.T) {
	fixture := installerFixtureV2(t)
	if err := fixture.adapter.Retain(context.Background(), fixture.assignment); err != nil {
		t.Fatal(err)
	}
	changed := fixture.assignment
	changed.Deadline = changed.Deadline.Add(time.Minute)
	if err := fixture.adapter.Retain(context.Background(), changed); err == nil {
		t.Fatal("immutable admission overwritten")
	}
	fixture.adapter.Current = nil
	if err := fixture.adapter.Retain(context.Background(), fixture.assignment); err == nil {
		t.Fatal("retention without authority")
	}
}

func TestRuntimeV2OperationIdentityIsDeviceScoped(t *testing.T) {
	fixture := installerFixtureV2(t)
	other := fixture.assignment
	other.Device = "other-provider/device"
	if runtimeOperationUIDV2(fixture.assignment) == runtimeOperationUIDV2(other) {
		t.Fatal("cross-project receipt identity collision")
	}
	response := httptest.NewRecorder()
	fixture.delivery.Handler().ServeHTTP(response, fixture.request(http.MethodGet, "/runtime-install-v3/"+Key(runtimeOperationUIDV2(other))+"/config", nil))
	if response.Code != http.StatusForbidden {
		t.Fatal("cross-device capability accepted")
	}
}

func TestRuntimeV2DoesNotFallThroughLegacyExecutor(t *testing.T) {
	fixture := installerFixtureV2(t)
	work := &site.Work{Assignment: fixture.assignment, Connection: &site.RedfishConnection{}}
	for _, fixtureEnabled := range []bool{false, true} {
		config := Config{fixtureRuntimeTransport: fixtureEnabled}
		if refusal := (Installation{config}).Check(context.Background(), work); refusal == nil {
			t.Fatal("unsupported v2 transport passed preflight")
		}
		if _, err := (Installation{config}).Run(context.Background(), work); !errors.Is(err, ErrRuntimeInstallerTransportUnavailable) {
			t.Fatalf("unsupported v2 run: %v", err)
		}
		if _, err := config.run(context.Background(), work, installPhases); !errors.Is(err, ErrRuntimeInstallerTransportUnavailable) {
			t.Fatalf("unsupported v2 phase run: %v", err)
		}
	}
	journal, err := fixture.delivery.Store.Journal(fixture.assignment.Device)
	if err != nil || len(journal) != 0 {
		t.Fatalf("unsupported v2 journaled effects: %v %v", journal, err)
	}
}
