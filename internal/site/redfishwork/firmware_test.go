package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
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
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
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
// with IPv4 HTTP Support at its factory Disabled, as one was seen to behave.
// A write to the BIOS settings object stays pending. A normal power on, one
// with no one-time BiosSetup boot, runs two power-on self tests: the BIOS
// reports its settings to the BMC after the first, and after the second it
// applies the pending values, reports again and rebuilds BootOptions,
// listing the HTTP boot option only when the setting is on. A power on into
// firmware setup consumes the override and reports nothing. A power off
// before a report stops it. The self tests advance one step per read of the
// BootOptions, which every round of a wait makes, while the server is on,
// not with time, so what a wait sees does not depend on how fast the
// machine runs. Every field is read and written under the diagBMC's lock.
type fakeFirmware struct {
	current, pending map[string]json.RawMessage
	// option is whether the last applying power-on self test listed the
	// HTTP boot option. incomplete is a boot certificate the BMC holds that
	// firmware has not taken.
	option, incomplete bool
	// etag is the settings object's, biosETag the current attributes'. A
	// report changes biosETag.
	etag, biosETag int
	// posts counts power ons and reports the BIOS's reports to the BMC.
	posts, reports int
	// writes are the BIOS settings PATCH bodies the BMC took.
	writes []map[string]any
	// rejectWrite answers every BIOS PATCH with this status, nothing applied.
	rejectWrite int
	// registry is the attribute registry served; nil serves none.
	registry []byte
	// noOption keeps the HTTP boot option from appearing even with the
	// setting on, as with a NIC that offers no UEFI HTTP boot.
	noOption bool
	// noPaths serves every boot option without its UefiDevicePath, as a BMC
	// that sometimes lists them bare does.
	noPaths bool
	// otherPending is another attribute with a pending change.
	otherPending bool
	// onPost runs, under the lock, at each power on, and onApply after the
	// BIOS applied the pending values.
	onPost, onApply func()
	// stuckIncomplete keeps the boot certificates out of sync through every
	// power-on self test.
	stuckIncomplete bool
	// onRegistry runs, under the lock, before the registry is served.
	onRegistry func()
	// silent keeps the BIOS from reporting at all, as a boot into firmware
	// setup does. discard has it report and drop the pending write, and
	// stall report and leave it pending. optionFirst lists the HTTP boot
	// option at the first report, before the setting reads applied.
	silent, discard, stall, optionFirst bool
	// reportAfter is the read of the BootOptions after a power on at which
	// the BIOS first reports; it applies at twice that.
	reportAfter int
	// outage makes the BMC answer that many requests with 503 from the
	// first report, as when it restarts itself. down is set while it does,
	// and downFor counts the requests left.
	outage  int
	down    bool
	downFor int
	// selfTest is the power on in progress, as post set it up.
	selfTest selfTest
	// boot counts power ons, so a report scheduled for an earlier one is
	// dropped.
	boot int
	// writeHook runs, under the lock, after a BIOS PATCH the BMC took.
	writeHook func()
	// onSystem runs, under the lock, on each System document served.
	onSystem    func(doc, boot map[string]any)
	liveWhileOn bool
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
	return &fakeFirmware{current: current, pending: clone(current), etag: 100, biosETag: 1, reportAfter: 2, registry: readFixture(t, "ami-bios-registry-network-stack.json")}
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

// post starts the power-on self tests of a power on. The caller holds the
// lock.
func (f *fakeFirmware) post(d *diagBMC) {
	f.posts++
	f.boot++
	boot := f.boot
	setup := d.enabled == "Once" && d.target == "BiosSetup"
	if setup {
		d.set("Disabled", "BiosSetup", nil)
	}
	if f.onPost != nil {
		f.onPost()
	}
	f.selfTest = selfTest{boot: boot, report: f.reportAfter, outage: f.outage, silent: setup || f.silent}
}

// selfTest is one power on's script: the read of the BootOptions at which
// the BIOS reports, the outage that starts there, and whether it reports at
// all.
type selfTest struct {
	boot, reads, report, outage int
	silent                      bool
}

// tick advances the power on in progress by one read of the BootOptions. A
// server that is off, or on from another power on, advances nothing. The
// caller holds the lock.
func (f *fakeFirmware) tick(d *diagBMC) {
	run := &f.selfTest
	if run.boot == 0 || run.boot != f.boot {
		return
	}
	d.lab.mu.Lock()
	on := d.power == "On"
	d.lab.mu.Unlock()
	if !on {
		return
	}
	run.reads++
	if run.outage > 0 && run.reads == run.report {
		f.down, f.downFor = true, run.outage
	}
	switch {
	case run.silent:
	case run.reads == run.report:
		f.reports++
		f.biosETag++
		if f.optionFirst {
			f.option = true
		}
	case run.reads == 2*run.report:
		f.reports++
		f.biosETag++
		if f.stall {
			return
		}
		if f.discard {
			f.pending = clone(f.current)
		}
		for name, value := range f.pending {
			f.current[name] = value
		}
		f.option = string(f.current[fwAttribute]) == fwEnabled && !f.noOption
		if !f.stuckIncomplete {
			f.incomplete = false
		}
		if f.onApply != nil {
			f.onApply()
		}
	}
}

// finish runs the power on in progress to its end, as the reads of a worker
// that stopped watching it would have.
func (f *fakeFirmware) finish(d *diagBMC) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for range 2 * f.selfTest.report {
		f.tick(d)
	}
	f.down, f.downFor = false, 0
}

// system adds the Bios and BootOptions links and the override targets the
// CX171-S4056 offers to the System. The caller holds the lock.
func (f *fakeFirmware) system(doc, boot map[string]any) {
	doc["Bios"] = map[string]string{"@odata.id": systemPath + "/Bios"}
	boot["BootOptions"] = map[string]string{"@odata.id": systemPath + "/BootOptions"}
	boot["BootSourceOverrideTarget@Redfish.AllowableValues"] = []string{"None", "Pxe", "Hdd", "UefiHttp", "BiosSetup"}
	if f.onSystem != nil {
		f.onSystem(doc, boot)
	}
}

