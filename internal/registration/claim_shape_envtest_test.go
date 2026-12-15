package registration

import (
	"context"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestClaimStoredWithoutAModel stores a DeviceClaim written before claims
// named a DeviceType, then installs the schema and webhook that require one.
// The schema refuses a spec edit until the claim is re-imported with a model,
// but the model check admits a write that keeps none, so staff can still
// delete the claim and remove its finalizers.
func TestClaimStoredWithoutAModel(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	key := client.ObjectKey{Name: "deviceclaims.fleet.datumapis.com"}
	if err := api.admin.Get(ctx, key, crd); err != nil {
		t.Fatal(err)
	}
	original := crd.DeepCopy()
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	spec := versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)["properties"].(map[string]any)["spec"].(map[string]any)
	required := []any{}
	for _, field := range spec["required"].([]any) {
		if field != "deviceTypeRef" {
			required = append(required, field)
		}
	}
	spec["required"] = required
	if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
		t.Fatal(err)
	}
	if err := api.admin.Update(ctx, crd); err != nil {
		t.Fatal(err)
	}
	legacy := func(name string) *unstructured.Unstructured {
		claim := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": inventory.GroupVersion.String(), "kind": "DeviceClaim",
			"metadata": map[string]any{"name": name, "namespace": "default", "finalizers": []any{"example.com/hold"}},
			"spec":     map[string]any{"lifecycle": string(inventory.ClaimInstallation), "placement": map[string]any{"scope": "Facility", "facilityRef": map[string]any{"name": "facility-example"}}},
		}}
		return claim
	}
	api.eventually("a claim without a model is stored", func() bool {
		return api.admin.Create(ctx, legacy("slot-legacy")) == nil
	})

	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(crd.GroupVersionKind())
	if err := api.admin.Get(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	current.Object["spec"] = original.Object["spec"]
	if err := api.admin.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	api.eventually("the schema requires a model again", func() bool {
		return apierrors.IsInvalid(api.admin.Create(ctx, legacy("slot-probe"), client.DryRunAll))
	})
	api.model("test", "default")
	api.installWebhook()
	operator := api.actor("operator", "system:masters")

	stored := legacy("slot-legacy")
	if err := operator.Get(ctx, client.ObjectKeyFromObject(stored), stored); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(stored.Object, "Rack 9", "spec", "displayName"); err != nil {
		t.Fatal(err)
	}
	if err := operator.Update(ctx, stored); !apierrors.IsInvalid(err) {
		t.Fatalf("a spec edit to a claim stored without a model: %v", err)
	}
	if err := operator.Delete(ctx, stored); err != nil {
		t.Fatalf("delete a claim stored without a model: %v", err)
	}
	if err := operator.Get(ctx, client.ObjectKeyFromObject(stored), stored); err != nil {
		t.Fatal(err)
	}
	if err := operator.Patch(ctx, stored, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
		t.Fatalf("release a claim stored without a model: %v", err)
	}
	api.eventually("the claim is gone", func() bool {
		return apierrors.IsNotFound(operator.Get(ctx, client.ObjectKeyFromObject(stored), stored))
	})
}
