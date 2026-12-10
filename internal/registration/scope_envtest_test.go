package registration

import (
	"context"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// syntheticCapacity is a capacity as a GitOps controller applies it with
// server-side apply, under a name of its own choosing.
func syntheticCapacity(policy, cleaning string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metal.datumapis.com/v1alpha1",
		"kind":       "MachineCapacity",
		"metadata": map[string]any{
			"name":      "synthetic-01",
			"namespace": "synthetic-provider",
			"labels":    map[string]any{"fleet.datumapis.com/capacity-pool": "synthetic"},
		},
		"spec": map[string]any{
			"deviceClaimRef":    map[string]any{"name": "synthetic-slot-01"},
			"deviceRef":         map[string]any{"name": "synthetic-device-01"},
			"allocationPolicy":  policy,
			"cleaningPolicyRef": map[string]any{"name": cleaning},
			"reclaimPolicy":     "Retain",
		},
	}}
}

// TestWebhookGovernsEveryCapacity runs the packaged webhook configuration
// against a real API server. Every capacity write is routed, whatever the
// capacity's name: one not named from its DeviceClaim is refused, the
// registration annotations cannot be added, changed or removed, and with the
// backend gone every capacity write fails closed while Device writes do not.
func TestWebhookGovernsEveryCapacity(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	if err := api.admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "synthetic-provider"}}); err != nil {
		t.Fatal(err)
	}
	device := api.device("scoped", "default", "scoped-serial", "77777777-7777-7777-7777-777777777771")
	// Capacity that existed under another name before the webhook routed
	// every capacity.
	leftover := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "leftover", Namespace: "default"}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "slot-leftover"}, DeviceRef: &metal.LocalReference{Name: "leftover-device"}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
	if err := api.admin.Create(ctx, leftover); err != nil {
		t.Fatal(err)
	}
	webhook := api.installWebhook()
	operator := api.actor("operator", "system:masters")

	t.Run("capacity not named from its DeviceClaim is refused", func(t *testing.T) {
		handMade := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "hand-made", Namespace: "default"}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: device.Spec.ClaimRef.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
		requireDenied(t, operator.Create(ctx, handMade), "derived from its DeviceClaim")
		owner := []client.ApplyOption{client.FieldOwner("synthetic-gitops"), client.ForceOwnership}
		// Capacity outside the inventory namespace is refused too.
		requireDenied(t, api.actor("gitops", "system:masters").Apply(ctx, client.ApplyConfigurationFromUnstructured(syntheticCapacity("Enabled", "synthetic-tenant-reuse-v1")), owner...), "requires the default inventory namespace")
		edited := &metal.MachineCapacity{}
		if err := api.admin.Get(ctx, client.ObjectKeyFromObject(leftover), edited); err != nil {
			t.Fatal(err)
		}
		edited.Labels = map[string]string{"edited": "true"}
		requireDenied(t, operator.Update(ctx, edited), "derived from its DeviceClaim")
	})
	t.Run("a misnamed leftover is removed under the delete rules", func(t *testing.T) {
		if err := operator.Delete(ctx, leftover); err != nil {
			t.Fatalf("a Disabled leftover whose Device is gone: %v", err)
		}
	})
	// The leftover named a Device that is gone, so until it was removed no
	// registration could establish non-conflict.
	registered := api.registration(device)
	if err := operator.Create(ctx, registered); err != nil {
		t.Fatalf("eligible registration denied: %v", err)
	}
	current := func() *metal.MachineCapacity {
		t.Helper()
		capacity := &metal.MachineCapacity{}
		if err := api.admin.Get(ctx, client.ObjectKeyFromObject(registered), capacity); err != nil {
			t.Fatal(err)
		}
		return capacity
	}

	t.Run("registered capacity cannot be updated or deleted outside the rules", func(t *testing.T) {
		capacity := current()
		capacity.Labels = map[string]string{"edited": "true"}
		requireDenied(t, operator.Update(ctx, capacity), "registration annotations cannot be added")
		requireDenied(t, operator.Delete(ctx, current()), "removed only after its Device is deleted or Retired")
		requireDenied(t, api.admin.Delete(ctx, current()), "project context is required")
	})
	t.Run("the registration annotations cannot be removed or changed", func(t *testing.T) {
		stripped := current()
		stripped.Annotations = nil
		requireDenied(t, operator.Update(ctx, stripped), "registration annotations cannot be added")
		partial := current()
		delete(partial.Annotations, DeviceUIDAnnotation)
		requireDenied(t, operator.Update(ctx, partial), "registration annotations cannot be added")
		changed := current()
		changed.Annotations[DeviceUIDAnnotation] = "another-device"
		requireDenied(t, operator.Update(ctx, changed), "registration annotations cannot be added")
		patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"annotations":{"`+DeviceUIDAnnotation+`":null,"`+DeviceVersionAnnotation+`":null,"`+OperationAnnotation+`":null}}}`))
		requireDenied(t, operator.Patch(ctx, current(), patch), "registration annotations cannot be added")
		if annotations := current().Annotations; annotations[DeviceUIDAnnotation] != string(device.UID) || len(annotations) != 3 {
			t.Fatalf("annotations changed: %v", annotations)
		}
	})
	t.Run("a create under the derived name without the annotations is refused", func(t *testing.T) {
		squatter := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: CapacityName("slot-squatted"), Namespace: "default"}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "slot-squatted"}, DeviceRef: &metal.LocalReference{Name: "squatted"}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
		requireDenied(t, operator.Create(ctx, squatter), "exact Device UID/resourceVersion")
	})

	// From here on the backend is unreachable.
	webhook.Close()

	t.Run("every capacity write fails closed without the backend", func(t *testing.T) {
		capacity := current()
		capacity.Labels = map[string]string{"edited": "true"}
		if err := operator.Update(ctx, capacity); err == nil {
			t.Fatal("capacity updated without the webhook")
		}
		capacity = current()
		capacity.Status.Conditions = []metav1.Condition{{Type: "Available", Status: metav1.ConditionTrue, Reason: "Edited", LastTransitionTime: metav1.Now()}}
		if err := api.admin.Status().Update(ctx, capacity); err == nil {
			t.Fatal("a status write was admitted without the webhook")
		}
		if err := api.admin.Delete(ctx, current()); err == nil {
			t.Fatal("capacity deleted without the webhook")
		}
		if err := api.admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(syntheticCapacity("Enabled", "synthetic-tenant-reuse-v1")), client.FieldOwner("synthetic-gitops"), client.ForceOwnership); err == nil || apierrors.IsConflict(err) {
			t.Fatalf("a synthetic create without the webhook: %v", err)
		}
		if after := current(); len(after.Status.Conditions) != 0 || after.Labels["edited"] != "" {
			t.Fatalf("capacity changed during the outage: %+v", after)
		}
	})
	t.Run("Device writes do not pass through the webhook", func(t *testing.T) {
		live := &inventory.Device{}
		if err := api.admin.Get(ctx, client.ObjectKeyFromObject(device), live); err != nil {
			t.Fatal(err)
		}
		live.Labels = map[string]string{"edited": "true"}
		if err := api.admin.Update(ctx, live); err != nil {
			t.Fatalf("Device update during the outage: %v", err)
		}
	})
}
