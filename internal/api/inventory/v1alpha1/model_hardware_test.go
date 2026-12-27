package v1alpha1

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

// hardwareCases are DeviceType spec.hardware values and whether the CRD
// accepts them. Both the offline admission test and the API server test use
// them, so the two cannot drift.
var hardwareCases = []struct {
	name     string
	hardware map[string]any
	valid    bool
}{
	{"empty", map[string]any{}, true},
	{"full", map[string]any{"family": "GPU 8-way", "cpuSockets": 2, "gpus": map[string]any{"count": 8, "model": "B200"}}, true},
	{"family only", map[string]any{"family": "Compute 1U"}, true},
	{"gpu count only", map[string]any{"gpus": map[string]any{"count": 64}}, true},
	{"bounds", map[string]any{"family": strings.Repeat("x", 32), "cpuSockets": 8, "gpus": map[string]any{"count": 1, "model": strings.Repeat("g", 63)}}, true},
	{"empty family", map[string]any{"family": ""}, false},
	{"whitespace family", map[string]any{"family": "   "}, false},
	{"tab family", map[string]any{"family": "\t"}, false},
	{"whitespace gpu model", map[string]any{"gpus": map[string]any{"count": 8, "model": " "}}, false},
	{"multibyte family at bound", map[string]any{"family": strings.Repeat("é", 32)}, true},
	{"multibyte family over bound", map[string]any{"family": strings.Repeat("é", 33)}, false},
	{"long family", map[string]any{"family": strings.Repeat("x", 33)}, false},
	{"zero sockets", map[string]any{"cpuSockets": 0}, false},
	{"nine sockets", map[string]any{"cpuSockets": 9}, false},
	{"fractional sockets", map[string]any{"cpuSockets": 1.5}, false},
	{"gpus without count", map[string]any{"gpus": map[string]any{"model": "B200"}}, false},
	{"zero gpus", map[string]any{"gpus": map[string]any{"count": 0}}, false},
	{"too many gpus", map[string]any{"gpus": map[string]any{"count": 65}}, false},
	{"empty gpu model", map[string]any{"gpus": map[string]any{"count": 8, "model": ""}}, false},
	{"long gpu model", map[string]any{"gpus": map[string]any{"count": 8, "model": strings.Repeat("g", 64)}}, false},
}

func modelWithHardware(t *testing.T, hardware map[string]any) map[string]any {
	t.Helper()
	_, model := catalogRecords()
	candidate := object(t, model)
	candidate["spec"].(map[string]any)["hardware"] = hardware
	return candidate
}

func TestModelHardwareAdmission(t *testing.T) {
	for _, tc := range hardwareCases {
		t.Run(tc.name, func(t *testing.T) {
			errs := admit(t, "DeviceType", modelWithHardware(t, tc.hardware), nil)
			if tc.valid && len(errs) != 0 {
				t.Fatalf("rejected valid hardware: %v", errs)
			}
			if !tc.valid && len(errs) == 0 {
				t.Fatal("accepted invalid hardware")
			}
		})
	}
}

