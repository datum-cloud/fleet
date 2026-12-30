package v1alpha1

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apimachinery/pkg/util/yaml"
)

var (
	configRoot    = filepath.Join("..", "..", "..", "..", "config")
	componentRoot = filepath.Join(configRoot, "components", "device-operations")
	// steppedKinds are the kinds that declare steps, with them.
	steppedKinds   = map[string][]DeclaredStep{"DeviceInstallation": InstallSteps, "DeviceWipe": WipeSteps, "DeviceCommissioning": CommissioningSteps}
	operationKinds = []string{"DeviceInstallation", "DeviceWipe", "DevicePowerOperation", "DeviceCommissioning", "DeviceDiskWipe", "DeviceBMCReset", "DeviceManagementSession"}
	// stoppableKinds may change one spec field, the stop request, from false
	// to true. Every other field is immutable.
	stoppableKinds = map[string]string{
		"DeviceManagementSession": "self.creator == oldSelf.creator && self.deviceRef == oldSelf.deviceRef && self.authority == oldSelf.authority && self.sequence == oldSelf.sequence && self.profile == oldSelf.profile && self.clientPublicKey == oldSelf.clientPublicKey && self.ttl == oldSelf.ttl",
	}
	// planKinds are staff records, not operations: an immutable spec with a
	// creator, and no status.
	planKinds = []string{"DeviceCommissioningPlan", "DeviceCommissioningPlanApproval"}
	// requestKinds are staff requests that custody never admits: an
	// immutable spec with the operation envelope, and a status only the
	// release controller writes.
	requestKinds = []string{"DeviceReleaseRecovery", "DeviceWipeRequest"}
)

func decodeAll[T any](t *testing.T, path string) []T {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var out []T
	for {
		var item T
		if err := decoder.Decode(&item); err == io.EOF {
			return out
		} else if err != nil {
			t.Fatal(err)
		}
		out = append(out, item)
	}
}

func decodeDir[T any](t *testing.T, dir string) []T {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var out []T
	for _, file := range files {
		if filepath.Base(file) != "kustomization.yaml" {
			out = append(out, decodeAll[T](t, file)...)
		}
	}
	return out
}

func loadCRDs(t *testing.T) map[string]*extensionsv1.CustomResourceDefinition {
	t.Helper()
	out := map[string]*extensionsv1.CustomResourceDefinition{}
	for _, crd := range decodeDir[extensionsv1.CustomResourceDefinition](t, filepath.Join(componentRoot, "crds")) {
		copied := crd
		out[crd.Spec.Names.Kind] = &copied
	}
	return out
}

