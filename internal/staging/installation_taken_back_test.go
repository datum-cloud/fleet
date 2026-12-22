package staging

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// markTaken marks the Machine's allocation as a reclaim or a staff recovery
// does, in the phase given.
func (i *installer) markTaken(machine *fleetv1.Machine, condition, phase string) {
	i.t.Helper()
	record, err := i.allocator.Get(i.ctx, machineIdentity(i.project, machine))
	if err != nil || record == nil {
		i.t.Fatalf("allocation = %v, %v", record, err)
	}
	record.Status.Phase = phase
	apiMeta.SetStatusCondition(&record.Status.Conditions, metav1.Condition{Type: condition, Status: metav1.ConditionTrue, Reason: "Synthetic", Message: "synthetic"})
	if err := i.admin.Status().Update(i.ctx, record); err != nil {
		i.t.Fatal(err)
	}
}

// assertTakenBack fails unless the Installation ended because its Machine
// lost its server, created no operation and is not handled again.
func (i *installer) assertTakenBack(installation *fleetv1.Installation, machine *fleetv1.Machine) {
	i.t.Helper()
	failed := i.current(installation)
	assertInstallation(i.t, failed, InstallationFailed, reasonServerTakenBack, reasonServerTakenBack, metav1.ConditionFalse)
	for _, kind := range []string{"Accepted", "Ready"} {
		if got := apiMeta.FindStatusCondition(failed.Status.Conditions, kind); got.Message != takenBackMessage {
			i.t.Fatalf("%s message = %q", kind, got.Message)
		}
	}
	if failed.Status.MachineUID != string(machine.UID) {
		i.t.Fatalf("machineUID = %q, want %q", failed.Status.MachineUID, machine.UID)
	}
	if failed.Status.Disk != fleetv1.DiskUnchanged {
		i.t.Fatalf("disk = %q, want %q", failed.Status.Disk, fleetv1.DiskUnchanged)
	}
	if created := i.operations(); len(created) != 0 {
		i.t.Fatalf("operations = %d, want none", len(created))
	}
	i.reconcile(installation)
	if again := i.current(installation); again.ResourceVersion != failed.ResourceVersion {
		i.t.Fatal("a Failed Installation was rewritten")
	}
}

// TestInstallationEndsWhenItsMachinesServerWasTakenBack asks for an
// installation on a Machine that lost its server for good, by each way and in
// each phase the allocation can then have. The predecessor it names is wrong,
// and the answer must still not send the customer back to this Machine.
func TestInstallationEndsWhenItsMachinesServerWasTakenBack(t *testing.T) {
	for _, test := range []struct{ name, condition, phase string }{
		{"reclaim under way", allocation.ConditionReclaimed, fleetv1.AllocationReleasing},
		{"reclaimed", allocation.ConditionReclaimed, fleetv1.AllocationReleased},
		{"recovery just begun", allocation.ConditionRecovered, fleetv1.AllocationActive},
		{"recovered", allocation.ConditionRecovered, fleetv1.AllocationReleased},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := startStack(t)
			s.server(1)
			i := s.installer()
			i.publishImage(imageName, fleetv1.ImageAvailable)
			machine := i.bound("taken-back")
			i.markTaken(machine, test.condition, test.phase)
			for _, predecessor := range []string{"", "never-existed"} {
				installation := i.ask(machine, imageName, predecessor)
				i.reconcile(installation)
				i.assertTakenBack(installation, machine)
			}
		})
	}
}

