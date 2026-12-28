package v1alpha1

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"
)

type iamRole struct {
	Metadata struct{ Name string } `json:"metadata"`
	Spec     struct {
		Inherited []struct{ Name string } `json:"inheritedRoles"`
		Included  []string                `json:"includedPermissions"`
	} `json:"spec"`
}

// roles reads every Metal IAM role and resolves inherited permissions.
func roles(t *testing.T) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "config", "components", "iam", "roles", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	raw := map[string]iamRole{}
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
			var r iamRole
			if err := decoder.Decode(&r); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			raw[r.Metadata.Name] = r
		}
	}
	var resolve func(name string, seen map[string]bool) []string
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

// TestCustomersCannotWriteImagesOrReadPublications proves the catalog's
// entitlement cannot be forged through IAM: no customer role writes a
// MachineImage or touches a publication record, and a claimant may use a
// published image.
func TestCustomersCannotWriteImagesOrReadPublications(t *testing.T) {
	all := roles(t)
	for _, name := range []string{"metal.datumapis.com-viewer", "metal.datumapis.com-claimant", "metal.datumapis.com-consumer"} {
		permissions, ok := all[name]
		if !ok {
			t.Fatalf("role %s is missing", name)
		}
		for _, permission := range permissions {
			if strings.HasPrefix(permission, "metal.datumapis.com/machineimagepublications.") {
				t.Errorf("%s holds %s", name, permission)
			}
			if verb, ok := strings.CutPrefix(permission, "metal.datumapis.com/machineimages."); ok && !slices.Contains([]string{"list", "get", "watch", "use"}, verb) {
				t.Errorf("%s holds %s", name, permission)
			}
		}
	}
	if !slices.Contains(all["metal.datumapis.com-claimant"], "metal.datumapis.com/machineimages.use") {
		t.Error("a claimant cannot use a published image")
	}
	if !slices.Contains(all["metal.datumapis.com-controller"], "metal.datumapis.com/machineimagepublications.get") {
		t.Error("the Fleet provider cannot read publication records")
	}
}

func TestPublisherMachineImageStatusPermission(t *testing.T) {
	data, err := os.ReadFile("../../../config/components/iam/protected-resources/machineimage.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var resource struct {
		Spec struct {
			Subresources []struct {
				Name        string
				Permissions []string
			}
		}
	}
	if err := yaml.Unmarshal(data, &resource); err != nil {
		t.Fatal(err)
	}
	const prefix = "metal.datumapis.com/machineimages/status."
	if subs := resource.Spec.Subresources; len(subs) != 1 || subs[0].Name != "status" || !slices.Equal(subs[0].Permissions, []string{"update"}) {
		t.Errorf("unexpected MachineImage subresources: %+v", subs)
	}
	all := roles(t)
	const publisher = "metal.datumapis.com-publisher"
	if !slices.Contains(all[publisher], prefix+"update") {
		t.Errorf("%s lacks %supdate", publisher, prefix)
	}
	for name, permissions := range all {
		for _, permission := range permissions {
			if strings.HasPrefix(permission, prefix) && !(name == publisher && permission == prefix+"update") {
				t.Errorf("%s unexpectedly holds %s", name, permission)
			}
		}
	}
}

// TestMachineCapacityStatusPermission: Milo with subresource authorization
// checks a capacity status write against machinecapacities/status.update,
// which exists only if the ProtectedResource declares it. The capacity
// projector, an operations role, is its one holder, so no Metal role holds it.
func TestMachineCapacityStatusPermission(t *testing.T) {
	data, err := os.ReadFile("../../../config/components/iam/protected-resources/machinecapacity.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var resource struct {
		Spec struct {
			Subresources []struct {
				Name        string
				Permissions []string
			}
		}
	}
	if err := yaml.Unmarshal(data, &resource); err != nil {
		t.Fatal(err)
	}
	if subs := resource.Spec.Subresources; len(subs) != 1 || subs[0].Name != "status" || !slices.Equal(subs[0].Permissions, []string{"update"}) {
		t.Errorf("unexpected MachineCapacity subresources: %+v", subs)
	}
	for name, permissions := range roles(t) {
		for _, permission := range permissions {
			if strings.HasPrefix(permission, "metal.datumapis.com/machinecapacities/status.") {
				t.Errorf("%s unexpectedly holds %s", name, permission)
			}
		}
	}
}

