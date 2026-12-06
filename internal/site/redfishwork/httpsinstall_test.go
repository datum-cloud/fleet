package redfishwork

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

const (
	installSerial    = "NVME-TARGET-01"
	installImageURL  = "https://cloud.debian.example/debian-12-generic-amd64.raw"
	installImageHex  = "5555555555555555555555555555555555555555555555555555555555555555"
	installInstaller = "sha256:6666666666666666666666666666666666666666666666666666666666666666"
	installBootID    = "11111111-2222-4333-8444-555555555555"
)

var installSource = netip.MustParseAddr("192.0.2.22")

// fakeEndpoint is the central boot endpoint's evidence port: it keeps
// windows as the real endpoint does and lets the test play the firmware,
// the installer and the installed OS against them.
type fakeEndpoint struct {
	mu          sync.Mutex
	instance    string
	loader      string
	installer   string
	windows     map[string]*httpsboot.WindowStatus
	requests    map[string]httpsboot.OpenRequest
	opens       int
	closes      int
	openErr     error
	unreachable bool
	// dropOpen applies the open and then answers with an error, as a lost
	// response would.
	dropOpen bool
}

func newFakeEndpoint() *fakeEndpoint {
	return &fakeEndpoint{instance: "endpoint-a", loader: diagLoader, installer: installInstaller, windows: map[string]*httpsboot.WindowStatus{}, requests: map[string]httpsboot.OpenRequest{}}
}

func (e *fakeEndpoint) LoaderDigest(context.Context) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unreachable {
		return "", errors.New("unreachable")
	}
	return e.loader, nil
}

func (e *fakeEndpoint) OpenWindow(_ context.Context, key string, request httpsboot.OpenRequest) (httpsboot.WindowStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.opens++
	if e.openErr != nil {
		return httpsboot.WindowStatus{}, e.openErr
	}
	if err := request.Validate(key); err != nil {
		return httpsboot.WindowStatus{}, httpsboot.ErrWindowInvalid
	}
	if request.InstallerDigest != e.installer {
		return httpsboot.WindowStatus{}, httpsboot.ErrWindowConflict
	}
	if existing, ok := e.requests[key]; ok {
		if existing.Config.Report.Token != request.Config.Report.Token || existing.Fence != request.Fence {
			return httpsboot.WindowStatus{}, httpsboot.ErrWindowConflict
		}
		return *e.windows[key], nil
	}
	e.requests[key] = request
	e.windows[key] = &httpsboot.WindowStatus{Instance: e.instance, Operation: request.Operation, Fence: request.Fence, FetchOpen: true, ReportOpen: true}
	if e.dropOpen {
		return httpsboot.WindowStatus{}, errors.New("connection reset")
	}
	return *e.windows[key], nil
}

func (e *fakeEndpoint) Window(_ context.Context, key string) (httpsboot.WindowStatus, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unreachable {
		return httpsboot.WindowStatus{}, false, errors.New("unreachable")
	}
	status, ok := e.windows[key]
	if !ok {
		return httpsboot.WindowStatus{}, false, nil
	}
	copied := *status
	if status.Report != nil {
		report := *status.Report
		copied.Report = &report
	}
	return copied, true, nil
}

func (e *fakeEndpoint) CloseWindow(_ context.Context, key string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closes++
	if status, ok := e.windows[key]; ok {
		status.Closed, status.FetchOpen, status.ReportOpen = true, false, false
	}
	return nil
}

func (e *fakeEndpoint) change(key string, change func(*httpsboot.WindowStatus)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if status, ok := e.windows[key]; ok && !status.Closed {
		change(status)
	}
}

// restart forgets every window, as an endpoint restart does.
func (e *fakeEndpoint) restart() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.instance, e.windows, e.requests = e.instance+"-restarted", map[string]*httpsboot.WindowStatus{}, map[string]httpsboot.OpenRequest{}
}

func (e *fakeEndpoint) counts() (opens, closes int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.opens, e.closes
}

