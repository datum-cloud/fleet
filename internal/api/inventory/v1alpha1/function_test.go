package v1alpha1

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

var deviceFunctions = []DeviceFunction{DeviceFunctionServer, DeviceFunctionNetwork, DeviceFunctionPower, DeviceFunctionPassive}

var invalidFunctions = []DeviceFunction{"Server", "switch", "pdu", "compute", "unknown"}

func classDeviceType(t *testing.T, class DeviceFunction) map[string]any {
	t.Helper()
	_, model := catalogRecords()
	model.Spec.Class = class
	return object(t, model)
}

func functionDevice(t *testing.T, function DeviceFunction) map[string]any {
	t.Helper()
	device := syntheticDevice()
	device.Spec.Function = function
	return object(t, device)
}

func TestDeviceTypeClassAndDeviceFunctionValues(t *testing.T) {
	for _, test := range []struct {
		kind, field string
		object      func(*testing.T, DeviceFunction) map[string]any
	}{
		{"DeviceType", "class", classDeviceType},
		{"Device", "function", functionDevice},
	} {
		for _, value := range append([]DeviceFunction{""}, deviceFunctions...) {
			if errs := admit(t, test.kind, test.object(t, value), nil); len(errs) > 0 {
				t.Errorf("%s %s %q rejected: %v", test.kind, test.field, value, errs)
			}
		}
		if _, ok := test.object(t, "")["spec"].(map[string]any)[test.field]; ok {
			t.Errorf("an unset %s %s was defaulted; unset must stay unset, not guessed", test.kind, test.field)
		}
		for _, value := range invalidFunctions {
			if errs := admit(t, test.kind, test.object(t, value), nil); len(errs) == 0 {
				t.Errorf("%s %s %q was accepted", test.kind, test.field, value)
			}
		}
		// Both record a classification, not identity: they can be set later,
		// corrected and cleared.
		for _, change := range []struct{ from, to DeviceFunction }{
			{"", DeviceFunctionServer}, {DeviceFunctionServer, DeviceFunctionNetwork}, {DeviceFunctionPower, ""},
		} {
			if errs := admit(t, test.kind, test.object(t, change.to), test.object(t, change.from)); len(errs) > 0 {
				t.Errorf("%s %s %q -> %q rejected: %v", test.kind, test.field, change.from, change.to, errs)
			}
		}
	}
}

func TestClassAndFunctionColumnsAndSelectors(t *testing.T) {
	crds := loadCRDs(t)
	for kind, field := range map[string]string{"DeviceType": "class", "Device": "function"} {
		version := crds[kind].Spec.Versions[0]
		path := ".spec." + field
		if _, ok := version.Schema.OpenAPIV3Schema.Properties["spec"].Properties[field]; !ok {
			t.Errorf("%s has no spec.%s", kind, field)
		}
		column, selectable := false, false
		for _, c := range version.AdditionalPrinterColumns {
			column = column || (c.JSONPath == path && c.Priority == 0)
		}
		for _, f := range version.SelectableFields {
			selectable = selectable || f.JSONPath == path
		}
		if !column || !selectable {
			t.Errorf("%s %s: default column %v, selectable %v; want both", kind, path, column, selectable)
		}
		if _, ok := version.Schema.OpenAPIV3Schema.Properties["spec"].Properties["role"]; ok {
			t.Errorf("%s still has spec.role", kind)
		}
	}
}

func TestFunctionOfResolutionOrder(t *testing.T) {
	_, model := catalogRecords()
	model.Spec.Class = DeviceFunctionServer
	typed := func(function DeviceFunction) *Device {
		device := syntheticDevice()
		device.Spec.DeviceTypeRef = &LocalReference{Name: model.Name}
		device.Spec.Function = function
		return &device
	}
	other := model.DeepCopyObject().(*DeviceType)
	other.Name = "another-model"
	elsewhere := model.DeepCopyObject().(*DeviceType)
	elsewhere.Namespace = "another-namespace"
	unclassified := model.DeepCopyObject().(*DeviceType)
	unclassified.Spec.Class = ""
	untyped := syntheticDevice()
	untypedWithFunction := syntheticDevice()
	untypedWithFunction.Spec.Function = DeviceFunctionPower

	for name, test := range map[string]struct {
		device     *Device
		deviceType *DeviceType
		want       DeviceFunction
	}{
		"own function wins over the class":        {typed(DeviceFunctionNetwork), model, DeviceFunctionNetwork},
		"own function needs no DeviceType":        {typed(DeviceFunctionNetwork), nil, DeviceFunctionNetwork},
		"own function without a type":             {&untypedWithFunction, nil, DeviceFunctionPower},
		"no function falls back to the class":     {typed(""), model, DeviceFunctionServer},
		"no function, class unset":                {typed(""), unclassified, ""},
		"no function, DeviceType not read":        {typed(""), nil, ""},
		"no function, another model passed":       {typed(""), other, ""},
		"no function, model in another namespace": {typed(""), elsewhere, ""},
		"no function and no DeviceType":           {&untyped, model, ""},
		"nil Device":                              {nil, model, ""},
	} {
		if got := FunctionOf(test.device, test.deviceType); got != test.want {
			t.Errorf("%s: FunctionOf = %q, want %q", name, got, test.want)
		}
	}
}

