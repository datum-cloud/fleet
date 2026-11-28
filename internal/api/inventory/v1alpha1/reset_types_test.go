package v1alpha1

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// resetTypesJSON is the serialized resetTypes of the first System, or "" when
// the field is omitted.
func resetTypesJSON(t *testing.T, d *Device) string {
	t.Helper()
	b, err := json.Marshal(d.Status.Discovery.Inventory.Systems[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatal(err)
	}
	return string(fields["resetTypes"])
}

// An empty resetTypes (the BMC offers none) is serialized, admitted, kept by
// pruning and kept by DeepCopy; an unset one (unknown) is omitted.
func TestResetTypesKeepEmptyApartFromOmitted(t *testing.T) {
	var schema apiextensions.JSONSchemaProps
	if err := extensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(loadCRDs(t)["Device"].Spec.Versions[0].Schema.OpenAPIV3Schema, &schema, nil); err != nil {
		t.Fatal(err)
	}
	structural, err := structuralschema.NewStructural(&schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		types []string
		want  string
	}{{nil, ""}, {[]string{}, "[]"}, {[]string{"On"}, `["On"]`}} {
		device := discoveredDevice()
		device.Status.Discovery.Inventory.Systems[0].ResetTypes = tc.types
		if got := resetTypesJSON(t, &device); got != tc.want {
			t.Fatalf("serialized %#v as %q, want %q", tc.types, got, tc.want)
		}
		if got := resetTypesJSON(t, device.DeepCopyObject().(*Device)); got != tc.want {
			t.Fatalf("DeepCopy of %#v serialized as %q, want %q", tc.types, got, tc.want)
		}
		if errs := admit(t, "Device", object(t, device), nil); len(errs) > 0 {
			t.Fatalf("resetTypes %#v rejected: %v", tc.types, errs)
		}
		pruned := object(t, device)
		pruning.Prune(pruned, structural, true)
		system := pruned["status"].(map[string]any)["discovery"].(map[string]any)["inventory"].(map[string]any)["systems"].([]any)[0].(map[string]any)
		if got, ok := system["resetTypes"]; ok != (tc.want != "") || ok && len(got.([]any)) != len(tc.types) {
			t.Fatalf("pruned resetTypes %#v to %#v", tc.types, got)
		}
	}
}

// A status merge patch through the API server stores a list, an empty list
// and an omitted list distinctly, and moves between them.
func TestResetTypesRoundTripThroughTheAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required for disposable Device status validation")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(inventoryRoot, "crds")}, ErrorIfCRDPathMissing: true}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fleet-system"}}); err != nil {
		t.Fatal(err)
	}
	device := syntheticDevice()
	if err := api.Create(ctx, &device); err != nil {
		t.Fatal(err)
	}
	status := discoveredDevice().Status
	for _, types := range [][]string{{"On", "ForceOff"}, {}, nil, {}, {"On"}} {
		var stored Device
		if err := api.Get(ctx, client.ObjectKeyFromObject(&device), &stored); err != nil {
			t.Fatal(err)
		}
		patch := client.MergeFromWithOptions(stored.DeepCopyObject().(*Device), client.MergeFromWithOptimisticLock{})
		deepCopy(&status, &stored.Status)
		stored.Status.Discovery.Inventory.Systems[0].ResetTypes = types
		want := resetTypesJSON(t, &stored)
		if err := api.Status().Patch(ctx, &stored, patch); err != nil {
			t.Fatalf("patch resetTypes %#v: %v", types, err)
		}
		var read Device
		if err := api.Get(ctx, client.ObjectKeyFromObject(&device), &read); err != nil {
			t.Fatal(err)
		}
		if got := resetTypesJSON(t, &read); got != want || (types == nil) != (read.Status.Discovery.Inventory.Systems[0].ResetTypes == nil) {
			t.Fatalf("stored resetTypes %#v as %q, want %q", types, got, want)
		}
		if types != nil && !strings.HasPrefix(want, "[") {
			t.Fatalf("resetTypes %#v serialized as %q", types, want)
		}
	}
}