func (e *fakeEndpoint) window(key string) (httpsboot.WindowStatus, bool) {
	status, found, _ := e.Window(context.Background(), key)
	return status, found
}

// installLab is the server behind its BMC. Powered on with this install's
// one-time HTTPS boot armed, it runs installer; powered on otherwise, it
// boots its disk and runs disk.
type installLab struct {
	*diagBMC
	endpoint  *fakeEndpoint
	key       string
	installer func(*installLab)
	disk      func(*installLab)
	// onPower runs in the request, before the power-on response.
	onPower func()
}

func (l *installLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/Actions/ComputerSystem.Reset") {
		l.diagBMC.ServeHTTP(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var reset struct{ ResetType string }
	json.Unmarshal(body, &reset)
	l.diagBMC.mu.Lock()
	armed := l.enabled == "Once" && l.target == "UefiHttp" && string(l.uri) == `"`+diagURL+`"`
	trusted := l.certificate
	l.diagBMC.mu.Unlock()
	if l.onPower != nil && reset.ResetType == "On" {
		l.onPower()
	}
	l.diagBMC.ServeHTTP(w, r)
	if reset.ResetType != "On" {
		return
	}
	switch {
	case armed && trusted && l.installer != nil:
		go l.installer(l)
	case !armed && l.disk != nil:
		go l.disk(l)
	}
}

func (l *installLab) powerOff() {
	l.lab.mu.Lock()
	l.lab.power = "Off"
	l.lab.mu.Unlock()
}

func (l *installLab) power() string {
	l.lab.mu.Lock()
	defer l.lab.mu.Unlock()
	return l.lab.power
}

// installs runs the installer to the end: every file served, the disk
// written, the server off.
func installs(l *installLab) {
	time.Sleep(10 * time.Millisecond)
	l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
		s.Served = httpsboot.Served{Script: true, Vmlinuz: true, Initrd: true, Config: true}
		s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
	})
	time.Sleep(10 * time.Millisecond)
	l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
		s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerWritten}
	})
	l.powerOff()
}

func goodReport() httpsboot.ReceivedReport {
	return httpsboot.ReceivedReport{SystemUUID: uuid, RootDiskSerial: installSerial, ImageDigest: "sha256:" + installImageHex, BootMode: httpsboot.BootModeUEFI,
		BootID: installBootID, ReceivedAt: time.Now().UTC(), From: installSource.String()}
}

// firstBootReport has the installed OS post report at its first boot.
func firstBootReport(change func(*httpsboot.ReceivedReport)) func(*installLab) {
	return func(l *installLab) {
		time.Sleep(10 * time.Millisecond)
		report := goodReport()
		if change != nil {
			change(&report)
		}
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Report = &report })
	}
}

type installRun struct {
	bmc      *installLab
	endpoint *fakeEndpoint
	runner   *site.Runner
	worker   HTTPSInstall
	spec     ops.DeviceInstallationSpec
	work     site.Assignment
}

func staffInstallSpec() ops.DeviceInstallationSpec {
	spec := ops.DeviceInstallationSpec{
		Image: ops.ImageInput{Name: "fleet-installer", Digest: installInstaller, FirmwareModes: []string{"UEFI"},
			Downloads: []ops.DownloadInput{{Name: httpsboot.OSDownloadName, Reference: installImageURL + "@sha256:" + installImageHex}}},
		BootInterface: "primary", TargetDisks: []string{httpsboot.TargetDisk(installSerial)}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
	}
	spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "install the OS"}
	return spec
}

