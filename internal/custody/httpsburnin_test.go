package custody

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const burnInSource = "192.0.2.22"

// burnInOperation is an admitted HTTPSBootBurnIn of planContent's server.
func burnInOperation(duration time.Duration) *ops.DeviceCommissioning {
	operation := &ops.DeviceCommissioning{}
	operation.Spec.Plan = ops.CommissioningPlanInput{ApprovedPlanReference: ops.ApprovedPlanReference{PlanReference: ops.PlanReference{Name: "plan", Generation: 1, Digest: "sha256:plan"}, PlanUID: "plan-uid"},
		Content: planContent(duration)}
	operation.Spec.Plan.Content.BurnIn.Method = ops.HTTPSBootBurnIn
	operation.Status.Snapshot = &ops.DeviceSnapshot{SystemUUID: uid(1), BMCPublicKeySHA256: testKeyA, Extra: map[string]string{SnapshotSerialNumber: "SERIAL-1"}}
	return operation
}

// burnInEvidence is the evidence of a passed HTTPSBootBurnIn the kind
// accepts for the operation.
func burnInEvidence(operation *ops.DeviceCommissioning) ops.CommissioningEvidence {
	snapshot, plan := operation.Status.Snapshot, operation.Spec.Plan
	started := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	evidence := ops.CommissioningEvidence{Plan: plan.ApprovedPlanReference, Result: ops.CommissioningPassed,
		SerialNumber: snapshot.Extra[SnapshotSerialNumber], SystemUUID: snapshot.SystemUUID, BMCPublicKeySHA256: snapshot.BMCPublicKeySHA256,
		Hardware: &ops.InspectedHardware{CPU: ops.InspectedCPU{Architecture: "amd64", Cores: 2}, Memory: "2Gi",
			Disks: []ops.InspectedDisk{{Name: "disk-0", Capacity: "2Gi"}}, Interfaces: []ops.InspectedInterface{{Name: "nic-0"}}},
		Firmware: []ops.FirmwareBaseline{{Component: "BMC", Version: "1.0.0"}},
		BurnIn: &ops.BurnInEvidence{Method: ops.HTTPSBootBurnIn, WorkloadDigest: plan.Content.BurnIn.Image.Digest, RedfishOff: true, Result: ops.BurnInPassed,
			StartedAt: started, CompletedAt: metav1.NewTime(started.Add(plan.Content.BurnIn.Duration.Duration)),
			HTTPSBoot: &ops.HTTPSBootEvidence{BootURI: "https://192.0.2.200/boot/v1/b/[redacted]/ipxe.efi", SourceAddress: burnInSource, OriginalURI: "Empty", RestoredURI: "Empty", Restored: true, PowerAfter: "Off"},
			Report:    &ops.BurnInReportEvidence{SystemUUID: snapshot.SystemUUID, SourceAddress: burnInSource, CPUs: 2, TestedBytes: 1 << 30, Passes: 3}}}
	for _, step := range HTTPSBurnInSteps {
		if !step.Optional {
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: step.Name, CompletedAt: started})
		}
	}
	return evidence
}

