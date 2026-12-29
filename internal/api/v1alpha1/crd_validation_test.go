package v1alpha1

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
)

// internalSchema converts one CRD version schema to the API server's internal
// representation, which is what admission validates against.
func internalSchema(t *testing.T, crd *extensionsv1.CustomResourceDefinition) *apiextensions.JSONSchemaProps {
	t.Helper()
	var out apiextensions.JSONSchemaProps
	if err := extensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &out, nil); err != nil {
		t.Fatal(err)
	}
	return &out
}

func TestCRDsPassAPIServerDefinitionValidation(t *testing.T) {
	for name, crd := range loadCRDs(t) {
		defaulted := crd.DeepCopy()
		extensionsv1.SetObjectDefaults_CustomResourceDefinition(defaulted)
		defaulted.Status.StoredVersions = []string{GroupVersion.Version}
		var internal apiextensions.CustomResourceDefinition
		if err := extensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(defaulted, &internal, nil); err != nil {
			t.Fatal(err)
		}
		if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &internal); len(errs) > 0 {
			t.Errorf("%s: %v", name, errs.ToAggregate())
		}
	}
}

func TestCapacityUnconfiguredCleaningIsDisabledOnly(t *testing.T) {
	crd := loadCRDs(t)["machinecapacities.metal.datumapis.com"]
	for _, test := range []struct {
		name, policy, cleaning string
		allowed                bool
	}{
		{"inert registration", "Disabled", "", true},
		{"legacy synthetic", "Enabled", "synthetic-tenant-reuse-v1", true},
		{"unconfigured enabled", "Enabled", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			object := map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineCapacity", "metadata": map[string]any{"name": "record", "namespace": "default"}, "spec": map[string]any{"deviceClaimRef": map[string]any{"name": "slot"}, "deviceRef": map[string]any{"name": "device"}, "allocationPolicy": test.policy, "cleaningPolicyRef": map[string]any{"name": test.cleaning}, "reclaimPolicy": "Retain"}}
			if errs := validateObject(t, crd, object, nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("unexpected cleaning contract result: %v", errs)
			}
		})
	}
}

func validateObject(t *testing.T, crd *extensionsv1.CustomResourceDefinition, object, old map[string]any) field.ErrorList {
	t.Helper()
	schema := internalSchema(t, crd)
	validator, _, err := validation.NewSchemaValidator(schema)
	if err != nil {
		t.Fatal(err)
	}
	errs := validation.ValidateCustomResource(nil, object, validator)
	structural, err := structuralschema.NewStructural(schema)
	if err != nil {
		t.Fatal(err)
	}
	celErrs, _ := cel.NewValidator(structural, true, celconfig.PerCallLimit).Validate(context.Background(), nil, structural, object, old, celconfig.RuntimeCELCostBudget)
	return append(errs, celErrs...)
}

func profileObject(cpu, memory any) map[string]any {
	return map[string]any{
		"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineProfile",
		"metadata": map[string]any{"name": "general-8c-32g"},
		"spec":     map[string]any{"cpu": cpu, "memory": memory},
	}
}

func TestMachineProfileAcceptsOnlyExactCPUAndMemory(t *testing.T) {
	crd := loadCRDs(t)["machineprofiles.metal.datumapis.com"]
	exactCPU := map[string]any{"architecture": "amd64", "cores": int64(8)}
	exactMemory := map[string]any{"capacity": "32Gi"}
	for _, capacity := range []string{"32Gi", "1Ti", "34359738368", "64G"} {
		if errs := validateObject(t, crd, profileObject(exactCPU, map[string]any{"capacity": capacity}), nil); len(errs) > 0 {
			t.Errorf("exact memory %q rejected: %v", capacity, errs.ToAggregate())
		}
	}
	for name, test := range map[string]struct{ cpu, memory any }{
		"legacy minimum cores":     {map[string]any{"architecture": "amd64", "cores": map[string]any{"min": int64(16)}}, exactMemory},
		"legacy exact cores":       {map[string]any{"architecture": "amd64", "cores": map[string]any{"exact": int64(8)}}, exactMemory},
		"legacy memory range":      {exactCPU, map[string]any{"capacity": map[string]any{"min": "32Gi", "max": "64Gi"}}},
		"missing cores":            {map[string]any{"architecture": "amd64"}, exactMemory},
		"zero cores":               {map[string]any{"architecture": "amd64", "cores": int64(0)}, exactMemory},
		"negative cores":           {map[string]any{"architecture": "amd64", "cores": int64(-1)}, exactMemory},
		"missing memory":           {exactCPU, map[string]any{}},
		"zero memory":              {exactCPU, map[string]any{"capacity": "0"}},
		"fractional memory":        {exactCPU, map[string]any{"capacity": "1.5Gi"}},
		"milli memory":             {exactCPU, map[string]any{"capacity": "500m"}},
		"unknown memory unit":      {exactCPU, map[string]any{"capacity": "32GB"}},
		"missing CPU architecture": {map[string]any{"cores": int64(8)}, exactMemory},
	} {
		if errs := validateObject(t, crd, profileObject(test.cpu, test.memory), nil); len(errs) == 0 {
			t.Errorf("%s was accepted", name)
		}
	}
}

func machineWithStatus(status map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "Machine",
		"metadata": map[string]any{"name": "example", "namespace": "default"},
		"spec": map[string]any{
			"machineClassRef":   map[string]any{"name": "standard"},
			"machineProfileRef": map[string]any{"name": "general-8c-32g"},
			"locationRef":       map[string]any{"name": "us-central-1"},
		},
		"status": status,
	}
}

func requested(cores int64, memory string) map[string]any {
	return map[string]any{
		"cpu":    map[string]any{"architecture": "amd64", "cores": cores},
		"memory": map[string]any{"capacity": memory},
		"source": map[string]any{
			"machineGeneration": int64(1),
			"profileRef":        map[string]any{"name": "general-8c-32g"},
			"profileGeneration": int64(1),
			"profileDigest":     "sha256:" + strings.Repeat("a", 64),
		},
	}
}

