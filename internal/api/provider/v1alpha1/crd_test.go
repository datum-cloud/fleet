package v1alpha1

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/yaml"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
)

func loadCRDs(t *testing.T) map[string]*extensionsv1.CustomResourceDefinition {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "config", "base", "crd", "provider.metal.datumapis.com.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	crds := map[string]*extensionsv1.CustomResourceDefinition{}
	for {
		var crd extensionsv1.CustomResourceDefinition
		if err := decoder.Decode(&crd); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if crd.Name != "" {
			copy := crd
			crds[crd.Name] = &copy
		}
	}
	return crds
}

func TestProviderCRDsPassAPIServerDefinitionValidation(t *testing.T) {
	crds := loadCRDs(t)
	for _, name := range []string{"machineofferings.provider.metal.datumapis.com", "machineofferingassignments.provider.metal.datumapis.com"} {
		crd, ok := crds[name]
		if !ok {
			t.Fatalf("%s is missing", name)
		}
		if crd.Spec.Group != GroupVersion.Group || crd.Spec.Scope != extensionsv1.ClusterScoped || crd.Annotations["discovery.miloapis.com/parent-contexts"] != "Project" {
			t.Fatalf("%s: group %s scope %s", name, crd.Spec.Group, crd.Spec.Scope)
		}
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

func validateObject(t *testing.T, crd *extensionsv1.CustomResourceDefinition, object, old map[string]any) field.ErrorList {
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
	celErrs, _ := cel.NewValidator(structural, true, celconfig.PerCallLimit).Validate(context.Background(), nil, structural, object, old, celconfig.RuntimeCELCostBudget)
	return append(errs, celErrs...)
}

func assignmentObject(offering string, profiles, audience map[string]any, state string) map[string]any {
	spec := map[string]any{"machineOfferingRef": map[string]any{"name": offering}, "audience": audience, "state": state}
	if profiles != nil {
		spec["profiles"] = profiles
	}
	return map[string]any{"apiVersion": "provider.metal.datumapis.com/v1alpha1", "kind": "MachineOfferingAssignment", "metadata": map[string]any{"name": "grant"}, "spec": spec}
}

func TestAssignmentSchema(t *testing.T) {
	crd := loadCRDs(t)["machineofferingassignments.provider.metal.datumapis.com"]
	entitled := map[string]any{"entitledProjects": map[string]any{"enabled": true}}
	project := func(name string) map[string]any { return map[string]any{"projectRef": map[string]any{"name": name}} }
	list := func(names ...string) []any {
		var out []any
		for _, n := range names {
			out = append(out, map[string]any{"name": n})
		}
		return out
	}
	selected := func(names ...string) map[string]any {
		p := map[string]any{"mode": "Selected"}
		if names != nil {
			p["allowedProfiles"] = list(names...)
		}
		return p
	}
	tooMany := make([]string, 33)
	for i := range tooMany {
		tooMany[i] = strings.Repeat("p", i+1)
	}
	for _, test := range []struct {
		name        string
		object, old map[string]any
		allowed     bool
	}{
		{"entitled, profiles omitted", assignmentObject("standard", nil, entitled, "Active"), nil, true},
		{"one project, AllSupported", assignmentObject("standard", map[string]any{"mode": "AllSupported"}, project("consumer-a"), "Active"), nil, true},
		{"Selected with profiles", assignmentObject("standard", selected("small", "large"), entitled, "Suspended"), nil, true},
		{"Selected without profiles", assignmentObject("standard", selected(), entitled, "Active"), nil, false},
		{"Selected with an empty list", assignmentObject("standard", map[string]any{"mode": "Selected", "allowedProfiles": []any{}}, entitled, "Active"), nil, false},
		{"Selected with duplicates", assignmentObject("standard", selected("small", "small"), entitled, "Active"), nil, false},
		{"Selected over the bound", assignmentObject("standard", selected(tooMany...), entitled, "Active"), nil, false},
		{"AllSupported with a list", assignmentObject("standard", map[string]any{"mode": "AllSupported", "allowedProfiles": list("small")}, entitled, "Active"), nil, false},
		{"an unknown mode", assignmentObject("standard", map[string]any{"mode": "Some"}, entitled, "Active"), nil, false},
		{"both audiences", assignmentObject("standard", nil, map[string]any{"entitledProjects": map[string]any{"enabled": true}, "projectRef": map[string]any{"name": "consumer-a"}}, "Active"), nil, false},
		{"no audience", assignmentObject("standard", nil, map[string]any{}, "Active"), nil, false},
		{"entitled disabled", assignmentObject("standard", nil, map[string]any{"entitledProjects": map[string]any{"enabled": false}}, "Active"), nil, false},
		{"an unknown state", assignmentObject("standard", nil, entitled, "Paused"), nil, false},
		{"no offering", assignmentObject("", nil, entitled, "Active"), nil, false},
		{"suspending", assignmentObject("standard", nil, entitled, "Suspended"), assignmentObject("standard", nil, entitled, "Active"), true},
		{"changing profiles", assignmentObject("standard", selected("small"), entitled, "Active"), assignmentObject("standard", nil, entitled, "Active"), true},
		{"repointing the offering", assignmentObject("premium", nil, entitled, "Active"), assignmentObject("standard", nil, entitled, "Active"), false},
		{"changing the audience", assignmentObject("standard", nil, project("consumer-a"), "Active"), assignmentObject("standard", nil, entitled, "Active"), false},
		{"changing the project", assignmentObject("standard", nil, project("consumer-b"), "Active"), assignmentObject("standard", nil, project("consumer-a"), "Active"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, test.object, test.old); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

// The offering status lists each reservation grant once, with a known
// publication state and reason.
func TestOfferingStatusSchema(t *testing.T) {
	crd := loadCRDs(t)["machineofferings.provider.metal.datumapis.com"]
	version := crd.Spec.Versions[0]
	if version.Subresources == nil || version.Subresources.Status == nil {
		t.Fatal("offering status is not a subresource, so a spec writer could write it")
	}
	offering := func(reservations ...any) map[string]any {
		return map[string]any{"apiVersion": "provider.metal.datumapis.com/v1alpha1", "kind": "MachineOffering", "metadata": map[string]any{"name": "standard"},
			"spec":   map[string]any{"profilePolicy": map[string]any{}, "capacity": map[string]any{"machineCapacities": map[string]any{"namespace": "fleet-provider"}, "reservedOnly": true}},
			"status": map[string]any{"observedGeneration": int64(1), "reservations": reservations}}
	}
	grant := func(project, published, reason string) map[string]any {
		return map[string]any{"project": project, "published": published, "reason": reason}
	}
	for _, test := range []struct {
		name    string
		object  map[string]any
		allowed bool
	}{
		{"published and pending", offering(grant("consumer-a", "True", "Published"), grant("consumer-b", "False", "PublicationPending")), true},
		{"not engaged and unknown", offering(grant("consumer-a", "False", "NotEngaged"), grant("consumer-b", "Unknown", "DeliveryUnknown")), true},
		{"a project twice", offering(grant("consumer-a", "True", "Published"), grant("consumer-a", "False", "PublicationPending")), false},
		{"an unknown reason", offering(grant("consumer-a", "True", "Granted")), false},
		{"an unknown state", offering(grant("consumer-a", "Yes", "Published")), false},
		{"no project", offering(grant("", "True", "Published")), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, test.object, nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

func TestOfferingSchema(t *testing.T) {
	crd := loadCRDs(t)["machineofferings.provider.metal.datumapis.com"]
	offering := func(spec map[string]any) map[string]any {
		return map[string]any{"apiVersion": "provider.metal.datumapis.com/v1alpha1", "kind": "MachineOffering", "metadata": map[string]any{"name": "standard"}, "spec": spec}
	}
	capacity := map[string]any{"machineCapacities": map[string]any{"namespace": "fleet-provider", "selector": map[string]any{"matchLabels": map[string]any{"pool": "example"}}}}
	reservedOnly := map[string]any{"machineCapacities": capacity["machineCapacities"], "reservedOnly": true}
	policy := map[string]any{"allowedProfiles": []any{map[string]any{"name": "small"}}, "customProfiles": map[string]any{"enabled": true}}
	for _, test := range []struct {
		name    string
		spec    map[string]any
		allowed bool
	}{
		{"complete", map[string]any{"profilePolicy": policy, "access": map[string]any{"powerControl": true, "consoleModes": []any{"Serial"}}, "capacity": capacity}, true},
		{"reserved only", map[string]any{"profilePolicy": policy, "capacity": reservedOnly}, true},
		{"reserved only is a boolean", map[string]any{"profilePolicy": policy, "capacity": map[string]any{"machineCapacities": capacity["machineCapacities"], "reservedOnly": "yes"}}, false},
		{"without capacity", map[string]any{"profilePolicy": policy}, false},
		{"without a capacity namespace", map[string]any{"profilePolicy": policy, "capacity": map[string]any{"machineCapacities": map[string]any{}}}, false},
		{"duplicate profiles", map[string]any{"profilePolicy": map[string]any{"allowedProfiles": []any{map[string]any{"name": "small"}, map[string]any{"name": "small"}}}, "capacity": capacity}, false},
		{"observe sessions without power control", map[string]any{"profilePolicy": policy, "access": map[string]any{"managementSessionProfiles": []any{"Observe"}}, "capacity": capacity}, true},
		{"every session profile with power control", map[string]any{"profilePolicy": policy, "access": map[string]any{"powerControl": true, "managementSessionProfiles": []any{"Observe", "Power", "Boot"}}, "capacity": capacity}, true},
		{"power sessions without power control", map[string]any{"profilePolicy": policy, "access": map[string]any{"managementSessionProfiles": []any{"Observe", "Power"}}, "capacity": capacity}, false},
		{"boot sessions with power control off", map[string]any{"profilePolicy": policy, "access": map[string]any{"powerControl": false, "managementSessionProfiles": []any{"Boot"}}, "capacity": capacity}, false},
		{"an unknown session profile", map[string]any{"profilePolicy": policy, "access": map[string]any{"powerControl": true, "managementSessionProfiles": []any{"Admin"}}, "capacity": capacity}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if errs := validateObject(t, crd, offering(test.spec), nil); (len(errs) == 0) != test.allowed {
				t.Fatalf("allowed = %v, errors: %v", len(errs) == 0, errs)
			}
		})
	}
}

type role struct {
	Metadata struct{ Name string } `json:"metadata"`
	Spec     struct {
		Inherited []struct{ Name string } `json:"inheritedRoles"`
		Included  []string                `json:"includedPermissions"`
	} `json:"spec"`
}

func roles(t *testing.T) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "config", "components", "iam", "roles", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	raw := map[string]role{}
	for _, file := range files {
		if filepath.Base(file) == "kustomization.yaml" {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
		for {
			var r role
			if err := decoder.Decode(&r); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			raw[r.Metadata.Name] = r
		}
	}
	var resolve func(string, map[string]bool) []string
	resolve = func(name string, seen map[string]bool) []string {
		if seen[name] {
			return nil
		}
		seen[name] = true
		r, ok := raw[name]
		if !ok {
			t.Fatalf("role %s is inherited but not defined", name)
		}
		out := slices.Clone(r.Spec.Included)
		for _, parent := range r.Spec.Inherited {
			out = append(out, resolve(parent.Name, seen)...)
		}
		return out
	}
	out := map[string][]string{}
	for name := range raw {
		out[name] = resolve(name, map[string]bool{})
	}
	return out
}

// Consumers hold no permission on the provider group; the provider defines
// offerings and grants; the viewer only reads; only Fleet writes assignment
// status; and no one but the publisher's controller writes consumer classes.
func TestProviderGroupPermissions(t *testing.T) {
	all := roles(t)
	group := GroupVersion.Group + "/"
	for _, name := range []string{"metal.datumapis.com-viewer", "metal.datumapis.com-claimant", "metal.datumapis.com-consumer"} {
		permissions, ok := all[name]
		if !ok {
			t.Fatalf("role %s is missing", name)
		}
		for _, permission := range permissions {
			if strings.HasPrefix(permission, group) {
				t.Errorf("consumer role %s holds %s", name, permission)
			}
			if verb, ok := strings.CutPrefix(permission, "metal.datumapis.com/machineclasses."); ok && !slices.Contains([]string{"list", "get", "watch", "use"}, verb) {
				t.Errorf("consumer role %s holds %s", name, permission)
			}
		}
	}
	for _, kind := range []string{"machineofferings", "machineofferingassignments"} {
		for _, verb := range []string{"list", "get", "watch", "create", "update", "patch", "delete"} {
			if !slices.Contains(all["metal.datumapis.com-provider"], group+kind+"."+verb) {
				t.Errorf("the provider cannot %s %s", verb, kind)
			}
		}
	}
	for _, permission := range all["metal.datumapis.com-provider-viewer"] {
		if verb := permission[strings.LastIndex(permission, ".")+1:]; !slices.Contains([]string{"list", "get", "watch"}, verb) {
			t.Errorf("the provider viewer holds %s", permission)
		}
	}
	if slices.Contains(all["metal.datumapis.com-provider"], group+"machineofferingassignments.updateStatus") {
		t.Error("a provider person can write assignment status")
	}
	if !slices.Contains(all["metal.datumapis.com-controller"], group+"machineofferingassignments.updateStatus") {
		t.Error("Fleet cannot write assignment status")
	}
	if slices.Contains(all["metal.datumapis.com-provider"], group+"machineofferings.updateStatus") {
		t.Error("a provider person can write offering status")
	}
	if !slices.Contains(all["metal.datumapis.com-controller"], group+"machineofferings.updateStatus") {
		t.Error("Fleet cannot write offering status")
	}
	// Publication follows reservations and the Machines that hold reserved
	// servers, so whoever publishes must read and watch the provider's
	// capacity and allocations.
	for _, name := range []string{"metal.datumapis.com-controller", "metal.datumapis.com-publisher"} {
		for _, verb := range []string{"list", "get", "watch"} {
			for _, resource := range []string{"machinecapacities", "machineallocations"} {
				if !slices.Contains(all[name], "metal.datumapis.com/"+resource+"."+verb) {
					t.Errorf("%s cannot %s %s", name, verb, resource)
				}
			}
		}
	}
	if slices.Contains(all["metal.datumapis.com-provider"], "metal.datumapis.com/machineclasses.create") {
		t.Error("a provider person can define a MachineClass directly")
	}
	for _, permission := range all["metal.datumapis.com-provider"] {
		if verb, ok := strings.CutPrefix(permission, "metal.datumapis.com/machineallocations."); ok && !slices.Contains([]string{"list", "get", "watch"}, verb) {
			t.Errorf("a provider person holds %s", permission)
		}
	}
	for _, verb := range []string{"list", "get", "watch"} {
		if !slices.Contains(all["metal.datumapis.com-provider"], "metal.datumapis.com/machineallocations."+verb) {
			t.Errorf("the provider cannot %s machineallocations", verb)
		}
	}
}
