// SPDX-License-Identifier: AGPL-3.0-only

// Package insightpolicies tests Fleet's InsightPolicies offline. It checks
// each policy against the InsightPolicy schema and admission rules of the
// Insights service, and runs every rule over the fixture objects in this
// directory with the same CEL environment and template syntax the Insights
// controller uses. No Insights tool ships a policy test runner, so this file
// carries the evaluator; see docs/development/insight-policies.md.
package insightpolicies

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const policyDir = "../../config/milo/insights/policies"

// crdGlobs find every CRD this repository installs in Milo.
var crdGlobs = []string{"../../config/base/crd/*.yaml", "../../config/components/*/crds/*.yaml"}

// The InsightPolicy API as milo-os/insights defines it
// (pkg/apis/insights/v1alpha1/types_policy.go on feat/initial-implementation,
// commit 7c43df6). Policies decode strictly, so a field the API does not
// have fails the test instead of being dropped by the API server.
type insightPolicy struct {
	APIVersion string     `json:"apiVersion"`
	Kind       string     `json:"kind"`
	Metadata   objectMeta `json:"metadata"`
	Spec       policySpec `json:"spec"`
}

type objectMeta struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type policySpec struct {
	Selector            resourceSelector `json:"selector"`
	Rules               []insightRule    `json:"rules"`
	Suspended           bool             `json:"suspended,omitempty"`
	ResyncPeriodSeconds int64            `json:"resyncPeriodSeconds,omitempty"`
	InsightNamePrefix   string           `json:"insightNamePrefix,omitempty"`
	InsightNamespace    string           `json:"insightNamespace,omitempty"`
}

type resourceSelector struct {
	APIVersion      string         `json:"apiVersion"`
	Kind            string         `json:"kind"`
	Namespaces      []string       `json:"namespaces,omitempty"`
	LabelSelector   map[string]any `json:"labelSelector,omitempty"`
	MatchExpression string         `json:"matchExpression,omitempty"`
}

type insightRule struct {
	Name                string `json:"name"`
	Condition           string `json:"condition"`
	Severity            string `json:"severity"`
	Category            string `json:"category"`
	TTLSeconds          int64  `json:"ttlSeconds,omitempty"`
	MessageTemplate     string `json:"messageTemplate"`
	DescriptionTemplate string `json:"descriptionTemplate,omitempty"`
}

// A test file holds cases for one policy. Each case names the rules that must
// fire on its object, and no others; Messages pins the rendered message of a
// fired rule.
type testFile struct {
	Policy string     `json:"policy"`
	Cases  []testCase `json:"cases"`
}

type testCase struct {
	Name     string            `json:"name"`
	Fires    []string          `json:"fires"`
	Messages map[string]string `json:"messages,omitempty"`
	Object   map[string]any    `json:"object"`
}

var (
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	severity  = []string{"info", "warning", "critical"}
	templates = regexp.MustCompile(`\{\{\s*(.+?)\s*\}\}`) // insights internal/cel/template.go
)