func TestMachineRequestedHardwareIsPinnedOnceAccepted(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	pinned := machineWithStatus(map[string]any{"phase": "Pending", "requestedHardware": requested(8, "32Gi")})
	if errs := validateObject(t, crd, pinned, machineWithStatus(map[string]any{})); len(errs) > 0 {
		t.Fatalf("first resolution rejected: %v", errs.ToAggregate())
	}
	otherFields := machineWithStatus(map[string]any{"phase": "Ready", "requestedHardware": requested(8, "32Gi")})
	if errs := validateObject(t, crd, otherFields, pinned); len(errs) > 0 {
		t.Fatalf("unrelated status change rejected: %v", errs.ToAggregate())
	}
	for name, next := range map[string]map[string]any{
		"changed cores":  machineWithStatus(map[string]any{"phase": "Pending", "requestedHardware": requested(16, "32Gi")}),
		"changed memory": machineWithStatus(map[string]any{"phase": "Pending", "requestedHardware": requested(8, "64Gi")}),
		"removed":        machineWithStatus(map[string]any{"phase": "Pending"}),
	} {
		if errs := validateObject(t, crd, next, pinned); len(errs) == 0 {
			t.Errorf("%s snapshot was accepted", name)
		}
	}
	nonExact := machineWithStatus(map[string]any{"requestedHardware": requested(0, "32Gi")})
	if errs := validateObject(t, crd, nonExact, nil); len(errs) == 0 {
		t.Error("non-positive requested cores accepted")
	}
}

func machineWithCreator(creator map[string]any) map[string]any {
	machine := machineWithStatus(map[string]any{})
	if creator != nil {
		machine["spec"].(map[string]any)["creator"] = creator
	}
	return machine
}

// The creator rule holds even if the admission webhooks are bypassed.
func TestMachineCreatorIsImmutable(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	creator := map[string]any{"username": "customer-example", "uid": "customer-example-uid"}
	if errs := validateObject(t, crd, machineWithCreator(creator), machineWithCreator(creator)); len(errs) > 0 {
		t.Fatalf("unchanged creator rejected: %v", errs.ToAggregate())
	}
	for name, test := range map[string]struct{ next, old map[string]any }{
		"changed username": {machineWithCreator(map[string]any{"username": "other", "uid": "customer-example-uid"}), machineWithCreator(creator)},
		"changed UID":      {machineWithCreator(map[string]any{"username": "customer-example", "uid": "other"}), machineWithCreator(creator)},
		"removed":          {machineWithCreator(nil), machineWithCreator(creator)},
		"added later":      {machineWithCreator(creator), machineWithCreator(nil)},
		"empty username":   {machineWithCreator(map[string]any{"username": "", "uid": "customer-example-uid"}), nil},
		"missing UID":      {machineWithCreator(map[string]any{"username": "customer-example"}), nil},
	} {
		if errs := validateObject(t, crd, test.next, test.old); len(errs) == 0 {
			t.Errorf("%s creator was accepted", name)
		}
	}
}

func TestMachinePrinterColumnsShowRequestedHardware(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	columns := map[string]extensionsv1.CustomResourceColumnDefinition{}
	for _, column := range crd.Spec.Versions[0].AdditionalPrinterColumns {
		columns[column.Name] = column
	}
	for name, path := range map[string]string{
		"Requested CPU":    ".status.requestedHardware.cpu.cores",
		"Requested Memory": ".status.requestedHardware.memory.capacity",
	} {
		if column, ok := columns[name]; !ok || column.JSONPath != path || column.Priority != 0 {
			t.Errorf("default column %q = %#v, want %s", name, column, path)
		}
	}
	for name, path := range map[string]string{
		"Allocated CPU":    ".status.allocatedHardware.hardware.cpu.cores",
		"Allocated Memory": ".status.allocatedHardware.hardware.memory.capacity",
	} {
		if column, ok := columns[name]; !ok || column.JSONPath != path || column.Priority != 1 {
			t.Errorf("wide column %q = %#v, want %s at priority 1", name, column, path)
		}
	}
	for _, removed := range []string{"CPU", "Memory"} {
		if _, ok := columns[removed]; ok {
			t.Errorf("ambiguous column %q remains", removed)
		}
	}
}

