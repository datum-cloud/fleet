package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

func readManifest(t *testing.T, name string, into any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "base", "manager", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(data, into); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// TestLeaderElectionCanRecordEvents requires the manager's service account,
// in the namespace that holds its lease, to manage the lease and to create
// and patch the core Events leader election records there.
func TestLeaderElectionCanRecordEvents(t *testing.T) {
	var deployment appsv1.Deployment
	readManifest(t, "deployment.yaml", &deployment)
	account := deployment.Spec.Template.Spec.ServiceAccountName
	var namespace string
	for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
		if value, ok := strings.CutPrefix(arg, "--leader-election-namespace="); ok {
			namespace = value
		}
	}
	if account == "" || namespace == "" {
		t.Fatalf("service account %q, leader-election namespace %q", account, namespace)
	}

	var binding rbacv1.RoleBinding
	readManifest(t, "leader-election-role-binding.yaml", &binding)
	var role rbacv1.Role
	readManifest(t, "leader-election-role.yaml", &role)
	subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: account, Namespace: deployment.Namespace}
	if binding.Namespace != namespace || binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != role.Name || !slices.Contains(binding.Subjects, subject) {
		t.Fatalf("binding = %+v, want %s bound to %s in %s", binding, account, role.Name, namespace)
	}
	if role.Namespace != namespace {
		t.Fatalf("role namespace = %s, want %s", role.Namespace, namespace)
	}
	allows := func(group, resource, verb string) bool {
		return slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
			return slices.Contains(rule.APIGroups, group) && slices.Contains(rule.Resources, resource) && slices.Contains(rule.Verbs, verb) && len(rule.ResourceNames) == 0
		})
	}
	for _, verb := range []string{"get", "create", "update"} {
		if !allows("coordination.k8s.io", "leases", verb) {
			t.Errorf("the role cannot %s leases", verb)
		}
	}
	for _, verb := range []string{"create", "patch"} {
		if !allows("", "events", verb) {
			t.Errorf("the role cannot %s core events", verb)
		}
	}
}
