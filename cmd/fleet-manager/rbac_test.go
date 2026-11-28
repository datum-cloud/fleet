package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// TestLeaderElectionRoleGrantsLeaseEvents pins the packaged leader-election
// Role: the lease recorder needs namespaced create and patch on core events,
// or its events are rejected and lost.
func TestLeaderElectionRoleGrantsLeaseEvents(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "base", "manager", "leader-election-role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.Role
	if err := yaml.UnmarshalStrict(data, &role); err != nil {
		t.Fatal(err)
	}
	if role.Kind != "Role" || role.Namespace != "fleet-system" {
		t.Fatalf("leader-election role must be a namespaced Role in fleet-system, got %s in %q", role.Kind, role.Namespace)
	}
	for _, verb := range []string{"create", "patch"} {
		granted := false
		for _, rule := range role.Rules {
			if slices.Contains(rule.APIGroups, "") && slices.Contains(rule.Resources, "events") && slices.Contains(rule.Verbs, verb) {
				granted = true
			}
		}
		if !granted {
			t.Errorf("leader-election role does not grant %s on core events", verb)
		}
	}
}
