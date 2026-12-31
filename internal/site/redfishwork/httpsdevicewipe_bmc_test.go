package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

const (
	raidStorage    = systemPath + "/Storage/HA-RAID"
	raidEnclosure  = "/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0"
	backplaneDrive = "/redfish/v1/Chassis/NVMeSSD.0.Group.0.StorageBackplane/Drives/Disk.Bay.0"
	hiddenBytes    = int64(1920383410176)
)

var hiddenSerials = []string{"EXAMPLE-RAID-A", "EXAMPLE-RAID-B"}

// raidLab adds to the install lab the storage of an AST2600 BMC whose
// HA-RAID controller, with no volume, lists two drives the host cannot see,
// and the tasks its Drive.SecureErase answers with.
type raidLab struct {
	mu   sync.Mutex
	lab  *installLab
	test *releaseTest
	// paths are the drives' paths, by index, with the serial number and size
	// listed at each; volumes the controller's volume count; running a task
	// the TaskService lists that has not ended; serial, when set, the system
	// serial number the BMC reports.
	paths   []string
	serials []string
	sizes   []int64
	serial  string
	volumes int
	running bool
	// answer replies to the n-th erase POST; task replies to the read-th
	// read of a task.
	answer func(n int, drive string) (int, http.Header, string)
	task   func(path string, read int) (int, string)
	posts  []string
	// held records, for each POST, whether the server was on with its
	// installer ready or erasing in an open window.
	held  []bool
	reads map[string]int
	// lists, when set, runs at each read of the RAID controller and says
	// whether it lists its drives.
	lists func() bool
	// onRead runs at each task read, outside the lock.
	onRead func(path string, read int)
}

func newRaidLab(r *releaseTest) *raidLab {
	l := &raidLab{lab: r.bmc, test: r, paths: []string{raidEnclosure + "/Drives/Disk.Bay.0", raidEnclosure + "/Drives/Disk.Bay.1"}, serials: slices.Clone(hiddenSerials), sizes: []int64{hiddenBytes, hiddenBytes}, reads: map[string]int{}}
	l.answer = func(n int, _ string) (int, http.Header, string) {
		return http.StatusAccepted, nil, fmt.Sprintf(`{"@odata.id":"/redfish/v1/TaskService/Tasks/%d","TaskState":"New"}`, n+1)
	}
	l.task = func(_ string, read int) (int, string) {
		if read == 0 {
			return http.StatusOK, `{"TaskState":"Running","TaskStatus":"OK"}`
		}
		return http.StatusOK, `{"Name":"Storage-Disk Erase","TaskState":"Completed","TaskStatus":"OK"}`
	}
	r.bmc.extra = l.serve
	return l
}

func (l *raidLab) docs() map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	link := func(p string) map[string]string { return map[string]string{"@odata.id": p} }
	var drives []any
	for _, path := range l.paths {
		drives = append(drives, link(path))
	}
	docs := map[string]any{
		systemPath + "/Storage": map[string]any{"Members": []any{link(raidStorage), link(systemPath + "/Storage/NVMeSSD")}},
		raidStorage: map[string]any{"Id": "HA-RAID", "StorageControllers": []any{map[string]any{"SupportedRAIDTypes": []string{"RAID0", "RAID1"}}},
			"Drives": drives, "Volumes": link(raidStorage + "/Volumes")},
		systemPath + "/Storage/NVMeSSD": map[string]any{"Id": "NVMeSSD", "Drives": []any{link(backplaneDrive)}},
		backplaneDrive:                  map[string]any{"SerialNumber": "EXAMPLE-NVME-A", "Protocol": "NVMe", "MediaType": "SSD", "CapacityBytes": releaseDriveBytes},
		"/redfish/v1/TaskService":       map[string]any{"Tasks": link("/redfish/v1/TaskService/Tasks")},
	}
	var volumes []any
	for i := range l.volumes {
		volumes = append(volumes, link(fmt.Sprintf("%s/Volumes/%d", raidStorage, i)))
	}
	docs[raidStorage+"/Volumes"] = map[string]any{"Members": volumes}
	for i, path := range l.paths {
		docs[path] = map[string]any{"SerialNumber": l.serials[i], "Model": "EXAMPLE-BOOT-1920", "Protocol": "NVMe", "MediaType": "SSD", "CapacityBytes": l.sizes[i]}
	}
	tasks := []any{}
	if l.running {
		tasks = append(tasks, link("/redfish/v1/TaskService/Tasks/99"))
		docs["/redfish/v1/TaskService/Tasks/99"] = map[string]any{"Name": "Storage-Disk Erase", "TaskState": "Starting"}
	}
	docs["/redfish/v1/TaskService/Tasks"] = map[string]any{"Members": tasks}
	return docs
}

func (l *raidLab) serve(w http.ResponseWriter, r *http.Request) bool {
	path := strings.TrimSuffix(r.URL.Path, "/")
	switch {
	case r.Method == http.MethodGet && (path == systemPath || path == "/redfish/v1"):
		// The System links its Storage, and the service root its tasks.
		recorder := httptest.NewRecorder()
		l.lab.diagBMC.ServeHTTP(recorder, r)
		var doc map[string]any
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &doc) != nil {
			return false
		}
		if path == systemPath {
			doc["Storage"] = map[string]string{"@odata.id": systemPath + "/Storage"}
			if l.serial != "" {
				doc["SerialNumber"], doc["SKU"] = l.serial, l.serial
			}
		} else {
			doc["Tasks"] = map[string]string{"@odata.id": "/redfish/v1/TaskService"}
		}
		for k, v := range recorder.Header() {
			w.Header()[k] = v
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(doc)
		return true
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/Actions/Drive.SecureErase"):
		held := l.lab.power() == "On" && l.test.eraseIs(func(s *httpsboot.EraseStatus) bool {
			return s.State == httpsboot.EraseReady || s.State == httpsboot.EraseRunning
		})
		l.mu.Lock()
		drive := strings.TrimSuffix(path, "/Actions/Drive.SecureErase")
		n := len(l.posts)
		l.posts, l.held = append(l.posts, drive), append(l.held, held)
		answer := l.answer
		l.mu.Unlock()
		code, header, body := answer(n, drive)
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
		return true
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/redfish/v1/TaskService/Tasks/") && path != "/redfish/v1/TaskService/Tasks/99",
		r.Method == http.MethodGet && strings.HasPrefix(path, "/redfish/v1/TaskMonitors/"):
		l.mu.Lock()
		read := l.reads[path]
		l.reads[path]++
		task, onRead := l.task, l.onRead
		l.mu.Unlock()
		if onRead != nil {
			onRead(path, read)
		}
		code, body := task(path, read)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
		return true
	case r.Method == http.MethodGet:
		doc, ok := l.docs()[path]
		if !ok {
			return false
		}
		if storage, ok := doc.(map[string]any); ok && path == raidStorage && l.lists != nil && !l.lists() {
			storage["Drives"] = []any{}
		}
		_ = json.NewEncoder(w).Encode(doc)
		return true
	}
	return false
}

