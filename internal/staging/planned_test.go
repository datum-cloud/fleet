package staging

import (
	"context"
	"slices"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/tenancy"
)

// heldQuota records the quota claims the allocator holds, by Machine UID.
type heldQuota struct {
	mu   sync.Mutex
	held map[types.UID]bool
}

func (q *heldQuota) Acquire(_ context.Context, machine allocation.Machine) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held == nil {
		q.held = map[types.UID]bool{}
	}
	q.held[machine.UID] = true
	return "quota-" + string(machine.UID), nil
}

func (q *heldQuota) Release(_ context.Context, machine allocation.Machine) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.held, machine.UID)
	return nil
}

func (q *heldQuota) holds(claim *fleetv1.Machine) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.held[claim.UID]
}

// plannedSlot records a DeviceClaim for an example server and a planned
// capacity for it, in the fixture pool and Location, Disabled, expected to
// provide the fixture profile and reserved for project.
func (s *stack) plannedSlot(name, project string) *fleetv1.MachineCapacity {
	s.t.Helper()
	s.create(&inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: providerNamespace}, Spec: inventory.DeviceClaimSpec{
		Lifecycle:     inventory.ClaimInstallation,
		DeviceTypeRef: inventory.LocalReference{Name: "example"},
		Placement:     inventory.Placement{Scope: "RackUnits", RackRef: &inventory.LocalReference{Name: "rack-example-01"}, Position: 12, Height: 1, Face: "front"},
	}})
	reserved := tenancy.Project(project)
	capacity := &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: providerNamespace, Labels: map[string]string{"pool": "example"}},
		Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: name}, ExpectedMachineProfileRef: &fleetv1.LocalReference{Name: profileName},
			LocationRef: &fleetv1.LocalReference{Name: locationName}, ReservedFor: &reserved, AllocationPolicy: "Disabled", CleaningPolicyRef: fleetv1.LocalReference{Name: "example-cleaning"}, ReclaimPolicy: "Retain"}}
	s.create(capacity)
	return capacity
}

func (s *stack) slot(name string) *fleetv1.MachineCapacity {
	s.t.Helper()
	capacity := &fleetv1.MachineCapacity{}
	if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: name}, capacity); err != nil {
		s.t.Fatal(err)
	}
	return capacity
}

// delivered waits until the projector reports the slot's Delivered reason.
func (s *stack) delivered(name, reason string) {
	s.t.Helper()
	s.until("the slot reports "+reason, func() bool {
		condition := apiMeta.FindStatusCondition(s.slot(name).Status.Conditions, fleetv1.ConditionDelivered)
		return condition != nil && condition.Reason == reason
	})
}

// waiting asserts an accepted, unbound Machine that waits for delivery and
// holds its quota and no allocation.
func (s *stack) waiting(claim *fleetv1.Machine, quota *heldQuota) {
	s.t.Helper()
	got := s.get(claim)
	assertCondition(s.t, got, "Accepted", metav1.ConditionTrue, admissionReason)
	assertCondition(s.t, got, "Bound", metav1.ConditionFalse, fleetv1.ReasonAwaitingDelivery)
	assertCondition(s.t, got, "Ready", metav1.ConditionFalse, fleetv1.ReasonAwaitingDelivery)
	if got.Status.Phase != "Pending" || got.Status.AllocatedHardware != nil {
		s.t.Fatalf("a waiting Machine is %s with hardware %+v", got.Status.Phase, got.Status.AllocatedHardware)
	}
	if !quota.holds(got) {
		s.t.Fatalf("the waiting Machine %s holds no quota", got.Name)
	}
	if record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, got)); err != nil || record != nil {
		s.t.Fatalf("the waiting Machine %s has allocation %+v, %v", got.Name, record, err)
	}
}

