package staging

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/manager"
)

func (i *installer) request(installation *fleetv1.Installation) manager.ProjectRequest {
	return manager.ProjectRequest{AuthorityID: consumerProject.AuthorityID, ProjectUID: consumerProject.UID, Namespace: installation.Namespace, Name: installation.Name, UID: installation.UID}
}

// end ends an operation that custody has not admitted.
func (i *installer) end(operation *ops.DeviceInstallation, phase ops.Phase) {
	i.t.Helper()
	finished := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	operation.Status = ops.OperationStatus{Phase: phase, Reason: "Example", FinishedAt: &finished}
	if err := i.admin.Status().Update(i.ctx, operation); err != nil {
		i.t.Fatal(err)
	}
}

func (i *installer) finish(installation *fleetv1.Installation, phase string) {
	i.t.Helper()
	i.until(installation.Name+" is "+phase, func() bool {
		i.reconcile(installation)
		return i.current(installation).Status.Phase == phase
	})
}

func (i *installer) names(machine *fleetv1.Machine) string {
	i.t.Helper()
	if ref := i.getIn(i.public, machine).Status.CurrentInstallationRef; ref != nil {
		return ref.Name
	}
	return ""
}

func TestAnInstallationWaitsWhileAnotherHasNotFinished(t *testing.T) {
	for _, tt := range []struct {
		name  string
		phase ops.Phase
	}{
		{"and is refused once the other succeeded", ops.PhaseSucceeded},
		{"and runs once the other failed", ops.PhaseFailed},
		{"and runs once the other was cancelled", ops.PhaseCancelled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := startStack(t)
			s.server(1)
			i := s.installer()
			i.publishImage(imageName, fleetv1.ImageAvailable)
			machine := i.bound("contested")
			first, second := i.ask(machine, imageName, ""), i.ask(machine, imageName, "")
			i.reconcile(first)
			i.reconcile(second)
			assertInstallation(t, i.current(second), InstallationPending, "InstallationInProgress", "InstallationInProgress", metav1.ConditionUnknown)
			written := i.current(second).ResourceVersion
			i.reconcile(second)
			if i.current(second).ResourceVersion != written {
				t.Fatal("a waiting Installation was rewritten")
			}
			created := i.operations()
			if len(created) != 1 {
				t.Fatalf("operations = %d, want 1", len(created))
			}

			if tt.phase == ops.PhaseSucceeded {
				i.finish(first, InstallationReady)
				i.reconcile(second)
				assertInstallation(t, i.current(second), InstallationFailed, "PredecessorMismatch", "PredecessorMismatch", metav1.ConditionFalse)
				if got := i.names(machine); len(i.operations()) != 1 || got != first.Name {
					t.Fatalf("operations = %d, the Machine names %q", len(i.operations()), got)
				}
				return
			}
			i.end(&created[0], tt.phase)
			i.reconcile(first)
			i.finish(second, InstallationReady)
			if got := i.names(machine); got != second.Name {
				t.Fatalf("the Machine names %q, want %q", got, second.Name)
			}
		})
	}
}

// createHook runs during once, just before the provider creates a
// DeviceInstallation, as another manager replica would run.
type createHook struct {
	client.Client
	during func()
}

func (c *createHook) Create(ctx context.Context, object client.Object, opts ...client.CreateOption) error {
	if _, ok := object.(*ops.DeviceInstallation); ok && c.during != nil {
		during := c.during
		c.during = nil
		during()
	}
	return c.Client.Create(ctx, object, opts...)
}

// TestTwoInstallationsCreatedAtOnceRunOnce has two replicas each find no
// other installation and create one. Custody runs the first and refuses the
// second, or runs the second when the first fails.
func TestTwoInstallationsCreatedAtOnceRunOnce(t *testing.T) {
	for _, reinstall := range []bool{false, true} {
		s := startStack(t)
		s.server(1)
		i := s.installer()
		i.publishImage(imageName, fleetv1.ImageAvailable)
		machine := i.bound("raced")
		predecessor, before := "", 0
		if reinstall {
			installed := i.ask(machine, imageName, "")
			i.finish(installed, InstallationReady)
			predecessor, before = installed.Name, 1
		}
		one, two := i.ask(machine, imageName, predecessor), i.ask(machine, imageName, predecessor)
		s.allocator.Provider = &createHook{Client: s.admin, during: func() { i.reconcile(two) }}
		i.reconcile(one)
		if created := i.operations(); len(created) != before+2 {
			t.Fatalf("operations = %d, want both of the race", len(created))
		}
		s.until("both end", func() bool {
			i.reconcile(one)
			i.reconcile(two)
			return i.current(one).Status.CompletedAt != nil && i.current(two).Status.CompletedAt != nil
		})
		won, lost := i.current(one), i.current(two)
		if won.Status.Phase != InstallationReady {
			won, lost = lost, won
		}
		if won.Status.Phase != InstallationReady {
			t.Fatalf("neither ran: %+v %+v", won.Status, lost.Status)
		}
		assertInstallation(t, lost, InstallationFailed, "InstallationAdmitted", "PredecessorMismatch", metav1.ConditionTrue)
		if got := i.names(machine); got != won.Name {
			t.Fatalf("the Machine names %q, but its server runs %q", got, won.Name)
		}
		for _, operation := range i.operations() {
			if operation.Status.Reason == "PredecessorMismatch" && operation.Status.Admission != nil {
				t.Fatalf("the refused installation was admitted: %+v", operation.Status)
			}
		}
	}
}

