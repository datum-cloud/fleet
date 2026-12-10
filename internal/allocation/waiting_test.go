package allocation

import (
	"context"
	"errors"
	"testing"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/tenancy"
)

// TestAwaitingDeliveryNeedsTheProjectsReservationNotYetOnSale: a Machine
// waits for delivery only when its own consumer holds a reservation in the
// offering's pool and Location, for the profile it asked for, on capacity
// that has no Device or is not Enabled. The answer never changes what the
// allocator selects.
func TestAwaitingDeliveryNeedsTheProjectsReservationNotYetOnSale(t *testing.T) {
	ctx := context.Background()
	consumer := tenancy.Project("consumer-example")
	for name, test := range map[string]struct {
		edit func(*fleetv1.MachineCapacity)
		want bool
	}{
		"planned and reserved": {func(*fleetv1.MachineCapacity) {}, true},
		"another profile":      {func(c *fleetv1.MachineCapacity) { c.Spec.ExpectedMachineProfileRef.Name = "profile-other" }, false},
		"reserved for another": {func(c *fleetv1.MachineCapacity) {
			other := tenancy.Project("consumer-other")
			c.Spec.ReservedFor = &other
		}, false},
		"reserved for a namespace": {func(c *fleetv1.MachineCapacity) {
			other := tenancy.Namespace("consumer-example")
			c.Spec.ReservedFor = &other
		}, false},
		"unreserved":            {func(c *fleetv1.MachineCapacity) { c.Spec.ReservedFor = nil }, false},
		"another Location":      {func(c *fleetv1.MachineCapacity) { c.Spec.LocationRef = &fleetv1.LocalReference{Name: "elsewhere"} }, false},
		"outside the pool":      {func(c *fleetv1.MachineCapacity) { c.Labels = map[string]string{"pool": "other"} }, false},
		"attached and Disabled": {func(c *fleetv1.MachineCapacity) { c.Spec.DeviceRef = &fleetv1.LocalReference{Name: "server-z"} }, true},
		"attached and Enabled": {func(c *fleetv1.MachineCapacity) {
			c.Spec.DeviceRef, c.Spec.AllocationPolicy = &fleetv1.LocalReference{Name: "server-z"}, "Enabled"
		}, false},
		"attached, inspected match": {func(c *fleetv1.MachineCapacity) {
			c.Spec.DeviceRef, c.Spec.ExpectedMachineProfileRef, c.Spec.AllocationPolicy = &fleetv1.LocalReference{Name: "server-z"}, nil, "Disabled"
		}, true},
		"planned, no expected model": {func(c *fleetv1.MachineCapacity) { c.Spec.ExpectedMachineProfileRef = nil }, false},
	} {
		t.Run(name, func(t *testing.T) {
			// Every free candidate is taken, so the allocator finds nothing.
			provider, request := candidates(t, "server-a", "server-b", "server-c")
			request.Machine = machine(1)
			request.Machine.Consumer = consumer
			capacity := planned("capacity-0")
			capacity.Spec.AllocationPolicy = "Disabled"
			capacity.Spec.ReservedFor = &consumer
			test.edit(capacity)
			if err := provider.Create(ctx, capacity); err != nil {
				t.Fatal(err)
			}
			allocator := &Allocator{Provider: noEmptyGets{Client: provider, t: t}, Namespace: namespace, Capacity: offersAll{}}
			if selected, _, _, err := allocator.candidate(ctx, request, map[string]bool{}); !errors.Is(err, ErrInsufficientCapacity) || selected != nil {
				t.Fatalf("selected %v, %v; want no capacity", selected, err)
			}
			if got, err := allocator.AwaitingDelivery(ctx, request); err != nil || got != test.want {
				t.Fatalf("awaiting delivery = %v, %v; want %v", got, err, test.want)
			}
		})
	}
}
