package v1alpha1

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func exampleCable() *Cable {
	return &Cable{ObjectMeta: metav1.ObjectMeta{Name: "example-cable", Namespace: "default"}, Spec: CableSpec{
		PhysicalMetadata: PhysicalMetadata{DisplayName: "Example"}, Medium: "Fiber", Lanes: []CableLane{{ID: "one", A: CableEndpoint{DeviceRef: &LocalReference{Name: "panel-a"}, ComponentID: "front", Position: 1}, B: CableEndpoint{DeviceRef: &LocalReference{Name: "panel-b"}, ComponentID: "rear", Position: 1}}}}}
}

func TestCableDescriptiveFieldAdmission(t *testing.T) {
	check := func(key string, value any, valid bool) {
		t.Helper()
		record := object(t, exampleCable())
		record["spec"].(map[string]any)[key] = value
		if errs := admit(t, "Cable", record, nil); (len(errs) == 0) != valid {
			t.Fatalf("%s=%v: %v", key, value, errs)
		}
	}
	for _, unit := range []string{"mm", "cm", "m", "km", "in", "ft", "yd", "mi"} {
		check("length", map[string]any{"value": "0.000001", "unit": unit}, true)
	}
	for _, value := range []string{"1", "2.5", "999999999999.999999"} {
		check("length", map[string]any{"value": value, "unit": "m"}, true)
	}
	for _, value := range []any{0.5, "0", "0.0", "-1", ".1", "01", "1.", "1.10", "1e6", "1000000000000", "0.0000001"} {
		check("length", map[string]any{"value": value, "unit": "m"}, false)
	}
	for _, length := range []map[string]any{{"value": "1"}, {"unit": "m"}, {"value": "1", "unit": "meters"}} {
		check("length", length, false)
	}
	check("color", "00aaff", true)
	for _, color := range []string{"#00aaff", "00AAFF", "00aff", "aaaaaa0", "ggffff", ""} {
		check("color", color, false)
	}
}

func TestInstalledPatchLabelAdmission(t *testing.T) {
	device := syntheticDevice()
	device.Spec.TopologyAuthority = "Cable"
	device.Spec.Interfaces = nil
	for _, test := range []struct {
		kind, label string
		valid       bool
	}{
		{"FrontPort", strings.Repeat("é", 100), true}, {"RearPort", " A / 01 ", true}, {"NetworkPort", "01", false}, {"PowerOutlet", "01", false}, {"RearPort", strings.Repeat("é", 101), false}, {"FrontPort", "\u00a0 ", false}, {"FrontPort", "A\u0085B", false}, {"RearPort", "A\nB", false}} {
		device.Spec.Components = []InstalledComponent{{Component: Component{ID: "port", Name: "Port", Type: test.kind}, Label: test.label}}
		if errs := admit(t, "Device", object(t, device), nil); (len(errs) == 0) != test.valid {
			t.Fatalf("%+v: %v", test, errs)
		}
	}
}

func TestInstalledLabelWireScope(t *testing.T) {
	const input = `{"id":"port","name":"Port","type":"FrontPort","label":"01"}`
	var installed InstalledComponent
	var termination PowerFeedTermination
	for _, item := range []any{&installed, &termination} {
		if err := json.Unmarshal([]byte(input), item); err != nil {
			t.Fatal(err)
		}
	}
	device := syntheticDevice()
	device.Spec.Components = []InstalledComponent{installed}
	installedWire := object(t, device)["spec"].(map[string]any)["components"].([]any)[0].(map[string]any)
	if installedWire["label"] != "01" {
		t.Fatal("installed label lost")
	}
	feed := &PowerFeed{Spec: PowerFeedSpec{Terminations: []PowerFeedTermination{termination}}}
	feedWire := object(t, feed)["spec"].(map[string]any)["terminations"].([]any)[0]
	delete(installedWire, "label")
	if !reflect.DeepEqual(installedWire, feedWire) {
		t.Fatalf("unexpected termination wire shape: %v", feedWire)
	}
}

