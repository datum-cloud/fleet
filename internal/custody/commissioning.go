package custody

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CommissioningOverhead is the time a commissioning gets for inspection and
// boots on top of its plan's burn-in duration.
const CommissioningOverhead = time.Hour

// commissioningEvidenceLimit bounds commissioning evidence. It is larger than
// the other kinds' limit because it records inspected hardware and firmware.
const commissioningEvidenceLimit = 16 << 10

// Commissioning refusal and result reasons.
const (
	ReasonPlanNotQualified = "PlanNotQualified"
	ReasonPlanNotCurrent   = "PlanNotCurrent"
	ReasonPlanMismatch     = "PlanMismatch"
	ReasonDeviceNotActive  = "DeviceNotActive"
	// ReasonPreflightNotRecorded refuses a diagnostic whose reason does not
	// name a manual preflight record.
	ReasonPreflightNotRecorded = "PreflightNotRecorded"
)

// Reasons a Device has no current plan.
const (
	ReasonNoCurrentPlan = "NoCurrentPlan"
	ReasonPlanAmbiguous = "PlanAmbiguous"
)

// PlanDigest is the digest an approval must name: the digest of the plan's
// whole spec.
func PlanDigest(plan *ops.DeviceCommissioningPlan) (string, error) {
	return SpecDigest(plan.Spec)
}

// ApprovalName is the only name an approval of the plan may have. It is
// derived from the plan's UID, so an approval of a plan never qualifies
// another plan recreated under the same name, and an operation or evidence
// that names the approval pins the plan incarnation without holding its UID.
func ApprovalName(plan *ops.DeviceCommissioningPlan) string {
	sum := sha256.Sum256([]byte("fleet.datumapis.com/plan-approval/" + string(plan.UID)))
	return plan.Name + "-" + hex.EncodeToString(sum[:])[:16]
}

// PlanReferenceOf is the reference to the plan's current content.
func PlanReferenceOf(plan *ops.DeviceCommissioningPlan) (ops.PlanReference, error) {
	digest, err := PlanDigest(plan)
	if err != nil {
		return ops.PlanReference{}, err
	}
	return ops.PlanReference{Name: plan.Name, Generation: plan.Generation, Digest: digest}, nil
}

// Pins reports whether the reference names exactly this plan incarnation and
// its current content.
func Pins(reference ops.ApprovedPlanReference, plan *ops.DeviceCommissioningPlan) (bool, error) {
	current, err := PlanReferenceOf(plan)
	if err != nil {
		return false, err
	}
	return plan.UID != "" && reference == ExecutionReference(current, plan), nil
}

func ExecutionReference(ref ops.PlanReference, plan *ops.DeviceCommissioningPlan) ops.ApprovedPlanReference {
	result := ops.ApprovedPlanReference{PlanReference: ref}
	if ops.RunningHostBound(plan.Spec.Content.BurnIn.Method) {
		result.PlanUID = string(plan.UID)
	} else {
		result.Approval = ApprovalName(plan)
	}
	return result
}

