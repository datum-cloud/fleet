package allocation

import (
	"context"
	"errors"
	"testing"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestCapacityWithoutASlotIsNeverACandidate strips the DeviceClaimRef from
// enabled capacity that still names a free, identified Device, as capacity
// stored before the slot model decodes, and checks it is neither evaluated
// nor allocated.
func TestCapacityWithoutASlotIsNeverACandidate(t *testing.T) {
	ctx := context.Background()
	provider, request := candidates(t)
	var capacities fleetv1.MachineCapacityList
	if err := provider.List(ctx, &capacities, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	for index := range capacities.Items {
		capacities.Items[index].Spec.DeviceClaimRef = fleetv1.LocalReference{}
		if err := provider.Update(ctx, &capacities.Items[index]); err != nil {
			t.Fatal(err)
		}
	}
	offers := &offersExcept{}
	allocator := &Allocator{Provider: provider, Namespace: namespace, Capacity: offers}
	selected, _, _, err := allocator.candidate(ctx, request, map[string]bool{})
	if !errors.Is(err, ErrInsufficientCapacity) || selected != nil {
		t.Fatalf("selected %v, %v; want no capacity", selected, err)
	}
	if len(offers.evaluated) != 0 {
		t.Fatalf("evaluated %v; capacity without a slot is never supply", offers.evaluated)
	}
}
