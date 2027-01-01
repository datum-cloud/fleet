package manager

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/tenancy"
)

const (
	osNamespace = "fleet-provider"
	osDeviceUID = "00000000-0000-4000-8000-000000000101"
)

// osWorld is one Machine with an active allocation, and the Installations
// and installation operations a test adds.
type osWorld struct {
	t         *testing.T
	ctx       context.Context
	identity  controller.ProjectIdentity
	machine   allocation.Machine
	consumer  client.Client
	provider  client.Client
	held      *fleetv1.MachineAllocation
	t0        time.Time
	installed int
}

func newOSWorld(t *testing.T, adopted bool) *osWorld {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{fleetv1.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	project := controller.ProjectIdentity{AuthorityID: "authority-example", RouteName: "consumer-example", UID: "00000000-0000-4000-8000-000000000501"}
	machine := allocation.Machine{Consumer: tenancy.Project(project.RouteName), ConsumerUID: project.UID, Namespace: "default", Name: "web-1", UID: "00000000-0000-4000-8000-000000000601"}
	consumer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: machine.Name, Namespace: machine.Namespace, UID: machine.UID}}).
		WithStatusSubresource(&fleetv1.Machine{}, &fleetv1.Installation{}).Build()
	held := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: allocation.Name(machine), Namespace: osNamespace, Labels: map[string]string{
		fleetv1.LabelMachineUID: string(machine.UID), fleetv1.LabelConsumerUID: string(machine.ConsumerUID), fleetv1.LabelDeviceUID: osDeviceUID}},
		Spec:   fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: "server-example-001"}},
		Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive}}
	if adopted {
		held.Spec.Adoption = &fleetv1.MachineAdoption{}
	}
	provider := fake.NewClientBuilder().WithScheme(scheme).WithObjects(held).WithStatusSubresource(&fleetv1.MachineAllocation{}).Build()
	return &osWorld{t: t, ctx: context.Background(), identity: project, machine: machine, consumer: consumer, provider: provider, held: held, t0: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
}

func (w *osWorld) at(minutes int) *metav1.Time {
	at := metav1.NewTime(w.t0.Add(time.Duration(minutes) * time.Minute))
	return &at
}

// install adds an Installation of the Machine. predecessor "" asks for a
// first install.
func (w *osWorld) install(name, image, predecessor, phase string, outcome *fleetv1.InstallationOutcome, completed *metav1.Time) *fleetv1.Installation {
	w.t.Helper()
	w.installed++
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: w.machine.Namespace, Name: name, UID: types.UID("00000000-0000-4000-8000-00000000070" + string(rune('0'+w.installed))),
		CreationTimestamp: *w.at(w.installed)}, Spec: fleetv1.InstallationSpec{MachineRef: fleetv1.MachineReference{Name: w.machine.Name},
		ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}, ImageRef: fleetv1.LocalReference{Name: image}}}
	if predecessor != "" {
		installation.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: "Installation", Name: predecessor}
	}
	if err := w.consumer.Create(w.ctx, installation); err != nil {
		w.t.Fatal(err)
	}
	installation.Status = fleetv1.InstallationStatus{Phase: phase, MachineUID: string(w.machine.UID), Outcome: outcome, CompletedAt: completed}
	if err := w.consumer.Status().Update(w.ctx, installation); err != nil {
		w.t.Fatal(err)
	}
	return installation
}

// operation adds the installation operation of an Installation, admitted at
// the fence given, or never admitted at fence 0.
func (w *osWorld) operation(installation *fleetv1.Installation, fence int64, phase ops.Phase, disk ops.DiskEffect, finished *metav1.Time) *ops.DeviceInstallation {
	w.t.Helper()
	operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Namespace: osNamespace, Name: w.held.Name + "-install-" + string(installation.UID)[30:],
		Labels:      map[string]string{ops.LabelDeviceUID: osDeviceUID, ops.LabelInstallationUID: string(installation.UID)},
		Annotations: map[string]string{ops.AnnotationInstallationName: installation.Name, ops.AnnotationImageDisplayName: "Debian 12", ops.AnnotationImageBuildDate: "2026-12-01"}}}
	operation.Spec.Authority.AllocationRef = &ops.LocalReference{Name: w.held.Name}
	operation.Spec.Image.Name = installation.Spec.ImageRef.Name
	operation.Status = ops.OperationStatus{Phase: phase, Fence: fence, FinishedAt: finished}
	if fence > 0 {
		operation.Status.AdmittedAt = w.at(int(fence))
	}
	if phase.Ended() {
		result := ops.ResultFailed
		if phase == ops.PhaseSucceeded {
			result = ops.ResultSucceeded
		}
		operation.Status.Outcome = &ops.Outcome{Result: result, DiskEffect: disk}
	}
	if err := w.provider.Create(w.ctx, operation); err != nil {
		w.t.Fatal(err)
	}
	return operation
}