func (l *raidLab) sent() ([]string, []bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.posts), slices.Clone(l.held)
}

// bmcSpec is the release spec with two drives behind the HA-RAID controller
// planned for the BMC's secure erase.
func bmcSpec() ops.DeviceWipeSpec {
	spec := releaseSpec()
	for index, serial := range hiddenSerials {
		spec.Drives = append(spec.Drives, ops.PlannedDrive{
			ManifestDrive: ops.ManifestDrive{Name: fmt.Sprintf("disk-%d", 4+index), SerialNumber: serial, Model: "EXAMPLE-BOOT-1920", Firmware: "EX10", Protocol: ops.ProtocolNVMe,
				MediaType: ops.MediaSSD, CapacityBytes: hiddenBytes, Rule: "nvme-behind-raid"},
			Methods: []ops.CleaningMethod{ops.MethodBMCSecureErase}, Verify: &ops.VerifySpec{Mode: ops.VerifyBMCTask},
			TimePerTiB: &metav1.Duration{Duration: time.Hour}, Attachment: ops.AttachmentRAIDController,
		})
	}
	return spec
}

func newBMCReleaseTest(t *testing.T) (*releaseTest, *raidLab) {
	t.Helper()
	r := newReleaseTest(t)
	r.assign(bmcSpec())
	r.work.Snapshot.Extra[custody.SnapshotWipeBMCErase] = custody.WipeBMCEraseAccepted
	r.worker.BMCListWait = 100 * time.Millisecond
	return r, newRaidLab(r)
}

func bmcEvidence(t *testing.T, raw []byte) []ops.DriveWipeEvidence {
	t.Helper()
	var evidence ops.WipeEvidence
	if err := json.Unmarshal(raw, &evidence); err != nil {
		t.Fatal(err)
	}
	var out []ops.DriveWipeEvidence
	for _, drive := range evidence.Drives {
		if drive.BMCTask != nil {
			out = append(out, drive)
		}
	}
	return out
}

func (r *releaseTest) windowOpened() bool {
	r.endpoint.mu.Lock()
	defer r.endpoint.mu.Unlock()
	_, ok := r.endpoint.requests[r.bmc.key]
	return ok
}

// The fix for a release wipe the installer refused with wipe-disk-absent:
// the BMC erases the drives behind the HA-RAID controller while the installer
// waits to be authorized, and the installer is told only of the drives it can
// find.
func TestAReleaseWipeErasesDrivesBehindARAIDControllerThroughTheBMC(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	answer, early := raid.answer, false
	raid.answer = func(n int, drive string) (int, http.Header, string) {
		early = early || len(r.authorizations()) != 0
		return answer(n, drive)
	}
	result := r.finish(t)
	r.requireProven(t, result)
	posts, held := raid.sent()
	if !slices.Equal(posts, raid.paths) || slices.Contains(held, false) || early {
		t.Fatalf("posts %v (held %v, the installer authorized before %v), want one erase per hidden drive while the installer waits", posts, held, early)
	}
	request := r.endpoint.requests[r.bmc.key]
	var serials []string
	for _, disk := range request.Erase.Disks {
		serials = append(serials, disk.Serial)
	}
	if !slices.Equal(serials, []string{"EXAMPLE-NVME-A", "EXAMPLE-NVME-B", "EXAMPLE-NVME-C", "EXAMPLE-NVME-D"}) {
		t.Fatalf("the installer is told of %v", serials)
	}
	drives := bmcEvidence(t, result.Evidence)
	if len(drives) != 2 {
		t.Fatalf("BMC evidence %+v", drives)
	}
	for index, drive := range drives {
		task := drive.BMCTask
		if drive.Name != fmt.Sprintf("disk-%d", 4+index) || drive.SerialNumber != hiddenSerials[index] || drive.Method != ops.MethodBMCSecureErase || drive.Verify != ops.VerifyBMCTask ||
			task.Drive != raid.paths[index] || task.Task != fmt.Sprintf("/redfish/v1/TaskService/Tasks/%d", index+1) || task.State != "Completed" || task.Status != "OK" ||
			task.SentAt.IsZero() || task.CompletedAt.Before(&task.SentAt) {
			t.Fatalf("drive %d evidence %+v %+v", index, drive, task)
		}
	}
	var evidence ops.WipeEvidence
	_ = json.Unmarshal(result.Evidence, &evidence)
	if !slices.ContainsFunc(evidence.Steps, func(s ops.StepEvidence) bool { return s.Name == stepReleaseBMCErased }) {
		t.Fatalf("steps %+v", evidence.Steps)
	}
}

// A 202 that names a task monitor in its Location header is followed until
// the monitor stops answering 202, and then the task it monitors must report
// Completed.
func TestAReleaseWipeFollowsTheBMCsTaskMonitor(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	raid.answer = func(n int, _ string) (int, http.Header, string) {
		return http.StatusAccepted, http.Header{"Location": {fmt.Sprintf("/redfish/v1/TaskService/Tasks/m%d/Monitor", n)}}, ""
	}
	raid.task = func(path string, read int) (int, string) {
		if !strings.HasSuffix(path, "/Monitor") {
			return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
		}
		if read < 2 {
			return http.StatusAccepted, ""
		}
		return http.StatusNoContent, ""
	}
	result := r.finish(t)
	r.requireProven(t, result)
	if drives := bmcEvidence(t, result.Evidence); len(drives) != 2 || drives[1].BMCTask.Task != "/redfish/v1/TaskService/Tasks/m1/Monitor" || drives[1].BMCTask.State != "Completed" {
		t.Fatalf("evidence %+v", drives)
	}
}

// A failed read of the task a finished monitor names is read again, so one
// dropped answer does not fail the erase.
func TestAReleaseWipeReadsAMonitorsTaskAgain(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	raid.answer = func(n int, _ string) (int, http.Header, string) {
		return http.StatusAccepted, http.Header{"Location": {fmt.Sprintf("/redfish/v1/TaskService/Tasks/m%d/Monitor", n)}}, ""
	}
	raid.task = func(path string, read int) (int, string) {
		if strings.HasSuffix(path, "/Monitor") {
			return http.StatusNoContent, ""
		}
		if read == 0 {
			return http.StatusServiceUnavailable, `{"error":{}}`
		}
		return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
	}
	r.requireProven(t, r.finish(t))
}

