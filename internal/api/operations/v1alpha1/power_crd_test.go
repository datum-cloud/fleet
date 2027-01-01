package v1alpha1

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
)

// validateSpec runs the API server's schema and CEL validation on one
// object of the CRD.
func validateSpec(t *testing.T, crd *extensionsv1.CustomResourceDefinition, object map[string]any) field.ErrorList {
	t.Helper()
	var schema apiextensions.JSONSchemaProps
	if err := extensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &schema, nil); err != nil {
		t.Fatal(err)
	}
	validator, _, err := validation.NewSchemaValidator(&schema)
	if err != nil {
		t.Fatal(err)
	}
	errs := validation.ValidateCustomResource(nil, object, validator)
	structural, err := structuralschema.NewStructural(&schema)
	if err != nil {
		t.Fatal(err)
	}
	celErrs, _ := cel.NewValidator(structural, true, celconfig.PerCallLimit).Validate(context.Background(), nil, structural, object, nil, celconfig.RuntimeCELCostBudget)
	return append(errs, celErrs...)
}

// TestOnlyAProviderRestartCarriesARestartRequest admits a provider restart
// that names the Machine's restart request, graceful or forced, and refuses
// a restart request on any other power operation and a graceful restart
// that carries none.
func TestOnlyAProviderRestartCarriesARestartRequest(t *testing.T) {
	crd := loadCRDs(t)["DevicePowerOperation"]
	provider := func(action string, request any) map[string]any {
		spec := map[string]any{"creator": map[string]any{"username": "provider@example.com", "uid": "provider-uid"}, "deviceRef": map[string]any{"name": "node7"},
			"authority": map[string]any{"allocationRef": map[string]any{"name": "allocation-example"}}, "action": action, "machineGeneration": int64(2)}
		if request != nil {
			spec["restartRequest"] = request
		}
		return map[string]any{"apiVersion": "fleet.datumapis.com/v1alpha1", "kind": "DevicePowerOperation", "metadata": map[string]any{"name": "allocation-example-power-2", "namespace": "default"}, "spec": spec}
	}
	staff := func(action string, request any) map[string]any {
		object := provider(action, request)
		spec := object["spec"].(map[string]any)
		delete(spec, "machineGeneration")
		spec["authority"] = map[string]any{"serviceRequest": map[string]any{"reason": "staff request"}}
		spec["expectedSystemUUID"] = "00000000-0000-4000-8000-000000000101"
		return object
	}
	for _, test := range []struct {
		name       string
		object     map[string]any
		admissible bool
	}{
		{"graceful restart", provider("GracefulRestart", "restart-1"), true},
		{"forced restart", provider("ForceRestart", "restart-1"), true},
		{"power on", provider("On", nil), true},
		{"graceful with no request", provider("GracefulRestart", nil), false},
		{"request on power on", provider("On", "restart-1"), false},
		{"request on power cycle", provider("PowerCycle", "restart-1"), false},
		{"empty request", provider("ForceRestart", ""), false},
		{"staff restart", staff("ForceRestart", nil), true},
		{"staff request", staff("ForceRestart", "restart-1"), false},
		{"staff graceful", staff("GracefulRestart", nil), false},
	} {
		if errs := validateSpec(t, crd, test.object); (len(errs) == 0) != test.admissible {
			t.Errorf("%s: admitted = %v, errors: %v", test.name, len(errs) == 0, errs)
		}
	}
}

