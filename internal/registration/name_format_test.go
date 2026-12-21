package registration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
)

const nameFormatPolicyFile = "../../config/components/inventory-name-format/policy.yaml"

// inventoryIDAlphabet is lowercase Crockford base32: the digits and every
// letter except i, l, o and u.
const inventoryIDAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// isInventoryID states the ID format from the enhancement without a regular
// expression, so the policy's expression is checked against an independent
// statement of it: ten characters of the alphabet, the first a letter.
func isInventoryID(name string) bool {
	if len(name) != 10 || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for index := range len(name) {
		if strings.IndexByte(inventoryIDAlphabet, name[index]) < 0 {
			return false
		}
	}
	return true
}

// nameCheckedResources are the inventory kinds whose names the policy checks.
// Every other kind in the inventory CRD file must be listed, with its reason,
// in nameUncheckedResources.
var nameCheckedResources = []string{"deviceclaims", "devices", "facilities", "sites", "racks", "cables", "powerpanels", "powerfeeds", "manufacturers", "devicetypes"}

var nameUncheckedResources = map[string]string{
	"devicehostreports": "named after its Device; the CRD requires metadata.name == spec.deviceRef.name",
}

// nameFormatPolicy reads the component's ValidatingAdmissionPolicy.
func nameFormatPolicy(t *testing.T) *admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	data, err := os.ReadFile(nameFormatPolicyFile)
	if err != nil {
		t.Fatal(err)
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var policy admissionregistrationv1.ValidatingAdmissionPolicy
		err := decoder.Decode(&policy)
		if errors.Is(err, io.EOF) {
			t.Fatal("component has no ValidatingAdmissionPolicy")
		}
		if err != nil {
			t.Fatal(err)
		}
		if policy.Kind == "ValidatingAdmissionPolicy" {
			return &policy
		}
	}
}

// TestNameFormatPolicyScope checks that the policy checks only creates, fails
// closed, and covers every inventory kind except those excluded with a reason.
// A new inventory kind fails this test until someone decides whether its
// names are checked.
func TestNameFormatPolicyScope(t *testing.T) {
	policy := nameFormatPolicy(t)
	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Fatalf("failurePolicy = %v, want Fail", policy.Spec.FailurePolicy)
	}
	if policy.Spec.ParamKind != nil || len(policy.Spec.MatchConditions) != 0 || len(policy.Spec.Variables) != 0 || len(policy.Spec.Validations) != 1 {
		t.Fatalf("policy has parameters, conditions, variables or extra validations: %+v", policy.Spec)
	}
	rules := policy.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 {
		t.Fatalf("resource rules = %d, want 1", len(rules))
	}
	rule := rules[0]
	if !slices.Equal(rule.Operations, []admissionregistrationv1.OperationType{admissionregistrationv1.Create}) {
		t.Fatalf("operations = %v, want CREATE only: existing records must stay updatable and deletable", rule.Operations)
	}
	if !slices.Equal(rule.APIGroups, []string{"fleet.datumapis.com"}) || !slices.Equal(rule.APIVersions, []string{"*"}) {
		t.Fatalf("groups %v and versions %v, want fleet.datumapis.com in every version", rule.APIGroups, rule.APIVersions)
	}
	if got, want := slices.Sorted(slices.Values(rule.Resources)), slices.Sorted(slices.Values(nameCheckedResources)); !slices.Equal(got, want) {
		t.Fatalf("resources = %v, want %v", got, want)
	}

	data, err := os.ReadFile("../../config/components/inventory/crds/fleet.datumapis.com.yaml")
	if err != nil {
		t.Fatal(err)
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	seen := map[string]bool{}
	for {
		var crd apiextensionsv1.CustomResourceDefinition
		err := decoder.Decode(&crd)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if crd.Kind != "CustomResourceDefinition" {
			continue
		}
		plural := crd.Spec.Names.Plural
		seen[plural] = true
		if _, excluded := nameUncheckedResources[plural]; !excluded && !slices.Contains(nameCheckedResources, plural) {
			t.Errorf("inventory kind %s is neither checked by the name policy nor excluded with a reason", plural)
		}
	}
	for _, plural := range append(slices.Clone(nameCheckedResources), "devicehostreports") {
		if !seen[plural] {
			t.Errorf("%s is not an inventory kind in the CRD file", plural)
		}
	}
}

