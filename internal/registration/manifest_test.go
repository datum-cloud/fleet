package registration

import (
	"os"
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"sigs.k8s.io/yaml"
)

// The packaged webhooks are fail-closed over every MachineCapacity write and
// every DeviceClaim delete. Neither is narrowed by a match condition or a
// selector, so no capacity escapes the registration rules under another name.
// The DeviceClaim model check is narrowed by one match condition to the
// writes that set the model: every create, and an update that changes it.
func TestPackagedWebhookFencesEveryCapacity(t *testing.T) {
	data, err := os.ReadFile("../../config/components/registration-admission/webhook.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var configuration admissionregistrationv1.ValidatingWebhookConfiguration
	if err := yaml.UnmarshalStrict(data, &configuration); err != nil {
		t.Fatal(err)
	}
	if len(configuration.Webhooks) != 3 {
		t.Fatalf("want the capacity webhook, the DeviceClaim guard and the DeviceClaim model check, got %d", len(configuration.Webhooks))
	}
	want := map[string]struct {
		path      string
		group     string
		versions  []string
		resources []string
		verbs     []admissionregistrationv1.OperationType
	}{
		"registration.fleet.datumapis.com": {"/validate-registration", "metal.datumapis.com", []string{"v1alpha1"}, []string{"machinecapacities", "machinecapacities/status"},
			[]admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete}},
		"deviceclaims.registration.fleet.datumapis.com": {ClaimDeletionPath, "fleet.datumapis.com", []string{"*"}, []string{"deviceclaims"},
			[]admissionregistrationv1.OperationType{admissionregistrationv1.Delete}},
		"models.deviceclaims.registration.fleet.datumapis.com": {ClaimModelPath, "fleet.datumapis.com", []string{"*"}, []string{"deviceclaims"},
			[]admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}},
	}
	const setsTheModel = "request.operation == 'CREATE' || !has(oldObject.spec.deviceTypeRef) || (has(object.spec.deviceTypeRef) && object.spec.deviceTypeRef != oldObject.spec.deviceTypeRef)"
	for _, webhook := range configuration.Webhooks {
		expected, ok := want[webhook.Name]
		if !ok {
			t.Fatalf("unexpected webhook %s", webhook.Name)
		}
		if webhook.FailurePolicy == nil || *webhook.FailurePolicy != admissionregistrationv1.Fail || webhook.SideEffects == nil || *webhook.SideEffects != admissionregistrationv1.SideEffectClassNone || webhook.MatchPolicy == nil || *webhook.MatchPolicy != admissionregistrationv1.Equivalent {
			t.Fatalf("%s must fail closed, be side-effect free and match equivalent versions", webhook.Name)
		}
		if webhook.TimeoutSeconds == nil || *webhook.TimeoutSeconds != 20 {
			t.Fatalf("%s timeout drifted", webhook.Name)
		}
		if webhook.NamespaceSelector != nil || webhook.ObjectSelector != nil {
			t.Fatalf("%s must not be narrowed by selectors", webhook.Name)
		}
		if expected.path == ClaimModelPath {
			if len(webhook.MatchConditions) != 1 || strings.Join(strings.Fields(webhook.MatchConditions[0].Expression), " ") != setsTheModel {
				t.Fatalf("%s must match every create and every update that changes the model: %+v", webhook.Name, webhook.MatchConditions)
			}
		} else if len(webhook.MatchConditions) != 0 {
			t.Fatalf("%s must not be narrowed by match conditions", webhook.Name)
		}
		if webhook.ClientConfig.URL == nil || !strings.HasSuffix(*webhook.ClientConfig.URL, ":9443"+expected.path) {
			t.Fatalf("%s serves the wrong path: %v", webhook.Name, webhook.ClientConfig.URL)
		}
		if len(webhook.Rules) != 1 {
			t.Fatalf("%s must have exactly one rule", webhook.Name)
		}
		rule := webhook.Rules[0]
		if !slices.Equal(rule.APIGroups, []string{expected.group}) || !slices.Equal(rule.APIVersions, expected.versions) || !slices.Equal(rule.Resources, expected.resources) || !slices.Equal(rule.Operations, expected.verbs) || rule.Scope == nil || *rule.Scope != admissionregistrationv1.NamespacedScope {
			t.Fatalf("%s rule drifted: %+v", webhook.Name, rule)
		}
	}
}