// TestAMachineNamesTheInstallationThatRanLast loses the first Installation's
// Ready write, replaces it, and then reports the first again.
func TestAMachineNamesTheInstallationThatRanLast(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("reordered")
	first := i.ask(machine, imageName, "")
	i.finish(first, InstallationReady)
	second := i.ask(machine, imageName, first.Name)
	i.finish(second, InstallationReady)

	unreported := i.current(first)
	unreported.Status.Phase = InstallationInstalling
	if err := i.public.Status().Update(i.ctx, unreported); err != nil {
		t.Fatal(err)
	}
	i.reconcile(first)
	if got := i.names(machine); got != second.Name || i.current(first).Status.Phase != InstallationReady {
		t.Fatalf("the Machine names %q, want %q", got, second.Name)
	}
}

// TestAnInstallationDeletedWhileItRunsIsStillTheCurrentOne deletes an
// Installation whose operation then succeeds.
func TestAnInstallationDeletedWhileItRunsIsStillTheCurrentOne(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("abandoned")
	deleted := i.ask(machine, imageName, "")
	i.reconcile(deleted)
	if err := i.public.Delete(i.ctx, i.current(deleted)); err != nil {
		t.Fatal(err)
	}
	waiting := i.ask(machine, imageName, "")
	i.reconcile(waiting)
	assertInstallation(t, i.current(waiting), InstallationPending, "InstallationInProgress", "InstallationInProgress", metav1.ConditionUnknown)
	s.until("the operation ends", func() bool { return i.operations()[0].Status.Phase.Ended() })
	i.reconcile(waiting)
	assertInstallation(t, i.current(waiting), InstallationFailed, "PredecessorMismatch", "PredecessorMismatch", metav1.ConditionFalse)
	if got := i.names(machine); got != deleted.Name {
		t.Fatalf("the Machine names %q, want %q", got, deleted.Name)
	}
	next := i.ask(machine, imageName, deleted.Name)
	i.finish(next, InstallationReady)
	if got := i.names(machine); got != next.Name {
		t.Fatalf("the Machine names %q, want %q", got, next.Name)
	}
}

// TestAnInstallationMadeBeforeNamesWereRecordedIsFound strips what Fleet now
// records from an installation, as one made by an earlier Fleet lacks it.
func TestAnInstallationMadeBeforeNamesWereRecordedIsFound(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("earlier")
	first := i.ask(machine, imageName, "")
	i.reconcile(first)
	operation := i.operations()[0]
	operation.Annotations = nil
	if err := s.admin.Update(i.ctx, &operation); err != nil {
		t.Fatal(err)
	}
	status := i.current(first)
	status.Status.MachineUID = ""
	if err := i.public.Status().Update(i.ctx, status); err != nil {
		t.Fatal(err)
	}
	i.finish(first, InstallationReady)
	if got := i.current(first); i.names(machine) != first.Name || got.Status.MachineUID != string(machine.UID) {
		t.Fatalf("the Machine names %q, status %+v", i.names(machine), got.Status)
	}
	second := i.ask(machine, imageName, first.Name)
	i.finish(second, InstallationReady)
}