// TestNameFormatPolicyOffline evaluates the policy's expression with the API
// server's admission CEL compiler and compares it with isInventoryID: every
// printable character at the first, a middle and the last position, each
// length from 0 to 12, and names the API server's own validation refuses
// before admission, such as uppercase.
func TestNameFormatPolicyOffline(t *testing.T) {
	policy := nameFormatPolicy(t)
	compiler := plugincel.NewConditionCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
	evaluator := compiler.CompileCondition([]plugincel.ExpressionAccessor{&validating.ValidationCondition{Expression: policy.Spec.Validations[0].Expression}}, plugincel.OptionalVariableDeclarations{}, environment.StoredExpressions)

	names := []string{"k7m2x9q4ab", "a000000000", "zzzzzzzzzz", "netbox-00000000aaaa", "server-01", "K7M2X9Q4AB", "k7m2x9q4ab\n", " k7m2x9q4a", "k7m2x9q4a", "k7m2x9q4abc"}
	for length := range 13 {
		names = append(names, strings.Repeat("k", length))
	}
	for character := byte(0x20); character < 0x7f; character++ {
		for _, position := range []int{0, 4, 9} {
			name := []byte("k7m2x9q4ab")
			name[position] = character
			names = append(names, string(name))
		}
	}
	accepted := 0
	for _, name := range names {
		got := evaluateName(t, evaluator, name)
		if want := isInventoryID(name); got != want {
			t.Errorf("name %q: policy admits %v, the format says %v", name, got, want)
		}
		if got {
			accepted++
		}
	}
	// The three fixed IDs, ten k's, 22 letters first, and 32 characters at
	// each later position.
	if want := 3 + 1 + 22 + 32 + 32; accepted != want {
		t.Fatalf("policy admitted %d names, want %d", accepted, want)
	}
}

func evaluateName(t *testing.T, evaluator plugincel.ConditionEvaluator, name string) bool {
	t.Helper()
	gvk := schema.GroupVersionKind{Group: "fleet.datumapis.com", Version: "v1alpha1", Kind: "Rack"}
	gvr := schema.GroupVersionResource{Group: "fleet.datumapis.com", Version: "v1alpha1", Resource: "racks"}
	object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind, "metadata": map[string]any{"name": name, "namespace": "default"}}}
	caller := &user.DefaultInfo{Name: "synthetic-operator"}
	attributes := admission.NewAttributesRecord(object, nil, gvk, "default", name, gvr, "", admission.Create, &metav1.CreateOptions{}, false, caller)
	versioned := &admission.VersionedAttributes{Attributes: attributes, VersionedObject: admission.NewLazyObject(object), VersionedKind: gvk}
	request := &admissionv1.AdmissionRequest{Kind: metav1.GroupVersionKind(gvk), Resource: metav1.GroupVersionResource(gvr), Name: name, Namespace: "default", Operation: admissionv1.Create, UserInfo: authenticationv1.UserInfo{Username: caller.Name}}
	results, _, err := evaluator.ForInput(context.Background(), versioned, request, plugincel.OptionalVariableBindings{}, nil, celconfig.RuntimeCELCostBudget)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Error != nil {
		t.Fatalf("evaluation failed for %q: %+v", name, results)
	}
	admitted, ok := results[0].EvalResult.Value().(bool)
	if !ok {
		t.Fatalf("expression returned %v, want a bool", results[0].EvalResult)
	}
	return admitted
}
