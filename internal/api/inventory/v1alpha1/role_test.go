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
)

var deviceRoles = []DeviceRole{DeviceRoleServer, DeviceRoleNetwork, DeviceRolePower, DeviceRolePassive}

func roleDeviceType(t *testing.T, role DeviceRole) map[string]any {
	t.Helper()
	_, model := catalogRecords()
	model.Spec.Role = role
	return object(t, model)
}

func TestDeviceTypeRoleValues(t *testing.T) {
	for _, role := range append([]DeviceRole{""}, deviceRoles...) {
		if errs := admit(t, "DeviceType", roleDeviceType(t, role), nil); len(errs) > 0 {
			t.Errorf("role %q rejected: %v", role, errs)
		}
	}
	unset := roleDeviceType(t, "")
	if _, ok := unset["spec"].(map[string]any)["role"]; ok {
		t.Fatal("an unset role was defaulted; unset must stay unset, not guessed")
	}
	for _, role := range []DeviceRole{"Server", "switch", "pdu", "compute", "unknown"} {
		if errs := admit(t, "DeviceType", roleDeviceType(t, role), nil); len(errs) == 0 {
			t.Errorf("role %q was accepted", role)
		}
	}
}

// TestDeviceTypeRoleIsMutable pins that a model's role can be set later,
// corrected and cleared: it records a classification, not the model's
// identity.
func TestDeviceTypeRoleIsMutable(t *testing.T) {
	for _, test := range []struct{ from, to DeviceRole }{
		{"", DeviceRoleServer},
		{DeviceRoleServer, DeviceRoleNetwork},
		{DeviceRolePower, ""},
	} {
		if errs := admit(t, "DeviceType", roleDeviceType(t, test.to), roleDeviceType(t, test.from)); len(errs) > 0 {
			t.Errorf("%q -> %q rejected: %v", test.from, test.to, errs)
		}
	}
}

// TestRoleIsOnDeviceTypeOnly pins where the role lives: DeviceType has the
// field, its column and its selector, and Device has none of them.
func TestRoleIsOnDeviceTypeOnly(t *testing.T) {
	crds := loadCRDs(t)
	deviceType := crds["DeviceType"].Spec.Versions[0]
	if _, ok := deviceType.Schema.OpenAPIV3Schema.Properties["spec"].Properties["role"]; !ok {
		t.Error("DeviceType has no spec.role")
	}
	column := false
	for _, c := range deviceType.AdditionalPrinterColumns {
		if c.Name == "Role" && c.JSONPath == ".spec.role" && c.Priority == 0 {
			column = true
		}
	}
	if !column {
		t.Error("DeviceType has no default Role printer column for .spec.role")
	}
	selectable := false
	for _, f := range deviceType.SelectableFields {
		if f.JSONPath == ".spec.role" {
			selectable = true
		}
	}
	if !selectable {
		t.Error("DeviceType .spec.role is not a selectable field")
	}

	device := crds["Device"].Spec.Versions[0]
	if _, ok := device.Schema.OpenAPIV3Schema.Properties["spec"].Properties["role"]; ok {
		t.Error("Device still has spec.role; a Device's role is its DeviceType's")
	}
	for _, c := range device.AdditionalPrinterColumns {
		if c.JSONPath == ".spec.role" {
			t.Error("Device still prints .spec.role")
		}
	}
	if len(device.SelectableFields) > 0 {
		t.Errorf("Device has selectable fields %v", device.SelectableFields)
	}
}

func TestRoleOfResolvesThroughDeviceType(t *testing.T) {
	_, model := catalogRecords()
	model.Spec.Role = DeviceRolePower
	device := syntheticDevice()
	device.Spec.DeviceTypeRef = &LocalReference{Name: model.Name}
	if got := RoleOf(&device, model); got != DeviceRolePower {
		t.Errorf("RoleOf = %q, want power from the DeviceType", got)
	}

	untyped := syntheticDevice()
	if got := RoleOf(&untyped, model); got != "" {
		t.Errorf("a Device with no DeviceType has role %q, want none", got)
	}
	if got := RoleOf(&device, nil); got != "" {
		t.Errorf("RoleOf with an unread DeviceType = %q, want none", got)
	}
	other := model.DeepCopyObject().(*DeviceType)
	other.Name = "another-model"
	if got := RoleOf(&device, other); got != "" {
		t.Errorf("RoleOf took the role of %s, which the Device does not name: %q", other.Name, got)
	}
	elsewhere := model.DeepCopyObject().(*DeviceType)
	elsewhere.Namespace = "another-namespace"
	if got := RoleOf(&device, elsewhere); got != "" {
		t.Errorf("RoleOf took the role of a DeviceType in another namespace: %q", got)
	}
	unclassified := model.DeepCopyObject().(*DeviceType)
	unclassified.Spec.Role = ""
	if got := RoleOf(&device, unclassified); got != "" {
		t.Errorf("RoleOf = %q for a DeviceType with no role, want none", got)
	}
}

// TestDeviceTypeRoleFieldSelector lists DeviceTypes by spec.role against a
// real API server, as `kubectl get devicetypes --field-selector
// spec.role=power` does.
func TestDeviceTypeRoleFieldSelector(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required for the field selector check")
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
	manufacturer, _ := catalogRecords()
	if err := api.Create(ctx, manufacturer); err != nil {
		t.Fatal(err)
	}
	for name, role := range map[string]DeviceRole{
		"server-1u": DeviceRoleServer, "pdu-a": DeviceRolePower, "pdu-b": DeviceRolePower,
		"leaf-48": DeviceRoleNetwork, "panel-24": DeviceRolePassive, "unknown-1u": "",
	} {
		_, model := catalogRecords()
		model.Name, model.Spec.Model, model.Spec.Role = name, name, role
		if err := api.Create(ctx, model); err != nil {
			t.Fatal(err)
		}
	}
	names := func(selector string) map[string]bool {
		t.Helper()
		var list DeviceTypeList
		if err := api.List(ctx, &list, client.InNamespace("fleet-system"), client.MatchingFieldsSelector{Selector: fields.ParseSelectorOrDie(selector)}); err != nil {
			t.Fatalf("list %s: %v", selector, err)
		}
		out := map[string]bool{}
		for _, d := range list.Items {
			out[d.Name] = true
		}
		return out
	}
	if got := names("spec.role=power"); len(got) != 2 || !got["pdu-a"] || !got["pdu-b"] {
		t.Errorf("spec.role=power listed %v, want pdu-a and pdu-b", got)
	}
	if got := names("spec.role=server"); len(got) != 1 || !got["server-1u"] {
		t.Errorf("spec.role=server listed %v, want server-1u", got)
	}
	// An unset role is the empty string to a field selector, so the models
	// nobody has classified can be found.
	if got := names("spec.role="); len(got) != 1 || !got["unknown-1u"] {
		t.Errorf("spec.role= listed %v, want unknown-1u", got)
	}
	if got := names("spec.role!=server"); len(got) != 5 || got["server-1u"] {
		t.Errorf("spec.role!=server listed %v, want the five others", got)
	}

	// The Device field selector is gone with the field.
	var devices DeviceList
	if err := api.List(ctx, &devices, client.InNamespace("fleet-system"), client.MatchingFieldsSelector{Selector: fields.ParseSelectorOrDie("spec.role=power")}); err == nil {
		t.Error("Devices still accept a spec.role field selector")
	}
}
