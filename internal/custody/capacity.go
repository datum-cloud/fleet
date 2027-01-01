package custody

import (
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MachineCapacity conditions the capacity projector derives. It is their only
// writer, and the allocator evaluates the same projection from live inputs
// instead of reading them.
const (
	ConditionPrepared  = "Prepared"
	ConditionHealthy   = "Healthy"
	ConditionAvailable = "Available"
)

// ReasonNoDevice is the Prepared reason of planned capacity, which has no
// Device attached and so is never Prepared, Healthy or Available.
const ReasonNoDevice = "NoDevice"

// ReasonAdopted is the Prepared reason of capacity whose Device incarnation
// was adopted, and has not passed a commissioning since: it ran a workload
// Fleet did not install, so no earlier evidence describes it.
const ReasonAdopted = "Adopted"

// ReasonAllocationsUnreadable is the Prepared reason when the projector may
// not read allocations. Whether an allocation adopted the server is then
// unknown, and unknown is never Prepared.
const ReasonAllocationsUnreadable = "AllocationsUnreadable"

// ReasonPlanChanged is the Prepared reason when the latest commissioning
// passed under another plan than the current one.
const ReasonPlanChanged = "PlanChanged"

// ReasonIdentityChanged is the Healthy reason when the Device's identity or
// BMC key is not what its latest commissioning recorded.
const ReasonIdentityChanged = "IdentityChanged"

// ReasonEarlierWorkUnknown is the Available reason when the operations admitted
// for other records of the server could not be read. Available is then Unknown.
const ReasonEarlierWorkUnknown = "EarlierWorkUnknown"

// CleaningState is what the cleaning policy owner said about a capacity's
// cleaning policy reference.
type CleaningState string

const (
	CleaningResolved   CleaningState = "Resolved"
	CleaningUnresolved CleaningState = "Unresolved"
	// CleaningUnknown means the owner could not be reached. Available is
	// then Unknown, not False.
	CleaningUnknown CleaningState = "Unknown"
)

// LatestCommissioning is a Device's latest finished commissioning.
type LatestCommissioning struct {
	DeviceUID  string
	FinishedAt time.Time
	Evidence   ops.CommissioningEvidence
	// Failed is the reason an admitted commissioning ended Failed, such as
	// a passed deadline or invalid evidence. Its effects may have run, so
	// nothing it or an earlier run recorded shows the server's state.
	Failed string
}

// CurrentPlanInput is the Device's current plan, or why it has none.
type CurrentPlanInput struct {
	// Plan is nil when the Device has no current plan.
	Plan *ops.DeviceCommissioningPlan
	// Reference pins the plan incarnation and its content: its name,
	// generation, digest and approval name.
	Reference ops.ApprovedPlanReference
	// Reason is NoCurrentPlan or PlanAmbiguous when Plan is nil.
	Reason string
}

// DiscoveryInput is what BMC discovery last proved about the Device.
type DiscoveryInput struct {
	// Current is true when discovery matched the Device's identity for its
	// current generation, read its inventory within twice the interval, and
	// recorded the BMC key at its current endpoint.
	Current bool
	// KeyDigest is the BMC key digest discovery recorded.
	KeyDigest string
}

// CapacityInputs is everything the projector reads, all read before any
// write.
type CapacityInputs struct {
	Generation int64
	// DeviceUID is the UID of the capacity's Device; empty when it is
	// missing.
	DeviceUID string
	// DeviceSerial and DeviceSystemUUID are the Device's recorded identity.
	DeviceSerial, DeviceSystemUUID string
	DeviceActive                   bool
	// ExternalWorkload is true while the Device records a running workload
	// Fleet did not install.
	ExternalWorkload bool
	// NoDevice is true when the capacity has no Device attached: it is
	// planned, and nothing about it is a real machine.
	NoDevice bool
	// DeviceUnidentified is true when the capacity's Device has no hardware
	// ID (inventory.CapacityBackingError). Such a Device never backs
	// capacity.
	DeviceUnidentified bool
	// DeviceReplaced is true when the Device under the capacity's name is
	// another incarnation than the one the capacity was registered for.
	DeviceReplaced bool
	// Commissioning is nil when no commissioning has succeeded.
	Commissioning *LatestCommissioning
	CurrentPlan   CurrentPlanInput
	Discovery     DiscoveryInput
	// Custody is nil when the Device has no custody.
	Custody                 *ops.DeviceCustodySpec
	AllocationPolicyEnabled bool
	Cleaning                CleaningState
	// Duplicate is true when another Device in the provider scope shares
	// one of the Device's identity aliases.
	Duplicate bool
	// AdoptedAt is when the latest allocation that adopted this Device
	// incarnation was created, or nil when none did. Only a commissioning
	// that finished after it prepares the server.
	AdoptedAt *time.Time
	// AllocationsUnreadable is true when the allocations could not be read
	// for want of permission, so AdoptedAt is unknown rather than nil.
	AllocationsUnreadable bool
	// Occupant is the Active or Releasing allocation that names this Device
	// incarnation, or "". The allocator and custody give the server to nobody
	// else while there is one.
	Occupant string
	// EarlierRun, when not empty, is the operation admitted for another record
	// of the server that may still run, and until when. Custody refuses a claim
	// until then.
	EarlierRun string
	// EarlierRunsUnknown is true when those operations could not be read.
	EarlierRunsUnknown bool
	// InstallsNeedWipe is true when the capacity is given only to customers who
	// install on it. The allocator refuses each of them a used server that no
	// verified wipe shows clean.
	InstallsNeedWipe bool
	// NoReleaseWipe is true when the server's release would wipe it and a
	// site serving it does not report that its release wipe erases anything.
	// The allocator binds it to nobody, because its release could never free
	// it.
	NoReleaseWipe bool
	// ReleaseWipeUnknown is true when a site serving the server could not be
	// asked what its release wipe erases, or the server's drives could not be
	// planned against it.
	ReleaseWipeUnknown bool
	// DrivesNotErasable, when not empty, is why a site serving the server
	// wipes released servers but would refuse this server's drives: it names
	// the drive. The allocator binds it to nobody.
	DrivesNotErasable string
}

// CapacityProjection is the derived status: the three conditions and the
// inspected hardware, which is nil unless the latest commissioning passed.
type CapacityProjection struct {
	Conditions []metav1.Condition
	Hardware   *ops.InspectedHardware
}

// Available reports whether the projection offers the capacity.
func (p CapacityProjection) Available() bool {
	for _, condition := range p.Conditions {
		if condition.Type == ConditionAvailable {
			return condition.Status == metav1.ConditionTrue
		}
	}
	return false
}

// ProjectCapacity derives Prepared, Healthy and Available. Each false
// condition names the first check that failed. Available is advisory: the
// allocator decides with a conditional custody update.
func ProjectCapacity(in CapacityInputs) CapacityProjection {
	condition := func(kind string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
		return metav1.Condition{Type: kind, Status: status, Reason: reason, Message: message, ObservedGeneration: in.Generation}
	}
	no := func(kind, reason, message string) metav1.Condition {
		return condition(kind, metav1.ConditionFalse, reason, message)
	}
	var out CapacityProjection
	latest := in.Commissioning
	if latest != nil && (in.DeviceUID == "" || latest.DeviceUID != in.DeviceUID) {
		// Evidence for another incarnation of the Device proves nothing.
		latest = nil
	}
	var prepared metav1.Condition
	plan := in.CurrentPlan
	switch {
	case in.NoDevice:
		prepared = no(ConditionPrepared, ReasonNoDevice, "no Device is attached; the capacity is planned")
	case in.DeviceUnidentified:
		prepared = no(ConditionPrepared, "DeviceUnidentified", "the Device has no hardware ID, so it cannot back capacity")
	case in.DeviceReplaced:
		prepared = no(ConditionPrepared, "DeviceReplaced", "the capacity was registered for another incarnation of its Device")
	case in.AllocationsUnreadable:
		prepared = no(ConditionPrepared, ReasonAllocationsUnreadable, "the projector may not read allocations, so it cannot tell whether the server was adopted")
	case in.AdoptedAt != nil && (latest == nil || !latest.FinishedAt.After(*in.AdoptedAt)):
		prepared = no(ConditionPrepared, ReasonAdopted, "the server was adopted running a workload Fleet did not install; only a commissioning that passes after the adoption prepares it")
	case latest == nil:
		prepared = no(ConditionPrepared, "NotCommissioned", "no commissioning has succeeded")
	case latest.Failed != "":
		prepared = no(ConditionPrepared, "CommissioningFailed", "the latest commissioning ended Failed ("+latest.Failed+"); the server stays out of the pool until a commissioning passes")
	case latest.Evidence.Result != ops.CommissioningPassed:
		prepared = no(ConditionPrepared, "CommissioningFailed", "the latest commissioning failed in its "+string(latest.Evidence.FailedPhase)+" phase")
	case plan.Plan == nil && plan.Reason == ReasonPlanAmbiguous:
		prepared = no(ConditionPrepared, ReasonPlanAmbiguous, "more than one plan applies to the Device")
	case plan.Plan == nil:
		prepared = no(ConditionPrepared, ReasonNoCurrentPlan, "no qualified plan applies to the Device")
	case latest.Evidence.Plan != plan.Reference:
		prepared = no(ConditionPrepared, ReasonPlanChanged, "the latest commissioning used another plan than the current one")
	default:
		prepared = condition(ConditionPrepared, metav1.ConditionTrue, "Commissioned", "the server passed commissioning under the current plan")
		out.Hardware = latest.Evidence.Hardware
	}
	var healthy metav1.Condition
	switch {
	case prepared.Status != metav1.ConditionTrue:
		healthy = no(ConditionHealthy, "NotPrepared", "the server is not prepared")
	case !in.Discovery.Current:
		healthy = no(ConditionHealthy, "DiscoveryNotCurrent", "discovery evidence is missing or old")
	case !strings.EqualFold(strings.TrimSpace(in.DeviceSerial), strings.TrimSpace(latest.Evidence.SerialNumber)) || !strings.EqualFold(in.DeviceSystemUUID, latest.Evidence.SystemUUID) || in.Discovery.KeyDigest != latest.Evidence.BMCPublicKeySHA256:
		healthy = no(ConditionHealthy, ReasonIdentityChanged, "the Device's identity or BMC key differs from what commissioning recorded")
	default:
		healthy = condition(ConditionHealthy, metav1.ConditionTrue, "EvidenceCurrent", "commissioning and discovery evidence are current")
	}
	var available metav1.Condition
	custody := in.Custody
	switch {
	case healthy.Status != metav1.ConditionTrue:
		available = no(ConditionAvailable, "NotHealthy", "the server is not healthy")
	case custody == nil:
		available = no(ConditionAvailable, "CustodyMissing", "the Device has no custody")
	case custody.Holder.Type != ops.HolderNone || custody.ActiveOperation != nil:
		available = no(ConditionAvailable, "Held", "the holder is "+string(custody.Holder.Type))
	case in.Occupant != "":
		available = no(ConditionAvailable, "StillAllocated", "custody has no holder, but allocation "+in.Occupant+" still names the server")
	case in.EarlierRun != "":
		available = no(ConditionAvailable, ReasonOperationInProgress, in.EarlierRun)
	case in.ExternalWorkload:
		available = no(ConditionAvailable, ReasonExternalWorkload, "the Device records a running workload that Fleet did not install")
	case unproven(custody) != "":
		available = no(ConditionAvailable, "WipeProofEnded", unproven(custody))
	case !in.AllocationPolicyEnabled:
		available = no(ConditionAvailable, "AllocationDisabled", "the allocation policy is not enabled")
	case !in.DeviceActive:
		available = no(ConditionAvailable, "DeviceNotActive", "the Device is not Active")
	case in.Duplicate:
		available = no(ConditionAvailable, "IdentityConflict", "another Device shares an identity alias")
	case in.Cleaning == CleaningUnknown:
		available = condition(ConditionAvailable, metav1.ConditionUnknown, "CleaningPolicyUnknown", "the cleaning policy owner could not be reached")
	case in.Cleaning != CleaningResolved:
		available = no(ConditionAvailable, "CleaningPolicyUnresolved", "the cleaning policy reference does not resolve")
	case in.InstallsNeedWipe && custody.Held != nil && !wiped(custody):
		available = no(ConditionAvailable, "WipeRequired", "an allocation held the server before, and no verified wipe since is its latest operation")
	case in.EarlierRunsUnknown:
		available = condition(ConditionAvailable, metav1.ConditionUnknown, ReasonEarlierWorkUnknown, "whether an operation admitted for an earlier record of the server may still run could not be read")
	case in.ReleaseWipeUnknown:
		available = condition(ConditionAvailable, metav1.ConditionUnknown, ReasonReleaseWipeUnknown, "a site serving the server could not be asked what its release wipe erases")
	case in.NoReleaseWipe:
		available = no(ConditionAvailable, ReasonNoReleaseWipe, "its release would wipe it, and a site serving it does not report that it runs release wipes")
	case in.DrivesNotErasable != "":
		available = no(ConditionAvailable, ReasonDrivesNotErasable, DrivesNotErasablePrefix+in.DrivesNotErasable)
	default:
		available = condition(ConditionAvailable, metav1.ConditionTrue, "Available", "the server can be allocated")
	}
	out.Conditions = []metav1.Condition{prepared, healthy, available}
	return out
}

// wiped reports whether custody's current result is a successful wipe that
// proves each drive by serial number. The allocator checks the wipe itself as
// well, so this can be true for a wipe that it refuses, never the reverse.
func wiped(spec *ops.DeviceCustodySpec) bool {
	last := CurrentResult(spec)
	return last != nil && last.Kind == "DeviceWipe" && last.Phase == ops.PhaseSucceeded && len(wipeProof(last.Name, last.Fence, last.Evidence, last.FinishedAt).DriveSerials) != 0
}

// DeviceIncarnation is one Device incarnation: its name and the UID the
// operation's ops.LabelDeviceUID label records.
type DeviceIncarnation struct {
	Name string
	UID  string
}

// unrun reports an admitted commissioning a site ended as UnsupportedKind
// with no evidence: the site says it runs no worker for the kind, so it did
// no work on the server. The rule rests on the site's own report, as a
// passed result does. Any other admitted failure, and one that carries
// evidence, may have changed the server.
func unrun(status *ops.OperationStatus) bool {
	return status.Reason == ReasonUnsupportedKind && (status.Evidence == nil || len(status.Evidence.Raw) == 0)
}

// LatestFinished returns, for each Device incarnation, the commissioning
// that finished last: one that Succeeded, or one that ended Failed after it
// was admitted, whose effects may have run. A refusal at admission sent
// nothing and is ignored, as are a commissioning no site worker ran,
// diagnostics and cancelled operations. Ties break on the higher fence,
// then the name, so every reader picks the same one.
func LatestFinished(operations []ops.Operation) map[DeviceIncarnation]ops.Operation {
	out := map[DeviceIncarnation]ops.Operation{}
	for _, operation := range operations {
		status := operation.OperationStatus()
		admittedFailure := status.Phase == ops.PhaseFailed && (status.Admission != nil || status.AdmittedAt != nil) && !unrun(status)
		if (status.Phase != ops.PhaseSucceeded && !admittedFailure) || status.FinishedAt == nil || diagnosticOnly(operation) {
			continue
		}
		device := DeviceIncarnation{Name: operation.Envelope().DeviceRef.Name, UID: operation.GetLabels()[ops.LabelDeviceUID]}
		current, ok := out[device]
		if !ok || later(operation, current) {
			out[device] = operation
		}
	}
	return out
}

func later(a, b ops.Operation) bool {
	at, bt := a.OperationStatus().FinishedAt.Time, b.OperationStatus().FinishedAt.Time
	switch {
	case !at.Equal(bt):
		return at.After(bt)
	case a.OperationStatus().Fence != b.OperationStatus().Fence:
		return a.OperationStatus().Fence > b.OperationStatus().Fence
	}
	return a.GetName() > b.GetName()
}

// diagnosticOnly reports an operation whose evidence says nothing about the
// Device's fitness, so it never replaces the latest commissioning.
func diagnosticOnly(operation ops.Operation) bool {
	commissioning, ok := operation.(*ops.DeviceCommissioning)
	return ok && commissioning.Spec.Plan.Content.BurnIn.Method == ops.HTTPSBootDiagnostic
}
