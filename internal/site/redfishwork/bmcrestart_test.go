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
	starting  []func(w http.ResponseWriter)
	tasks     []string
	update    string
	noTasks   bool
	onManager func()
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
	if r.Method == http.MethodGet && path == systemPath && l.restarts.Load() > 0 && l.downFor.Load() == 0 {
		l.installLab.diagBMC.mu.Lock()
		var answer func(http.ResponseWriter)
		if len(l.starting) > 0 {
			answer, l.starting = l.starting[0], l.starting[1:]
		}
		l.installLab.diagBMC.mu.Unlock()
		if answer != nil {
			answer(w)
			return
		}
	}
	switch {
	case r.Method == http.MethodPost && path == manager+"/Actions/Manager.Reset":
		l.restarts.Add(1)
		if (l.status == 0 || l.status >= 500) && !l.sticky {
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
			if !l.noTasks {
				doc["Tasks"] = map[string]string{"@odata.id": "/redfish/v1/TaskService"}
			}
		}
		write(doc)
	case path == "/redfish/v1/UpdateService":
		write(map[string]any{"Status": map[string]string{"State": l.update}})
	case path == "/redfish/v1/TaskService":
		write(map[string]any{"Tasks": map[string]string{"@odata.id": "/redfish/v1/TaskService/Tasks"}})
	case path == "/redfish/v1/TaskService/Tasks":
		members := []any{}
		for _, state := range l.tasks {
			members = append(members, map[string]string{"@odata.id": path + "/" + state})
		}
		write(map[string]any{"Members": members})
	case strings.HasPrefix(path, "/redfish/v1/TaskService/Tasks/"):
		state := strings.TrimPrefix(path, "/redfish/v1/TaskService/Tasks/")
		if state == "unreadable" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		write(map[string]any{"TaskState": state})
	case path == "/redfish/v1/Managers":
		write(map[string]any{"Members": []any{map[string]string{"@odata.id": manager}}})
	case path == manager:
		if l.onManager != nil {
			l.onManager()
		}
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
	lab := &heldLab{installLab: r.bmc, servers: []string{systemPath}, tasks: []string{"Completed", "Exception"}, update: "Enabled", fault: func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }}
	r.bmc.lab.server.Config.Handler = lab
	r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
		if enabled == "Once" {
			lab.held.Store(true)
		}
	}
	r.worker.Now = stepClock(time.Second)
	r.worker.RestartBMC = true
	r.bmc.answerPowerOns(busyFor(10000)...)
	return r, lab
}

const leftArmed = "may still be armed"

func TestHTTPSInstallRestartsABMCThatHoldsTheArm(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*installRun, *heldLab)
		message string
		absent  string
	}{
		"restored":    {func(*installRun, *heldLab) {}, "the worker asked the BMC, which could not show its boot settings, to restart and cleared the boot override", "BIOS settings"},
		"lost answer": {func(_ *installRun, l *heldLab) { l.onRestart = func() { panic(http.ErrAbortHandler) } }, "and cleared the boot override", leftArmed},
		"BIOS change pending": {func(_ *installRun, l *heldLab) { l.pending = map[string]any{"A": "1", "B": "2"} },
			"and cleared the boot override; BIOS settings are pending and the next power on applies them: B", leftArmed},
		"answered 503": {func(_ *installRun, l *heldLab) { l.status = http.StatusServiceUnavailable }, "and cleared the boot override", leftArmed},
		"answers while it starts": {func(_ *installRun, l *heldLab) {
			code := func(status int) func(http.ResponseWriter) {
				return func(w http.ResponseWriter) { w.WriteHeader(status) }
			}
			doc := func(body string) func(http.ResponseWriter) {
				return func(w http.ResponseWriter) { w.Write([]byte(body)) }
			}
			l.starting = []func(http.ResponseWriter){code(401), code(404), code(503), doc(`{}`), doc(`{"Id":"A","UUID":"00000000-0000-0000-0000-000000000000"}`), doc(`{"Id":"A","UUID":"` + uuid + `"}`), doc(`{"Id":"A","UUID":"` + uuid + `"}`), doc(`{"Id":"A","UUID":"` + uuid + `"}`)}
		}, "and cleared the boot override", leftArmed},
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
		"still unreadable": {func(l *heldLab) { l.sticky = true }, "the worker asked the BMC to restart, and "},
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
		"not enabled":     func(_ *testing.T, r *installRun, _ *heldLab) { r.worker.RestartBMC = false },
		"outcome unknown": func(_ *testing.T, r *installRun, _ *heldLab) { r.bmc.answerPowerOns(503, 500) },
		"accepted": func(_ *testing.T, r *installRun, _ *heldLab) {
			r.worker.Now = fastClock()
			r.bmc.installer = nil
			r.bmc.answerPowerOns(503)
		},
		"update running":             func(_ *testing.T, _ *installRun, l *heldLab) { l.update = "Updating" },
		"task running":               func(_ *testing.T, _ *installRun, l *heldLab) { l.tasks = append(l.tasks, "Running") },
		"task unreadable":            func(_ *testing.T, _ *installRun, l *heldLab) { l.tasks = append(l.tasks, "unreadable") },
		"no task service":            func(_ *testing.T, _ *installRun, l *heldLab) { l.noTasks = true },
		"readable again just before": func(_ *testing.T, _ *installRun, l *heldLab) { l.onManager = func() { l.held.Store(false) } },
		"shared manager":             func(_ *testing.T, _ *installRun, l *heldLab) { l.servers = append(l.servers, "/redfish/v1/Systems/B") },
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

func TestHTTPSInstallReportsAnOverrideLeftAfterABMCRestart(t *testing.T) {
	for name, uri := range map[string]string{"URL gone": `""`, "another URL": `"https://192.0.2.99/other.efi"`} {
		t.Run(name, func(t *testing.T) {
			r, lab := newHeldRun(t)
			lab.onRestart = func() {
				r.bmc.diagBMC.mu.Lock()
				defer r.bmc.diagBMC.mu.Unlock()
				r.bmc.set("Once", "UefiHttp", json.RawMessage(uri))
			}
			result, _ := r.run(t)
			if lab.restarts.Load() != 1 || !strings.Contains(result.Message, "the BMC still shows a boot override that is not proven this install's") || !strings.Contains(result.Message, leftArmed) {
				t.Fatalf("restarts %d: %+v", lab.restarts.Load(), result)
			}
		})
	}
}
