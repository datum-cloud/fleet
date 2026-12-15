package allocation

import (
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// reservedOnly is the request through a reserved-only copy of the
// environment's offering. The request type is unchanged: the allocator reads
// the policy from the offering the request carries.
func (e *env) reservedOnly(n int) Request {
	request := e.request(n)
	offered := e.offering.DeepCopyObject().(*providerv1.MachineOffering)
	offered.Spec.Capacity.ReservedOnly = true
	request.Offering = offered
	// The Machine was created and bound at its first generation.
	request.MachineGeneration = 1
	request.Installations = &[]string{}
	return request
}

// withdrawn reports whether the allocation is gone or deleting.
func (e *env) withdrawn(allocation *fleetv1.MachineAllocation) bool {
	e.t.Helper()
	current := &fleetv1.MachineAllocation{}
	err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), current)
	if err != nil && !apierrors.IsNotFound(err) {
		e.t.Fatal(err)
	}
	return apierrors.IsNotFound(err) || !current.DeletionTimestamp.IsZero()
}

// TestAReservedOnlyOfferingTakesOnlyTheProjectsReservedCapacity offers an
// unreserved server and one reserved for another project. Through a
// reserved-only offering, a project with no reservation gets neither, and
// the other project gets its own reserved server; through the ordinary
// offering the first project still takes the shared server.
func TestAReservedOnlyOfferingTakesOnlyTheProjectsReservedCapacity(t *testing.T) {
	e := startEnv(t)
	shared, dedicated := e.server(1), e.server(2)
	owner, other := e.reservedOnly(1), e.reservedOnly(2)
	e.reserve(dedicated.Name, &other.Machine.Consumer)

	if _, err := e.allocator.Allocate(e.ctx, owner); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("a project with no reservation: %v, want insufficient capacity", err)
	}
	for _, device := range []string{shared.Name, dedicated.Name} {
		if holder := e.custody(device).Spec.Holder; holder.Type != ops.HolderNone {
			t.Fatalf("the refused request changed custody of %s: %+v", device, holder)
		}
	}
	reserved, err := e.allocator.Allocate(e.ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if reserved.Spec.DeviceRef.Name != dedicated.Name || !reserved.Spec.ReservedOnly || reserved.Spec.AllocationOnly {
		t.Fatalf("reserved-only allocation = %+v", reserved.Spec)
	}
	ordinary, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	if ordinary.Spec.DeviceRef.Name != shared.Name || ordinary.Spec.ReservedOnly {
		t.Fatalf("ordinary allocation = %+v", ordinary.Spec)
	}
}

// TestAReservedOnlyAllocationIsWithdrawnWhenItsReservationGoesBeforeTheClaim
// selects a reserved server through a reserved-only offering, then clears
// the reservation, or moves it to another project, before the allocation
// claims custody. Resumed from the allocation alone, as admission resumes an
// existing allocation, it is withdrawn and never holds the server; a fresh
// request finds nothing it may take.
func TestAReservedOnlyAllocationIsWithdrawnWhenItsReservationGoesBeforeTheClaim(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner, other := e.reservedOnly(1), e.reservedOnly(2)
	for _, change := range []struct {
		name string
		to   *fleetv1.TypedReference
	}{{"cleared", nil}, {"moved", &other.Machine.Consumer}} {
		e.reserve(device.Name, &owner.Machine.Consumer)
		pending, err := e.allocator.newAllocation(e.ctx, owner, e.capacity(device.Name), e.device(device.Name), fleetv1.Hardware{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if !pending.Spec.ReservedOnly {
			t.Fatalf("%s: the allocation does not record its reserved-only scope: %+v", change.name, pending.Spec)
		}
		e.create(pending)
		e.reserve(device.Name, change.to)

		resume := Request{Machine: owner.Machine, Authority: owner.Authority}
		if _, err := e.allocator.Allocate(e.ctx, resume); !errors.Is(err, ErrNotAccepted) {
			t.Fatalf("%s: resume = %v, want %v once the allocation is withdrawn", change.name, err, ErrNotAccepted)
		}
		if !e.withdrawn(pending) {
			t.Fatalf("%s: the allocation that never held the server was not withdrawn", change.name)
		}
		if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
			t.Fatalf("%s: custody = %+v, want no holder", change.name, holder)
		}
		if _, err := e.allocator.Allocate(e.ctx, owner); !errors.Is(err, ErrInsufficientCapacity) {
			t.Fatalf("%s: allocate = %v, want insufficient capacity", change.name, err)
		}
	}
}

// TestABoundReservedOnlyAllocationOutlivesItsReservation binds a server
// through a reserved-only offering and then clears the reservation. The
// bound allocation keeps its server and its accepted contract, and its
// release still completes.
func TestABoundReservedOnlyAllocationOutlivesItsReservation(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner := e.reservedOnly(1)
	e.reserve(device.Name, &owner.Machine.Consumer)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	e.reserve(device.Name, nil)

	resumed, err := e.allocator.Allocate(e.ctx, Request{Machine: owner.Machine, Authority: owner.Authority})
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Name != bound.Name || resumed.Status.Phase != fleetv1.AllocationActive || resumed.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("resumed allocation = %+v, %s", resumed.Spec, resumed.Status.Phase)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.AllocationRef == nil || holder.AllocationRef.Name != bound.Name {
		t.Fatalf("custody = %+v, want the bound allocation", holder)
	}
	e.release(resumed, owner.Machine)
}
