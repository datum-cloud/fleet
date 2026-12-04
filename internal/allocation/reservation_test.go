package allocation

import (
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// reserve dedicates the Device's capacity to the consumer, as the provider
// does, or clears the reservation when the consumer is nil.
func (e *env) reserve(device string, consumer *fleetv1.TypedReference) {
	e.t.Helper()
	capacity := e.capacity(device)
	capacity.Spec.ReservedFor = consumer
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		e.t.Fatal(err)
	}
}

// TestReservedCapacityGoesOnlyToItsProject reserves a server for one
// project. Another project's Machine cannot bind it, before or after the
// reserved project used it, and the reservation outlives the release.
func TestReservedCapacityGoesOnlyToItsProject(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner, other := e.request(1), e.request(2)
	e.reserve(device.Name, &owner.Machine.Consumer)

	if _, err := e.allocator.Allocate(e.ctx, other); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("another project's Machine: %v, want insufficient capacity", err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the refused request changed custody: %+v", holder)
	}
	allocation, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if allocation.Spec.DeviceRef.Name != device.Name || allocation.Spec.ConsumerRef != owner.Machine.Consumer || allocation.Spec.AllocationOnly {
		t.Fatalf("allocation = %+v", allocation.Spec)
	}
	e.release(allocation, owner.Machine)

	if reserved := e.capacity(device.Name).Spec.ReservedFor; reserved == nil || *reserved != owner.Machine.Consumer {
		t.Fatalf("the release changed the reservation: %+v", reserved)
	}
	again := e.request(3)
	again.Machine.Consumer, again.Machine.ConsumerUID = other.Machine.Consumer, other.Machine.ConsumerUID
	if _, err := e.allocator.Allocate(e.ctx, again); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("another project's Machine after the release: %v, want insufficient capacity", err)
	}
	// Clearing the reservation shares the server again.
	e.reserve(device.Name, nil)
	if shared, err := e.allocator.Allocate(e.ctx, again); err != nil || shared.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("shared capacity: %+v, %v", shared, err)
	}
}

// TestAReservationMadeAfterSelectionWithdrawsTheAllocation reserves the
// server for another project after an allocation selected it and before it
// claimed custody. The allocation is withdrawn and never holds the server.
func TestAReservationMadeAfterSelectionWithdrawsTheAllocation(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner, other := e.request(1), e.request(2)
	pending, err := e.allocator.newAllocation(e.ctx, other, e.capacity(device.Name), e.device(device.Name), fleetv1.Hardware{}, "")
	if err != nil {
		t.Fatal(err)
	}
	e.create(pending)
	e.reserve(device.Name, &owner.Machine.Consumer)
	if _, err := e.allocator.Allocate(e.ctx, other); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("allocate = %v, want insufficient capacity", err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("custody = %+v, want no holder", holder)
	}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(pending), pending); err == nil && pending.DeletionTimestamp.IsZero() {
		t.Fatal("the allocation that never held the server was not withdrawn")
	}
}

// allocationOnly makes every Device of the environment allocation-only.
func (e *env) allocationOnly() *quota {
	q := &quota{}
	e.allocator.Quota = q
	e.allocator.AllocationOnly = func(string) bool { return true }
	return q
}

// TestAnAllocationOnlyServerIsBoundOnlyThroughItsReservation offers an
// allocation-only server to nobody until it is reserved, then only to the
// reserved project. The allocation pins no boot or install inputs and no
// drive manifest, so a drive the cleaning policy cannot cover does not block
// the binding, and Fleet refuses to install on it.
func TestAnAllocationOnlyServerIsBoundOnlyThroughItsReservation(t *testing.T) {
	e := startEnv(t)
	e.allocationOnly()
	device := e.server(1)
	owner, other := e.request(1), e.request(2)
	for _, request := range []Request{owner, other} {
		if _, err := e.allocator.Allocate(e.ctx, request); !errors.Is(err, ErrInsufficientCapacity) {
			t.Fatalf("unreserved allocation-only server: %v, want insufficient capacity", err)
		}
	}
	e.reserve(device.Name, &owner.Machine.Consumer)
	e.unreportedDrive(device.Name)
	if _, err := e.allocator.Allocate(e.ctx, other); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("another project's Machine: %v, want insufficient capacity", err)
	}
	fence := e.custody(device.Name).Spec.Fence
	allocation, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	spec := allocation.Spec
	if !spec.AllocationOnly || spec.BootInterface != "" || len(spec.TargetDisks) != 0 || len(spec.Drives) != 0 || allocation.Status.Phase != fleetv1.AllocationActive {
		t.Fatalf("allocation = %+v, %s", spec, allocation.Status.Phase)
	}
	state := e.custody(device.Name)
	if state.Spec.Holder.Type != ops.HolderAllocation || state.Spec.Holder.AllocationRef.Name != allocation.Name || state.Spec.Fence != fence || state.Spec.ActiveOperation != nil {
		t.Fatalf("custody = %+v; binding admits no operation", state.Spec)
	}
	if _, err := e.allocator.Install(e.ctx, allocation, Installation{Installation: e.installation(1, "first", ""), Image: image()}); !errors.Is(err, ErrAllocationOnly) {
		t.Fatalf("install = %v, want %v", err, ErrAllocationOnly)
	}
}

