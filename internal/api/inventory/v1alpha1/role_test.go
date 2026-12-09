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

func roleDevice(t *testing.T, role DeviceRole) map[string]any {
	t.Helper()
	device := syntheticDevice()
	device.Spec.Role = role
	return object(t, device)
}

func TestDeviceRoleValues(t *testing.T) {
	for _, role := range append([]DeviceRole{""}, deviceRoles...) {
		if errs := admit(t, "Device", roleDevice(t, role), nil); len(errs) > 0 {
			t.Errorf("role %q rejected: %v", role, errs)
		}
	}
	unset := roleDevice(t, "")
	if _, ok := unset["spec"].(map[string]any)["role"]; ok {
		t.Fatal("an unset role was defaulted; unset must stay unset, not guessed")
	}
	for _, role := range []DeviceRole{"Server", "switch", "pdu", "compute", "unknown"} {
		if errs := admit(t, "Device", roleDevice(t, role), nil); len(errs) == 0 {
			t.Errorf("role %q was accepted", role)
		}
	}
}

// TestDeviceRoleIsMutable pins that a role can be set later, corrected and
// cleared: it records a classification, not the asset's identity.
func TestDeviceRoleIsMutable(t *testing.T) {
	for _, test := range []struct{ from, to DeviceRole }{
		{"", DeviceRoleServer},
		{DeviceRoleServer, DeviceRoleNetwork},
		{DeviceRolePower, ""},
	} {
		if errs := admit(t, "Device", roleDevice(t, test.to), roleDevice(t, test.from)); len(errs) > 0 {
			t.Errorf("%q -> %q rejected: %v", test.from, test.to, errs)
		}
	}
}

func TestDeviceRoleColumnAndSelector(t *testing.T) {
	version := loadCRDs(t)["Device"].Spec.Versions[0]
	column := false
	for _, c := range version.AdditionalPrinterColumns {
		if c.Name == "Role" && c.JSONPath == ".spec.role" && c.Priority == 0 {
			column = true
		}
	}
	if !column {
		t.Error("Device has no default Role printer column for .spec.role")
	}
	selectable := false
	for _, f := range version.SelectableFields {
		if f.JSONPath == ".spec.role" {
			selectable = true
		}
	}
	if !selectable {
		t.Error(".spec.role is not a selectable field")
	}
}

// TestDeviceRoleFieldSelector lists Devices by spec.role against a real API
// server, as `kubectl get devices --field-selector spec.role=power` does.
func TestDeviceRoleFieldSelector(t *testing.T) {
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
	for name, role := range map[string]DeviceRole{
		"server-1": DeviceRoleServer, "pdu-1": DeviceRolePower, "pdu-2": DeviceRolePower,
		"leaf-1": DeviceRoleNetwork, "panel-1": DeviceRolePassive, "unknown-1": "",
	} {
		device := Device{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "fleet-system"},
			Spec: DeviceSpec{
				ClaimRef: LocalReference{Name: name},
				Identity: DeviceIdentity{Model: "Example 1U", Serial: "SYNTHETIC-" + name},
				Role:     role,
			},
		}
		if err := api.Create(ctx, &device); err != nil {
			t.Fatal(err)
		}
	}
	names := func(selector string) map[string]bool {
		t.Helper()
		var list DeviceList
		if err := api.List(ctx, &list, client.InNamespace("fleet-system"), client.MatchingFieldsSelector{Selector: fields.ParseSelectorOrDie(selector)}); err != nil {
			t.Fatalf("list %s: %v", selector, err)
		}
		out := map[string]bool{}
		for _, d := range list.Items {
			out[d.Name] = true
		}
		return out
	}
	if got := names("spec.role=power"); len(got) != 2 || !got["pdu-1"] || !got["pdu-2"] {
		t.Errorf("spec.role=power listed %v, want pdu-1 and pdu-2", got)
	}
	if got := names("spec.role=server"); len(got) != 1 || !got["server-1"] {
		t.Errorf("spec.role=server listed %v, want server-1", got)
	}
	// An unset role is the empty string to a field selector, so the Devices
	// nobody has classified can be found.
	if got := names("spec.role="); len(got) != 1 || !got["unknown-1"] {
		t.Errorf("spec.role= listed %v, want unknown-1", got)
	}
	if got := names("spec.role!=server"); len(got) != 5 || got["server-1"] {
		t.Errorf("spec.role!=server listed %v, want the five others", got)
	}
}
