package custody

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestHTTPSBootDiagnosticAdmitsOnTheBoundMember(t *testing.T) {
	h := startEnv(t)
	device := h.verified("physical-host", uid(401), testKeyA)
	device.Labels = map[string]string{runningHostTargetLabel: string(device.UID)}
	device.Spec.BMC.Endpoint = "https://192.0.2.1:443"
	if err := h.admin.Update(h.ctx, device); err != nil {
		t.Fatal(err)
	}
	h.discover(device, testKeyA, h.clock.Now())
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "diag-plan", Namespace: "default"}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: staffUser, UID: "staff"}, DeviceSelector: metav1.LabelSelector{MatchLabels: device.Labels}, Content: planContent(time.Minute), EvidenceLifetime: metav1.Duration{Duration: time.Hour}}}
	plan.Spec.Content.BurnIn.Method = ops.HTTPSBootDiagnostic
	h.create(plan)
	operation, err := NewCommissioning(device, plan, plan.Spec.Creator, WithPreflight("diagnose", []byte("record")))
	if err != nil {
		t.Fatal(err)
	}
	if operation.Spec.Plan.PlanUID == "" || operation.Spec.Plan.Approval != "" {
		t.Fatalf("a bound diagnostic pins the plan UID, not an approval: %+v", operation.Spec.Plan.ApprovedPlanReference)
	}
	h.create(operation)
	binding := ops.RunningHostBinding{Cell: testSite, DeviceName: device.Name, DeviceUID: string(device.UID), JournalUID: uid(403), JournalBindingID: testKeyA, BMCEndpoint: device.Spec.BMC.Endpoint, SystemID: "System-1", SystemUUID: device.Spec.Identity.SystemUUID, BMCPin: testKeyA, BMCSecret: ops.PinnedSecretReference{Namespace: "bmc", Name: "host", UID: uid(404)}, Endpoint: "192.0.2.2:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), KeyFingerprint: "SHA256:" + strings.Repeat("B", 42) + "A", SSHSecret: ops.PinnedSecretReference{Namespace: "fleet-running-host-ssh", Name: "host", UID: uid(405)}}
	h.coord.Sites = pinnedPhysicalSites{h.sites, &RunningHostAuthority{UID: uid(406), Binding: binding}}
	h.settle(device.Name)
	status := h.requirePhase(operation, ops.PhaseAdmitted, "")
	encoded, _ := json.Marshal(binding)
	if status.Snapshot == nil || status.Snapshot.Extra[RunningHostBindingKey] != string(encoded) {
		t.Fatal("the diagnostic was not admitted on the pinned member binding")
	}
}

func TestHTTPSBootDiagnosticRefusedWithoutPreflight(t *testing.T) {
	h := startEnv(t)
	device := h.verified("unchecked-host", uid(421), testKeyA)
	device.Labels = map[string]string{runningHostTargetLabel: string(device.UID)}
	device.Spec.BMC.Endpoint = "https://192.0.2.1:443"
	if err := h.admin.Update(h.ctx, device); err != nil {
		t.Fatal(err)
	}
	h.discover(device, testKeyA, h.clock.Now())
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "unchecked-plan", Namespace: "default"}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: staffUser, UID: "staff"}, DeviceSelector: metav1.LabelSelector{MatchLabels: device.Labels}, Content: planContent(time.Minute), EvidenceLifetime: metav1.Duration{Duration: time.Hour}}}
	plan.Spec.Content.BurnIn.Method = ops.HTTPSBootDiagnostic
	h.create(plan)
	operation, err := NewCommissioning(device, plan, plan.Spec.Creator, "diagnose; preflight sha256:not-a-digest")
	if err != nil {
		t.Fatal(err)
	}
	h.create(operation)
	binding := ops.RunningHostBinding{Cell: testSite, DeviceName: device.Name, DeviceUID: string(device.UID), JournalUID: uid(423), JournalBindingID: testKeyA, BMCEndpoint: device.Spec.BMC.Endpoint, SystemID: "System-1", SystemUUID: device.Spec.Identity.SystemUUID, BMCPin: testKeyA, BMCSecret: ops.PinnedSecretReference{Namespace: "bmc", Name: "host", UID: uid(424)}, Endpoint: "192.0.2.2:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), KeyFingerprint: "SHA256:" + strings.Repeat("B", 42) + "A", SSHSecret: ops.PinnedSecretReference{Namespace: "fleet-running-host-ssh", Name: "host", UID: uid(425)}}
	h.coord.Sites = pinnedPhysicalSites{h.sites, &RunningHostAuthority{UID: uid(426), Binding: binding}}
	h.settle(device.Name)
	h.requirePhase(operation, ops.PhaseFailed, ReasonPreflightNotRecorded)
	if custody := h.custody(device.Name); custody.Spec.ActiveOperation != nil || custody.Spec.RecoveryHold != nil {
		t.Fatalf("a refused diagnostic changed custody: %+v", custody.Spec)
	}
}