// current names the Machine's current installation, as the Installation
// controller does.
func (w *osWorld) current(name string) {
	w.t.Helper()
	machine := w.get()
	machine.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: name}
	if err := w.consumer.Status().Update(w.ctx, machine); err != nil {
		w.t.Fatal(err)
	}
}

func (w *osWorld) get() *fleetv1.Machine {
	w.t.Helper()
	machine := &fleetv1.Machine{}
	if err := w.consumer.Get(w.ctx, client.ObjectKey{Namespace: w.machine.Namespace, Name: w.machine.Name}, machine); err != nil {
		w.t.Fatal(err)
	}
	return machine
}

// project runs the OS projector and returns what the Machine shows.
func (w *osWorld) project() *fleetv1.OperatingSystemStatus {
	w.t.Helper()
	projector := OSProjector{Client: w.consumer, Project: w.identity, Provider: w.provider, Namespace: osNamespace}
	request := ProjectRequest{AuthorityID: w.identity.AuthorityID, ProjectUID: w.identity.UID, Namespace: w.machine.Namespace, Name: w.machine.Name, UID: w.machine.UID}
	if out := projector.ReconcileEvent(w.ctx, request); out.RetryError != nil {
		w.t.Fatal(out.RetryError)
	}
	return w.get().Status.OperatingSystem
}

func ended(result, disk string) *fleetv1.InstallationOutcome {
	return &fleetv1.InstallationOutcome{Result: result, DiskEffect: disk, Retry: fleetv1.InstallationRetry{Safety: "Safe"}, Next: fleetv1.InstallNextTryAgain}
}

func state(status *fleetv1.OperatingSystemStatus) string {
	if status == nil {
		return "absent"
	}
	return status.State
}

func TestOSStatusBeforeAnyInstall(t *testing.T) {
	if got := newOSWorld(t, false).project(); state(got) != fleetv1.OSNotInstalled || got.Current != nil || got.Attempt != nil || got.LastFailure != nil {
		t.Fatalf("a blank server = %+v", got)
	}
	if got := newOSWorld(t, true).project(); state(got) != fleetv1.OSExistingSystem {
		t.Fatalf("an adopted server = %+v", got)
	}
	w := newOSWorld(t, false)
	w.held.Spec.AllocationOnly = true
	if err := w.provider.Update(w.ctx, w.held); err != nil {
		t.Fatal(err)
	}
	if got := w.project(); got != nil {
		t.Fatalf("an allocation-only Machine = %+v", got)
	}
}

// A Machine that holds no server has no OS block, and one being deleted
// while its server is still held reads Erasing with nothing else.
func TestOSStatusWithoutAServer(t *testing.T) {
	w := newOSWorld(t, false)
	first := w.install("web-1-os-1", "debian-12", "", "Ready", ended(fleetv1.InstallResultInstalled, "Written"), w.at(20))
	w.operation(first, 1, ops.PhaseSucceeded, ops.DiskWritten, w.at(20))
	w.current(first.Name)
	if got := w.project(); state(got) != fleetv1.OSInstalled {
		t.Fatalf("installed = %+v", got)
	}
	machine := w.get()
	machine.Finalizers = []string{"example.com/hold"}
	if err := w.consumer.Update(w.ctx, machine); err != nil {
		t.Fatal(err)
	}
	if err := w.consumer.Delete(w.ctx, machine); err != nil {
		t.Fatal(err)
	}
	if got := w.project(); state(got) != fleetv1.OSErasing || got.Current != nil || got.LastFailure != nil {
		t.Fatalf("deleting = %+v", got)
	}
	w.held.Status.Phase = fleetv1.AllocationReleased
	if err := w.provider.Status().Update(w.ctx, w.held); err != nil {
		t.Fatal(err)
	}
	// The release path still reports the erase it runs.
	machine = w.get()
	machine.Status.Release = &fleetv1.MachineReleaseStatus{Erase: &fleetv1.MachineReleaseErase{Step: fleetv1.EraseStepVerifying}}
	if err := w.consumer.Status().Update(w.ctx, machine); err != nil {
		t.Fatal(err)
	}
	if got := w.project(); state(got) != fleetv1.OSErasing {
		t.Fatalf("while the erase is reported = %+v", got)
	}
	machine = w.get()
	machine.Status.Release = nil
	if err := w.consumer.Status().Update(w.ctx, machine); err != nil {
		t.Fatal(err)
	}
	if got := w.project(); got != nil {
		t.Fatalf("released = %+v", got)
	}
}

