package redfishwork

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/burnin"
)

const (
	uuid      = "00000000-0000-4000-8000-000000000001"
	device    = "default/server-example-001"
	mac       = "02:00:00:00:00:01"
	diskBytes = int64(64 << 30)
)

// lab simulates one server behind a TLS Redfish BMC. Powering it on with a
// one-time override runs that boot: a network boot is delivered and prints
// its receipt; a disk boot prints the disk receipt. Then it powers off.
type lab struct {
	mu               sync.Mutex
	t                *testing.T
	power            string
	enabled          string
	target           string
	ons              int
	onHook           func()
	ignoreOff        bool
	graceful         bool
	gracefulResponse int
	gracefulPosts    int
	offReads         int
	delayOff         bool
	offReadFailure   bool
	server           *httptest.Server
	console          string
	bootRoot         string
	store            *site.Store
	operation        string
	// bootstrap, given the receipt, is the extra line the installer prints
	// after it reads the seed back from the target disk.
	bootstrap func(receipt string) string
	// seeded records whether the network boot's script loaded the seed.
	seeded bool
	// unfetchedSeed leaves the seed out of the boot service's delivery log,
	// as when the installer never fetched it.
	unfetchedSeed bool
	// silent keeps the server running with no console receipt.
	silent bool
	// Commissioning: the serial and firmware the BMC reports, a component
	// to report unhealthy, the burn-in result, and every effectful request.
	serial    string
	bmcFW     string
	unhealthy string
	burnIn    string
	effects   int
	// noHealth omits Health from the memory module; both lists the drive
	// under Storage as well as SimpleStorage; receipts is how many burn-in
	// receipts one boot prints.
	noHealth bool
	both     bool
	receipts int
	// emptyStorage links a Storage collection that lists no drives, so the
	// drive is only under SimpleStorage; disabledDIMM adds a Disabled memory
	// module.
	emptyStorage bool
	disabledDIMM bool
	// burnTime is how long a burn-in boot takes on the store's clock, and
	// skew is how far that clock has moved ahead.
	burnTime time.Duration
	skew     time.Duration
	// pxeTime is how long firmware start and the network boot take before
	// the boot server delivers the image.
	pxeTime time.Duration
	// beforeReceipt runs just before the receipt is printed, and
	// afterReceipt once it is on the console, before the server powers off.
	beforeReceipt, afterReceipt func()
}

func newLab(t *testing.T) *lab {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	l := &lab{t: t, power: "Off", enabled: "Disabled", target: "None", console: filepath.Join(t.TempDir(), "console.log"), bootRoot: t.TempDir(), serial: "SERIAL-001", bmcFW: "1.0.0", burnIn: "passed", receipts: 1, burnTime: 2 * time.Minute}
	l.server = httptest.NewUnstartedServer(l)
	l.server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	l.server.StartTLS()
	t.Cleanup(l.server.Close)
	return l
}