// TestAWaitingInstallationEndsWhenItsServerIsTakenBack starts to wait while
// the Machine holds its server. The reservation is then removed, and the
// reclaimer takes the server back.
func TestAWaitingInstallationEndsWhenItsServerIsTakenBack(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.reserve(device.Name, consumerProject.RouteName)
	i := s.installer()
	s.publish(i.public, i.project)
	machine := dedicatedClaim("dedicated")
	s.createIn(i.public, machine)
	drive(t, s.ctx, s.handlerFor(i.public, i.project), i.project, machine, 2)
	machine = i.getIn(i.public, machine)
	assertCondition(t, machine, "Bound", metav1.ConditionTrue, "MachineAllocationActive")

	// No image of this name is published yet, so the Installation waits.
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	assertInstallation(t, i.current(installation), InstallationPending, "ImageNotFound", "ImageNotFound", metav1.ConditionUnknown)

	record, err := s.allocator.Get(s.ctx, machineIdentity(i.project, machine))
	if err != nil || record == nil {
		t.Fatalf("allocation = %v, %v", record, err)
	}
	s.startReclaimer()
	s.releasePolicy(device.Name, nil, fleetv1.ReservationReleaseReclaim)
	s.until("the reclaimer releases the allocation", func() bool {
		current := &fleetv1.MachineAllocation{}
		return s.admin.Get(s.ctx, client.ObjectKeyFromObject(record), current) == nil && current.Status.Phase == fleetv1.AllocationReleased && allocation.Reclaimed(current)
	})
	i.reconcile(installation)
	i.assertTakenBack(installation, machine)
}

// TestInstallationWhoseRecordIsGoneClaimsNothingOfTheDisks deletes the
// operation of an Installation before the server is taken back. What it did is
// not known, so the message does not say that nothing was installed.
func TestInstallationWhoseRecordIsGoneClaimsNothingOfTheDisks(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("lost-record")
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	created := i.operations()
	if len(created) != 1 || i.current(installation).Status.ResolvedImage == nil {
		t.Fatalf("operations = %d, status = %+v", len(created), i.current(installation).Status)
	}
	if err := s.admin.Delete(s.ctx, &created[0]); err != nil {
		t.Fatal(err)
	}
	i.markTaken(machine, allocation.ConditionRecovered, fleetv1.AllocationReleased)
	i.reconcile(installation)
	failed := i.current(installation)
	assertInstallation(t, failed, InstallationFailed, reasonServerTakenBack, reasonServerTakenBack, metav1.ConditionFalse)
	if got := apiMeta.FindStatusCondition(failed.Status.Conditions, "Ready"); got.Message != takenBackLostMessage || failed.Status.Disk != fleetv1.DiskMayHaveChanged {
		t.Fatalf("disk = %q, message = %q", failed.Status.Disk, got.Message)
	}
}

// The customer deals with the provider, so neither message names Fleet.
func TestTakenBackMessagesDoNotNameFleet(t *testing.T) {
	for _, message := range []string{takenBackMessage, takenBackLostMessage} {
		if strings.Contains(strings.ToLower(message), "fleet") {
			t.Errorf("message names Fleet: %q", message)
		}
	}
}

// laggingInstalls reads no DeviceInstallation, as a cache does that has not caught up.
type laggingInstalls struct{ client.Client }

func (c laggingInstalls) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*ops.DeviceInstallation); ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "deviceinstallations"}, key.Name)
	}
	return c.Client.Get(ctx, key, object, opts...)
}

// TestALaggingCacheDoesNotEndARunningInstallation takes the server back while
// the operation exists and the provider cache does not show it. The refusal
// would be final and say that nothing was installed.
func TestALaggingCacheDoesNotEndARunningInstallation(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("lagging")
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	if created := i.operations(); len(created) != 1 {
		t.Fatalf("operations = %d, want 1", len(created))
	}
	i.markTaken(machine, allocation.ConditionReclaimed, fleetv1.AllocationReleasing)
	i.handler.Provider = laggingInstalls{s.admin}
	i.reconcile(installation)
	if got := i.current(installation); got.Status.Phase != InstallationInstalling {
		t.Fatalf("phase = %q, want %q: %+v", got.Status.Phase, InstallationInstalling, got.Status.Conditions)
	}
}