func TestCRDContract(t *testing.T) {
	crds := loadCRDs(t)
	if len(crds) != 5+len(operationKinds)+len(planKinds)+len(requestKinds) || crds["DeviceCustody"] == nil || crds["CleaningPolicy"] == nil || crds["SealedPayload"] == nil || crds["ServerStatus"] == nil || crds["AssetNote"] == nil {
		t.Fatalf("got %d CRDs, want DeviceCustody, CleaningPolicy, SealedPayload, ServerStatus, AssetNote, the operation kinds, the plan kinds and the request kinds", len(crds))
	}
	for kind, crd := range crds {
		version := crd.Spec.Versions[0]
		if crd.Spec.Group != GroupVersion.Group || crd.Name != crd.Spec.Names.Plural+"."+GroupVersion.Group || crd.Spec.Scope != extensionsv1.NamespaceScoped || len(crd.Spec.Versions) != 1 || version.Name != GroupVersion.Version || !version.Served || !version.Storage {
			t.Fatalf("%s identity", kind)
		}
		if crd.Annotations["discovery.miloapis.com/parent-contexts"] != "Project" {
			t.Fatalf("%s must be served only in Milo project control planes", kind)
		}
		properties := version.Schema.OpenAPIV3Schema.Properties
		if kind == "SealedPayload" {
			// The sealed store has no status, and its spec never changes.
			spec := properties["spec"]
			if version.Subresources != nil || len(spec.XValidations) == 0 || spec.XValidations[0].Rule != "self == oldSelf" {
				t.Fatal("SealedPayload must be immutable and have no status")
			}
		} else if kind == "ServerStatus" {
			// A derived summary: everything is in status, no spec, and no
			// status subresource, because only the projector writes it.
			if version.Subresources != nil || properties["spec"].Type != "" || len(properties["status"].Properties) == 0 {
				t.Fatal("ServerStatus is a status-only summary with no subresource")
			}
		} else if kind == "DeviceCustody" {
			// Custody keeps its fields in spec, like a Lease.
			if version.Subresources != nil || len(properties["status"].Properties) != 0 {
				t.Fatal("DeviceCustody has no status")
			}
		} else if kind == "CleaningPolicy" {
			spec := properties["spec"]
			if version.Subresources != nil || len(properties["status"].Properties) != 0 || len(spec.XValidations) != 1 || spec.XValidations[0].Rule != "self == oldSelf" {
				t.Fatal("CleaningPolicy requires an immutable spec and no status")
			}
		} else if kind == "AssetNote" {
			// A note is an immutable record with an author and no status.
			spec := properties["spec"]
			if version.Subresources != nil || len(properties["status"].Properties) != 0 || !slices.Contains(spec.Required, "author") {
				t.Fatal("AssetNote is a record with an author and no status")
			}
			if len(spec.XValidations) == 0 || spec.XValidations[0].Rule != "self == oldSelf" {
				t.Fatal("AssetNote spec must be immutable")
			}
		} else if slices.Contains(planKinds, kind) {
			spec := properties["spec"]
			if version.Subresources != nil || len(properties["status"].Properties) != 0 || !slices.Contains(spec.Required, "creator") {
				t.Fatalf("%s is a record with a creator and no status", kind)
			}
			if len(spec.XValidations) == 0 || spec.XValidations[0].Rule != "self == oldSelf" {
				t.Fatalf("%s spec must be immutable", kind)
			}
		} else {
			if version.Subresources == nil || version.Subresources.Status == nil {
				t.Fatalf("%s status must be a subresource, written only by the coordinator", kind)
			}
			spec := properties["spec"]
			if !slices.Contains(spec.Required, "creator") || !slices.Contains(spec.Required, "deviceRef") || !slices.Contains(spec.Required, "authority") {
				t.Fatalf("%s must carry the operation envelope", kind)
			}
			immutable := "self == oldSelf"
			if rule, ok := stoppableKinds[kind]; ok {
				immutable = rule
				// Every spec property but the stop request is compared.
				for field := range spec.Properties {
					if field != "stopRequested" && !strings.Contains(rule, "self."+field+" == oldSelf."+field) {
						t.Fatalf("%s spec.%s is not immutable", kind, field)
					}
				}
				if len(spec.XValidations) < 2 || spec.XValidations[1].Rule != "!(has(oldSelf.stopRequested) && oldSelf.stopRequested) || (has(self.stopRequested) && self.stopRequested)" {
					t.Fatalf("%s stopRequested must change only from false to true", kind)
				}
			}
			if len(spec.XValidations) == 0 || spec.XValidations[0].Rule != immutable {
				t.Fatalf("%s spec must be immutable", kind)
			}
		}
		defaulted := crd.DeepCopy()
		extensionsv1.SetObjectDefaults_CustomResourceDefinition(defaulted)
		defaulted.Status.StoredVersions = []string{GroupVersion.Version}
		var internal apiextensions.CustomResourceDefinition
		if err := extensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(defaulted, &internal, nil); err != nil {
			t.Fatal(err)
		}
		if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &internal); len(errs) > 0 {
			t.Fatalf("%s: %v", kind, errs.ToAggregate())
		}
	}
	// Bootstrap is an opaque reference and a digest, never a payload.
	bootstrap := crds["DeviceInstallation"].Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["bootstrap"]
	if len(bootstrap.Properties) != 2 || bootstrap.Properties["ref"].Type != "string" || bootstrap.Properties["digest"].Pattern == "" {
		t.Fatalf("bootstrap = %+v", bootstrap.Properties)
	}
	// A bootstrap Secret is named, with an optional pin of the same form, and
	// never carried.
	secretRef := crds["DeviceInstallation"].Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["bootstrapSecretRef"]
	if len(secretRef.Properties) != 2 || secretRef.Properties["name"].Pattern == "" || secretRef.Properties["digest"].Pattern != bootstrap.Properties["digest"].Pattern || !slices.Equal(secretRef.Required, []string{"name"}) {
		t.Fatalf("bootstrapSecretRef = %+v", secretRef)
	}
	// Every operation kind repeats the same envelope and shared status, so a
	// field the coordinator writes, such as status.admission, is never pruned
	// from one kind.
	reference := crds["DeviceWipe"].Spec.Versions[0].Schema.OpenAPIV3Schema
	// Power and management sessions change no disk and record no outcome.
	outcomeKinds := map[string]bool{"DeviceInstallation": true, "DeviceWipe": true, "DeviceCommissioning": true, "DeviceDiskWipe": true, "DeviceBMCReset": true}
	for _, kind := range operationKinds {
		schema := crds[kind].Spec.Versions[0].Schema.OpenAPIV3Schema
		for _, field := range []string{"creator", "deviceRef", "authority"} {
			if !reflect.DeepEqual(schema.Properties["spec"].Properties[field], reference.Properties["spec"].Properties[field]) {
				t.Fatalf("%s spec.%s differs from the shared envelope", kind, field)
			}
		}
		for field, want := range reference.Properties["status"].Properties {
			got, ok := schema.Properties["status"].Properties[field]
			// Evidence is typed per kind, and only a kind that reports steps
			// carries progress and the step record, with its own steps.
			if field == "outcome" && !outcomeKinds[kind] {
				if ok {
					t.Fatalf("%s status.outcome present; only an operation with an outcome records one", kind)
				}
				continue
			}
			if field != "evidence" && field != "progress" && field != "steps" && field != "omittedSteps" && (!ok || !reflect.DeepEqual(got, want)) {
				t.Fatalf("%s status.%s differs from the shared status", kind, field)
			}
		}
		declared, reports := steppedKinds[kind]
		for _, field := range []string{"progress", "steps", "omittedSteps"} {
			if _, present := schema.Properties["status"].Properties[field]; present != reports {
				t.Fatalf("%s status.%s present = %t; only a kind that declares steps keeps it", kind, field, present)
			}
		}
		if !reports {
			continue
		}
		// The steps the CRD takes are the ones the site and coordinator use.
		status := schema.Properties["status"].Properties
		for name, enum := range map[string][]extensionsv1.JSON{"progress.step": status["progress"].Properties["step"].Enum, "steps.step": status["steps"].Items.Schema.Properties["step"].Enum} {
			var got []string
			for _, value := range enum {
				var step string
				if err := json.Unmarshal(value.Raw, &step); err != nil {
					t.Fatal(err)
				}
				got = append(got, step)
			}
			if !slices.Equal(got, StepNames(declared)) {
				t.Fatalf("%s %s = %v, want %v", kind, name, got, StepNames(declared))
			}
		}
		if items := status["steps"].MaxItems; items == nil || *items != MaxOperationSteps {
			t.Fatalf("%s status.steps maxItems = %v, want %d", kind, items, MaxOperationSteps)
		}
		if _, drives := status["progress"].Properties["drives"]; drives != (kind == "DeviceWipe") {
			t.Fatalf("%s progress.drives present = %t; only a wipe reports drives", kind, drives)
		}
	}
	// Every waiting reason is one the CRD takes.
	var reasons []WaitingReason
	for _, value := range reference.Properties["status"].Properties["waiting"].Properties["reason"].Enum {
		var reason WaitingReason
		if err := json.Unmarshal(value.Raw, &reason); err != nil {
			t.Fatal(err)
		}
		reasons = append(reasons, reason)
	}
	if !slices.Equal(reasons, WaitingReasons) {
		t.Fatalf("waiting reasons = %v, want %v", reasons, WaitingReasons)
	}
	// Power evidence is typed, so the API server prunes anything else.
	power := crds["DevicePowerOperation"].Spec.Versions[0].Schema.OpenAPIV3Schema
	evidence := power.Properties["status"].Properties["evidence"]
	if evidence.XPreserveUnknownFields != nil || len(evidence.Properties) != 3 || len(evidence.Properties["power"].Properties) != 2 || len(evidence.Properties["resetEvidence"].Enum) != 2 {
		t.Fatalf("power evidence = %+v", evidence)
	}
	rules := map[string]bool{}
	for _, rule := range power.Properties["spec"].XValidations {
		rules[rule.Rule] = true
	}
	if !rules["has(self.authority.serviceRequest) == has(self.expectedSystemUUID)"] || !rules["has(self.authority.allocationRef) == has(self.machineGeneration)"] {
		t.Fatalf("power spec rules = %v", power.Properties["spec"].XValidations)
	}
}