func (l *lab) pin() string {
	certificate, _ := x509.ParseCertificate(l.server.TLS.Certificates[0].Certificate[0])
	sum := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func (l *lab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := "/redfish/v1/Systems/A"
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.graceful && r.URL.Path == path && r.Method == http.MethodGet {
		user, password, ok := r.BasicAuth()
		if !ok || user != "operator" || password != "synthetic-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if l.gracefulPosts != 0 {
			l.offReads++
			if l.delayOff && l.offReads >= 3 {
				l.power = "Off"
			}
		}
	}
	if l.offReadFailure && l.gracefulPosts != 0 && r.URL.Path == path && r.Method == http.MethodGet {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		l.effects++
	}
	switch {
	case r.Method == http.MethodPatch && r.URL.Path == path:
		var body struct{ Boot map[string]string }
		json.NewDecoder(r.Body).Decode(&body)
		l.enabled, l.target = body.Boot["BootSourceOverrideEnabled"], body.Boot["BootSourceOverrideTarget"]
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPost && r.URL.Path == path+"/Actions/ComputerSystem.Reset":
		var body struct{ ResetType string }
		json.NewDecoder(r.Body).Decode(&body)
		switch body.ResetType {
		case "GracefulShutdown":
			l.gracefulPosts++
			if !l.ignoreOff {
				l.power = "Off"
			}
			if l.gracefulResponse != 0 {
				w.WriteHeader(l.gracefulResponse)
				return
			}
		case "ForceOff":
			if !l.ignoreOff {
				l.power = "Off"
			}
		case "On":
			l.ons++
			l.power = "On"
			target := l.target
			l.enabled, l.target = "Disabled", "None"
			go l.boot(target)
			if l.onHook != nil {
				go l.onHook()
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	resetTypes := []string{"On", "ForceOff"}
	if l.graceful {
		resetTypes = []string{"GracefulShutdown"}
	}
	docs := map[string]any{
		"/redfish/v1":                                     map[string]any{"@odata.id": "/redfish/v1", "Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}, "UpdateService": map[string]string{"@odata.id": "/redfish/v1/UpdateService"}},
		"/redfish/v1/UpdateService":                       map[string]any{"FirmwareInventory": map[string]string{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory"}},
		"/redfish/v1/UpdateService/FirmwareInventory":     map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/BMC"}}},
		"/redfish/v1/UpdateService/FirmwareInventory/BMC": map[string]any{"Id": "BMC", "Name": "BMC firmware", "Version": l.bmcFW},
		path + "/Processors":                              map[string]any{"Members": []any{map[string]string{"@odata.id": path + "/Processors/CPU0"}}},
		path + "/Processors/CPU0":                         map[string]any{"Id": "CPU0", "Model": "Example CPU", "ProcessorArchitecture": "x86", "InstructionSet": "x86-64", "TotalCores": 2, "Status": l.health("CPU0")},
		path + "/Memory":                                  map[string]any{"Members": l.dimms(path)},
		path + "/Memory/DIMM0":                            map[string]any{"Id": "DIMM0", "CapacityMiB": 2048, "Status": l.health("DIMM0")},
		path + "/Memory/DIMM1":                            map[string]any{"Id": "DIMM1", "CapacityMiB": 2048, "Status": map[string]string{"State": "Disabled", "Health": "OK"}},
		path + "/Storage":                                 map[string]any{"Members": []any{map[string]string{"@odata.id": path + "/Storage/1"}}},
		path + "/Storage/1":                               map[string]any{"Drives": l.drives()},
		"/redfish/v1/Chassis/1/Drives/0":                  map[string]any{"Name": "disk-0", "CapacityBytes": diskBytes, "MediaType": "SSD", "Protocol": "NVMe", "Status": l.health("disk-0")},
		path + "/SimpleStorage":                           map[string]any{"Members": []any{map[string]string{"@odata.id": path + "/SimpleStorage/S0"}}},
		path + "/SimpleStorage/S0":                        map[string]any{"Id": "S0", "Devices": []any{map[string]any{"Name": "disk-0", "CapacityBytes": diskBytes, "Status": l.health("disk-0")}}},
		path + "/EthernetInterfaces":                      map[string]any{"Members": []any{map[string]string{"@odata.id": path + "/EthernetInterfaces/NIC0"}}},
		path + "/EthernetInterfaces/NIC0":                 map[string]any{"Id": "NIC0", "MACAddress": mac, "SpeedMbps": 1000},
		"/redfish/v1/Systems":                             map[string]any{"Members": []any{map[string]string{"@odata.id": path}}},
		path: map[string]any{"@odata.id": path, "Id": "A", "UUID": uuid, "PowerState": l.power, "SerialNumber": l.serial, "Status": l.health("System"),
			"Processors": map[string]string{"@odata.id": path + "/Processors"}, "Memory": map[string]string{"@odata.id": path + "/Memory"},
			"SimpleStorage": map[string]string{"@odata.id": path + "/SimpleStorage"}, "EthernetInterfaces": map[string]string{"@odata.id": path + "/EthernetInterfaces"},
			"Storage": l.storageLink(path),
			"Boot":    map[string]any{"BootSourceOverrideEnabled": l.enabled, "BootSourceOverrideTarget": l.target, "BootSourceOverrideMode": "Legacy", "BootSourceOverrideTarget@Redfish.AllowableValues": []string{"Pxe", "Hdd"}, "BootSourceOverrideEnabled@Redfish.AllowableValues": []string{"Once", "Disabled"}},
			"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{"target": path + "/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": resetTypes}}},
	}
	doc, ok := docs[strings.TrimSuffix(r.URL.Path, "/")]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(doc)
}

// awaitSighting waits until the worker has stored a sighting of the console
// without the receipt at or after moved. A worker stores its first sighting
// at once and then at least every burnin.PersistEvery of store time, so a
// shorter move waits only for the first one. A move of exactly PersistEvery
// is stored because real time also passes between the polls.
func (l *lab) awaitSighting(moved time.Time) {
	short := l.burnTime < burnin.PersistEvery
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var record burnin.Record
		if _, err := l.store.GetRecord(device, burnin.Records, l.operation, &record); err != nil {
			l.t.Error(err)
			return
		}
		if short && !record.AbsentAt.IsZero() || !record.AbsentAt.Before(moved) {
			return
		}
		if time.Now().After(deadline) {
			l.t.Error("the worker never polled the console on the moved clock")
			return
		}
	}
}

// boot runs the armed boot, as the server and the boot server would.
func (l *lab) boot(target string) {
	time.Sleep(30 * time.Millisecond)
	if l.silent {
		return
	}
	var boot Boot
	if _, err := l.store.GetRecord(device, "boot", l.operation, &boot); err != nil {
		l.t.Error(err)
		return
	}
	var line string
	switch {
	case target == "Pxe" && boot.Mode == "burnin":
		l.mu.Lock()
		l.skew += l.pxeTime
		l.mu.Unlock()
		l.deliver()
		l.mu.Lock()
		result := l.burnIn
		l.skew += l.burnTime
		moved := time.Now().Add(l.skew)
		l.mu.Unlock()
		// Let the worker see the console without the receipt on the moved
		// clock before the receipt appears, as it would while a real burn-in
		// ran. A sleep alone races the worker's poll on a loaded machine.
		l.awaitSighting(moved)
		line = fmt.Sprintf("FLEET-BURNIN:%s:%s", boot.Receipt, result)
		for range l.receipts - 1 {
			line += fmt.Sprintf("\nFLEET-BURNIN:%s:%s", boot.Receipt, result)
		}
	case target == "Pxe" && boot.Mode == "wipe":
		l.deliver()
		line = fmt.Sprintf("FLEET-WIPED:%s:%d", boot.Receipt, diskBytes)
	case target == "Pxe":
		l.mu.Lock()
		l.seeded = len(boot.Seed) > 0
		l.mu.Unlock()
		l.deliver()
		line = "FLEET-INSTALLED:" + boot.Receipt
		if l.bootstrap != nil {
			line = l.bootstrap(boot.Receipt) + "\n" + line
		}
	case target == "Hdd":
		line = "FLEET-DISK-BOOT:" + boot.Receipt
	}
	if l.beforeReceipt != nil {
		l.beforeReceipt()
	}
	file, err := os.OpenFile(l.console, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintln(file, line)
		file.Close()
	}
	if l.afterReceipt != nil {
		l.afterReceipt()
	}
	l.mu.Lock()
	l.power = "Off"
	l.mu.Unlock()
}

func (l *lab) storageLink(path string) any {
	if !l.both && !l.emptyStorage {
		return nil
	}
	return map[string]string{"@odata.id": path + "/Storage"}
}

func (l *lab) drives() []any {
	if l.emptyStorage {
		return []any{}
	}
	return []any{map[string]string{"@odata.id": "/redfish/v1/Chassis/1/Drives/0"}, map[string]string{"@odata.id": "/redfish/v1/Chassis/1/Drives/0"}}
}

func (l *lab) dimms(path string) []any {
	members := []any{map[string]string{"@odata.id": path + "/Memory/DIMM0"}}
	if l.disabledDIMM {
		members = append(members, map[string]string{"@odata.id": path + "/Memory/DIMM1"})
	}
	return members
}

func (l *lab) effectCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.effects
}

func (l *lab) setUnhealthy(component string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.unhealthy = component
}

func (l *lab) health(component string) map[string]string {
	if component == "DIMM0" && l.noHealth {
		return map[string]string{"State": "Enabled"}
	}
	if component == l.unhealthy {
		return map[string]string{"State": "Enabled", "Health": "Critical"}
	}
	return map[string]string{"State": "Enabled", "Health": "OK"}
}

func (l *lab) deliver() {
	dir := BootDirectory(l.bootRoot, l.operation)
	os.MkdirAll(dir, 0o700)
	// The boot server logs on the site's clock, which the store shares.
	l.mu.Lock()
	at := time.Now().Add(l.skew).UTC().Format(time.RFC3339)
	l.mu.Unlock()
	log := at + " admitted boot.ipxe bytes=1\n"
	names := []string{"boot.ipxe", "kernel", "installer.gz"}
	if l.seeded && !l.unfetchedSeed {
		names = append(names, "seed.cpio")
	}
	for _, name := range names {
		log += at + " write-complete " + name + " bytes=1\n"
	}
	os.WriteFile(filepath.Join(dir, "boot-delivery.log"), []byte(log), 0o600)
}

func (l *lab) onCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ons
}

type credentials struct{ pin string }

func (c credentials) Lookup(context.Context, string) (bmcdiscovery.Credential, bool, error) {
	return bmcdiscovery.Credential{Username: "operator", Password: "synthetic-secret", Pin: c.pin}, true, nil
}

func runner(t *testing.T, l *lab) *site.Runner {
	t.Helper()
	store := site.NewStore(nil)
	l.store = store
	config := Config{fixtureSeeds: true, ConsoleRoot: filepath.Dir(l.console), BootRoot: l.bootRoot, Poll: 10 * time.Millisecond, OffGrace: 2 * time.Second}
	return &site.Runner{
		Site: "site-example-a", Store: store, Results: site.NewResults(store), Begun: &site.ProcessBeginnings{},
		Access: site.RedfishAccess{Credentials: credentials{pin: l.pin()},
			Targets: site.StaticTargets{device: {Device: "server-example-001", Endpoint: l.server.URL, SystemID: "A", SystemUUID: uuid, DiskBytes: diskBytes, Console: filepath.Base(l.console)}}},
		Kinds: map[string]site.Kind{"DeviceInstallation": Installation{config}, "DeviceWipe": Wipe{config}},
		Poll:  10 * time.Millisecond,
	}
}

func assignment(l *lab, kind, uid string, fence int64, spec any) site.Assignment {
	inputs, _ := json.Marshal(spec)
	sum := sha256.Sum256(inputs)
	a := site.Assignment{
		Device: device, Operation: ops.OperationReference{Kind: kind, Name: "alloc-example-" + uid}, Fence: fence, AdmittedAt: time.Now(), Deadline: time.Now().Add(time.Minute),
		Snapshot:    ops.DeviceSnapshot{BMCEndpoint: l.server.URL, SystemUUID: uuid, BootMACAddress: mac, BMCPublicKeySHA256: l.pin()},
		InputDigest: "sha256:" + hex.EncodeToString(sum[:]), Inputs: inputs,
	}
	// The lab finds the boot record by the admission's site key.
	l.operation = a.Key()
	return a
}

func installSpec() ops.DeviceInstallationSpec {
	return ops.DeviceInstallationSpec{Image: ops.ImageInput{Name: "debian-12", Digest: "sha256:" + strings.Repeat("a", 64), FirmwareModes: []string{"BIOS"}}, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}}
}

// TestAnImageForAnotherFirmwareModeSendsNothing reads the mode the server
// boots in now, which can differ from what allocation recorded, and
// refuses before any power or boot change.
func TestAnImageForAnotherFirmwareModeSendsNothing(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	spec := installSpec()
	spec.Image.FirmwareModes = []string{"UEFI"}
	result, err := r.Run(context.Background(), assignment(l, "DeviceInstallation", "op-uefi", 1, spec))
	if err != nil || result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonImageIncompatible || l.onCount() != 0 {
		t.Fatalf("result = %+v, %v, %d power-ons", result, err, l.onCount())
	}
}

func TestInstallationRunsBothPhasesWithOneOnEach(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	result, err := r.Run(context.Background(), assignment(l, "DeviceInstallation", "op-install", 1, installSpec()))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseSucceeded || l.onCount() != 2 {
		t.Fatalf("result = %+v, %d power-ons", result, l.onCount())
	}
	var evidence ops.InstallationEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil || len(evidence.Steps) != 2 || evidence.Steps[0].Name != "installer" || evidence.Steps[1].Name != "disk" {
		t.Fatalf("evidence = %s", result.Evidence)
	}
	if _, open, _ := OpenAdmission(r.Store, mac, time.Now()); open {
		t.Fatal("the boot admission stayed open after the install")
	}
}

// TestNetworkBootNeedsNoWorkerIdentity runs a network boot install and a
// wipe while the site worker's media identity cannot be read: neither reads
// it, and both succeed.
func TestNetworkBootNeedsNoWorkerIdentity(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	access := r.Access.(site.RedfishAccess)
	access.MediaIdentity = failingIdentity{}
	r.Access = access
	if result, err := r.Run(context.Background(), assignment(l, "DeviceInstallation", "op-nb-identity", 1, installSpec())); err != nil || result.Phase != ops.PhaseSucceeded {
		t.Fatalf("install = %+v, %v", result, err)
	}
	spec := ops.DeviceWipeSpec{Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: "sha256:" + strings.Repeat("b", 64)}, Assurance: ops.AssuranceClear, Drives: []ops.PlannedDrive{overwriteDrive("disk-0")}, BootInterface: "primary"}
	if result, err := r.Run(context.Background(), assignment(l, "DeviceWipe", "op-wipe-identity", 2, spec)); err != nil || result.Phase != ops.PhaseSucceeded {
		t.Fatalf("wipe = %+v, %v", result, err)
	}
}

func TestWipeChecksTheEnrolledDisk(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	spec := ops.DeviceWipeSpec{Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: "sha256:" + strings.Repeat("b", 64)}, BootInterface: "primary", Assurance: ops.AssuranceClear, Drives: []ops.PlannedDrive{overwriteDrive("disk-0")}}
	result, err := r.Run(context.Background(), assignment(l, "DeviceWipe", "op-wipe", 1, spec))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseSucceeded || l.onCount() != 1 {
		t.Fatalf("result = %+v, %d power-ons", result, l.onCount())
	}
	requireEvidenceNamesThePlan(t, result, spec)
	requireWipeRefusedForUnenrolledDisk(t, spec)
}

// requireEvidenceNamesThePlan checks that the evidence names each drive of the
// plan and the policy it ran under, so custody can check it against the
// admitted plan.
func requireEvidenceNamesThePlan(t *testing.T, result custody.SiteResult, spec ops.DeviceWipeSpec) {
	t.Helper()
	var planned []string
	for _, drive := range spec.Drives {
		planned = append(planned, drive.Name)
	}
	var evidence ops.WipeEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil || !slices.Equal(evidence.WipedDisks, planned) || evidence.PolicyDigest != spec.Policy.Digest || len(evidence.Steps) == 0 {
		t.Fatalf("evidence = %s", result.Evidence)
	}
}

// requireWipeRefusedForUnenrolledDisk plans a disk the site does not enroll
// into spec, runs it on a fresh lab and checks that the wipe fails with
// ReasonTargetDisks and powers nothing on, before anything is sent.
func requireWipeRefusedForUnenrolledDisk(t *testing.T, spec ops.DeviceWipeSpec) {
	t.Helper()
	spec.Drives = []ops.PlannedDrive{overwriteDrive("disk-1")}
	m := newLab(t)
	result, _ := runner(t, m).Run(context.Background(), assignment(m, "DeviceWipe", "op-wipe-other", 1, spec))
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonTargetDisks || m.onCount() != 0 {
		t.Fatalf("result = %+v", result)
	}
}

// TestBootstrapWithoutAPayloadSendsNothing: an install whose inputs name a
// payload the site does not hold is refused before any power change.
func TestBootstrapWithoutAPayloadSendsNothing(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	spec := installSpec()
	spec.Bootstrap = &ops.SealedInput{Ref: "sealed-example", Digest: "sha256:" + strings.Repeat("c", 64)}
	for name, payloads := range map[string]site.Payloads{"a site that cannot receive payloads": nil, "a payload never delivered": site.StorePayloads{Store: r.Store}} {
		r.Payloads = payloads
		result, _ := r.Run(context.Background(), assignment(l, "DeviceInstallation", "op-bootstrap-"+strings.ReplaceAll(name, " ", "-"), 1, spec))
		if result.Phase != ops.PhaseFailed || l.onCount() != 0 {
			t.Fatalf("%s: result = %+v", name, result)
		}
	}
}

// TestAnInterruptedWorkerResumesWithoutASecondOn kills the worker right
// after its first power-on. A new worker for the same assignment observes
// that the boot began instead of powering on again.
func TestAnInterruptedWorkerResumesWithoutASecondOn(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	work := assignment(l, "DeviceInstallation", "op-resume", 1, installSpec())
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	l.onHook = func() { once.Do(cancel) }
	// The worker is stopped from outside, as a Pod would be, and stores
	// no result.
	if _, err := r.Run(ctx, work); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted: %v", err)
	}
	l.onHook = nil
	second, err := r.Run(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if second.Phase != ops.PhaseSucceeded || l.onCount() != 2 {
		t.Fatalf("resumed result = %+v, %d power-ons, want one per phase", second, l.onCount())
	}
}

func TestAWorkerStoppedAtItsDeadlineClosesItsAdmission(t *testing.T) {
	l := newLab(t)
	l.silent = true
	r := runner(t, l)
	a := assignment(l, "DeviceInstallation", "00000000-0000-4000-8000-000000000301", 2, installSpec())
	a.Deadline = time.Now().Add(2 * time.Second)
	result, err := r.Run(context.Background(), a)
	if err != nil || result.Phase != ops.PhaseFailed || result.Reason != site.ReasonDeadline {
		t.Fatalf("install past its deadline = %+v, %v", result, err)
	}
	var boot Boot
	if found, err := r.Store.GetRecord(device, bootRecords, a.Key(), &boot); err != nil || !found || !boot.Closed || boot.Phase != "" {
		t.Fatalf("admission after the deadline = %+v, %v, %v", boot, found, err)
	}
	if _, open, _ := OpenAdmission(r.Store, mac, time.Now()); open {
		t.Fatal("a worker stopped at its deadline left its admission open")
	}
}

func TestOnlyTheCurrentFenceHasAnOpenBootAdmission(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	store := r.Store
	if err := store.Raise(device, 3); err != nil {
		t.Fatal(err)
	}
	boot := Boot{Operation: "op", Fence: 3, Mode: "install", MAC: mac, Receipt: "r", Token: strings.Repeat("0", 64), Expires: time.Now().Add(time.Minute), Phase: "installer"}
	if err := store.PutRecord(device, 3, "boot", "op", boot); err != nil {
		t.Fatal(err)
	}
	if _, open, err := OpenAdmission(store, strings.ToUpper(mac), time.Now()); err != nil || !open {
		t.Fatalf("open admission not found: %v", err)
	}
	if err := store.Raise(device, 4); err != nil {
		t.Fatal(err)
	}
	if _, open, _ := OpenAdmission(store, mac, time.Now()); open {
		t.Fatal("a superseded operation can still boot the server")
	}
	if _, open, _ := OpenAdmission(store, mac, time.Now().Add(2*time.Minute)); open {
		t.Fatal("an expired admission is open")
	}
}

var _ = redfish.ErrPinMismatch

// TestAWorkerInterruptedInTheDiskPhaseResumes kills the worker after the
// disk phase's power-on. The new worker skips the verified installer phase
// and observes the disk boot, with no further power-on.
func TestAWorkerInterruptedInTheDiskPhaseResumes(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	work := assignment(l, "DeviceInstallation", "op-disk-resume", 1, installSpec())
	ctx, cancel := context.WithCancel(context.Background())
	l.onHook = func() {
		if l.onCount() == 2 {
			cancel()
		}
	}
	if _, err := r.Run(ctx, work); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted: %v", err)
	}
	l.onHook = nil
	second, err := r.Run(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if second.Phase != ops.PhaseSucceeded || l.onCount() != 2 {
		t.Fatalf("resumed result = %+v, %d power-ons", second, l.onCount())
	}
}

func TestAServerThatNeverPowersOffEndsTheStep(t *testing.T) {
	l := newLab(t)
	l.power = "On"
	l.ignoreOff = true
	r := runner(t, l)
	installation := r.Kinds["DeviceInstallation"].(Installation)
	installation.PowerOffBound = 100 * time.Millisecond
	r.Kinds["DeviceInstallation"] = installation
	started := time.Now()
	result, err := r.Run(context.Background(), assignment(l, "DeviceInstallation", "op-stuck-on", 1, installSpec()))
	if err != nil {
		t.Fatal(err)
	}
	// The bound ends the step, long before the one-minute deadline.
	if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStep || l.onCount() != 0 || time.Since(started) > 10*time.Second {
		t.Fatalf("result = %+v, %d power-ons after %s", result, l.onCount(), time.Since(started))
	}
}

// overwriteDrive is one planned drive the site cleans by overwriting it and
// reading it back.
func overwriteDrive(name string) ops.PlannedDrive {
	return ops.PlannedDrive{ManifestDrive: ops.ManifestDrive{Name: name, SerialNumber: "EXAMPLE-SN-0001", Model: "EXAMPLE-NVME", Firmware: "EX1", Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD, CapacityBytes: 2 << 30, Rule: "nvme-ssd"},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: &ops.VerifySpec{Mode: ops.VerifyFull}}
}

// TestTheInstallerVerifiesBootstrapDataOverRedfish: the network boot loads
// the seed, and the install succeeds only if the installer reports the
// admitted data's salted digest after reading it back from the disk. A
// failed check stops before the disk boot.
func TestTheInstallerVerifiesBootstrapDataOverRedfish(t *testing.T) {
	salt := make([]byte, 32)
	data := []byte(`{"sshAuthorizedKeys":"ssh-ed25519 AAAAExampleOnly\n"}`)
	hash := sha256.New()
	hash.Write(salt)
	hash.Write(data)
	payload := site.Payload{Ref: "sealed-example", Digest: "sha256:" + hex.EncodeToString(hash.Sum(nil)), Salt: salt, Data: data}
	admitted := func(receipt string) string { return site.BootstrapLine(receipt, payload.Digest) }
	for name, test := range map[string]struct {
		line      func(receipt string) string
		unfetched bool
		ok        bool
	}{
		"the admitted seed":      {line: admitted, ok: true},
		"a wrong seed read back": {line: func(receipt string) string { return site.BootstrapLine(receipt, "sha256:"+strings.Repeat("0", 64)) }},
		"no verification line":   {line: func(string) string { return "booted" }},
		"another receipt":        {line: func(string) string { return site.BootstrapLine(strings.Repeat("e", 64), payload.Digest) }},
		"a seed never fetched":   {line: admitted, unfetched: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t)
			r := runner(t, l)
			r.Payloads = site.StorePayloads{Store: r.Store}
			l.bootstrap = test.line
			l.unfetchedSeed = test.unfetched
			spec := installSpec()
			spec.Bootstrap = &ops.SealedInput{Ref: payload.Ref, Digest: payload.Digest}
			a := assignment(l, "DeviceInstallation", "op-seed", 1, spec)
			if err := r.Store.Raise(device, 1); err != nil {
				t.Fatal(err)
			}
			if err := r.Payloads.(site.StorePayloads).Put(a, payload); err != nil {
				t.Fatal(err)
			}
			result, err := r.Run(context.Background(), a)
			if err != nil {
				t.Fatal(err)
			}
			if !l.seeded {
				t.Fatal("the network boot did not load the seed")
			}
			var boot Boot
			if found, err := r.Store.GetRecord(device, bootRecords, a.Key(), &boot); err != nil || !found || len(boot.Seed) != 0 {
				t.Fatalf("the admission kept its seed: %d bytes, %v, %v", len(boot.Seed), found, err)
			}
			var evidence ops.InstallationEvidence
			_ = json.Unmarshal(result.Evidence, &evidence)
			if succeeded := result.Phase == ops.PhaseSucceeded; succeeded != test.ok || (test.ok && evidence.InstallerVerifiedBootstrap != payload.Digest) {
				t.Fatalf("result = %+v, evidence %+v", result, evidence)
			}
			if !test.ok && l.onCount() != 1 {
				t.Fatalf("a failed check powered the server on %d times; it must stop before the disk boot", l.onCount())
			}
		})
	}
}

