package redfishwork

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
)

const (
	fwAttribute = "NWSK006"
	fwDisabled  = `"NWSK006Disabled"`
	fwEnabled   = `"NWSK006Enabled"`
	fwRegistry  = "BiosAttributeRegistry378MS.0.24.0"
	// fwHTTPOption is the option the firmware lists for the boot NIC once
	// HTTP boot is on, beside the PXE options it always lists.
	fwHTTPOption = "PciRoot(0x1)/Pci(0x1,0x1)/Pci(0x0,0x0)/MAC(020000000001,0x1)/IPv4(0.0.0.0,0x0,DHCP,0.0.0.0,0.0.0.0,0.0.0.0)/Uri()"
)

// fakeFirmware plays the firmware of an MSI CX171-S4056 behind its AMI BMC
// with IPv4 HTTP Support at its factory Disabled. A write to the BIOS
// settings object stays pending until a power-on self test, which every
// power on runs: it applies the pending values and rebuilds BootOptions,
// listing the HTTP boot option only when the setting is on. A one-time
// BiosSetup boot holds the server in firmware setup. Every field is read
// and written under the diagBMC's lock.
type fakeFirmware struct {
	current, pending map[string]json.RawMessage
	// option is whether the last power-on self test listed the HTTP boot
	// option. incomplete is a boot certificate the BMC holds that firmware
	// has not taken.
	option, incomplete bool
	etag               int
	posts              int
	// writes are the BIOS settings PATCH bodies the BMC took.
	writes []map[string]any
	// rejectWrite answers every BIOS PATCH with this status, nothing applied.
	rejectWrite int
	// registry is the attribute registry served; nil serves none.
	registry []byte
	// noOption keeps the HTTP boot option from appearing even with the
	// setting on, as with a NIC that offers no UEFI HTTP boot.
	noOption bool
	// noSetup leaves BiosSetup out of the advertised override targets.
	noSetup bool
	// otherPending is another attribute with a pending change.
	otherPending bool
	// onPost runs, under the lock, after each power-on self test.
	onPost func()
	// stuckIncomplete keeps the boot certificates out of sync through every
	// power-on self test.
	stuckIncomplete bool
	// onRegistry runs, under the lock, before the registry is served, and
	// onBios before the BIOS settings object is.
	onRegistry func()
	onBios     func(d *diagBMC)
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("../../redfish/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newFakeFirmware(t *testing.T) *fakeFirmware {
	current := map[string]json.RawMessage{"NWSK000": json.RawMessage(`"NWSK000Enabled"`), "NWSK001": json.RawMessage(`"NWSK001Enabled"`), fwAttribute: json.RawMessage(fwDisabled)}
	return &fakeFirmware{current: current, pending: clone(current), etag: 100, registry: readFixture(t, "ami-bios-registry-network-stack.json")}
}

func clone(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// httpBoots reports whether firmware would take a one-time UefiHttp boot:
// a server with no fake firmware always does, as before.
func (f *fakeFirmware) httpBoots() bool { return f == nil || f.option }

// post runs a power-on self test. The caller holds the lock.
func (f *fakeFirmware) post(d *diagBMC) {
	f.posts++
	for name, value := range f.pending {
		f.current[name] = value
	}
	f.option = string(f.current[fwAttribute]) == fwEnabled && !f.noOption
	if !f.stuckIncomplete {
		f.incomplete = false
	}
	if d.enabled == "Once" && d.target == "BiosSetup" {
		d.set("Disabled", "BiosSetup", nil)
	}
	if f.onPost != nil {
		f.onPost()
	}
}

// system adds the Bios and BootOptions links and BiosSetup to the System.
// The caller holds the lock.
func (f *fakeFirmware) system(doc, boot map[string]any) {
	doc["Bios"] = map[string]string{"@odata.id": systemPath + "/Bios"}
	boot["BootOptions"] = map[string]string{"@odata.id": systemPath + "/BootOptions"}
	if !f.noSetup {
		boot["BootSourceOverrideTarget@Redfish.AllowableValues"] = []string{"None", "Pxe", "Hdd", "UefiHttp", "BiosSetup"}
	}
}

// serve answers the firmware's resources and reports whether it did.
func (f *fakeFirmware) serve(d *diagBMC, w http.ResponseWriter, r *http.Request) bool {
	p := strings.TrimSuffix(r.URL.Path, "/")
	if r.Method == http.MethodGet && p == "/redfish/v1" {
		recorder := httptest.NewRecorder()
		d.lab.ServeHTTP(recorder, r)
		var doc map[string]any
		json.Unmarshal(recorder.Body.Bytes(), &doc)
		doc["Registries"] = map[string]string{"@odata.id": "/redfish/v1/Registries"}
		json.NewEncoder(w).Encode(doc)
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.Method == http.MethodPatch && p == systemPath+"/Bios/SD" {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.writes = append(f.writes, body)
		switch {
		case f.rejectWrite != 0:
			w.WriteHeader(f.rejectWrite)
		case r.Header.Get("If-Match") != `"`+strconv.Itoa(f.etag)+`"`:
			w.WriteHeader(http.StatusPreconditionFailed)
		default:
			attributes, _ := body["Attributes"].(map[string]any)
			for name, value := range attributes {
				f.pending[name], _ = json.Marshal(value)
			}
			f.etag++
			w.WriteHeader(http.StatusNoContent)
		}
		return true
	}
	if r.Method != http.MethodGet {
		return false
	}
	pending := clone(f.pending)
	if f.otherPending {
		pending["NWSK001"] = json.RawMessage(`"NWSK001Disabled"`)
	}
	var options struct{ Members []map[string]any }
	json.Unmarshal(readFixtureOnce(), &options)
	if f.option {
		options.Members = append(options.Members, map[string]any{"@odata.id": systemPath + "/BootOptions/0005", "BootOptionEnabled": true, "BootOptionReference": "Boot0005",
			"DisplayName": "UEFI: HTTP IPv4 Intel(R) Ethernet Network Adapter E810-XXV-2", "UefiDevicePath": fwHTTPOption})
	}
	docs := map[string]any{
		systemPath + "/Bios": map[string]any{"@odata.id": systemPath + "/Bios", "@odata.etag": `"1"`, "AttributeRegistry": fwRegistry, "Attributes": clone(f.current),
			"@Redfish.Settings": map[string]any{"SettingsObject": map[string]string{"@odata.id": systemPath + "/Bios/SD"}}},
		systemPath + "/Bios/SD":  map[string]any{"@odata.id": systemPath + "/Bios/SD", "@odata.etag": `"` + strconv.Itoa(f.etag) + `"`, "AttributeRegistry": fwRegistry, "Attributes": pending},
		"/redfish/v1/Registries": map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/Registries/" + fwRegistry}}},
		"/redfish/v1/Registries/" + fwRegistry: map[string]any{"Id": fwRegistry, "Registry": fwRegistry,
			"Location": []any{map[string]string{"Language": "en-US", "Uri": "/redfish/v1/Registries/BiosAttributeRegistry378MS.en-US.0.24.0.json"}}},
	}
	members := []any{}
	for _, member := range options.Members {
		id, _ := member["@odata.id"].(string)
		members = append(members, map[string]string{"@odata.id": id})
		docs[id] = member
	}
	docs[systemPath+"/BootOptions"] = map[string]any{"Members": members}
	if p == "/redfish/v1/Registries/BiosAttributeRegistry378MS.en-US.0.24.0.json" && f.registry != nil {
		if f.onRegistry != nil {
			f.onRegistry()
		}
		w.Write(f.registry)
		return true
	}
	if p == systemPath+"/Bios/SD" && f.onBios != nil {
		f.onBios(d)
	}
	if doc, ok := docs[p]; ok {
		json.NewEncoder(w).Encode(doc)
		return true
	}
	return false
}

var (
	bootOptionsOnce sync.Once
	bootOptions     []byte
)

// readFixtureOnce is the BootOptions fixture with HTTP boot off: the disk
// and four PXE options, on System A.
func readFixtureOnce() []byte {
	bootOptionsOnce.Do(func() {
		bootOptions, _ = os.ReadFile("../../redfish/testdata/ami-boot-options-no-http.json")
	})
	return bootOptions
}

func (f *fakeFirmware) state(d *diagBMC) (setting string, option bool, posts, writes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return string(f.current[fwAttribute]), f.option, f.posts, len(f.writes)
}

// newFirmwareRun is an install on a server that is off with its boot root
// enrolled and HTTP boot off in its firmware, whose BMC reports no override
// mode at rest, as the MSI CX171-S4056's did.
func newFirmwareRun(t *testing.T) (*installRun, *fakeFirmware) {
	r := newInstallRun(t)
	r.bmc.likeCX171()
	r.bmc.resetTypes = []string{"On", "GracefulShutdown", "ForceOff"}
	fw := newFakeFirmware(t)
	r.bmc.fw = fw
	r.worker.FirmwareApply = 2 * time.Second
	r.worker.ShutdownWait = 20 * time.Millisecond
	return r, fw
}

func TestHTTPSInstallPreparesTheFirmware(t *testing.T) {
	r, fw := newFirmwareRun(t)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.FirstBoot == nil {
		t.Fatalf("%+v", result)
	}
	setting, option, posts, writes := fw.state(r.bmc.diagBMC)
	if setting != fwEnabled || !option || posts != 3 || writes != 1 {
		t.Fatalf("setting %s, option %v, %d power-on self tests, %d BIOS writes", setting, option, posts, writes)
	}
	body, _ := json.Marshal(fw.writes[0])
	if string(body) != `{"Attributes":{"NWSK006":"NWSK006Enabled"}}` {
		t.Fatalf("BIOS write %s", body)
	}
	patches, resets := r.bootRequests()
	// The BiosSetup arm, its clear, the HTTP boot arm and the restore.
	if len(patches) != 4 || string(patches[0]["BootSourceOverrideTarget"]) != `"BiosSetup"` || string(patches[0]["BootSourceOverrideEnabled"]) != `"Once"` ||
		string(patches[1]["BootSourceOverrideTarget"]) != `"None"` || string(patches[1]["HttpBootUri"]) != `""` || string(patches[2]["BootSourceOverrideTarget"]) != `"UefiHttp"` {
		t.Fatalf("patches %v", patches)
	}
	if !slices.Equal(resets, []string{"On", "ForceOff", "On", "On"}) {
		t.Fatalf("resets %v", resets)
	}
	steps := installFlow.firmware
	want := append([]string{steps.plan, steps.enable, steps.setupArm, steps.setupOn, steps.setupOff, steps.setupClear}, HTTPSInstallSteps...)
	if journal := r.journal(t); !slices.Equal(journal, want) {
		t.Fatalf("journal %v", journal)
	}
	if !strings.HasPrefix(result.Message, `Fleet turned on the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006), from NWSK006Disabled to NWSK006Enabled, and left it on`) {
		t.Fatalf("message %q", result.Message)
	}
}

// A server whose BMC reports a boot certificate firmware has not taken runs
// one power-on self test into firmware setup, and nothing is written to its
// BIOS.
func TestHTTPSInstallCyclesForAnIncompleteCertificate(t *testing.T) {
	r, fw := newFirmwareRun(t)
	fw.current[fwAttribute], fw.pending[fwAttribute], fw.option, fw.incomplete = json.RawMessage(fwEnabled), json.RawMessage(fwEnabled), true, true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	_, _, posts, writes := fw.state(r.bmc.diagBMC)
	if posts != 3 || writes != 0 || fw.incomplete {
		t.Fatalf("%d power-on self tests, %d BIOS writes", posts, writes)
	}
	if result.Message != "It ran the server through one power-on self test into firmware setup before the install" {
		t.Fatalf("message %q", result.Message)
	}
}

// Firmware that lists the HTTP boot option and has taken every certificate
// is not touched: the install runs as it did before.
func TestHTTPSInstallLeavesReadyFirmwareAlone(t *testing.T) {
	r, fw := newFirmwareRun(t)
	fw.current[fwAttribute], fw.pending[fwAttribute], fw.option = json.RawMessage(fwEnabled), json.RawMessage(fwEnabled), true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded || result.Message != "" {
		t.Fatalf("%+v", result)
	}
	if journal := r.journal(t); !slices.Equal(journal, HTTPSInstallSteps) {
		t.Fatalf("journal %v", journal)
	}
}

// An install on a server whose root is absent and whose BMC reports it
// incomplete once enrolled enrolls it before the power-on self test, so the
// one test takes it, before the window opens.
func TestHTTPSInstallEnrollsBeforeTheCycle(t *testing.T) {
	r, fw := newFirmwareRun(t)
	r.bmc.certificate, r.bmc.requireOwner = false, true
	r.bmc.onEnroll = func() {
		r.bmc.diagBMC.mu.Lock()
		fw.incomplete = true
		r.bmc.diagBMC.mu.Unlock()
	}
	opensAtPost := -1
	fw.onPost = func() {
		if opensAtPost < 0 {
			opensAtPost = r.endpoint.opens
		}
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded || len(r.enrollments()) != 2 || opensAtPost != 0 {
		t.Fatalf("%+v, %d enrollments, %d window opens at the first power-on self test", result, len(r.enrollments()), opensAtPost)
	}
}

// Every refusal comes before the first write: nothing is sent to the BMC,
// no window is opened, and the message names the firmware setting.
func TestHTTPSInstallRefusesUnpreparableFirmware(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*installRun, *fakeFirmware)
		reason  string
		message string
	}{
		"no registry": {func(_ *installRun, f *fakeFirmware) { f.registry = nil }, custody.ReasonTargetUnsupported,
			"the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the BMC does not serve the BIOS attribute registry that would name the setting. Nothing was sent"},
		"no matching attribute": {func(_ *installRun, f *fakeFirmware) { f.registry = registryWithout(f.registry, fwAttribute) }, custody.ReasonTargetUnsupported,
			"the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the BMC's BIOS attribute registry describes no IPv4 HTTP boot setting. Turn UEFI HTTP boot over IPv4 on in the BIOS setup by hand. Nothing was sent"},
		"two matching attributes": {func(_ *installRun, f *fakeFirmware) { f.registry = registryWithTwin(f.registry) }, custody.ReasonTargetUnsupported,
			"the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the BMC's BIOS attribute registry describes several settings that could be IPv4 HTTP boot support, and Fleet writes none it cannot single out. Turn UEFI HTTP boot over IPv4 on in the BIOS setup by hand. Nothing was sent"},
		"read-only": {func(_ *installRun, f *fakeFirmware) { f.registry = registryReadOnly(f.registry) }, custody.ReasonTargetUnsupported,
			`the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006) is read-only, hidden or greyed out, by itself or because of another setting such as the network stack. Turn it on in the BIOS setup by hand. Nothing was sent`},
		"no BiosSetup": {func(_ *installRun, f *fakeFirmware) { f.noSetup = true }, custody.ReasonTargetUnsupported,
			"the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the BMC offers no one-time BiosSetup boot, so firmware cannot run the power-on self test that applies it without booting the installed OS. Nothing was sent"},
		"another change pending": {func(_ *installRun, f *fakeFirmware) { f.otherPending = true }, custody.ReasonTargetUnsupported,
			"another change to the BIOS settings is pending, and the power-on self test that prepares the firmware would apply it; nothing was sent"},
		"no ForceOff": {func(r *installRun, _ *fakeFirmware) { r.bmc.resetTypes = []string{"On", "GracefulShutdown"} }, custody.ReasonTargetUnsupported,
			"the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the BMC offers no ForceOff, the only power off firmware setup answers, so the server could not be powered off after the power-on self test. Nothing was sent"},
		"a write of another value pending": {func(_ *installRun, f *fakeFirmware) { f.pending[fwAttribute] = json.RawMessage(`"NWSK006Other"`) }, custody.ReasonTargetUnsupported,
			"another change to the BIOS settings is pending, and the power-on self test that prepares the firmware would apply it; nothing was sent"},
		"its own write pending beside another": {func(_ *installRun, f *fakeFirmware) {
			f.pending[fwAttribute], f.otherPending = json.RawMessage(fwEnabled), true
		}, custody.ReasonTargetUnsupported,
			"another change to the BIOS settings is pending, and the power-on self test that prepares the firmware would apply it; nothing was sent"},
		"a change pending once planned": {func(_ *installRun, f *fakeFirmware) { f.onRegistry = func() { f.otherPending = true } }, custody.ReasonTargetUnsupported,
			`the BIOS settings changed after they were read, or another change to them is pending; the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006) was not written`},
		"deadline": {func(r *installRun, _ *fakeFirmware) { r.work.Deadline = time.Now().Add(15 * time.Minute) }, custody.ReasonDeadlineExceeded,
			"the operation's deadline leaves too little time to prepare the server's firmware for HTTP boot and then boot it; nothing was sent"},
		"write rejected": {func(_ *installRun, f *fakeFirmware) { f.rejectWrite = http.StatusBadRequest }, custody.ReasonTargetUnsupported,
			`the BMC rejected the write of the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006); nothing was applied. Turn it on in the BIOS setup by hand`},
	} {
		t.Run(name, func(t *testing.T) {
			r, fw := newFirmwareRun(t)
			test.change(r, fw)
			result, _ := r.run(t)
			patches, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || result.Reason != test.reason || len(patches) != 0 || len(resets) != 0 || r.bmc.power() != "Off" {
				t.Fatalf("%+v after %d patches, resets %v", result, len(patches), resets)
			}
			if result.Message != test.message {
				t.Fatalf("message %q\nwant    %q", result.Message, test.message)
			}
			if opens, _ := r.endpoint.counts(); opens != 0 {
				t.Fatal("a window was opened for a server that cannot boot from it")
			}
			if setting, _, posts, _ := fw.state(r.bmc.diagBMC); setting != fwDisabled || posts != 0 {
				t.Fatalf("setting %s after %d power-on self tests", setting, posts)
			}
		})
	}
}

// A setting the firmware applies without listing an HTTP boot option fails
// the install after the one power-on self test: the server is powered off
// again, the BiosSetup boot cleared, no window opened, and the message
// says the setting stays on.
func TestHTTPSInstallFirmwareWithoutAnOption(t *testing.T) {
	r, fw := newFirmwareRun(t)
	fw.noOption = true
	r.worker.FirmwareApply = 100 * time.Millisecond
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported || !slices.Equal(resets, []string{"On", "ForceOff"}) || r.bmc.power() != "Off" || !r.restored() {
		t.Fatalf("%+v after resets %v", result, resets)
	}
	want := `the firmware applied the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006) but lists no UEFI HTTP boot over IPv4 for the boot NIC within 100ms, so it cannot boot the loader over HTTPS. ` +
		`Check that its network stack is on and the NIC offers UEFI HTTP boot; the server was powered off again, and the one-time BiosSetup boot was cleared; ` +
		`the worker turned on the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006), from NWSK006Disabled to NWSK006Enabled and run the server through one power-on self test into firmware setup before failing, and that is not undone`
	if result.Message != want {
		t.Fatalf("message %q\nwant    %q", result.Message, want)
	}
	if opens, _ := r.endpoint.counts(); opens != 0 {
		t.Fatal("a window was opened")
	}
}

// A worker stopped from outside while the firmware applies the setting is
// resumed by its replacement, which sends nothing twice: no second BIOS
// write, BiosSetup arm or power on into setup.
func TestHTTPSInstallResumesFirmwarePreparation(t *testing.T) {
	r, fw := newFirmwareRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	fw.onPost = func() { once.Do(cancel) }
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On"}) || r.bmc.power() != "On" {
		t.Fatalf("the stopped worker did more than its replacement may observe: resets %v", resets)
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	_, _, posts, writes := fw.state(r.bmc.diagBMC)
	patches, resets := r.bootRequests()
	if writes != 1 || posts != 3 || len(patches) != 4 || !slices.Equal(resets, []string{"On", "ForceOff", "On", "On"}) {
		t.Fatalf("%d BIOS writes, %d power-on self tests, %d patches, resets %v", writes, posts, len(patches), resets)
	}
}

// A write an earlier run sent, which no power-on self test applied, is the
// only pending change: the worker sends no second write and applies it.
func TestHTTPSInstallAppliesItsOwnPendingWrite(t *testing.T) {
	r, fw := newFirmwareRun(t)
	fw.pending[fwAttribute] = json.RawMessage(fwEnabled)
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if setting, option, posts, writes := fw.state(r.bmc.diagBMC); setting != fwEnabled || !option || posts != 3 || writes != 0 {
		t.Fatalf("setting %s, option %v, %d power-on self tests, %d BIOS writes", setting, option, posts, writes)
	}
	if !strings.HasPrefix(result.Message, `Fleet turned on the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006), from NWSK006Disabled to NWSK006Enabled, and left it on`) {
		t.Fatalf("message %q", result.Message)
	}
}

// A BMC that keeps reporting its boot certificates out of sync after the
// power-on self test fails the install at the bound and names the sync.
func TestHTTPSInstallCertificatesNeverInSync(t *testing.T) {
	r, fw := newFirmwareRun(t)
	fw.current[fwAttribute], fw.pending[fwAttribute], fw.option, fw.incomplete, fw.stuckIncomplete = json.RawMessage(fwEnabled), json.RawMessage(fwEnabled), true, true, true
	r.worker.FirmwareApply = 100 * time.Millisecond
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported || !slices.Equal(resets, []string{"On", "ForceOff"}) || r.bmc.power() != "Off" || !r.restored() {
		t.Fatalf("%+v after resets %v", result, resets)
	}
	if !strings.HasPrefix(result.Message, "the server ran its power-on self test and, after 100ms, the BMC still reports its boot certificates out of sync with the firmware (CertificateDataIncomplete), so firmware may not trust the boot root") {
		t.Fatalf("message %q", result.Message)
	}
	if opens, _ := r.endpoint.counts(); opens != 0 {
		t.Fatal("a window was opened")
	}
}

// A site restart while firmware applies the setting drops the journal. The
// next run finds the server on in firmware setup with the consumed
// BiosSetup boot, powers it off, gracefully first, which firmware setup
// ignores, then forced, clears the override, reads the firmware afresh, and
// installs without preparing it again.
func TestHTTPSInstallRecoversASiteRestartDuringTheWait(t *testing.T) {
	r, fw := newFirmwareRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	fw.onPost = func() { once.Do(cancel) }
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	fw.onPost = nil
	r.restartSite()
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseSucceeded || !slices.Equal(resets, []string{"On", "GracefulShutdown", "ForceOff", "On", "On"}) {
		t.Fatalf("%+v after resets %v", result, resets)
	}
	steps := installFlow.firmware
	if journal := r.journal(t); !slices.Equal(journal, append([]string{steps.recoverOff, steps.recoverClear}, HTTPSInstallSteps...)) {
		t.Fatalf("journal %v", journal)
	}
	if !strings.HasPrefix(result.Message, "Fleet cleared the one-time BiosSetup boot an interrupted firmware preparation left, after powering the server off from firmware setup") {
		t.Fatalf("message %q", result.Message)
	}
	if _, _, _, writes := fw.state(r.bmc.diagBMC); writes != 1 {
		t.Fatalf("%d BIOS writes", writes)
	}
}

// A site restart after the ForceOff and before the clear leaves the server
// off with the BiosSetup boot set. The next run clears it and installs.
func TestHTTPSInstallRecoversASiteRestartBeforeTheClear(t *testing.T) {
	r, _ := newFirmwareRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	r.bmc.onReset = func(kind string) {
		if kind == "ForceOff" {
			once.Do(cancel)
		}
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.bmc.onReset = nil
	r.restartSite()
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseSucceeded || !slices.Equal(resets, []string{"On", "ForceOff", "On", "On"}) {
		t.Fatalf("%+v after resets %v", result, resets)
	}
	steps := installFlow.firmware
	if journal := r.journal(t); !slices.Equal(journal, append([]string{steps.recoverClear}, HTTPSInstallSteps...)) {
		t.Fatalf("journal %v", journal)
	}
}

// An override that stops reading as left over before the recovery's power
// off, here made continuous, gets no power off: the run refuses it with the
// server left on.
func TestHTTPSInstallRecoveryRereadsTheOverride(t *testing.T) {
	r, fw := newFirmwareRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	fw.onPost = func() { once.Do(cancel) }
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	fw.onPost = nil
	r.restartSite()
	r.bmc.diagBMC.mu.Lock()
	fw.onBios = func(d *diagBMC) { d.set("Continuous", "BiosSetup", nil) }
	r.bmc.diagBMC.mu.Unlock()
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || !slices.Equal(resets, []string{"On"}) || r.bmc.power() != "On" || !strings.HasPrefix(result.Message, "a BiosSetup boot override Fleet did not set is pending") {
		t.Fatalf("%+v after resets %v", result, resets)
	}
}

// A BiosSetup boot a firmware preparation would not set, a continuous one,
// is refused with nothing sent.
func TestHTTPSInstallRefusesAForeignBiosSetupBoot(t *testing.T) {
	r, _ := newFirmwareRun(t)
	r.bmc.diagBMC.set("Continuous", "BiosSetup", nil)
	result, _ := r.run(t)
	patches, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || len(patches) != 0 || len(resets) != 0 || !strings.HasPrefix(result.Message, "a BiosSetup boot override Fleet did not set is pending") {
		t.Fatalf("%+v after %d patches, resets %v", result, len(patches), resets)
	}
}

// A newer admission during the firmware preparation stops it, and the
// superseded worker sends the server nothing more. The newer operation
// finds the server in firmware setup, powers it off, clears the override
// and installs.
func TestHTTPSInstallSupersededFirmwarePreparationSendsNothing(t *testing.T) {
	r, fw := newFirmwareRun(t)
	newer := assignment(r.bmc.lab, "DeviceInstallation", "staff", 2, r.spec)
	newer.Snapshot, newer.Deadline = r.work.Snapshot, r.work.Deadline
	r.bmc.key = httpsboot.WindowKey(newer.Key())
	fw.onPost = func() { r.runner.Store.Raise(device, 2) }
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || !slices.Equal(resets, []string{"On"}) || r.bmc.power() != "On" {
		t.Fatalf("%+v after resets %v", result, resets)
	}
	if opens, _ := r.endpoint.counts(); opens != 0 {
		t.Fatal("a window was opened")
	}
	fw.onPost = nil
	r.work = newer
	result, _ = r.run(t)
	_, resets = r.bootRequests()
	if result.Phase != ops.PhaseSucceeded || !slices.Equal(resets, []string{"On", "GracefulShutdown", "ForceOff", "On", "On"}) {
		t.Fatalf("the newer operation: %+v after resets %v", result, resets)
	}
}

// The burn-in prepares the firmware the same way, and its evidence keeps
// the steps custody requires.
func TestHTTPSBurnInPreparesTheFirmware(t *testing.T) {
	r := newBurnInTest(t)
	r.bmc.likeCX171()
	fw := newFakeFirmware(t)
	r.bmc.fw = fw
	r.worker.Boot.FirmwareApply = 2 * time.Second
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed {
		t.Fatalf("%+v", result)
	}
	if setting, option, posts, _ := fw.state(r.bmc.diagBMC); setting != fwEnabled || !option || posts != 2 {
		t.Fatalf("setting %s, option %v, %d power-on self tests", setting, option, posts)
	}
	if !strings.HasPrefix(result.Message, `Fleet turned on the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006)`) {
		t.Fatalf("message %q", result.Message)
	}
}

// The diagnostic changes no firmware setting: on firmware with HTTP boot
// off it refuses before its first effect and names the reason.
func TestHTTPSBootDiagnosticRefusesFirmwareWithoutHTTPBoot(t *testing.T) {
	r := newDiagRun(t)
	r.bmc.fw = newFakeFirmware(t)
	result, err := r.runner.Run(context.Background(), r.work)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the firmware lists no UEFI HTTP boot over IPv4 for the server's NICs") {
		t.Fatalf("%+v", result)
	}
	if patches, resets := r.bmc.counts(); patches != 0 || len(resets) != 0 {
		t.Fatalf("%d patches, resets %v", patches, resets)
	}
}

func editRegistry(data []byte, edit func(attributes []map[string]any) []map[string]any) []byte {
	var doc map[string]any
	json.Unmarshal(data, &doc)
	entries := doc["RegistryEntries"].(map[string]any)
	var attributes []map[string]any
	for _, a := range entries["Attributes"].([]any) {
		attributes = append(attributes, a.(map[string]any))
	}
	entries["Attributes"] = edit(attributes)
	out, _ := json.Marshal(doc)
	return out
}

func registryWithout(data []byte, name string) []byte {
	return editRegistry(data, func(attributes []map[string]any) []map[string]any {
		return slices.DeleteFunc(attributes, func(a map[string]any) bool { return a["AttributeName"] == name })
	})
}

func registryWithTwin(data []byte) []byte {
	return editRegistry(data, func(attributes []map[string]any) []map[string]any {
		return append(attributes, map[string]any{"AttributeName": "OEM042", "DisplayName": "UEFI HTTP Boot (IPv4)", "Type": "Boolean"})
	})
}

func registryReadOnly(data []byte) []byte {
	return editRegistry(data, func(attributes []map[string]any) []map[string]any {
		for _, a := range attributes {
			if a["AttributeName"] == fwAttribute {
				a["ReadOnly"] = true
			}
		}
		return attributes
	})
}
