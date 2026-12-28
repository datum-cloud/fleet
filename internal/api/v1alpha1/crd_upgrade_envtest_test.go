package v1alpha1

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

var allocationKind = schema.GroupVersionKind{Group: "metal.datumapis.com", Version: "v1alpha1", Kind: "MachineAllocation"}

// preAdoptedControlAllocation is an adopted allocation in the shape stored
// before customers controlled adopted servers: its adoption, drives and boot
// interface are pinned, and it records no machine generation, no target disks
// and no HTTPS install target.
func preAdoptedControlAllocation(name string) *unstructured.Unstructured {
	digest := "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	ref := func(n string) map[string]any {
		return map[string]any{"name": n, "generation": int64(1), "digest": digest}
	}
	hardware := map[string]any{"cpu": map[string]any{"architecture": "amd64", "cores": int64(24)}, "memory": map[string]any{"capacity": "128Gi"}}
	object := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"consumerRef":        map[string]any{"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "project-a"},
		"machineRef":         map[string]any{"namespace": "default", "name": "node7"},
		"machineCapacityRef": map[string]any{"namespace": "default", "name": "capacity-node7"},
		"deviceRef":          map[string]any{"name": "node7"},
		"accepted": map[string]any{"machineClassRef": ref("class"), "machineOfferingRef": ref("offering"), "machineProfileRef": ref("profile"),
			"cpu": map[string]any{"architecture": "amd64", "cores": int64(24)}, "memory": map[string]any{"capacity": "128Gi"}},
		"hardware":  hardware,
		"authority": map[string]any{"principal": "fixture", "decision": "fixture-1"},
		"cleaningPolicy": map[string]any{"name": "policy", "generation": int64(1), "digest": digest, "spec": map[string]any{
			"assurance": "Clear",
			"rules": []any{map[string]any{"name": "nvme-ssd", "match": map[string]any{"protocol": "NVMe", "mediaType": "SSD"},
				"methods": []any{"BlockErase"}, "verify": map[string]any{"mode": "Full"}, "timePerTiB": "1h"}},
		}},
		"drives": []any{map[string]any{"name": "disk-0", "serialNumber": "EXAMPLE-SN-0001", "model": "EXAMPLE", "firmware": "EX1",
			"protocol": "NVMe", "mediaType": "SSD", "capacityBytes": int64(1 << 31), "rule": "nvme-ssd"}},
		"bootInterface": "primary",
		"adoption":      map[string]any{"hardware": hardware},
	}}}
	object.SetGroupVersionKind(allocationKind)
	object.SetName(name)
	object.SetNamespace("default")
	object.SetFinalizers([]string{"metal.datumapis.com/example-release"})
	return object
}

// TestAnAdoptedAllocationStoredBeforeCustomerControlStillUpdates stores an
// allocation under the previous CRD, upgrades the CRD, and then changes the
// stored object the way its release controller does: metadata, status, the
// finalizer and delete. No spec rule the upgrade adds may refuse these, since
// the object cannot satisfy rules about fields it never had.
func TestAnAdoptedAllocationStoredBeforeCustomerControlStillUpdates(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctx := context.Background()
	environment := &envtest.Environment{}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	admin, err := client.New(config, client.Options{})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := envtest.InstallCRDs(config, envtest.CRDInstallOptions{Paths: []string{filepath.Join("testdata", "machineallocations-before-adopted-control.yaml")}, ErrorIfPathMissing: true}); err != nil {
		t.Fatal(err)
	}
	stored := preAdoptedControlAllocation("allocation-example")
	if err := admin.Create(ctx, stored); err != nil {
		t.Fatalf("the previous CRD must store the allocation: %v", err)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(stored.Object, "spec", "machineGeneration"); found {
		t.Fatal("the stored allocation must have no machineGeneration")
	}

	if _, err := envtest.InstallCRDs(config, envtest.CRDInstallOptions{Paths: []string{filepath.Join("..", "..", "..", "config", "base", "crd")}, ErrorIfPathMissing: true}); err != nil {
		t.Fatal(err)
	}
	// Wait for the API server to serve the new schema, which refuses a
	// generation below one where the previous schema pruned it.
	probe := preAdoptedControlAllocation("allocation-probe")
	probe.SetFinalizers(nil)
	_ = unstructured.SetNestedField(probe.Object, int64(0), "spec", "machineGeneration")
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		err := admin.Create(ctx, probe, client.DryRunAll)
		return apierrors.IsInvalid(err), nil
	}); err != nil {
		t.Fatalf("the upgraded CRD never reached the API server: %v", err)
	}

	key := client.ObjectKeyFromObject(stored)
	get := func() *unstructured.Unstructured {
		t.Helper()
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(allocationKind)
		if err := admin.Get(ctx, key, object); err != nil {
			t.Fatal(err)
		}
		return object
	}

	if err := admin.Patch(ctx, get(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"example.com/note":"kept"}}}`))); err != nil {
		t.Fatalf("a metadata patch: %v", err)
	}
	status := get()
	if err := unstructured.SetNestedField(status.Object, "Releasing", "status", "phase"); err != nil {
		t.Fatal(err)
	}
	if err := admin.Status().Update(ctx, status); err != nil {
		t.Fatalf("a status update: %v", err)
	}
	if err := admin.Status().Patch(ctx, get(), client.RawPatch(types.MergePatchType, []byte(`{"status":{"wipe":{"name":"wipe-1","step":1}}}`))); err != nil {
		t.Fatalf("a status patch: %v", err)
	}
	// The Installations seen after the bind are recorded on the stored
	// allocation once, and never rewritten.
	if err := admin.Status().Patch(ctx, get(), client.RawPatch(types.MergePatchType, []byte(`{"status":{"installationsSeenAfterBind":["install-1"]}}`))); err != nil {
		t.Fatalf("recording the Installations seen after the bind: %v", err)
	}
	if err := admin.Status().Patch(ctx, get(), client.RawPatch(types.MergePatchType, []byte(`{"status":{"installationsSeenAfterBind":[]}}`))); !apierrors.IsInvalid(err) {
		t.Fatalf("rewriting the Installations seen after the bind = %v, want invalid", err)
	}
	if err := admin.Status().Patch(ctx, get(), client.RawPatch(types.MergePatchType, []byte(`{"status":{"installationsSeenAfterBind":null}}`))); !apierrors.IsInvalid(err) {
		t.Fatalf("removing the Installations seen after the bind = %v, want invalid", err)
	}
	if err := admin.Delete(ctx, get()); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if get().GetDeletionTimestamp() == nil {
		t.Fatal("the finalizer must hold the allocation")
	}
	if err := admin.Patch(ctx, get(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
		t.Fatalf("finalizer removal: %v", err)
	}
	if err := admin.Get(ctx, key, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineAllocation"}}); !apierrors.IsNotFound(err) {
		t.Fatalf("the delete must complete, got %v", err)
	}

	// The new rules still bind new allocations.
	created := preAdoptedControlAllocation("allocation-new")
	created.SetFinalizers(nil)
	_ = unstructured.SetNestedField(created.Object, int64(0), "spec", "machineGeneration")
	if err := admin.Create(ctx, created); !apierrors.IsInvalid(err) {
		t.Fatalf("a new allocation with an invalid generation: %v", err)
	}
}
