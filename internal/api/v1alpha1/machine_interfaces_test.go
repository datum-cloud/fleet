package v1alpha1

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

// requestedInterface is one entry of spec.networkInterfaces.
func requestedInterface(name, namespace, network, class string) map[string]any {
	return map[string]any{"name": name, "network": map[string]any{"namespace": namespace, "name": network},
		"ipFamilies": []any{"IPv6"}, "addresses": []any{map[string]any{"classRef": map[string]any{"name": class}}}, "reclaimPolicy": "Delete"}
}

func requestedInterfaces(count int) []any {
	interfaces := make([]any, count)
	for index := range interfaces {
		interfaces[index] = requestedInterface(fmt.Sprintf("slot-%d", index), "default", "network-example", "class-example")
	}
	return interfaces
}

func machineWithInterfaces(interfaces []any) map[string]any {
	return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "Machine", "metadata": map[string]any{"name": "node7", "namespace": "default"},
		"spec": map[string]any{"machineClassRef": map[string]any{"name": "class"}, "machineProfileRef": map[string]any{"name": "profile"}, "locationRef": map[string]any{"name": "ex1"}, "networkInterfaces": interfaces}}
}

// TestMachineInterfacesAreBounded: a Machine asks for at most as many
// interfaces as its allocation records, with names no longer than the API
// objects they name allow.
func TestMachineInterfacesAreBounded(t *testing.T) {
	crds := loadCRDs(t)
	crd := crds["machines.metal.datumapis.com"]
	long := func(n int) string { return strings.Repeat("a", n) }
	for _, test := range []struct {
		name       string
		interfaces []any
		refused    string
	}{
		{"none", []any{}, ""},
		{"16 interfaces", requestedInterfaces(16), ""},
		{"17 interfaces", requestedInterfaces(17), "spec.networkInterfaces"},
		{"the longest names", []any{requestedInterface(long(63), long(63), long(253), long(63))}, ""},
		{"interface name", []any{requestedInterface(long(64), "default", "network", "class")}, "spec.networkInterfaces[0].name"},
		{"network namespace", []any{requestedInterface("primary", long(64), "network", "class")}, "spec.networkInterfaces[0].network.namespace"},
		{"network name", []any{requestedInterface("primary", "default", long(254), "class")}, "spec.networkInterfaces[0].network.name"},
		{"address class", []any{requestedInterface("primary", "default", "network", long(64))}, "spec.networkInterfaces[0].addresses[0].classRef.name"},
	} {
		t.Run(test.name, func(t *testing.T) {
			errs := validateObject(t, crd, machineWithInterfaces(test.interfaces), nil)
			if test.refused == "" {
				if len(errs) != 0 {
					t.Fatalf("refused: %v", errs)
				}
				return
			}
			if len(errs) != 1 || errs[0].Field != test.refused {
				t.Fatalf("errors = %v, want one on %s", errs, test.refused)
			}
		})
	}

	requested := schemaProperty(t, crd, "spec").Properties["networkInterfaces"]
	recorded := schemaProperty(t, crds["machineallocations.metal.datumapis.com"], "status").Properties["network"].Properties["interfaces"]
	limits := func(list extensionsv1.JSONSchemaProps) string {
		if list.MaxItems == nil || list.Items.Schema.Properties["name"].MaxLength == nil {
			return "unbounded"
		}
		return fmt.Sprintf("%d interfaces, names of %d", *list.MaxItems, *list.Items.Schema.Properties["name"].MaxLength)
	}
	if limits(requested) != limits(recorded) || limits(requested) == "unbounded" {
		t.Fatalf("a Machine asks for %s; its allocation records %s", limits(requested), limits(recorded))
	}
}

// TestAMachineStoredBeforeTheInterfaceLimitsStillUpdates stores a Machine
// beyond every limit under the CRD without them, upgrades the CRD on a real
// API server, which also checks its CEL cost, and then changes the Machine
// the way its owner and Fleet do: labels, power, status, the finalizer and
// delete. The limits still bind a new Machine.
func TestAMachineStoredBeforeTheInterfaceLimitsStillUpdates(t *testing.T) {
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

	previous := loadCRDs(t)["machines.metal.datumapis.com"]
	spec := previous.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	list := spec.Properties["networkInterfaces"]
	list.MaxItems = nil
	unbounded(list.Items.Schema)
	spec.Properties["networkInterfaces"] = list
	if _, err := envtest.InstallCRDs(config, envtest.CRDInstallOptions{CRDs: []*extensionsv1.CustomResourceDefinition{previous}}); err != nil {
		t.Fatal(err)
	}
	beyond := requestedInterfaces(17)
	beyond[0] = requestedInterface(strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 254), strings.Repeat("d", 64))
	stored := &unstructured.Unstructured{Object: machineWithInterfaces(beyond)}
	stored.SetFinalizers([]string{"metal.datumapis.com/example-release"})
	if err := admin.Create(ctx, stored); err != nil {
		t.Fatalf("the previous CRD must store the Machine: %v", err)
	}

	if _, err := envtest.InstallCRDs(config, envtest.CRDInstallOptions{Paths: []string{filepath.Join("..", "..", "..", "config", "base", "crd")}, ErrorIfPathMissing: true}); err != nil {
		t.Fatal(err)
	}
	probe := &unstructured.Unstructured{Object: machineWithInterfaces(requestedInterfaces(17))}
	probe.SetName("probe")
	var refused error
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		refused = admin.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		return apierrors.IsInvalid(refused), nil
	}); err != nil {
		t.Fatalf("a new Machine with 17 interfaces = %v, want invalid", refused)
	}
	_ = unstructured.SetNestedSlice(probe.Object, requestedInterfaces(16), "spec", "networkInterfaces")
	if err := admin.Create(ctx, probe); err != nil {
		t.Fatalf("a new Machine with 16 interfaces: %v", err)
	}

	key := client.ObjectKeyFromObject(stored)
	get := func() *unstructured.Unstructured {
		t.Helper()
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(schema.GroupVersionKind{Group: "metal.datumapis.com", Version: "v1alpha1", Kind: "Machine"})
		if err := admin.Get(ctx, key, object); err != nil {
			t.Fatal(err)
		}
		return object
	}
	if err := admin.Patch(ctx, get(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"example.com/note":"kept"}},"spec":{"powerState":"On"}}`))); err != nil {
		t.Fatalf("a label and power change: %v", err)
	}
	updated := get()
	_ = unstructured.SetNestedField(updated.Object, "Off", "spec", "powerState")
	if err := admin.Update(ctx, updated); err != nil {
		t.Fatalf("a full update: %v", err)
	}
	status := get()
	_ = unstructured.SetNestedField(status.Object, "Pending", "status", "phase")
	if err := admin.Status().Update(ctx, status); err != nil {
		t.Fatalf("a status update: %v", err)
	}
	if err := admin.Delete(ctx, get()); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := admin.Patch(ctx, get(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
		t.Fatalf("finalizer removal: %v", err)
	}
	gone := &unstructured.Unstructured{}
	gone.SetGroupVersionKind(stored.GroupVersionKind())
	if err := admin.Get(ctx, key, gone); !apierrors.IsNotFound(err) {
		t.Fatalf("the delete must complete, got %v", err)
	}
}

// unbounded clears every string length limit under a schema.
func unbounded(schema *extensionsv1.JSONSchemaProps) {
	schema.MaxLength = nil
	for name, property := range schema.Properties {
		unbounded(&property)
		schema.Properties[name] = property
	}
	if schema.Items != nil && schema.Items.Schema != nil {
		unbounded(schema.Items.Schema)
	}
}