func newInstallRun(t *testing.T) *installRun {
	t.Helper()
	diag := newDiagBMC(t)
	diag.lab.power = "Off"
	endpoint := newFakeEndpoint()
	bmc := &installLab{diagBMC: diag, endpoint: endpoint, installer: installs, disk: firstBootReport(nil)}
	diag.lab.server.Config.Handler = bmc
	r := runner(t, diag.lab)
	worker := HTTPSInstall{BootURL: httpsboot.BootURL{URL: diagURL, Addr: netip.MustParseAddr("192.0.2.152")}, LoaderDigest: diagLoader, InstallerDigest: installInstaller,
		RootPEM: diag.rootPEM, RootSHA256: rootFingerprint(t, diag.rootPEM), Endpoint: endpoint, Sources: map[string]netip.Addr{device: installSource},
		Poll: 5 * time.Millisecond, Settle: 20 * time.Millisecond, OffGrace: 200 * time.Millisecond}
	spec := staffInstallSpec()
	work := assignment(diag.lab, "DeviceInstallation", "staff", 1, spec)
	work.Snapshot.Extra = map[string]string{custody.ExtraDeliveryMethod: string(ops.DeliveryNetworkBoot)}
	bmc.key = httpsboot.WindowKey(work.Key())
	return &installRun{bmc: bmc, endpoint: endpoint, runner: r, worker: worker, spec: spec, work: work}
}

func (r *installRun) reassign(t *testing.T, spec ops.DeviceInstallationSpec) {
	t.Helper()
	snapshot := r.work.Snapshot
	r.spec = spec
	r.work = assignment(r.bmc.lab, "DeviceInstallation", "staff", 1, spec)
	r.work.Snapshot = snapshot
}

func (r *installRun) runWith(ctx context.Context) (custody.SiteResult, error) {
	r.runner.Kinds["DeviceInstallation"] = r.worker
	return r.runner.Run(ctx, r.work)
}

func (r *installRun) run(t *testing.T) (custody.SiteResult, ops.InstallationEvidence) {
	t.Helper()
	admitted := metav1.NewTime(time.Now().Add(-time.Second).Truncate(time.Second))
	result, err := r.runWith(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var evidence ops.InstallationEvidence
	if result.Phase == ops.PhaseSucceeded {
		if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
			t.Fatal(err)
		}
		finished := metav1.Now()
		operation := &ops.DeviceInstallation{Spec: r.spec, Status: ops.OperationStatus{Snapshot: &r.work.Snapshot, AdmittedAt: &admitted, FinishedAt: &finished}}
		kind := custody.DeviceInstallationKind()
		canonical, err := kind.Evidence(operation, result.Evidence)
		if err != nil {
			t.Fatalf("custody rejects the install's evidence: %v\n%s", err, result.Evidence)
		}
		if err := kind.ProvesSuccess(operation, canonical); err != nil {
			t.Fatalf("custody does not take the evidence as proof: %v\n%s", err, result.Evidence)
		}
	}
	return result, evidence
}

func (r *installRun) journal(t *testing.T) []string {
	t.Helper()
	entries, err := r.runner.Store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Step)
	}
	return names
}

// bootRequests are the Boot PATCHes and resets the BMC took.
func (r *installRun) bootRequests() (patches []map[string]json.RawMessage, resets []string) {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return append([]map[string]json.RawMessage(nil), r.bmc.patches...), append([]string(nil), r.bmc.resets...)
}

func (r *installRun) restored() bool {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return r.bmc.enabled == "Disabled" && (r.bmc.target == "None" || r.bmc.target == "") && (string(r.bmc.uri) == `""` || string(r.bmc.uri) == "null")
}