func TestPreflightNamed(t *testing.T) {
	for reason, want := range map[string]bool{
		WithPreflight("diagnose", []byte("record")): true,
		"diagnose": false,
		"; preflight sha256:" + strings.Repeat("a", 64):                           false,
		"diagnose; preflight sha256:" + strings.Repeat("A", 64):                   false,
		"diagnose; preflight sha256:" + strings.Repeat("a", 63):                   false,
		"diagnose; preflight sha256:" + strings.Repeat("a", 64) + " and more":     false,
		"diagnose; preflight sha256:" + strings.Repeat("a", 64) + "\nsecond line": false,
	} {
		if PreflightNamed(reason) != want {
			t.Errorf("PreflightNamed(%q) = %v", reason, !want)
		}
	}
}

func TestHTTPSBootDiagnosticRefusedWhileHeld(t *testing.T) {
	h := startEnv(t)
	device := h.verified("held-host", uid(411), testKeyA)
	device.Labels = map[string]string{runningHostTargetLabel: string(device.UID)}
	device.Spec.BMC.Endpoint = "https://192.0.2.1:443"
	if err := h.admin.Update(h.ctx, device); err != nil {
		t.Fatal(err)
	}
	h.discover(device, testKeyA, h.clock.Now())
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "held-plan", Namespace: "default"}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: staffUser, UID: "staff"}, DeviceSelector: metav1.LabelSelector{MatchLabels: device.Labels}, Content: planContent(time.Minute), EvidenceLifetime: metav1.Duration{Duration: time.Hour}}}
	plan.Spec.Content.BurnIn.Method = ops.HTTPSBootDiagnostic
	h.create(plan)
	custody := h.custody(device.Name)
	custody.Spec.RecoveryHold = &ops.RecoveryHold{OperationReference: ops.OperationReference{Kind: "DeviceCommissioning", Name: "earlier"}, Fence: custody.Spec.Fence, Since: metav1.NewTime(h.clock.Now()), Reason: ReasonRebuilt}
	if err := h.admin.Update(h.ctx, custody); err != nil {
		t.Fatal(err)
	}
	operation, err := NewCommissioning(device, plan, plan.Spec.Creator, WithPreflight("diagnose-held", []byte("record")))
	if err != nil {
		t.Fatal(err)
	}
	h.create(operation)
	h.settle(device.Name)
	h.requirePhase(operation, ops.PhaseFailed, ReasonRecoveryHold)
	if held := h.custody(device.Name); held.Spec.RecoveryHold == nil || held.Spec.ActiveOperation != nil {
		t.Fatalf("the hold changed: %+v", held.Spec)
	}
}

func TestDiagnosticNeverSettlesAHold(t *testing.T) {
	kind := DeviceCommissioningKind()
	hold := ops.RecoveryHold{OperationReference: ops.OperationReference{Kind: "DeviceCommissioning", Name: "earlier"}}
	for method, want := range map[string]bool{"": true, ops.RunningHostSSH: true, ops.HTTPSBootDiagnostic: false} {
		operation := &ops.DeviceCommissioning{}
		operation.Spec.Plan.Content.BurnIn.Method = method
		if got := (&Coordinator{}).settlesHold(&kind, hold, operation); got != want {
			t.Errorf("%q settles a held commissioning: %v", method, got)
		}
	}
}

func diagnosticEvidence(plan ops.CommissioningPlanInput) ops.CommissioningEvidence {
	at := metav1.NewTime(time.Now())
	var steps []ops.StepEvidence
	for _, name := range HTTPSBootDiagnosticSteps {
		steps = append(steps, ops.StepEvidence{Name: name, CompletedAt: at})
	}
	return ops.CommissioningEvidence{Plan: plan.ApprovedPlanReference, Result: ops.CommissioningFailed, FailedPhase: ops.PhaseBurnIn, Mismatches: []string{"diagnostic only"},
		SerialNumber: "serial", SystemUUID: "uuid", BMCPublicKeySHA256: testKeyA, Steps: steps,
		BurnIn: &ops.BurnInEvidence{Method: ops.HTTPSBootDiagnostic, WorkloadDigest: plan.Content.BurnIn.Image.Digest, Result: ops.BurnInPassed, StartedAt: at, CompletedAt: at,
			HTTPSBoot: &ops.HTTPSBootEvidence{BootURI: "https://192.0.2.152/boot/v1/ipxe.efi", SourceAddress: "192.0.2.21", LoaderDeliveredAt: &at, LoaderBytes: 1, MarkerAt: &at, MarkerMAC: "02:00:00:00:00:01", OriginalURI: "Null", RestoredURI: "Empty", Restored: true, OverrideConsumed: true}}}
}