// The reinstall sequence: the old OS shows while the new install waits and
// runs, and the new one shows once it succeeded and the Machine names it.
func TestOSStatusThroughAReinstall(t *testing.T) {
	w := newOSWorld(t, false)
	first := w.install("web-1-os-1", "debian-12", "", "Ready", ended(fleetv1.InstallResultInstalled, "Written"), w.at(20))
	w.operation(first, 1, ops.PhaseSucceeded, ops.DiskWritten, w.at(20))
	// Custody's success is not shown until the Installation controller names it.
	if got := w.project(); got != nil {
		t.Fatalf("before the Machine names its install = %+v", got)
	}
	w.current(first.Name)
	got := w.project()
	if state(got) != fleetv1.OSInstalled || got.Current == nil || got.Current.InstallationRef.Name != first.Name || got.Current.Image == nil ||
		*got.Current.Image != (fleetv1.OperatingSystemImage{Name: "debian-12", DisplayName: "Debian 12", BuildDate: "2026-12-01"}) || !got.Current.InstalledAt.Equal(w.at(20)) {
		t.Fatalf("installed = %+v", got)
	}

	second := w.install("web-1-os-2", "debian-13", first.Name, "Pending", nil, nil)
	if got := w.project(); state(got) != fleetv1.OSWaiting || got.Current == nil || got.Attempt == nil || got.Attempt.InstallationRef.Name != second.Name || got.Attempt.Image.Name != "debian-13" {
		t.Fatalf("waiting = %+v", got)
	}
	operation := w.operation(second, 2, ops.PhaseDispatched, "", nil)
	if got := w.project(); state(got) != fleetv1.OSReinstalling || got.Current == nil || got.Current.InstallationRef.Name != first.Name || got.Attempt.InstallationRef.Name != second.Name {
		t.Fatalf("reinstalling = %+v", got)
	}
	operation.Status.Phase, operation.Status.FinishedAt = ops.PhaseSucceeded, w.at(40)
	operation.Status.Outcome = &ops.Outcome{Result: ops.ResultSucceeded, DiskEffect: ops.DiskWritten}
	if err := w.provider.Update(w.ctx, operation); err != nil {
		t.Fatal(err)
	}
	// Custody's current install changed and the Machine has not caught up:
	// nothing is written, so the old image never shows over a rewritten disk.
	before := w.get().Status.OperatingSystem
	if got := w.project(); state(got) != state(before) || got.Current.InstallationRef.Name != first.Name {
		t.Fatalf("before the Machine names the new install = %+v", got)
	}
	w.current(second.Name)
	if got := w.project(); state(got) != fleetv1.OSInstalled || got.Current.InstallationRef.Name != second.Name || got.Attempt != nil || got.LastFailure != nil {
		t.Fatalf("reinstalled = %+v", got)
	}
}

