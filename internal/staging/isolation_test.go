package staging

import (
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
)

// twin is a Machine in another project with the same namespace, name and
// UID as one this project holds, the closest another project can come to
// naming it.
func (s *stack) twin(public client.Client, of *fleetv1.Machine) *fleetv1.Machine {
	s.t.Helper()
	twin := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: of.Namespace, Name: of.Name, UID: of.UID, Generation: 1}, Spec: of.Spec}
	twin.Spec.Creator = nil
	if err := public.Create(s.ctx, twin); err != nil {
		s.t.Fatal(err)
	}
	return twin
}

// requireHeldBy fails unless custody of the Device names the allocation, and
// the allocation is still Active on it.
func (s *stack) requireHeldBy(device *inventory.Device, held *fleetv1.MachineAllocation) {
	s.t.Helper()
	if holder := s.custody(device.Name).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef == nil || holder.AllocationRef.Name != held.Name {
		s.t.Fatalf("holder = %+v, want allocation %s", holder, held.Name)
	}
	current := &fleetv1.MachineAllocation{}
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(held), current); err != nil {
		s.t.Fatal(err)
	}
	if current.Status.Phase != fleetv1.AllocationActive || current.Spec.DeviceRef.Name != device.Name || current.Spec.ConsumerRef != held.Spec.ConsumerRef {
		s.t.Fatalf("allocation = %s on %s for %+v, want Active on %s for %+v", current.Status.Phase, current.Spec.DeviceRef.Name, current.Spec.ConsumerRef, device.Name, held.Spec.ConsumerRef)
	}
}

// TestAnotherProjectCannotBindAServerThisProjectHolds binds the only server to
// one project's Machine. A Machine in another project with the same name and
// UID gets no allocation and leaves the holder alone, and an event for the
// other project never reaches the first project's handler. The server goes to
// the other project only after the first releases it and its wipe succeeds.
func TestAnotherProjectCannotBindAServerThisProjectHolds(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	owner := s.handler()
	held := s.claim("web")
	drive(t, s.ctx, owner, consumerProject, held, 2)
	assertPhase(t, s.get(held), "Ready")
	allocation := s.allocated(consumerProject, held)
	if allocation == nil || allocation.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("owner allocation = %+v", allocation)
	}

	other := s.consumer(otherConsumer)
	intruder := s.handlerFor(other, otherConsumer)
	twin := s.twin(other, held)
	drive(t, s.ctx, intruder, otherConsumer, twin, 2)
	got := s.getIn(other, twin)
	assertPhase(t, got, "Pending")
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	if got.Status.AllocatedHardware != nil {
		t.Fatalf("the other project's Machine reports hardware: %+v", got.Status.AllocatedHardware)
	}
	if found := s.allocated(otherConsumer, twin); found != nil {
		t.Fatalf("the other project's Machine has allocation %s", found.Name)
	}
	if mine, theirs := machineIdentity(consumerProject, held), machineIdentity(otherConsumer, twin); mine == theirs {
		t.Fatalf("both projects' Machines resolve to %+v", mine)
	}
	s.requireHeldBy(device, allocation)

	// An event from the other project is never served by this project's
	// handler, even when it names this project's Machine exactly.
	if out := owner.ReconcileEvent(s.ctx, projectRequest(otherConsumer, held)); !errors.Is(out.RetryError, manager.ErrEventWiringUnavailable) {
		t.Fatalf("the owner's handler served another project's event: %+v", out)
	}
	s.requireHeldBy(device, allocation)

	// While the release wipes the server, the other project still cannot
	// bind it.
	if err := s.public.Delete(s.ctx, s.get(held)); err != nil {
		t.Fatal(err)
	}
	if out := owner.ReconcileEvent(s.ctx, projectRequest(consumerProject, held)); out.RetryError != nil {
		t.Logf("release: %v", out.RetryError)
	}
	drive(t, s.ctx, intruder, otherConsumer, twin, 1)
	if found := s.allocated(otherConsumer, twin); found != nil {
		t.Fatalf("the other project bound the server during its release: %+v", found.Spec)
	}
	s.until("the owner's Machine is released", func() bool {
		if out := owner.ReconcileEvent(s.ctx, projectRequest(consumerProject, held)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(held), &fleetv1.Machine{}))
	})
	wipe := &ops.DeviceWipe{}
	if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: custody.WipeName(allocation.Name, 1)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("release wipe = %+v, %v", wipe.Status, err)
	}
	drive(t, s.ctx, intruder, otherConsumer, twin, 1)
	assertPhase(t, s.getIn(other, twin), "Ready")
	if next := s.allocated(otherConsumer, twin); next == nil || next.Name == allocation.Name || next.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("the other project's allocation after the wipe = %+v", next)
	}
}