// serve answers the firmware's resources and reports whether it did.
func (f *fakeFirmware) serve(d *diagBMC, w http.ResponseWriter, r *http.Request) bool {
	p := strings.TrimSuffix(r.URL.Path, "/")
	d.mu.Lock()
	if r.Method == http.MethodGet && p == systemPath+"/BootOptions" {
		f.tick(d)
	}
	down := f.down
	if down && f.downFor > 0 {
		if f.downFor--; f.downFor == 0 {
			f.down = false
		}
	}
	d.mu.Unlock()
	if down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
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
			if f.writeHook != nil {
				f.writeHook()
			}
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
	current := clone(f.current)
	d.lab.mu.Lock()
	if f.liveWhileOn && d.power == "On" {
		current["NWSK010"] = json.RawMessage(`"NWSK010Live"`)
	}
	d.lab.mu.Unlock()
	docs := map[string]any{
		systemPath + "/Bios": map[string]any{"@odata.id": systemPath + "/Bios", "@odata.etag": `"` + strconv.Itoa(f.biosETag) + `"`, "AttributeRegistry": fwRegistry, "Attributes": current,
			"@Redfish.Settings": map[string]any{"SettingsObject": map[string]string{"@odata.id": systemPath + "/Bios/SD"}}},
		systemPath + "/Bios/SD":  map[string]any{"@odata.id": systemPath + "/Bios/SD", "@odata.etag": `"` + strconv.Itoa(f.etag) + `"`, "AttributeRegistry": fwRegistry, "Attributes": pending},
		"/redfish/v1/Registries": map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/Registries/" + fwRegistry}}},
		"/redfish/v1/Registries/" + fwRegistry: map[string]any{"Id": fwRegistry, "Registry": fwRegistry,
			"Location": []any{map[string]string{"Language": "en-US", "Uri": "/redfish/v1/Registries/BiosAttributeRegistry378MS.en-US.0.24.0.json"}}},
	}
	members := []any{}
	for _, member := range options.Members {
		if f.noPaths {
			delete(member, "UefiDevicePath")
		}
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

// state reads the firmware: the setting's current value, whether the HTTP
// boot option is listed, the power ons and the BIOS writes the BMC took.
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
	r.clock = stepClock(firmwareTick)
	r.worker.Now = r.clock
	r.runner.Holds = &site.MemoryHolds{}
	r.restartSite()
	return r, fw
}

// firmwareTick is how far the firmware tests' clock moves at each reading:
// the 2-second wait passes after about 200 polls and a 300ms one after 30,
// however slowly the machine runs. The journal is stamped on the same clock.
const firmwareTick = 10 * time.Millisecond

func TestHTTPSInstallPreparesTheFirmware(t *testing.T) {
	r, fw := newFirmwareRun(t)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.FirstBoot == nil {
		t.Fatalf("%+v", result)
	}
	setting, option, posts, writes := fw.state(r.bmc.diagBMC)
	if setting != fwEnabled || !option || posts != 3 || writes != 1 {
		t.Fatalf("setting %s, option %v, %d power ons, %d BIOS writes", setting, option, posts, writes)
	}
	body, _ := json.Marshal(fw.writes[0])
	if string(body) != `{"Attributes":{"NWSK006":"NWSK006Enabled"}}` {
		t.Fatalf("BIOS write %s", body)
	}
	patches, resets := r.bootRequests()
	// Only the HTTP boot arm and its restore: nothing arms a boot into
	// firmware setup.
	if len(patches) != 2 || string(patches[0]["BootSourceOverrideTarget"]) != `"UefiHttp"` {
		t.Fatalf("patches %v", patches)
	}
	if !slices.Equal(resets, []string{"On", "ForceOff", "On", "On"}) {
		t.Fatalf("resets %v", resets)
	}
	steps := installFlow.firmware
	want := append([]string{steps.plan, steps.enable, steps.applyOn, steps.applyOff}, HTTPSInstallSteps...)
	if journal := r.journal(t); !slices.Equal(journal, want) {
		t.Fatalf("journal %v", journal)
	}
	if !strings.HasPrefix(result.Message, `Fleet turned on the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006), from NWSK006Disabled to NWSK006Enabled, and left it on; `+
		`it powered the server on once with no boot override for its firmware to apply the setting, and off again, before the install`) {
		t.Fatalf("message %q", result.Message)
	}
}

func TestHTTPSInstallPreparesTheFirmwareWithADisabledOverride(t *testing.T) {
	for _, target := range []string{"Cd", "Pxe", "Hdd"} {
		for name, after := range map[string]string{"kept": target, "reset to None": "None", "reset to empty": ""} {
			t.Run(target+" "+name, func(t *testing.T) {
				r, fw := newFirmwareRun(t)
				r.bmc.set("Disabled", target, nil)
				fw.onPost = func() {
					if fw.posts == 1 {
						r.bmc.set("Disabled", after, nil)
					}
				}
				result, _ := r.run(t)
				if result.Phase != ops.PhaseSucceeded {
					t.Fatalf("%+v", result)
				}
				if setting, _, posts, _ := fw.state(r.bmc.diagBMC); setting != fwEnabled || posts != 3 {
					t.Fatalf("setting %s after %d power ons", setting, posts)
				}
				if patches, _ := r.bootRequests(); len(patches) != 2 || !r.restored() {
					t.Fatalf("patches %v", patches)
				}
			})
		}
	}
}

// A server whose BMC reports a boot certificate firmware has not taken is
// powered on once for firmware to take it, and nothing is written to its
// BIOS.
func TestHTTPSInstallCyclesForAnIncompleteCertificate(t *testing.T) {
	r, fw := newFirmwareRun(t)
	fw.current[fwAttribute], fw.pending[fwAttribute], fw.option, fw.incomplete = json.RawMessage(fwEnabled), json.RawMessage(fwEnabled), true, true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	_, _, posts, writes := fw.state(r.bmc.diagBMC)
	r.bmc.mu.Lock()
	incomplete := fw.incomplete
	r.bmc.mu.Unlock()
	if posts != 3 || writes != 0 || incomplete {
		t.Fatalf("%d power ons, %d BIOS writes", posts, writes)
	}
	if result.Message != "It powered the server on once with no boot override for its firmware to apply the setting, and off again, before the install" {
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
// incomplete once enrolled enrolls it before the power on that applies the
// setting, so the one power on takes it, before the window opens.
func TestHTTPSInstallEnrollsBeforeTheCycle(t *testing.T) {
	r, fw := newFirmwareRun(t)
	r.bmc.certificate, r.bmc.requireOwner = false, true
	r.bmc.onEnroll = func() {
		r.bmc.mu.Lock()
		fw.incomplete = true
		r.bmc.mu.Unlock()
	}
	opensAtPost := -1
	fw.onPost = func() {
		if opensAtPost < 0 {
			opensAtPost = r.endpoint.opens
		}
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded || len(r.enrollments()) != 2 || opensAtPost != 0 {
		t.Fatalf("%+v, %d enrollments, %d window opens at the first power on", result, len(r.enrollments()), opensAtPost)
	}
}

// Every refusal comes before the first write: nothing is sent to the BMC,
// no window is opened, and the message names the firmware setting.
func TestHTTPSInstallRefusesUnpreparableFirmware(t *testing.T) {
	another := func(changes string) string {
		return "another change to the BIOS settings is pending, and the power-on self test that prepares the firmware would apply it: " + changes +
			". Discard each pending change on the BMC, or set it back to its current value, before an HTTPS installation. Nothing was sent"
	}
	const otherChange = `NWSK001 currently "NWSK001Enabled", pending "NWSK001Disabled"`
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
		"a value outside the registry": {func(_ *installRun, f *fakeFirmware) { f.current[fwAttribute] = json.RawMessage(`"NWSK006Value3"`) }, custody.ReasonTargetUnsupported,
			`the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006) holds "NWSK006Value3", which is not among the values the BMC's BIOS attribute registry allows for it, so the BMC may refuse a write of the setting. Reset the BIOS settings to their defaults, which Fleet does not do, then try again. Nothing was sent`},
		"an unsafe value outside the registry": {func(_ *installRun, f *fakeFirmware) { f.current[fwAttribute] = json.RawMessage(`"<b>"`) }, custody.ReasonTargetUnsupported,
			`the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006) holds a value Fleet does not repeat, which is not among the values the BMC's BIOS attribute registry allows for it, so the BMC may refuse a write of the setting. Reset the BIOS settings to their defaults, which Fleet does not do, then try again. Nothing was sent`},
		"no ForceOff": {func(r *installRun, _ *fakeFirmware) { r.bmc.resetTypes = []string{"On", "GracefulShutdown"} }, custody.ReasonTargetUnsupported,
			"the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings; the BMC offers no ForceOff to stop the server as soon as the power-on self test that applies it is done. Nothing was sent"},
		"another change pending": {func(_ *installRun, f *fakeFirmware) { f.otherPending = true }, custody.ReasonTargetUnsupported, another(otherChange)},
		"a write of another value pending": {func(_ *installRun, f *fakeFirmware) { f.pending[fwAttribute] = json.RawMessage(`"NWSK006Other"`) }, custody.ReasonTargetUnsupported,
			another(`NWSK006 currently "NWSK006Disabled", pending a value the registry does not list in that form`)},
		"its own write pending beside another": {func(_ *installRun, f *fakeFirmware) {
			f.pending[fwAttribute], f.otherPending = json.RawMessage(fwEnabled), true
		}, custody.ReasonTargetUnsupported, another(otherChange)},
		"a change pending once planned": {func(_ *installRun, f *fakeFirmware) { f.onRegistry = func() { f.otherPending = true } }, custody.ReasonTargetUnsupported,
			`the BIOS settings changed after they were read, or another change to them is pending; the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006) was not written`},
		"a person's one-time setup boot": {func(r *installRun, _ *fakeFirmware) { r.bmc.set("Once", "BiosSetup", nil) }, custody.ReasonTargetUnsupported,
			"another boot override or HTTP boot URI is pending"},
		"a person's consumed setup boot": {func(r *installRun, _ *fakeFirmware) { r.bmc.set("Disabled", "BiosSetup", nil) }, custody.ReasonTargetUnsupported,
			"another boot override or HTTP boot URI is pending"},
		"deadline": {func(r *installRun, _ *fakeFirmware) { r.work.Deadline = time.Now().Add(15 * time.Minute) }, custody.ReasonDeadlineExceeded,
			"the operation's deadline leaves too little time to prepare the server's firmware for HTTP boot and then boot it; nothing was sent"},
		"write rejected": {func(_ *installRun, f *fakeFirmware) { f.rejectWrite = http.StatusBadRequest }, custody.ReasonTargetUnsupported,
			`the BMC rejected the write of the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006); nothing was applied. Turn it on in the BIOS setup by hand`},
	} {
		t.Run(name, func(t *testing.T) {
			r, fw := newFirmwareRun(t)
			test.change(r, fw)
			before := string(fw.current[fwAttribute])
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
			if setting, _, posts, _ := fw.state(r.bmc.diagBMC); setting != before || posts != 0 {
				t.Fatalf("setting %s after %d power ons", setting, posts)
			}
		})
	}
}

func TestOtherPendingNamesTheChanges(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	typed := func(types map[string]string, allowed ...string) *redfish.BiosRegistry {
		registry := &redfish.BiosRegistry{}
		var values []redfish.BiosValue
		for _, value := range allowed {
			values = append(values, redfish.BiosValue{Name: value})
		}
		for name, kind := range types {
			registry.Attributes = append(registry.Attributes, redfish.BiosAttribute{Name: name, Type: kind, Values: values})
		}
		return registry
	}
	message := func(bios redfish.Bios, registry *redfish.BiosRegistry, own string, ownValue json.RawMessage) string {
		var refusal *custody.Refusal
		if !errors.As(HTTPSInstall{}.otherPending(bios, registry, own, ownValue), &refusal) || refusal.Reason != ReasonUnsupportedTarget {
			t.Fatalf("%v", refusal)
		}
		return refusal.Message
	}
	const prefix = "another change to the BIOS settings is pending, and the power-on self test that prepares the firmware would apply it: "
	const suffix = ". Discard each pending change on the BMC, or set it back to its current value, before an HTTPS installation. Nothing was sent"

	bios := redfish.Bios{
		Attributes: map[string]json.RawMessage{"A1": raw(`"Off"`), "A2": raw(`3`), "A3": raw(`"x"`), "A4": raw(`"` + strings.Repeat("v", 65) + `"`), "A5": raw(`"y"`), "A6": raw(`"same"`), "B\"x": raw(`"1"`)},
		Pending:    map[string]json.RawMessage{"A1": raw(`"On"`), "A2": raw(`4`), "A3": raw(`"<script>"`), "A4": raw(`null`), "A5": raw(`"z"`), "A6": raw(`"same"`), "A0": raw(`true`), "B\"x": raw(`"2"`)},
	}
	registry := typed(map[string]string{"A0": "Boolean", "A1": "Enumeration", "A2": "Integer", "A3": "Enumeration", "A4": "Enumeration", "A5": "Enumeration"}, "On", "Off", "x", "y", "z", "<script>")
	if got, want := message(bios, registry, "", nil), prefix+
		`A0 absent from the current attributes, pending true; A1 currently "Off", pending "On"; A2; A3 currently "x", pending a value Fleet does not repeat; 3 more`+suffix; got != want {
		t.Fatalf("message %q\nwant    %q", got, want)
	}
	if got, want := message(bios, nil, "", nil), prefix+"A0; A1; A2; A3; 3 more"+suffix; got != want {
		t.Fatalf("without a registry, message %q\nwant    %q", got, want)
	}
	if got := message(redfish.Bios{Attributes: map[string]json.RawMessage{"A4": raw(`"x"`)}, Pending: map[string]json.RawMessage{"A4": raw(`null`)}}, registry, "", nil); !strings.Contains(got, `A4 currently "x", pending null.`) {
		t.Fatalf("a null pending value reads %q", got)
	}
	if got := message(redfish.Bios{Attributes: map[string]json.RawMessage{}, Pending: map[string]json.RawMessage{"B\"x": raw(`"2"`)}}, nil, "", nil); got != prefix+"an attribute Fleet does not name"+suffix {
		t.Fatalf("message %q", got)
	}

	secrets := redfish.Bios{
		Attributes: map[string]json.RawMessage{"AdminPassword": raw(`""`), "IscsiChapSecret": raw(`""`), "Label": raw(`"old"`), "NetKeyMode": raw(`"A"`)},
		Pending:    map[string]json.RawMessage{"AdminPassword": raw(`"Hunter2Secret99"`), "IscsiChapSecret": raw(`"ChapS3cretValue"`), "Label": raw(`"Hunter2Label"`), "NetKeyMode": raw(`"B"`)},
	}
	got := message(secrets, typed(map[string]string{"AdminPassword": "Password", "IscsiChapSecret": "Enumeration", "Label": "String", "NetKeyMode": "Enumeration"}, "", "A", "B", "ChapS3cretValue"), "", nil)
	if want := prefix + "AdminPassword; IscsiChapSecret; Label; NetKeyMode" + suffix; got != want {
		t.Fatalf("message %q\nwant    %q", got, want)
	}

	own := redfish.Bios{Attributes: map[string]json.RawMessage{"A1": raw(`"Off"`), "OWN": raw(`"Disabled"`)}, Pending: map[string]json.RawMessage{"A1": raw(`"On"`), "OWN": raw(`"Enabled"`)}}
	if got, want := message(own, typed(map[string]string{"A1": "Enumeration", "OWN": "Enumeration"}, "On", "Off", "Enabled", "Disabled"), "OWN", raw(`"Enabled"`)), prefix+`A1 currently "Off", pending "On"`+suffix; got != want {
		t.Fatalf("with Fleet's own write, message %q\nwant    %q", got, want)
	}

	outside := redfish.Bios{
		Attributes: map[string]json.RawMessage{"BootCode": raw(`1234`), "Flag": raw(`false`), "Mode": raw(`"Hunter2Secret99"`), "Speed": raw(`"Auto"`)},
		Pending:    map[string]json.RawMessage{"BootCode": raw(`987654`), "Flag": raw(`"Hunter2Flag"`), "Mode": raw(`"S3cretOutOfRange"`), "Speed": raw(`4321`)},
	}
	if got, want := message(outside, typed(map[string]string{"BootCode": "Integer", "Flag": "Boolean", "Mode": "Enumeration", "Speed": "Enumeration"}, "Auto"), "", nil), prefix+
		`BootCode; Flag currently false, pending a value the registry does not list in that form; Mode currently a value the registry does not list in that form, pending a value the registry does not list in that form; Speed currently "Auto", pending a value the registry does not list in that form`+suffix; got != want {
		t.Fatalf("message %q\nwant    %q", got, want)
	}

	forms := &redfish.BiosRegistry{Attributes: []redfish.BiosAttribute{
		{Name: "Flag", Type: "Boolean"},
		{Name: "Mode", Type: "Enumeration", Values: []redfish.BiosValue{{Name: "Mode0", DisplayName: "Auto"}, {Name: "1", DisplayName: "Manual"}}},
	}}
	for _, test := range []struct{ attribute, current, pending, want string }{
		{"Mode", `"Auto"`, `"Manual"`, `Mode currently "Auto", pending "Manual"`},
		{"Mode", `"Mode0"`, `"1"`, `Mode currently "Mode0", pending "1"`},
		{"Mode", `"Auto"`, `"auto"`, `Mode currently "Auto", pending a value the registry does not list in that form`},
		{"Mode", `"Auto"`, `1`, `Mode currently "Auto", pending a value the registry does not list in that form`},
		{"Flag", `false`, `"true"`, `Flag currently false, pending a value the registry does not list in that form`},
	} {
		bios := redfish.Bios{Attributes: map[string]json.RawMessage{test.attribute: raw(test.current)}, Pending: map[string]json.RawMessage{test.attribute: raw(test.pending)}}
		if got, want := message(bios, forms, "", nil), prefix+test.want+suffix; got != want {
			t.Fatalf("message %q\nwant    %q", got, want)
		}
	}
}

func TestOtherPendingFitsTheResultMessage(t *testing.T) {
	long := func(c string) string { return strings.Repeat(c, 64) }
	bios := redfish.Bios{Attributes: map[string]json.RawMessage{}, Pending: map[string]json.RawMessage{}}
	registry := &redfish.BiosRegistry{}
	for _, c := range []string{"a", "b", "c", "d", "e", "f"} {
		name := long(c)
		bios.Attributes[name] = json.RawMessage(`"` + long("x") + `"`)
		bios.Pending[name] = json.RawMessage(`"` + long("y") + `"`)
		registry.Attributes = append(registry.Attributes, redfish.BiosAttribute{Name: name, Type: "Enumeration", Values: []redfish.BiosValue{{Name: long("x")}, {Name: long("y")}}})
	}
	for _, flow := range []HTTPSInstall{{}, {flow: &burnInFlow}} {
		var refusal *custody.Refusal
		if !errors.As(flow.otherPending(bios, registry, "", nil), &refusal) || len(refusal.Message) > 1024 || !strings.Contains(refusal.Message, " more. ") {
			t.Fatalf("%d characters: %q", len(refusal.Message), refusal.Message)
		}
	}
}

// When the wait ends without the firmware ready, the message says what the
// BMC showed, the server is forced off, no window is opened, and the
// message names what Fleet changed and did not undo.
func TestHTTPSInstallFirmwareNotReady(t *testing.T) {
	const after = "the server ran for 300ms after its power on with no boot override, and "
	const setting = `the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006)`
	for name, test := range map[string]struct {
		change  func(*fakeFirmware)
		message string
	}{
		"the BIOS reported nothing": {func(f *fakeFirmware) { f.silent = true },
			after + "its BIOS reported nothing to the BMC: " + setting + " is still pending, not applied"},
		"the BIOS reported nothing and the BMC was down": {func(f *fakeFirmware) { f.silent, f.outage = true, 6 },
			after + "its BIOS reported nothing to the BMC: " + setting + " is still pending, not applied; the BMC could not be read in "},
		"the BIOS reported and left the write pending": {func(f *fakeFirmware) { f.stall = true },
			after + "its BIOS reported to the BMC while " + setting + " stayed pending, not applied"},
		"the BIOS dropped the write": {func(f *fakeFirmware) { f.discard = true },
			after + "its BIOS reported to the BMC with " + setting + " still reading NWSK006Disabled, not enabled"},
		"no option": {func(f *fakeFirmware) { f.noOption = true },
			after + setting + " reads applied, but the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so it cannot boot the loader over HTTPS. Check that its network stack is on and the NIC offers UEFI HTTP boot"},
		"certificates never in sync": {func(f *fakeFirmware) { f.incomplete, f.stuckIncomplete = true, true },
			after + "the BMC still reports its boot certificates out of sync with the firmware (CertificateDataIncomplete), so firmware may not trust the boot root"},
	} {
		t.Run(name, func(t *testing.T) {
			r, fw := newFirmwareRun(t)
			test.change(fw)
			r.worker.FirmwareApply = 300 * time.Millisecond
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported || !slices.Equal(resets, []string{"On", "ForceOff"}) || r.bmc.power() != "Off" {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if !strings.HasPrefix(result.Message, test.message) {
				t.Fatalf("message %q\nwant    %q", result.Message, test.message)
			}
			if !strings.HasSuffix(result.Message, "the server was powered off again; the worker turned on "+setting+", from NWSK006Disabled to NWSK006Enabled and powered the server on once with no boot override "+
				"for its firmware to apply the setting before failing, and that is not undone") {
				t.Fatalf("message %q", result.Message)
			}
			if opens, _ := r.endpoint.counts(); opens != 0 {
				t.Fatal("a window was opened")
			}
		})
	}
}

func TestHTTPSInstallHoldsNothingForAServerLeftOn(t *testing.T) {
	r, fw := newFirmwareRun(t)
	r.worker.FirmwareApply = 300 * time.Millisecond
	fw.silent = true
	var once sync.Once
	fw.onSystem = func(_, _ map[string]any) {
		if r.stepState(installFlow.firmware.applyOn) == site.StepDone {
			once.Do(func() { r.bmc.set("Once", "BiosSetup", nil) })
		}
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || r.bmc.power() != "On" || !strings.Contains(result.Message, "boot override Fleet did not arm") {
		t.Fatalf("%+v", result)
	}
	if held, found, err := r.runner.Holds.Held(context.Background(), device, firmwareHold); err != nil || found {
		t.Fatalf("a hold was recorded for a server left on: %+v %v", held, err)
	}
}

func TestHTTPSInstallHoldsASettingThatDidNotApply(t *testing.T) {
	const held = "Fleet powers the server on for it again only once the server's BIOS settings change"
	for name, change := range map[string]func(*fakeFirmware){
		"still pending": func(fw *fakeFirmware) { fw.silent = true },
		"dropped":       func(fw *fakeFirmware) { fw.discard = true },
		"no option":     func(fw *fakeFirmware) { fw.noOption = true },
	} {
		for _, restart := range []bool{false, true} {
			t.Run(name+" restart="+strconv.FormatBool(restart), func(t *testing.T) {
				testHoldsASettingThatDidNotApply(t, change, restart, held)
			})
		}
	}
}

func testHoldsASettingThatDidNotApply(t *testing.T, change func(*fakeFirmware), restart bool, held string) {
	r, fw := newFirmwareRun(t)
	r.worker.FirmwareApply = 300 * time.Millisecond
	change(fw)
	fw.liveWhileOn = true
	if result, _ := r.run(t); result.Phase != ops.PhaseFailed {
		t.Fatalf("%+v", result)
	}
	hold, found, err := r.runner.Holds.Held(context.Background(), device, firmwareHold)
	if err != nil || !found || hold.Setting != "NWSK006" || hold.Digest == "" || hold.Since.IsZero() || !strings.Contains(hold.Message, held) {
		t.Fatalf("hold %+v found %v: %v", hold, found, err)
	}
	if restart {
		r.restartSite()
	}
	next := func(fence int64) custody.SiteResult {
		t.Helper()
		newer := assignment(r.bmc.lab, "DeviceInstallation", "staff", fence, r.spec)
		newer.Snapshot, newer.Deadline = r.work.Snapshot, r.work.Deadline
		r.bmc.mu.Lock()
		r.bmc.key = httpsboot.WindowKey(newer.Key())
		r.bmc.mu.Unlock()
		if err := r.runner.Store.Raise(device, fence); err != nil {
			t.Fatal(err)
		}
		r.work = newer
		result, _ := r.run(t)
		return result
	}
	_, before := r.bootRequests()
	_, _, posts, writes := fw.state(r.bmc.diagBMC)
	result := next(2)
	_, resets := r.bootRequests()
	_, _, postsAfter, writesAfter := fw.state(r.bmc.diagBMC)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported || !strings.Contains(result.Message, held) || !slices.Equal(resets, before) || postsAfter != posts || writesAfter != writes {
		t.Fatalf("%+v after resets %v, %d power ons, %d BIOS writes", result, resets, postsAfter, writesAfter)
	}
	r.bmc.mu.Lock()
	fw.silent, fw.discard, fw.noOption = false, false, false
	fw.current["NWSK001"] = json.RawMessage(`"NWSK001Disabled"`)
	fw.pending = clone(fw.current)
	r.bmc.mu.Unlock()
	if result := next(3); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("after the BIOS settings changed: %+v", result)
	}
	if hold, found, err := r.runner.Holds.Held(context.Background(), device, firmwareHold); err != nil || found {
		t.Fatalf("the hold outlived a preparation that succeeded: %+v %v", hold, err)
	}
}

// stepState is the last journaled state of the run's step, or "" when it
// is not journaled.
func (r *installRun) stepState(name string) site.StepState {
	entries, _ := r.runner.Store.Journal(device)
	var state site.StepState
	for _, entry := range entries {
		if entry.Operation == r.work.Key() && entry.Step == name {
			state = entry.State
		}
	}
	return state
}

// intoSetup leaves the server on in firmware setup, as a person does. The
// caller holds the lock.
func (r *installRun) intoSetup() {
	r.bmc.set("Disabled", "BiosSetup", nil)
	r.bmc.lab.mu.Lock()
	r.bmc.lab.power = "On"
	r.bmc.lab.mu.Unlock()
}

// A person who boots the server into firmware setup after the plan read the
// boot settings stops the preparation before the power off: nothing more is
// sent, on a first run and on a resumed one.
func TestHTTPSInstallFirmwareRereadsBeforeThePowerOff(t *testing.T) {
	const refusal = "the boot settings changed after they were read, as when a person boots the server into firmware setup; nothing more was sent"
	t.Run("first run", func(t *testing.T) {
		r, fw := newFirmwareRun(t)
		fw.writeHook = r.intoSetup
		result, _ := r.run(t)
		_, resets := r.bootRequests()
		if result.Phase != ops.PhaseFailed || len(resets) != 0 || r.bmc.power() != "On" || !strings.HasPrefix(result.Message, refusal) {
			t.Fatalf("%+v after resets %v", result, resets)
		}
	})
	t.Run("resumed", func(t *testing.T) {
		r, fw := newFirmwareRun(t)
		ctx, cancel := context.WithCancel(context.Background())
		var once sync.Once
		fw.writeHook = func() { once.Do(cancel) }
		if _, err := r.runWith(ctx); err == nil {
			t.Fatal("a stopped worker stored a result")
		}
		r.bmc.mu.Lock()
		fw.writeHook = nil
		r.intoSetup()
		r.bmc.mu.Unlock()
		result, _ := r.run(t)
		_, resets := r.bootRequests()
		if result.Phase != ops.PhaseFailed || len(resets) != 0 || r.bmc.power() != "On" || !strings.HasPrefix(result.Message, refusal) {
			t.Fatalf("%+v after resets %v", result, resets)
		}
	})
}

// A server that reads on, or whose boot settings changed, when the power on
// that applies the setting is about to be sent refuses it, and the failure
// does not power off a server the worker never powered on.
func TestHTTPSInstallFirmwarePowerOnRereadsTheBootSettings(t *testing.T) {
	for name, change := range map[string]func(r *installRun, doc, boot map[string]any){
		"powered on": func(r *installRun, doc, _ map[string]any) {
			r.bmc.lab.mu.Lock()
			r.bmc.lab.power = "On"
			r.bmc.lab.mu.Unlock()
			doc["PowerState"] = "On"
		},
		"override armed": func(r *installRun, _, boot map[string]any) {
			r.bmc.set("Once", "Pxe", nil)
			boot["BootSourceOverrideEnabled"], boot["BootSourceOverrideTarget"] = "Once", "Pxe"
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, fw := newFirmwareRun(t)
			var once sync.Once
			fw.onSystem = func(doc, boot map[string]any) {
				if r.stepState(installFlow.firmware.applyOn) == site.StepIntended {
					once.Do(func() { change(r, doc, boot) })
				}
			}
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || len(resets) != 0 || !strings.HasPrefix(result.Message, "the boot settings changed, a boot override was armed or the server powered on after they were read") {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if name == "powered on" && r.bmc.power() != "On" {
				t.Fatal("the failure powered off a server the worker never powered on")
			}
			if strings.Contains(result.Message, "powered the server on") {
				t.Fatalf("message %q", result.Message)
			}
		})
	}
}

// A worker resumed during the wait cannot tell whether the BIOS reported
// before its first read, so it does not say the BIOS reported nothing.
func TestHTTPSInstallResumedWaitCannotTellWhetherTheBIOSReported(t *testing.T) {
	r, fw := newFirmwareRun(t)
	r.worker.FirmwareApply = 300 * time.Millisecond
	fw.silent = true
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	fw.onPost = func() { once.Do(cancel) }
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.bmc.mu.Lock()
	fw.onPost = nil
	r.bmc.mu.Unlock()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "and Fleet could not tell whether its BIOS reported to the BMC") {
		t.Fatalf("%+v", result)
	}
}

// A worker stopped between journaling the power on and sending it, whose
// server a person then left on in firmware setup, does not count the power
// on sent on resuming: it sends nothing and says only that it may have
// powered the server on.
func TestHTTPSInstallResumeAfterTheJournalOverASetupBoot(t *testing.T) {
	r, fw := newFirmwareRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	fw.onSystem = func(_, _ map[string]any) {
		if r.stepState(installFlow.firmware.applyOn) == site.StepIntended {
			once.Do(func() { fw.down = true; cancel() })
		}
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.bmc.mu.Lock()
	fw.onSystem, fw.down = nil, false
	r.intoSetup()
	r.bmc.mu.Unlock()
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || len(resets) != 0 || r.bmc.power() != "On" || !strings.Contains(result.Message, " may have powered the server on") || strings.Contains(result.Message, " and powered the server on") || !strings.HasPrefix(result.Message, "an earlier attempt journaled the power on that applies the setting") {
		t.Fatalf("%+v after resets %v", result, resets)
	}
}

// A failure after the worker powered the server off again says what the
// undo observed: a server that reads off is sent nothing, and one that reads
// on is forced off.
func TestHTTPSInstallFirmwareUndoObservesThePower(t *testing.T) {
	for name, test := range map[string]struct {
		change func(r *installRun, doc, boot map[string]any)
		resets []string
		note   string
	}{
		"reads off": {
			change: func(r *installRun, _, boot map[string]any) {
				r.bmc.set("Once", "Pxe", nil)
				boot["BootSourceOverrideEnabled"], boot["BootSourceOverrideTarget"] = "Once", "Pxe"
			},
			resets: []string{"On", "ForceOff"},
			note:   "; the server reads off; ",
		},
		"reads on": {
			change: func(r *installRun, doc, _ map[string]any) {
				r.bmc.lab.mu.Lock()
				r.bmc.lab.power = "On"
				r.bmc.lab.mu.Unlock()
				doc["PowerState"] = "On"
			},
			resets: []string{"On", "ForceOff", "ForceOff"},
			note:   "; the server read on after the worker had powered it off, perhaps powered on by a person, and was forced off; ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, fw := newFirmwareRun(t)
			var once sync.Once
			fw.onSystem = func(doc, boot map[string]any) {
				if r.stepState(installFlow.firmware.applyOff) == site.StepDone {
					once.Do(func() { test.change(r, doc, boot) })
				}
			}
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || !slices.Equal(resets, test.resets) || r.bmc.power() != "Off" || !strings.Contains(result.Message, test.note) {
				t.Fatalf("%+v after resets %v", result, resets)
			}
		})
	}
}

func TestHTTPSInstallResumedFirmwareLeavesAPersonsSetupBootOn(t *testing.T) {
	for name, test := range map[string]struct {
		stop    func(r *installRun, fw *fakeFirmware, stop func())
		setup   func(r *installRun, fw *fakeFirmware)
		message string
	}{
		"the setting applied": {
			stop:    func(_ *installRun, fw *fakeFirmware, stop func()) { fw.onApply = stop },
			setup:   func(r *installRun, _ *fakeFirmware) { r.intoSetup() },
			message: "the firmware applied the setting, and the server was not forced off after it; the server reads on with a boot override Fleet did not arm, as when a person boots it into firmware setup, and was left on",
		},
		"the setting never applies": {
			stop: func(r *installRun, fw *fakeFirmware, stop func()) {
				fw.reportAfter = 1000
				fw.onSystem = func(_, _ map[string]any) {
					if r.stepState(installFlow.firmware.applyOn) == site.StepDone {
						stop()
					}
				}
			},
			setup: func(r *installRun, fw *fakeFirmware) {
				r.bmc.set("Once", "BiosSetup", nil)
				fw.post(r.bmc.diagBMC)
			},
			message: "the server reads on with a boot override Fleet did not arm, as when a person boots it into firmware setup, and was left on",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, fw := newFirmwareRun(t)
			r.worker.FirmwareApply = 300 * time.Millisecond
			ctx, cancel := context.WithCancel(context.Background())
			var once sync.Once
			r.bmc.mu.Lock()
			test.stop(r, fw, func() { once.Do(cancel) })
			r.bmc.mu.Unlock()
			if _, err := r.runWith(ctx); err == nil {
				t.Fatal("a stopped worker stored a result")
			}
			if r.stepState(installFlow.firmware.applyOn) != site.StepDone {
				t.Fatal("the power on was not journaled done")
			}
			r.bmc.mu.Lock()
			fw.onApply, fw.onSystem, fw.reportAfter = nil, nil, 2
			test.setup(r, fw)
			r.bmc.mu.Unlock()
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || !slices.Equal(resets, []string{"On"}) || r.bmc.power() != "On" || !strings.Contains(result.Message, test.message) {
				t.Fatalf("%+v after resets %v", result, resets)
			}
		})
	}
}

// A worker stopped after it journaled the power on that applies the setting
// and before it sent it leaves the server off. Its resumption cannot tell
// whether the power on was sent and fails, sending nothing; the next
// operation applies the setting.
func TestHTTPSInstallStopBetweenJournalAndPowerOn(t *testing.T) {
	r, fw := newFirmwareRun(t)
	newer := assignment(r.bmc.lab, "DeviceInstallation", "staff", 2, r.spec)
	newer.Snapshot, newer.Deadline = r.work.Snapshot, r.work.Deadline
	r.bmc.key = httpsboot.WindowKey(newer.Key())
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	fw.onSystem = func(_, _ map[string]any) {
		if r.stepState(installFlow.firmware.applyOn) == site.StepIntended {
			once.Do(func() { fw.down = true; cancel() })
		}
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.bmc.mu.Lock()
	fw.onSystem, fw.down = nil, false
	r.bmc.mu.Unlock()
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || len(resets) != 0 || r.bmc.power() != "Off" || !strings.HasPrefix(result.Message, "an earlier attempt journaled the power on that applies the setting, and the server does not read on") {
		t.Fatalf("%+v after resets %v", result, resets)
	}
	if err := r.runner.Store.Raise(device, 2); err != nil {
		t.Fatal(err)
	}
	r.work = newer
	result, _ = r.run(t)
	_, resets = r.bootRequests()
	if result.Phase != ops.PhaseSucceeded || !slices.Equal(resets, []string{"On", "ForceOff", "On", "On"}) {
		t.Fatalf("the next operation: %+v after resets %v", result, resets)
	}
	if setting, _, _, writes := fw.state(r.bmc.diagBMC); setting != fwEnabled || writes != 1 {
		t.Fatalf("setting %s, %d BIOS writes", setting, writes)
	}
}

func TestFirmwarePlanOwnOverride(t *testing.T) {
	settings := func(enabled, target, mode string, uri redfish.URIState) redfish.BootSettings {
		return redfish.BootSettings{OverrideEnabled: enabled, OverrideTarget: target, OverrideMode: mode, URIState: uri}
	}
	var old firmwarePlan
	if err := json.Unmarshal([]byte(`{"b":"baseline","m":["02:00:00:00:00:01"]}`), &old); err != nil || old.Override != "" {
		t.Fatalf("%+v %v", old, err)
	}
	for name, test := range map[string]struct {
		plan     firmwarePlan
		settings redfish.BootSettings
		own      bool
	}{
		"unchanged":            {firmwarePlan{Override: overrideDigest("Disabled", "None")}, settings("Disabled", "None", "UEFI", redfish.URINull), true},
		"mode changed":         {firmwarePlan{Override: overrideDigest("Disabled", "None")}, settings("Disabled", "None", "Legacy", redfish.URINull), true},
		"URI state changed":    {firmwarePlan{Override: overrideDigest("Disabled", "None")}, settings("Disabled", "None", "UEFI", redfish.URIEmpty), true},
		"setup armed":          {firmwarePlan{Override: overrideDigest("Disabled", "None")}, settings("Once", "BiosSetup", "UEFI", redfish.URINull), false},
		"setup consumed":       {firmwarePlan{Override: overrideDigest("Disabled", "None")}, settings("Disabled", "BiosSetup", "UEFI", redfish.URINull), false},
		"Cd reset to None":     {firmwarePlan{Override: overrideDigest("Disabled", "Cd")}, settings("Disabled", "None", "UEFI", redfish.URINull), true},
		"Pxe reset to empty":   {firmwarePlan{Override: overrideDigest("Disabled", "Pxe")}, settings("Disabled", "", "UEFI", redfish.URINull), true},
		"Hdd, setup consumed":  {firmwarePlan{Override: overrideDigest("Disabled", "Hdd")}, settings("Disabled", "BiosSetup", "UEFI", redfish.URINull), false},
		"None armed once":      {firmwarePlan{Override: overrideDigest("Disabled", "Cd")}, settings("Once", "None", "UEFI", redfish.URINull), false},
		"old plan, cleared":    {old, settings("Disabled", "None", "Legacy", redfish.URIEmpty), true},
		"old plan, no target":  {old, settings("Disabled", "", "UEFI", redfish.URINull), true},
		"old plan, setup":      {old, settings("Disabled", "BiosSetup", "UEFI", redfish.URINull), false},
		"old plan, setup once": {old, settings("Once", "BiosSetup", "UEFI", redfish.URINull), false},
	} {
		if own := test.plan.ownOverride(test.settings); own != test.own {
			t.Errorf("%s: own %v", name, own)
		}
	}
}

// The wait counts the setting applied only once it reads enabled with
// nothing else staged for it, and counts a changed ETag or value as the BIOS
// reporting.
func TestApplyWatch(t *testing.T) {
	plan := firmwarePlan{Attribute: fwAttribute, To: json.RawMessage(fwEnabled)}
	read := func(current, pending, etag string) redfish.Bios {
		return redfish.Bios{Attributes: map[string]json.RawMessage{fwAttribute: json.RawMessage(current)}, Pending: map[string]json.RawMessage{fwAttribute: json.RawMessage(pending)}, CurrentETag: etag}
	}
	var watch applyWatch
	watch.bios(plan, read(fwDisabled, fwEnabled, "1"))
	if watch.applied || !watch.pending || watch.reported {
		t.Fatalf("first read: %+v", watch)
	}
	watch.bios(plan, read(fwDisabled, fwEnabled, "2"))
	if watch.applied || !watch.reported {
		t.Fatalf("a changed ETag: %+v", watch)
	}
	watch.bios(plan, read(fwEnabled, fwDisabled, "2"))
	if watch.applied || !watch.pending {
		t.Fatalf("enabled with another value staged: %+v", watch)
	}
	watch.bios(plan, read(fwEnabled, fwEnabled, "2"))
	if !watch.applied {
		t.Fatalf("applied: %+v", watch)
	}
	const unknown = "and Fleet could not tell whether its BIOS reported to the BMC"
	for name, test := range map[string]struct {
		watch applyWatch
		etag  string
	}{
		"no ETag":           {},
		"a late first read": {watch: applyWatch{late: true}, etag: "1"},
	} {
		watch := test.watch
		watch.bios(plan, read(fwDisabled, fwEnabled, test.etag))
		watch.bios(plan, read(fwDisabled, fwEnabled, test.etag))
		if watch.reported || watch.applied {
			t.Fatalf("%s: %+v", name, watch)
		}
		if message := (HTTPSInstall{}).applyObserved(plan, watch); !strings.Contains(message, unknown) {
			t.Fatalf("%s: %q", name, message)
		}
	}
	silent := applyWatch{}
	silent.bios(plan, read(fwDisabled, fwEnabled, "1"))
	if message := (HTTPSInstall{}).applyObserved(plan, silent); !strings.Contains(message, "and its BIOS reported nothing to the BMC") {
		t.Fatalf("an unchanged ETag: %q", message)
	}
}

// Firmware that lists the HTTP boot option before the setting reads applied
// is left on until it does.
func TestHTTPSInstallWaitsForTheSettingNotOnlyTheOption(t *testing.T) {
	r, fw := newFirmwareRun(t)
	fw.optionFirst = true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if setting, _, _, _ := fw.state(r.bmc.diagBMC); setting != fwEnabled {
		t.Fatalf("setting %s", setting)
	}
}

// A BMC unreachable for part of the wait, as when it restarts itself, is
// read again until the firmware is ready.
func TestHTTPSInstallFirmwareWaitOutlastsABMCOutage(t *testing.T) {
	r, fw := newFirmwareRun(t)
	fw.outage = 6
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if setting, option, _, _ := fw.state(r.bmc.diagBMC); setting != fwEnabled || !option {
		t.Fatalf("setting %s, option %v", setting, option)
	}
}

// A boot into firmware setup applies nothing on this firmware: the fake
// consumes the override and reports nothing, as the server did.
func TestFakeFirmwareSetupBootAppliesNothing(t *testing.T) {
	r, fw := newFirmwareRun(t)
	r.bmc.mu.Lock()
	fw.pending[fwAttribute] = json.RawMessage(fwEnabled)
	r.bmc.set("Once", "BiosSetup", nil)
	r.bmc.lab.mu.Lock()
	r.bmc.lab.power = "On"
	r.bmc.lab.mu.Unlock()
	fw.post(r.bmc.diagBMC)
	r.bmc.mu.Unlock()
	fw.finish(r.bmc.diagBMC)
	r.bmc.mu.Lock()
	defer r.bmc.mu.Unlock()
	if fw.reports != 0 || string(fw.current[fwAttribute]) != fwDisabled || r.bmc.enabled != "Disabled" {
		t.Fatalf("%d reports, setting %s, override %s", fw.reports, fw.current[fwAttribute], r.bmc.enabled)
	}
}

// A worker stopped from outside while the firmware applies the setting is
// resumed by its replacement, which sends nothing twice: no second BIOS
// write or power on.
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
	r.bmc.mu.Lock()
	fw.onPost = nil
	r.bmc.mu.Unlock()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	_, _, posts, writes := fw.state(r.bmc.diagBMC)
	patches, resets := r.bootRequests()
	if writes != 1 || posts != 3 || len(patches) != 2 || !slices.Equal(resets, []string{"On", "ForceOff", "On", "On"}) {
		t.Fatalf("%d BIOS writes, %d power ons, %d patches, resets %v", writes, posts, len(patches), resets)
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
		t.Fatalf("setting %s, option %v, %d power ons, %d BIOS writes", setting, option, posts, writes)
	}
	if !strings.HasPrefix(result.Message, `Fleet turned on the firmware's IPv4 HTTP boot setting "IPv4 HTTP Support" (NWSK006), from NWSK006Disabled to NWSK006Enabled, and left it on`) {
		t.Fatalf("message %q", result.Message)
	}
}

// interrupt runs the install until stop fires, then restarts the site, so
// the next run has no journal and finds the begun record.
func (r *installRun) interrupt(t *testing.T, arm func(stop func())) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	r.bmc.mu.Lock()
	arm(func() { once.Do(cancel) })
	r.bmc.mu.Unlock()
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.restartSite()
}

// A site restart during the firmware preparation leaves the begun record
// and no journal: the server may be off with the BIOS write pending, on
// while the firmware applies it, or on with the setting applied. The next
// site process does not run the install again, however soon it starts. It
// sends the server nothing more and reports the outcome unknown, so staff
// read what the server shows before they install again.
func TestHTTPSInstallRestartDuringTheFirmwarePreparationIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arm     func(*fakeFirmware, func())
		disarm  func(*fakeFirmware)
		message string
	}{
		{name: "before the power on", message: "That does not show that nothing ran",
			arm: func(fw *fakeFirmware, stop func()) { fw.writeHook = stop }, disarm: func(fw *fakeFirmware) { fw.writeHook = nil }},
		{name: "while the firmware applies the setting", message: "the server is not powered off",
			arm: func(fw *fakeFirmware, stop func()) { fw.reportAfter, fw.onPost = 1000, stop }, disarm: func(fw *fakeFirmware) { fw.onPost, fw.reportAfter = nil, 2 }},
		{name: "after the setting applied", message: "the server is not powered off",
			arm: func(fw *fakeFirmware, stop func()) { fw.onApply = stop }, disarm: func(fw *fakeFirmware) { fw.onApply = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, fw := newFirmwareRun(t)
			r.interrupt(t, func(stop func()) { tc.arm(fw, stop) })
			r.bmc.mu.Lock()
			tc.disarm(fw)
			r.bmc.mu.Unlock()
			patchesBefore, resetsBefore := r.bootRequests()
			_, _, _, writesBefore := fw.state(r.bmc.diagBMC)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, tc.message) || !strings.Contains(result.Message, "outcome is unknown") {
				t.Fatalf("%+v", result)
			}
			patches, resets := r.bootRequests()
			_, _, _, writes := fw.state(r.bmc.diagBMC)
			opens, _ := r.endpoint.counts()
			if len(patches) != len(patchesBefore) || !slices.Equal(resets, resetsBefore) || writes != writesBefore || opens != 0 {
				t.Fatalf("the next process sent the server something: %d patches after %d, resets %v after %v, %d BIOS writes after %d, %d window opens",
					len(patches), len(patchesBefore), resets, resetsBefore, writes, writesBefore, opens)
			}
		})
	}
}