// TestAnUnadmittedInstallationEndsWhenItsServerIsTakenBack takes the server
// back while the Installation's operation waits for custody, which then ends
// it. The operation's own reason would send the customer back to the Machine.
func TestAnUnadmittedInstallationEndsWhenItsServerIsTakenBack(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.reserve(device.Name, consumerProject.RouteName)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	s.publish(i.public, i.project)
	machine := dedicatedClaim("dedicated")
	s.createIn(i.public, machine)
	drive(t, s.ctx, s.handlerFor(i.public, i.project), i.project, machine, 2)
	machine = i.getIn(i.public, machine)
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	if created := i.operations(); len(created) != 1 || created[0].Status.Phase.Ended() {
		t.Fatalf("operations = %+v, want one that has not ended", created)
	}

	s.startReclaimer()
	s.releasePolicy(device.Name, nil, fleetv1.ReservationReleaseReclaim)
	s.eventually("the allocation is taken back", func() bool {
		held, err := s.allocator.Get(s.ctx, machineIdentity(i.project, machine))
		return err == nil && held != nil && allocation.Reclaimed(held)
	})
	s.until("custody ends the operation", func() bool { return i.operations()[0].Status.Phase.Ended() })
	ended := i.operations()[0].Status
	if !neverRan(ended) {
		t.Fatalf("the operation ran: %+v", ended)
	}
	i.reconcile(installation)
	failed := i.current(installation)
	assertInstallation(t, failed, InstallationFailed, reasonServerTakenBack, reasonServerTakenBack, metav1.ConditionFalse)
	if got := apiMeta.FindStatusCondition(failed.Status.Conditions, "Ready"); got.Message != takenBackMessage || failed.Status.Disk != fleetv1.DiskUnchanged {
		t.Fatalf("disk = %q, message = %q", failed.Status.Disk, got.Message)
	}
}

// TestAnInstallationThatRanKeepsItsOwnReason: a server taken back says
// nothing of what an operation did to its disks.
func TestAnInstallationThatRanKeepsItsOwnReason(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("ran")
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	operation := i.operations()[0]
	at := metav1.Now()
	operation.Status = ops.OperationStatus{Phase: ops.PhaseFailed, Reason: "StepFailed", FinishedAt: &at, AdmittedAt: &at}
	if err := s.admin.Status().Update(s.ctx, &operation); err != nil {
		t.Fatal(err)
	}
	i.markTaken(machine, allocation.ConditionRecovered, fleetv1.AllocationReleased)
	i.reconcile(installation)
	failed := i.current(installation)
	assertInstallation(t, failed, InstallationFailed, "InstallationAdmitted", "StepFailed", metav1.ConditionTrue)
	if failed.Status.Disk != fleetv1.DiskMayHaveChanged {
		t.Fatalf("disk = %q", failed.Status.Disk)
	}
}

// TestARecoveryCountsBeforeItMarksTheAllocation: a recovery takes custody and
// then marks the allocation, and custody can end an operation in between.
func TestARecoveryCountsBeforeItMarksTheAllocation(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("recovering")
	end := func() *fleetv1.Installation {
		t.Helper()
		installation := i.ask(machine, imageName, "")
		i.reconcile(installation)
		for _, operation := range i.operations() {
			if operation.Status.Phase.Ended() {
				continue
			}
			at := metav1.Now()
			operation.Status = ops.OperationStatus{Phase: ops.PhaseCancelled, Reason: custody.ReasonHolderMismatch, FinishedAt: &at}
			if err := s.admin.Status().Update(s.ctx, &operation); err != nil {
				t.Fatal(err)
			}
		}
		i.reconcile(installation)
		return i.current(installation)
	}
	// Nothing took the server back, so the operation's own reason stands.
	assertInstallation(t, end(), InstallationFailed, "InstallationAdmitted", custody.ReasonHolderMismatch, metav1.ConditionTrue)

	held, err := s.allocator.Get(s.ctx, machineIdentity(i.project, machine))
	if err != nil || held == nil {
		t.Fatalf("allocation = %v, %v", held, err)
	}
	state := s.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: held.Name}, OpenGates: []ops.ReleaseGate{ops.GateCleaning}, Recovery: &ops.LocalReference{Name: "recovery-example"}}
	if err := s.admin.Update(s.ctx, state); err != nil {
		t.Fatal(err)
	}
	assertInstallation(t, end(), InstallationFailed, reasonServerTakenBack, reasonServerTakenBack, metav1.ConditionFalse)
}