// TestAFailedRedfishInstallDropsItsSeed: an admission that expires before
// the network boot ends the install without a clean close, and the site
// still drops the seed it held.
func TestOrdinaryBootServerRefusesSeedBeforeClose(t *testing.T) {
	lab := newLab(t)
	store := runner(t, lab).Store
	boot := Boot{Operation: uuid, Fence: 1, Phase: "installer", Expires: time.Now().Add(time.Minute), Token: strings.Repeat("c", 64), Seed: []byte("synthetic")}
	if err := store.Raise(device, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRecord(device, 1, bootRecords, boot.Operation, boot); err != nil {
		t.Fatal(err)
	}
	server := BootServer{Store: store}
	if _, open := server.open(Key(boot.Operation), boot.Token); !open {
		t.Fatal("test admission is not open")
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/"+Key(boot.Operation)+"/"+boot.Token+"/seed.cpio", nil))
	if response.Code != http.StatusForbidden {
		t.Fatalf("ordinary seed request: %d", response.Code)
	}
	closeBoot(&boot)
	if len(boot.Seed) != 0 {
		t.Fatal("closed admission retained seed bytes")
	}
}

func TestAFailedRedfishInstallDropsItsSeed(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	installation := r.Kinds["DeviceInstallation"].(Installation)
	installation.BootWindow = time.Nanosecond
	r.Kinds["DeviceInstallation"] = installation
	r.Payloads = site.StorePayloads{Store: r.Store}
	salt := make([]byte, 32)
	data := []byte(`{"userData":"#cloud-config\n"}`)
	hash := sha256.New()
	hash.Write(salt)
	hash.Write(data)
	payload := site.Payload{Ref: "sealed-example", Digest: "sha256:" + hex.EncodeToString(hash.Sum(nil)), Salt: salt, Data: data}
	spec := installSpec()
	spec.Bootstrap = &ops.SealedInput{Ref: payload.Ref, Digest: payload.Digest}
	a := assignment(l, "DeviceInstallation", "op-expired", 1, spec)
	if err := r.Store.Raise(device, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.Payloads.(site.StorePayloads).Put(a, payload); err != nil {
		t.Fatal(err)
	}
	result, err := r.Run(context.Background(), a)
	if err != nil || result.Phase == ops.PhaseSucceeded {
		t.Fatalf("result = %+v, %v", result, err)
	}
	var boot Boot
	if found, err := r.Store.GetRecord(device, bootRecords, a.Key(), &boot); err != nil || !found || len(boot.Seed) != 0 {
		t.Fatalf("the site kept %d bytes of seed: %v, %v", len(boot.Seed), found, err)
	}
}

// TestANewerFenceDropsASupersededSeed: a newer operation raises the fence,
// and the site drops the seed a superseded install left in its boot
// admission.
func TestANewerFenceDropsASupersededSeed(t *testing.T) {
	l := newLab(t)
	r := runner(t, l)
	uid := "op-superseded"
	if err := r.Store.Raise(device, 1); err != nil {
		t.Fatal(err)
	}
	boot := Boot{Operation: uid, Fence: 1, Mode: "install", MAC: mac, Receipt: strings.Repeat("d", 64), Token: strings.Repeat("c", 64), Expires: time.Now().Add(time.Minute), Seed: []byte("seed-bytes")}
	if err := r.Store.PutRecord(device, 1, bootRecords, uid, boot); err != nil {
		t.Fatal(err)
	}
	// A newer operation of a kind the site does not run still raises the
	// fence.
	if _, err := r.Run(context.Background(), assignment(l, "DeviceUnsupported", "op-newer", 2, installSpec())); err != nil {
		t.Fatal(err)
	}
	var after Boot
	if found, err := r.Store.GetRecord(device, bootRecords, uid, &after); err != nil || !found || len(after.Seed) != 0 {
		t.Fatalf("a superseded admission kept %d bytes of seed: %v, %v", len(after.Seed), found, err)
	}
}

// TestAStaffInstallationSendsNothing refuses a staff installation on either
// delivery method: only the HTTPS install proves one.
func TestAStaffInstallationSendsNothing(t *testing.T) {
	for _, method := range []ops.DeliveryMethod{ops.DeliveryNetworkBoot, ops.DeliveryVirtualMedia} {
		t.Run(string(method), func(t *testing.T) {
			l := newLab(t)
			r := runner(t, l)
			spec := installSpec()
			spec.Delivery.Method = method
			spec.Authority = ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "install"}}
			result, err := r.Run(context.Background(), assignment(l, "DeviceInstallation", "op-staff", 1, spec))
			if err != nil || result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported || !strings.Contains(result.Message, "staff installation") || l.effectCount() != 0 {
				t.Fatalf("result = %+v, %v, %d effects", result, err, l.effectCount())
			}
		})
	}
}

func TestTheAbsentPartnersOptInOverVirtualMediaSendsNothing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authority ops.Authority
		delivery  ops.DeliveryInput
	}{
		{"an allocation's virtual media installation", ops.Authority{}, ops.DeliveryInput{Method: ops.DeliveryVirtualMedia}},
		{"a staff virtual media installation", ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "install"}}, ops.DeliveryInput{Method: ops.DeliveryVirtualMedia}},
		{"an installation with no delivery", ops.Authority{}, ops.DeliveryInput{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			r := runner(t, l)
			spec := installSpec()
			spec.Authority, spec.Delivery, spec.OverwriteMembersWithAbsentPartners = tc.authority, tc.delivery, true
			result, err := r.Run(context.Background(), assignment(l, "DeviceInstallation", "op-partners", 1, spec))
			if err != nil || result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonDeliveryInputs || !strings.Contains(result.Message, "only a network boot installation") || l.effectCount() != 0 {
				t.Fatalf("result = %+v, %v, %d effects", result, err, l.effectCount())
			}
		})
	}
}
