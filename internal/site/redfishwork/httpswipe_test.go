package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	wipeTarget = "S5XXNA0R123456"
	wipeDisk   = "S5XXNA0R999999"
)

type wipeTest struct {
	bmc      *installLab
	endpoint *fakeEndpoint
	runner   *site.Runner
	worker   HTTPSWipe
	spec     ops.DeviceDiskWipeSpec
	work     site.Assignment
}

func wipeSpec() ops.DeviceDiskWipeSpec {
	return ops.DeviceDiskWipeSpec{
		OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "alice@example.com", UID: "alice"}, DeviceRef: ops.DeviceReference{Name: "server-example-001"},
			Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "clear an old mirror"}}},
		ExpectedSystemUUID: uuid, InstallTarget: wipeTarget, Disks: []string{wipeDisk},
	}
}

func wipedReport() []httpsboot.WipedDisk {
	return []httpsboot.WipedDisk{{Serial: wipeDisk, SizeBytes: 1 << 40, Device: "259:4", Found: []string{"gpt", "PMBR", "btrfs"}, Removed: []string{"btrfs", "gpt", "PMBR"}}}
}

func (r *wipeTest) installer(status httpsboot.InstallerStatus) func(*installLab) {
	return func(l *installLab) {
		time.Sleep(10 * time.Millisecond)
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
			s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
		})
		time.Sleep(10 * time.Millisecond)
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Installer = status })
		if status.State != "" {
			l.powerOff()
		}
	}
}

func newWipeTest(t *testing.T) *wipeTest {
	t.Helper()
	diag := newDiagBMC(t)
	diag.lab.power = "Off"
	diag.resetTypes = []string{"On", "GracefulShutdown", "ForceOff"}
	endpoint := newFakeEndpoint()
	bmc := &installLab{diagBMC: diag, endpoint: endpoint}
	diag.lab.server.Config.Handler = bmc
	r := &wipeTest{bmc: bmc, endpoint: endpoint, runner: runner(t, diag.lab)}
	bmc.installer = r.installer(httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Wiped: wipedReport()})
	boot := &HTTPSInstall{BootURL: installBootURL, LoaderDigest: diagLoader, InstallerDigest: installInstaller, RootPEM: diag.rootPEM, RootSHA256: rootFingerprint(t, diag.rootPEM),
		Endpoint: endpoint, Poll: 5 * time.Millisecond, Settle: 20 * time.Millisecond, OffGrace: 200 * time.Millisecond, ShutdownWait: 300 * time.Millisecond}
	r.worker = HTTPSWipe{Boot: boot}
	r.reassign(wipeSpec(), nil)
	bmc.restoring = func() bool { return false }
	return r
}

func (r *wipeTest) reassign(spec ops.DeviceDiskWipeSpec, extra func(map[string]string)) {
	r.spec = spec
	r.work = assignment(r.bmc.lab, "DeviceDiskWipe", "wipe", 1, spec)
	r.work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: r.bmc.serial, custody.SnapshotWipeRequester: "alice@example.com", custody.SnapshotWipeRequesterUID: "alice"}
	if extra != nil {
		extra(r.work.Snapshot.Extra)
	}
	r.work.Deadline = time.Now().Add(custody.DiskWipeDeadline)
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
}

func (r *wipeTest) run(t *testing.T) (custody.SiteResult, ops.DiskWipeEvidence) {
	t.Helper()
	r.runner.Kinds["DeviceDiskWipe"] = r.worker
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	ctx, cancel := context.WithTimeoutCause(ctx, runBound, errRunUnbounded)
	defer cancel()
	r.bmc.untrusted = func() { stop(errUntrustedBoot) }
	result, err := r.runner.Run(ctx, r.work)
	if cause := context.Cause(ctx); errors.Is(cause, errUntrustedBoot) || errors.Is(cause, errRunUnbounded) {
		t.Fatal(cause)
	}
	if err != nil {
		t.Fatal(err)
	}
	var evidence ops.DiskWipeEvidence
	if result.Phase == ops.PhaseSucceeded {
		if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
			t.Fatal(err)
		}
		kind := custody.DeviceDiskWipeKind()
		canonical, err := kind.Evidence(r.operation(), result.Evidence)
		if err != nil {
			t.Fatalf("custody rejects the wipe's evidence: %v\n%s", err, result.Evidence)
		}
		if err := kind.ProvesSuccess(r.operation(), canonical); err != nil {
			t.Fatalf("the wipe's evidence does not prove it: %v\n%s", err, result.Evidence)
		}
	}
	return result, evidence
}