// TestOnlyTheProviderReservesAndOnlyFleetReleases: the provider role writes
// MachineCapacity, which a change of a reservation or its release policy
// needs beside the capacity reserver role; the Fleet controller reads capacity and writes allocation status, which a
// reclaim needs; no customer role writes either, so a customer can neither
// cause nor block a reclaim.
func TestOnlyTheProviderReservesAndOnlyFleetReleases(t *testing.T) {
	all := roles(t)
	for _, name := range []string{"metal.datumapis.com-viewer", "metal.datumapis.com-claimant", "metal.datumapis.com-consumer"} {
		permissions, ok := all[name]
		if !ok {
			t.Fatalf("role %s is missing", name)
		}
		for _, permission := range permissions {
			for _, resource := range []string{"machinecapacities", "machineallocations"} {
				verb, ok := strings.CutPrefix(permission, "metal.datumapis.com/"+resource+".")
				if ok && !slices.Contains([]string{"list", "get", "watch"}, verb) {
					t.Errorf("%s holds %s", name, permission)
				}
			}
		}
	}
	for role, wanted := range map[string][]string{
		"metal.datumapis.com-provider":   {"metal.datumapis.com/machinecapacities.update", "metal.datumapis.com/machinecapacities.patch"},
		"metal.datumapis.com-controller": {"metal.datumapis.com/machinecapacities.get", "metal.datumapis.com/machinecapacities.watch", "metal.datumapis.com/machineallocations.updateStatus"},
	} {
		for _, permission := range wanted {
			if !slices.Contains(all[role], permission) {
				t.Errorf("%s lacks %s", role, permission)
			}
		}
	}
}

// TestReservingCapacityIsItsOwnPermission: Milo can answer a review of
// machinecapacities.reserve only if the ProtectedResource declares it. The
// capacity reserver role grants it and nothing else, and no other Metal role
// holds it, the provider role included, so editing capacity does not carry it.
func TestReservingCapacityIsItsOwnPermission(t *testing.T) {
	data, err := os.ReadFile("../../../config/components/iam/protected-resources/machinecapacity.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var resource struct {
		Spec struct{ Permissions []string }
	}
	if err := yaml.Unmarshal(data, &resource); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(resource.Spec.Permissions, "reserve") {
		t.Errorf("the MachineCapacity protected resource does not declare reserve: %v", resource.Spec.Permissions)
	}
	const reserver, reserve = "metal.datumapis.com-capacity-reserver", "metal.datumapis.com/machinecapacities.reserve"
	all := roles(t)
	if !slices.Equal(all[reserver], []string{reserve}) {
		t.Errorf("%s holds %v, want only %s", reserver, all[reserver], reserve)
	}
	for name, permissions := range all {
		if name != reserver && slices.Contains(permissions, reserve) {
			t.Errorf("%s unexpectedly holds %s", name, reserve)
		}
	}
	kustomization, err := os.ReadFile("../../../config/components/iam/roles/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kustomization), "- capacity-reserver.yaml\n") {
		t.Error("the capacity reserver role is not packaged")
	}
}

// TestOpeningABMCSessionNeedsMoreThanReadAccess: a viewer sees sessions but
// cannot open or close one; the session operator, the claimant and the
// consumer can; no customer role can update a session, which would let it
// drop the finalizer that records the result, or write its status. Milo
// authorizes the create, so a caller without the permission never reaches
// Fleet's admission.
func TestOpeningABMCSessionNeedsMoreThanReadAccess(t *testing.T) {
	const prefix = "metal.datumapis.com/machinemanagementsessions."
	all := roles(t)
	holds := func(role, verb string) bool { return slices.Contains(all[role], prefix+verb) }
	for _, verb := range []string{"list", "get", "watch"} {
		if !holds("metal.datumapis.com-viewer", verb) {
			t.Errorf("a viewer cannot %s sessions", verb)
		}
	}
	for _, role := range []string{"metal.datumapis.com-viewer", "metal.datumapis.com-provider-viewer"} {
		for _, verb := range []string{"create", "delete"} {
			if holds(role, verb) {
				t.Errorf("%s can %s a session", role, verb)
			}
		}
	}
	for _, role := range []string{"metal.datumapis.com-session-operator", "metal.datumapis.com-claimant", "metal.datumapis.com-consumer"} {
		for _, verb := range []string{"create", "delete", "get", "watch"} {
			if !holds(role, verb) {
				t.Errorf("%s cannot %s a session", role, verb)
			}
		}
	}
	for _, role := range []string{"metal.datumapis.com-viewer", "metal.datumapis.com-claimant", "metal.datumapis.com-consumer", "metal.datumapis.com-session-operator"} {
		for _, verb := range []string{"update", "patch", "updateStatus"} {
			if holds(role, verb) {
				t.Errorf("%s can %s a session", role, verb)
			}
		}
	}
	for _, verb := range []string{"get", "list", "watch", "update", "patch", "updateStatus"} {
		if !holds("metal.datumapis.com-controller", verb) {
			t.Errorf("the Fleet controller cannot %s a session", verb)
		}
	}
	data, err := os.ReadFile("../../../config/components/iam/protected-resources/machinemanagementsession.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var resource struct {
		Spec struct {
			Kind        string
			Plural      string
			Permissions []string
		}
	}
	if err := yaml.Unmarshal(data, &resource); err != nil {
		t.Fatal(err)
	}
	if resource.Spec.Kind != "MachineManagementSession" || resource.Spec.Plural != "machinemanagementsessions" {
		t.Errorf("protected resource = %+v", resource.Spec)
	}
	for _, roleName := range []string{"metal.datumapis.com-controller", "metal.datumapis.com-consumer"} {
		for _, permission := range all[roleName] {
			if verb, ok := strings.CutPrefix(permission, prefix); ok && !slices.Contains(resource.Spec.Permissions, verb) {
				t.Errorf("%s holds %s, which the protected resource does not define", roleName, permission)
			}
		}
	}
}
