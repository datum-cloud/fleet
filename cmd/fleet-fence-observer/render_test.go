package main

import (
	"reflect"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/site"
	rbac "k8s.io/api/rbac/v1"
)

func TestRenderedMemberPrivileges(t *testing.T) {
	pins := coordination.FencePins{MemberBinding: site.MemberBinding{Device: "default/server", UID: "device", Project: "provider", Cell: "west", EnrollmentID: strings.Repeat("a", 64)}, AuthorityUID: "authority", JournalUID: "journal"}
	items := memberBundle(pins, "example.invalid/member@sha256:"+strings.Repeat("b", 64))["items"].([]object)
	report := coordination.ReportName(pins.Device)
	sum := coordination.Digest(pins.UID)
	want := map[string][2]string{"configmaps": {"get", "fleet-credential-authority"}, "devicecommissioningjournals": {"get", "device-" + sum[:32] + "." + sum[32:]}, "machineallocationhandoffs": {"get", report}, "machineallocationhandoffs/status": {"update", report}}
	for _, rule := range items[1]["rules"].([]rbac.PolicyRule) {
		if len(rule.Resources) != 1 {
			t.Fatal(rule)
		}
		resource := rule.Resources[0]
		if resource == "configmaps" {
			if len(rule.ResourceNames) != 3 || rule.ResourceNames[1] != coordination.CutoverReceiptName || rule.ResourceNames[2] != coordination.CutoverGrantName {
				t.Fatal(rule)
			}
			rule.ResourceNames = rule.ResourceNames[:1]
		}
		pair, ok := want[resource]
		if !ok || !reflect.DeepEqual(rule.ResourceNames, []string{pair[1]}) || !reflect.DeepEqual(rule.Verbs, []string{pair[0]}) {
			t.Fatal(rule)
		}
		delete(want, resource)
	}
	if len(want) != 0 {
		t.Fatal(want)
	}
	pod := items[3]["spec"].(object)["template"].(object)["spec"].(object)
	if pod["volumes"] != nil || pod["initContainers"] != nil || pod["serviceAccountName"] != "running-host-fence-observer" {
		t.Fatal(pod)
	}
	containers := pod["containers"].([]object)
	if len(containers) != 1 || !reflect.DeepEqual(containers[0]["command"], []string{"/usr/local/bin/fleet-fence-observer"}) {
		t.Fatal(containers)
	}
}