func TestHTTPSInstallSucceedsOnTheInstalledOSReport(t *testing.T) {
	r := newInstallRun(t)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	first := evidence.FirstBoot
	if first == nil || first.RootDiskSerial != installSerial || first.SystemUUID != uuid || first.From != installSource.String() || first.BootMode != "UEFI" {
		t.Fatalf("%+v", evidence)
	}
	if len(evidence.Steps) > 8 || strings.Contains(string(result.Evidence), "token") {
		t.Fatalf("evidence %s", result.Evidence)
	}
	if journal := r.journal(t); !slices.Equal(journal, HTTPSInstallSteps) || len(journal) > 8 {
		t.Fatalf("journal %v", journal)
	}
	patches, resets := r.bootRequests()
	if len(patches) != 2 || !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("%d patches, resets %v", len(patches), resets)
	}
	if arm := patches[0]; string(arm["BootSourceOverrideTarget"]) != `"UefiHttp"` || string(arm["HttpBootUri"]) != `"`+diagURL+`"` || string(arm["BootSourceOverrideEnabled"]) != `"Once"` {
		t.Fatalf("arm %v", arm)
	}
	if !r.restored() || r.bmc.power() != "On" {
		t.Fatal("the server is not left on with its boot settings restored")
	}
	status, _ := r.endpoint.window(r.bmc.key)
	if !status.Closed {
		t.Fatal("the window is still open")
	}
	r.endpoint.mu.Lock()
	request := r.endpoint.requests[r.bmc.key]
	r.endpoint.mu.Unlock()
	config := request.Config
	if request.Source != installSource.String() || request.Device != device || request.Operation != r.work.Key() || request.InstallerDigest != installInstaller ||
		config.Status != nil || config.SystemUUID != uuid || config.TargetDisk.Serial != installSerial || config.Image.URL != installImageURL ||
		config.Report.URL != "https://192.0.2.152/boot/v1/report/"+r.bmc.key || !slices.Contains(request.MACs, mac) {
		t.Fatalf("open request %+v", request)
	}
	if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
		t.Fatal("the report token outlived the window")
	}
	if again, _ := r.run(t); again.Phase != result.Phase {
		t.Fatal("a rerun changed the result")
	}
	if patches, resets := r.bootRequests(); len(patches) != 2 || len(resets) != 2 {
		t.Fatal("a rerun sent another effect")
	}
}

func TestHTTPSInstallRefusesBeforeAnyEffect(t *testing.T) {
	for _, scenario := range []string{"power-on", "pending-override", "pending-uri", "secure-boot-on", "root-not-enrolled", "wrong-loader", "endpoint-unreachable",
		"not-opted-in", "provider-installation", "another-installer", "no-uefi", "two-disks", "window-conflict", "window-denied", "window-invalid",
		"endpoint-installer-digest", "no-etag", "changed-before-arm", "arm-rejected"} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			windowed := false
			switch scenario {
			case "power-on":
				r.bmc.lab.power = "On"
			case "pending-override":
				r.bmc.enabled, r.bmc.target = "Once", "Pxe"
			case "pending-uri":
				r.bmc.uri = json.RawMessage(`"https://198.51.100.1/other.efi"`)
			case "secure-boot-on":
				on := true
				r.bmc.secureBoot = &on
			case "root-not-enrolled":
				r.bmc.certificate = false
			case "wrong-loader":
				r.endpoint.loader = "sha256:" + strings.Repeat("3", 64)
			case "endpoint-unreachable":
				r.endpoint.unreachable = true
			case "not-opted-in":
				r.worker.Sources = map[string]netip.Addr{"default/server-example-002": installSource}
			case "provider-installation":
				spec := staffInstallSpec()
				spec.Authority.ServiceRequest = nil
				r.reassign(t, spec)
			case "another-installer":
				r.worker.InstallerDigest = "sha256:" + strings.Repeat("7", 64)
			case "no-uefi":
				r.bmc.mode = "Legacy"
			case "two-disks":
				spec := staffInstallSpec()
				spec.TargetDisks = append(spec.TargetDisks, "serial:OTHER")
				r.reassign(t, spec)
			case "window-conflict":
				r.endpoint.openErr, windowed = httpsboot.ErrWindowConflict, true
			case "window-denied":
				r.endpoint.openErr, windowed = httpsboot.ErrWindowDenied, true
			case "window-invalid":
				r.endpoint.openErr, windowed = httpsboot.ErrWindowInvalid, true
			case "endpoint-installer-digest":
				r.endpoint.installer, windowed = "sha256:"+strings.Repeat("8", 64), true
			case "no-etag":
				r.bmc.noETag, windowed = true, true
			case "changed-before-arm":
				windowed = true
				r.bmc.beforePatch = func(d *diagBMC, enabled string) {
					if enabled == "Once" {
						d.set("Once", "Pxe", nil)
					}
				}
			case "arm-rejected":
				r.bmc.rejectArm, windowed = true, true
			}
			result, _ := r.run(t)
			patches, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || len(resets) != 0 {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if result.Reason == custody.ReasonStepFailed {
				t.Fatalf("a refusal is reported unproven: %+v", result)
			}
			// A refused or rejected arm reaches the BMC as one PATCH that
			// applied nothing; every other refusal sends none.
			wantPatches := 0
			if scenario == "changed-before-arm" || scenario == "arm-rejected" {
				wantPatches = 1
			}
			if len(patches) != wantPatches {
				t.Fatalf("%d boot PATCHes", len(patches))
			}
			if opens, _ := r.endpoint.counts(); windowed != (opens == 1) {
				t.Fatalf("%d window opens", opens)
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("a refused install left its window open")
			}
			if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
				t.Fatal("a refused install kept its report token")
			}
		})
	}
}