// replaced releases a deleted Machine's server and binds another Machine of
// the same name to it.
func (i *installer) replaced(machine *fleetv1.Machine) *fleetv1.Machine {
	i.t.Helper()
	handler := i.handlerFor(i.public, consumerProject)
	i.until("the Machine is gone", func() bool {
		handler.ReconcileEvent(i.ctx, projectRequest(consumerProject, machine))
		return apierrors.IsNotFound(i.public.Get(i.ctx, client.ObjectKeyFromObject(machine), &fleetv1.Machine{}))
	})
	replacement := i.claimIn(i.public, machine.Name, profileName)
	i.until("the new Machine is bound", func() bool {
		handler.ReconcileEvent(i.ctx, projectRequest(consumerProject, replacement))
		held, err := i.allocator.Get(i.ctx, machineIdentity(consumerProject, replacement))
		return err == nil && held != nil && held.Status.Phase == fleetv1.AllocationActive
	})
	return replacement
}

func TestAnInstallationNeverRunsOnARecreatedMachine(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	machine := i.bound("recreated")
	// Both wait for an image, so neither created an operation.
	pending, admittedEarlier := i.ask(machine, imageName, ""), i.ask(machine, imageName, "")
	i.reconcile(pending)
	assertInstallation(t, i.current(pending), InstallationPending, "ImageNotFound", "ImageNotFound", metav1.ConditionUnknown)
	if err := i.public.Delete(i.ctx, i.getIn(i.public, machine)); err != nil {
		t.Fatal(err)
	}
	i.reconcile(pending)
	// An earlier Fleet admitted this one and recorded no Machine.
	earlier := i.current(admittedEarlier)
	earlier.Status = fleetv1.InstallationStatus{Phase: InstallationInstalling, ResolvedImage: &fleetv1.ResolvedImage{Name: imageName, Digest: imageDigest}}
	if err := i.public.Status().Update(i.ctx, earlier); err != nil {
		t.Fatal(err)
	}

	replacement := i.replaced(machine)
	i.publishImage(imageName, fleetv1.ImageAvailable)
	for _, installation := range []*fleetv1.Installation{pending, admittedEarlier} {
		i.reconcile(installation)
		assertInstallation(t, i.current(installation), InstallationFailed, "MachineReplaced", "MachineReplaced", metav1.ConditionFalse)
	}
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("created %d operations on the new Machine's server", len(created))
	}
	fresh := i.ask(replacement, imageName, "")
	i.finish(fresh, InstallationReady)
}

// TestAnInstallationCreatedAheadOfItsMachineRuns creates Installations before
// their Machine exists: one while there is none, and one while an earlier
// Machine of the name is being deleted.
func TestAnInstallationCreatedAheadOfItsMachineRuns(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	ahead := i.ask(&fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "awaited"}}, imageName, "")
	i.reconcile(ahead)
	assertInstallation(t, i.current(ahead), InstallationPending, "MachineNotFound", "MachineNotFound", metav1.ConditionUnknown)
	machine := i.bound("awaited")
	i.finish(ahead, InstallationReady)

	if err := i.public.Delete(i.ctx, i.getIn(i.public, machine)); err != nil {
		t.Fatal(err)
	}
	next := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "install-next", CreationTimestamp: metav1.NewTime(time.Now().Add(time.Minute))}, Spec: ahead.Spec}
	if err := i.public.Create(i.ctx, next); err != nil {
		t.Fatal(err)
	}
	i.reconcile(next)
	assertInstallation(t, i.current(next), InstallationPending, "MachineDeleting", "MachineDeleting", metav1.ConditionUnknown)
	i.replaced(machine)
	i.finish(next, InstallationReady)
}

// TestAnInstallationWhoseMachineCannotBeRecordedWaits serves an Installation
// schema without status.machineUID, which drops the field.
func TestAnInstallationWhoseMachineCannotBeRecordedWaits(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("unrecorded")
	installation := i.ask(machine, imageName, "")
	full := i.handler.Public
	i.handler.Public = interceptor.NewClient(full.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if written, ok := object.(*fleetv1.Installation); ok {
			written.Status.MachineUID = ""
		}
		return c.Status().Update(ctx, object, opts...)
	}})
	out := i.handler.ReconcileEvent(i.ctx, i.request(installation))
	if !errors.Is(out.RetryError, errMachineNotRecorded) || len(i.operations()) != 0 {
		t.Fatalf("retry = %v, operations = %d", out.RetryError, len(i.operations()))
	}
	waiting := i.current(installation)
	assertInstallation(t, waiting, InstallationPending, "MachineNotRecorded", "MachineNotRecorded", metav1.ConditionUnknown)
	if ready := apiMeta.FindStatusCondition(waiting.Status.Conditions, "Ready"); strings.Contains(ready.Message, "CRD") {
		t.Fatalf("message = %q", ready.Message)
	}
	i.handler.Public = full
	i.finish(installation, InstallationReady)
}
