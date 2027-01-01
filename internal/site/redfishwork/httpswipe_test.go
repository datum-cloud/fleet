package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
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
	return []httpsboot.WipedDisk{{Serial: wipeDisk, SizeBytes: 1 << 40, Device: "259:4", Found: []string{"gpt", "PMBR", "btrfs"}, Removed: []string{"btrfs", "gpt", "PMBR"}, BootEntry: "0003",
		FoundDropped: ptr.To[int32](4), RemovedDropped: ptr.To[int32](0)}}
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
	r.work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: r.bmc.serial, custody.SnapshotWipeRequester: "alice@example.com", custody.SnapshotWipeRequesterUID: "alice",
		custody.SnapshotWipeBootRoot: custody.WipeBootRootAccepted, custody.SnapshotWipeBootEntry: custody.WipeBootEntryAccepted, custody.SnapshotWipeDropped: custody.WipeDroppedAccepted,
		custody.SnapshotWipeWindow: custody.WipeWindowAccepted}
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
		strings.Join(evidence.Disks[0].Removed, " ") != "btrfs gpt PMBR" || evidence.Disks[0].BootEntry != "0003" ||
		!ptr.Equal(evidence.Disks[0].FoundDropped, ptr.To[int32](4)) || !ptr.Equal(evidence.Disks[0].RemovedDropped, ptr.To[int32](0)) {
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

func TestAWipeSaysWhatIsKnownWhenItsFetchWindowEnds(t *testing.T) {
	for name, test := range map[string]struct {
		taken bool
		want  string
	}{
		"no fetch on record": {false, "the boot endpoint had recorded no fetch of the installer's config; no wipe was reported to have started"},
		"config handed out":  {true, "its config was handed out, and the boot endpoint has no record that all of it arrived; which disks were wiped is unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWipeTest(t)
			r.worker.Boot.Now = fastClock()
			r.bmc.installer = func(l *installLab) {
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.ConfigTaken = &test.taken })
			}
			if result, _ := r.run(t); result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, test.want) {
				t.Fatalf("result %+v", result)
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

func TestAWipeLeavesTheBootRootForTheInstallAndRemovesEarlierRoots(t *testing.T) {
	r := newWipeTest(t)
	earlier := testRootPEM(t)
	r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
	r.worker.Boot.EarlierRootsPEM = []string{earlier}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BootRoot != ops.BootRootKept || evidence.BootRootReason != rootLeftForInstall || strings.Contains(result.Message, "boot root") {
		t.Fatalf("%+v, boot root %q %q", result, evidence.BootRoot, evidence.BootRootReason)
	}
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	if !r.bmc.certificate || len(r.bmc.olderCopies) != 0 || len(r.bmc.strayDeletes) != 0 || len(r.bmc.removedWith) != 0 {
		t.Fatalf("enrolled %v, left %v, other DELETEs %v, removed with %v", r.bmc.certificate, r.bmc.olderCopies, r.bmc.strayDeletes, r.bmc.removedWith)
	}
}

func TestAWipeSaysWhenAnEarlierRootMayStay(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*diagBMC)
		why    string
	}{
		"applied at the next boot": {func(d *diagBMC) { d.stageRemovals, d.dropBodies, d.booted = true, true, true },
			rootRemovedAtNextBoot},
		"unreadable": {func(d *diagBMC) {
			d.afterPatch = func(d *diagBMC, enabled string) {
				if enabled == "Disabled" {
					d.failListsFrom, d.failListStatus = 1, http.StatusServiceUnavailable
				}
			}
		}, "the boot certificates could not be read"},
		"unidentified": {func(d *diagBMC) { d.unidentified = true }, "a boot certificate Fleet cannot identify"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWipeTest(t)
			earlier := testRootPEM(t)
			r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
			r.worker.Boot.EarlierRootsPEM = []string{earlier}
			test.change(r.bmc.diagBMC)
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || evidence.BootRoot != ops.BootRootKept || !strings.Contains(evidence.BootRootReason, test.why) ||
				!strings.Contains(result.Message, "boot roots could not be shown gone") || !strings.Contains(result.Message, test.why) {
				t.Fatalf("%+v, boot root %q %q", result, evidence.BootRoot, evidence.BootRootReason)
			}
			r.bmc.diagBMC.mu.Lock()
			defer r.bmc.diagBMC.mu.Unlock()
			if len(r.bmc.removedWith) != 0 || slices.Contains(r.bmc.staged, "2") {
				t.Fatalf("the current root was deleted: %v %v", r.bmc.removedWith, r.bmc.staged)
			}
		})
	}
}