// TestHTTPSInstallRerunAfterSiteRestartIsUnproven is a site process that
// restarted mid-install: its in-memory journal is gone, but the endpoint
// still holds the operation's window. The rerun sends nothing.
func TestHTTPSInstallRerunAfterSiteRestartIsUnproven(t *testing.T) {
	r := newInstallRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	r.bmc.installer = func(l *installLab) {
		cancel()
		installs(l)
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.runner.Store = site.NewStore(nil)
	r.runner.Results = site.NewResults(r.runner.Store)
	r.bmc.lab.store = r.runner.Store
	r.bmc.installer = nil
	patchesBefore, resetsBefore := r.bootRequests()
	opensBefore, _ := r.endpoint.counts()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, "already holds this operation's install window") {
		t.Fatalf("%+v", result)
	}
	patches, resets := r.bootRequests()
	opens, _ := r.endpoint.counts()
	if len(patches) != len(patchesBefore) || len(resets) != len(resetsBefore) || opens != opensBefore {
		t.Fatal("the rerun sent an effect")
	}
	if journal := r.journal(t); len(journal) != 0 {
		t.Fatalf("the rerun journaled %v", journal)
	}
}

// TestHTTPSInstallObservesALostPowerOn is a worker stopped while its
// power on was in flight: the resumed worker observes it and never sends a
// second power on or arm.
func TestHTTPSInstallObservesALostPowerOn(t *testing.T) {
	r := newInstallRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	once := sync.Once{}
	r.bmc.onPower = func() { once.Do(cancel) }
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if status, _ := r.endpoint.window(r.bmc.key); r.bmc.power() == "Off" && status.Installer.State == httpsboot.InstallerWritten {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the installer never ran")
		}
	}
	r.bmc.onPower = nil
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.FirstBoot == nil {
		t.Fatalf("%+v", result)
	}
	patches, resets := r.bootRequests()
	if len(patches) != 2 || !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("%d patches, resets %v", len(patches), resets)
	}
	if opens, _ := r.endpoint.counts(); opens != 1 {
		t.Fatalf("%d window opens", opens)
	}
}

func TestHTTPSInstallLostWindowOpenIsObserved(t *testing.T) {
	r := newInstallRun(t)
	r.endpoint.dropOpen = true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); len(resets) != 0 {
		t.Fatal("the BMC was touched after an unknown window open")
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
		t.Fatal("the undo did not close the window")
	}
}