// TestReleasingAnAllocationOnlyMachineReturnsTheServerAndQuota deletes the
// Machine bound to an allocation-only server. The server and the quota come
// back, no wipe is created and no operation is admitted, and the
// reservation stays, so the same project binds the server again.
func TestReleasingAnAllocationOnlyMachineReturnsTheServerAndQuota(t *testing.T) {
	e := startEnv(t)
	q := e.allocationOnly()
	device := e.server(1)
	owner := e.request(1)
	e.reserve(device.Name, &owner.Machine.Consumer)
	fence := e.custody(device.Name).Spec.Fence
	allocation, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil || !q.holds(owner.Machine) {
		t.Fatalf("allocate = %v, quota held %v", err, q.holds(owner.Machine))
	}
	e.until("the Machine's allocation is released", func() bool {
		released, err := e.allocator.ReleaseMachine(e.ctx, owner.Machine)
		if err != nil {
			t.Fatalf("release: %v", err)
		}
		return released
	})
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil || allocation.Status.Phase != fleetv1.AllocationReleased || allocation.Status.Wipe != nil {
		t.Fatalf("allocation = %+v, %v", allocation.Status, err)
	}
	e.until("custody has no holder", func() bool { return e.custody(device.Name).Spec.Holder.Type == ops.HolderNone })
	state := e.custody(device.Name)
	if !Free(state, e.device(device.Name)) || state.Spec.Fence != fence || q.holds(owner.Machine) {
		t.Fatalf("custody = %+v (fence was %d), quota held %v", state.Spec, fence, q.holds(owner.Machine))
	}
	var wipes ops.DeviceWipeList
	if err := e.admin.List(e.ctx, &wipes, client.InNamespace(namespace)); err != nil || len(wipes.Items) != 0 {
		t.Fatalf("wipes = %d, %v; the release creates none", len(wipes.Items), err)
	}
	if reserved := e.capacity(device.Name).Spec.ReservedFor; reserved == nil || *reserved != owner.Machine.Consumer {
		t.Fatalf("the release changed the reservation: %+v", reserved)
	}
	next := e.request(3)
	next.Machine.Consumer, next.Machine.ConsumerUID = owner.Machine.Consumer, owner.Machine.ConsumerUID
	if rebound, err := e.allocator.Allocate(e.ctx, next); err != nil || rebound.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("the reserved project could not bind the server again: %+v, %v", rebound, err)
	}
}

// TestAnAllocationOnlyReleaseIsRefusedOnceAnOperationWasAdmitted admits an
// operation under an allocation-only allocation. Nothing can clean the
// server, so the release is refused before anything changes: the allocation
// stays Active, custody keeps naming it, and the quota stays held.
func TestAnAllocationOnlyReleaseIsRefusedOnceAnOperationWasAdmitted(t *testing.T) {
	e := startEnv(t)
	q := e.allocationOnly()
	device := e.server(1)
	owner := e.request(1)
	e.reserve(device.Name, &owner.Machine.Consumer)
	allocation, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	power := &ops.DevicePowerOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "power-example", Namespace: namespace, Labels: operationLabels(allocation)},
		Spec:       ops.DevicePowerOperationSpec{OperationEnvelope: e.allocator.envelope(allocation, e.allocator.ProviderCreator), Action: ops.PowerOn, MachineGeneration: 1},
	}
	e.create(power)
	// The coordinator records an admission in the operation's status before
	// custody names it.
	power.Status.Admission = &ops.OperationAdmission{Fence: e.custody(device.Name).Spec.Fence + 1}
	if err := e.admin.Status().Update(e.ctx, power); err != nil {
		t.Fatal(err)
	}
	before := e.custody(device.Name)
	for range 2 {
		if released, err := e.allocator.ReleaseMachine(e.ctx, owner.Machine); released || !errors.Is(err, ErrEffectsUnproven) {
			t.Fatalf("release = %v, %v, want %v", released, err, ErrEffectsUnproven)
		}
	}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil || allocation.Status.Phase != fleetv1.AllocationActive {
		t.Fatalf("allocation = %+v, %v; a refused release leaves it Active", allocation.Status, err)
	}
	after := e.custody(device.Name)
	if after.ResourceVersion != before.ResourceVersion || after.Spec.Holder.Type != ops.HolderAllocation || !q.holds(owner.Machine) {
		t.Fatalf("custody = %+v, quota held %v; a refused release changes neither", after.Spec.Holder, q.holds(owner.Machine))
	}
}
