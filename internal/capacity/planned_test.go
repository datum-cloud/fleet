package capacity

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestPlannedCapacityIsNeverAvailable: capacity with no Device attached is
// projected not Prepared, not Healthy and not Available, is never offered,
// and no Device is read for it. A Device recorded under the slot's name
// changes nothing: only an attached Device is read.
func TestPlannedCapacityIsNeverAvailable(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "slot-a01", Namespace: "default"}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "slot-a01"},
		ExpectedMachineProfileRef: &metal.LocalReference{Name: "gpu"}, AllocationPolicy: "Enabled", CleaningPolicyRef: metal.LocalReference{Name: "tenant-reuse"}, ReclaimPolicy: "Retain"}}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "slot-a01", Namespace: "default", UID: "device-one"}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "slot-a01"}, Identity: inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(capacity, device).WithStatusSubresource(capacity).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if _, ok := object.(*inventory.Device); ok {
				t.Errorf("read Device %q for planned capacity", key.Name)
			}
			return c.Get(ctx, key, object, opts...)
		},
	}).Build()
	projector := &Projector{Reader: reader, Writer: reader, Namespace: "default", Cleaning: Fixed(map[string]string{"tenant-reuse": "digest"})}
	projection, err := projector.Evaluate(context.Background(), capacity)
	if err != nil {
		t.Fatal(err)
	}
	if prepared := apiMeta.FindStatusCondition(projection.Conditions, custody.ConditionPrepared); prepared == nil || prepared.Status != metav1.ConditionFalse || prepared.Reason != custody.ReasonNoDevice {
		t.Fatalf("Prepared = %+v; want False NoDevice", prepared)
	}
	for _, kind := range []string{custody.ConditionHealthy, custody.ConditionAvailable} {
		if condition := apiMeta.FindStatusCondition(projection.Conditions, kind); condition == nil || condition.Status != metav1.ConditionFalse {
			t.Fatalf("%s = %+v; want False", kind, condition)
		}
	}
	if offered, _, err := projector.Offer(context.Background(), capacity); err != nil || offered {
		t.Fatalf("offered = %v, %v; planned capacity is never supply", offered, err)
	}
	if err := projector.ProjectAll(context.Background()); err != nil {
		t.Fatalf("a pass over planned capacity failed: %v", err)
	}
	stored := &metal.MachineCapacity{}
	if err := reader.Get(context.Background(), client.ObjectKeyFromObject(capacity), stored); err != nil {
		t.Fatal(err)
	}
	if available := apiMeta.FindStatusCondition(stored.Status.Conditions, custody.ConditionAvailable); available == nil || available.Status != metav1.ConditionFalse {
		t.Fatalf("stored Available = %+v; want False", available)
	}
}

// TestCapacityWithoutASlotIsNeverOffered: capacity stored before the slot
// model has no DeviceClaimRef but may still name an enabled, healthy Device.
// It is projected unavailable and never offered, and no Device is read.
func TestCapacityWithoutASlotIsNeverOffered(t *testing.T) {
	ctx := context.Background()
	claim, capacity := slot()
	capacity.Spec.DeviceClaimRef = metal.LocalReference{}
	capacity.Spec.DeviceRef = &metal.LocalReference{Name: "server-1"}
	capacity.Spec.AllocationPolicy = "Enabled"
	c := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithObjects(claim, capacity, recorded("server-1", claim.Name, "Example 1U", 1)).WithStatusSubresource(capacity).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if _, ok := object.(*inventory.Device); ok {
				t.Errorf("read Device %q for capacity without a slot", key.Name)
			}
			return c.Get(ctx, key, object, opts...)
		},
	}).Build()
	projector := &Projector{Reader: c, Writer: c, Namespace: "default", Cleaning: Fixed(map[string]string{"tenant-reuse": "digest"})}
	if offered, _, err := projector.Offer(ctx, capacity); err != nil || offered {
		t.Fatalf("offered = %v, %v; capacity without a slot is never supply", offered, err)
	}
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	stored := &metal.MachineCapacity{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(capacity), stored); err != nil {
		t.Fatal(err)
	}
	if delivered := apiMeta.FindStatusCondition(stored.Status.Conditions, metal.ConditionDelivered); delivered == nil || delivered.Status != metav1.ConditionUnknown || delivered.Reason != metal.ReasonSlotMissing {
		t.Fatalf("Delivered = %+v; want Unknown SlotMissing", delivered)
	}
	if available := apiMeta.FindStatusCondition(stored.Status.Conditions, custody.ConditionAvailable); available == nil || available.Status != metav1.ConditionFalse {
		t.Fatalf("Available = %+v; want False", available)
	}
	if got := testutil.ToFloat64(capacitiesWithoutSlot); got != 1 {
		t.Fatalf("fleet_machinecapacity_without_slot = %v; want 1", got)
	}
}

// TestTheSlotWithoutCapacityGaugeFollowsEachPass: the gauge counts capacity
// without a slot, and is lowered when it is deleted.
func TestTheSlotWithoutCapacityGaugeFollowsEachPass(t *testing.T) {
	ctx := context.Background()
	_, capacity := slot()
	old := capacity.DeepCopyObject().(*metal.MachineCapacity)
	old.Name, old.Spec.DeviceClaimRef = "old", metal.LocalReference{}
	c := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithObjects(capacity, old).WithStatusSubresource(capacity).Build()
	projector := &Projector{Reader: c, Writer: c, Namespace: "default"}
	_ = projector.ProjectAll(ctx)
	if got := testutil.ToFloat64(capacitiesWithoutSlot); got != 1 {
		t.Fatalf("gauge = %v; want 1", got)
	}
	if err := c.Delete(ctx, old); err != nil {
		t.Fatal(err)
	}
	_ = projector.ProjectAll(ctx)
	if got := testutil.ToFloat64(capacitiesWithoutSlot); got != 0 {
		t.Fatalf("gauge = %v; want 0", got)
	}
}