// A passed HTTPSBootBurnIn is accepted only with everything that proves it.
// Each change below is one a site could make to claim a pass it did not
// earn, and the coordinator must refuse every one as invalid evidence.
func TestHTTPSBurnInEvidence(t *testing.T) {
	operation := burnInOperation(time.Minute)
	check := func(evidence ops.CommissioningEvidence) error {
		data, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		_, err = DeviceCommissioningKind().Evidence(operation, data)
		return err
	}
	if err := check(burnInEvidence(operation)); err != nil {
		t.Fatalf("a proven pass is refused: %v", err)
	}
	withOptional := burnInEvidence(operation)
	withOptional.Steps = nil
	for _, step := range HTTPSBurnInSteps {
		withOptional.Steps = append(withOptional.Steps, ops.StepEvidence{Name: step.Name, CompletedAt: metav1.Now()})
	}
	withOptional.Steps[len(withOptional.Steps)-1].Name = HTTPSBurnInCloseFailed
	if err := check(withOptional); err != nil {
		t.Fatalf("a pass that enrolled the root, powered the server off and could not close its window is refused: %v", err)
	}
	for name, tamper := range map[string]func(*ops.CommissioningEvidence){
		"another image":            func(e *ops.CommissioningEvidence) { e.BurnIn.WorkloadDigest = "sha256:" + strings.Repeat("2", 64) },
		"another method":           func(e *ops.CommissioningEvidence) { e.BurnIn.Method = "" },
		"server not shown off":     func(e *ops.CommissioningEvidence) { e.BurnIn.RedfishOff = false },
		"boot settings not shown":  func(e *ops.CommissioningEvidence) { e.BurnIn.HTTPSBoot = nil },
		"boot settings unrestored": func(e *ops.CommissioningEvidence) { e.BurnIn.HTTPSBoot.Restored = false },
		"no report":                func(e *ops.CommissioningEvidence) { e.BurnIn.Report = nil },
		"another server reported":  func(e *ops.CommissioningEvidence) { e.BurnIn.Report.SystemUUID = uid(2) },
		"another source reported":  func(e *ops.CommissioningEvidence) { e.BurnIn.Report.SourceAddress = "192.0.2.99" },
		"no pinned source": func(e *ops.CommissioningEvidence) {
			e.BurnIn.HTTPSBoot.SourceAddress, e.BurnIn.Report.SourceAddress = "", ""
		},
		"shorter than the plan": func(e *ops.CommissioningEvidence) {
			e.BurnIn.CompletedAt = metav1.NewTime(e.BurnIn.StartedAt.Add(59 * time.Second))
		},
		"a pass with a code":        func(e *ops.CommissioningEvidence) { e.BurnIn.Report.Code = "memory-mismatch" },
		"no passes":                 func(e *ops.CommissioningEvidence) { e.BurnIn.Report.Passes = 0 },
		"fewer CPUs than cores":     func(e *ops.CommissioningEvidence) { e.BurnIn.Report.CPUs = 1 },
		"under a quarter of memory": func(e *ops.CommissioningEvidence) { e.BurnIn.Report.TestedBytes = 512<<20 - 1 },
		"a failed burn-in passed": func(e *ops.CommissioningEvidence) {
			e.BurnIn.Result, e.BurnIn.Report.Code = ops.BurnInFailed, "memory-mismatch"
		},
		"no burn-in at all":  func(e *ops.CommissioningEvidence) { e.BurnIn, e.Steps = nil, nil },
		"a step missing":     func(e *ops.CommissioningEvidence) { e.Steps = e.Steps[1:] },
		"steps out of order": func(e *ops.CommissioningEvidence) { e.Steps[0], e.Steps[1] = e.Steps[1], e.Steps[0] },
		"a step twice":       func(e *ops.CommissioningEvidence) { e.Steps = append(e.Steps, e.Steps[len(e.Steps)-1]) },
		"a legacy step":      func(e *ops.CommissioningEvidence) { e.Steps[2].Name = "burnin-power-on" },
	} {
		evidence := burnInEvidence(operation)
		tamper(&evidence)
		if err := check(evidence); err == nil {
			t.Errorf("%s: a passed result was accepted", name)
		}
	}

	failed := func(mutate func(*ops.CommissioningEvidence)) ops.CommissioningEvidence {
		evidence := burnInEvidence(operation)
		evidence.Result, evidence.FailedPhase, evidence.Mismatches = ops.CommissioningFailed, ops.PhaseBurnIn, []string{"the burn-in image reported a failure: memory-mismatch"}
		evidence.BurnIn.Result, evidence.BurnIn.Report.Code = ops.BurnInFailed, "memory-mismatch"
		if mutate != nil {
			mutate(&evidence)
		}
		return evidence
	}
	if err := check(failed(nil)); err != nil {
		t.Fatalf("a proven failed verdict is refused: %v", err)
	}
	// An image that failed before the run reports only its code and source.
	if err := check(failed(func(e *ops.CommissioningEvidence) {
		e.BurnIn.Report = &ops.BurnInReportEvidence{SystemUUID: e.SystemUUID, SourceAddress: burnInSource, Code: "memory-mismatch"}
	})); err != nil {
		t.Fatalf("a run that failed before it started is not accepted as a failed verdict: %v", err)
	}
	for _, code := range []string{"wrong-server", "disk-visible", "a-later-code"} {
		if err := check(failed(func(e *ops.CommissioningEvidence) { e.BurnIn.Report.Code = code })); err == nil {
			t.Errorf("a failed burn-in for %s, which is no hardware finding, was accepted", code)
		}
	}
	for name, tamper := range map[string]func(*ops.CommissioningEvidence){
		"a passed burn-in": func(e *ops.CommissioningEvidence) { e.BurnIn.Result, e.BurnIn.Report.Code = ops.BurnInPassed, "" },
		"another server":   func(e *ops.CommissioningEvidence) { e.BurnIn.Report.SystemUUID = uid(2) },
		"no server":        func(e *ops.CommissioningEvidence) { e.BurnIn.Report.SystemUUID = "" },
		"another source":   func(e *ops.CommissioningEvidence) { e.BurnIn.Report.SourceAddress = "192.0.2.99" },
		"no pinned source": func(e *ops.CommissioningEvidence) {
			e.BurnIn.HTTPSBoot.SourceAddress, e.BurnIn.Report.SourceAddress = "", ""
		},
		"an end before a start": func(e *ops.CommissioningEvidence) {
			e.BurnIn.CompletedAt = metav1.NewTime(e.BurnIn.StartedAt.Add(-time.Second))
		},
	} {
		if err := check(failed(tamper)); err == nil {
			t.Errorf("a failed commissioning with %s was accepted", name)
		}
	}
	if err := check(failed(func(e *ops.CommissioningEvidence) { e.BurnIn.Report.Code = "" })); err == nil {
		t.Error("a failed burn-in with no code was accepted")
	}
	if err := check(failed(func(e *ops.CommissioningEvidence) { e.BurnIn.RedfishOff = false })); err == nil {
		t.Error("a failed burn-in that left the server on was accepted")
	}
	// A verdict from inspection records no burn-in and no step.
	inspection := burnInEvidence(operation)
	inspection.Result, inspection.FailedPhase, inspection.Mismatches, inspection.BurnIn, inspection.Steps = ops.CommissioningFailed, ops.PhaseInspect, []string{"1 cores, want 2"}, nil, nil
	if err := check(inspection); err != nil {
		t.Fatalf("an inspection verdict is refused: %v", err)
	}
	inspection.FailedPhase = ops.PhaseBurnIn
	if err := check(inspection); err == nil {
		t.Error("a burn-in failure with no burn-in evidence was accepted")
	}
}