func TestOnlyAStaffInstallationOverwritesMembersWithAbsentPartners(t *testing.T) {
	crd := loadCRDs(t)["DeviceInstallation"]
	networkBoot := map[string]any{"method": "NetworkBoot"}
	virtualMedia := map[string]any{"method": "VirtualMedia", "addresses": "DataNetwork", "mediaService": "media.example.com", "fetchWindow": "30m", "reportWindow": "30m",
		"reportAddress": map[string]any{"addressClaim": map[string]any{"apiGroup": "ipam.example.com", "kind": "AddressClaim", "name": "machine-example"}, "address": "192.0.2.10"}}
	deliveredBy := func(delivery map[string]any, authority map[string]any, optIn any) map[string]any {
		spec := map[string]any{"creator": map[string]any{"username": "staff@example.com"}, "deviceRef": map[string]any{"name": "node7"}, "authority": authority,
			"image": map[string]any{"name": "example-os", "digest": "sha256:" + strings.Repeat("ab", 32)}, "bootInterface": "primary", "targetDisks": []any{"serial:EXAMPLE-SN"}}
		if delivery != nil {
			spec["delivery"] = delivery
		}
		if optIn != nil {
			spec["overwriteMembersWithAbsentPartners"] = optIn
		}
		return map[string]any{"apiVersion": "fleet.datumapis.com/v1alpha1", "kind": "DeviceInstallation", "metadata": map[string]any{"name": "install-example", "namespace": "default"}, "spec": spec}
	}
	installation := func(authority map[string]any, optIn any) map[string]any {
		return deliveredBy(networkBoot, authority, optIn)
	}
	staff := map[string]any{"serviceRequest": map[string]any{"reason": "staff request"}}
	allocation := map[string]any{"allocationRef": map[string]any{"name": "allocation-example"}}
	for _, test := range []struct {
		name       string
		object     map[string]any
		admissible bool
	}{
		{"staff with the opt-in", installation(staff, true), true},
		{"staff without the opt-in", installation(staff, nil), true},
		{"allocation without the opt-in", installation(allocation, nil), true},
		{"allocation with the opt-in off", installation(allocation, false), true},
		{"allocation with the opt-in", installation(allocation, true), false},
		{"staff virtual media without the opt-in", deliveredBy(virtualMedia, staff, nil), true},
		{"staff virtual media with the opt-in off", deliveredBy(virtualMedia, staff, false), true},
		{"staff virtual media with the opt-in", deliveredBy(virtualMedia, staff, true), false},
		{"staff with the opt-in and no delivery", deliveredBy(nil, staff, true), false},
	} {
		if errs := validateSpec(t, crd, test.object); (len(errs) == 0) != test.admissible {
			t.Errorf("%s: admitted = %v, errors: %v", test.name, len(errs) == 0, errs)
		}
	}
}

// TestCustodyStoresNoContradictoryHolder refuses each holder that custody's
// StandingOf need not tell apart from a real one: an Allocation or Release that
// names no allocation, any other holder that names one, and a recovery or open
// gates on a holder that is not a Release.
func TestCustodyStoresNoContradictoryHolder(t *testing.T) {
	crd := loadCRDs(t)["DeviceCustody"]
	allocation, recovery := map[string]any{"name": "allocation-example"}, map[string]any{"name": "recovery-example"}
	gates := []any{"Cleaning"}
	for _, test := range []struct {
		name       string
		holder     map[string]any
		admissible bool
	}{
		{"nobody", map[string]any{"type": "None"}, true},
		{"allocation", map[string]any{"type": "Allocation", "allocationRef": allocation}, true},
		{"release", map[string]any{"type": "Release", "allocationRef": allocation, "openGates": gates}, true},
		{"release under a recovery", map[string]any{"type": "Release", "allocationRef": allocation, "openGates": gates, "recovery": recovery}, true},
		{"allocation that names none", map[string]any{"type": "Allocation"}, false},
		{"release that names none", map[string]any{"type": "Release", "openGates": gates}, false},
		{"nobody, with an allocation", map[string]any{"type": "None", "allocationRef": allocation}, false},
		{"service, with an allocation", map[string]any{"type": "Service", "allocationRef": allocation}, false},
		{"retired, with an allocation", map[string]any{"type": "Retired", "allocationRef": allocation}, false},
		{"allocation under a recovery", map[string]any{"type": "Allocation", "allocationRef": allocation, "recovery": recovery}, false},
		{"allocation with open gates", map[string]any{"type": "Allocation", "allocationRef": allocation, "openGates": gates}, false},
	} {
		object := map[string]any{"apiVersion": "fleet.datumapis.com/v1alpha1", "kind": "DeviceCustody", "metadata": map[string]any{"name": "node7", "namespace": "default"},
			"spec": map[string]any{"deviceRef": map[string]any{"name": "node7"}, "holder": test.holder, "fence": int64(1)}}
		if errs := validateSpec(t, crd, object); (len(errs) == 0) != test.admissible {
			t.Errorf("%s: admitted = %v, errors: %v", test.name, len(errs) == 0, errs)
		}
	}
}