// CurrentPlan returns the Device's current plan: the one stored plan whose
// selector matches the Device and that no other stored plan matching the
// Device supersedes. With no such plan, or more than one, it returns nil and
// the reason. An error means the plans could not be read.
func CurrentPlan(ctx context.Context, reader client.Reader, device *inventory.Device) (*ops.DeviceCommissioningPlan, string, error) {
	var plans ops.DeviceCommissioningPlanList
	if err := reader.List(ctx, &plans, client.InNamespace(device.Namespace)); err != nil {
		return nil, "", err
	}
	var selecting []*ops.DeviceCommissioningPlan
	for index := range plans.Items {
		plan := &plans.Items[index]
		if !plan.DeletionTimestamp.IsZero() || plan.UID == "" || plan.Generation < 1 || plan.Spec.Creator.Username == "" {
			continue
		}
		if ops.RunningHostBound(plan.Spec.Content.BurnIn.Method) && (device.UID == "" || plan.Spec.DeviceSelector.MatchLabels[runningHostTargetLabel] != string(device.UID)) {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(&plan.Spec.DeviceSelector)
		if err != nil || selector.Empty() {
			continue
		}
		if selector.Matches(labels.Set(device.Labels)) {
			selecting = append(selecting, plan)
		}
	}
	superseded := map[string]bool{}
	for _, plan := range selecting {
		for _, name := range plan.Spec.Supersedes {
			if name != plan.Name {
				superseded[name] = true
			}
		}
	}
	var matching []*ops.DeviceCommissioningPlan
	for _, plan := range selecting {
		if !superseded[plan.Name] {
			matching = append(matching, plan)
		}
	}
	switch {
	case len(matching) == 0 && len(selecting) > 0:
		// Every plan that applies is superseded by another that applies:
		// plans that supersede each other.
		return nil, ReasonPlanAmbiguous, nil
	case len(matching) == 0:
		return nil, ReasonNoCurrentPlan, nil
	case len(matching) == 1:
		return matching[0], "", nil
	}
	return nil, ReasonPlanAmbiguous, nil
}

// DeviceCommissioningKind is the registry entry for DeviceCommissioning.
func DeviceCommissioningKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceCommissioning"),
		New:     func() ops.Operation { return &ops.DeviceCommissioning{} },
		NewList: func() client.ObjectList { return &ops.DeviceCommissioningList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceCommissioningList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceCommissioning).Spec)
		},
		Naming:   GeneratedName,
		Deadline: CommissioningOverhead,
		DeadlineFor: func(operation ops.Operation) time.Duration {
			return CommissioningOverhead + operation.(*ops.DeviceCommissioning).Spec.Plan.Content.BurnIn.Duration.Duration
		},
		Effectful: true,
		BootInterface: func(operation ops.Operation) string {
			if ops.RunningHostBound(operation.(*ops.DeviceCommissioning).Spec.Plan.Content.BurnIn.Method) {
				return ""
			}
			return CommissioningBootInterface
		},
		Check: checkCommissioning,
		SnapshotExtra: func(admission *Admission) map[string]string {
			return map[string]string{SnapshotSerialNumber: admission.Device.Spec.Identity.Serial}
		},
		// A held commissioning is settled by a later one that passes. A
		// Failed verdict proves the server is not fit, not that an earlier
		// run cut off mid-flash or mid-burn-in left it as the plan says, so
		// it leaves the hold. No Retry is needed: staff create the settling
		// operation directly.
		Settles:     []SettleRule{{Held: "DeviceCommissioning"}},
		SettlesWith: commissioningPassed,
		KeepsLatest: true,
		Reasons: []Reason{
			{Name: ReasonPlanNotQualified, RaisedBy: RaisedByCoordinator},
			{Name: ReasonPlanNotCurrent, RaisedBy: RaisedByCoordinator},
			{Name: ReasonPlanMismatch, RaisedBy: RaisedByBoth},
			{Name: ReasonDeviceNotActive, RaisedBy: RaisedByCoordinator},
			{Name: ReasonPreflightNotRecorded, RaisedBy: RaisedByCoordinator},
			{Name: ReasonBootInterfaceUnknown, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDeliveryNotOffered, RaisedBy: RaisedByCoordinator},
			{Name: ReasonTargetUnsupported, RaisedBy: RaisedByWorker},
			{Name: ReasonInputsUnreadable, RaisedBy: RaisedByWorker},
		},
		Evidence:         StrictEvidence(commissioningEvidenceLimit, validateCommissioningEvidence),
		EvidenceRequired: true,
	}
}

// SnapshotSerialNumber is the snapshot field that carries the Device's
// recorded serial number, which the worker compares with the BMC's.
const SnapshotSerialNumber = "serialNumber"

// CommissioningBootInterface is the Device interface a commissioning boots
// from. Burn-in boots over the network, so the snapshot records its MAC.
const CommissioningBootInterface = "primary"

const runningHostTargetLabel = "fleet.datumapis.com/burnin-target"

func checkCommissioning(ctx context.Context, admission *Admission) *Refusal {
	commissioning := admission.Operation.(*ops.DeviceCommissioning)
	if inventory.LifecycleOf(admission.Device) != inventory.DeviceActive {
		return refuse(ReasonDeviceNotActive, "the Device is %s", inventory.LifecycleOf(admission.Device))
	}
	method := commissioning.Spec.Plan.Content.BurnIn.Method
	if method != "" && !ops.RunningHostBound(method) {
		return refuse(ReasonPlanMismatch, "unknown burn-in method")
	}
	if request := commissioning.Spec.Authority.ServiceRequest; method == ops.HTTPSBootDiagnostic && (request == nil || !PreflightNamed(request.Reason)) {
		return refuse(ReasonPreflightNotRecorded, "a diagnostic's reason must end with %q and the SHA-256 of the manual preflight record", preflightPrefix)
	}
	if method == "" && !hasBootInterface(admission.Device) {
		return refuse(ReasonBootInterfaceUnknown, "the Device records no interface %q with a MAC address", CommissioningBootInterface)
	}
	// Burn-in boots its image over the network, and its timing starts when
	// the boot server finished delivering it.
	if method == "" {
		if refusal := requireNetworkBoot(admission, "a commissioning"); refusal != nil {
			return refusal
		}
	}
	if admission.Reader == nil {
		return refuse(ReasonPlanNotQualified, "the plan could not be read")
	}
	input := commissioning.Spec.Plan
	plan := &ops.DeviceCommissioningPlan{}
	if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: commissioning.Namespace, Name: input.Name}, plan); err != nil {
		return refuse(ReasonPlanNotQualified, "plan %s could not be read", input.Name)
	}
	if !ops.RunningHostBound(method) && input.Approval != ApprovalName(plan) {
		return refuse(ReasonPlanNotQualified, "the operation names an approval of another plan %s", input.Name)
	}
	pinned, err := Pins(input.ApprovedPlanReference, plan)
	if err != nil || !pinned || !reflect.DeepEqual(plan.Spec.Content, input.Content) {
		return refuse(ReasonPlanMismatch, "the operation does not pin the stored plan")
	}
	current, reason, err := CurrentPlan(ctx, admission.Reader, admission.Device)
	switch {
	case current == nil && reason == "":
		return refuse(ReasonPlanNotCurrent, "the Device's current plan could not be read: %v", err)
	case current == nil:
		return refuse(ReasonPlanNotCurrent, "the Device has no current plan (%s)", reason)
	case current.UID != plan.UID:
		return refuse(ReasonPlanNotCurrent, "the Device's current plan is %s", current.Name)
	}
	return nil
}