func TestModelHardwareRoundTrip(t *testing.T) {
	_, model := catalogRecords()
	model.Spec.Hardware = &ModelHardware{Family: "GPU 8-way", CPUSockets: 2, GPUs: &ModelGPUs{Count: 8, Model: "B200"}}
	copied := model.DeepCopyObject().(*DeviceType)
	copied.Spec.Hardware.GPUs.Count = 4
	if model.Spec.Hardware.GPUs.Count != 8 {
		t.Fatal("deep copy shares the GPU declaration")
	}
	data, err := json.Marshal(model.Spec.Hardware)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"family":"GPU 8-way","cpuSockets":2,"gpus":{"count":8,"model":"B200"}}` {
		t.Fatalf("hardware JSON = %s", data)
	}
	model.Spec.Hardware = nil
	data, err = json.Marshal(model.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hardware") {
		t.Fatalf("unset hardware was serialized: %s", data)
	}
}

// TestModelHardwareOnTheAPIServer checks the hardware schema against a real
// API server with strict field validation, and that a declaration is an
// ordinary mutable catalog edit that the server never invents.
func TestModelHardwareOnTheAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required for disposable hardware declaration validation")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(inventoryRoot, "crds")}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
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
	core, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fleet-system"}}); err != nil {
		t.Fatal(err)
	}

	for i, tc := range hardwareCases {
		candidate := modelWithHardware(t, tc.hardware)
		candidate["metadata"] = map[string]any{"name": "hardware-" + string(rune('a'+i)), "namespace": "fleet-system"}
		body, err := json.Marshal(candidate)
		if err != nil {
			t.Fatal(err)
		}
		err = core.RESTClient().Post().AbsPath("/apis/fleet.datumapis.com/v1alpha1/namespaces/fleet-system/devicetypes").Param("fieldValidation", "Strict").Body(body).Do(ctx).Error()
		if tc.valid && err != nil || !tc.valid && !apierrors.IsInvalid(err) {
			t.Fatalf("%s: valid=%v, got %v", tc.name, tc.valid, err)
		}
	}
	strict := modelWithHardware(t, map[string]any{"gpus": map[string]any{"count": 8, "memory": "192Gi"}})
	strict["metadata"] = map[string]any{"name": "hardware-unknown-field", "namespace": "fleet-system"}
	body, err := json.Marshal(strict)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.RESTClient().Post().AbsPath("/apis/fleet.datumapis.com/v1alpha1/namespaces/fleet-system/devicetypes").Param("fieldValidation", "Strict").Body(body).Do(ctx).Error(); !apierrors.IsBadRequest(err) {
		t.Fatalf("strict API did not reject an unknown GPU field: %v", err)
	}

	_, model := catalogRecords()
	if err := api.Create(ctx, model); err != nil {
		t.Fatal(err)
	}
	var stored DeviceType
	if err := api.Get(ctx, client.ObjectKeyFromObject(model), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Spec.Hardware != nil {
		t.Fatalf("API server invented a hardware declaration: %+v", stored.Spec.Hardware)
	}
	// The staff UI declares hardware by a JSON patch under its own field
	// manager. The server then records that manager as owning the exact
	// path f:spec → f:hardware, which is what the UI's ownership check reads.
	const uiManager = "fleet-staff-inventory-ui"
	patch := []byte(`[{"op":"test","path":"/metadata/resourceVersion","value":"` + stored.ResourceVersion + `"},{"op":"add","path":"/spec/hardware","value":{"family":"GPU 8-way","cpuSockets":2,"gpus":{"count":8,"model":"B200"}}}]`)
	if err := core.RESTClient().Patch(types.JSONPatchType).AbsPath("/apis/fleet.datumapis.com/v1alpha1/namespaces/fleet-system/devicetypes", model.Name).Param("fieldManager", uiManager).Param("fieldValidation", "Strict").Body(patch).Do(ctx).Error(); err != nil {
		t.Fatalf("declaring hardware rejected: %v", err)
	}
	owner := func() string {
		t.Helper()
		var current DeviceType
		if err := api.Get(ctx, client.ObjectKeyFromObject(model), &current); err != nil {
			t.Fatal(err)
		}
		for _, entry := range current.ManagedFields {
			if entry.FieldsV1 == nil {
				t.Fatalf("manager %s has no fieldsV1", entry.Manager)
			}
			var fields map[string]map[string]any
			if err := json.Unmarshal(entry.FieldsV1.Raw, &fields); err != nil {
				t.Fatal(err)
			}
			if _, ok := fields["f:spec"]["f:hardware"]; ok {
				return entry.Manager
			}
		}
		return ""
	}
	if got := owner(); got != uiManager {
		t.Fatalf("spec.hardware owner = %q, want %q", got, uiManager)
	}

	// An importer that applies the model without hardware takes the fields
	// it sends and leaves the UI's declaration in place.
	apply := []byte(`{"apiVersion":"fleet.datumapis.com/v1alpha1","kind":"DeviceType","metadata":{"name":"` + model.Name + `","namespace":"fleet-system"},"spec":{"displayName":"Imported label","manufacturerRef":{"name":"` + model.Spec.ManufacturerRef.Name + `"},"model":"` + model.Spec.Model + `"}}`)
	if err := core.RESTClient().Patch(types.ApplyPatchType).AbsPath("/apis/fleet.datumapis.com/v1alpha1/namespaces/fleet-system/devicetypes", model.Name).Param("fieldManager", "fleet-importer").Param("force", "true").Body(apply).Do(ctx).Error(); err != nil {
		t.Fatalf("importer apply rejected: %v", err)
	}
	var declared DeviceType
	if err := api.Get(ctx, client.ObjectKeyFromObject(model), &declared); err != nil {
		t.Fatal(err)
	}
	if declared.Spec.DisplayName != "Imported label" || declared.Spec.Hardware == nil || *declared.Spec.Hardware.GPUs != (ModelGPUs{Count: 8, Model: "B200"}) || declared.Spec.Hardware.Family != "GPU 8-way" || declared.Spec.Hardware.CPUSockets != 2 {
		t.Fatalf("importer apply changed the declaration: %+v", declared.Spec)
	}
	if got := owner(); got != uiManager {
		t.Fatalf("spec.hardware owner after import = %q, want %q", got, uiManager)
	}
	declared.Spec.Hardware = nil
	if err := api.Update(ctx, &declared); err != nil {
		t.Fatalf("clearing hardware rejected: %v", err)
	}
}