// TestAMachineWaitsForItsPlannedServerAndBindsOnDelivery reserves a planned
// slot for a project through a reserved-only offering. The project is granted
// the offering; more Machines than reservations are accepted, claim quota and
// all wait for delivery, never bound. A project with no reservation is told
// no server is available. A Device recorded at the slot reports Arrived.
// Deleting a waiting Machine releases its quota. After staff attach the
// Device, it is commissioned and enabled, a waiting Machine binds it, and
// the reservation was never rewritten.
func TestAMachineWaitsForItsPlannedServerAndBindsOnDelivery(t *testing.T) {
	s := startStack(t)
	quota := &heldQuota{}
	s.allocator.Quota = quota
	s.dedicatedOffering()
	const name = "slot-example-01"
	s.plannedSlot(name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	if listed := catalogOf(t, s.public).classes[dedicatedClass]; !slices.Equal(listed, []string{profileName}) {
		t.Fatalf("a planned reservation published %v; want the offering's profile", listed)
	}

	handler := s.handler()
	first, second := dedicatedClaim("first"), dedicatedClaim("second")
	for _, claim := range []*fleetv1.Machine{first, second} {
		s.createIn(s.public, claim)
		drive(t, s.ctx, handler, consumerProject, claim, 2)
		s.waiting(claim, quota)
	}

	// No reservation of this project's: the ordinary reason.
	other := s.consumer(otherConsumer)
	plain := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "plain"}, Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: className}, MachineProfileRef: fleetv1.LocalReference{Name: profileName}, LocationRef: fleetv1.LocalReference{Name: locationName}}}
	s.createIn(other, plain)
	drive(t, s.ctx, s.handlerFor(other, otherConsumer), otherConsumer, plain, 2)
	assertCondition(t, s.getIn(other, plain), "Bound", metav1.ConditionFalse, "InsufficientCapacity")

	s.delivered(name, fleetv1.ReasonAwaitingDelivery)
	device := s.record(1, name)
	s.delivered(name, fleetv1.ReasonArrived)
	drive(t, s.ctx, handler, consumerProject, first, 1)
	s.waiting(first, quota)

	// A waiting Machine deleted before any server was chosen releases its
	// quota.
	if err := s.public.Delete(s.ctx, s.get(second)); err != nil {
		t.Fatal(err)
	}
	s.until("the waiting Machine is released", func() bool {
		if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, second)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(second), &fleetv1.Machine{}))
	})
	if quota.holds(second) {
		t.Fatal("a deleted waiting Machine still holds quota")
	}

	// Staff attach the Device. Not yet on sale, the Machine still waits.
	capacity := s.slot(name)
	reserved := *capacity.Spec.ReservedFor
	capacity.Spec.DeviceRef = &fleetv1.LocalReference{Name: device.Name}
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	s.delivered(name, fleetv1.ReasonAttached)
	drive(t, s.ctx, handler, consumerProject, first, 1)
	s.waiting(first, quota)

	// Staff put it on sale; once commissioned it is offered and binds.
	capacity = s.slot(name)
	capacity.Spec.AllocationPolicy = "Enabled"
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	generation := s.slot(name).Generation
	s.commission(device, capacity)
	drive(t, s.ctx, handler, consumerProject, first, 1)
	assertCondition(t, s.get(first), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, first))
	if err != nil || record == nil || record.Spec.DeviceRef.Name != device.Name || record.Spec.MachineCapacityRef.Name != name || !record.Spec.ReservedOnly {
		t.Fatalf("allocation = %+v, %v", record, err)
	}
	final := s.slot(name)
	if final.Generation != generation || final.Spec.ReservedFor == nil || *final.Spec.ReservedFor != reserved {
		t.Fatalf("the capacity spec was rewritten: generation %d -> %d, reservedFor %+v", generation, final.Generation, final.Spec.ReservedFor)
	}
}

// TestClearingAPlannedReservationWithdrawsAccessAndKeepsTheMachine clears the
// only reservation, on a planned slot, of a project with a waiting Machine.
// The offering is withdrawn from its catalog and the Machine says access is
// not granted. It is not deleted.
func TestClearingAPlannedReservationWithdrawsAccessAndKeepsTheMachine(t *testing.T) {
	s := startStack(t)
	s.allocator.Quota = &heldQuota{}
	s.dedicatedOffering()
	const name = "slot-example-01"
	s.plannedSlot(name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	handler := s.handler()
	claim := dedicatedClaim("waiting")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionFalse, fleetv1.ReasonAwaitingDelivery)

	capacity := s.slot(name)
	capacity.Spec.ReservedFor = nil
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	// Before and after the publisher prunes the class.
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	assertCondition(t, s.get(claim), "Accepted", metav1.ConditionFalse, "AccessNotGranted")
	s.publish(s.public, consumerProject)
	if _, listed := catalogOf(t, s.public).classes[dedicatedClass]; listed {
		t.Fatal("clearing the last reservation did not withdraw the offering")
	}
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Accepted", metav1.ConditionFalse, "AccessNotGranted")
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "AccessNotGranted")
	if !got.DeletionTimestamp.IsZero() {
		t.Fatal("the waiting Machine was deleted")
	}
}

// TestNamingAnUngrantedOfferingRevealsNothing has a project that was never
// granted the reserved-only offering create a Machine naming a class of
// that name. The class is not in its catalog, so the Machine reports the
// class pending, on every pass, exactly as for a name no provider offering
// has: unless the customer edits the Machine's status, it does not show
// that the offering exists. The Machine carries the finalizer admission adds
// to every Machine.
func TestNamingAnUngrantedOfferingRevealsNothing(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	s.plannedSlot("slot-example-01", consumerProject.RouteName)
	other := s.consumer(otherConsumer)
	s.publish(other, otherConsumer)
	if _, listed := catalogOf(t, other).classes[dedicatedClass]; listed {
		t.Fatal("the offering was published to a project with no grant")
	}
	handler := s.handlerFor(other, otherConsumer)
	for _, class := range []string{dedicatedClass, "no-such-offering"} {
		probe := dedicatedClaim("probe-" + class)
		probe.Spec.MachineClassRef.Name = class
		probe.Finalizers = []string{allocation.MachineFinalizer}
		s.createIn(other, probe)
		drive(t, s.ctx, handler, otherConsumer, probe, 3)
		got := s.getIn(other, probe)
		assertCondition(t, got, "Bound", metav1.ConditionFalse, "MachineClassPending")
		assertCondition(t, got, "Ready", metav1.ConditionFalse, "MachineClassPending")
		if message := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound").Message; message != "MachineClass \""+class+"\" does not exist in this project. Create a Machine that names a class listed in this project, or ask the provider for this one." {
			t.Errorf("message = %q", message)
		}
		if accepted := apiMeta.FindStatusCondition(got.Status.Conditions, "Accepted"); accepted == nil || accepted.Status != metav1.ConditionTrue {
			t.Fatalf("Machine naming %q: Accepted = %+v", class, accepted)
		}
	}
}
