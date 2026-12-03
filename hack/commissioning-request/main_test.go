package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The printed approval and commissioning are what custody computes from the
// plan and Device as the API server returns them, so the plan qualifies and
// admission's exact-copy check passes.
func TestItPrintsWhatCustodyComputes(t *testing.T) {
	dir := t.TempDir()
	plan := &ops.DeviceCommissioningPlan{TypeMeta: metav1.TypeMeta{APIVersion: ops.GroupVersion.String(), Kind: "DeviceCommissioningPlan"},
		ObjectMeta: metav1.ObjectMeta{Name: "example-plan", Namespace: "default", UID: "00000000-0000-4000-8000-000000000a01", Generation: 1},
		Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "plan-author@example.com"},
			DeviceSelector: metav1.LabelSelector{MatchLabels: map[string]string{"fleet.datumapis.com/hardware-model": "example"}},
			Content: ops.CommissioningPlanContent{
				Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: "amd64", Cores: 2}, Memory: ops.InspectionValue{Capacity: "2Gi"},
					Disks: ops.InspectionDisks{Count: 1, MinCapacity: "2Gi"}, Interfaces: ops.InspectionCount{Count: 1}},
				BurnIn: ops.CommissioningBurnIn{Image: ops.ImageInput{Name: "burn-in", Digest: "sha256:" + string(bytes.Repeat([]byte("b"), 64))}, Duration: metav1.Duration{Duration: time.Minute}},
			},
			EvidenceLifetime: metav1.Duration{Duration: 24 * time.Hour}}}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default", UID: "00000000-0000-4000-8000-000000000d01"}}
	write := func(name string, value any) string {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	planFile, deviceFile := write("plan.json", plan), write("device.json", device)

	var out bytes.Buffer
	if err := run([]string{"approval", "--plan", planFile, "--username", "plan-approver@example.com"}, &out); err != nil {
		t.Fatal(err)
	}
	var approval ops.DeviceCommissioningPlanApproval
	if err := json.Unmarshal(out.Bytes(), &approval); err != nil {
		t.Fatal(err)
	}
	want, err := custody.NewApproval(plan, ops.Creator{Username: "plan-approver@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if approval.Kind != "DeviceCommissioningPlanApproval" || approval.Name != want.Name || approval.Spec != want.Spec {
		t.Fatalf("approval = %+v, want %+v", approval, want)
	}

	out.Reset()
	if err := run([]string{"commission", "--plan", planFile, "--device", deviceFile, "--username", "operator@example.com", "--reason", "intake"}, &out); err != nil {
		t.Fatal(err)
	}
	var operation ops.DeviceCommissioning
	if err := json.Unmarshal(out.Bytes(), &operation); err != nil {
		t.Fatal(err)
	}
	reference, err := custody.PlanReferenceOf(plan)
	if err != nil {
		t.Fatal(err)
	}
	if operation.Kind != "DeviceCommissioning" || operation.Labels[ops.LabelDeviceUID] != string(device.UID) || operation.Spec.Plan.PlanReference != reference ||
		operation.Spec.Plan.Approval != want.Name || operation.Spec.DeviceRef.Name != device.Name || operation.Spec.Creator.Username != "operator@example.com" {
		t.Fatalf("commissioning = %+v", operation)
	}

	t.Run("SSH request carries server UID and no approval", func(t *testing.T) {
		sshPlan := plan.DeepCopyObject().(*ops.DeviceCommissioningPlan)
		sshPlan.Spec.Content.BurnIn.Method = ops.RunningHostSSH
		path := write("ssh.json", sshPlan)
		out.Reset()
		if err := run([]string{"commission", "--plan", path, "--device", deviceFile, "--username", "operator", "--reason", "test"}, &out); err != nil {
			t.Fatal(err)
		}
		var ssh ops.DeviceCommissioning
		if err := json.Unmarshal(out.Bytes(), &ssh); err != nil {
			t.Fatal(err)
		}
		ref, err := custody.PlanReferenceOf(sshPlan)
		if err != nil || ssh.Spec.Plan.PlanReference != ref || ssh.Spec.Plan.PlanUID != string(sshPlan.UID) || bytes.Contains(out.Bytes(), []byte(`"approval"`)) {
			t.Fatal("incorrect SSH request", out.String(), err)
		}
		if err := run([]string{"approval", "--plan", path, "--username", "owner"}, &out); err == nil {
			t.Fatal("printed SSH approval")
		}
	})
	t.Run("diagnostic request needs a passing preflight record", func(t *testing.T) {
		diagPlan := plan.DeepCopyObject().(*ops.DeviceCommissioningPlan)
		diagPlan.Spec.Content.BurnIn.Method = ops.HTTPSBootDiagnostic
		path := write("diag.json", diagPlan)
		now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
		good := func() map[string]any {
			return map[string]any{"deviceUID": string(device.UID), "recordedBy": "person@example.com", "recordedAt": now.Add(-10 * time.Minute).Format(time.RFC3339),
				"checks": map[string]any{"secureBoot": "Disabled", "httpBootAttribute": "Enabled", "pendingBIOSSettings": 0, "bmcClockOffsetSeconds": 3, "hostClockOffsetSeconds": -2,
					"bootOverrideEnabled": "Disabled", "httpBootURI": "Empty", "bootOrder": []string{"Boot0000", "Boot0001"}, "bootNext": "", "hostOS": "Up"}}
		}
		commission := func(args ...string) error {
			out.Reset()
			return runAt(append([]string{"commission", "--plan", path, "--device", deviceFile, "--username", "operator", "--reason", "diagnose"}, args...), &out, now)
		}
		if err := commission(); err == nil {
			t.Fatal("printed a diagnostic without a preflight record")
		}
		record := write("preflight.json", good())
		if err := commission("--preflight", record); err != nil {
			t.Fatal(err)
		}
		var diag ops.DeviceCommissioning
		if err := json.Unmarshal(out.Bytes(), &diag); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		if reason := diag.Spec.Authority.ServiceRequest.Reason; reason != custody.WithPreflight("diagnose", data) || !custody.PreflightNamed(reason) {
			t.Fatalf("reason %q does not name the record", reason)
		}
		if err := run([]string{"approval", "--plan", path, "--username", "owner"}, &out); err == nil {
			t.Fatal("printed a diagnostic approval")
		}
		if err := run([]string{"commission", "--plan", planFile, "--device", deviceFile, "--username", "operator", "--reason", "intake", "--preflight", record}, &out); err == nil {
			t.Fatal("accepted a preflight record for another method")
		}
		failing := map[string]func(map[string]any){
			"other Device":   func(r map[string]any) { r["deviceUID"] = "00000000-0000-4000-8000-000000000d02" },
			"no person":      func(r map[string]any) { r["recordedBy"] = "" },
			"stale":          func(r map[string]any) { r["recordedAt"] = now.Add(-3 * time.Hour).Format(time.RFC3339) },
			"future":         func(r map[string]any) { r["recordedAt"] = now.Add(time.Hour).Format(time.RFC3339) },
			"no time":        func(r map[string]any) { delete(r, "recordedAt") },
			"unknown field":  func(r map[string]any) { r["skipped"] = true },
			"secure boot on": func(r map[string]any) { r["checks"].(map[string]any)["secureBoot"] = "Enabled" },
			"attribute off":  func(r map[string]any) { r["checks"].(map[string]any)["httpBootAttribute"] = "Disabled" },
			"pending BIOS":   func(r map[string]any) { r["checks"].(map[string]any)["pendingBIOSSettings"] = 1 },
			"BMC clock":      func(r map[string]any) { r["checks"].(map[string]any)["bmcClockOffsetSeconds"] = 61 },
			"host clock":     func(r map[string]any) { r["checks"].(map[string]any)["hostClockOffsetSeconds"] = -61 },
			"override":       func(r map[string]any) { r["checks"].(map[string]any)["bootOverrideEnabled"] = "Once" },
			"URI set":        func(r map[string]any) { r["checks"].(map[string]any)["httpBootURI"] = "https://198.51.100.1/x.efi" },
			"no BootOrder":   func(r map[string]any) { r["checks"].(map[string]any)["bootOrder"] = []string{} },
			"host down":      func(r map[string]any) { r["checks"].(map[string]any)["hostOS"] = "Unknown" },
			"unknown check":  func(r map[string]any) { r["checks"].(map[string]any)["skipped"] = "yes" },
		}
		for _, check := range []string{"secureBoot", "httpBootAttribute", "pendingBIOSSettings", "bmcClockOffsetSeconds", "hostClockOffsetSeconds", "bootOverrideEnabled", "httpBootURI", "bootOrder", "bootNext", "hostOS"} {
			failing["missing "+check] = func(r map[string]any) { delete(r["checks"].(map[string]any), check) }
		}
		for name, mutate := range failing {
			r := good()
			mutate(r)
			if err := commission("--preflight", write("bad.json", r)); err == nil {
				t.Errorf("%s: printed a diagnostic", name)
			}
			if out.Len() != 0 {
				t.Errorf("%s: printed output", name)
			}
		}
	})
	// A plan written by hand, without the server's UID and generation, would
	// name an approval that qualifies nothing.
	bare := write("bare.json", &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "example-plan"}, Spec: plan.Spec})
	if err := run([]string{"approval", "--plan", bare, "--username", "plan-approver@example.com"}, &out); err == nil {
		t.Fatal("a plan without a UID was accepted")
	}
}
