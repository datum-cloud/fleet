package custody

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	planAuthor   = "plan-author@example.com"
	planApprover = "plan-approver@example.com"
	modelLabel   = "fleet.datumapis.com/hardware-model"
	burnInDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

func planContent(burnIn time.Duration) ops.CommissioningPlanContent {
	return ops.CommissioningPlanContent{
		Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: "amd64", Cores: 2}, Memory: ops.InspectionValue{Capacity: "2Gi"},
			Disks: ops.InspectionDisks{Count: 1, MinCapacity: "2Gi"}, Interfaces: ops.InspectionCount{Count: 1}},
		Firmware: []ops.FirmwareBaseline{{Component: "BMC", Version: "1.0.0"}},
		BurnIn:   ops.CommissioningBurnIn{Image: ops.ImageInput{Name: "burn-in", Digest: burnInDigest}, Duration: metav1.Duration{Duration: burnIn}},
	}
}

// plan creates a plan for one hardware model.
func (e *env) plan(name, model, author string, supersedes ...string) *ops.DeviceCommissioningPlan {
	e.t.Helper()
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: ops.DeviceCommissioningPlanSpec{
		Creator:        ops.Creator{Username: author, UID: author + "-uid"},
		DeviceSelector: metav1.LabelSelector{MatchLabels: map[string]string{modelLabel: model}},
		Supersedes:     supersedes,
		Content:        planContent(10 * time.Minute),
	}}
	e.create(plan)
	return plan
}

// approve qualifies the plan as the approver.
func (e *env) approve(plan *ops.DeviceCommissioningPlan, approver string) *ops.DeviceCommissioningPlanApproval {
	e.t.Helper()
	approval := &ops.DeviceCommissioningPlanApproval{ObjectMeta: metav1.ObjectMeta{Name: ApprovalName(plan), Namespace: "default"}, Spec: ops.DeviceCommissioningPlanApprovalSpec{
		Creator: ops.Creator{Username: approver, UID: approver + "-uid"},
		PlanRef: e.reference(plan),
	}}
	e.create(approval)
	return approval
}

// model labels the Device with its hardware model.
func (e *env) model(device *inventory.Device, model string) {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
		e.t.Fatal(err)
	}
	key := device.Status.Discovery.TLS.PublicKeySHA256
	device.Labels = map[string]string{modelLabel: model}
	if err := e.admin.Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	e.discover(device, key, e.clock.Now())
}

// reference is the reference to the plan's current content.
func (e *env) reference(plan *ops.DeviceCommissioningPlan) ops.PlanReference {
	e.t.Helper()
	reference, err := PlanReferenceOf(plan)
	if err != nil {
		e.t.Fatal(err)
	}
	return reference
}

func (e *env) commission(device *inventory.Device, plan *ops.DeviceCommissioningPlan, content ops.CommissioningPlanContent) *ops.DeviceCommissioning {
	e.t.Helper()
	return e.commissionUnder(device, ops.ApprovedPlanReference{PlanReference: e.reference(plan), Approval: ApprovalName(plan)}, content)
}

// commissionUnder commissions the Device under an exact plan reference.
func (e *env) commissionUnder(device *inventory.Device, reference ops.ApprovedPlanReference, content ops.CommissioningPlanContent) *ops.DeviceCommissioning {
	e.t.Helper()
	operation := &ops.DeviceCommissioning{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-commission-", Namespace: "default"}, Spec: ops.DeviceCommissioningSpec{
		OperationEnvelope: envelope(device, staffUser, service("intake")),
		Plan:              ops.CommissioningPlanInput{ApprovedPlanReference: reference, Content: content},
	}}
	e.create(operation)
	return operation
}

