package redfishwork

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
)

type bootOptionsLab struct {
	*installLab
	bound     string
	stale     bool
	fail      bool
	afterPOST bool
	reads     atomic.Int32
	listed    string
}

func (l *bootOptionsLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	switch {
	case r.Method == http.MethodGet && path == systemPath:
		recorder := httptest.NewRecorder()
		l.installLab.ServeHTTP(recorder, r)
		var doc map[string]any
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &doc) != nil {
			w.WriteHeader(recorder.Code)
			w.Write(recorder.Body.Bytes())
			return
		}
		if boot, ok := doc["Boot"].(map[string]any); ok {
			boot["BootOptions"] = map[string]string{"@odata.id": systemPath + "/BootOptions"}
		}
		for name, values := range recorder.Header() {
			w.Header()[name] = values
		}
		json.NewEncoder(w).Encode(doc)
	case r.Method == http.MethodPatch && path == systemPath:
		l.installLab.ServeHTTP(w, r)
		l.options()
	case r.Method == http.MethodGet && strings.HasPrefix(path, systemPath+"/BootOptions"):
		if path == systemPath+"/BootOptions" {
			l.reads.Add(1)
		}
		docs := l.options()
		if docs == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if doc, ok := docs[path]; ok {
			json.NewEncoder(w).Encode(doc)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		l.installLab.ServeHTTP(w, r)
	}
}

func (l *bootOptionsLab) options() map[string]any {
	l.diagBMC.mu.Lock()
	var stored string
	json.Unmarshal(l.uri, &stored)
	if stored != "" {
		l.listed = stored
	}
	stored = l.listed
	l.diagBMC.mu.Unlock()
	if l.fail && stored != "" {
		return nil
	}
	nic := func(port, mac string) string {
		return "PciRoot(0x1)/Pci(0x1,0x1)/Pci(0x0," + port + ")/MAC(" + mac + ",0x1)"
	}
	options := []map[string]any{
		{"BootOptionReference": "Boot0001", "DisplayName": "UEFI HTTP IPv4 port 1", "UefiDevicePath": nic("0x0", "020000000001") + "/IPv4(0.0.0.0,0x0,DHCP,0.0.0.0,0.0.0.0,0.0.0.0)/Uri()"},
		{"BootOptionReference": "Boot0002", "DisplayName": "UEFI HTTP IPv4 port 2", "UefiDevicePath": nic("0x1", "020000000002") + "/IPv4(0.0.0.0,0x0,DHCP,0.0.0.0,0.0.0.0,0.0.0.0)/Uri()"},
	}
	switch {
	case l.stale:
		options = append(options, map[string]any{"BootOptionReference": "Boot0004", "DisplayName": "Redfish",
			"UefiDevicePath": nic("0x1", "020000000002") + "/IPv4(0:0:0:0)/Uri(https://192.0.2.200/boot/v1/b/an-earlier-window/ipxe.efi)"})
	case l.bound != "" && stored != "" && (!l.afterPOST || l.power() == "On"):
		options = append(options, map[string]any{"BootOptionReference": "Boot0004", "DisplayName": "Redfish",
			"UefiDevicePath": nic("0x0", l.bound) + "/IPv4(0:0:0:0)/Uri(" + stored + ")"})
	}
	docs := map[string]any{}
	var members []any
	for _, option := range options {
		id := systemPath + "/BootOptions/" + option["BootOptionReference"].(string)
		option["@odata.id"], option["BootOptionEnabled"] = id, true
		members = append(members, map[string]string{"@odata.id": id})
		docs[id] = option
	}
	docs[systemPath+"/BootOptions"] = map[string]any{"Members": members}
	return docs
}

func newBootOptionsRun(t *testing.T, change func(*bootOptionsLab)) *installRun {
	t.Helper()
	r := newInstallRun(t)
	lab := &bootOptionsLab{installLab: r.bmc}
	change(lab)
	r.bmc.lab.server.Config.Handler = lab
	return r
}

func armedNIC(t *testing.T, r *installRun) string {
	t.Helper()
	entries, err := r.runner.Store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Step == stepInstallArm+armNIC {
			var bound string
			json.Unmarshal(entry.Payload, &bound)
			return bound
		}
	}
	return ""
}

func TestHTTPSInstallSucceedsWithTheArmOnAnotherNIC(t *testing.T) {
	r := newBootOptionsRun(t, func(l *bootOptionsLab) { l.bound = "020000000002" })
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("resets %v", resets)
	}
}

