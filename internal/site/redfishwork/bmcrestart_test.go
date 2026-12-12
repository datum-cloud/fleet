package redfishwork

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

type heldLab struct {
	*installLab
	held      atomic.Bool
	fault     func(w http.ResponseWriter)
	restarts  atomic.Int32
	downFor   atomic.Int32
	status    int
	sticky    bool
	onRestart func()
	servers   []string
	pending   map[string]any
}

func (l *heldLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const manager = "/redfish/v1/Managers/1"
	path := strings.TrimSuffix(r.URL.Path, "/")
	write := func(doc any) { json.NewEncoder(w).Encode(doc) }
	if l.downFor.Load() > 0 {
		l.downFor.Add(-1)
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
		return
	}
	switch {
	case r.Method == http.MethodPost && path == manager+"/Actions/Manager.Reset":
		l.restarts.Add(1)
		if l.status == 0 && !l.sticky {
			l.held.Store(false)
			l.downFor.Store(3)
		}
		if l.onRestart != nil {
			l.onRestart()
		}
		if l.status != 0 {
			w.WriteHeader(l.status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case path == systemPath && r.Method == http.MethodGet && l.held.Load():
		l.fault(w)
	case path == "/redfish/v1" || (path == systemPath && r.Method == http.MethodGet && l.pending != nil):
		recorder := httptest.NewRecorder()
		l.installLab.ServeHTTP(recorder, r)
		var doc map[string]any
		json.Unmarshal(recorder.Body.Bytes(), &doc)
		if path == systemPath {
			doc["Bios"] = map[string]string{"@odata.id": systemPath + "/Bios"}
		} else {
			doc["Managers"] = map[string]string{"@odata.id": "/redfish/v1/Managers"}
		}
		write(doc)
	case path == "/redfish/v1/Managers":
		write(map[string]any{"Members": []any{map[string]string{"@odata.id": manager}}})
	case path == manager:
		servers := []any{}
		for _, server := range l.servers {
			servers = append(servers, map[string]string{"@odata.id": server})
		}
		write(map[string]any{"ManagerType": "BMC", "Links": map[string]any{"ManagerForServers": servers},
			"Actions": map[string]any{"#Manager.Reset": map[string]any{"target": manager + "/Actions/Manager.Reset", "ResetType@Redfish.AllowableValues": []string{"GracefulRestart"}}}})
	case path == systemPath+"/Bios" && l.pending != nil:
		write(map[string]any{"Attributes": map[string]any{"A": "1", "B": "1"}, "@Redfish.Settings": map[string]any{"SettingsObject": map[string]string{"@odata.id": systemPath + "/Bios/SD"}}})
	case path == systemPath+"/Bios/SD" && l.pending != nil:
		write(map[string]any{"Attributes": l.pending})
	default:
		l.installLab.ServeHTTP(w, r)
	}
}

func newHeldRun(t *testing.T) (*installRun, *heldLab) {
	t.Helper()
	r := newInstallRun(t)
	lab := &heldLab{installLab: r.bmc, servers: []string{systemPath}, fault: func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }}
	r.bmc.lab.server.Config.Handler = lab
	r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
		if enabled == "Once" {
			lab.held.Store(true)
		}
	}
	r.worker.Now = stepClock(time.Second)
	r.bmc.answerPowerOns(http.StatusInternalServerError)
	return r, lab
}

const leftArmed = "may still be armed"