// The method's duration is bounded at admission, whatever the CRD allowed.
func TestHTTPSBurnInDurationIsBoundedAtAdmission(t *testing.T) {
	for duration, refused := range map[time.Duration]bool{59 * time.Second: true, time.Minute: false, 90 * time.Second: false, 30 * time.Minute: false, 30*time.Minute + time.Second: true, 61500 * time.Millisecond: true} {
		refusal := checkCommissioning(context.Background(), &Admission{Operation: burnInOperation(duration), Device: &inventory.Device{}})
		if got := refusal != nil && refusal.Reason == ReasonBurnInDuration; got != refused {
			t.Errorf("%s: refusal = %+v", duration, refusal)
		}
	}
	if got := HTTPSBurnInDeadline(30 * time.Minute); got != 75*time.Minute {
		t.Fatalf("the longest burn-in's deadline is %s", got)
	}
}

// One plan selects a hardware model by its ordinary labels: the Device needs
// no burnin-target label. The commissioning pins the plan by UID, its
// deadline covers the fetch, the run and the report, and its snapshot
// carries the primary interface's MAC.
func TestHTTPSBurnInAdmitsUnderAModelPlan(t *testing.T) {
	h := startEnv(t)
	device := h.verified("burnin-host", uid(431), testKeyA)
	h.model(device, "burnin-model")
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "burnin-plan", Namespace: "default"}, Spec: ops.DeviceCommissioningPlanSpec{
		Creator: ops.Creator{Username: staffUser, UID: "staff"}, DeviceSelector: metav1.LabelSelector{MatchLabels: map[string]string{modelLabel: "burnin-model"}}, Content: planContent(time.Minute)}}
	plan.Spec.Content.BurnIn.Method = ops.HTTPSBootBurnIn
	h.create(plan)
	// Custody refuses the service identities it is configured with, and
	// treats every other creator as staff. That only staff ask rests on who
	// the commissioning roles are bound to, which this does not test.
	t.Run("a configured service identity is refused", func(t *testing.T) {
		h := h.sub(t)
		fence := h.custody(device.Name).Spec.Fence
		for _, username := range []string{providerUser, releaseUser} {
			refused, err := NewCommissioning(device, plan, ops.Creator{Username: username}, "commission")
			if err != nil {
				t.Fatal(err)
			}
			h.create(refused)
			h.settle(device.Name)
			h.requirePhase(refused, ops.PhaseFailed, ReasonCreatorNotPermitted)
			h.requireUntouched(device.Name, fence)
		}
	})
	operation, err := NewCommissioning(device, plan, plan.Spec.Creator, "commission")
	if err != nil {
		t.Fatal(err)
	}
	if operation.Spec.Plan.PlanUID != string(plan.UID) || operation.Spec.Plan.Approval != "" {
		t.Fatalf("the commissioning does not pin the plan by UID: %+v", operation.Spec.Plan.ApprovedPlanReference)
	}
	h.create(operation)
	h.settle(device.Name)
	h.requirePhase(operation, ops.PhaseAdmitted, "")
	active := h.custody(device.Name).Spec.ActiveOperation
	if got := active.Deadline.Sub(active.AdmittedAt.Time); got != HTTPSBurnInDeadline(time.Minute) {
		t.Fatalf("deadline %s after admission", got)
	}
	primary := ""
	for _, iface := range device.Spec.Interfaces {
		if iface.Name == CommissioningBootInterface {
			primary = iface.MACAddress
		}
	}
	if active.Snapshot.BootMACAddress != primary {
		t.Fatalf("snapshot boot MAC %q, primary %q", active.Snapshot.BootMACAddress, primary)
	}

	// A Passed result that does not prove itself ends the operation Failed.
	status := h.status(operation)
	operation.Status = status
	evidence := burnInEvidence(operation)
	evidence.BurnIn.RedfishOff = false
	data, _ := json.Marshal(evidence)
	if err := h.result(device.Name, ops.PhaseSucceeded, string(data)); err != nil {
		t.Fatal(err)
	}
	h.settle(device.Name)
	h.requirePhase(operation, ops.PhaseFailed, ReasonInvalidEvidence)

	// A proven pass succeeds, and makes the capacity Prepared under the
	// unchanged projection.
	second, err := NewCommissioning(device, plan, plan.Spec.Creator, "commission again")
	if err != nil {
		t.Fatal(err)
	}
	h.create(second)
	h.settle(device.Name)
	h.requirePhase(second, ops.PhaseAdmitted, "")
	second.Status = h.status(second)
	passed := burnInEvidence(second)
	data, _ = json.Marshal(passed)
	if err := h.result(device.Name, ops.PhaseSucceeded, string(data)); err != nil {
		t.Fatal(err)
	}
	h.settle(device.Name)
	h.requirePhase(second, ops.PhaseSucceeded, "")
	reference, err := PlanReferenceOf(plan)
	if err != nil {
		t.Fatal(err)
	}
	projection := ProjectCapacity(CapacityInputs{DeviceUID: string(device.UID), Commissioning: &LatestCommissioning{DeviceUID: string(device.UID), Evidence: passed},
		CurrentPlan: CurrentPlanInput{Plan: plan, Reference: ExecutionReference(reference, plan)}})
	if prepared := projection.Conditions[0]; prepared.Type != ConditionPrepared || prepared.Status != metav1.ConditionTrue || prepared.Reason != "Commissioned" {
		t.Fatalf("Prepared = %+v", prepared)
	}

	// The API refuses a plan under the method that runs longer than 30
	// minutes.
	long := plan.DeepCopyObject().(*ops.DeviceCommissioningPlan)
	long.ObjectMeta = metav1.ObjectMeta{Name: "burnin-long", Namespace: "default"}
	long.Spec.Content.BurnIn.Duration.Duration = 31 * time.Minute
	if err := h.admin.Create(h.ctx, long); err == nil || !strings.Contains(err.Error(), "runs from 1 minute to 30 minutes") {
		t.Fatalf("a 31 minute HTTPSBootBurnIn plan: %v", err)
	}
}