// TestMachineImageDefinitionAndSourceNeverChange proves the catalog is
// immutable: a provider may only withdraw a definition, and a published
// copy can never be pointed at another source.
func TestMachineImageDefinitionAndSourceNeverChange(t *testing.T) {
	crd := loadCRDs(t)["machineimages.metal.datumapis.com"]
	digest := "sha256:" + strings.Repeat("ab", 32)
	definition := func(version, availability string) map[string]any {
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineImage", "metadata": map[string]any{"name": "example-linux", "namespace": "default"}, "spec": map[string]any{
			"definition":   map[string]any{"displayName": "Example Linux " + version, "buildDate": "2026-12-15", "family": "example-linux", "version": version, "architecture": "amd64", "firmwareModes": []any{"UEFI"}, "bootstrapFormats": []any{"NoCloud"}, "digest": digest},
			"availability": availability,
		}}
	}
	publisher := func(group, kind, name string) map[string]any {
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineImage", "metadata": map[string]any{"name": "example-linux", "namespace": "default"}, "spec": map[string]any{
			"source": map[string]any{"publisherRef": map[string]any{"apiGroup": group, "kind": kind, "name": name}, "name": "example-linux"},
		}}
	}
	source := func(project string) map[string]any {
		return publisher("resourcemanager.miloapis.com", "Project", project)
	}
	httpsInstall := func(artifacts map[string]any) map[string]any {
		image := definition("1.2", "Available")
		image["spec"].(map[string]any)["definition"].(map[string]any)["httpsInstall"] = artifacts
		return image
	}
	both := definition("1.2", "Available")
	both["spec"].(map[string]any)["source"] = source("provider-example")["spec"].(map[string]any)["source"]
	bareProject := publisher("resourcemanager.miloapis.com", "Project", "provider-example")
	bareProject["spec"].(map[string]any)["source"] = map[string]any{"project": "provider-example", "name": "example-linux"}
	noAvailability := definition("1.2", "Available")
	delete(noAvailability["spec"].(map[string]any), "availability")
	copyWithAvailability := source("provider-example")
	copyWithAvailability["spec"].(map[string]any)["availability"] = "Available"
	copyWithDefinition := source("provider-example")
	copyWithDefinition["spec"].(map[string]any)["definition"] = definition("1.2", "Available")["spec"].(map[string]any)["definition"]
	copyBecomesDefinition := source("provider-example")
	delete(copyBecomesDefinition["spec"].(map[string]any), "source")
	copyBecomesDefinition["spec"].(map[string]any)["definition"] = copyWithDefinition["spec"].(map[string]any)["definition"]
	copyBecomesDefinition["spec"].(map[string]any)["availability"] = "Available"
	badDigest := definition("1.2", "Available")
	badDigest["spec"].(map[string]any)["definition"].(map[string]any)["digest"] = "sha256:short"
	for _, test := range []struct {
		name        string
		object, old map[string]any
		allowed     bool
	}{
		{"a definition", definition("1.2", "Available"), nil, true},
		{"an HTTPS install definition that names only its OS image", httpsInstall(map[string]any{"osReference": "https://images.example/os.raw@" + digest}), nil, true},
		{"an HTTPS install definition with a private OS image", httpsInstall(map[string]any{"osReference": "gs://fleet-images/os.raw@" + digest}), nil, true},
		{"an HTTPS install definition with an OS image of another scheme", httpsInstall(map[string]any{"osReference": "s3://fleet-images/os.raw@" + digest}), nil, false},
		{"an HTTPS install definition without an OS image", httpsInstall(map[string]any{}), nil, false},
		{"an HTTPS install definition with an unpinned OS image", httpsInstall(map[string]any{"osReference": "https://images.example/os.raw"}), nil, false},
		{"a published copy", source("provider-example"), nil, true},
		{"both a definition and a source", both, nil, false},
		{"a definition without an availability", noAvailability, nil, false},
		{"a digest that is not sha256", badDigest, nil, false},
		{"a published copy with an availability", copyWithAvailability, nil, false},
		{"adding an availability to a published copy", copyWithAvailability, source("provider-example"), false},
		{"adding a definition to a published copy", copyWithDefinition, source("provider-example"), false},
		{"turning a published copy into a definition", copyBecomesDefinition, source("provider-example"), false},
		{"withdrawing a definition", definition("1.2", "Withdrawn"), definition("1.2", "Available"), true},
		// A provider may make a withdrawn release available again.
		{"restoring a withdrawn definition", definition("1.2", "Available"), definition("1.2", "Withdrawn"), true},
		{"changing a definition", definition("1.3", "Available"), definition("1.2", "Available"), false},
		{"turning a definition into a copy", source("provider-example"), definition("1.2", "Available"), false},
		{"repointing a published copy", source("provider-other"), source("provider-example"), false},
		{"a standalone copy published from a Namespace", publisher("", "Namespace", "fleet-provider"), nil, true},
		{"a publisher of another kind", publisher("resourcemanager.miloapis.com", "Organization", "provider-example"), nil, false},
		{"a Project publisher in the core group", publisher("", "Project", "provider-example"), nil, false},
		{"a Namespace publisher in another group", publisher("resourcemanager.miloapis.com", "Namespace", "fleet-provider"), nil, false},
		{"a publisher without a name", publisher("resourcemanager.miloapis.com", "Project", ""), nil, false},
		{"a bare project field", bareProject, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, test.object, test.old); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

// TestPublicationRecordsReferenceASupportedTenant: a publication record's
// consumer is a typed reference to a Milo Project or a Namespace.
func TestPublicationRecordsReferenceASupportedTenant(t *testing.T) {
	crd := loadCRDs(t)["machineimagepublications.metal.datumapis.com"]
	record := func(group, kind string) map[string]any {
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineImagePublication", "metadata": map[string]any{"name": "imgpub-example", "namespace": "fleet-provider"}, "spec": map[string]any{
			"consumerRef": map[string]any{"apiGroup": group, "kind": kind, "name": "consumer-example"},
			"image":       map[string]any{"namespace": "default", "name": "example-linux"},
			"source":      map[string]any{"name": "example-linux"},
			"digest":      "sha256:" + strings.Repeat("ab", 32),
		}}
	}
	for _, test := range []struct {
		name        string
		group, kind string
		allowed     bool
	}{
		{"a Milo Project", "resourcemanager.miloapis.com", "Project", true},
		{"a standalone Namespace", "", "Namespace", true},
		{"another kind", "resourcemanager.miloapis.com", "Organization", false},
		{"a Project in the core group", "", "Project", false},
		{"a Namespace in another group", "resourcemanager.miloapis.com", "Namespace", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, record(test.group, test.kind), nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

// TestPlannedCapacity: a capacity belongs to one slot for life. Its Device
// is optional and set once; while it has none it must stay Disabled and name
// the MachineProfile it is expected to satisfy.
func TestPlannedCapacity(t *testing.T) {
	crd := loadCRDs(t)["machinecapacities.metal.datumapis.com"]
	capacity := func(mutate func(spec map[string]any)) map[string]any {
		spec := map[string]any{"deviceClaimRef": map[string]any{"name": "slot"}, "expectedMachineProfileRef": map[string]any{"name": "gpu"}, "allocationPolicy": "Disabled", "cleaningPolicyRef": map[string]any{"name": ""}, "reclaimPolicy": "Retain"}
		if mutate != nil {
			mutate(spec)
		}
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineCapacity", "metadata": map[string]any{"name": "slot", "namespace": "default"}, "spec": spec}
	}
	withDevice := func(name string) func(map[string]any) {
		return func(spec map[string]any) { spec["deviceRef"] = map[string]any{"name": name} }
	}
	for _, test := range []struct {
		name    string
		mutate  func(map[string]any)
		allowed bool
	}{
		{"planned", nil, true},
		{"planned with a delivery date", func(spec map[string]any) { spec["expectedDelivery"] = "2027-03-01" }, true},
		{"a delivery date that is not a date", func(spec map[string]any) { spec["expectedDelivery"] = "next spring" }, false},
		{"planned with no expected profile", func(spec map[string]any) { delete(spec, "expectedMachineProfileRef") }, false},
		{"planned and enabled", func(spec map[string]any) {
			spec["allocationPolicy"], spec["cleaningPolicyRef"] = "Enabled", map[string]any{"name": "reuse"}
		}, false},
		{"no slot", func(spec map[string]any) { delete(spec, "deviceClaimRef") }, false},
		{"an empty slot", func(spec map[string]any) { spec["deviceClaimRef"] = map[string]any{"name": ""} }, false},
		{"attached with no expected profile", func(spec map[string]any) {
			withDevice("device")(spec)
			delete(spec, "expectedMachineProfileRef")
		}, true},
		{"attached and enabled", func(spec map[string]any) {
			withDevice("device")(spec)
			spec["allocationPolicy"], spec["cleaningPolicyRef"] = "Enabled", map[string]any{"name": "reuse"}
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, capacity(test.mutate), nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
	for _, test := range []struct {
		name     string
		from, to func(map[string]any)
		allowed  bool
	}{
		{"a Device is attached", nil, withDevice("device"), true},
		{"the Device is unchanged", withDevice("device"), withDevice("device"), true},
		{"the Device is changed", withDevice("device"), withDevice("other"), false},
		{"the Device is cleared", withDevice("device"), nil, false},
		{"the slot is changed", nil, func(spec map[string]any) { spec["deviceClaimRef"] = map[string]any{"name": "other"} }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, capacity(test.to), capacity(test.from)); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

// TestCapacityIsReservedForASupportedTenant: a capacity's reservation is a
// typed reference to a Milo Project or a Namespace, and it is optional.
func TestCapacityIsReservedForASupportedTenant(t *testing.T) {
	crd := loadCRDs(t)["machinecapacities.metal.datumapis.com"]
	capacity := func(reserved map[string]any) map[string]any {
		spec := map[string]any{"deviceClaimRef": map[string]any{"name": "slot"}, "deviceRef": map[string]any{"name": "device"}, "allocationPolicy": "Disabled", "cleaningPolicyRef": map[string]any{"name": ""}, "reclaimPolicy": "Retain"}
		if reserved != nil {
			spec["reservedFor"] = reserved
		}
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineCapacity", "metadata": map[string]any{"name": "record", "namespace": "default"}, "spec": spec}
	}
	for _, test := range []struct {
		name     string
		reserved map[string]any
		allowed  bool
	}{
		{"shared", nil, true},
		{"a Milo Project", map[string]any{"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "consumer-example"}, true},
		{"a standalone Namespace", map[string]any{"kind": "Namespace", "name": "consumer-example"}, true},
		{"another kind", map[string]any{"apiGroup": "resourcemanager.miloapis.com", "kind": "Organization", "name": "consumer-example"}, false},
		{"a Project in the core group", map[string]any{"kind": "Project", "name": "consumer-example"}, false},
		{"no name", map[string]any{"apiGroup": "resourcemanager.miloapis.com", "kind": "Project"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, capacity(test.reserved), nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

// TestCapacityNamesItsLocation: a capacity's Location is optional, names a
// Location by a non-empty name, and can be set, changed and cleared.
func TestCapacityNamesItsLocation(t *testing.T) {
	crd := loadCRDs(t)["machinecapacities.metal.datumapis.com"]
	capacity := func(location any) map[string]any {
		spec := map[string]any{"deviceClaimRef": map[string]any{"name": "slot"}, "deviceRef": map[string]any{"name": "device"}, "allocationPolicy": "Disabled", "cleaningPolicyRef": map[string]any{"name": ""}, "reclaimPolicy": "Retain"}
		if location != nil {
			spec["locationRef"] = location
		}
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineCapacity", "metadata": map[string]any{"name": "record", "namespace": "default"}, "spec": spec}
	}
	for _, test := range []struct {
		name     string
		location any
		allowed  bool
	}{
		{"unset", nil, true},
		{"a Location", map[string]any{"name": "us-central-1"}, true},
		{"an empty name", map[string]any{"name": ""}, false},
		{"no name", map[string]any{}, false},
		{"a bare string", "us-central-1", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, capacity(test.location), nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
	for _, test := range []struct {
		name     string
		from, to any
	}{
		{"set", nil, map[string]any{"name": "us-central-1"}},
		{"changed", map[string]any{"name": "us-central-1"}, map[string]any{"name": "us-east-1"}},
		{"cleared", map[string]any{"name": "us-east-1"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, capacity(test.to), capacity(test.from)); len(errs) != 0 {
				t.Fatalf("a Location that is %s was refused: %v", test.name, errs)
			}
		})
	}
}

// TestCapacityReservationReleasePolicyIsRetainOrReclaim: the reservation
// release policy is optional, Retain by default, and only Retain or Reclaim.
// It is valid with or without a reservation, so it can be set in the update
// that clears one.
func TestCapacityReservationReleasePolicyIsRetainOrReclaim(t *testing.T) {
	crd := loadCRDs(t)["machinecapacities.metal.datumapis.com"]
	policy := schemaProperty(t, crd, "spec").Properties["reservationReleasePolicy"]
	if policy.Default == nil || string(policy.Default.Raw) != `"Retain"` {
		t.Fatalf("reservationReleasePolicy default = %v, want Retain", policy.Default)
	}
	reserved := map[string]any{"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "consumer-example"}
	for _, test := range []struct {
		name     string
		policy   any
		reserved map[string]any
		allowed  bool
	}{
		{"unset", nil, reserved, true},
		{"Retain", ReservationReleaseRetain, reserved, true},
		{"Reclaim", ReservationReleaseReclaim, reserved, true},
		{"Reclaim with no reservation", ReservationReleaseReclaim, nil, true},
		{"another value", "Delete", reserved, false},
		{"empty", "", reserved, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := map[string]any{"deviceClaimRef": map[string]any{"name": "slot"}, "deviceRef": map[string]any{"name": "device"}, "allocationPolicy": "Disabled", "cleaningPolicyRef": map[string]any{"name": ""}, "reclaimPolicy": "Retain"}
			if test.reserved != nil {
				spec["reservedFor"] = test.reserved
			}
			if test.policy != nil {
				spec["reservationReleasePolicy"] = test.policy
			}
			object := map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineCapacity", "metadata": map[string]any{"name": "record", "namespace": "default"}, "spec": spec}
			if errs := validateObject(t, crd, object, nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

// TestMachineClassIsOnlyAPublishedView: a MachineClass names its publisher and
// the provider offering it shows, and that source never changes. The
// provider-side definition lives on the offering.
func TestMachineClassIsOnlyAPublishedView(t *testing.T) {
	crd := loadCRDs(t)["machineclasses.metal.datumapis.com"]
	class := func(source map[string]any) map[string]any {
		spec := map[string]any{}
		if source != nil {
			spec["source"] = source
		}
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineClass", "metadata": map[string]any{"name": "standard"}, "spec": spec}
	}
	source := func(group, kind, publisher, offering string) map[string]any {
		out := map[string]any{"publisherRef": map[string]any{"apiGroup": group, "kind": kind, "name": publisher}}
		if offering != "" {
			out["machineOfferingRef"] = map[string]any{"name": offering}
		}
		return out
	}
	project := func(offering string) map[string]any {
		return class(source("resourcemanager.miloapis.com", "Project", "provider-example", offering))
	}
	for _, test := range []struct {
		name        string
		object, old map[string]any
		allowed     bool
	}{
		{"a published view", project("standard"), nil, true},
		{"a standalone view", class(source("", "Namespace", "fleet-provider", "standard")), nil, true},
		{"no source", class(nil), nil, false},
		{"no offering", project(""), nil, false},
		{"a publisher of another kind", class(source("resourcemanager.miloapis.com", "Organization", "provider-example", "standard")), nil, false},
		{"repointing the offering", project("premium"), project("standard"), false},
		{"repointing the publisher", class(source("resourcemanager.miloapis.com", "Project", "provider-other", "standard")), project("standard"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, test.object, test.old); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
	spec := schemaProperty(t, crd, "spec")
	for name := range spec.Properties {
		if name != "source" {
			t.Errorf("MachineClass spec still defines %q", name)
		}
	}
}

// TestCapacityAdoptionStaysDisabledAndRetained: adopted capacity has a
// Device, stays Disabled and keeps Retain, and declares CPU and memory.
func TestCapacityAdoptionStaysDisabledAndRetained(t *testing.T) {
	crd := loadCRDs(t)["machinecapacities.metal.datumapis.com"]
	hardware := func() map[string]any {
		return map[string]any{"cpu": map[string]any{"architecture": "amd64", "cores": int64(24)}, "memory": map[string]any{"capacity": "128Gi"}}
	}
	for _, test := range []struct {
		name    string
		mutate  func(spec map[string]any)
		allowed bool
	}{
		{"adopted", func(map[string]any) {}, true},
		{"Enabled", func(spec map[string]any) {
			spec["allocationPolicy"], spec["cleaningPolicyRef"] = "Enabled", map[string]any{"name": "policy"}
		}, false},
		{"Reclaim", func(spec map[string]any) { spec["reservationReleasePolicy"] = ReservationReleaseReclaim }, false},
		{"planned", func(spec map[string]any) {
			delete(spec, "deviceRef")
			spec["expectedMachineProfileRef"] = map[string]any{"name": "profile"}
		}, false},
		{"no hardware", func(spec map[string]any) { spec["adoption"] = map[string]any{} }, false},
		{"no cores", func(spec map[string]any) {
			spec["adoption"].(map[string]any)["hardware"].(map[string]any)["cpu"] = map[string]any{"architecture": "amd64"}
		}, false},
		{"no memory", func(spec map[string]any) {
			delete(spec["adoption"].(map[string]any)["hardware"].(map[string]any), "memory")
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := map[string]any{"deviceClaimRef": map[string]any{"name": "slot"}, "deviceRef": map[string]any{"name": "device"}, "allocationPolicy": "Disabled", "cleaningPolicyRef": map[string]any{"name": "policy"}, "reclaimPolicy": "Retain",
				"reservedFor": map[string]any{"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "consumer-example"}, "adoption": map[string]any{"hardware": hardware()}}
			test.mutate(spec)
			object := map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineCapacity", "metadata": map[string]any{"name": "record", "namespace": "default"}, "spec": spec}
			if errs := validateObject(t, crd, object, nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

func sessionObject(spec map[string]any) map[string]any {
	return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineManagementSession", "metadata": map[string]any{"name": "web-1-x7k2p", "namespace": "default"}, "spec": spec}
}

// TestManagementSessionSpecIsBoundedAndImmutable: a session names a Machine,
// a known profile, an Ed25519 key and a lifetime of one minute to one hour,
// and none of them changes afterwards.
func TestManagementSessionSpecIsBoundedAndImmutable(t *testing.T) {
	crd := loadCRDs(t)["machinemanagementsessions.metal.datumapis.com"]
	key := "ed25519:" + strings.Repeat("A", 43) + "="
	spec := func(change func(map[string]any)) map[string]any {
		s := map[string]any{"machineRef": map[string]any{"name": "web-1"}, "profile": "Boot", "clientPublicKey": key, "ttl": "15m"}
		if change != nil {
			change(s)
		}
		return s
	}
	for _, test := range []struct {
		name    string
		spec    map[string]any
		allowed bool
	}{
		{"complete", spec(nil), true},
		{"a Go duration", spec(func(s map[string]any) { s["ttl"] = "15m0s" }), true},
		{"one hour", spec(func(s map[string]any) { s["ttl"] = "1h" }), true},
		{"over one hour", spec(func(s map[string]any) { s["ttl"] = "61m" }), false},
		{"under one minute", spec(func(s map[string]any) { s["ttl"] = "30s" }), false},
		{"an unknown profile", spec(func(s map[string]any) { s["profile"] = "Admin" }), false},
		{"a key without its prefix", spec(func(s map[string]any) { s["clientPublicKey"] = strings.Repeat("A", 43) + "=" }), false},
		{"a short key", spec(func(s map[string]any) { s["clientPublicKey"] = "ed25519:AAAA" }), false},
		{"no Machine", spec(func(s map[string]any) { delete(s, "machineRef") }), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, sessionObject(test.spec), nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
	for name, change := range map[string]func(map[string]any){
		"Machine": func(s map[string]any) { s["machineRef"] = map[string]any{"name": "web-2"} },
		"profile": func(s map[string]any) { s["profile"] = "Observe" },
		"key":     func(s map[string]any) { s["clientPublicKey"] = "ed25519:" + strings.Repeat("B", 43) + "=" },
		"ttl":     func(s map[string]any) { s["ttl"] = "1h" },
	} {
		if errs := validateObject(t, crd, sessionObject(spec(change)), sessionObject(spec(nil))); len(errs) == 0 {
			t.Errorf("a changed %s was accepted", name)
		}
	}
}

// TestMachineRestartRequestIsAMutableToken accepts a restart request token
// on a Machine and lets its owner change it, which is how each restart is
// asked for, while the allocation inputs stay immutable.
func TestMachineRestartRequestIsAMutableToken(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	with := func(token any) map[string]any {
		machine := machineWithStatus(map[string]any{})
		if token != nil {
			machine["spec"].(map[string]any)["restartRequest"] = token
		}
		return machine
	}
	for _, test := range []struct {
		name       string
		next, old  map[string]any
		admissible bool
	}{
		{"set", with("restart-1"), with(nil), true},
		{"changed", with("2026-12-14T10.00.00Z"), with("restart-1"), true},
		{"cleared", with(nil), with("restart-1"), true},
		{"empty", with(""), nil, false},
		{"spaces", with("restart 1"), nil, false},
		{"too long", with(strings.Repeat("a", 64)), nil, false},
		{"not a string", with(int64(1)), nil, false},
	} {
		if errs := validateObject(t, crd, test.next, test.old); (len(errs) == 0) != test.admissible {
			t.Errorf("%s: admitted = %v, errors: %v", test.name, len(errs) == 0, errs)
		}
	}
}

// TestARestartRequestAndAPowerStateChangeNeedSeparateUpdates refuses an
// update that asks for a restart and changes powerState at once, because the
// restart takes the update's one power operation and the power change would
// be dropped. Each alone, and a power change with an unchanged or cleared
// token, are admitted.
func TestARestartRequestAndAPowerStateChangeNeedSeparateUpdates(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	with := func(token, power string) map[string]any {
		machine := machineWithStatus(map[string]any{})
		spec := machine["spec"].(map[string]any)
		if token != "" {
			spec["restartRequest"] = token
		}
		if power != "" {
			spec["powerState"] = power
		}
		return machine
	}
	for _, test := range []struct {
		name       string
		next, old  map[string]any
		admissible bool
	}{
		{"restart alone", with("restart-1", ""), with("", ""), true},
		{"restart alone, power unchanged", with("restart-2", "On"), with("restart-1", "On"), true},
		{"power alone", with("", "Off"), with("", "On"), true},
		{"a Machine stored before restarts existed, updated", with("", "On"), with("", "On"), true},
		{"a Machine with a token, updated with no change", with("restart-1", "On"), with("restart-1", "On"), true},
		{"power with the same token", with("restart-1", "Off"), with("restart-1", "On"), true},
		{"power with the token cleared", with("", "Off"), with("restart-1", "On"), true},
		{"restart and power at once", with("restart-1", "Off"), with("", "On"), false},
		{"new token and power at once", with("restart-2", "Off"), with("restart-1", "On"), false},
		{"restart and power first set at once", with("restart-1", "On"), with("", ""), false},
		{"restart while power is cleared", with("restart-1", ""), with("", "On"), false},
	} {
		errs := validateObject(t, crd, test.next, test.old)
		if (len(errs) == 0) != test.admissible {
			t.Errorf("%s: admitted = %v, errors: %v", test.name, len(errs) == 0, errs)
		}
		if !test.admissible && !strings.Contains(errs.ToAggregate().Error(), "separate updates") {
			t.Errorf("%s: the refusal does not say to use separate updates: %v", test.name, errs)
		}
	}
}

// TestAnAdoptedAllocationPinsAnInstallTargetOnlyWhenStaffDeclaredOne refuses a
// clean handoff for an adopted allocation, and requires it to pin target
// disks exactly when it pins the HTTPS install target staff declared for its
// server.
func TestAnAdoptedAllocationPinsAnInstallTargetOnlyWhenStaffDeclaredOne(t *testing.T) {
	crd := loadCRDs(t)["machineallocations.metal.datumapis.com"]
	for _, test := range []struct {
		name       string
		mutate     func(spec map[string]any)
		admissible bool
	}{
		{"adopted without a declared target", func(spec map[string]any) { delete(spec, "targetDisks") }, true},
		{"adopted with a declared target", func(spec map[string]any) {
			spec["httpsInstall"] = map[string]any{"bootMACAddress": "02:00:00:00:00:01"}
		}, true},
		{"target disks from the global list", func(map[string]any) {}, false},
		{"an HTTPS install target and no disks", func(spec map[string]any) {
			delete(spec, "targetDisks")
			spec["httpsInstall"] = map[string]any{"bootMACAddress": "02:00:00:00:00:01"}
		}, false},
		{"an initial power state", func(spec map[string]any) { delete(spec, "targetDisks"); spec["initialPowerState"] = "Off" }, true},
		{"another initial power state", func(spec map[string]any) { delete(spec, "targetDisks"); spec["initialPowerState"] = "Restart" }, false},
		// An allocation stored before the generation existed has none, and
		// the allocator, not a rule that its own updates would fail, binds it.
		{"no generation", func(spec map[string]any) { delete(spec, "targetDisks"); delete(spec, "machineGeneration") }, true},
		{"clean handoff", func(spec map[string]any) {
			delete(spec, "targetDisks")
			spec["cleanHandoff"] = map[string]any{"wipe": "wipe-1", "fence": int64(1)}
		}, false},
		{"no drives", func(spec map[string]any) { delete(spec, "targetDisks"); spec["drives"] = []any{} }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			drive := map[string]any{"name": "disk-0", "serialNumber": "EXAMPLE-SN-0001", "model": "EXAMPLE", "firmware": "EX1", "protocol": "NVMe", "mediaType": "SSD", "capacityBytes": int64(1 << 31), "rule": "nvme-ssd"}
			spec := map[string]any{
				"consumerRef":        map[string]any{"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "project-a"},
				"machineRef":         map[string]any{"namespace": "default", "name": "node7"},
				"machineCapacityRef": map[string]any{"namespace": "default", "name": "capacity-node7"},
				"deviceRef":          map[string]any{"name": "node7"},
				"accepted":           map[string]any{},
				"hardware":           map[string]any{"cpu": map[string]any{"architecture": "amd64", "cores": int64(24)}, "memory": map[string]any{"capacity": "128Gi"}},
				"authority":          map[string]any{"principal": "fixture", "decision": "fixture-1"},
				"cleaningPolicy":     map[string]any{},
				"drives":             []any{drive},
				"bootInterface":      "primary",
				"targetDisks":        []any{"disk-0"},
				"machineGeneration":  int64(1),
				"adoption":           map[string]any{"hardware": map[string]any{"cpu": map[string]any{"architecture": "amd64", "cores": int64(24)}, "memory": map[string]any{"capacity": "128Gi"}}},
			}
			test.mutate(spec)
			object := map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineAllocation", "metadata": map[string]any{"name": "allocation-example", "namespace": "default"}, "spec": spec}
			// Only the rules about the install target, the drives, the
			// generation and the handoff are under test.
			var errs field.ErrorList
			for _, err := range validateObject(t, crd, object, nil) {
				if strings.Contains(err.Error(), "adopted") || strings.Contains(err.Error(), "target disks") || strings.Contains(err.Error(), "initialPowerState") {
					errs = append(errs, err)
				}
			}
			if (len(errs) == 0) != test.admissible {
				t.Fatalf("admitted = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

// TestANewImageDefinitionCarriesItsLabel proves that a new definition needs a
// display name and a build date, and that a definition published before them
// can still be withdrawn and restored.
func TestANewImageDefinitionCarriesItsLabel(t *testing.T) {
	crd := loadCRDs(t)["machineimages.metal.datumapis.com"]
	image := func(availability string, fields map[string]any) map[string]any {
		definition := map[string]any{"family": "example-linux", "version": "1.2", "architecture": "amd64", "firmwareModes": []any{"UEFI"}, "digest": "sha256:" + strings.Repeat("ab", 32)}
		for key, value := range fields {
			definition[key] = value
		}
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineImage", "metadata": map[string]any{"name": "example-linux", "namespace": "default"},
			"spec": map[string]any{"definition": definition, "availability": availability}}
	}
	labelled := func(name, date string) map[string]any { return map[string]any{"displayName": name, "buildDate": date} }
	for _, test := range []struct {
		name        string
		object, old map[string]any
		allowed     bool
	}{
		{"a new definition with both", image("Available", labelled("Example Linux 1.2", "2026-12-15")), nil, true},
		{"a new definition without either", image("Available", nil), nil, false},
		{"a new definition without a build date", image("Available", map[string]any{"displayName": "Example Linux 1.2"}), nil, false},
		{"a new definition without a display name", image("Available", map[string]any{"buildDate": "2026-12-15"}), nil, false},
		{"withdrawing an older definition without them", image("Withdrawn", nil), image("Available", nil), true},
		{"restoring an older definition without them", image("Available", nil), image("Withdrawn", nil), true},
		{"adding a label to an older definition", image("Available", labelled("Example Linux 1.2", "2026-12-15")), image("Available", nil), false},
		{"changing a label", image("Available", labelled("Example Linux 1.3", "2026-12-15")), image("Available", labelled("Example Linux 1.2", "2026-12-15")), false},
		{"a 63-character display name", image("Available", labelled(strings.Repeat("a", 63), "2026-12-15")), nil, true},
		{"a 64-character display name", image("Available", labelled(strings.Repeat("a", 64), "2026-12-15")), nil, false},
		{"an empty display name", image("Available", labelled("", "2026-12-15")), nil, false},
		{"a display name with a leading space", image("Available", labelled(" Example", "2026-12-15")), nil, false},
		{"a display name with a trailing space", image("Available", labelled("Example ", "2026-12-15")), nil, false},
		{"a display name with a newline", image("Available", labelled("Example\nLinux", "2026-12-15")), nil, false},
		{"a display name with a tab", image("Available", labelled("Example\tLinux", "2026-12-15")), nil, false},
		{"a display name with a space and a non-ASCII letter inside", image("Available", labelled("Exämple Linux 1.2", "2026-12-15")), nil, true},
		{"a display name ending in a no-break space", image("Available", labelled("Example\u00a0", "2026-12-15")), nil, false},
		{"a display name with a bidi override", image("Available", labelled("Example\u202eLinux", "2026-12-15")), nil, false},
		{"a display name with a zero-width space", image("Available", labelled("Example\u200bLinux", "2026-12-15")), nil, false},
		{"a display name with a line separator", image("Available", labelled("Example\u2028Linux", "2026-12-15")), nil, false},
		{"a build date with a time", image("Available", labelled("Example Linux 1.2", "2026-12-15T00:00:00Z")), nil, false},
		{"a build date that is no day", image("Available", labelled("Example Linux 1.2", "2026-13-40")), nil, false},
		{"a build date in another form", image("Available", labelled("Example Linux 1.2", "15 Dec 2026")), nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, test.object, test.old); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

// An image's login user is optional, and a valid Linux user name.
func TestAnImageLoginUserIsALinuxUserName(t *testing.T) {
	crd := loadCRDs(t)["machineimages.metal.datumapis.com"]
	image := func(user any) map[string]any {
		definition := map[string]any{"displayName": "Example Linux 1.2", "buildDate": "2026-12-15", "family": "example-linux", "version": "1.2", "architecture": "amd64", "firmwareModes": []any{"UEFI"}, "digest": "sha256:" + strings.Repeat("ab", 32)}
		if user != nil {
			definition["loginUser"] = user
		}
		return map[string]any{"apiVersion": "metal.datumapis.com/v1alpha1", "kind": "MachineImage", "metadata": map[string]any{"name": "example-linux", "namespace": "default"},
			"spec": map[string]any{"definition": definition, "availability": "Available"}}
	}
	for _, user := range []any{nil, "debian", "_svc-1", strings.Repeat("a", 32)} {
		if errs := validateObject(t, crd, image(user), nil); len(errs) != 0 {
			t.Errorf("%v: %v", user, errs)
		}
	}
	for _, user := range []string{"", "Debian", "1user", "a b", "a;b", "a\n", strings.Repeat("a", 33)} {
		if errs := validateObject(t, crd, image(user), nil); len(errs) == 0 {
			t.Errorf("%q was accepted", user)
		}
	}
}

func storageDrive(name string, boot bool) map[string]any {
	drive := map[string]any{"name": name, "sizeBytes": int64(960197124096), "type": "NVMe"}
	if boot {
		drive["boot"] = true
	}
	return drive
}

// A drive's erase and the release's erase step take only their closed sets,
// and an erase keeps no field that names the physical drive.
func TestMachineEraseSchema(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	erasing := func(erase map[string]any) map[string]any {
		drive := storageDrive("disk-0", true)
		drive["erase"] = erase
		return drive
	}
	status := func(step string, drives ...any) map[string]any {
		status := map[string]any{"storage": map[string]any{"drives": drives}}
		if step != "" {
			status["release"] = map[string]any{"erase": map[string]any{"step": step}}
		}
		return status
	}
	valid := status("Erasing",
		erasing(map[string]any{"state": "Erasing", "percent": int64(42), "startedAt": "2026-12-28T15:02:11Z"}),
		storageDrive("disk-1", false))
	if errs := validateObject(t, crd, machineWithStatus(valid), nil); len(errs) > 0 {
		t.Fatalf("valid erase rejected: %v", errs.ToAggregate())
	}
	for _, state := range []string{"Pending", "Erased", "Failed"} {
		if errs := validateObject(t, crd, machineWithStatus(status("Verifying", erasing(map[string]any{"state": state}))), nil); len(errs) > 0 {
			t.Errorf("%s rejected: %v", state, errs.ToAggregate())
		}
	}
	for name, object := range map[string]map[string]any{
		"an unknown state":      status("", erasing(map[string]any{"state": "Complete"})),
		"no state":              status("", erasing(map[string]any{"percent": int64(5)})),
		"over 100 percent":      status("", erasing(map[string]any{"state": "Erasing", "percent": int64(101)})),
		"a negative percent":    status("", erasing(map[string]any{"state": "Erasing", "percent": int64(-1)})),
		"a wipe step":           status("BMCErasing", storageDrive("disk-0", false)),
		"an erase with no step": {"release": map[string]any{"erase": map[string]any{}}},
	} {
		if errs := validateObject(t, crd, machineWithStatus(object), nil); len(errs) == 0 {
			t.Errorf("%s accepted", name)
		}
	}

	leaky := machineWithStatus(status("", erasing(map[string]any{"state": "Erasing", "serialNumber": "SYNTH0000000001", "method": "Overwrite", "verifiedPercent": int64(3)})))
	structural, err := structuralschema.NewStructural(internalSchema(t, crd))
	if err != nil {
		t.Fatal(err)
	}
	pruning.Prune(leaky, structural, true)
	kept := leaky["status"].(map[string]any)["storage"].(map[string]any)["drives"].([]any)[0].(map[string]any)["erase"].(map[string]any)
	if len(kept) != 1 || kept["state"] != "Erasing" {
		t.Fatalf("pruned erase = %v", kept)
	}
}

// The drive summary holds at most one boot drive, and keeps no field that
// names the physical drive.
func TestMachineStorageSchema(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	valid := machineWithStatus(map[string]any{"storage": map[string]any{"drives": []any{storageDrive("disk-0", true), storageDrive("disk-1", false)}}})
	if errs := validateObject(t, crd, valid, nil); len(errs) > 0 {
		t.Fatalf("valid storage rejected: %v", errs.ToAggregate())
	}
	badType := storageDrive("disk-1", false)
	badType["type"] = "Tape"
	for name, drives := range map[string][]any{
		"two boot drives": {storageDrive("disk-0", true), storageDrive("disk-1", true)},
		"physical name":   {storageDrive("nvme0n1", false)},
		"unknown type":    {badType},
	} {
		if errs := validateObject(t, crd, machineWithStatus(map[string]any{"storage": map[string]any{"drives": drives}}), nil); len(errs) == 0 {
			t.Errorf("%s accepted", name)
		}
	}

	leaky := storageDrive("disk-0", true)
	leaky["serialNumber"], leaky["model"], leaky["bayLabel"] = "SYNTH0000000001", "EXAMPLE-MODEL", "Front 0"
	object := machineWithStatus(map[string]any{"storage": map[string]any{"drives": []any{leaky}}})
	structural, err := structuralschema.NewStructural(internalSchema(t, crd))
	if err != nil {
		t.Fatal(err)
	}
	pruning.Prune(object, structural, true)
	kept := object["status"].(map[string]any)["storage"].(map[string]any)["drives"].([]any)[0].(map[string]any)
	if len(kept) != 4 || kept["serialNumber"] != nil || kept["model"] != nil || kept["bayLabel"] != nil {
		t.Fatalf("pruned drive = %v", kept)
	}
}