// celEnv matches insights internal/cel/environment.go: one variable, object,
// a map from string to dyn, and no extension libraries. In particular there is
// no now(), so no rule can compare a time with the present.
func celEnv(t *testing.T) *cel.Env {
	t.Helper()
	env, err := cel.NewEnv(cel.Variable("object", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func compile(t *testing.T, env *cel.Env, expression string, boolean bool) (cel.Program, error) {
	t.Helper()
	ast, issues := env.Compile(expression)
	if issues != nil && issues.Err() != nil {
		return nil, issues.Err()
	}
	if boolean && ast.OutputType() != cel.BoolType {
		return nil, fmt.Errorf("condition returns %s, not bool", ast.OutputType())
	}
	return env.Program(ast, cel.EvalOptions(cel.OptOptimize))
}

func eval(program cel.Program, object map[string]any) (ref.Val, error) {
	out, _, err := program.Eval(map[string]any{"object": object})
	return out, err
}

// render matches insights CompiledTemplate.Evaluate and valueToString.
func render(t *testing.T, env *cel.Env, template string, object map[string]any) (string, error) {
	t.Helper()
	var failure error
	out := templates.ReplaceAllStringFunc(template, func(match string) string {
		expression := templates.FindStringSubmatch(match)[1]
		program, err := compile(t, env, expression, false)
		if err == nil {
			var value ref.Val
			if value, err = eval(program, object); err == nil {
				switch v := value.(type) {
				case types.String:
					return string(v)
				case types.Null:
					return ""
				default:
					return fmt.Sprintf("%v", v.Value())
				}
			}
		}
		if failure == nil {
			failure = fmt.Errorf("{{ %s }}: %w", expression, err)
		}
		return ""
	})
	return strings.TrimSpace(out), failure
}

// insightName matches insights generateInsightName.
func insightName(policy insightPolicy, rule string, object *unstructured.Unstructured) string {
	prefix := policy.Spec.InsightNamePrefix
	if prefix == "" {
		prefix = policy.Metadata.Name
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s/%s", policy.Metadata.Name, rule,
		object.GetNamespace(), object.GetAPIVersion()+"/"+object.GetKind(), object.GetName())))
	return fmt.Sprintf("%s-%s-%s", prefix, rule, hex.EncodeToString(sum[:])[:8])
}

func readYAML(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(data, into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func loadPolicies(t *testing.T) map[string]insightPolicy {
	t.Helper()
	var kustomization struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Resources  []string `json:"resources"`
	}
	readYAML(t, filepath.Join(policyDir, "kustomization.yaml"), &kustomization)
	files, err := filepath.Glob(filepath.Join(policyDir, "*-policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, file := range files {
		names = append(names, filepath.Base(file))
	}
	sort.Strings(names)
	if !slices.Equal(names, kustomization.Resources) {
		t.Fatalf("kustomization resources %v, want every policy file %v, sorted", kustomization.Resources, names)
	}
	policies := map[string]insightPolicy{}
	for _, file := range files {
		var policy insightPolicy
		readYAML(t, file, &policy)
		if _, dup := policies[policy.Metadata.Name]; dup {
			t.Fatalf("two policies are named %s", policy.Metadata.Name)
		}
		policies[policy.Metadata.Name] = policy
	}
	return policies
}

// servedKinds lists apiVersion/kind for every CRD this repository installs.
func servedKinds(t *testing.T) map[string]bool {
	t.Helper()
	var files []string
	for _, glob := range crdGlobs {
		matches, err := filepath.Glob(glob)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	if len(files) == 0 {
		t.Fatalf("no CRDs at %v", crdGlobs)
	}
	kinds := map[string]bool{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, document := range bytes.Split(data, []byte("\n---")) {
			var crd struct {
				Kind string `json:"kind"`
				Spec struct {
					Group    string                `json:"group"`
					Names    struct{ Kind string } `json:"names"`
					Versions []struct {
						Name   string `json:"name"`
						Served bool   `json:"served"`
					} `json:"versions"`
				} `json:"spec"`
			}
			if yaml.Unmarshal(document, &crd) != nil || crd.Kind != "CustomResourceDefinition" {
				continue
			}
			for _, version := range crd.Spec.Versions {
				if version.Served {
					kinds[crd.Spec.Group+"/"+version.Name+"/"+crd.Spec.Names.Kind] = true
				}
			}
		}
	}
	return kinds
}

// TestPoliciesValidate applies the checks the Insights API server makes at
// admission (internal/registry/policy/storage.go validatePolicy) and the
// schema's markers, plus Fleet's own: every selected kind is one Fleet
// serves, and every generated Insight name fits 63 characters, so the
// controller never truncates the hash that tells targets apart.
func TestPoliciesValidate(t *testing.T) {
	env := celEnv(t)
	kinds := servedKinds(t)
	policies := loadPolicies(t)
	if len(policies) == 0 {
		t.Fatal("no policies")
	}
	for name, policy := range policies {
		t.Run(name, func(t *testing.T) {
			if policy.APIVersion != "insights.miloapis.com/v1alpha1" || policy.Kind != "InsightPolicy" {
				t.Errorf("type %s %s", policy.APIVersion, policy.Kind)
			}
			if policy.Metadata.Namespace != "" {
				t.Errorf("InsightPolicy is cluster-scoped; metadata.namespace %q", policy.Metadata.Namespace)
			}
			if !dnsLabel.MatchString(name) {
				t.Errorf("name %q", name)
			}
			selector := policy.Spec.Selector
			if !kinds[selector.APIVersion+"/"+selector.Kind] {
				t.Errorf("selector %s %s is not a kind Fleet serves", selector.APIVersion, selector.Kind)
			}
			if selector.MatchExpression != "" {
				if _, err := compile(t, env, selector.MatchExpression, true); err != nil {
					t.Errorf("matchExpression: %v", err)
				}
			}
			if prefix := policy.Spec.InsightNamePrefix; prefix != "" && (len(prefix) > 32 || !dnsLabel.MatchString(prefix)) {
				t.Errorf("insightNamePrefix %q", prefix)
			}
			if period := policy.Spec.ResyncPeriodSeconds; period != 0 && period < 60 {
				t.Errorf("resyncPeriodSeconds %d is below 60", period)
			}
			if len(policy.Spec.Rules) == 0 {
				t.Error("no rules")
			}
			seen := map[string]bool{}
			for _, rule := range policy.Spec.Rules {
				if seen[rule.Name] {
					t.Errorf("rule %s twice", rule.Name)
				}
				seen[rule.Name] = true
				if len(rule.Name) > 63 || !dnsLabel.MatchString(rule.Name) {
					t.Errorf("rule name %q", rule.Name)
				}
				object := &unstructured.Unstructured{}
				object.SetAPIVersion(selector.APIVersion)
				object.SetKind(selector.Kind)
				object.SetNamespace(strings.Repeat("n", 63))
				object.SetName(strings.Repeat("o", 253))
				if generated := insightName(policy, rule.Name, object); len(generated) > 63 {
					t.Errorf("rule %s: Insight name %s is %d characters; the controller would cut its hash", rule.Name, generated, len(generated))
				}
				if !slices.Contains(severity, rule.Severity) {
					t.Errorf("rule %s: severity %q", rule.Name, rule.Severity)
				}
				if rule.Category == "" || len(rule.Category) > 64 {
					t.Errorf("rule %s: category %q", rule.Name, rule.Category)
				}
				if rule.MessageTemplate == "" || len(rule.MessageTemplate) > 512 {
					t.Errorf("rule %s: messageTemplate is %d characters", rule.Name, len(rule.MessageTemplate))
				}
				if _, err := compile(t, env, rule.Condition, true); err != nil {
					t.Errorf("rule %s: condition: %v", rule.Name, err)
				}
				for field, template := range map[string]string{"messageTemplate": rule.MessageTemplate, "descriptionTemplate": rule.DescriptionTemplate} {
					if strings.Contains(template, "\n") {
						t.Errorf("rule %s: %s spans lines; the controller's {{ }} pattern does not match across a newline", rule.Name, field)
					}
					for _, match := range templates.FindAllStringSubmatch(template, -1) {
						if _, err := compile(t, env, match[1], false); err != nil {
							t.Errorf("rule %s: %s {{ %s }}: %v", rule.Name, field, match[1], err)
						}
					}
				}
			}
		})
	}
}

// TestPolicyCases evaluates every case in *.test.yaml. A case passes when the
// rules that fire are exactly the ones it lists, every fired rule's message
// and description render without error, and each pinned message matches.
// Every rule must fire in at least one case, and every policy needs a case
// on which none fires.
func TestPolicyCases(t *testing.T) {
	env := celEnv(t)
	policies := loadPolicies(t)
	files, err := filepath.Glob("*.test.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no test files: %v", err)
	}
	fired := map[string]map[string]bool{}
	quiet := map[string]bool{}
	for _, file := range files {
		var tests testFile
		readYAML(t, file, &tests)
		policy, ok := policies[tests.Policy]
		if !ok {
			t.Fatalf("%s: no policy %q", file, tests.Policy)
		}
		if fired[policy.Metadata.Name] == nil {
			fired[policy.Metadata.Name] = map[string]bool{}
		}
		for _, test := range tests.Cases {
			t.Run(file+"/"+test.Name, func(t *testing.T) {
				data, err := yaml.Marshal(test.Object)
				if err != nil {
					t.Fatal(err)
				}
				jsonData, err := yaml.YAMLToJSON(data)
				if err != nil {
					t.Fatal(err)
				}
				object := &unstructured.Unstructured{}
				if err := object.UnmarshalJSON(jsonData); err != nil {
					t.Fatal(err)
				}
				selector := policy.Spec.Selector
				if object.GetAPIVersion() != selector.APIVersion || object.GetKind() != selector.Kind {
					t.Fatalf("object is %s %s; the policy selects %s %s", object.GetAPIVersion(), object.GetKind(), selector.APIVersion, selector.Kind)
				}
				var got []string
				selected := true
				if selector.MatchExpression != "" {
					program, err := compile(t, env, selector.MatchExpression, true)
					if err != nil {
						t.Fatal(err)
					}
					value, err := eval(program, object.Object)
					if err != nil {
						t.Fatalf("matchExpression: %v", err)
					}
					selected = value == types.True
				}
				for _, rule := range policy.Spec.Rules {
					program, err := compile(t, env, rule.Condition, true)
					if err != nil {
						t.Fatal(err)
					}
					// The controller evaluates rules only on selected objects;
					// an evaluation error there drops the Insight, so it fails
					// here even when the object is not selected.
					value, err := eval(program, object.Object)
					if err != nil {
						t.Errorf("rule %s: condition: %v", rule.Name, err)
						continue
					}
					if !selected || value != types.True {
						continue
					}
					got = append(got, rule.Name)
					fired[policy.Metadata.Name][rule.Name] = true
					message, err := render(t, env, rule.MessageTemplate, object.Object)
					if err != nil {
						t.Errorf("rule %s: messageTemplate: %v", rule.Name, err)
					}
					if _, err := render(t, env, rule.DescriptionTemplate, object.Object); err != nil {
						t.Errorf("rule %s: descriptionTemplate: %v", rule.Name, err)
					}
					if want, ok := test.Messages[rule.Name]; ok && message != want {
						t.Errorf("rule %s: message\n got %q\nwant %q", rule.Name, message, want)
					}
				}
				want := append([]string(nil), test.Fires...)
				sort.Strings(got)
				sort.Strings(want)
				if !slices.Equal(got, want) {
					t.Errorf("fired %v, want %v", got, want)
				}
				for rule := range test.Messages {
					if !slices.Contains(want, rule) {
						t.Errorf("messages pins %s, which the case does not expect to fire", rule)
					}
				}
				if len(want) == 0 {
					quiet[policy.Metadata.Name] = true
				}
			})
		}
	}
	for name, policy := range policies {
		if !quiet[name] {
			t.Errorf("policy %s has no case on which no rule fires", name)
		}
		for _, rule := range policy.Spec.Rules {
			if !fired[name][rule.Name] {
				t.Errorf("policy %s rule %s fires in no case", name, rule.Name)
			}
		}
	}
}