func TestHTTPSBootDiagnosticEvidence(t *testing.T) {
	content := planContent(time.Minute)
	content.BurnIn.Method = ops.HTTPSBootDiagnostic
	plan := ops.CommissioningPlanInput{ApprovedPlanReference: ops.ApprovedPlanReference{PlanReference: ops.PlanReference{Name: "diag", Generation: 1, Digest: "sha256:" + strings.Repeat("e", 64)}, PlanUID: "plan-uid"}, Content: content}
	snapshot := &ops.DeviceSnapshot{SystemUUID: "uuid", BMCPublicKeySHA256: testKeyA, Extra: map[string]string{SnapshotSerialNumber: "serial"}}
	operation := &ops.DeviceCommissioning{Spec: ops.DeviceCommissioningSpec{Plan: plan}, Status: ops.OperationStatus{Snapshot: snapshot}}
	validate := func(evidence ops.CommissioningEvidence) error {
		data, _ := json.Marshal(evidence)
		_, err := DeviceCommissioningKind().Evidence(operation, data)
		return err
	}
	if err := validate(diagnosticEvidence(plan)); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*ops.CommissioningEvidence){
		"passed commissioning": func(e *ops.CommissioningEvidence) {
			e.Result, e.FailedPhase, e.Mismatches = ops.CommissioningPassed, "", nil
		},
		"unverified restore":  func(e *ops.CommissioningEvidence) { e.BurnIn.HTTPSBoot.Restored = false },
		"no boot evidence":    func(e *ops.CommissioningEvidence) { e.BurnIn.HTTPSBoot = nil },
		"another loader":      func(e *ops.CommissioningEvidence) { e.BurnIn.WorkloadDigest = "sha256:" + strings.Repeat("0", 64) },
		"steps out of order":  func(e *ops.CommissioningEvidence) { e.Steps[1], e.Steps[2] = e.Steps[2], e.Steps[1] },
		"missing step":        func(e *ops.CommissioningEvidence) { e.Steps = e.Steps[:4] },
		"pass without marker": func(e *ops.CommissioningEvidence) { e.BurnIn.HTTPSBoot.MarkerAt = nil },
		"fail with delivery":  func(e *ops.CommissioningEvidence) { e.BurnIn.Result = ops.BurnInFailed },
		"another method":      func(e *ops.CommissioningEvidence) { e.BurnIn.Method = ops.RunningHostSSH },
	} {
		evidence := diagnosticEvidence(plan)
		mutate(&evidence)
		if validate(evidence) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	inspectFailed := ops.CommissioningEvidence{Plan: plan.ApprovedPlanReference, Result: ops.CommissioningFailed, FailedPhase: ops.PhaseInspect, Mismatches: []string{"cores"}, SerialNumber: "serial", SystemUUID: "uuid", BMCPublicKeySHA256: testKeyA}
	if err := validate(inspectFailed); err != nil {
		t.Fatalf("a diagnostic refused at inspection: %v", err)
	}
}

func TestLatestCommissioningIgnoresDiagnostics(t *testing.T) {
	finished := func(name, method string, at time.Time) ops.Operation {
		operation := &ops.DeviceCommissioning{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{ops.LabelDeviceUID: "uid"}}}
		operation.Spec.DeviceRef.Name = "device"
		operation.Spec.Plan.Content.BurnIn.Method = method
		finishedAt := metav1.NewTime(at)
		operation.Status.Phase, operation.Status.FinishedAt = ops.PhaseSucceeded, &finishedAt
		return operation
	}
	now := time.Now()
	latest := LatestSucceeded([]ops.Operation{finished("commission", "", now), finished("diagnose", ops.HTTPSBootDiagnostic, now.Add(time.Hour))})
	if got := latest[DeviceIncarnation{Name: "device", UID: "uid"}]; got == nil || got.GetName() != "commission" {
		t.Fatalf("a diagnostic replaced the latest commissioning: %v", got)
	}
}
