package capacity

import (
	"context"
	"errors"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestASecondDeviceAtAnAttachedSlotIsReportedNotRefused: Delivered stays True
// and is SlotContested while another candidate is recorded at the slot, naming
// it, and returns to Attached when it goes away. Available is unchanged.
func TestASecondDeviceAtAnAttachedSlotIsReportedNotRefused(t *testing.T) {
	ctx := context.Background()
	claim, capacity := slot()
	capacity.Spec.DeviceRef = &metal.LocalReference{Name: "server-1"}
	first := recorded("server-1", claim.Name, "Example 1U", 1)
	c := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithObjects(claim, capacity, first).WithStatusSubresource(capacity).Build()
	projector := &Projector{Reader: c, Writer: c, Namespace: "default", Cleaning: Fixed(map[string]string{"tenant-reuse": "digest"})}
	delivered := func() (*metav1.Condition, *metav1.Condition) {
		t.Helper()
		if err := projector.ProjectAll(ctx); err != nil {
			t.Fatal(err)
		}
		stored := &metal.MachineCapacity{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(capacity), stored); err != nil {
			t.Fatal(err)
		}
		return apiMeta.FindStatusCondition(stored.Status.Conditions, metal.ConditionDelivered), apiMeta.FindStatusCondition(stored.Status.Conditions, custody.ConditionAvailable)
	}
	condition, availableAlone := delivered()
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != metal.ReasonAttached {
		t.Fatalf("alone: Delivered = %+v; want True Attached", condition)
	}
	second := recorded("server-2", claim.Name, "Example 1U", 2)
	if err := c.Create(ctx, second); err != nil {
		t.Fatal(err)
	}
	condition, availableContested := delivered()
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != metal.ReasonSlotContested || !strings.Contains(condition.Message, "server-2") {
		t.Fatalf("contested: Delivered = %+v; want True SlotContested naming server-2", condition)
	}
	if availableAlone == nil || availableContested == nil || availableAlone.Status != availableContested.Status || availableAlone.Reason != availableContested.Reason {
		t.Fatalf("Available changed with a second device: %+v -> %+v", availableAlone, availableContested)
	}
	if err := c.Delete(ctx, second); err != nil {
		t.Fatal(err)
	}
	if condition, _ = delivered(); condition == nil || condition.Reason != metal.ReasonAttached {
		t.Fatalf("removed: Delivered = %+v; want Attached", condition)
	}
}

// TestContestedMessageIsBoundedAndSorted names the first few others and counts
// the rest, and ignores Devices that are not candidates.
func TestContestedMessageIsBoundedAndSorted(t *testing.T) {
	claim, capacity := slot()
	capacity.Spec.DeviceRef = &metal.LocalReference{Name: "server-1"}
	retired := recorded("server-0", claim.Name, "Example 1U", 9)
	retired.Spec.Lifecycle = inventory.DeviceRetired
	objects := []client.Object{claim, recorded("server-1", claim.Name, "Example 1U", 1), retired}
	for n := 5; n >= 2; n-- {
		objects = append(objects, recorded("server-"+string(rune('0'+n)), claim.Name, "Example 1U", n))
	}
	c := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithObjects(objects...).Build()
	got, err := (&Projector{Reader: c}).Delivery(context.Background(), capacity)
	want := "Devices server-2, server-3, server-4 and 1 more are also recorded at the slot."
	if err != nil || got.Reason != metal.ReasonSlotContested || !strings.Contains(got.Message, "server-2, server-3, server-4 and 1 more") {
		t.Fatalf("Delivered = %+v, %v; want a message like %q", got, err, want)
	}
}

// TestAnUnreadableInventoryNeverReadsAttached: with the Devices unreadable an
// attached capacity is Unknown, with the read error returned.
func TestAnUnreadableInventoryNeverReadsAttached(t *testing.T) {
	claim, capacity := slot()
	capacity.Spec.DeviceRef = &metal.LocalReference{Name: "server-1"}
	failure := errors.New("the API server is unavailable")
	c := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithObjects(claim).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return failure },
	}).Build()
	got, err := (&Projector{Reader: c}).Delivery(context.Background(), capacity)
	if !errors.Is(err, failure) || got.Status != metav1.ConditionUnknown || got.Reason != metal.ReasonInventoryUnreadable {
		t.Fatalf("Delivered = %+v, %v; want Unknown InventoryUnreadable", got, err)
	}
}