// A newer admission during the firmware preparation stops it, and the
// superseded worker sends the server nothing more. The newer operation
// finds the server on with the setting applied and installs.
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
	fw.finish(r.bmc.diagBMC)
	if setting, option, _, _ := fw.state(r.bmc.diagBMC); setting != fwEnabled || !option {
		t.Fatal("the firmware never applied the setting")
	}
	r.bmc.mu.Lock()
	fw.onPost = nil
	r.bmc.mu.Unlock()
	r.work = newer
	result, _ = r.run(t)
	_, resets = r.bootRequests()
	if result.Phase != ops.PhaseSucceeded || !slices.Equal(resets, []string{"On", "GracefulShutdown", "On", "On"}) {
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
	clock := stepClock(firmwareTick)
	r.worker.Boot.Now = clock
	r.runner.Store = site.NewStore(clock)
	r.runner.Results = site.NewResults(r.runner.Store)
	r.bmc.store = r.runner.Store
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed {
		t.Fatalf("%+v", result)
	}
	if setting, option, posts, _ := fw.state(r.bmc.diagBMC); setting != fwEnabled || !option || posts != 2 {
		t.Fatalf("setting %s, option %v, %d power ons", setting, option, posts)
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

func TestHTTPSInstallTriesAgainOnceAPersonRemovesTheHold(t *testing.T) {
	r, fw := newFirmwareRun(t)
	r.worker.FirmwareApply = 300 * time.Millisecond
	fw.silent = true
	fw.liveWhileOn = true
	if result, _ := r.run(t); result.Phase != ops.PhaseFailed {
		t.Fatalf("%+v", result)
	}
	r.restartSite()
	if err := r.runner.Holds.Release(context.Background(), device, firmwareHold); err != nil {
		t.Fatal(err)
	}
	if err := r.runner.Store.Raise(device, 2); err != nil {
		t.Fatal(err)
	}
	_, _, posts, _ := fw.state(r.bmc.diagBMC)
	if result := r.again(t, "staff-2", 2); result.Phase != ops.PhaseFailed || strings.Contains(result.Message, "removes the site's hold") {
		t.Fatalf("%+v", result)
	}
	if _, _, after, _ := fw.state(r.bmc.diagBMC); after <= posts {
		t.Fatalf("no power on after the hold was removed: %d then %d", posts, after)
	}
	if _, found, _ := r.runner.Holds.Held(context.Background(), device, firmwareHold); !found {
		t.Fatal("a second failure was not held")
	}
}

func TestHTTPSInstallReleasesAHoldTheBIOSNoLongerMatches(t *testing.T) {
	r, _ := newFirmwareRun(t)
	if err := r.runner.Holds.Hold(context.Background(), device, site.Hold{Name: firmwareHold, Setting: fwAttribute, Digest: "stale"}); err != nil {
		t.Fatal(err)
	}
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if hold, found, _ := r.runner.Holds.Held(context.Background(), device, firmwareHold); found {
		t.Fatalf("a hold the BIOS no longer matches stayed: %+v", hold)
	}
}

func TestHTTPSInstallKeepsTheHoldWhenTheBMCListsBootOptionsWithoutPaths(t *testing.T) {
	r, fw := newFirmwareRun(t)
	r.worker.FirmwareApply = 300 * time.Millisecond
	fw.silent = true
	fw.liveWhileOn = true
	if result, _ := r.run(t); result.Phase != ops.PhaseFailed {
		t.Fatalf("%+v", result)
	}
	held, found, err := r.runner.Holds.Held(context.Background(), device, firmwareHold)
	if err != nil || !found {
		t.Fatalf("the failed preparation was not held: %v", err)
	}
	r.restartSite()
	r.bmc.diagBMC.mu.Lock()
	fw.noPaths = true
	r.bmc.diagBMC.mu.Unlock()
	if err := r.runner.Store.Raise(device, 2); err != nil {
		t.Fatal(err)
	}
	snapshot := r.work.Snapshot
	r.work = assignment(r.bmc.lab, "DeviceInstallation", "staff-2", 2, r.spec)
	r.work.Snapshot, r.work.Deadline = snapshot, time.Now().Add(custody.ServiceInstallationDeadline)
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
	r.stopAfterPatch(t, "Once")
	after, found, err := r.runner.Holds.Held(context.Background(), device, firmwareHold)
	if err != nil || !found {
		t.Fatalf("a BMC that showed nothing lifted the hold: %v", err)
	}
	if after.Digest != held.Digest || after.Setting != held.Setting {
		t.Fatalf("the hold changed: %+v then %+v", held, after)
	}
}