// A task monitor that fails a read in passing is read again, and the erase is
// not sent again.
func TestAReleaseWipeReadsATaskMonitorAgain(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	raid.answer = func(n int, _ string) (int, http.Header, string) {
		return http.StatusAccepted, http.Header{"Location": {fmt.Sprintf("/redfish/v1/TaskMonitors/m%d", n)}}, ""
	}
	raid.task = func(_ string, read int) (int, string) {
		switch read {
		case 0:
			return http.StatusAccepted, ""
		case 1:
			return http.StatusServiceUnavailable, `{"error":{}}`
		case 2:
			return http.StatusInternalServerError, `{"error":{}}`
		}
		return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
	}
	r.requireProven(t, r.finish(t))
	if posts, _ := raid.sent(); !slices.Equal(posts, raid.paths) {
		t.Fatalf("posts %v, want one erase per drive", posts)
	}
}

// One failed read of the server or of the RAID controller around the erases
// is made again, whichever it is, and each drive is erased once.
func TestAReleaseWipeChecksAgainAroundABMCErase(t *testing.T) {
	for name, path := range map[string]string{"the server": systemPath, "the RAID controller": raidStorage} {
		for posts := range 2 {
			for nth := 1; nth <= 6; nth++ {
				t.Run(fmt.Sprintf("read %d of %s after %d erases", nth, name, posts), func(t *testing.T) {
					r, raid := newBMCReleaseTest(t)
					r.worker.BMCListWait = 0
					var mu sync.Mutex
					reads, erases := 0, false
					serve := r.bmc.extra
					r.bmc.extra = func(w http.ResponseWriter, req *http.Request) bool {
						at := strings.TrimSuffix(req.URL.Path, "/")
						waits := r.eraseIs(func(s *httpsboot.EraseStatus) bool { return s.State == httpsboot.EraseReady && s.AuthorizedAt == nil })
						mu.Lock()
						// The erases begin with a read of the controller, once
						// the boot settings are restored.
						erases = erases || waits && at == raidStorage
						ready := waits && erases
						mu.Unlock()
						if sent, _ := raid.sent(); ready && len(sent) == posts && req.Method == http.MethodGet && at == path {
							mu.Lock()
							reads++
							fail := reads == nth
							mu.Unlock()
							if fail {
								w.WriteHeader(http.StatusServiceUnavailable)
								return true
							}
						}
						return serve(w, req)
					}
					r.requireProven(t, r.finish(t))
					if sent, _ := raid.sent(); !slices.Equal(sent, raid.paths) {
						t.Fatalf("posts %v", sent)
					}
				})
			}
		}
	}
}

// One refused login is read past, a full RefusedRetry later. A second one
// before a read succeeds ends the wait, and so does a first one with no time
// left for another read. Each drive is sent one erase at most.
func TestAReleaseWipeReadsOnceMoreAfterARefusedLogin(t *testing.T) {
	const short = 300 * time.Millisecond
	running, done := `{"TaskState":"Running"}`, `{"TaskState":"Completed","TaskStatus":"OK"}`
	for name, tc := range map[string]struct {
		codes  []int
		retry  time.Duration
		reads  int
		proven bool
	}{
		"one refusal":                     {[]int{401, 200}, short, 2, true},
		"refusals with an answer between": {[]int{401, 202, 401, 200}, short, 4, true},
		"two refusals in a row":           {[]int{401, 401, 200}, short, 2, false},
		"an error between the refusals":   {[]int{401, 503, 403, 200}, short, 3, false},
		"no time left for one more read":  {[]int{401, 200}, time.Hour, 1, false},
	} {
		for _, uri := range []string{"/redfish/v1/TaskService/Tasks/", "/redfish/v1/TaskMonitors/"} {
			t.Run(name+" of "+uri, func(t *testing.T) {
				r, raid := newBMCReleaseTest(t)
				r.worker.RefusedRetry = tc.retry
				raid.answer = func(n int, _ string) (int, http.Header, string) {
					return http.StatusAccepted, http.Header{"Location": {fmt.Sprintf("%s%d", uri, n+1)}}, ""
				}
				var mu sync.Mutex
				var refused time.Time
				early := false
				raid.task = func(path string, read int) (int, string) {
					code := http.StatusOK
					if strings.HasSuffix(path, "/1") {
						code = tc.codes[min(read, len(tc.codes)-1)]
					}
					mu.Lock()
					defer mu.Unlock()
					early = early || !refused.IsZero() && time.Since(refused) < tc.retry
					refused = time.Time{}
					switch code {
					case http.StatusOK:
						return code, done
					case http.StatusAccepted:
						if strings.Contains(path, "/Tasks/") {
							code = http.StatusOK
						}
						return code, running
					case http.StatusUnauthorized, http.StatusForbidden:
						refused = time.Now()
					}
					return code, `{"error":{}}`
				}
				result := r.finish(t)
				if tc.proven {
					r.requireProven(t, result)
				} else {
					r.requireHeld(t, result, "may still be erasing")
				}
				posts, _ := raid.sent()
				raid.mu.Lock()
				reads := raid.reads[uri+"1"]
				raid.mu.Unlock()
				if want := map[bool]int{true: 2, false: 1}[tc.proven]; reads != tc.reads || len(posts) != want || early {
					t.Fatalf("%d task reads, want %d; posts %v; read again too early %v; result %+v", reads, tc.reads, posts, early, result)
				}
			})
		}
	}
}

// A BMC that presents another key while the task runs ends the wait at once,
// long before the time for the erases does.
func TestAReleaseWipeStopsAtAnotherKey(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	other := newLab(t).server.TLS.Certificates
	raid.task = func(string, int) (int, string) { return http.StatusOK, `{"TaskState":"Running"}` }
	serve, server := r.bmc.extra, r.bmc.lab.server
	r.bmc.extra = func(w http.ResponseWriter, req *http.Request) bool {
		if strings.HasPrefix(req.URL.Path, "/redfish/v1/TaskService/Tasks/1") {
			// The next request opens another connection.
			server.TLS.Certificates = other
			w.Header().Set("Connection", "close")
		}
		return serve(w, req)
	}
	started := time.Now()
	r.requireHeld(t, r.finish(t), "could not be followed to its end")
	raid.mu.Lock()
	defer raid.mu.Unlock()
	if reads := raid.reads["/redfish/v1/TaskService/Tasks/1"]; reads != 1 || len(raid.posts) != 1 || time.Since(started) > 30*time.Second {
		t.Fatalf("%d task reads, posts %v, after %s", reads, raid.posts, time.Since(started))
	}
}

