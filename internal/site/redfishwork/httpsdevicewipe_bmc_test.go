package redfishwork

import (
	"context"
	"encoding/json"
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
	// opened records, for each POST, whether the erase window was open.
	opened []bool
	reads  map[string]int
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
		l.test.endpoint.mu.Lock()
		_, open := l.test.endpoint.requests[l.lab.key]
		l.test.endpoint.mu.Unlock()
		l.mu.Lock()
		drive := strings.TrimSuffix(path, "/Actions/Drive.SecureErase")
		n := len(l.posts)
		l.posts, l.opened = append(l.posts, drive), append(l.opened, open)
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
		_ = json.NewEncoder(w).Encode(doc)
		return true
	}
	return false
}

func (l *raidLab) sent() ([]string, []bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.posts), slices.Clone(l.opened)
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
// the BMC erases the drives behind the HA-RAID controller before the
// installer boots, and the installer is told only of the drives it can find.
func TestAReleaseWipeErasesDrivesBehindARAIDControllerThroughTheBMC(t *testing.T) {
	r, raid := newBMCReleaseTest(t)
	result := r.finish(t)
	r.requireProven(t, result)
	posts, opened := raid.sent()
	if !slices.Equal(posts, raid.paths) || slices.Contains(opened, true) {
		t.Fatalf("posts %v (window open %v), want one erase per hidden drive before the window", posts, opened)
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

// Each way the BMC erase cannot be shown done stops the wipe before the
// installer boots, sends no further erase, and proves nothing.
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
		}, "did not complete", 1},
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
			r.worker.BMCEraseWait = 100 * time.Millisecond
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
			if r.windowOpened() || len(r.eraser.wrote()) != 0 {
				t.Fatal("the installer was booted after the BMC erase failed")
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

// onceTakenOver has the erase go on only once the next site process follows
// it.
func (r *releaseTest) onceTakenOver(goOn func()) {
	var reads atomic.Int64
	r.endpoint.onRead = func(int) {
		if reads.Add(1) == 3 {
			goOn()
		}
	}
}

func TestAReleaseWipeSurvivesASiteRestartAroundTheBMCErase(t *testing.T) {
	// A process that lost its journal while the installer erased finds no
	// record of the BMC erases, and erases those drives again once the
	// installer is done, with the BMC running no task.
	t.Run("lost while the installer erases", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		r.onceTakenOver(r.stopDuring(t, 2))
		result := r.finish(t)
		r.requireProven(t, result)
		posts, opened := raid.sent()
		if len(posts) != 4 || !slices.Equal(opened, []bool{false, false, true, true}) || len(r.authorizations()) != 1 {
			t.Fatalf("posts %v (window open %v), authorized %d times", posts, opened, len(r.authorizations()))
		}
		if drives := bmcEvidence(t, result.Evidence); len(drives) != 2 || drives[0].BMCTask.Task != "/redfish/v1/TaskService/Tasks/3" {
			t.Fatalf("evidence %+v", drives)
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
		r.onceTakenOver(goOn)
		result := r.finish(t)
		if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "runs task") || r.proven(result) == nil {
			t.Fatalf("result %+v", result)
		}
		if posts, _ := raid.sent(); len(posts) != 2 {
			t.Fatalf("posts %v", posts)
		}
		var evidence ops.WipeEvidence
		_ = json.Unmarshal(result.Evidence, &evidence)
		if len(evidence.Drives) != 4 || len(evidence.WipedDisks) != 4 {
			t.Fatalf("the evidence keeps what the installer erased: %+v", evidence)
		}
	})
	// A process lost while it follows a BMC erase task leaves no window: the
	// next process cannot tell what ran, sends nothing, and proves nothing.
	t.Run("lost while the BMC erases", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		reached := make(chan struct{})
		var once sync.Once
		raid.task = func(string, int) (int, string) { return http.StatusOK, `{"TaskState":"Running"}` }
		raid.onRead = func(string, int) { once.Do(func() { close(reached) }) }
		ctx, stop := context.WithCancel(context.Background())
		go func() { <-reached; stop() }()
		if result, err := r.start(ctx); err == nil {
			t.Fatalf("the stopped site process stored %+v", result)
		}
		r.restart()
		raid.mu.Lock()
		raid.onRead = nil
		raid.mu.Unlock()
		result := r.finish(t)
		if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "outcome is unknown") || r.proven(result) == nil {
			t.Fatalf("result %+v", result)
		}
		if posts, _ := raid.sent(); len(posts) != 1 || r.windowOpened() {
			t.Fatalf("posts %v, window opened %v", posts, r.windowOpened())
		}
	})
	// A process stopped and run again keeps its journal, follows the task it
	// journaled, and sends no second erase. The BMC lists that task as running
	// until it ends, which does not refuse the drives still to erase.
	t.Run("stopped while the BMC erases", func(t *testing.T) {
		r, raid := newBMCReleaseTest(t)
		reached := make(chan struct{})
		var once sync.Once
		raid.task = func(_ string, read int) (int, string) {
			raid.mu.Lock()
			defer raid.mu.Unlock()
			raid.running = read < 1
			if raid.running {
				return http.StatusOK, `{"TaskState":"Running"}`
			}
			return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
		}
		raid.onRead = func(string, int) { once.Do(func() { close(reached) }) }
		ctx, stop := context.WithCancel(context.Background())
		go func() { <-reached; stop() }()
		if result, err := r.start(ctx); err == nil {
			t.Fatalf("the stopped site process stored %+v", result)
		}
		raid.mu.Lock()
		raid.onRead = nil
		raid.mu.Unlock()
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
		reached := make(chan struct{})
		var once sync.Once
		completed := false
		raid.task = func(string, int) (int, string) {
			raid.mu.Lock()
			defer raid.mu.Unlock()
			if completed {
				return http.StatusOK, `{"TaskState":"Completed","TaskStatus":"OK"}`
			}
			return http.StatusOK, `{"TaskState":"Running"}`
		}
		raid.onRead = func(string, int) { once.Do(func() { close(reached) }) }
		ctx, stop := context.WithCancel(context.Background())
		go func() { <-reached; stop() }()
		if result, err := r.start(ctx); err == nil {
			t.Fatalf("the stopped site process stored %+v", result)
		}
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
		raid.onRead, completed = nil, true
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
	r.worker.Boot.Now = fastClock()
	r.bmc.installer = func(l *installLab) {
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.ConfigTaken = ptr.To(true) })
	}
	result := r.finish(t)
	if posts, _ := raid.sent(); result.Phase != ops.PhaseFailed || len(posts) != 2 {
		t.Fatalf("result %+v after %d erases", result, len(posts))
	}
	if drives := bmcEvidence(t, result.Evidence); len(drives) != 2 {
		t.Fatalf("BMC evidence %+v", drives)
	}
}