func (r *wipeTest) operation() *ops.DeviceDiskWipe {
	admitted := metav1.NewTime(r.work.AdmittedAt.Truncate(time.Second))
	return &ops.DeviceDiskWipe{Spec: r.spec, Status: ops.OperationStatus{Snapshot: &r.work.Snapshot, AdmittedAt: &admitted}}
}

func TestAWipeBootsTheInstallerAndRecordsWhoOrderedWhatWasRemoved(t *testing.T) {
	r := newWipeTest(t)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result %+v", result)
	}
	request := r.endpoint.requests[r.bmc.key]
	if request.Kind != httpsboot.WindowKindWipe || request.Wipe == nil || request.Wipe.InstallTarget != wipeTarget || len(request.Wipe.Disks) != 1 || request.Wipe.Disks[0] != wipeDisk ||
		request.InstallerDigest != installInstaller || request.Config != (httpsboot.InstallConfig{}) || request.RequireDiskBoot {
		t.Fatalf("window request %+v", request)
	}
	if evidence.Requester.Username != "alice@example.com" || evidence.Requester.UID != "alice" {
		t.Fatalf("evidence people %+v", evidence)
	}
	if len(evidence.Disks) != 1 || evidence.Disks[0].Serial != wipeDisk || evidence.Disks[0].Device != "259:4" || strings.Join(evidence.Disks[0].Found, " ") != "gpt PMBR btrfs" ||
		strings.Join(evidence.Disks[0].Removed, " ") != "btrfs gpt PMBR" {
		t.Fatalf("evidence disks %+v", evidence.Disks)
	}
	if evidence.StartedAt == nil || evidence.CompletedAt == nil || evidence.PowerAfter != "Off" || r.bmc.power() != "Off" {
		t.Fatalf("evidence times and power %+v, power %s", evidence, r.bmc.power())
	}
	if status := r.endpoint.windows[r.bmc.key]; status == nil || !status.Closed {
		t.Fatal("the wipe window is still open")
	}
}

func TestAFailedWipeUndoesAndSaysWhetherADiskChanged(t *testing.T) {
	for code, want := range map[string]string{
		"wipe-disk-in-use":       "no disk was changed",
		"wipe-signatures-remain": "disks may have been wiped, and one may be partly wiped",
	} {
		t.Run(code, func(t *testing.T) {
			r := newWipeTest(t)
			r.bmc.installer = r.installer(httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: code})
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, code) || !strings.Contains(result.Message, want) || !strings.Contains(result.Message, "the wipe window was closed") {
				t.Fatalf("result %+v", result)
			}
			if r.bmc.power() != "Off" {
				t.Fatalf("power %s", r.bmc.power())
			}
		})
	}
}

func TestAWipeRefusesAReportOfOtherDisks(t *testing.T) {
	r := newWipeTest(t)
	other := wipedReport()
	other[0].Serial = wipeTarget
	r.bmc.installer = r.installer(httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Wiped: other})
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "another set of wiped disks") {
		t.Fatalf("result %+v", result)
	}
}

func TestAWipeWhoseSnapshotDisagreesSendsNothing(t *testing.T) {
	for name, change := range map[string]func(map[string]string){
		"another requester":     func(extra map[string]string) { extra[custody.SnapshotWipeRequester] = "carol@example.com" },
		"another requester UID": func(extra map[string]string) { extra[custody.SnapshotWipeRequesterUID] = "carol" },
		"no requester":          func(extra map[string]string) { delete(extra, custody.SnapshotWipeRequester) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newWipeTest(t)
			r.reassign(wipeSpec(), change)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonInputMismatch || r.endpoint.opens != 0 || len(r.bmc.resets) != 0 {
				t.Fatalf("result %+v, opens %d, resets %v", result, r.endpoint.opens, r.bmc.resets)
			}
		})
	}
	for name, change := range map[string]func(*ops.DeviceDiskWipeSpec){
		"the install target": func(spec *ops.DeviceDiskWipeSpec) { spec.Disks = []string{wipeTarget} },
		"a kernel name":      func(spec *ops.DeviceDiskWipeSpec) { spec.Disks = []string{"/dev/nvme1n1"} },
	} {
		t.Run(name, func(t *testing.T) {
			r := newWipeTest(t)
			spec := wipeSpec()
			change(&spec)
			r.reassign(spec, nil)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonDiskWipeInputs || r.endpoint.opens != 0 {
				t.Fatalf("result %+v", result)
			}
		})
	}
}