// Each way the BMC erase cannot be shown done stops the wipe before the
// installer is authorized, sends no further erase, and proves nothing.
func TestAReleaseWipeStopsWhenTheBMCEraseIsNotShownDone(t *testing.T) {
	for name, tc := range map[string]struct {
		edit  func(*raidLab)
		says  string
		posts int
	}{
		"a task that completes Critical": {func(l *raidLab) {
			l.task = func(string, int) (int, string) {
				return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"Critical"}`
			}
		}, "did not complete", 1},
		"a task that ends in an exception": {func(l *raidLab) {
			l.task = func(string, int) (int, string) { return http.StatusOK, `{"TaskState":"Exception"}` }
		}, "did not complete", 1},
		"a task with no state": {func(l *raidLab) {
			l.task = func(string, int) (int, string) { return http.StatusOK, `{"TaskStatus":"OK"}` }
		}, "did not complete", 1},
		"a task that never ends": {func(l *raidLab) {
			l.task = func(string, int) (int, string) { return http.StatusOK, `{"TaskState":"Starting"}` }
		}, "did not end in", 1},
		"a monitor that fails": {func(l *raidLab) {
			l.answer = func(int, string) (int, http.Header, string) {
				return http.StatusAccepted, http.Header{"Location": {"/redfish/v1/TaskMonitors/m"}}, ""
			}
			l.task = func(string, int) (int, string) { return http.StatusInternalServerError, `{"error":{}}` }
		}, "did not end in time", 1},
		"a monitor that ends with no task state": {func(l *raidLab) {
			l.answer = func(int, string) (int, http.Header, string) {
				return http.StatusAccepted, http.Header{"Location": {"/redfish/v1/TaskMonitors/m"}}, ""
			}
			l.task = func(string, int) (int, string) { return http.StatusOK, `<html>error</html>` }
		}, "did not complete", 1},
		"a monitor whose task has no state": {func(l *raidLab) {
			l.answer = func(int, string) (int, http.Header, string) {
				return http.StatusAccepted, http.Header{"Location": {"/redfish/v1/TaskService/Tasks/m/Monitor"}}, ""
			}
			l.task = func(path string, _ int) (int, string) {
				if strings.HasSuffix(path, "/Monitor") {
					return http.StatusNoContent, ""
				}
				return http.StatusOK, `{"TaskStatus":"OK"}`
			}
		}, "did not complete", 1},
		"a 202 that names no task": {func(l *raidLab) {
			l.answer = func(int, string) (int, http.Header, string) { return http.StatusAccepted, nil, `{}` }
		}, "may have been sent, and its outcome is unknown", 1},
		"the second drive's task fails": {func(l *raidLab) {
			l.task = func(path string, _ int) (int, string) {
				if strings.HasSuffix(path, "/2") {
					return http.StatusOK, `{"TaskState":"Killed"}`
				}
				return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
			}
		}, "the BMC erased disk-4 before it", 2},
		"a controller with a volume": {func(l *raidLab) { l.volumes = 1 }, "holds 1 volumes", 0},
		"a drive the controller lists on a backplane": {func(l *raidLab) {
			l.paths[0] = "/redfish/v1/Chassis/NVMeSSD.1.Group.0.StorageBackplane/Drives/Disk.Bay.3"
		}, "not under a HA-RAID storage enclosure", 0},
		"a second drive the controller lists on a backplane": {func(l *raidLab) {
			l.paths[1] = "/redfish/v1/Chassis/NVMeSSD.1.Group.0.StorageBackplane/Drives/Disk.Bay.3"
		}, "drive disk-5 is listed at", 0},
		"a BMC task that has not ended": {func(l *raidLab) { l.running = true }, "runs task /redfish/v1/TaskService/Tasks/99", 0},
		"a BMC that reports another server": {func(l *raidLab) { l.serial = "EXAMPLE-OTHER-SERVER" },
			"another serial number or system UUID before the BMC erases", 0},
		"a drive listed with another size": {func(l *raidLab) { l.sizes[0]++ }, "drive disk-4 with another size than its plan", 0},
		"a serial number listed twice": {func(l *raidLab) {
			l.paths = append(l.paths, raidEnclosure+"/Drives/Disk.Bay.2")
			l.serials, l.sizes = append(l.serials, l.serials[0]), append(l.sizes, hiddenBytes)
		}, "list drive disk-4 more than once", 0},
		"a drive replaced after the first erase": {func(l *raidLab) {
			// The first erase ends at once, so a slow run cannot time it out.
			l.task = func(string, int) (int, string) {
				return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
			}
			answer := l.answer
			l.answer = func(n int, drive string) (int, http.Header, string) {
				l.mu.Lock()
				l.serials[1] = "EXAMPLE-RAID-C"
				l.mu.Unlock()
				return answer(n, drive)
			}
		}, "lists drive disk-5 by its serial number; nothing was sent; the BMC erased disk-4 before it", 1},
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			r.worker.BMCEraseWait = 2 * time.Second
			tc.edit(raid)
			result := r.finish(t)
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, tc.says) {
				t.Fatalf("result %+v, want a failure that says %q", result, tc.says)
			}
			if r.proven(result) == nil {
				t.Fatal("a failed wipe's evidence proves the drives")
			}
			if posts, _ := raid.sent(); len(posts) != tc.posts {
				t.Fatalf("posts %v, want %d", posts, tc.posts)
			}
			if len(r.authorizations()) != 0 || len(r.eraser.wrote()) != 0 {
				t.Fatal("the installer was authorized after the BMC erase failed")
			}
			if strings.Contains(tc.says, "the BMC erased disk-4 before it") {
				if drives := bmcEvidence(t, result.Evidence); len(drives) != 1 || drives[0].Name != "disk-4" {
					t.Fatalf("the evidence keeps the drive the BMC erased: %+v", drives)
				}
			}
		})
	}
}

// A manager that does not take the BMC's task as proof gets no BMC erase,
// and neither does a plan the site cannot erase.
func TestAReleaseWipeSendsNoBMCEraseTheManagerWouldNotCount(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	delete(r.work.Snapshot.Extra, custody.SnapshotWipeBMCErase)
	if refusal := r.worker.CheckInputs(r.work); refusal == nil || !strings.Contains(refusal.Message, "through the BMC (none)") {
		t.Fatalf("refusal %+v", refusal)
	}
	result := r.finish(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "through the BMC") {
		t.Fatalf("result %+v", result)
	}
	only := bmcSpec()
	only.Drives = only.Drives[4:]
	r.assign(only)
	r.work.Snapshot.Extra[custody.SnapshotWipeBMCErase] = custody.WipeBMCEraseAccepted
	if refusal := r.worker.CheckInputs(r.work); refusal == nil || !strings.Contains(refusal.Message, "every planned drive sits behind a RAID controller") {
		t.Fatalf("refusal %+v", refusal)
	}
	if posts, _ := raid.sent(); len(posts) != 0 {
		t.Fatalf("posts %v", posts)
	}
}

// The site reports the BMC erase, so the manager binds a server whose drives
// behind a RAID controller it plans for it.
func TestTheReleaseWipeReportsItsBMCErase(t *testing.T) {
	capability := HTTPSDeviceWipe{}.WipeCapability()
	if !slices.Equal(capability.BMCMethods, []ops.CleaningMethod{ops.MethodBMCSecureErase}) {
		t.Fatalf("capability %+v", capability)
	}
	if err := custody.ErasableBy([]custody.WipeCapability{capability}, bmcSpec().Drives); err != nil {
		t.Fatal(err)
	}
}

// stopInTask runs the wipe and stops its site process at the first read of a
// BMC erase task.
func (r *releaseTest) stopInTask(t *testing.T, raid *raidLab) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	raid.mu.Lock()
	raid.onRead = func(string, int) { stop() }
	raid.mu.Unlock()
	if result, err := r.start(ctx); err == nil {
		t.Fatalf("the stopped site process stored %+v", result)
	}
	raid.mu.Lock()
	raid.onRead = nil
	raid.mu.Unlock()
}

func TestAReleaseWipeSurvivesASiteRestartAroundTheBMCErase(t *testing.T) {
	// Once authorized, the installer powers the server off when its own drives
	// are erased. A process that lost its journal then has no record of the BMC
	// erases, sends none again, and the wipe fails. Here the installer would
	// finish while such an erase still runs.
	t.Run("lost while the installer erases", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		finish := sync.OnceFunc(goOn)
		defer finish()
		raid.mu.Lock()
		raid.task = func(string, int) (int, string) {
			raid.mu.Lock()
			defer raid.mu.Unlock()
			raid.running = true
			return http.StatusOK, `{"TaskState":"Running"}`
		}
		raid.onRead = func(string, int) {
			finish()
			for deadline := time.Now().Add(runBound); r.bmc.power() != "Off" && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
		}
		raid.mu.Unlock()
		r.worker.BMCEraseWait = 2 * time.Second
		result := r.finish(t)
		if posts, _ := raid.sent(); len(posts) != 2 {
			t.Fatalf("%d erases sent again to an authorized installer's server, which is now %s: %+v", len(posts)-2, r.bmc.power(), result)
		}
		r.requireHeld(t, result, "the proof of those erases")
		if drives := bmcEvidence(t, result.Evidence); len(drives) != 0 || r.bmc.power() != "Off" {
			t.Fatalf("BMC evidence %+v, power %s", drives, r.bmc.power())
		}
	})
	// A task an earlier process left running stops the wipe: no erase is
	// sent while the BMC has one that has not ended.
	t.Run("lost with a BMC task still running", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		goOn := r.stopDuring(t, 2)
		raid.mu.Lock()
		raid.running = true
		raid.mu.Unlock()
		defer goOn()
		result := r.finish(t)
		if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the proof of those erases") || r.proven(result) == nil {
			t.Fatalf("result %+v", result)
		}
		if posts, _ := raid.sent(); len(posts) != 2 {
			t.Fatalf("posts %v", posts)
		}
		var evidence ops.WipeEvidence
		_ = json.Unmarshal(result.Evidence, &evidence)
		if len(evidence.Drives) != 4 || len(evidence.WipedDisks) != 2 {
			t.Fatalf("the evidence keeps what the installer erased: %+v", evidence)
		}
		if r.bmc.power() != "On" || !strings.Contains(result.Message, "may still be erasing a drive, so the undo sent the server no power off, and it reads On") {
			t.Fatalf("power %s, result %+v, want the server left on while the BMC runs a task", r.bmc.power(), result)
		}
	})
	// The server may be off by the time the undo leaves its power alone.
	t.Run("lost with a BMC task still running, and the server went off", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		defer r.stopDuring(t, 2)()
		raid.mu.Lock()
		raid.running = true
		raid.mu.Unlock()
		r.bmc.powerOff()
		r.requireHeld(t, r.finish(t), "the undo sent the server no power off, and it reads Off")
	})
	// A process stopped and run again keeps its journal, and with it the proof.
	// It follows the installer, or records what it finished.
	for name, stop := range map[string]func(*releaseTest){
		"stopped while the installer erases": func(r *releaseTest) { r.stopDuring(t, 2)() },
		"stopped once the installer finished": func(r *releaseTest) {
			r.stopAt(t, func(s *httpsboot.EraseStatus) bool { return s.State == httpsboot.EraseDone })
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			first := r.runner
			stop(r)
			r.runner = first
			result := r.finish(t)
			r.requireProven(t, result)
			if posts, _ := raid.sent(); !slices.Equal(posts, raid.paths) || len(bmcEvidence(t, result.Evidence)) != 2 {
				t.Fatalf("posts %v, evidence %s", posts, result.Evidence)
			}
		})
	}
	// A process lost while it follows a BMC erase task leaves the installer
	// holding the server. The next process waits for that task to end, has no
	// proof of it, and erases the drives again.
	for name, ends := range map[string]bool{"lost while the BMC erases": true, "lost while the BMC erases, and the task never ends": false} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			done := raid.task
			raid.task = func(string, int) (int, string) { return http.StatusOK, `{"TaskState":"Running"}` }
			raid.running = false
			r.stopInTask(t, raid)
			r.restart()
			raid.mu.Lock()
			raid.running, raid.task = true, done
			raid.mu.Unlock()
			if r.bmc.power() != "On" || !r.eraseIs(func(s *httpsboot.EraseStatus) bool { return s.State == httpsboot.EraseReady }) {
				t.Fatal("the stopped site process did not leave the installer holding the server")
			}
			if ends {
				r.worker.BMCListWait = runBound
				time.AfterFunc(50*time.Millisecond, func() {
					raid.mu.Lock()
					defer raid.mu.Unlock()
					raid.running = false
				})
			}
			result := r.finish(t)
			posts, held := raid.sent()
			if ends {
				r.requireProven(t, result)
				if !slices.Equal(posts, []string{raid.paths[0], raid.paths[0], raid.paths[1]}) || slices.Contains(held, false) || len(r.authorizations()) != 1 {
					t.Fatalf("posts %v (held %v), authorized %d times", posts, held, len(r.authorizations()))
				}
				return
			}
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "runs task") || r.proven(result) == nil || len(posts) != 1 || len(r.eraser.wrote()) != 0 || r.bmc.power() != "On" {
				t.Fatalf("result %+v, posts %v, wrote %v, power %s", result, posts, r.eraser.wrote(), r.bmc.power())
			}
		})
	}
	// The next process cannot tell whether the BMC erased its drives when the
	// installer or its window ended before the authorization.
	for name, end := range map[string]func(*httpsboot.WindowStatus){
		"lost while the BMC erases, and the installer gave up": func(s *httpsboot.WindowStatus) {
			s.Erase.State, s.Erase.Code = httpsboot.InstallerFailed, "erase-not-authorized"
		},
		"lost while the BMC erases, and the window closed": func(s *httpsboot.WindowStatus) { s.Closed = true },
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			r.stopInTask(t, raid)
			r.restart()
			r.endpoint.change(r.bmc.key, end)
			r.requireHeld(t, r.finish(t), "which drives were erased is unknown")
			if posts, _ := raid.sent(); len(posts) != 1 {
				t.Fatalf("posts %v", posts)
			}
		})
	}
	t.Run("lost while the installer erases other drives", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		defer r.stopDuring(t, 2)()
		r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) {
			s.Erase.Disks = append(slices.Clone(s.Erase.Disks), httpsboot.ErasedDisk{Serial: "EXAMPLE-NVME-Z", SizeBytes: releaseDriveBytes})
		})
		r.requireHeld(t, r.finish(t), "other drives than the wipe plans")
		if posts, _ := raid.sent(); len(posts) != 2 {
			t.Fatalf("posts %v", posts)
		}
	})
	// A process stopped and run again keeps its journal, follows the task it
	// journaled, and sends no second erase. The BMC lists that task as running
	// until it ends, which does not refuse the drives still to erase.
	t.Run("stopped while the BMC erases", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		raid.task = func(_ string, read int) (int, string) {
			raid.mu.Lock()
			defer raid.mu.Unlock()
			raid.running = read < 1
			if raid.running {
				return http.StatusOK, `{"TaskState":"Running"}`
			}
			return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
		}
		r.stopInTask(t, raid)
		result := r.finish(t)
		r.requireProven(t, result)
		if posts, _ := raid.sent(); !slices.Equal(posts, raid.paths) {
			t.Fatalf("posts %v", posts)
		}
	})
	// A process whose task step was journaled done, and whose done step was
	// not, has no outcome in its journal. It reads the task again, sends no
	// second erase, and records the task's state.
	t.Run("stopped between the task and its evidence", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		completed := false
		raid.task = func(string, int) (int, string) {
			raid.mu.Lock()
			defer raid.mu.Unlock()
			if completed {
				return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
			}
			return http.StatusOK, `{"TaskState":"Running"}`
		}
		r.stopInTask(t, raid)
		journal, err := r.runner.Store.Journal(r.work.Device)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(journal, func(e site.Entry) bool { return e.Step == stepBMCTaskPrefix+"disk-4" })
		if index < 0 || slices.ContainsFunc(journal, func(e site.Entry) bool { return e.Step == stepBMCDonePrefix+"disk-4" }) {
			t.Fatalf("journal %+v", journal)
		}
		if err := r.runner.Store.Done(r.work.Device, journal[index].Fence, journal[index].Operation, journal[index].Step); err != nil {
			t.Fatal(err)
		}
		raid.mu.Lock()
		completed = true
		raid.mu.Unlock()
		result := r.finish(t)
		r.requireProven(t, result)
		if posts, _ := raid.sent(); !slices.Equal(posts, raid.paths) {
			t.Fatalf("posts %v", posts)
		}
		drives := bmcEvidence(t, result.Evidence)
		if len(drives) != 2 || drives[0].BMCTask.State != "Completed" || drives[0].BMCTask.SerialNumber != hiddenSerials[0] || drives[0].BMCTask.CapacityBytes != hiddenBytes {
			t.Fatalf("evidence %+v", drives)
		}
	})
	_ = httpsboot.EraseDone
}

// A wipe that fails after its BMC erases ended says so, or the manager could
// not tell its end from an erase still running and would not reset the BMC.
func TestAReleaseWipeThatFailsAfterTheBMCErasesShowsThemEnded(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	// The window closes once both erases are recorded.
	r.endpoint.onRead = func(int) {
		if r.journaled(stepReleaseBMCErased) {
			r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) { s.Closed = true })
		}
	}
	result := r.finish(t)
	if posts, _ := raid.sent(); result.Phase != ops.PhaseFailed || len(posts) != 2 {
		t.Fatalf("result %+v after %d erases", result, len(posts))
	}
	if drives := bmcEvidence(t, result.Evidence); len(drives) != 2 {
		t.Fatalf("BMC evidence %+v", drives)
	}
}

// The BMC of a server that is off may list no drive behind its RAID
// controller. The wipe boots the installer first, waits for the BMC to list
// the drives, and leaves the server off.
func TestAReleaseWipeWaitsForTheBMCToListTheHiddenDrives(t *testing.T) {
	t.Run("listed a while after the boot", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.worker.BMCListWait = runBound
		var looks atomic.Int64
		raid.lists = func() bool { return r.bmc.power() == "On" && looks.Add(1) > 20 }
		r.requireProven(t, r.finish(t))
		if posts, held := raid.sent(); !slices.Equal(posts, raid.paths) || slices.Contains(held, false) {
			t.Fatalf("posts %v (held %v)", posts, held)
		}
	})
	// starting has the BMC answer some reads of the RAID controller, after the
	// first ones, as one that still starts does.
	starting := func(r *releaseTest, raid *raidLab, first int64, answer http.HandlerFunc) *atomic.Int64 {
		var early atomic.Int64
		r.bmc.extra = func(w http.ResponseWriter, request *http.Request) bool {
			if request.Method == http.MethodGet && strings.TrimSuffix(request.URL.Path, "/") == raidStorage {
				if read := early.Add(1); read > first && read <= first+5 {
					answer(w, request)
					return true
				}
			}
			return raid.serve(w, request)
		}
		return &early
	}
	for name, answer := range map[string]http.HandlerFunc{
		"unavailable at first": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"missing at first":     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
		"malformed at first":   func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
	} {
		// The identity check reads the controller twice, then the drives are
		// looked for.
		for when, first := range map[string]int64{"for the identity": 0, "for the drives": 2} {
			t.Run(name+" "+when, func(t *testing.T) {
				r, raid := newBMCReleaseTest(t)
				r.worker.BMCListWait = runBound
				reads := starting(r, raid, first, answer)
				r.requireProven(t, r.finish(t))
				if reads.Load() <= first+5 {
					t.Fatalf("%d reads", reads.Load())
				}
			})
		}
	}
	t.Run("a refused login is not repeated", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.worker.BMCListWait = runBound
		reads := starting(r, raid, 0, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
		r.requireHeld(t, r.finish(t), "could not be read")
		if posts, _ := raid.sent(); len(posts) != 0 || reads.Load() > 3 {
			t.Fatalf("posts %v after %d reads", posts, reads.Load())
		}
	})
	t.Run("without a size at first", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.worker.BMCListWait = runBound
		var looks atomic.Int64
		raid.sizes[1] = 0
		raid.lists = func() bool {
			if looks.Add(1) == 5 {
				raid.mu.Lock()
				raid.sizes[1] = hiddenBytes
				raid.mu.Unlock()
			}
			return true
		}
		r.requireProven(t, r.finish(t))
		if looks.Load() < 5 {
			t.Fatalf("%d looks", looks.Load())
		}
	})
	// A refusal that waiting cannot clear comes at once.
	for name, edit := range map[string]func(*raidLab){
		"a volume":           func(l *raidLab) { l.volumes = 1 },
		"another size":       func(l *raidLab) { l.sizes[0]++ },
		"a disallowed path":  func(l *raidLab) { l.paths[0] = backplaneDrive },
		"listed twice":       func(l *raidLab) { l.serials[1] = l.serials[0] },
		"twice, one unsized": func(l *raidLab) { l.serials[1], l.sizes[0] = l.serials[0], 0 },
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			r.worker.BMCListWait = runBound
			var looks atomic.Int64
			raid.lists = func() bool { looks.Add(1); return true }
			edit(raid)
			r.requireHeld(t, r.finish(t), "nothing was sent")
			if posts, _ := raid.sent(); len(posts) != 0 || looks.Load() > 4 {
				t.Fatalf("posts %v after %d looks", posts, looks.Load())
			}
		})
	}
	t.Run("the server was reset meanwhile", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.worker.BMCListWait = runBound
		clock := withResetClock(r.bmc)
		var looks atomic.Int64
		raid.lists = func() bool {
			if looks.Add(1) == 3 {
				clock.move()
			}
			return looks.Load() > 6
		}
		r.requireHeld(t, r.finish(t), "the server was reset")
		if posts, _ := raid.sent(); len(posts) != 0 {
			t.Fatalf("posts %v", posts)
		}
	})
	t.Run("the site process is asked to stop meanwhile", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.worker.BMCListWait = runBound
		var listed atomic.Bool
		raid.lists = func() bool {
			if !listed.Load() {
				r.runner.Leave()
			}
			return listed.Load()
		}
		if result, err := r.start(context.Background()); !errors.Is(err, site.ErrLeft) {
			t.Fatalf("the leaving site process returned %+v, %v", result, err)
		}
		listed.Store(true)
		r.restart()
		r.requireProven(t, r.finish(t))
		if posts, held := raid.sent(); !slices.Equal(posts, raid.paths) || slices.Contains(held, false) {
			t.Fatalf("posts %v (held %v)", posts, held)
		}
	})
	t.Run("never listed", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		raid.lists = func() bool { return false }
		r.requireHeld(t, r.finish(t), "lists drive disk-4 by its serial number; nothing was sent")
		if posts, _ := raid.sent(); len(posts) != 0 || len(r.authorizations()) != 0 || r.bmc.power() != "Off" {
			t.Fatalf("posts %v, authorized %v, power %s", posts, r.authorizations(), r.bmc.power())
		}
	})
}

// The installer waits only so long for its authorization, so the time of the
// BMC erases counts for all drives together, from when it became ready.
func TestAReleaseWipeEndsItsBMCErasesBeforeTheInstallerGivesUp(t *testing.T) {
	if wait := (HTTPSDeviceWipe{}).bmcEraseWait(); wait+httpsboot.EraseLease > httpsboot.EraseSilence || (HTTPSDeviceWipe{}).bmcListWait() >= wait {
		t.Fatalf("the BMC erases may take %s of the installer's %s", wait, httpsboot.EraseSilence)
	}
	// The site's clock moves on by step at each erase.
	late := func(r *releaseTest, raid *raidLab, step time.Duration) {
		var ahead atomic.Int64
		r.worker.Boot.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
		answer := raid.answer
		raid.answer = func(n int, drive string) (int, http.Header, string) {
			ahead.Add(int64(step))
			return answer(n, drive)
		}
	}
	t.Run("two erases that fit together", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		late(r, raid, 10*time.Minute)
		r.requireProven(t, r.finish(t))
	})
	t.Run("two erases that only fit one by one", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		late(r, raid, 20*time.Minute)
		r.requireHeld(t, r.finish(t), "erase task for drive disk-5 did not end in time")
		if len(r.authorizations()) != 0 || r.bmc.power() != "On" {
			t.Fatalf("authorized %v, power %s", r.authorizations(), r.bmc.power())
		}
	})
	t.Run("no time left for the second", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		raid.task = func(string, int) (int, string) {
			return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
		}
		late(r, raid, 26*time.Minute)
		r.requireHeld(t, r.finish(t), "the time for the BMC erases ended")
		if posts, _ := raid.sent(); len(posts) != 1 || r.bmc.power() != "Off" {
			t.Fatalf("posts %v, power %s", posts, r.bmc.power())
		}
	})
	t.Run("an installer that became ready long before the takeover", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.stopInTask(t, raid)
		r.restart()
		ready := time.Now().Add(-26 * time.Minute)
		r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) { s.Erase.LastStatusAt = &ready })
		r.requireHeld(t, r.finish(t), "the time for the BMC erases ended")
		if posts, _ := raid.sent(); len(posts) != 1 {
			t.Fatalf("posts %v", posts)
		}
	})
}

// The installer must hold the server at each erase, not only at the first.
func TestAReleaseWipeSendsNoBMCEraseOnceTheInstallerNoLongerHoldsTheServer(t *testing.T) {
	for name, test := range map[string]struct {
		lose func(*releaseTest, *resetClock)
		says string
	}{
		"the server was reset": {func(_ *releaseTest, clock *resetClock) { clock.move() }, "the server was reset"},
		"the server is off":    {func(r *releaseTest, _ *resetClock) { r.bmc.powerOff() }, "could not be shown on"},
		"the installer gave up": {func(r *releaseTest, _ *resetClock) {
			r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) {
				s.Erase.State, s.Erase.Code = httpsboot.InstallerFailed, "erase-not-authorized"
			})
		}, "the installer is not waiting"},
		"the window closed": {func(r *releaseTest, _ *resetClock) {
			r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) { s.Closed = true })
		}, "the installer is not waiting"},
		"another process authorized the installer": {func(r *releaseTest, _ *resetClock) {
			r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) { s.Erase.AuthorizedAt = ptr.To(time.Now()) })
		}, "the installer is already authorized"},
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			ended := make(chan struct{})
			defer close(ended)
			r.eraser.between = func(int) { <-ended }
			clock, answer := withResetClock(r.bmc), raid.answer
			raid.answer = func(n int, drive string) (int, http.Header, string) {
				test.lose(r, clock)
				return answer(n, drive)
			}
			result := r.finish(t)
			r.requireHeld(t, result, test.says)
			if posts, _ := raid.sent(); len(posts) != 1 || len(r.authorizations()) != 0 || r.bmc.power() != "Off" {
				t.Fatalf("posts %v, authorized %v, power %s", posts, r.authorizations(), r.bmc.power())
			}
			if len(result.Evidence) != 0 {
				t.Fatalf("the evidence names an erase: %s", result.Evidence)
			}
		})
	}
}

// The hold is checked again after the last erase, and an erase that ended
// without it is not in the evidence.
func TestAReleaseWipeChecksTheHoldAgainAfterTheLastBMCErase(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	answer := raid.answer
	raid.answer = func(n int, drive string) (int, http.Header, string) {
		if n == 1 {
			r.bmc.powerOff()
		}
		return answer(n, drive)
	}
	result := r.finish(t)
	r.requireHeld(t, result, "is not shown to hold the server after the BMC erase of drive disk-5")
	if drives := bmcEvidence(t, result.Evidence); len(drives) != 1 || drives[0].Name != "disk-4" {
		t.Fatalf("BMC evidence %+v, want disk-4", drives)
	}
}

// A wipe sends no power off while the BMC may still erase a drive: not in the
// boot that begins it, and not in the undo of one that failed.
func TestAReleaseWipePowersNoServerOffWhileTheBMCErases(t *testing.T) {
	t.Run("a task from before the wipe", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.bmc.lab.mu.Lock()
		r.bmc.lab.power = "On"
		r.bmc.lab.mu.Unlock()
		raid.running = true
		result := r.finish(t)
		if _, resets := r.bmc.counts(); result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "runs task") || r.windowOpened() || len(resets) != 0 {
			t.Fatalf("result %+v, window opened %v, resets %v", result, r.windowOpened(), resets)
		}
	})
	for name, test := range map[string]struct {
		listed bool
		state  string
		power  string
	}{
		"a task that outlasts the wait":             {true, "Running", "On"},
		"one the BMC does not list":                 {false, "Running", "On"},
		"a failed task beside one that still runs":  {true, "Exception", "On"},
		"a failed task and none that has not ended": {false, "Exception", "Off"},
		"a task with no state Fleet can read":       {false, "", "On"},
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			r.worker.BMCEraseWait = 2 * time.Second
			raid.task = func(string, int) (int, string) {
				raid.mu.Lock()
				defer raid.mu.Unlock()
				raid.running = test.listed
				return http.StatusOK, `{"TaskState":"` + test.state + `"}`
			}
			result := r.finish(t)
			r.requireHeld(t, result, "")
			if r.bmc.power() != test.power || strings.Contains(result.Message, "may still be erasing") != (test.power == "On") {
				t.Fatalf("power %s, result %+v, want the server %s", r.bmc.power(), result, test.power)
			}
		})
	}
	// The BMC lists no task in any of these.
	unlisted := func(t *testing.T, r *releaseTest, result custody.SiteResult) {
		t.Helper()
		r.requireHeld(t, result, "may still be erasing")
		if _, resets := r.bmc.counts(); r.bmc.power() != "On" || slices.Contains(resets, "ForceOff") {
			t.Fatalf("power %s, resets %v, want the server left on", r.bmc.power(), resets)
		}
	}
	for name, answer := range map[string]func(int, string) (int, http.Header, string){
		"an erase whose request failed": func(int, string) (int, http.Header, string) {
			return http.StatusInternalServerError, nil, `{"error":{}}`
		},
		"an erase that names no task": func(int, string) (int, http.Header, string) { return http.StatusAccepted, nil, `{}` },
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			raid.answer = answer
			unlisted(t, r, r.finish(t))
		})
	}
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(fmt.Sprintf("a task monitor that answers %d", code), func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			if code >= 500 {
				// It is read again until the wait ends.
				r.worker.BMCEraseWait = 2 * time.Second
			}
			r.worker.RefusedRetry = 20 * time.Millisecond
			raid.answer = func(int, string) (int, http.Header, string) {
				return http.StatusAccepted, http.Header{"Location": {"/redfish/v1/TaskMonitors/m"}}, ""
			}
			raid.task = func(string, int) (int, string) { return code, `{"error":{}}` }
			result := r.finish(t)
			unlisted(t, r, result)
			if posts, _ := raid.sent(); len(posts) != 1 || !strings.Contains(result.Message, "its outcome is unknown") {
				t.Fatalf("posts %v, result %+v", posts, result)
			}
		})
	}
	t.Run("a deadline that passes during an erase", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		raid.task = func(string, int) (int, string) { return http.StatusOK, `{"TaskState":"Running"}` }
		r.stopInTask(t, raid)
		r.work.AdmittedAt, r.work.Deadline = time.Now().Add(-time.Hour), time.Now().Add(-time.Second)
		unlisted(t, r, r.finish(t))
	})
	t.Run("a process stopped before it recorded the task", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		raid.answer = func(int, string) (int, http.Header, string) {
			stop()
			return http.StatusAccepted, nil, `{}`
		}
		if result, err := r.start(ctx); err == nil {
			t.Fatalf("the stopped site process stored %+v", result)
		}
		result := r.finish(t)
		unlisted(t, r, result)
		if posts, _ := raid.sent(); len(posts) != 1 {
			t.Fatalf("posts %v", posts)
		}
	})
}
