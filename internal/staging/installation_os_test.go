package staging

import (
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
)

// TestTheMachineOSStatusFollowsItsInstalls installs, reinstalls and fails a
// reinstall through the Installation controller, and reads the Machine's OS
// status from the projector after each step. The replaced install stays
// Ready until its successor succeeds.
func TestTheMachineOSStatusFollowsItsInstalls(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("os")
	projector := manager.OSProjector{Client: i.public, Live: i.public, Project: i.project, Provider: s.admin, Namespace: s.allocator.Namespace}
	os := func() *fleetv1.OperatingSystemStatus {
		t.Helper()
		drive(t, i.ctx, projector, i.project, machine, 1)
		return i.getIn(i.public, machine).Status.OperatingSystem
	}
	if got := os(); got == nil || got.State != fleetv1.OSNotInstalled || got.Current != nil {
		t.Fatalf("before any install: %+v", got)
	}

	first := i.ask(machine, imageName, "")
	i.finish(first, InstallationReady)
	got := os()
	if got == nil || got.State != fleetv1.OSInstalled || got.Current == nil || got.Current.InstallationRef.Name != first.Name || got.Current.Image == nil || got.Current.Image.Name != imageName {
		t.Fatalf("after the install: %+v", got)
	}

	second := i.ask(machine, imageName, first.Name)
	i.reconcile(second)
	if got := os(); got.State != fleetv1.OSReinstalling && got.State != fleetv1.OSWaiting || got.Current == nil || got.Current.InstallationRef.Name != first.Name {
		t.Fatalf("during the reinstall: %+v", got)
	}
	// The old OS is on the disk until the reinstall succeeds.
	i.reconcile(first)
	if phase := i.current(first).Status.Phase; phase != InstallationReady {
		t.Fatalf("the first install is %s while its successor runs", phase)
	}
	i.finish(second, InstallationReady)
	i.reconcile(first)
	replaced := i.current(first)
	if replaced.Status.Phase != InstallationReplaced || replaced.Status.ReplacedBy == nil || replaced.Status.ReplacedBy.Name != second.Name || replaced.Status.Login != nil {
		t.Fatalf("the first install after its successor: %+v", replaced.Status)
	}
	if got := os(); got.State != fleetv1.OSInstalled || got.Current.InstallationRef.Name != second.Name {
		t.Fatalf("after the reinstall: %+v", got)
	}

	third := i.ask(machine, imageName, second.Name)
	i.reconcile(third)
	// Custody admits it at a higher fence, and it then fails at an unknown
	// point.
	i.until("the reinstall is admitted", func() bool {
		status := i.operationFor(machine, third).Status
		return status.Admission != nil
	})
	operation := i.operationFor(machine, third)
	admission, fence := operation.Status.Admission, operation.Status.Fence
	operation.Status = endedStatus(ops.PhaseFailed, custody.ReasonStepFailed, true)
	operation.Status.Admission, operation.Status.Fence = admission, fence
	if err := i.admin.Status().Update(i.ctx, operation); err != nil {
		t.Fatal(err)
	}
	i.reconcile(third)
	got = os()
	// The disk may have changed, so no OS is proven on it.
	if got.State != fleetv1.OSUnknown || got.Current != nil || got.LastFailure == nil || got.LastFailure.InstallationRef.Name != third.Name {
		t.Fatalf("after a failed reinstall: %+v", got)
	}
	// The second is still the Machine's current install, so it is not
	// replaced.
	if ref := i.getIn(i.public, machine).Status.CurrentInstallationRef; ref == nil || ref.Name != second.Name {
		t.Fatalf("currentInstallationRef = %v", ref)
	}
	i.reconcile(second)
	if phase := i.current(second).Status.Phase; phase != InstallationReady {
		t.Fatalf("the current install is %s after a failed reinstall", phase)
	}
}
