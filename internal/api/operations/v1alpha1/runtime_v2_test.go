package v1alpha1

import (
	"slices"
	"testing"
)

func TestRuntimeV2SchemaRetainsExactTextUnderImmutableSpec(t *testing.T) {
	spec := loadCRDs(t)["DeviceInstallation"].Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	input := spec.Properties["runtimeV2"]
	if input.Type != "object" || slices.Contains(spec.Required, "runtimeV2") {
		t.Fatal("v2 must remain explicit opt-in")
	}
	for _, name := range []string{"configDigest", "config", "networkInput", "proofAddress"} {
		if !slices.Contains(input.Required, name) || input.Properties[name].Type != "string" {
			t.Fatalf("%s must be retained as an immutable scalar", name)
		}
	}
	for _, name := range []string{"config", "networkInput"} {
		field := input.Properties[name]
		if field.MaxLength == nil || *field.MaxLength != 16384 || field.XPreserveUnknownFields != nil {
			t.Fatalf("%s is not bounded exact text", name)
		}
	}
	if len(spec.XValidations) < 2 || spec.XValidations[0].Rule != "self == oldSelf" {
		t.Fatal("operation immutability or mixed-version validation missing")
	}
}
