package custody

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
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
	// ReasonBurnInMethodRemoved refuses a commissioning whose plan names a
	// burn-in method that was removed.
	ReasonBurnInMethodRemoved = "BurnInMethodRemoved"
	// ReasonBurnInDuration refuses a commissioning whose plan names a
	// burn-in duration its method does not run.
	ReasonBurnInDuration = "BurnInDurationUnsupported"
)

// HTTPS boot burn-in timing. A run boots inside the boot endpoint's fetch
// window, runs the plan's duration, and reports while the image retries.
// HTTPSBurnInMargin is for what surrounds that: the inspection, preparing
// the server, the final power off and closing the window.
const HTTPSBurnInMargin = 15 * time.Minute

// HTTPSBurnInDeadline is how long an HTTPSBootBurnIn of the duration may
// run.
func HTTPSBurnInDeadline(duration time.Duration) time.Duration {
	return httpsboot.InstallFetchWindow + duration + httpsboot.BurnInReportRetryLimit + HTTPSBurnInMargin
}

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
	if ops.PinnedByPlanUID(plan.Spec.Content.BurnIn.Method) {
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
		Outcome: OutcomeBurnIn,
		New:     func() ops.Operation { return &ops.DeviceCommissioning{} },
		NewList: func() client.ObjectList { return &ops.DeviceCommissioningList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceCommissioningList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceCommissioning).Spec)
		},
		Naming:   GeneratedName,
		Steps:    ops.CommissioningSteps,
		Deadline: CommissioningOverhead,
		DeadlineFor: func(operation ops.Operation) time.Duration {
			burnIn := operation.(*ops.DeviceCommissioning).Spec.Plan.Content.BurnIn
			if burnIn.Method == ops.HTTPSBootBurnIn {
				return HTTPSBurnInDeadline(burnIn.Duration.Duration)
			}
			return CommissioningOverhead + burnIn.Duration.Duration
		},
		// An HTTPS boot burn-in records the primary interface's MAC when the
		// Device has one. It does not need one: the worker adds the MACs the
		// BMC reports.
		BootInterface: func(operation ops.Operation) string {
			if ops.RunningHostBound(operation.(*ops.DeviceCommissioning).Spec.Plan.Content.BurnIn.Method) {
				return ""
			}
			return CommissioningBootInterface
		},
		Check: checkCommissioning,
		SnapshotExtra: func(admission *Admission) map[string]string {
			extra := map[string]string{SnapshotSerialNumber: admission.Device.Spec.Identity.Serial, SnapshotHardwareTypes: HardwareTypesAccepted}
			// The Redfish System discovery read with the recorded UUID, as
			// power records it, so a site needs no enrollment to find it.
			if system := discoveredSystem(admission.Device); system != nil && system.ID != "" {
				extra[SnapshotSystemID] = system.ID
			}
			return extra
		},
		Reasons: []Reason{
			{Name: ReasonPlanNotQualified, RaisedBy: RaisedByCoordinator},
			{Name: ReasonPlanNotCurrent, RaisedBy: RaisedByCoordinator},
			{Name: ReasonPlanMismatch, RaisedBy: RaisedByBoth},
			{Name: ReasonDeviceNotActive, RaisedBy: RaisedByCoordinator},
			{Name: ReasonPreflightNotRecorded, RaisedBy: RaisedByCoordinator},
			{Name: ReasonBurnInMethodRemoved, RaisedBy: RaisedByBoth},
			{Name: ReasonBurnInDuration, RaisedBy: RaisedByBoth},
			{Name: ReasonMediaWindowRefused, RaisedBy: RaisedByWorker},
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

// SnapshotHardwareTypes marks a commissioning admitted by a manager that
// takes each drive's media and interface and each port's type in the
// evidence. An earlier manager refuses evidence with a field it does not
// know, so a site sends them only when the admission carries this mark.
const (
	SnapshotHardwareTypes = "commissioningEvidenceHardwareTypes"
	HardwareTypesAccepted = "accepted"
)

// CommissioningBootInterface is the Device interface a commissioning boots
// from. Burn-in boots over the network, so the snapshot records its MAC.
const CommissioningBootInterface = "primary"

const runningHostTargetLabel = "fleet.datumapis.com/burnin-target"

func checkCommissioning(ctx context.Context, admission *Admission) *Refusal {
	commissioning := admission.Operation.(*ops.DeviceCommissioning)
	method := commissioning.Spec.Plan.Content.BurnIn.Method
	if method == ops.RunningHostSSH {
		return refuse(ReasonBurnInMethodRemoved, "%s", ops.RunningHostSSHRemoved)
	}
	if inventory.LifecycleOf(admission.Device) != inventory.DeviceActive {
		return refuse(ReasonDeviceNotActive, "the Device is %s", inventory.LifecycleOf(admission.Device))
	}
	if method != "" && !ops.PinnedByPlanUID(method) {
		return refuse(ReasonPlanMismatch, "unknown burn-in method")
	}
	if duration := commissioning.Spec.Plan.Content.BurnIn.Duration.Duration; method == ops.HTTPSBootBurnIn && !ops.HTTPSBurnInDuration(duration) {
		return refuse(ReasonBurnInDuration, "an %s runs for whole seconds from %s to %s, not %s", method, ops.MinHTTPSBurnIn, ops.MaxHTTPSBurnIn, duration)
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
	if !ops.PinnedByPlanUID(method) && input.Approval != ApprovalName(plan) {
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

// CommissioningRules is the DeviceCommissioning row of the operations
// table: staff, from holder None.
func CommissioningRules() []Rule {
	return []Rule{
		{Kind: "DeviceCommissioning", Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderNone}},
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

// HTTPSBootDiagnosticSteps are the journaled steps of one diagnostic boot,
// in order.
var HTTPSBootDiagnosticSteps = []string{"diag-record", "diag-arm", "diag-shutdown", "diag-power-on", "diag-restore"}

// validateHTTPSBootDiagnostic accepts a diagnostic's evidence only as a
// Failed commissioning: a diagnostic proves delivery, never fitness, so it
// cannot make a Device Prepared. A verdict after the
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

// HTTPSBurnInMemoryFraction is the share of the plan's memory capacity a
// passed HTTPS boot burn-in must have written and verified: one quarter. The
// image tests half of the memory the kernel reports available, which on a
// healthy server is nearly all of its capacity, so a healthy server tests
// close to half and clears a quarter with room for firmware reservations
// and the image's own in-memory root. A server that tested less ran with
// far less memory than its inventory lists.
const HTTPSBurnInMemoryFraction = 4

// HTTPSBurnInFloors is the least a passed HTTPS boot burn-in must have
// covered for the plan's inspected hardware: a CPU for every core, since the
// image loads every online logical CPU and inventory does not say how many
// threads a core has, and HTTPSBurnInMemoryFraction of the memory.
func HTTPSBurnInFloors(inspection ops.CommissioningInspection) (cpus, testedBytes int64, err error) {
	capacity, err := resource.ParseQuantity(inspection.Memory.Capacity)
	if err != nil || inspection.CPU.Cores < 1 || capacity.Value() < 1 {
		return 0, 0, errors.New("the plan's inspected cores or memory capacity do not parse")
	}
	return inspection.CPU.Cores, capacity.Value() / HTTPSBurnInMemoryFraction, nil
}

// The journaled steps of one HTTPS boot burn-in that its evidence records,
// in order. The enrollment and the first power off are recorded only when the
// worker had to do them, and a verified run whose window would not close
// records HTTPSBurnInCloseFailed in place of the close.
const (
	HTTPSBurnInWindow      = "netburnin-window"
	HTTPSBurnInEnrollRoot  = "netburnin-enroll-root"
	HTTPSBurnInPowerOff    = "netburnin-power-off"
	HTTPSBurnInArm         = "netburnin-arm"
	HTTPSBurnInPowerOn     = "netburnin-power-on"
	HTTPSBurnInRestore     = "netburnin-restore"
	HTTPSBurnInVerdict     = "netburnin-verdict"
	HTTPSBurnInFinalOff    = "netburnin-final-off"
	HTTPSBurnInClose       = "netburnin-close"
	HTTPSBurnInCloseFailed = "netburnin-close-failed"
)

// HTTPSBurnInSteps are the steps an HTTPS boot burn-in's evidence may
// record, in order, and whether each is optional.
var HTTPSBurnInSteps = []struct {
	Name     string
	Optional bool
}{{HTTPSBurnInWindow, false}, {HTTPSBurnInEnrollRoot, true}, {HTTPSBurnInPowerOff, true}, {HTTPSBurnInArm, false}, {HTTPSBurnInPowerOn, false},
	{HTTPSBurnInRestore, false}, {HTTPSBurnInVerdict, false}, {HTTPSBurnInFinalOff, false}, {HTTPSBurnInClose, false}}

// validateHTTPSBurnInSteps requires every step that is not optional, once
// and in order, and nothing else.
func validateHTTPSBurnInSteps(steps []ops.StepEvidence) error {
	next := 0
	for _, want := range HTTPSBurnInSteps {
		name := ""
		if next < len(steps) {
			name = steps[next].Name
		}
		switch {
		case name == want.Name, want.Name == HTTPSBurnInClose && name == HTTPSBurnInCloseFailed:
			next++
		case !want.Optional:
			return errors.New("an HTTPS boot burn-in records each of its steps once, in order")
		}
	}
	if next != len(steps) {
		return errors.New("an HTTPS boot burn-in records each of its steps once, in order")
	}
	return nil
}

// validateHTTPSBurnIn accepts the evidence of an HTTPS boot burn-in only
// when it proves its verdict. A verdict from before the boot, in inspection
// or the firmware check, records no burn-in and no step. A verdict after the
// boot records the plan's image, every step, boot settings restored, the
// server off, and what the image reported from the address the boot was
// pinned to. A passed one was also reported by the admitted server, having
// covered HTTPSBurnInFloors. Every passed commissioning's rule that the
// burn-in ran the plan's duration holds the run's length.
func validateHTTPSBurnIn(content ops.CommissioningPlanContent, snapshot *ops.DeviceSnapshot, evidence *ops.CommissioningEvidence) error {
	plan, burn := content.BurnIn, evidence.BurnIn
	if burn == nil {
		if evidence.Result != ops.CommissioningFailed || evidence.FailedPhase == ops.PhaseBurnIn || len(evidence.Steps) != 0 {
			return errors.New("an HTTPS boot burn-in that booted records its burn-in evidence")
		}
		return nil
	}
	boot, report := burn.HTTPSBoot, burn.Report
	switch {
	case burn.WorkloadDigest != plan.Image.Digest:
		return errors.New("the burn-in evidence names another image than the plan's")
	case !burn.RedfishOff:
		return errors.New("an HTTPS boot burn-in records the server powered off")
	case boot == nil || !boot.Restored || boot.SourceAddress == "":
		return errors.New("an HTTPS boot burn-in records the boot's source and restored boot settings")
	case report == nil || report.SourceAddress != boot.SourceAddress:
		return errors.New("an HTTPS boot burn-in records a verdict from the address its boot was pinned to")
	case !strings.EqualFold(report.SystemUUID, snapshot.SystemUUID):
		return errors.New("the burn-in verdict is for another server than the admitted one")
	case burn.CompletedAt.Time.Before(burn.StartedAt.Time):
		return errors.New("the burn-in evidence ends before it starts")
	}
	if err := validateHTTPSBurnInSteps(evidence.Steps); err != nil {
		return err
	}
	minCPUs, minBytes, err := HTTPSBurnInFloors(content.Inspection)
	if err != nil {
		return err
	}
	switch burn.Result {
	case ops.BurnInPassed:
		switch {
		case evidence.Result != ops.CommissioningPassed:
			return errors.New("a commissioning that failed records no passed burn-in")
		case report.Code != "" || report.Passes < 1:
			return errors.New("a passed burn-in records the passes it made and no failure code")
		case report.CPUs < minCPUs || report.TestedBytes < minBytes:
			return errors.New("a passed burn-in covers every core and a quarter of the memory the plan inspects")
		}
	case ops.BurnInFailed:
		if evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseBurnIn || report.Code == "" {
			return errors.New("a failed burn-in fails the commissioning in its burn-in phase and names what failed")
		}
		if httpsboot.ClassifyBurnInCode(report.Code) != httpsboot.BurnInHardwareFinding {
			return errors.New("a failed burn-in names a finding about the hardware; an image that did not run is no verdict")
		}
	default:
		return errors.New("the burn-in evidence records no result")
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
	if plan.Content.BurnIn.Method == ops.HTTPSBootBurnIn {
		if err := validateHTTPSBurnIn(plan.Content, snapshot, evidence); err != nil {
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