func TestCablingFieldsRoundTrip(t *testing.T) {
	api := startAPI(t).admin
	ctx := t.Context()
	cable := exampleCable()
	cable.Spec.Length = &CableLength{Value: "999999999999.999999", Unit: "ft"}
	cable.Spec.Color = "00ab12"
	owner := client.FieldOwner("example-inventory")
	if err := api.Create(ctx, cable, owner); err != nil {
		t.Fatal(err)
	}
	device := syntheticDevice()
	device.Namespace = "default"
	device.Spec.TopologyAuthority = "Cable"
	device.Spec.Interfaces = nil
	device.Spec.Components = []InstalledComponent{{Component: Component{ID: "front", Name: "face", Type: "FrontPort"}, Label: "Panel A / 1"}, {Component: Component{ID: "rear", Name: "back", Type: "RearPort"}, Label: "Panel A / 1"}}
	zero := int32(0)
	device.Spec.Components = append(device.Spec.Components, InstalledComponent{Component: Component{ID: "in", Name: "In", Type: "PowerInlet"}, MaximumDrawW: &zero, AllocatedDrawW: &zero}, InstalledComponent{Component: Component{ID: "out", Name: "Out", Type: "PowerOutlet"}, FeedLeg: "A"})
	if err := api.Create(ctx, &device, owner); err != nil {
		t.Fatal(err)
	}
	var stored Device
	if err := api.Get(ctx, client.ObjectKeyFromObject(&device), &stored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(device.Spec.Components, stored.Spec.Components) || stored.Spec.Components[0].Label != "Panel A / 1" {
		t.Fatal("printed labels did not survive")
	}
	for _, invalidate := range []func(*Device){
		func(d *Device) { d.Spec.Components[2].Label = "patch" },
		func(d *Device) { d.Spec.Components[0].MaximumDrawW = &zero },
		func(d *Device) { d.Spec.Components[1].FeedLeg = "A" },
		func(d *Device) { one := int32(1); d.Spec.Components[2].AllocatedDrawW = &one },
	} {
		candidate := stored.DeepCopyObject().(*Device)
		invalidate(candidate)
		if err := api.Update(ctx, candidate); !apierrors.IsInvalid(err) {
			t.Fatalf("invalid combined declaration: %v", err)
		}
	}
	var unchanged Device
	if err := api.Get(ctx, client.ObjectKeyFromObject(&device), &unchanged); err != nil || !reflect.DeepEqual(stored.Spec, unchanged.Spec) {
		t.Fatalf("rejected edit affected stored device: %v", err)
	}
	prior := cable.DeepCopyObject().(*Cable)
	cable.Spec.Length.Value = "0"
	if err := api.Update(ctx, cable); !apierrors.IsInvalid(err) {
		t.Fatalf("invalid update: %v", err)
	}
	var got Cable
	if err := api.Get(ctx, client.ObjectKeyFromObject(cable), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Spec, prior.Spec) || got.Spec.Length == nil || got.Spec.Length.Value != "999999999999.999999" || got.Spec.Length.Unit != "ft" || got.Spec.Color != "00ab12" {
		t.Fatalf("stored cable changed or fields pruned: %+v", got.Spec)
	}
	checkLeaf := func(record metav1.Object, path ...string) {
		t.Helper()
		for _, entry := range record.GetManagedFields() {
			if entry.Manager != string(owner) {
				continue
			}
			var tree map[string]any
			if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &tree); err != nil {
				t.Fatal(err)
			}
			for _, key := range path {
				var ok bool
				tree, ok = tree[key].(map[string]any)
				if !ok {
					t.Fatalf("missing field path %v", path)
				}
			}
			if len(tree) != 0 {
				t.Fatalf("not a leaf: %v", path)
			}
			return
		}
		t.Fatalf("missing manager %s", owner)
	}
	checkLeaf(&stored, "f:spec", "f:components", `k:{"id":"front"}`, "f:label")
	checkLeaf(&got, "f:spec", "f:lanes", `k:{"id":"one"}`, "f:a", "f:position")
	checkLeaf(&got, "f:spec", "f:length")
}