// An install made before names were recorded, whose Installation is gone, can
// never be named. The Machine still says that an OS is installed, without
// naming it, and shows the installs that follow. While its Installation exists,
// even one only a live read shows, the projector waits for the name.
func TestOSStatusOfAnInstallNothingCanName(t *testing.T) {
	w := newOSWorld(t, false)
	first := w.install("web-1-os-1", "debian-12", "", "Ready", ended(fleetv1.InstallResultInstalled, "Written"), w.at(20))
	operation := w.operation(first, 1, ops.PhaseSucceeded, ops.DiskWritten, w.at(20))
	delete(operation.Annotations, ops.AnnotationInstallationName)
	if err := w.provider.Update(w.ctx, operation); err != nil {
		t.Fatal(err)
	}
	if got := w.project(); got != nil {
		t.Fatalf("while its Installation exists = %+v", got)
	}
	live := w.consumer
	behind := fake.NewClientBuilder().WithScheme(live.Scheme()).WithObjects(w.get()).WithStatusSubresource(&fleetv1.Machine{}).Build()
	projector := OSProjector{Client: behind, Live: live, Project: w.identity, Provider: w.provider, Namespace: osNamespace}
	if _, decided, err := projector.project(w.ctx, w.get(), w.machine); err != nil || decided {
		t.Fatalf("with a cache that is behind: decided %t, %v", decided, err)
	}

	if err := w.consumer.Delete(w.ctx, first); err != nil {
		t.Fatal(err)
	}
	if got := w.project(); state(got) != fleetv1.OSInstalled || got.Current != nil || got.Attempt != nil || got.LastFailure != nil {
		t.Fatalf("after its Installation is gone = %+v", got)
	}
	second := w.install("web-1-os-2", "debian-13", "", "Pending", nil, nil)
	if got := w.project(); state(got) != fleetv1.OSWaiting || got.Current != nil || got.Attempt == nil || got.Attempt.InstallationRef.Name != second.Name {
		t.Fatalf("while a newer install waits = %+v", got)
	}
	running := w.operation(second, 2, ops.PhaseDispatched, "", nil)
	if got := w.project(); state(got) != fleetv1.OSInstalling || got.Current != nil || got.Attempt == nil || got.Attempt.InstallationRef.Name != second.Name {
		t.Fatalf("while a newer install runs = %+v", got)
	}
	running.Status.Phase, running.Status.FinishedAt = ops.PhaseFailed, w.at(40)
	running.Status.Outcome = &ops.Outcome{Result: ops.ResultFailed, DiskEffect: ops.DiskMayHaveChanged}
	if err := w.provider.Update(w.ctx, running); err != nil {
		t.Fatal(err)
	}
	if got := w.project(); state(got) != fleetv1.OSUnknown || got.Current != nil {
		t.Fatalf("after an install that may have changed the disk = %+v", got)
	}
}

// An Installation deleted before its success was reported leaves the Machine
// without a name for what its server runs, or with the name of the install
// before it. The Machine says that an OS is installed, and never shows the old
// one. While the Installation exists, the projector waits for its report.
func TestOSStatusOfAnInstallDeletedBeforeItsReport(t *testing.T) {
	for _, reinstall := range []bool{false, true} {
		w := newOSWorld(t, false)
		predecessor := ""
		if reinstall {
			old := w.install("web-1-os-1", "debian-12", "", "Ready", ended(fleetv1.InstallResultInstalled, "Written"), w.at(20))
			w.operation(old, 1, ops.PhaseSucceeded, ops.DiskWritten, w.at(20))
			w.current(old.Name)
			predecessor = old.Name
		}
		latest := w.install("web-1-os-2", "debian-13", predecessor, "Installing", nil, nil)
		operation := w.operation(latest, 2, ops.PhaseDispatched, "", nil)
		if got := w.project(); got == nil || got.Attempt == nil {
			t.Fatalf("reinstall %t: while it runs = %+v", reinstall, got)
		}
		operation.Status.Phase, operation.Status.FinishedAt = ops.PhaseSucceeded, w.at(40)
		operation.Status.Outcome = &ops.Outcome{Result: ops.ResultSucceeded, DiskEffect: ops.DiskWritten}
		if err := w.provider.Update(w.ctx, operation); err != nil {
			t.Fatal(err)
		}
		if got := w.project(); state(got) == fleetv1.OSInstalled {
			t.Fatalf("reinstall %t: before its report = %+v", reinstall, got)
		}
		if err := w.consumer.Delete(w.ctx, latest); err != nil {
			t.Fatal(err)
		}
		if got := w.project(); state(got) != fleetv1.OSInstalled || got.Current != nil || got.Attempt != nil {
			t.Fatalf("reinstall %t: after its Installation is gone = %+v", reinstall, got)
		}
		w.current(latest.Name)
		if got := w.project(); state(got) != fleetv1.OSInstalled || got.Current == nil || got.Current.InstallationRef.Name != latest.Name {
			t.Fatalf("reinstall %t: once the Machine names it = %+v", reinstall, got)
		}
	}
}