func TestAnInstallRightAfterAWipeOnAStagingBMCNeedsNoBootBetween(t *testing.T) {
	r := newWipeTest(t)
	earlier := testRootPEM(t)
	r.bmc.stageRemovals, r.bmc.dropBodies, r.bmc.booted = true, true, true
	r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
	r.worker.Boot.EarlierRootsPEM = []string{earlier}
	wiped, evidence := r.run(t)
	if wiped.Phase != ops.PhaseSucceeded || evidence.BootRoot != ops.BootRootKept {
		t.Fatalf("wipe %+v, boot root %q", wiped, evidence.BootRoot)
	}
	install := &installRun{bmc: r.bmc, endpoint: r.endpoint, runner: r.runner, worker: *r.worker.Boot, spec: staffInstallSpec()}
	install.worker.Now = fastClock()
	install.work = assignment(r.bmc.lab, "DeviceInstallation", "staff", 2, install.spec)
	install.work.Snapshot.Extra = map[string]string{custody.ExtraDeliveryMethod: string(ops.DeliveryNetworkBoot)}
	install.work.Deadline = time.Now().Add(custody.ServiceInstallationDeadline)
	r.bmc.diagBMC.mu.Lock()
	r.bmc.key, r.bmc.installer, r.bmc.disk = httpsboot.WindowKey(install.work.Key()), installs, firstBootReport(nil)
	var trustedAtBoots []bool
	r.bmc.onReset = func(kind string) {
		if kind == "On" {
			r.bmc.diagBMC.mu.Lock()
			trustedAtBoots = append(trustedAtBoots, r.bmc.certificate)
			r.bmc.diagBMC.mu.Unlock()
		}
	}
	r.bmc.diagBMC.mu.Unlock()
	r.bmc.restoring = func() bool {
		entries, _ := install.runner.Store.Journal(device)
		for _, entry := range entries {
			if entry.Step == stepInstallRestore && entry.State == site.StepIntended {
				return true
			}
		}
		return false
	}
	result, installed := install.run(t)
	if result.Phase != ops.PhaseSucceeded || !slices.Contains(stepNames(installed), stepInstallRestore+rootRemoved) || strings.Contains(result.Message, "could not be shown removed") {
		t.Fatalf("install after the wipe %+v, evidence %v", result, stepNames(installed))
	}
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	if len(r.bmc.diagBMC.enrollments) != 0 || r.bmc.certificate || len(r.bmc.olderCopies) != 0 || len(trustedAtBoots) == 0 || !trustedAtBoots[0] {
		t.Fatalf("%d POSTs, enrolled %v beside %v, root listed at each boot %v", len(r.bmc.diagBMC.enrollments), r.bmc.certificate, r.bmc.olderCopies, trustedAtBoots)
	}
}

func TestAWipeSendsNoDeleteWhileTheServerReadsOn(t *testing.T) {
	r := newWipeTest(t)
	earlier := testRootPEM(t)
	r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
	r.worker.Boot.EarlierRootsPEM = []string{earlier}
	r.bmc.onList = func() {
		entries, _ := r.runner.Store.Journal(device)
		for _, entry := range entries {
			if entry.Step == stepWipeFinalOff && entry.State == site.StepDone {
				r.bmc.lab.mu.Lock()
				r.bmc.lab.power = "On"
				r.bmc.lab.mu.Unlock()
			}
		}
	}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BootRoot != ops.BootRootKept || !strings.Contains(evidence.BootRootReason, "an earlier build's boot root is still listed") {
		t.Fatalf("%+v, boot root %q %q", result, evidence.BootRoot, evidence.BootRootReason)
	}
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	if !slices.Equal(r.bmc.olderCopies, []string{"earlier-1"}) || len(r.bmc.strayDeletes) != 0 || len(r.bmc.staged) != 0 || len(r.bmc.removedWith) != 0 {
		t.Fatalf("DELETEs sent while on: left %v, other %v, staged %v", r.bmc.olderCopies, r.bmc.strayDeletes, r.bmc.staged)
	}
}

