package main

import (
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/site"
	rbac "k8s.io/api/rbac/v1"
)

type object = map[string]any

func hubReport(pins coordination.FencePins) object {
	name := coordination.ReportName(pins.Device)
	api := coordination.Resource.GroupVersion().String()
	report := object{"apiVersion": api, "kind": coordination.Kind, "metadata": object{"namespace": namespace, "name": name, "labels": object{coordination.CellLabel: pins.Cell, coordination.RoleLabel: coordination.RoleReport}}, "spec": coordination.Spec{Cell: pins.Cell, Device: pins.Device}}
	policy := object{"apiVersion": "policy.karmada.io/v1alpha1", "kind": "PropagationPolicy", "metadata": object{"namespace": namespace, "name": name}, "spec": object{"conflictResolution": "Abort", "resourceSelectors": []object{{"apiVersion": api, "kind": coordination.Kind, "name": name}}, "placement": object{"clusterAffinity": object{"clusterNames": []string{pins.Cell}}}}}
	return object{"apiVersion": "v1", "kind": "List", "items": []object{report, policy}}
}

func memberBundle(pins coordination.FencePins, image string) object {
	const account = "running-host-fence-observer"
	report := coordination.ReportName(pins.Device)
	sum := coordination.Digest(pins.UID)
	journal := "device-" + sum[:32] + "." + sum[32:]
	meta := object{"namespace": namespace, "name": account}
	rule := func(group, resource, name, verb string) rbac.PolicyRule {
		return rbac.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, ResourceNames: []string{name}, Verbs: []string{verb}}
	}
	rules := []rbac.PolicyRule{rule("", "configmaps", "fleet-credential-authority", "get"), rule(site.JournalResource.Group, site.JournalResource.Resource, journal, "get"), rule(coordination.Resource.Group, coordination.Resource.Resource, report, "get"), rule(coordination.Resource.Group, coordination.Resource.Resource+"/status", report, "update")}
	args := []string{"--cell=" + pins.Cell, "--project=" + pins.Project, "--device=" + pins.Device, "--device-uid=" + pins.UID, "--authority-uid=" + pins.AuthorityUID, "--journal-uid=" + pins.JournalUID, "--journal-binding=" + pins.EnrollmentID}
	rules[0].ResourceNames = append(rules[0].ResourceNames, coordination.CutoverReceiptName, coordination.CutoverGrantName)
	labels := object{"app": account}
	container := object{"name": "observer", "command": []string{"/usr/local/bin/fleet-fence-observer"}, "args": args, "image": image, "securityContext": object{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": object{"drop": []string{"ALL"}}}}
	pod := object{"serviceAccountName": account, "securityContext": object{"runAsNonRoot": true, "seccompProfile": object{"type": "RuntimeDefault"}}, "containers": []object{container}}
	return object{"apiVersion": "v1", "kind": "List", "items": []object{
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": meta},
		{"apiVersion": rbac.SchemeGroupVersion.String(), "kind": "Role", "metadata": meta, "rules": rules},
		{"apiVersion": rbac.SchemeGroupVersion.String(), "kind": "RoleBinding", "metadata": meta, "roleRef": rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: account}, "subjects": []rbac.Subject{{Kind: "ServiceAccount", Namespace: namespace, Name: account}}},
		{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": meta, "spec": object{"replicas": 1, "strategy": object{"type": "Recreate"}, "selector": object{"matchLabels": labels}, "template": object{"metadata": object{"labels": labels}, "spec": pod}}},
	}}
}
