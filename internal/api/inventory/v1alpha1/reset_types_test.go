package v1alpha1

import (
	"context"
	"encoding/json"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"os"
	"path/filepath"
	"slices"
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

// resetFields is the serialized resetTypes and resetTypesObserved of the
// first System, each "" when omitted.
func resetFields(t *testing.T, d *Device) (types, observed string) {
	t.Helper()
	b, err := json.Marshal(d.Status.Discovery.Inventory.Systems[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatal(err)
	}
	return string(fields["resetTypes"]), string(fields["resetTypesObserved"])
}

// resetTypesObserved is admitted as a boolean and kept by pruning and
// DeepCopy, so an observed empty list survives although resetTypes is then
// omitted.
func TestResetTypesObservedIsKept(t *testing.T) {
	var schema apiextensions.JSONSchemaProps
	if err := extensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(loadCRDs(t)["Device"].Spec.Versions[0].Schema.OpenAPIV3Schema, &schema, nil); err != nil {
		t.Fatal(err)
	}
	structural, err := structuralschema.NewStructural(&schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		types               []string
		observed            bool
		wantTypes, wantSeen string
	}{{nil, false, "", ""}, {[]string{}, true, "", "true"}, {[]string{"On"}, true, `["On"]`, "true"}} {
		device := discoveredDevice()
		device.Status.Discovery.Inventory.Systems[0].ResetTypes = tc.types
		device.Status.Discovery.Inventory.Systems[0].ResetTypesObserved = tc.observed
		for _, d := range []*Device{&device, device.DeepCopyObject().(*Device)} {
			if types, seen := resetFields(t, d); types != tc.wantTypes || seen != tc.wantSeen {
				t.Fatalf("%v/%v serialized as %q/%q", tc.types, tc.observed, types, seen)
			}
		}
		if errs := admit(t, "Device", object(t, device), nil); len(errs) > 0 {
			t.Fatalf("%v/%v rejected: %v", tc.types, tc.observed, errs)
		}
		pruned := object(t, device)
		pruning.Prune(pruned, structural, true)
		system := pruned["status"].(map[string]any)["discovery"].(map[string]any)["inventory"].(map[string]any)["systems"].([]any)[0].(map[string]any)
		if got, ok := system["resetTypesObserved"]; ok != tc.observed || ok && got != true {
			t.Fatalf("pruned resetTypesObserved %v to %#v", tc.observed, got)
		}
	}
	device := object(t, discoveredDevice())
	device["status"].(map[string]any)["discovery"].(map[string]any)["inventory"].(map[string]any)["systems"].([]any)[0].(map[string]any)["resetTypesObserved"] = "true"
	if errs := admit(t, "Device", device, nil); len(errs) == 0 {
		t.Fatal("string resetTypesObserved accepted")
	}
}

// A status merge patch through the API server stores and clears
// resetTypesObserved, with or without a list.
func TestResetTypesObservedRoundTripThroughTheAPIServer(t *testing.T) {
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
	t.Run("network telemetry opt-in survives API storage", func(t *testing.T) {
		read := func() *Device {
			t.Helper()
			var stored Device
			if err := api.Get(ctx, client.ObjectKeyFromObject(&device), &stored); err != nil {
				t.Fatal(err)
			}
			return &stored
		}
		update := func(stored *Device) {
			t.Helper()
			if err := api.Update(ctx, stored); err != nil {
				t.Fatal(err)
			}
		}
		ports := []string{"left"}
		stored := read()
		stored.Spec.NetworkTelemetryPorts = ports
		update(stored)
		stored = read()
		if !slices.Equal(stored.Spec.NetworkTelemetryPorts, ports) {
			t.Fatal(stored.Spec.NetworkTelemetryPorts)
		}
		if stored.Annotations == nil {
			stored.Annotations = map[string]string{}
		}
		stored.Annotations["example.test/note"] = "updated"
		update(stored)
		stored = read()
		if !slices.Equal(stored.Spec.NetworkTelemetryPorts, ports) {
			t.Fatal(stored.Spec.NetworkTelemetryPorts)
		}
		stored.Spec.NetworkTelemetryPorts = []string{"left", "left"}
		if err := api.Update(ctx, stored); !apierrors.IsInvalid(err) {
			t.Fatalf("duplicate update: %v", err)
		}
		stored = read()
		stored.Spec.NetworkTelemetryPorts = nil
		update(stored)
		if got := read().Spec.NetworkTelemetryPorts; len(got) != 0 {
			t.Fatal(got)
		}
	})
	status := discoveredDevice().Status
	for _, step := range []struct {
		types    []string
		observed bool
	}{{[]string{"On", "ForceOff"}, true}, {nil, true}, {nil, false}, {nil, true}, {[]string{"On"}, true}} {
		var stored Device
		if err := api.Get(ctx, client.ObjectKeyFromObject(&device), &stored); err != nil {
			t.Fatal(err)
		}
		patch := client.MergeFromWithOptions(stored.DeepCopyObject().(*Device), client.MergeFromWithOptimisticLock{})
		deepCopy(&status, &stored.Status)
		stored.Status.Discovery.Inventory.Systems[0].ResetTypes = step.types
		stored.Status.Discovery.Inventory.Systems[0].ResetTypesObserved = step.observed
		if err := api.Status().Patch(ctx, &stored, patch); err != nil {
			t.Fatalf("patch %v/%v: %v", step.types, step.observed, err)
		}
		var read Device
		if err := api.Get(ctx, client.ObjectKeyFromObject(&device), &read); err != nil {
			t.Fatal(err)
		}
		if got := read.Status.Discovery.Inventory.Systems[0]; got.ResetTypesObserved != step.observed || !slices.Equal(got.ResetTypes, step.types) {
			t.Fatalf("stored %v/%v as %v/%v", step.types, step.observed, got.ResetTypes, got.ResetTypesObserved)
		}
	}
}
