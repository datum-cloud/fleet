package assetnote

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// TestWebhooksMatchOnlyNotes pins the packaged rules to note writes, so when
// fleet-registration is down only note creates and updates fail. The delete
// webhook fails open, so a delete, a namespace's cascade included, never
// waits on fleet-registration.
func TestWebhooksMatchOnlyNotes(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "components", "device-operations", "asset-note-webhook.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rule := func(operations ...admissionregistrationv1.OperationType) []admissionregistrationv1.RuleWithOperations {
		scope := admissionregistrationv1.NamespacedScope
		return []admissionregistrationv1.RuleWithOperations{{Operations: operations, Rule: admissionregistrationv1.Rule{
			APIGroups: []string{"fleet.datumapis.com"}, APIVersions: []string{"v1alpha1"}, Resources: []string{Resource}, Scope: &scope,
		}}}
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var mutating, validating int
	for {
		var raw map[string]any
		if err := decoder.Decode(&raw); err != nil {
			break
		}
		document, _ := yaml.Marshal(raw)
		switch raw["kind"] {
		case "MutatingWebhookConfiguration":
			var config admissionregistrationv1.MutatingWebhookConfiguration
			if err := yaml.UnmarshalStrict(document, &config); err != nil {
				t.Fatal(err)
			}
			for _, webhook := range config.Webhooks {
				mutating++
				if !reflect.DeepEqual(webhook.Rules, rule(admissionregistrationv1.Create)) || webhook.ObjectSelector != nil || webhook.NamespaceSelector != nil {
					t.Fatalf("%s rules = %+v", webhook.Name, webhook.Rules)
				}
			}
		case "ValidatingWebhookConfiguration":
			var config admissionregistrationv1.ValidatingWebhookConfiguration
			if err := yaml.UnmarshalStrict(document, &config); err != nil {
				t.Fatal(err)
			}
			want := map[string]struct {
				rules  []admissionregistrationv1.RuleWithOperations
				policy admissionregistrationv1.FailurePolicyType
			}{
				"author.assetnotes.fleet.datumapis.com":  {rule(admissionregistrationv1.Create, admissionregistrationv1.Update), admissionregistrationv1.Fail},
				"deletes.assetnotes.fleet.datumapis.com": {rule(admissionregistrationv1.Delete), admissionregistrationv1.Ignore},
			}
			for _, webhook := range config.Webhooks {
				validating++
				expected, ok := want[webhook.Name]
				if !ok || !reflect.DeepEqual(webhook.Rules, expected.rules) || webhook.FailurePolicy == nil || *webhook.FailurePolicy != expected.policy ||
					webhook.ObjectSelector != nil || webhook.NamespaceSelector != nil {
					t.Fatalf("%s rules = %+v", webhook.Name, webhook.Rules)
				}
			}
		default:
			t.Fatalf("unexpected %v", raw["kind"])
		}
	}
	if mutating != 1 || validating != 2 {
		t.Fatalf("got %d mutating and %d validating webhooks, want one mutating, and one validating for writes and one for deletes", mutating, validating)
	}
}
