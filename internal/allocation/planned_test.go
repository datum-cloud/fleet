package allocation

import (
	"context"
	"errors"
	"testing"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// noEmptyGets fails any read of an object with an empty name, which is what
// reading a planned capacity's absent Device would issue.
type noEmptyGets struct {
	client.Client
	t *testing.T
}

func (c noEmptyGets) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if key.Name == "" {
		c.t.Errorf("read a %T with an empty name", object)
		return errors.New("empty name")
	}
	return c.Client.Get(ctx, key, object, opts...)
}

// planned is capacity with no Device attached. The CRD keeps it Disabled;
// it is Enabled here, as a write that bypassed the CRD would leave it, to
// show the allocator does not rely on the policy alone.
func planned(name string) *fleetv1.MachineCapacity {
	return &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"pool": "example"}},
		Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: name}, ExpectedMachineProfileRef: &fleetv1.LocalReference{Name: "profile-example"},
			LocationRef: &fleetv1.LocalReference{Name: locationName}, AllocationPolicy: "Enabled", CleaningPolicyRef: fleetv1.LocalReference{Name: "example-cleaning"}, ReclaimPolicy: "Retain"}}
}

// TestPlannedCapacityIsNeverACandidate: capacity with no Device is skipped
// before any read or evaluation, even when it sorts first and is reserved
// for the Machine's consumer, and alone it is no supply at all.
func TestPlannedCapacityIsNeverACandidate(t *testing.T) {
	provider, request := candidates(t, "server-a", "server-b", "server-c")
	reserved := planned("capacity-0")
	reserved.Spec.ReservedFor = &request.Machine.Consumer
	if err := provider.Create(context.Background(), reserved); err != nil {
		t.Fatal(err)
	}
	offers := &offersExcept{}
	allocator := &Allocator{Provider: noEmptyGets{Client: provider, t: t}, Namespace: namespace, Capacity: offers}
	selected, _, _, err := allocator.candidate(context.Background(), request, map[string]bool{})
	if !errors.Is(err, ErrInsufficientCapacity) || selected != nil {
		t.Fatalf("selected %v, %v; want no capacity", selected, err)
	}
	for _, name := range offers.evaluated {
		if name == reserved.Name {
			t.Fatal("planned capacity was evaluated as supply")
		}
	}
}

// TestPlannedCapacityIsNeverUsable: an allocation that names planned
// capacity is withdrawn before any claim, without reading a Device.
func TestPlannedCapacityIsNeverUsable(t *testing.T) {
	provider, _ := candidates(t)
	capacity := planned("capacity-0")
	if err := provider.Create(context.Background(), capacity); err != nil {
		t.Fatal(err)
	}
	allocation := &fleetv1.MachineAllocation{Spec: fleetv1.MachineAllocationSpec{MachineCapacityRef: fleetv1.NamespacedReference{Namespace: namespace, Name: capacity.Name}, DeviceRef: fleetv1.AllocatedDeviceReference{Name: "server-a"}}}
	allocator := &Allocator{Provider: noEmptyGets{Client: provider, t: t}, Namespace: namespace}
	if usable, err := allocator.capacityUsable(context.Background(), allocation); err != nil || usable {
		t.Fatalf("usable = %v, %v; planned capacity is never usable", usable, err)
	}
}