type protectedResource struct {
	Metadata struct{ Name string } `json:"metadata"`
	Spec     struct {
		ServiceRef  struct{ Name string } `json:"serviceRef"`
		Kind        string                `json:"kind"`
		Plural      string                `json:"plural"`
		Permissions []string              `json:"permissions"`
		Subresource []struct {
			Name        string   `json:"name"`
			Permissions []string `json:"permissions"`
		} `json:"subresources"`
	} `json:"spec"`
}

type role struct {
	Metadata struct{ Name string } `json:"metadata"`
	Spec     struct {
		Inherited []struct{ Name string } `json:"inheritedRoles"`
		Included  []string                `json:"includedPermissions"`
	} `json:"spec"`
}

// declared returns every permission the ProtectedResources in dir declare.
func declared(t *testing.T, dir string, into map[string]bool) {
	t.Helper()
	for _, resource := range decodeDir[protectedResource](t, dir) {
		for _, verb := range resource.Spec.Permissions {
			into[resource.Spec.ServiceRef.Name+"/"+resource.Spec.Plural+"."+verb] = true
		}
		for _, sub := range resource.Spec.Subresource {
			for _, verb := range sub.Permissions {
				into[resource.Spec.ServiceRef.Name+"/"+resource.Spec.Plural+"/"+sub.Name+"."+verb] = true
			}
		}
	}
}

func TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets(t *testing.T) {
	crds := loadCRDs(t)
	resources := decodeDir[protectedResource](t, filepath.Join(componentRoot, "protected-resources"))
	if len(resources) != len(crds) {
		t.Fatalf("%d ProtectedResources for %d CRDs", len(resources), len(crds))
	}
	for _, resource := range resources {
		crd := crds[resource.Spec.Kind]
		if crd == nil || resource.Spec.ServiceRef.Name != GroupVersion.Group || resource.Spec.Plural != crd.Spec.Names.Plural || resource.Metadata.Name != GroupVersion.Group+"-"+crd.Spec.Names.Singular {
			t.Fatalf("ProtectedResource %s does not match a CRD", resource.Metadata.Name)
		}
	}
	permissions := map[string]bool{}
	declared(t, filepath.Join(componentRoot, "protected-resources"), permissions)
	declared(t, filepath.Join(configRoot, "components", "inventory", "protected-resources"), permissions)
	declared(t, filepath.Join(configRoot, "components", "iam", "protected-resources"), permissions)
	// Milo declares Secrets. The coordinator reads one by name to resolve a
	// staff installation's bootstrap Secret. The bootstrap reader role holds
	// that permission alone, and the coordinator role still holds it too.
	const secretRead = "core.miloapis.com/secrets.get"
	permissions[secretRead] = true
	// Milo declares Namespaces too. The plan guard reads one by name, to let
	// the contents of a namespace that is being deleted go.
	const namespaceRead = "core.miloapis.com/namespaces.get"
	permissions[namespaceRead] = true
	// Milo declares Events. The coordinator records one at each step of a
	// wipe and when it ends, and reads it by name first.
	permissions["core.miloapis.com/events.create"] = true
	permissions["core.miloapis.com/events.get"] = true
	roles := map[string]role{}
	for _, r := range decodeDir[role](t, filepath.Join(componentRoot, "roles")) {
		roles[r.Metadata.Name] = r
		for _, permission := range r.Spec.Included {
			if !permissions[permission] {
				t.Fatalf("%s grants undeclared permission %s", r.Metadata.Name, permission)
			}
		}
	}
	p := func(resource string, verbs ...string) []string {
		var out []string
		for _, verb := range verbs {
			out = append(out, resource+"."+verb)
		}
		return out
	}
	group := GroupVersion.Group + "/"
	read := []string{"get", "list", "watch"}
	want := map[string][]string{
		"fleet.datumapis.com-cleaning-policy-admin": p(group+"cleaningpolicies", "create", "get", "list", "watch", "delete"),
		"fleet.datumapis.com-device-operations-viewer": slices.Concat(p(group+"cleaningpolicies", read...), p(group+"devicecustodies", read...), p(group+"deviceinstallations", read...), p(group+"devicewipes", read...), p(group+"devicepoweroperations", read...),
			p(group+"devicecommissionings", read...), p(group+"devicecommissioningplans", read...), p(group+"devicecommissioningplanapprovals", read...),
			p(group+"devicediskwipes", read...), p(group+"devicebmcresets", read...), p(group+"devicemanagementsessions", read...), p(group+"devicereleaserecoveries", read...), p(group+"devicewiperequests", read...)),
		// Notes have a reader of their own: the device operations viewer, and
		// every operator that inherits it, does not read them. No role updates
		// or patches a note: its spec is immutable. Only the admin deletes one.
		"fleet.datumapis.com-asset-note-viewer":                  p(group+"assetnotes", read...),
		"fleet.datumapis.com-asset-note-author":                  p(group+"assetnotes", "create"),
		"fleet.datumapis.com-asset-note-admin":                   p(group+"assetnotes", "create", "delete"),
		"fleet.datumapis.com-device-commissioning-operator":      p(group+"devicecommissionings", "create"),
		"fleet.datumapis.com-device-commissioning-plan-author":   p(group+"devicecommissioningplans", "create", "delete"),
		"fleet.datumapis.com-device-commissioning-plan-approver": p(group+"devicecommissioningplanapprovals", "create", "delete"),
		"fleet.datumapis.com-device-power-operator":              p(group+"devicepoweroperations", "create"),
		"fleet.datumapis.com-device-power-requester":             slices.Concat(p(group+"devicepoweroperations", "create", "get", "list", "watch"), p(group+"devicecustodies", read...)),
		"fleet.datumapis.com-device-installation-requester": slices.Concat(p(group+"cleaningpolicies", "get"), p(group+"sealedpayloads", "create"), p(group+"deviceinstallations", "create", "get", "list", "watch"), p(group+"devicecustodies", read...),
			p(group+"devices", read...), p(group+"devicecommissionings", read...), p(group+"devicecommissioningplans", read...), p(group+"devicecommissioningplanapprovals", read...)),
		"fleet.datumapis.com-capacity-projector": slices.Concat(p(group+"cleaningpolicies", "get"), p(group+"deviceclaims", "get"), p("metal.datumapis.com/machinecapacities", "get", "list", "watch", "updateStatus"), []string{"metal.datumapis.com/machinecapacities/status.update"}, p("metal.datumapis.com/machineallocations", read...), p(group+"devices", read...), p(group+"devicecustodies", read...), p(group+"devicereleaserecoveries", "list", "watch"),
			p(group+"devicecommissionings", read...), p(group+"devicecommissioningplans", read...), p(group+"devicecommissioningplanapprovals", read...),
			p(group+"devicetypes", read...), p(group+"serverstatuses", "get", "list", "watch", "create", "update", "delete")),
		"fleet.datumapis.com-commissioning-plan-guard": {group + "devices.list", group + "devicecommissioningplans.list", group + "devicecommissionings.list", "metal.datumapis.com/machineallocations.list", namespaceRead},
		"fleet.datumapis.com-server-status-viewer":     p(group+"serverstatuses", read...),
		"fleet.datumapis.com-device-wipe-requester": slices.Concat(p(group+"devicewipes", "create", "get", "list", "watch"), p(group+"devicebmcresets", "create"), p(group+"devicecustodies", read...),
			p(group+"devicereleaserecoveries", "get", "list", "watch", "update", "updateStatus"), []string{group + "devicereleaserecoveries/status.update"},
			p(group+"devicewiperequests", "get", "list", "watch", "updateStatus"), []string{group + "devicewiperequests/status.update"}),
		"fleet.datumapis.com-device-release-recovery-operator": p(group+"devicereleaserecoveries", "create"),
		"fleet.datumapis.com-device-wipe-request-operator":     p(group+"devicewiperequests", "create"),
		"fleet.datumapis.com-device-disk-wipe-operator":        p(group+"devicediskwipes", "create"),
		"fleet.datumapis.com-device-bmc-reset-operator":        p(group+"devicebmcresets", "create"),
		"fleet.datumapis.com-device-session-requester":         slices.Concat(p(group+"devicemanagementsessions", "create", "get", "list", "watch", "update", "patch"), p(group+"devicecustodies", read...)),
		"fleet.datumapis.com-device-bootstrap-reader":          {secretRead},
		"fleet.datumapis.com-discovery-refresh-reader":         p(group+"deviceinstallations", read...),
		"fleet.datumapis.com-discovery-power-refresh-reader":   p(group+"devicecustodies", read...),
	}
	coordinator := slices.Concat(p(group+"sealedpayloads", "get", "list", "watch", "delete", "create"), []string{secretRead, "core.miloapis.com/events.create", "core.miloapis.com/events.get"}, p(group+"devicecustodies", "get", "list", "watch", "create", "update", "delete"), p(group+"devices", read...), p("metal.datumapis.com/machineallocations", read...), p("metal.datumapis.com/machinecapacities", read...))
	for _, plural := range []string{"deviceinstallations", "devicewipes", "devicepoweroperations", "devicecommissionings", "devicediskwipes", "devicebmcresets", "devicemanagementsessions"} {
		coordinator = slices.Concat(coordinator, p(group+plural, "get", "list", "watch", "updateStatus"), []string{group + plural + "/status.update"})
	}
	coordinator = slices.Concat(coordinator, p(group+"devicecommissioningplans", read...), p(group+"devicecommissioningplanapprovals", read...), p(group+"devicereleaserecoveries", "get"), p(group+"devicewiperequests", "get"), p(group+"cleaningpolicies", "get"))
	want["fleet.datumapis.com-device-coordinator"] = slices.Concat(coordinator, p(group+"sites", "list"), p(group+"deviceclaims", "get"), p(group+"facilities", "get"), p(group+"racks", "get"))
	if len(roles) != len(want) {
		t.Fatalf("roles = %v", roles)
	}
	for name, expected := range want {
		current, ok := roles[name]
		if !ok {
			t.Fatalf("missing role %s", name)
		}
		actual := slices.Clone(current.Spec.Included)
		slices.Sort(actual)
		slices.Sort(expected)
		if !slices.Equal(actual, expected) {
			t.Fatalf("%s = %v, want %v", name, actual, expected)
		}
		inherits := len(current.Spec.Inherited) != 0
		var inherited []string
		for _, role := range current.Spec.Inherited {
			inherited = append(inherited, role.Name)
		}
		if name == "fleet.datumapis.com-asset-note-author" || name == "fleet.datumapis.com-asset-note-admin" {
			if !slices.Equal(inherited, []string{"fleet.datumapis.com-device-operations-viewer", "fleet.datumapis.com-asset-note-viewer"}) {
				t.Fatalf("%s inherits %v, want the viewer and the note viewer", name, inherited)
			}
		} else if name == "fleet.datumapis.com-device-power-operator" || strings.HasPrefix(name, "fleet.datumapis.com-device-commissioning-") || strings.HasPrefix(name, "fleet.datumapis.com-device-disk-wipe-") || name == "fleet.datumapis.com-device-bmc-reset-operator" || name == "fleet.datumapis.com-device-release-recovery-operator" || name == "fleet.datumapis.com-device-wipe-request-operator" {
			if !slices.Equal(inherited, []string{"fleet.datumapis.com-device-operations-viewer"}) {
				t.Fatalf("%s inherits only the viewer", name)
			}
		} else if inherits {
			t.Fatalf("%s must not inherit", name)
		}
		for _, permission := range actual {
			parts := strings.SplitN(strings.TrimPrefix(permission, group), ".", 2)
			resource, verb := parts[0], parts[1]
			// Only the capacity projector writes server summaries.
			if resource == "serverstatuses" && !slices.Contains(read, verb) && name != "fleet.datumapis.com-capacity-projector" {
				t.Fatalf("%s writes server summaries: %s", name, permission)
			}
			// Only the coordinator writes custody or operation status; the
			// projector writes only capacity status.
			if name == "fleet.datumapis.com-capacity-projector" && (strings.HasPrefix(permission, "metal.datumapis.com/machinecapacities.") || permission == "metal.datumapis.com/machinecapacities/status.update") {
				continue
			}
			// The release controller is the one writer of a recovery's
			// status: custody never admits a recovery.
			if name == "fleet.datumapis.com-device-wipe-requester" && (strings.HasPrefix(resource, "devicereleaserecoveries") || strings.HasPrefix(resource, "devicewiperequests")) {
				continue
			}
			if name != "fleet.datumapis.com-device-coordinator" && (strings.Contains(permission, "/status.") || strings.HasSuffix(permission, ".updateStatus") || (resource == "devicecustodies" && !slices.Contains(read, verb))) {
				t.Fatalf("%s writes custody or status: %s", name, permission)
			}
			// No role but the coordinator reads the sealed store, and no role
			// but the coordinator and the bootstrap reader reads a Secret, with
			// get only. No role reads
			// a bootstrap payload. The Metal provider may only create a sealed
			// payload.
			if permission == secretRead && (name == "fleet.datumapis.com-device-coordinator" || name == "fleet.datumapis.com-device-bootstrap-reader") {
				continue
			}
			if strings.Contains(permission, "secret") || strings.Contains(permission, "bootstrap") {
				t.Fatalf("%s grants %s", name, permission)
			}
			if resource == "sealedpayloads" && name != "fleet.datumapis.com-device-coordinator" && !(name == "fleet.datumapis.com-device-installation-requester" && verb == "create") {
				t.Fatalf("%s grants %s", name, permission)
			}
		}
	}
	// Each staff role creates at most its own kind, and never a provider or
	// release kind. Staff power does not read MachineAllocations.
	for staff, own := range map[string]string{
		"fleet.datumapis.com-device-operations-viewer":           "",
		"fleet.datumapis.com-server-status-viewer":               "",
		"fleet.datumapis.com-asset-note-viewer":                  "",
		"fleet.datumapis.com-device-power-operator":              group + "devicepoweroperations.create",
		"fleet.datumapis.com-device-commissioning-operator":      group + "devicecommissionings.create",
		"fleet.datumapis.com-device-commissioning-plan-author":   group + "devicecommissioningplans.create",
		"fleet.datumapis.com-device-commissioning-plan-approver": group + "devicecommissioningplanapprovals.create",
		"fleet.datumapis.com-device-disk-wipe-operator":          group + "devicediskwipes.create",
		"fleet.datumapis.com-device-release-recovery-operator":   group + "devicereleaserecoveries.create",
		"fleet.datumapis.com-device-wipe-request-operator":       group + "devicewiperequests.create",
		"fleet.datumapis.com-asset-note-author":                  group + "assetnotes.create",
		"fleet.datumapis.com-asset-note-admin":                   group + "assetnotes.create",
	} {
		permissions := slices.Clone(roles[staff].Spec.Included)
		for _, inherited := range roles[staff].Spec.Inherited {
			permissions = append(permissions, roles[inherited.Name].Spec.Included...)
		}
		for _, permission := range permissions {
			// Only the note roles read notes.
			if strings.HasPrefix(permission, group+"assetnotes.") && !strings.HasPrefix(staff, "fleet.datumapis.com-asset-note-") {
				t.Fatalf("%s reads notes: %s", staff, permission)
			}
			if strings.HasSuffix(permission, ".create") && permission != own {
				t.Fatalf("%s may create %s", staff, permission)
			}
			if staff == "fleet.datumapis.com-device-power-operator" && strings.Contains(permission, "machineallocations") {
				t.Fatalf("%s reads %s", staff, permission)
			}
		}
	}
}