func TestHTTPSInstallNothingFetchedNamesTheArmedNIC(t *testing.T) {
	const (
		prefix = "the fetch window ended before an installer reported: "
		taken  = "firmware took the one-time HTTP boot override, and no request for the loader reached the boot endpoint: firmware may have refused the endpoint's certificate or could not reach it"
		held   = "no request for the loader reached the boot endpoint, and the BMC still shows the one-time HTTP boot override, which some BMCs show after firmware takes it. " +
			"Firmware either skipped the override and booted from its boot order, or tried a network boot that never reached the endpoint. " +
			"Check HTTP boot and the boot order in the BIOS, DHCP on the boot NIC, and the route and TLS to the endpoint"
		nic = "; the firmware's HTTP boot option was bound to NIC 02:00:00:00:00:02, not the boot interface " + mac +
			", so the network on that NIC must reach the boot endpoint, or the boot interface must be the NIC the BMC binds HTTP boot to"
		off = "; the server was shown powered off, as it was before the install"
	)
	for name, test := range map[string]struct {
		lab     func(*bootOptionsLab)
		change  func(*installRun)
		message string
	}{
		"bound to another NIC at the arm": {lab: func(l *bootOptionsLab) { l.bound = "020000000002" }, message: prefix + taken + nic + off},
		"listed only after the power on":  {lab: func(l *bootOptionsLab) { l.bound, l.afterPOST = "020000000002", true }, message: prefix + taken + nic + off},
		"override never taken": {lab: func(l *bootOptionsLab) { l.bound = "020000000002" }, change: func(r *installRun) { r.bmc.lateConsume = true },
			message: prefix + held + nic + off},
		"bound to the boot interface": {lab: func(l *bootOptionsLab) { l.bound = "020000000001" }, message: prefix + taken + off},
		"an earlier window's option":  {lab: func(l *bootOptionsLab) { l.stale = true }, message: prefix + taken + off},
		"boot options cannot be read": {lab: func(l *bootOptionsLab) { l.bound, l.fail = "020000000002", true }, message: prefix + taken + off},
		"no boot options link":        {message: prefix + taken + off},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			if test.lab != nil {
				r = newBootOptionsRun(t, test.lab)
			}
			r.worker.Now = fastClock()
			r.bmc.installer = nil
			if test.change != nil {
				test.change(r)
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed {
				t.Fatalf("%+v", result)
			}
			if result.Message != test.message {
				t.Fatalf("status message %q, want %q", result.Message, test.message)
			}
			secret := r.endpoint.bootSecret(r.bmc.key)
			if len(result.Message) > 1024 || strings.Contains(result.Message, "https://") || strings.Contains(result.Message, secret) {
				t.Fatalf("status message of %d bytes carries the loader URL or exceeds its bound", len(result.Message))
			}
			if !r.restored() || r.bmc.power() != "Off" {
				t.Fatal("the override was not cleared or the server not returned to off")
			}
		})
	}
}

func TestHTTPSInstallStopsReadingBootOptionsOnceTheLoaderIsServed(t *testing.T) {
	var lab *bootOptionsLab
	r := newBootOptionsRun(t, func(l *bootOptionsLab) { lab = l })
	var atServe atomic.Int32
	atServe.Store(-1)
	r.bmc.installer = func(l *installLab) {
		time.Sleep(10 * time.Millisecond)
		atServe.Store(lab.reads.Load())
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
			s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
		})
		time.Sleep(200 * time.Millisecond)
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerWritten}
		})
		l.powerOff()
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	before, after := atServe.Load(), lab.reads.Load()
	if before < 1 || after > before+1 {
		t.Fatalf("%d boot option reads before the loader was served, %d after", before, after-before)
	}
	if bound := armedNIC(t, r); bound != "" {
		t.Fatalf("journaled NIC %q with no option listed", bound)
	}
}

func TestHTTPSInstallReadsNoBootOptionsBetweenArmAndPowerOn(t *testing.T) {
	var lab *bootOptionsLab
	r := newBootOptionsRun(t, func(l *bootOptionsLab) { l.bound, lab = "020000000002", l })
	var atArm, atPowerOn atomic.Int32
	atPowerOn.Store(-1)
	r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
		if enabled == "Once" {
			atArm.Store(lab.reads.Load())
		}
	}
	r.bmc.onPower = func() { atPowerOn.CompareAndSwap(-1, lab.reads.Load()) }
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if atPowerOn.Load() != atArm.Load() {
		t.Fatalf("%d boot option reads between the arm and the power on", atPowerOn.Load()-atArm.Load())
	}
}