func TestHTTPSInstallFailuresUndoWithoutPower(t *testing.T) {
	for _, scenario := range []string{"installer-failed", "endpoint-restarted", "no-config-fetched", "off-before-written", "restore-taken-over", "restore-rejected",
		"no-report", "wrong-uuid", "wrong-disk", "wrong-image", "bios", "other-source", "duplicate", "deadline"} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			wantResets, wantRestored, wantReason := []string{"On", "On"}, true, custody.ReasonStepFailed
			wantMessage := ""
			switch scenario {
			case "installer-failed":
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
						s.Served.Config = true
						s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: "uuid-mismatch"}
					})
				}
				wantResets, wantMessage = []string{"On"}, "the installer failed before writing the disk: uuid-mismatch"
			case "endpoint-restarted":
				r.bmc.installer = func(l *installLab) { l.endpoint.restart() }
				wantResets, wantMessage = []string{"On"}, "the boot endpoint restarted or lost the install window; the install's outcome is unknown"
			case "no-config-fetched":
				r.worker.Now = fastClock()
				r.bmc.installer = nil
				wantResets, wantMessage = []string{"On"}, "no installer fetched its config within the fetch window; firmware may have refused the loader"
			case "off-before-written":
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Served.Config = true })
					l.powerOff()
				}
				wantResets, wantMessage = []string{"On"}, "the server powered off before the installer reported the disk written"
			case "restore-taken-over":
				r.bmc.installer = func(l *installLab) {
					l.diagBMC.mu.Lock()
					l.set("Once", "Pxe", json.RawMessage(`"https://198.51.100.9/someone-else.efi"`))
					l.diagBMC.mu.Unlock()
					installs(l)
				}
				wantResets, wantRestored = []string{"On"}, false
				wantMessage = "the boot settings restore is unverified: someone else changed the boot settings after the arm; they were left in place and not restored"
			case "restore-rejected":
				r.bmc.rejectRestore = true
				wantResets, wantRestored = []string{"On"}, false
				wantMessage = "the boot settings restore is unverified: the BMC rejected the restore; the override may still be armed"
			case "no-report":
				r.bmc.disk = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.ReportOpen = false })
				}
				wantMessage = "the report window closed with no first-boot report"
			case "wrong-uuid":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.SystemUUID = "00000000-0000-4000-8000-000000000099" })
				wantMessage = "the first-boot report does not prove the install: the reported system UUID is not the admitted one"
			case "wrong-disk":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.RootDiskSerial = "NVME-DECOY-02" })
				wantMessage = "the first-boot report does not prove the install: the reported root disk is not the target disk"
			case "wrong-image":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.ImageDigest = "sha256:" + strings.Repeat("9", 64) })
				wantMessage = "the first-boot report does not prove the install: the reported image is not the admitted one"
			case "bios":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.BootMode = "BIOS" })
				wantMessage = "the first-boot report does not prove the install: the installed OS did not boot in UEFI mode"
			case "other-source":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.From = "192.0.2.99" })
				wantMessage = "the first-boot report does not prove the install: the report came from another source"
			case "duplicate":
				r.bmc.disk = func(l *installLab) {
					firstBootReport(nil)(l)
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Duplicates = 1 })
				}
				wantMessage = "the first-boot report does not prove the install: the window took a different second report, so two installs reported"
			case "deadline":
				r.work.Deadline = time.Now().Add(400 * time.Millisecond)
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Served.Config = true })
				}
				r.bmc.lateConsume = true
				wantResets, wantReason = []string{"On"}, custody.ReasonDeadlineExceeded
			}
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || result.Reason != wantReason || !slices.Equal(resets, wantResets) {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if wantMessage != "" && result.Message != wantMessage {
				t.Fatalf("status message %q, want %q", result.Message, wantMessage)
			}
			if r.restored() != wantRestored {
				t.Fatalf("boot settings restored %v", r.restored())
			}
			if scenario == "deadline" && r.bmc.power() != "On" {
				t.Fatal("the undo changed power")
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("a failed install left its window open")
			}
			if journal := r.journal(t); len(journal) > 8 {
				t.Fatalf("journal %v", journal)
			}
			if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
				t.Fatal("a failed install kept its report token")
			}
			if again, _ := r.run(t); again.Phase != result.Phase || again.Message != result.Message {
				t.Fatal("a rerun changed the result")
			}
			if _, rs := r.bootRequests(); len(rs) != len(resets) {
				t.Fatal("a rerun sent another power effect")
			}
		})
	}
}

func TestHTTPSInstallChecksTheSystem(t *testing.T) {
	r := newInstallRun(t)
	r.worker.Endpoint = nil
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); len(resets) != 0 {
		t.Fatal("an unconfigured site touched the BMC")
	}
}