// TestAnotherProjectCannotInstallOnAServerThisProjectHolds binds the only
// server to one project's Machine. Installations in another project that name
// that Machine wait with a twin Machine of the same name and UID, are refused
// without one, and never create an operation, so nothing reaches the server. The owner can
// still install on it afterwards.
func TestAnotherProjectCannotInstallOnAServerThisProjectHolds(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	owner := s.installer()
	owner.publishImage(imageName, fleetv1.ImageAvailable)
	held := owner.bound("web")
	allocation := s.allocated(consumerProject, held)
	if allocation == nil || allocation.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("owner allocation = %+v", allocation)
	}

	intruder := s.installerFor(otherConsumer)
	intruder.receiveImage(imageName)
	// The other project has no Machine of that name.
	absent := intruder.ask(held, imageName, "")
	intruder.reconcile(absent)
	assertInstallation(t, intruder.current(absent), InstallationFailed, "MachineNotFound", "MachineNotFound", metav1.ConditionFalse)

	// A twin Machine resolves to the other project's own allocation, which
	// does not exist.
	twin := s.twin(intruder.public, held)
	unbound := intruder.ask(twin, imageName, "")
	intruder.reconcile(unbound)
	assertInstallation(t, intruder.current(unbound), InstallationPending, "MachineNotBound", "MachineNotBound", metav1.ConditionUnknown)
	for _, waiting := range []*fleetv1.Installation{absent, unbound} {
		if got := intruder.current(waiting); got.Status.ResolvedImage != nil {
			t.Fatalf("%s resolved an image for another project's server: %+v", waiting.Name, got.Status.ResolvedImage)
		}
	}
	if created := s.installationsOn(device); len(created) != 0 {
		t.Fatalf("another project's Installations created operations on the server: %v", created)
	}

	// An event from the other project is never served by the owner's
	// handler.
	request := manager.ProjectRequest{AuthorityID: otherConsumer.AuthorityID, ProjectUID: otherConsumer.UID, Namespace: unbound.Namespace, Name: unbound.Name, UID: unbound.UID}
	if out := owner.handler.ReconcileEvent(s.ctx, request); !errors.Is(out.RetryError, manager.ErrEventWiringUnavailable) {
		t.Fatalf("the owner's handler served another project's event: %+v", out)
	}
	if created := s.installationsOn(device); len(created) != 0 {
		t.Fatalf("a misrouted event created operations on the server: %v", created)
	}
	s.requireHeldBy(device, allocation)

	// The owner's own Installation still runs on its server.
	mine := owner.ask(held, imageName, "")
	owner.reconcile(mine)
	created := s.installationsOn(device)
	if len(created) != 1 || created[0] != custody.InstallationName(allocation.Name, string(mine.UID)) {
		t.Fatalf("operations after the owner's Installation = %v", created)
	}
	intruder.reconcile(unbound)
	if got := s.installationsOn(device); len(got) != 1 {
		t.Fatalf("operations after the other project's Installation ran again = %v", got)
	}
}

// installationsOn names every DeviceInstallation for the Device.
func (s *stack) installationsOn(device *inventory.Device) []string {
	s.t.Helper()
	var list ops.DeviceInstallationList
	if err := s.admin.List(s.ctx, &list, client.InNamespace(providerNamespace)); err != nil {
		s.t.Fatal(err)
	}
	var names []string
	for _, operation := range list.Items {
		if operation.Spec.DeviceRef.Name == device.Name {
			names = append(names, operation.Name)
		}
	}
	return names
}