func TestAWipeThatStopsAfterADiskRecordsTheWipedDisk(t *testing.T) {
	r := newWipeTest(t)
	spec := wipeSpec()
	spec.Disks = []string{wipeDisk, "S5XXNA0R888888"}
	r.reassign(spec, nil)
	r.bmc.installer = r.installer(httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: httpsboot.WipeCodeRefusedAfterWipe, Wiped: wipedReport()})
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, httpsboot.WipeCodeRefusedAfterWipe) || !strings.Contains(result.Message, "disks may have been wiped") ||
		!strings.Contains(result.Message, wipeDisk) || strings.Contains(result.Message, "no disk was changed") {
		t.Fatalf("result %+v", result)
	}
	var evidence ops.DiskWipeEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
		t.Fatalf("evidence %s: %v", result.Evidence, err)
	}
	if len(evidence.Disks) != 1 || evidence.Disks[0].Serial != wipeDisk || strings.Join(evidence.Disks[0].Removed, " ") != "btrfs gpt PMBR" ||
		evidence.Requester.Username != "alice@example.com" || evidence.StartedAt == nil {
		t.Fatalf("evidence %+v", evidence)
	}
	if _, err := custody.DeviceDiskWipeKind().Evidence(r.operation(), result.Evidence); err != nil {
		t.Fatalf("custody rejects the failed wipe's evidence: %v", err)
	}
	if r.bmc.power() != "Off" {
		t.Fatalf("power %s", r.bmc.power())
	}
}

func TestAFailedWipeReportingOtherDisksRecordsNone(t *testing.T) {
	r := newWipeTest(t)
	other := wipedReport()
	other[0].Serial = "S5XXNA0R777777"
	r.bmc.installer = r.installer(httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: httpsboot.WipeCodeFailed, Wiped: other})
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || len(result.Evidence) != 0 || !strings.Contains(result.Message, "none is recorded") {
		t.Fatalf("result %+v", result)
	}
}

func TestAWipeRemovesFleetBootRootsOnceTheServerIsOff(t *testing.T) {
	r := newWipeTest(t)
	earlier := testRootPEM(t)
	r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
	r.worker.Boot.EarlierRootsPEM = []string{earlier}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BootRoot != ops.BootRootRemoved || strings.Contains(result.Message, "boot root") {
		t.Fatalf("%+v, boot root %q", result, evidence.BootRoot)
	}
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	if r.bmc.certificate || len(r.bmc.olderCopies) != 0 || len(r.bmc.strayDeletes) != 0 || len(r.bmc.removedWith) != 1 || !strings.HasSuffix(r.bmc.removedWith[0], " Off") {
		t.Fatalf("enrolled %v, left %v, other DELETEs %v, removed with %v", r.bmc.certificate, r.bmc.olderCopies, r.bmc.strayDeletes, r.bmc.removedWith)
	}
}

func TestAWipeSaysWhenFleetsBootRootStaysListed(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*diagBMC)
		why    string
	}{
		"refused": {func(d *diagBMC) { d.rejectRemove = http.StatusMethodNotAllowed }, "the BMC refused to delete the boot root"},
		"applied at the next boot": {func(d *diagBMC) { d.stageRemovals, d.dropBodies, d.booted = true, true, true },
			"accepted by the BMC, applied at the next boot, not confirmed"},
		"unreadable": {func(d *diagBMC) {
			d.afterPatch = func(d *diagBMC, enabled string) {
				if enabled == "Disabled" {
					d.failListsFrom, d.failListStatus = 1, http.StatusServiceUnavailable
				}
			}
		}, "check whether it is still there"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWipeTest(t)
			r.worker.Boot.Now = fastClock()
			test.change(r.bmc.diagBMC)
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || evidence.BootRoot != ops.BootRootKept || !strings.Contains(result.Message, "boot root could not be shown removed") ||
				!strings.Contains(result.Message, test.why) {
				t.Fatalf("%+v, boot root %q", result, evidence.BootRoot)
			}
		})
	}
}
