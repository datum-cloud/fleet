package allocation

import (
	"context"
	"errors"
	"testing"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	offers "go.datum.net/fleet/internal/offering"
	"go.datum.net/fleet/internal/tenancy"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestAReservationCountsWhereverTheAllocatorServesIt pairs what a project
// sees with what the allocator does for it, so the two cannot drift. A
// reservation counts on every capacity the allocator binds or lets a Machine
// wait for, with one difference: capacity registered with its Device and
// Disabled does not count, though an already accepted Machine may wait for it
// when its inspected hardware matches.
func TestAReservationCountsWhereverTheAllocatorServesIt(t *testing.T) {
	ctx := context.Background()
	consumer := tenancy.Project("consumer-example")
	for name, test := range map[string]struct {
		edit         func(*fleetv1.MachineCapacity)
		binds, waits bool
		counts       bool
	}{
		"enabled": {func(*fleetv1.MachineCapacity) {}, true, false, true},
		"the one difference: registered, matching and disabled": {func(c *fleetv1.MachineCapacity) { c.Spec.AllocationPolicy = "Disabled" }, false, true, false},
		"adopted": {func(c *fleetv1.MachineCapacity) {
			c.Spec.AllocationPolicy = "Disabled"
			c.Spec.Adoption = &fleetv1.MachineAdoption{Hardware: fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64", Cores: 2}, Memory: fleetv1.HardwareMemory{Capacity: "2Gi"}}}
		}, true, false, true},
		"planned": {func(c *fleetv1.MachineCapacity) {
			c.Spec.AllocationPolicy, c.Spec.DeviceRef, c.Spec.ExpectedMachineProfileRef = "Disabled", nil, &fleetv1.LocalReference{Name: "profile-example"}
		}, false, true, true},
		"planned, then attached": {func(c *fleetv1.MachineCapacity) {
			c.Spec.AllocationPolicy, c.Spec.ExpectedMachineProfileRef = "Disabled", &fleetv1.LocalReference{Name: "profile-example"}
		}, false, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			provider, request := candidates(t, "server-b", "server-c")
			request.Machine = machine(1)
			request.Machine.Consumer = consumer
			request.MachineGeneration, request.Installations = 1, &[]string{}
			request.Offering.Spec.Capacity.ReservedOnly = true
			capacity := &fleetv1.MachineCapacity{}
			if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "capacity-a"}, capacity); err != nil {
				t.Fatal(err)
			}
			capacity.Spec.ReservedFor = &consumer
			test.edit(capacity)
			if err := provider.Update(ctx, capacity); err != nil {
				t.Fatal(err)
			}
			allocator := &Allocator{Provider: provider, Namespace: namespace, Capacity: offersAll{}}
			waits, err := allocator.AwaitingDelivery(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			selected, _, _, err := allocator.candidate(ctx, request, map[string]bool{})
			if err != nil && !errors.Is(err, ErrInsufficientCapacity) {
				t.Fatal(err)
			}
			adopted, _, _, skipped, err := allocator.adoptedCandidate(ctx, request, map[string]bool{})
			if err != nil {
				t.Fatal(err)
			}
			binds := selected != nil || adopted != nil
			if binds != test.binds || waits != test.waits {
				t.Fatalf("binds = %v, waits = %v (%v); want %v, %v", binds, waits, skipped, test.binds, test.waits)
			}
			if got := offers.GrantsReservation(capacity); got != test.counts {
				t.Fatalf("the reservation counts = %v, want %v", got, test.counts)
			}
		})
	}
}
