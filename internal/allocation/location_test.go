package allocation

import (
	"context"
	"errors"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// locate sets or clears the Location of the capacities in a fake provider.
func locate(t *testing.T, provider client.Client, locations map[string]*fleetv1.LocalReference) {
	t.Helper()
	for name, location := range locations {
		capacity := &fleetv1.MachineCapacity{}
		if err := provider.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, capacity); err != nil {
			t.Fatal(err)
		}
		capacity.Spec.LocationRef = location
		if err := provider.Update(context.Background(), capacity); err != nil {
			t.Fatal(err)
		}
	}
}

// A new allocation selects only capacity in the Machine's Location.
// Capacity in another Location, or in none, is never selected, and a
// Machine with no Location matches nothing.
func TestANewAllocationSelectsOnlyCapacityInTheMachinesLocation(t *testing.T) {
	for _, test := range []struct {
		name      string
		locations map[string]*fleetv1.LocalReference
		request   string
		want      string
	}{
		{"the first capacity in the Location", nil, locationName, "capacity-a"},
		{"capacity in another Location is skipped", map[string]*fleetv1.LocalReference{"capacity-a": {Name: "us-east-1"}}, locationName, "capacity-b"},
		{"capacity with no Location is skipped", map[string]*fleetv1.LocalReference{"capacity-a": nil, "capacity-b": nil}, locationName, "capacity-c"},
		{"another Location", map[string]*fleetv1.LocalReference{"capacity-b": {Name: "us-east-1"}}, "us-east-1", "capacity-b"},
		{"no capacity in the Location", nil, "us-east-1", ""},
		{"no capacity names any Location", map[string]*fleetv1.LocalReference{"capacity-a": nil, "capacity-b": nil, "capacity-c": nil}, locationName, ""},
		{"a Machine with no Location", nil, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider, request := candidates(t)
			locate(t, provider, test.locations)
			request.Location = test.request
			allocator := &Allocator{Provider: provider, Namespace: namespace, Capacity: offersAll{}}
			selected, _, _, err := allocator.candidate(context.Background(), request, map[string]bool{})
			if test.want == "" {
				if !errors.Is(err, ErrInsufficientCapacity) {
					t.Fatalf("selected %v, %v; want insufficient capacity", selected, err)
				}
				return
			}
			if err != nil || selected == nil || selected.Name != test.want {
				t.Fatalf("selected %v, %v; want %s", selected, err, test.want)
			}
		})
	}
}

// relocate sets or clears the Location of the Device's capacity.
func (e *env) relocate(device string, location *fleetv1.LocalReference) {
	e.t.Helper()
	capacity := e.capacity(device)
	capacity.Spec.LocationRef = location
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		e.t.Fatal(err)
	}
}

// A bound allocation keeps its server when the capacity's Location changes
// or is cleared: resuming does not select capacity again. A new Machine in
// the old Location then finds nothing.
func TestABoundAllocationKeepsItsServerWhenTheCapacityMoves(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner := e.request(1)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct {
		name string
		to   *fleetv1.LocalReference
	}{{"moved", &fleetv1.LocalReference{Name: "us-east-1"}}, {"cleared", nil}} {
		e.relocate(device.Name, change.to)
		// A resume carries no accepted contract, and the full request the
		// handler sends also resumes without selecting.
		for _, resume := range []Request{{Machine: owner.Machine, Authority: owner.Authority}, owner} {
			resumed, err := e.allocator.Allocate(e.ctx, resume)
			if err != nil {
				t.Fatalf("%s: resume = %v", change.name, err)
			}
			if resumed.Name != bound.Name || resumed.Status.Phase != fleetv1.AllocationActive || resumed.Spec.DeviceRef.Name != device.Name {
				t.Fatalf("%s: resumed allocation = %+v, %s", change.name, resumed.Spec, resumed.Status.Phase)
			}
		}
		if holder := e.custody(device.Name).Spec.Holder; holder.AllocationRef == nil || holder.AllocationRef.Name != bound.Name {
			t.Fatalf("%s: custody = %+v, want the bound allocation", change.name, holder)
		}
	}
	e.release(bound, owner.Machine)

	// Released, the server is free, but no longer in the Location.
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("custody after release = %+v, want no holder", holder)
	}
	if _, err := e.allocator.Allocate(e.ctx, e.request(2)); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("a new Machine in %s: %v, want insufficient capacity", locationName, err)
	}
}