func TestHTTPSInstallRestartsABMCThatHoldsTheArm(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*installRun, *heldLab)
		message string
		absent  string
	}{
		"restored":    {func(*installRun, *heldLab) {}, "the worker restarted the BMC, which could not show its boot settings, and cleared the boot override", "BIOS settings"},
		"lost answer": {func(_ *installRun, l *heldLab) { l.onRestart = func() { panic(http.ErrAbortHandler) } }, "and cleared the boot override", leftArmed},
		"BIOS change pending": {func(_ *installRun, l *heldLab) { l.pending = map[string]any{"A": "1", "B": "2"} },
			"and cleared the boot override; BIOS settings are pending and the next power on applies them: B", leftArmed},
		"nothing pending": {func(_ *installRun, l *heldLab) { l.pending = map[string]any{"A": "1", "B": "1"} }, "and cleared the boot override", "BIOS settings"},
	} {
		t.Run(name, func(t *testing.T) {
			r, lab := newHeldRun(t)
			test.change(r, lab)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || lab.restarts.Load() != 1 || !r.restored() {
				t.Fatalf("restarts %d, restored %v: %+v", lab.restarts.Load(), r.restored(), result)
			}
			if !strings.Contains(result.Message, test.message) || strings.Contains(result.Message, test.absent) {
				t.Fatalf("message %q", result.Message)
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("the window was left open")
			}
			if again, _ := r.run(t); again.Phase != result.Phase || lab.restarts.Load() != 1 {
				t.Fatal("a rerun restarted the BMC again")
			}
		})
	}
}

func TestHTTPSInstallClosesTheWindowBeforeItRestartsTheBMC(t *testing.T) {
	r, lab := newHeldRun(t)
	var open atomic.Bool
	lab.onRestart = func() {
		status, found := r.endpoint.window(r.bmc.key)
		open.Store(found && !status.Closed)
	}
	if r.run(t); lab.restarts.Load() != 1 || open.Load() {
		t.Fatalf("restarts %d, window open %v", lab.restarts.Load(), open.Load())
	}
}

func TestHTTPSInstallSaysWhenABMCRestartDidNotHelp(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*heldLab)
		message string
	}{
		"refused":          {func(l *heldLab) { l.status = http.StatusForbidden }, "the BMC refused a restart with HTTP 403"},
		"still unreadable": {func(l *heldLab) { l.sticky = true }, "the worker restarted the BMC, and "},
	} {
		t.Run(name, func(t *testing.T) {
			r, lab := newHeldRun(t)
			test.change(lab)
			r.worker.Now = fastRestartClock()
			result, _ := r.run(t)
			if lab.restarts.Load() != 1 || !strings.Contains(result.Message, test.message) || !strings.Contains(result.Message, leftArmed) || !strings.Contains(result.Message, "before the server is powered on") {
				t.Fatalf("restarts %d: %+v", lab.restarts.Load(), result)
			}
		})
	}
}

func fastRestartClock() func() time.Time { return stepClock(5 * time.Second) }

func TestHTTPSInstallLeavesTheBMCAlone(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *installRun, *heldLab){
		"readable again soon": func(_ *testing.T, _ *installRun, l *heldLab) {
			var reads atomic.Int32
			l.fault = func(w http.ResponseWriter) {
				if reads.Add(1) >= 6 {
					l.held.Store(false)
				}
				w.WriteHeader(http.StatusInternalServerError)
			}
		},
		"unreachable": func(_ *testing.T, _ *installRun, l *heldLab) {
			l.fault = func(w http.ResponseWriter) {
				conn, _, _ := w.(http.Hijacker).Hijack()
				_ = conn.Close()
			}
		},
		"shared manager": func(_ *testing.T, _ *installRun, l *heldLab) { l.servers = append(l.servers, "/redfish/v1/Systems/B") },
		"little time left": func(_ *testing.T, r *installRun, _ *heldLab) {
			r.work.Deadline = time.Now().Add(bmcRestartWithin)
			r.worker.MinFetch = time.Minute
		},
		"arm never answered": func(_ *testing.T, r *installRun, _ *heldLab) { r.bmc.armFault = "500" },
		"newer operation": func(t *testing.T, r *installRun, _ *heldLab) {
			busy := r.bmc.onReset
			r.bmc.onReset = func(kind string) {
				busy(kind)
				if err := r.runner.Store.Raise(device, r.work.Fence+1); err != nil {
					t.Error(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, lab := newHeldRun(t)
			change(t, r, lab)
			result, _ := r.runWith(t.Context())
			if result.Phase == ops.PhaseSucceeded || lab.restarts.Load() != 0 {
				t.Fatalf("restarts %d: %+v", lab.restarts.Load(), result)
			}
			if _, resets := r.bootRequests(); name != "arm never answered" && len(resets) == 0 {
				t.Fatalf("the install stopped before its power on: %+v", result)
			}
		})
	}
}
