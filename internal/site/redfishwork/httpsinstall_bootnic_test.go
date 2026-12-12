package redfishwork

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

type bootOptionsLab struct {
	*installLab
	bound string
	stale bool
	fail  bool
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
	case r.Method == http.MethodGet && strings.HasPrefix(path, systemPath+"/BootOptions"):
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
	case l.bound != "" && stored != "":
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

func TestHTTPSInstallRefusesAnArmBoundToAnotherNIC(t *testing.T) {
	r := newBootOptionsRun(t, func(l *bootOptionsLab) { l.bound = "020000000002" })
	result, _ := r.run(t)
	want := "the BMC bound the one-time HTTP boot to NIC 02:00:00:00:00:02, not the boot interface " + mac +
		", so firmware would HTTP boot out another port; the server was not powered on and the arm is undone"
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || result.Message != want {
		t.Fatalf("%+v", result)
	}
	patches, resets := r.bootRequests()
	if len(resets) != 0 || r.bmc.power() != "Off" {
		t.Fatalf("resets %v, power %s", resets, r.bmc.power())
	}
	if len(patches) != 2 || !r.restored() {
		t.Fatalf("the arm was not undone: %d patches", len(patches))
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
		t.Fatal("the window is still open")
	}
	if journal := r.journal(t); !slices.Contains(journal, stepInstallArm+armWrongNIC) || slices.Contains(journal, stepInstallPowerOn) {
		t.Fatalf("journal %v", journal)
	}
	if again, _ := r.run(t); again.Message != result.Message {
		t.Fatal("a rerun changed the result")
	}
	if again, resets := r.bootRequests(); len(again) != len(patches) || len(resets) != 0 {
		t.Fatal("a rerun sent another effect")
	}
}

func TestHTTPSInstallBootOptionsThatProveNoOtherNIC(t *testing.T) {
	for name, change := range map[string]func(*bootOptionsLab){
		"bound to the boot interface": func(l *bootOptionsLab) { l.bound = "020000000001" },
		"no option carries the arm":   func(*bootOptionsLab) {},
		"an earlier window's option":  func(l *bootOptionsLab) { l.stale = true },
		"boot options cannot be read": func(l *bootOptionsLab) { l.bound, l.fail = "020000000002", true },
		"no boot options link":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			if change != nil {
				r = newBootOptionsRun(t, change)
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On"}) {
				t.Fatalf("resets %v", resets)
			}
		})
	}
}