// commissioningEvidence is evidence the kind accepts for the operation: the
// identity admission recorded, hardware that meets planContent, and a
// burn-in as long as the plan's.
func (e *env) commissioningEvidence(operation *ops.DeviceCommissioning, result ops.CommissioningResult) string {
	e.t.Helper()
	snapshot := e.status(operation).Snapshot
	started := metav1.NewTime(e.clock.Now())
	evidence := ops.CommissioningEvidence{Plan: operation.Spec.Plan.ApprovedPlanReference, Result: result,
		SerialNumber: snapshot.Extra[SnapshotSerialNumber], SystemUUID: snapshot.SystemUUID, BMCPublicKeySHA256: snapshot.BMCPublicKeySHA256,
		Hardware: &ops.InspectedHardware{CPU: ops.InspectedCPU{Architecture: "amd64", Cores: 2}, Memory: "2Gi",
			Disks: []ops.InspectedDisk{{Name: "disk-0", Capacity: "2Gi"}}, Interfaces: []ops.InspectedInterface{{Name: "nic-0"}}},
		Firmware: []ops.FirmwareBaseline{{Component: "BMC", Version: "1.0.0"}},
		BurnIn:   &ops.BurnInEvidence{Result: ops.BurnInPassed, StartedAt: started, CompletedAt: metav1.NewTime(started.Add(operation.Spec.Plan.Content.BurnIn.Duration.Duration))}}
	if result == ops.CommissioningFailed {
		evidence.FailedPhase, evidence.Mismatches = ops.PhaseBurnIn, []string{"memory test failed"}
		evidence.BurnIn.Result = ops.BurnInFailed
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(data)
}

func TestCommissioning(t *testing.T) {
	root := startEnv(t)
	n := 0
	next := func(t *testing.T, model string) (*env, *inventory.Device) {
		e := root.sub(t)
		n++
		name := fmt.Sprintf("commission-%d", n)
		device := e.verified(name, uid(700+n), fmt.Sprintf("%064x", 1000+n))
		e.model(device, model)
		return e, device
	}

	t.Run("commissioning requires a pinned operator request but not an approval", func(t *testing.T) {
		e, device := next(t, "operator-only")
		plan := e.plan("operator-only-plan", "operator-only", planAuthor)
		before := e.custody(device.Name).Spec.Fence
		e.settle(device.Name)
		if after := e.custody(device.Name).Spec; after.Fence != before || after.Holder.Type != ops.HolderNone {
			t.Fatal("creating the plan changed device custody")
		}
		changed := e.commission(device, plan, planContent(time.Minute))
		e.settle(device.Name)
		e.requirePhase(changed, ops.PhaseFailed, ReasonPlanMismatch)
		operation := e.commission(device, plan, plan.Spec.Content)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
	})

	t.Run("the CRDs refuse malformed plans and approvals", func(t *testing.T) {
		e := root.sub(t)
		valid := func(name string) *ops.DeviceCommissioningPlan {
			return &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: ops.DeviceCommissioningPlanSpec{
				Creator: ops.Creator{Username: planAuthor, UID: "u"}, DeviceSelector: metav1.LabelSelector{MatchLabels: map[string]string{modelLabel: "crd"}},
				Content: planContent(time.Hour)}}
		}
		for name, mutate := range map[string]func(*ops.DeviceCommissioningPlan){
			"empty-selector": func(p *ops.DeviceCommissioningPlan) { p.Spec.DeviceSelector = metav1.LabelSelector{} },
			"short-burn-in":  func(p *ops.DeviceCommissioningPlan) { p.Spec.Content.BurnIn.Duration.Duration = time.Second },
			"long-burn-in":   func(p *ops.DeviceCommissioningPlan) { p.Spec.Content.BurnIn.Duration.Duration = 25 * time.Hour },
			"bad-digest":     func(p *ops.DeviceCommissioningPlan) { p.Spec.Content.BurnIn.Image.Digest = "latest" },
		} {
			plan := valid("crd-" + name)
			mutate(plan)
			if err := e.admin.Create(e.ctx, plan); !apierrors.IsInvalid(err) {
				t.Fatalf("%s: create = %v, want Invalid", name, err)
			}
		}
		plan := valid("crd-valid")
		e.create(plan)
		plan.Spec.Supersedes = []string{"crd-old"}
		if err := e.admin.Update(e.ctx, plan); !apierrors.IsInvalid(err) {
			t.Fatalf("plan update = %v, want Invalid", err)
		}
		for _, name := range []string{"crd-valid", "crd-other-0123456789abcdef", "crd-valid-0123456789abcde"} {
			approval := &ops.DeviceCommissioningPlanApproval{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: ops.DeviceCommissioningPlanApprovalSpec{
				Creator: ops.Creator{Username: planApprover, UID: "u"}, PlanRef: ops.PlanReference{Name: "crd-valid", Generation: 1, Digest: burnInDigest}}}
			if err := e.admin.Create(e.ctx, approval); !apierrors.IsInvalid(err) {
				t.Fatalf("an approval named %s: %v, want Invalid", name, err)
			}
		}
		long := valid(strings.Repeat("p", 237))
		if err := e.admin.Create(e.ctx, long); !apierrors.IsInvalid(err) {
			t.Fatalf("a plan name with no room for its approval's suffix: %v, want Invalid", err)
		}
	})

	t.Run("a recreated plan cannot admit a request for its predecessor", func(t *testing.T) {
		e, device := next(t, "recreated")
		plan := e.plan("recreated-v1", "recreated", planAuthor)

		old := ops.ApprovedPlanReference{PlanReference: e.reference(plan), Approval: ApprovalName(plan)}
		if err := e.admin.Delete(e.ctx, plan); err != nil {
			t.Fatal(err)
		}
		again := e.plan("recreated-v1", "recreated", planAuthor)
		if again.UID == plan.UID || e.reference(again) != old.PlanReference {
			t.Fatalf("the recreated plan must differ only in its incarnation: %s %+v", again.UID, e.reference(again))
		}
		if ApprovalName(again) == old.Approval {
			t.Fatal("the recreated plan has the old plan's approval name")
		}
		if pinned, err := Pins(old, again); err != nil || pinned {
			t.Fatalf("the old approval pins the recreated plan: %v %v", pinned, err)
		}
		if pinned, err := Pins(ops.ApprovedPlanReference{PlanReference: old.PlanReference, Approval: ApprovalName(again)}, again); err != nil || !pinned {
			t.Fatalf("the new approval does not pin the recreated plan: %v %v", pinned, err)
		}
		before := e.custody(device.Name).Spec.Fence
		operation := e.commissionUnder(device, old, again.Spec.Content)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonPlanNotQualified)
		if fence := e.custody(device.Name).Spec.Fence; fence != before {
			t.Fatalf("a refused commissioning raised the fence from %d to %d", before, fence)
		}
	})

	t.Run("copied content that differs from the plan is refused", func(t *testing.T) {
		e, device := next(t, "mismatch")
		plan := e.plan("mismatch-v1", "mismatch", planAuthor)

		altered := planContent(time.Minute)
		operation := e.commission(device, plan, altered)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonPlanMismatch)
	})

	t.Run("a site that offers no network boot refuses commissioning", func(t *testing.T) {
		e, device := next(t, "no-network-boot")
		plan := e.plan("no-network-boot-v1", "no-network-boot", planAuthor)

		defer func() {
			e.sites.mu.Lock()
			e.sites.methods = nil
			e.sites.mu.Unlock()
		}()
		// Burn-in boots over the network only, so neither a site that
		// offers only virtual media nor one that declares nothing may run it.
		for name, methods := range map[string][]OfferedMethod{"only virtual media": {{Method: ops.DeliveryVirtualMedia, Addresses: ops.AddressesDataNetwork, MediaService: "https://192.0.2.10:8443"}}, "nothing": {}} {
			e.sites.mu.Lock()
			e.sites.methods = methods
			e.sites.mu.Unlock()
			before := e.custody(device.Name).Spec.Fence
			operation := e.commission(device, plan, plan.Spec.Content)
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseFailed, ReasonDeliveryNotOffered)
			if custody := e.custody(device.Name); custody.Spec.Fence != before || custody.Spec.Holder.Type != ops.HolderNone {
				t.Fatalf("%s: a refusal changed custody: %+v", name, custody.Spec)
			}
		}
	})

	t.Run("a commissioning waits while a serving site has not reported its methods", func(t *testing.T) {
		e, device := next(t, "undeclared")
		plan := e.plan("undeclared-v1", "undeclared", planAuthor)

		e.sites.mu.Lock()
		e.sites.unknown = true
		e.sites.mu.Unlock()
		defer func() {
			e.sites.mu.Lock()
			e.sites.unknown = false
			e.sites.mu.Unlock()
		}()
		before := e.custody(device.Name).Spec.Fence
		operation := e.commission(device, plan, plan.Spec.Content)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhasePending, ReasonDeliveryNotOffered)
		if custody := e.custody(device.Name); custody.Spec.Fence != before || custody.Spec.Holder.Type != ops.HolderNone {
			t.Fatalf("a waiting commissioning changed custody: %+v", custody.Spec)
		}
	})

	t.Run("an inactive Device is refused", func(t *testing.T) {
		e, device := next(t, "inactive")
		plan := e.plan("inactive-v1", "inactive", planAuthor)

		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
			t.Fatal(err)
		}
		device.Spec.Lifecycle = inventory.DeviceDecommissioning
		if err := e.admin.Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		e.discover(device, e.custodyKey(device), e.clock.Now())
		operation := e.commission(device, plan, plan.Spec.Content)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDeviceNotActive)
	})

	t.Run("a Device being deleted is refused", func(t *testing.T) {
		e, device := next(t, "deleting")
		plan := e.plan("deleting-v1", "deleting", planAuthor)
		e.beginDeletion(device)
		operation := e.commission(device, plan, plan.Spec.Content)
		e.settle(device.Name)
		e.requireDeleting(operation)
	})

	t.Run("a superseded plan is not current for the Devices the new plan selects", func(t *testing.T) {
		e, device := next(t, "super")
		other := root.sub(t)
		n++
		bystander := other.verified("commission-bystander", uid(800), fmt.Sprintf("%064x", 800))
		other.model(bystander, "super-other")
		old := e.plan("super-v1", "super", planAuthor)

		// v1 also selects the bystander's model through a broad selector.
		e.plan("broad-v1", "super-other", planAuthor)

		replacement := e.plan("super-v2", "super", planAuthor, "super-v1", "broad-v1")

		operation := e.commission(device, old, old.Spec.Content)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonPlanNotCurrent)
		// The supersession reaches only Devices super-v2 selects.
		current, reason, err := CurrentPlan(e.ctx, e.admin, bystander)
		if err != nil || current == nil || current.Name != "broad-v1" {
			t.Fatalf("bystander's current plan = %v, %s, %v (labels %v)", current, reason, err, bystander.Labels)
		}
		// Revoking super-v2 makes super-v1 current again.
		if err := e.admin.Delete(e.ctx, replacement); err != nil {
			t.Fatal(err)
		}
		current, _, err = CurrentPlan(e.ctx, e.admin, device)
		if err != nil || current == nil || current.Name != "super-v1" {
			t.Fatalf("after revocation the current plan = %v, %v", current, err)
		}
	})

	t.Run("two plans that apply leave no current plan", func(t *testing.T) {
		e, device := next(t, "ambiguous")
		for _, name := range []string{"ambiguous-a", "ambiguous-b"} {
			e.plan(name, "ambiguous", planAuthor)
		}
		current, reason, err := CurrentPlan(e.ctx, e.admin, device)
		if current != nil || reason != ReasonPlanAmbiguous || err != nil {
			t.Fatalf("current = %v, reason %s", current, reason)
		}
		// Mutual supersession is ambiguous too, not a cycle that picks one.
		e.plan("cycle-a", "cycle", planAuthor, "cycle-b")
		e.plan("cycle-b", "cycle", planAuthor, "cycle-a")
		e.model(device, "cycle")
		if current, reason, err := CurrentPlan(e.ctx, e.admin, device); current != nil || reason != ReasonPlanAmbiguous || err != nil {
			t.Fatalf("a supersession cycle gave %v, %s", current, reason)
		}
	})

	t.Run("a proven verdict succeeds and returns the Device to None", func(t *testing.T) {
		for _, result := range []ops.CommissioningResult{ops.CommissioningPassed, ops.CommissioningFailed} {
			model := "verdict-" + strings.ToLower(string(result))
			e, device := next(t, model)
			plan := e.plan(model+"-v1", model, planAuthor)

			operation := e.commission(device, plan, plan.Spec.Content)
			e.settle(device.Name)
			status := e.requirePhase(operation, ops.PhaseAdmitted, "")
			if got := status.Deadline.Sub(status.AdmittedAt.Time); got != CommissioningOverhead+10*time.Minute {
				t.Fatalf("deadline is %s after admission", got)
			}
			if holder := e.custody(device.Name).Spec.Holder.Type; holder != ops.HolderService {
				t.Fatalf("holder = %s, want Service", holder)
			}
			if err := e.result(device.Name, ops.PhaseSucceeded, e.commissioningEvidence(operation, result)); err != nil {
				t.Fatal(err)
			}
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseSucceeded, "")
			if custody := e.custody(device.Name); custody.Spec.Holder.Type != ops.HolderNone || custody.Spec.ActiveOperation != nil {
				t.Fatalf("custody after a %s verdict: %+v", result, custody.Spec)
			}
		}
	})

	t.Run("evidence that does not prove its verdict proves nothing", func(t *testing.T) {
		for name, mutate := range map[string]func(*ops.CommissioningEvidence){
			"no hardware":           func(v *ops.CommissioningEvidence) { v.Hardware = nil },
			"no serial":             func(v *ops.CommissioningEvidence) { v.SerialNumber = "" },
			"another serial":        func(v *ops.CommissioningEvidence) { v.SerialNumber = "serial-other" },
			"another key":           func(v *ops.CommissioningEvidence) { v.BMCPublicKeySHA256 = strings.Repeat("0", 64) },
			"too few cores":         func(v *ops.CommissioningEvidence) { v.Hardware.CPU.Cores = 1 },
			"other memory":          func(v *ops.CommissioningEvidence) { v.Hardware.Memory = "4Gi" },
			"small disk":            func(v *ops.CommissioningEvidence) { v.Hardware.Disks[0].Capacity = "1Gi" },
			"missing firmware":      func(v *ops.CommissioningEvidence) { v.Firmware = nil },
			"short burn-in":         func(v *ops.CommissioningEvidence) { v.BurnIn.CompletedAt = v.BurnIn.StartedAt },
			"failed burn-in passed": func(v *ops.CommissioningEvidence) { v.BurnIn.Result = ops.BurnInFailed },
			"another plan":          func(v *ops.CommissioningEvidence) { v.Plan.Digest = burnInDigest },
			"failed without phase":  func(v *ops.CommissioningEvidence) { v.Result = ops.CommissioningFailed; v.Mismatches = []string{"x"} },
			"failed without mismatch": func(v *ops.CommissioningEvidence) {
				v.Result, v.FailedPhase = ops.CommissioningFailed, ops.PhaseInspect
			},
			// A Failed verdict is about this server only if it proves the
			// same identity a Passed one must.
			"failed without serial": func(v *ops.CommissioningEvidence) {
				v.Result, v.FailedPhase, v.Mismatches, v.SerialNumber = ops.CommissioningFailed, ops.PhaseInspect, []string{"x"}, ""
			},
			"failed with another serial": func(v *ops.CommissioningEvidence) {
				v.Result, v.FailedPhase, v.Mismatches, v.SerialNumber = ops.CommissioningFailed, ops.PhaseInspect, []string{"x"}, "serial-other"
			},
			"failed with another system uuid": func(v *ops.CommissioningEvidence) {
				v.Result, v.FailedPhase, v.Mismatches, v.SystemUUID = ops.CommissioningFailed, ops.PhaseBurnIn, []string{"x"}, "00000000-0000-0000-0000-000000000000"
			},
			"failed with another key": func(v *ops.CommissioningEvidence) {
				v.Result, v.FailedPhase, v.Mismatches, v.BMCPublicKeySHA256 = ops.CommissioningFailed, ops.PhaseFirmware, []string{"x"}, strings.Repeat("0", 64)
			},
		} {
			model := "proof-" + strings.ReplaceAll(name, " ", "-")
			e, device := next(t, model)
			plan := e.plan(model+"-v1", model, planAuthor)

			operation := e.commission(device, plan, plan.Spec.Content)
			e.settle(device.Name)
			var evidence ops.CommissioningEvidence
			if err := json.Unmarshal([]byte(e.commissioningEvidence(operation, ops.CommissioningPassed)), &evidence); err != nil {
				t.Fatal(err)
			}
			mutate(&evidence)
			data, _ := json.Marshal(evidence)
			if err := e.result(device.Name, ops.PhaseSucceeded, string(data)); err != nil {
				t.Fatal(err)
			}
			e.settle(device.Name)
			if status := e.status(operation); status.Phase != ops.PhaseFailed || status.Reason != ReasonInvalidEvidence {
				t.Fatalf("%s: %s %s (%s)", name, status.Phase, status.Reason, status.Message)
			}
		}
	})

	t.Run("a commissioning that passes its deadline fails and can be submitted again", func(t *testing.T) {
		e, device := next(t, "hold")
		plan := e.plan("hold-v1", "hold", planAuthor)

		first := e.commission(device, plan, plan.Spec.Content)
		e.settle(device.Name)
		e.clock.Advance(CommissioningOverhead + 10*time.Minute + DefaultSkewMargin + time.Second)
		e.discover(device, e.custodyKey(device), e.clock.Now())
		e.settle(device.Name)
		e.requirePhase(first, ops.PhaseFailed, ReasonDeadlineExceeded)
		if custody := e.custody(device.Name); custody.Spec.ActiveOperation != nil || custody.Spec.Holder.Type != ops.HolderNone {
			t.Fatalf("custody after the deadline: %+v", custody.Spec)
		}
		// Staff operations expire five minutes after they are created, by
		// the API server's clock, so bring the coordinator's clock back.
		e.clock.Advance(-(CommissioningOverhead + 10*time.Minute + DefaultSkewMargin + time.Second))
		e.discover(device, e.custodyKey(device), e.clock.Now())
		second := e.commission(device, plan, plan.Spec.Content)
		e.settle(device.Name)
		e.requirePhase(second, ops.PhaseAdmitted, "")
		if err := e.result(device.Name, ops.PhaseSucceeded, e.commissioningEvidence(second, ops.CommissioningPassed)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(second, ops.PhaseSucceeded, "")
		if custody := e.custody(device.Name); custody.Spec.Holder.Type != ops.HolderNone {
			t.Fatalf("custody after the second commissioning: %+v", custody.Spec)
		}
	})

	t.Run("a commissioning of a Device that shares its BMC key is refused", func(t *testing.T) {
		e, device := next(t, "shared-key")
		plan := e.plan("shared-key-plan", "shared-key", planAuthor)
		fence := e.custody(device.Name).Spec.Fence
		e.device(device.Name+"-twin", uid(799), e.custodyKey(device))
		shared := e.commission(device, plan, plan.Spec.Content)
		e.settle(device.Name)
		e.requirePhase(shared, ops.PhaseFailed, ReasonSharedPublicKey)
		e.requireUntouched(device.Name, fence)
	})

	// A site that runs no commissioning worker ends an admitted
	// commissioning as UnsupportedKind: custody is released and the earlier
	// pass stays the Device's latest commissioning. One it ends for the
	// removed method releases custody too, but becomes the latest, because
	// an earlier site build may have started it.
	t.Run("a site refusal releases custody and only an unrun one keeps the earlier pass", func(t *testing.T) {
		e, device := next(t, "nothing-sent")
		plan := e.plan("nothing-sent-plan", "nothing-sent", planAuthor)
		passed := e.commission(device, plan, plan.Spec.Content)
		e.settle(device.Name)
		e.requirePhase(passed, ops.PhaseAdmitted, "")
		if err := e.result(device.Name, ops.PhaseSucceeded, e.commissioningEvidence(passed, ops.CommissioningPassed)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(passed, ops.PhaseSucceeded, "")
		for _, test := range []struct {
			reason string
			unrun  bool
		}{{ReasonUnsupportedKind, true}, {ReasonBurnInMethodRemoved, false}} {
			reason := test.reason
			e.clock.Advance(time.Minute)
			e.discover(device, e.custodyKey(device), e.clock.Now())
			refused := e.commission(device, plan, plan.Spec.Content)
			e.settle(device.Name)
			e.requirePhase(refused, ops.PhaseAdmitted, "")
			active := e.custody(device.Name).Spec.ActiveOperation
			if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: reason, Message: "refused"}); err != nil {
				t.Fatal(err)
			}
			e.settle(device.Name)
			if status := e.requirePhase(refused, ops.PhaseFailed, reason); status.Admission == nil || status.FinishedAt == nil {
				t.Fatalf("%s: the refused commissioning ended %+v", reason, status)
			}
			if custody := e.custody(device.Name).Spec; custody.ActiveOperation != nil || custody.Holder.Type != ops.HolderNone {
				t.Fatalf("%s: custody after the site's refusal: %+v", reason, custody)
			}
			var list ops.DeviceCommissioningList
			if err := e.admin.List(e.ctx, &list, client.InNamespace("default")); err != nil {
				t.Fatal(err)
			}
			var operations []ops.Operation
			for index := range list.Items {
				if list.Items[index].Spec.DeviceRef.Name == device.Name {
					operations = append(operations, &list.Items[index])
				}
			}
			latest := LatestFinished(operations)[DeviceIncarnation{Name: device.Name, UID: string(device.UID)}]
			want := refused.Name
			if test.unrun {
				want = passed.Name
			}
			if latest == nil || latest.GetName() != want {
				t.Fatalf("%s: latest commissioning = %v, want %s", reason, latest, want)
			}
		}
	})

	t.Run("the latest success is per Device incarnation", func(t *testing.T) {
		older := &ops.DeviceCommissioning{ObjectMeta: metav1.ObjectMeta{Name: "a", Labels: map[string]string{ops.LabelDeviceUID: "first"}}, Spec: ops.DeviceCommissioningSpec{OperationEnvelope: ops.OperationEnvelope{DeviceRef: ops.DeviceReference{Name: "server"}}},
			Status: ops.OperationStatus{Phase: ops.PhaseSucceeded, FinishedAt: &metav1.Time{Time: time.Now()}}}
		newer := older.DeepCopyObject().(*ops.DeviceCommissioning)
		newer.Name, newer.Labels[ops.LabelDeviceUID] = "b", "second"
		newer.Status.FinishedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
		latest := LatestFinished([]ops.Operation{older, newer})
		if len(latest) != 2 || latest[DeviceIncarnation{Name: "server", UID: "second"}].GetName() != "b" {
			t.Fatalf("latest = %v", latest)
		}
	})
}

// custodyKey is the BMC key discovery last recorded for the Device.
func (e *env) custodyKey(device *inventory.Device) string {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
		e.t.Fatal(err)
	}
	return device.Status.Discovery.TLS.PublicKeySHA256
}
