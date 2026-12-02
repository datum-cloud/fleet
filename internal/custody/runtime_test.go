package custody

import (
	"encoding/json"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRuntimeInstallationRejectsLegacySuccessEvidence(t *testing.T) {
	kind := DeviceInstallationKind()
	operation := &ops.DeviceInstallation{Spec: ops.DeviceInstallationSpec{RuntimeNetwork: &ops.RuntimeNetworkInput{}}}
	evidence := ops.InstallationEvidence{Steps: []ops.StepEvidence{{Name: "installer", CompletedAt: metav1.Now()}, {Name: "disk", CompletedAt: metav1.Now()}}}
	encoded, _ := json.Marshal(evidence)
	if _, err := kind.Evidence(operation, encoded); err == nil {
		t.Fatal("legacy disk/Off evidence accepted for runtime installation")
	}
	evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: "runtime-network-transition", CompletedAt: metav1.Now()}, ops.StepEvidence{Name: "runtime-authenticated", CompletedAt: metav1.Now()})
	encoded, _ = json.Marshal(evidence)
	if _, err := kind.Evidence(operation, encoded); err != nil {
		t.Fatal(err)
	}
	evidence.Steps = append(evidence.Steps, evidence.Steps[0])
	encoded, _ = json.Marshal(evidence)
	if _, err := kind.Evidence(operation, encoded); err == nil {
		t.Fatal("duplicate runtime evidence accepted")
	}
}

func TestRuntimeV2InstallationRejectsLegacySuccessEvidence(t *testing.T) {
	operation := &ops.DeviceInstallation{Spec: ops.DeviceInstallationSpec{RuntimeV2: &ops.RuntimeInstallationV2Input{}}}
	evidence := ops.InstallationEvidence{Steps: []ops.StepEvidence{{Name: "installer", CompletedAt: metav1.Now()}, {Name: "disk", CompletedAt: metav1.Now()}}}
	raw, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DeviceInstallationKind().Evidence(operation, raw); err == nil {
		t.Fatal("v2 accepted console-only success")
	}
	evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: "runtime-network-transition", CompletedAt: metav1.Now()}, ops.StepEvidence{Name: "runtime-authenticated", CompletedAt: metav1.Now()})
	raw, err = json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DeviceInstallationKind().Evidence(operation, raw); err == nil {
		t.Fatal("experimental boot evidence satisfied legacy installation success")
	}
}