// CommissioningRules are the DeviceCommissioning rows of the operations
// table: staff, from holder None, or from Service only to settle a
// commissioning hold.
func CommissioningRules() []Rule {
	return []Rule{
		{Kind: "DeviceCommissioning", Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderNone}},
		{Kind: "DeviceCommissioning", Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderService}, Hold: HoldSettlesRequired},
	}
}

func hasBootInterface(device *inventory.Device) bool {
	for _, iface := range device.Spec.Interfaces {
		if iface.Name == CommissioningBootInterface && iface.MACAddress != "" {
			return true
		}
	}
	return false
}

// commissioningPassed reports whether validated evidence records a Passed
// result. Only such a success settles a commissioning hold.
func commissioningPassed(evidence []byte) bool {
	var value ops.CommissioningEvidence
	return json.Unmarshal(evidence, &value) == nil && value.Result == ops.CommissioningPassed
}

// HTTPSBootDiagnosticSteps are the journaled steps of one diagnostic boot,
// in order.
var HTTPSBootDiagnosticSteps = []string{"diag-record", "diag-arm", "diag-shutdown", "diag-power-on", "diag-restore"}

// validateHTTPSBootDiagnostic accepts a diagnostic's evidence only as a
// Failed commissioning: a diagnostic proves delivery, never fitness, so it
// can neither settle a hold nor make a Device Prepared. A verdict after the
// boot requires every step and a verified restore of the boot settings.
func validateHTTPSBootDiagnostic(plan ops.CommissioningBurnIn, evidence *ops.CommissioningEvidence) error {
	if evidence.Result != ops.CommissioningFailed {
		return errors.New("an HTTPS boot diagnostic never records a passed commissioning")
	}
	burn := evidence.BurnIn
	if burn == nil {
		if evidence.FailedPhase == ops.PhaseBurnIn || len(evidence.Steps) != 0 {
			return errors.New("an HTTPS boot diagnostic that booted records its boot evidence")
		}
		return nil
	}
	boot := burn.HTTPSBoot
	if evidence.FailedPhase != ops.PhaseBurnIn || burn.WorkloadDigest != plan.Image.Digest || boot == nil || !boot.Restored || boot.BootURI == "" || boot.SourceAddress == "" {
		return errors.New("an HTTPS boot diagnostic records the pinned loader, the boot and a verified restore")
	}
	if len(evidence.Steps) != len(HTTPSBootDiagnosticSteps) {
		return errors.New("an HTTPS boot diagnostic records each of its steps once")
	}
	for index, step := range evidence.Steps {
		if step.Name != HTTPSBootDiagnosticSteps[index] {
			return errors.New("an HTTPS boot diagnostic records each of its steps once, in order")
		}
	}
	delivered := boot.LoaderDeliveredAt != nil && boot.MarkerAt != nil && boot.MarkerMAC != "" && boot.LoaderBytes > 0
	if (burn.Result == ops.BurnInPassed) != delivered {
		return errors.New("a delivered HTTPS boot records the loader and the marker, and only then passes")
	}
	return nil
}