// A failed reinstall keeps the old OS when the disk is proven unchanged, and
// makes the OS Unknown when it may have changed. Unknown holds through a
// later failure with the disk unchanged and the deletion of the failed
// Installation, and only a success clears it.
func TestOSStatusAfterAFailedReinstall(t *testing.T) {
	w := newOSWorld(t, false)
	first := w.install("web-1-os-1", "debian-12", "", "Ready", ended(fleetv1.InstallResultInstalled, "Written"), w.at(20))
	w.operation(first, 1, ops.PhaseSucceeded, ops.DiskWritten, w.at(20))
	w.current(first.Name)

	unchanged := w.install("web-1-os-2", "debian-13", first.Name, "Failed", ended(fleetv1.InstallResultFailed, "Unchanged"), w.at(30))
	w.operation(unchanged, 2, ops.PhaseFailed, ops.DiskUnchanged, w.at(30))
	got := w.project()
	if state(got) != fleetv1.OSInstalled || got.Current.InstallationRef.Name != first.Name || got.LastFailure == nil || got.LastFailure.InstallationRef.Name != unchanged.Name ||
		got.LastFailure.Outcome != fleetv1.InstallResultFailed || !got.LastFailure.EndedAt.Equal(w.at(30)) {
		t.Fatalf("failed with the disk unchanged = %+v", got)
	}

	written := w.install("web-1-os-3", "debian-13", first.Name, "Failed", ended(fleetv1.InstallResultInterrupted, "MayHaveChanged"), w.at(40))
	w.operation(written, 3, ops.PhaseFailed, ops.DiskMayHaveChanged, w.at(40))
	if got := w.project(); state(got) != fleetv1.OSUnknown || got.Current != nil || got.LastFailure.InstallationRef.Name != written.Name || got.LastFailure.Outcome != fleetv1.InstallResultInterrupted {
		t.Fatalf("interrupted = %+v", got)
	}
	if ref := w.get().Status.CurrentInstallationRef; ref == nil || ref.Name != first.Name {
		t.Fatalf("currentInstallationRef = %+v, want the last success", ref)
	}

	// A refusal after it, which sent nothing, leaves the OS unknown.
	refused := w.install("web-1-os-4", "debian-13", first.Name, "Failed", ended(fleetv1.InstallResultNotAccepted, "NothingSent"), w.at(50))
	if got := w.project(); state(got) != fleetv1.OSUnknown || got.LastFailure.InstallationRef.Name != refused.Name || got.LastFailure.Outcome != fleetv1.InstallResultNotAccepted {
		t.Fatalf("refused after = %+v", got)
	}
	// Deleting the Installations that failed changes nothing of the disk.
	for _, gone := range []*fleetv1.Installation{written, refused} {
		if err := w.consumer.Delete(w.ctx, gone); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.project(); state(got) != fleetv1.OSUnknown {
		t.Fatalf("after the failed Installations were deleted = %+v", got)
	}

	fixed := w.install("web-1-os-5", "debian-13", first.Name, "Ready", ended(fleetv1.InstallResultInstalled, "Written"), w.at(60))
	w.operation(fixed, 4, ops.PhaseSucceeded, ops.DiskWritten, w.at(60))
	w.current(fixed.Name)
	if got := w.project(); state(got) != fleetv1.OSInstalled || got.Current.InstallationRef.Name != fixed.Name || got.LastFailure != nil {
		t.Fatalf("after a success = %+v", got)
	}
}

// A first install that fails with the disk unchanged reads NotInstalled with
// the marker; a cancelled one sets none, and an ended attempt with no outcome
// may have changed the disk.
func TestOSStatusAfterAFailedFirstInstall(t *testing.T) {
	w := newOSWorld(t, false)
	cancelled := w.install("web-1-os-1", "debian-12", "", "Failed", ended(fleetv1.InstallResultCancelled, "NothingSent"), w.at(10))
	if got := w.project(); state(got) != fleetv1.OSNotInstalled || got.LastFailure != nil {
		t.Fatalf("cancelled = %+v", got)
	}
	failed := w.install("web-1-os-2", "debian-12", "", "Failed", ended(fleetv1.InstallResultFailed, "Unchanged"), w.at(20))
	w.operation(failed, 1, ops.PhaseFailed, ops.DiskUnchanged, w.at(20))
	if got := w.project(); state(got) != fleetv1.OSNotInstalled || got.LastFailure == nil || got.LastFailure.InstallationRef.Name != failed.Name {
		t.Fatalf("failed = %+v", got)
	}
	silent := w.install("web-1-os-3", "debian-12", "", "Failed", nil, w.at(30))
	operation := w.operation(silent, 2, ops.PhaseFailed, "", w.at(30))
	operation.Status.Outcome = nil
	if err := w.provider.Update(w.ctx, operation); err != nil {
		t.Fatal(err)
	}
	if got := w.project(); state(got) != fleetv1.OSUnknown {
		t.Fatalf("an attempt with no outcome = %+v", got)
	}
	_ = cancelled
}

// A failed install on an adopted server may have erased the workload.
func TestOSStatusOnAnAdoptedServer(t *testing.T) {
	w := newOSWorld(t, true)
	over := w.install("web-1-os-1", "debian-12", "", "Failed", ended(fleetv1.InstallResultFailed, "MayHaveChanged"), w.at(20))
	w.operation(over, 1, ops.PhaseFailed, ops.DiskMayHaveChanged, w.at(20))
	if got := w.project(); state(got) != fleetv1.OSUnknown {
		t.Fatalf("a failed install over a workload = %+v", got)
	}
}

// TestAnInstallationsResultWakesItsMachine routes an Installation's result to
// the Machine it is for, and a step report to nothing.
func TestAnInstallationsResultWakesItsMachine(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "claim", UID: "left-claim"}}
	other := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "right", Name: "claim", UID: "right-claim"}}
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "install-1", UID: "install-uid"},
		Spec: fleetv1.InstallationSpec{MachineRef: fleetv1.MachineReference{Name: "claim"}}}
	mapper := Mappers{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(mine, other, installation).Build(), Project: testProject("milo", "project")}
	routes := mapper.Route(RouteInstallationMachine)(context.Background(), installation)
	if len(routes) != 1 {
		t.Fatalf("routes = %v", routes)
	}
	requests, err := mapper.ResolveRoute(context.Background(), routes[0])
	if err != nil || len(requests) != 1 || requests[0].UID != mine.UID {
		t.Fatalf("requests = %v, %v", requests, err)
	}
	gone := installation.DeepCopyObject().(*fleetv1.Installation)
	gone.Spec.MachineRef.Name = "absent"
	if requests, err := mapper.ResolveRoute(context.Background(), mapper.Route(RouteInstallationMachine)(context.Background(), gone)[0]); err != nil || len(requests) != 0 {
		t.Fatalf("a missing Machine: %v, %v", requests, err)
	}

	when := InstallationResultPredicate()
	reported := installation.DeepCopyObject().(*fleetv1.Installation)
	reported.Status.Progress = &fleetv1.InstallationProgress{Steps: []fleetv1.InstallationStep{{Name: fleetv1.InstallStepWritingDisk, State: fleetv1.InstallStepRunning}}}
	if when.Update(event.UpdateEvent{ObjectOld: installation, ObjectNew: reported}) {
		t.Fatal("a step report woke the Machine")
	}
	for name, change := range map[string]func(*fleetv1.Installation){
		"phase": func(i *fleetv1.Installation) { i.Status.Phase = "Failed" },
		"outcome": func(i *fleetv1.Installation) {
			i.Status.Outcome = &fleetv1.InstallationOutcome{Result: fleetv1.InstallResultFailed}
		},
		"image":   func(i *fleetv1.Installation) { i.Status.ResolvedImage = &fleetv1.ResolvedImage{Name: "image"} },
		"machine": func(i *fleetv1.Installation) { i.Status.MachineUID = "left-claim" },
	} {
		changed := reported.DeepCopyObject().(*fleetv1.Installation)
		change(changed)
		if !when.Update(event.UpdateEvent{ObjectOld: reported, ObjectNew: changed}) {
			t.Errorf("a change of %s did not wake the Machine", name)
		}
	}
}

// TestTheMachineControllerWatchesInstallationResults: the Machine controller
// registers the route, with a predicate that admits a result and drops a step
// report.
func TestTheMachineControllerWatchesInstallationResults(t *testing.T) {
	old := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "install-1", UID: "install-uid"}}
	ended := old.DeepCopyObject().(*fleetv1.Installation)
	ended.Status.Phase = "Ready"
	reported := old.DeepCopyObject().(*fleetv1.Installation)
	reported.Status.Progress = &fleetv1.InstallationProgress{}
	found := 0
	for _, watched := range machineRoutes() {
		if watched.kind != RouteInstallationMachine {
			continue
		}
		found++
		if _, ok := watched.object.(*fleetv1.Installation); !ok {
			t.Fatalf("the route watches %T", watched.object)
		}
		if !watched.when.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: ended}) || watched.when.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: reported}) {
			t.Fatal("the route's predicate does not follow the result")
		}
	}
	if found != 1 {
		t.Fatalf("the Machine controller registers the Installation result route %d times", found)
	}
}