func TestAWipeCountsAStagedRemovalAsKeptEvenWhenTheListDropsIt(t *testing.T) {
	r := newWipeTest(t)
	earlier := testRootPEM(t)
	r.bmc.stageRemovals = true
	r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
	r.worker.Boot.EarlierRootsPEM = []string{earlier}
	r.bmc.onRemove = func() { r.bmc.olderCopies = nil }
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BootRoot != ops.BootRootKept || !strings.Contains(evidence.BootRootReason, rootRemovedAtNextBoot) ||
		!strings.Contains(result.Message, rootRemovedAtNextBoot) {
		t.Fatalf("%+v, boot root %q %q", result, evidence.BootRoot, evidence.BootRootReason)
	}
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	if !slices.Equal(r.bmc.staged, []string{"earlier-1"}) {
		t.Fatalf("staged %v", r.bmc.staged)
	}
}

func TestAWipeSendsOnlyTheDiskFieldsItsManagerReads(t *testing.T) {
	stopped := httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: httpsboot.WipeCodeRefusedAfterWipe, Wiped: wipedReport()}
	for name, test := range map[string]struct {
		missing   string
		installer *httpsboot.InstallerStatus
		phase     ops.Phase
		absent    []string
		present   string
	}{
		"a wipe without the boot entry":         {missing: custody.SnapshotWipeBootEntry, phase: ops.PhaseSucceeded, absent: []string{"bootEntry"}, present: "foundDropped"},
		"a wipe without the counts":             {missing: custody.SnapshotWipeDropped, phase: ops.PhaseSucceeded, absent: []string{"foundDropped", "removedDropped"}, present: "bootEntry"},
		"a stopped wipe without the boot entry": {missing: custody.SnapshotWipeBootEntry, installer: &stopped, phase: ops.PhaseFailed, absent: []string{"bootEntry"}, present: "foundDropped"},
		"a stopped wipe without the counts":     {missing: custody.SnapshotWipeDropped, installer: &stopped, phase: ops.PhaseFailed, absent: []string{"foundDropped", "removedDropped"}, present: "bootEntry"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWipeTest(t)
			if test.installer != nil {
				r.bmc.installer = r.installer(*test.installer)
			}
			delete(r.work.Snapshot.Extra, test.missing)
			result, _ := r.run(t)
			var evidence ops.DiskWipeEvidence
			if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
				t.Fatal(err)
			}
			if result.Phase != test.phase || len(evidence.Disks) != 1 || len(evidence.Disks[0].Removed) != 3 || !strings.Contains(string(result.Evidence), test.present) {
				t.Fatalf("%+v", result)
			}
			for _, field := range test.absent {
				if strings.Contains(string(result.Evidence), field) {
					t.Errorf("the evidence carries %s: %s", field, result.Evidence)
				}
			}
		})
	}
}

func TestAWipeAdmittedByAnOlderManagerSendsNoBootRootFields(t *testing.T) {
	r := newWipeTest(t)
	earlier := testRootPEM(t)
	r.bmc.stageRemovals = true
	r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
	r.worker.Boot.EarlierRootsPEM = []string{earlier}
	delete(r.work.Snapshot.Extra, custody.SnapshotWipeBootRoot)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || strings.Contains(string(result.Evidence), "bootRoot") || evidence.BootRoot != "" || !strings.Contains(result.Message, rootRemovedAtNextBoot) {
		t.Fatalf("%+v", result)
	}
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	if !r.bmc.certificate || !slices.Equal(r.bmc.staged, []string{"earlier-1"}) {
		t.Fatalf("enrolled %v, staged %v", r.bmc.certificate, r.bmc.staged)
	}
}