// validateCommissioningEvidence accepts only evidence that proves its
// verdict. Every result records the identity the BMC reported, matching the
// admission snapshot, so no verdict is about another server. A Passed
// result also records hardware that meets the plan, every firmware baseline
// at its version, and a passed burn-in that ran the plan's duration. A
// Failed result names the phase and what failed.
func validateCommissioningEvidence(operation ops.Operation, evidence *ops.CommissioningEvidence) error {
	plan := operation.(*ops.DeviceCommissioning).Spec.Plan
	switch {
	case evidence.Plan != plan.ApprovedPlanReference:
		return errors.New("the evidence names another plan")
	case len(evidence.Firmware) > 32 || len(evidence.Mismatches) > 32:
		return errors.New("evidence records at most 32 firmware components and 32 mismatches")
	case evidence.Hardware != nil && (len(evidence.Hardware.Disks) > 64 || len(evidence.Hardware.Interfaces) > 64):
		return errors.New("evidence records at most 64 disks and 64 interfaces")
	}
	if err := validateSteps(evidence.Steps); err != nil {
		return err
	}
	if evidence.Result != ops.CommissioningPassed && evidence.Result != ops.CommissioningFailed {
		return errors.New("the evidence records no result")
	}
	if evidence.SerialNumber == "" || evidence.SystemUUID == "" || evidence.BMCPublicKeySHA256 == "" {
		return errors.New("a commissioning records the serial number, system UUID and BMC key it read")
	}
	// Delivery waits until status records the admission, so the snapshot is
	// there by the time a result arrives.
	snapshot := operation.OperationStatus().Snapshot
	if snapshot == nil {
		return errors.New("the admission snapshot is not recorded, so the identity cannot be checked")
	}
	if !strings.EqualFold(evidence.SystemUUID, snapshot.SystemUUID) || evidence.BMCPublicKeySHA256 != snapshot.BMCPublicKeySHA256 ||
		!strings.EqualFold(strings.TrimSpace(evidence.SerialNumber), strings.TrimSpace(snapshot.Extra[SnapshotSerialNumber])) {
		return errors.New("the identity the commissioning read differs from the admission snapshot")
	}
	if burn := evidence.BurnIn; burn != nil {
		if burn.Method != plan.Content.BurnIn.Method {
			return errors.New("burn-in method differs from the admitted plan")
		}
		if burn.Method == ops.RunningHostSSH && (!burn.RedfishOff || burn.WorkloadDigest != plan.Content.BurnIn.Image.Digest || len(evidence.Steps) != 2 || evidence.Steps[0].Name != "ssh-burnin" || evidence.Steps[1].Name != "redfish-off") {
			return errors.New("missing running-host workload or final Redfish Off evidence")
		}
	}
	if plan.Content.BurnIn.Method == ops.HTTPSBootDiagnostic {
		if err := validateHTTPSBootDiagnostic(plan.Content.BurnIn, evidence); err != nil {
			return err
		}
	}
	if evidence.Result == ops.CommissioningFailed {
		if evidence.FailedPhase != ops.PhaseInspect && evidence.FailedPhase != ops.PhaseFirmware && evidence.FailedPhase != ops.PhaseBurnIn {
			return errors.New("a failed commissioning names the phase that failed")
		}
		if len(evidence.Mismatches) == 0 {
			return errors.New("a failed commissioning says what failed")
		}
		return nil
	}
	if evidence.FailedPhase != "" || len(evidence.Mismatches) != 0 {
		return errors.New("a passed commissioning records no failure")
	}
	hw, want := evidence.Hardware, plan.Content.Inspection
	if hw == nil {
		return errors.New("a passed commissioning records the inspected hardware")
	}
	if hw.CPU.Architecture != want.CPU.Architecture || hw.CPU.Cores != want.CPU.Cores {
		return errors.New("the inspected CPU does not meet the plan")
	}
	memory, err := resource.ParseQuantity(hw.Memory)
	planned, perr := resource.ParseQuantity(want.Memory.Capacity)
	if err != nil || perr != nil || memory.Cmp(planned) != 0 {
		return errors.New("the inspected memory does not meet the plan")
	}
	minimum, err := resource.ParseQuantity(want.Disks.MinCapacity)
	if err != nil {
		return errors.New("the plan's minimum disk capacity does not parse")
	}
	var disks int64
	for _, disk := range hw.Disks {
		if capacity, err := resource.ParseQuantity(disk.Capacity); err == nil && capacity.Cmp(minimum) >= 0 {
			disks++
		}
	}
	if disks < want.Disks.Count || int64(len(hw.Interfaces)) < want.Interfaces.Count {
		return errors.New("the inspected disks or interfaces do not meet the plan")
	}
	for _, baseline := range plan.Content.Firmware {
		if !slices.Contains(evidence.Firmware, baseline) {
			return fmt.Errorf("firmware %s is not recorded at version %s", baseline.Component, baseline.Version)
		}
	}
	burnIn := evidence.BurnIn
	if burnIn == nil || burnIn.Result != ops.BurnInPassed || burnIn.CompletedAt.Sub(burnIn.StartedAt.Time) < plan.Content.BurnIn.Duration.Duration {
		return errors.New("a passed commissioning records a passed burn-in that ran the plan's duration")
	}
	return nil
}