// TestComponentRoots pins where the component ships. The production Milo
// root includes all of it, the creator webhook included; the synthetic Milo
// root, which installs no webhook, includes the kinds, ProtectedResources and
// roles; the standalone cluster includes only the CRDs. No other root
// includes any of it, and the test-only kinds ship nowhere.
func TestComponentRoots(t *testing.T) {
	want := map[string][]string{
		filepath.Join(configRoot, "milo", "kustomization.yaml"):           {"../components/device-operations"},
		filepath.Join(configRoot, "milo-synthetic", "kustomization.yaml"): {"../components/device-operations/crds", "../components/device-operations/protected-resources", "../components/device-operations/roles"},
		filepath.Join(configRoot, "standalone", "kustomization.yaml"):     {"../components/device-operations/crds"},
	}
	err := filepath.WalkDir(configRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || strings.HasPrefix(path, componentRoot+string(filepath.Separator)) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if filepath.Base(path) == "kustomization.yaml" {
			var included []string
			for _, line := range strings.Split(string(data), "\n") {
				if entry := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- ")); strings.Contains(entry, "device-operations") && !strings.HasPrefix(entry, "#") {
					included = append(included, entry)
				}
			}
			if !slices.Equal(included, want[path]) {
				t.Errorf("%s includes %v of the device-operations component, want %v", path, included, want[path])
			}
		}
		if strings.Contains(string(data), "DeviceTest") || strings.Contains(string(data), "devicetest") {
			t.Errorf("%s ships a test-only kind", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPhases(t *testing.T) {
	for _, phase := range []Phase{PhaseSucceeded, PhaseFailed, PhaseCancelled} {
		if !phase.Ended() || phase.Running() {
			t.Fatalf("%s must be ended", phase)
		}
	}
	for _, phase := range []Phase{PhaseAdmitted, PhaseDispatched, PhaseVerifying} {
		if phase.Ended() || !phase.Running() {
			t.Fatalf("%s must be running", phase)
		}
	}
	if PhasePending.Ended() || PhasePending.Running() {
		t.Fatal("Pending is neither")
	}
	for _, kind := range operationKinds {
		if _, ok := loadCRDs(t)[kind]; !ok {
			t.Fatalf("missing %s", kind)
		}
	}
}

// TestPlanAuthorsCannotApprove keeps the two-person rule in the packaged
// IAM: no role, counting the roles it inherits, both writes plans and
// approves them, and no packaged PolicyBinding binds the author and approver
// roles to one subject. Bindings an operator makes are outside the package;
// device-custody.md states the rule they must follow.
func TestPlanAuthorsCannotApprove(t *testing.T) {
	roles := decodeDir[role](t, filepath.Join(componentRoot, "roles"))
	if name := writesAndApproves(roles); name != "" {
		t.Fatalf("%s both writes and approves plans", name)
	}
	// A role that only inherits both is caught too.
	combined := role{}
	combined.Metadata.Name = "combined"
	combined.Spec.Inherited = []struct{ Name string }{{Name: planAuthorRole}, {Name: planApproverRole}}
	if writesAndApproves(append(slices.Clone(roles), combined)) != "combined" {
		t.Fatal("a role inheriting the author and approver roles was not caught")
	}
	var bindings []policyBinding
	if err := filepath.WalkDir(configRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			return err
		}
		for _, binding := range decodeAll[policyBinding](t, path) {
			if binding.Kind == "PolicyBinding" {
				bindings = append(bindings, binding)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if subject := boundToBoth(roles, bindings); subject != "" {
		t.Fatalf("a packaged PolicyBinding grants %s both plan roles", subject)
	}
	same := policyBinding{Kind: "PolicyBinding"}
	same.Spec.RoleRef.Name = planAuthorRole
	same.Spec.Subjects = []struct{ Kind, Name string }{{Kind: "User", Name: "someone@example.com"}}
	other := same
	other.Spec.RoleRef.Name = planApproverRole
	if boundToBoth(roles, []policyBinding{same, other}) == "" {
		t.Fatal("bindings granting one subject both plan roles were not caught")
	}
}

const (
	planAuthorRole   = "fleet.datumapis.com-device-commissioning-plan-author"
	planApproverRole = "fleet.datumapis.com-device-commissioning-plan-approver"
)

type policyBinding struct {
	Kind string `json:"kind"`
	Spec struct {
		RoleRef  struct{ Name string }         `json:"roleRef"`
		Subjects []struct{ Kind, Name string } `json:"subjects"`
	} `json:"spec"`
}

// effective returns the permissions a role grants with the roles it
// inherits.
func effective(roles []role, name string) map[string]bool {
	byName := map[string]role{}
	for _, r := range roles {
		byName[r.Metadata.Name] = r
	}
	out, seen := map[string]bool{}, map[string]bool{}
	var walk func(string)
	walk = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		r := byName[name]
		for _, permission := range r.Spec.Included {
			out[permission] = true
		}
		for _, inherited := range r.Spec.Inherited {
			walk(inherited.Name)
		}
	}
	walk(name)
	return out
}

var (
	writePlan   = GroupVersion.Group + "/devicecommissioningplans.create"
	approvePlan = GroupVersion.Group + "/devicecommissioningplanapprovals.create"
)

// writesAndApproves names a role that both writes and approves plans.
func writesAndApproves(roles []role) string {
	for _, r := range roles {
		if granted := effective(roles, r.Metadata.Name); granted[writePlan] && granted[approvePlan] {
			return r.Metadata.Name
		}
	}
	return ""
}

// boundToBoth names a subject the bindings grant both plan writing and
// plan approval.
func boundToBoth(roles []role, bindings []policyBinding) string {
	granted := map[string]map[string]bool{}
	for _, binding := range bindings {
		permissions := effective(roles, binding.Spec.RoleRef.Name)
		for _, subject := range binding.Spec.Subjects {
			key := subject.Kind + "/" + strings.ToLower(subject.Name)
			if granted[key] == nil {
				granted[key] = map[string]bool{}
			}
			for permission := range permissions {
				granted[key][permission] = true
			}
		}
	}
	for subject, permissions := range granted {
		if permissions[writePlan] && permissions[approvePlan] {
			return subject
		}
	}
	return ""
}

// TestBootAddressRolesAreOptIn keeps every IPAM permission out of the
// device operations roles, which every environment applies, and in the
// boot address roles, which no overlay includes. An environment grants
// them only when it enables boot addresses.
func TestBootAddressRolesAreOptIn(t *testing.T) {
	root := filepath.Join(configRoot, "components", "boot-addresses")
	claims := func(verbs ...string) []string {
		var out []string
		for _, verb := range verbs {
			out = append(out, "ipam.miloapis.com/ipclaims."+verb)
		}
		return out
	}
	want := map[string][]string{
		// Requesters also read IPAM's allocations to confirm a release.
		"fleet.datumapis.com-boot-address-requester": append(claims("create", "delete", "get", "list"), "ipam.miloapis.com/ipallocations.get", "ipam.miloapis.com/ipallocations.list"),
		"fleet.datumapis.com-boot-address-checker":   claims("get"),
	}
	roles := decodeDir[role](t, root)
	if len(roles) != len(want) {
		t.Fatalf("boot address roles = %d, want %d", len(roles), len(want))
	}
	for _, r := range roles {
		actual, expected := slices.Clone(r.Spec.Included), slices.Clone(want[r.Metadata.Name])
		slices.Sort(actual)
		slices.Sort(expected)
		if !slices.Equal(actual, expected) || len(r.Spec.Inherited) != 0 {
			t.Fatalf("%s = %v, want %v", r.Metadata.Name, actual, want[r.Metadata.Name])
		}
	}
	for _, r := range decodeDir[role](t, filepath.Join(componentRoot, "roles")) {
		for _, permission := range r.Spec.Included {
			if strings.HasPrefix(permission, "ipam.miloapis.com/") {
				t.Fatalf("%s grants %s, which only the boot address roles may", r.Metadata.Name, permission)
			}
		}
	}
	err := filepath.WalkDir(configRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != "kustomization.yaml" || filepath.Dir(path) == root {
			return err
		}
		data, err := os.ReadFile(path)
		if err == nil && bytes.Contains(data, []byte("boot-addresses")) {
			t.Errorf("%s includes the boot address roles", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestNoStaffRoleReadsTheSealedStore walks every Milo role the repository
// ships, in every component, and resolves inherited roles. Only the
// coordinator may get, list or watch a SealedPayload, and no role holds a
// wildcard that would reach it.
func TestNoStaffRoleReadsTheSealedStore(t *testing.T) {
	roles := map[string]role{}
	err := filepath.WalkDir(configRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".yaml" || filepath.Base(path) == "kustomization.yaml" {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), "kind: Role") || !strings.Contains(string(data), "iam.miloapis.com") {
			return err
		}
		for _, r := range decodeAll[role](t, path) {
			if r.Metadata.Name != "" && len(r.Spec.Included)+len(r.Spec.Inherited) > 0 {
				roles[r.Metadata.Name] = r
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) < 10 {
		t.Fatalf("found only %d Milo roles; the walk is not reading the config", len(roles))
	}
	var resolve func(name string, seen map[string]bool) []string
	resolve = func(name string, seen map[string]bool) []string {
		if seen[name] {
			return nil
		}
		seen[name] = true
		out := slices.Clone(roles[name].Spec.Included)
		for _, parent := range roles[name].Spec.Inherited {
			out = append(out, resolve(parent.Name, seen)...)
		}
		return out
	}
	readers := 0
	secretReaders := map[string][]string{}
	for name := range roles {
		for _, permission := range resolve(name, map[string]bool{}) {
			if strings.Contains(permission, "*") {
				t.Errorf("%s holds the wildcard %s", name, permission)
			}
			if strings.HasPrefix(permission, "core.miloapis.com/secrets.") {
				secretReaders[name] = append(secretReaders[name], permission)
			}
			verb, ok := strings.CutPrefix(permission, GroupVersion.Group+"/sealedpayloads.")
			if !ok || verb == "create" && name == "fleet.datumapis.com-device-installation-requester" {
				continue
			}
			if name != "fleet.datumapis.com-device-coordinator" {
				t.Errorf("%s holds %s", name, permission)
			} else if slices.Contains([]string{"get", "list", "watch"}, verb) {
				readers++
			}
		}
	}
	if readers != 3 {
		t.Fatalf("the coordinator holds %d of get, list and watch on the sealed store", readers)
	}
	if want := map[string][]string{
		"fleet.datumapis.com-device-bootstrap-reader": {"core.miloapis.com/secrets.get"},
		"fleet.datumapis.com-device-coordinator":      {"core.miloapis.com/secrets.get"},
	}; !reflect.DeepEqual(secretReaders, want) {
		t.Fatalf("roles that hold a permission on Secrets = %v, want %v", secretReaders, want)
	}
}

// TestPinnedPolicySchemaMatchesThePolicy keeps the MachineAllocation's copy of
// a CleaningPolicy spec as strict as the policy itself, so every policy the
// allocator pins can be stored.
func TestPinnedPolicySchemaMatchesThePolicy(t *testing.T) {
	policy := loadCRDs(t)["CleaningPolicy"].Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	var pinned *extensionsv1.JSONSchemaProps
	for _, crd := range decodeAll[extensionsv1.CustomResourceDefinition](t, filepath.Join(configRoot, "base", "crd", "metal.datumapis.com.yaml")) {
		if crd.Spec.Names.Kind == "MachineAllocation" {
			copied := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["cleaningPolicy"].Properties["spec"]
			pinned = &copied
		}
	}
	if pinned == nil {
		t.Fatal("MachineAllocation has no cleaningPolicy.spec")
	}
	policy.XValidations = nil
	if !reflect.DeepEqual(policy, *pinned) {
		t.Fatal("MachineAllocation.spec.cleaningPolicy.spec differs from the CleaningPolicy spec schema")
	}
}