// TestIdenticalModelsDeployedDifferently pins the reason for the split: two
// boxes of one appliance model, one deployed as a router and one as a
// compute host, answer differently, and only the compute host is a server.
func TestIdenticalModelsDeployedDifferently(t *testing.T) {
	_, model := catalogRecords()
	model.Spec.Class = DeviceFunctionServer
	router, host := syntheticDevice(), syntheticDevice()
	router.Name, host.Name = "appliance-a", "appliance-b"
	for _, d := range []*Device{&router, &host} {
		d.Spec.DeviceTypeRef = &LocalReference{Name: model.Name}
	}
	router.Spec.Function = DeviceFunctionNetwork
	if got := FunctionOf(&router, model); got != DeviceFunctionNetwork {
		t.Errorf("router appliance function = %q, want network", got)
	}
	if got := FunctionOf(&host, model); got != DeviceFunctionServer {
		t.Errorf("compute appliance function = %q, want server from its class", got)
	}
}

// TestClassAndFunctionFieldSelectors lists DeviceTypes by spec.class and
// Devices by spec.function against a real API server, as
// `kubectl get devicetypes --field-selector spec.class=power` and
// `kubectl get devices --field-selector spec.function=network` do.
func TestClassAndFunctionFieldSelectors(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required for the field selector check")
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
	ctx := context.Background()
	if err := api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fleet-system"}}); err != nil {
		t.Fatal(err)
	}
	manufacturer, _ := catalogRecords()
	if err := api.Create(ctx, manufacturer); err != nil {
		t.Fatal(err)
	}
	for name, class := range map[string]DeviceFunction{
		"server-1u": DeviceFunctionServer, "pdu-a": DeviceFunctionPower, "pdu-b": DeviceFunctionPower,
		"leaf-48": DeviceFunctionNetwork, "panel-24": DeviceFunctionPassive, "unknown-1u": "",
	} {
		_, model := catalogRecords()
		model.Name, model.Spec.Model, model.Spec.Class = name, name, class
		if err := api.Create(ctx, model); err != nil {
			t.Fatal(err)
		}
	}
	for name, function := range map[string]DeviceFunction{
		"appliance-router": DeviceFunctionNetwork, "appliance-host": "", "leaf-1": DeviceFunctionNetwork,
	} {
		device := Device{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "fleet-system"},
			Spec: DeviceSpec{
				ClaimRef:      LocalReference{Name: name},
				DeviceTypeRef: &LocalReference{Name: "server-1u"},
				Identity:      DeviceIdentity{Model: "Example 1U", Serial: "SYNTHETIC-" + name},
				Function:      function,
			},
		}
		if err := api.Create(ctx, &device); err != nil {
			t.Fatal(err)
		}
	}
	names := func(list client.ObjectList, selector string) map[string]bool {
		t.Helper()
		if err := api.List(ctx, list, client.InNamespace("fleet-system"), client.MatchingFieldsSelector{Selector: fields.ParseSelectorOrDie(selector)}); err != nil {
			t.Fatalf("list %s: %v", selector, err)
		}
		out := map[string]bool{}
		switch l := list.(type) {
		case *DeviceTypeList:
			for _, d := range l.Items {
				out[d.Name] = true
			}
		case *DeviceList:
			for _, d := range l.Items {
				out[d.Name] = true
			}
		}
		return out
	}
	if got := names(&DeviceTypeList{}, "spec.class=power"); len(got) != 2 || !got["pdu-a"] || !got["pdu-b"] {
		t.Errorf("spec.class=power listed %v, want pdu-a and pdu-b", got)
	}
	if got := names(&DeviceTypeList{}, "spec.class="); len(got) != 1 || !got["unknown-1u"] {
		t.Errorf("spec.class= listed %v, want unknown-1u", got)
	}
	if got := names(&DeviceList{}, "spec.function=network"); len(got) != 2 || !got["appliance-router"] || !got["leaf-1"] {
		t.Errorf("spec.function=network listed %v, want appliance-router and leaf-1", got)
	}
	// A Device with no function of its own is the empty string to the
	// selector: its effective function comes from its class, which only
	// FunctionOf resolves.
	if got := names(&DeviceList{}, "spec.function="); len(got) != 1 || !got["appliance-host"] {
		t.Errorf("spec.function= listed %v, want appliance-host", got)
	}
}

// TestIsServerExcludesUnknownFunction pins the picker rule: only a Device
// whose effective function is server is offerable. A Device with no function
// of its own and no classed DeviceType has no function and is excluded, even
// with a BMC recorded, as is one whose DeviceType was not read.
func TestIsServerExcludesUnknownFunction(t *testing.T) {
	_, server := catalogRecords()
	server.Spec.Class = DeviceFunctionServer
	unclassified := server.DeepCopyObject().(*DeviceType)
	unclassified.Spec.Class = ""
	typed := func(function DeviceFunction) *Device {
		device := syntheticDevice()
		device.Spec.DeviceTypeRef = &LocalReference{Name: server.Name}
		device.Spec.Function = function
		return &device
	}
	untyped := syntheticDevice()
	if untyped.Spec.BMC == nil {
		t.Fatal("fixture Device has no BMC; the test needs one to show a BMC does not make a server")
	}
	for name, test := range map[string]struct {
		device     *Device
		deviceType *DeviceType
		want       bool
	}{
		"no function, unclassified model":    {typed(""), unclassified, false},
		"no function, no DeviceType":         {&untyped, nil, false},
		"no function, DeviceType not read":   {typed(""), nil, false},
		"no function, server model":          {typed(""), server, true},
		"own server function, unclassified":  {typed(DeviceFunctionServer), unclassified, true},
		"own network function, server model": {typed(DeviceFunctionNetwork), server, false},
	} {
		if got := IsServer(test.device, test.deviceType); got != test.want {
			t.Errorf("%s: IsServer = %v, want %v", name, got, test.want)
		}
	}
}
