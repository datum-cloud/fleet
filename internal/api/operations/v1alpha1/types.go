// Package v1alpha1 holds Device custody and the Device operation kinds in
// fleet.datumapis.com, as proposed in datum-cloud/fleet#174 at d4d17f9.
//
// DeviceCustody is a coordination record, like a Lease: its fields live in
// spec and the coordinator is their only writer. Every operation kind shares
// one envelope (OperationEnvelope) and one status (OperationStatus). The
// coordinator is the only writer of operation status. Requesters write an
// operation's spec once, at create; it is immutable afterwards.
//
// DeviceReleaseRecovery is a request, not an operation, as an AssetNote is a
// record: custody never admits it. The release controller consumes it and is
// the only writer of its status; every custody change it makes goes through
// the coordinator.
//
// Nothing here sends anything to a BMC. These kinds live only in the provider
// project and are never served to consumer projects.
package v1alpha1

import (
	"encoding/json"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"go.datum.net/fleet/internal/api"
)

var GroupVersion = schema.GroupVersion{Group: "fleet.datumapis.com", Version: "v1alpha1"}

// CustodyFinalizer keeps custody until its holder is Retired, and beyond that
// once an allocation held the server.
const CustodyFinalizer = "fleet.datumapis.com/custody"

// DeviceCustody names who holds one Device, the one operation running on it,
// and its fence. It has the same name and namespace as its Device.
type DeviceCustody struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceCustodySpec `json:"spec"`
}

type HolderType string

const (
	HolderNone       HolderType = "None"
	HolderAllocation HolderType = "Allocation"
	HolderRelease    HolderType = "Release"
	HolderService    HolderType = "Service"
	HolderRetired    HolderType = "Retired"
)

// ReleaseGate is one machine lifecycle release obligation. The set is closed;
// a gate the coordinator does not know stays open.
type ReleaseGate string

const (
	GateOperations ReleaseGate = "Operations"
	GateAccess     ReleaseGate = "Access"
	GateNetwork    ReleaseGate = "Network"
	GateAddress    ReleaseGate = "Address"
	GateCleaning   ReleaseGate = "Cleaning"
	GateQuota      ReleaseGate = "Quota"
)

// ReleaseGates is every gate, in the order the machine lifecycle settles them.
var ReleaseGates = []ReleaseGate{GateOperations, GateAccess, GateNetwork, GateAddress, GateCleaning, GateQuota}

type DeviceCustodySpec struct {
	DeviceRef DeviceReference `json:"deviceRef"`
	Holder    Holder          `json:"holder"`
	// Fence only rises: when an operation is admitted, and when one ends
	// without a result the coordinator accepted.
	Fence           int64            `json:"fence"`
	ActiveOperation *ActiveOperation `json:"activeOperation,omitempty"`
	LastResult      *OperationResult `json:"lastResult,omitempty"`
	LastBMCResult   *OperationResult `json:"lastBMCResult,omitempty"`
	// Held marks a server that an allocation held. The claim writes it, and
	// nothing Fleet does removes it, not even a verified wipe or the end of
	// the Device.
	Held *HeldServer `json:"held,omitempty"`
	// WipeProof is the wipe the server was last claimed on, or the later one
	// whose proof ended. No operation replaces it.
	WipeProof *WipeProof `json:"wipeProof,omitempty"`
	// OperatingSystem is what is on the server's boot disk, as far as Fleet
	// knows. The coordinator decides it in the same write that records the
	// end of an operation that can change the disk, so it follows custody's
	// order of operations. Absent means nothing was recorded, which reads
	// Unknown.
	OperatingSystem *DiskOperatingSystem `json:"operatingSystem,omitempty"`
}

// DiskOperatingSystem is what is on a server's boot disk. It records what
// Fleet's own operations proved. It does not follow what a running system
// does to its own disk, as a Machine's operating system does not.
type DiskOperatingSystem struct {
	State DiskOSState `json:"state"`
	// Image is the image the install wrote, only in Installed. DisplayName
	// and BuildDate are set when the install recorded them.
	Image *DiskImage `json:"image,omitempty"`
	// InstalledAt is when that install ended, only in Installed.
	InstalledAt *metav1.Time `json:"installedAt,omitempty"`
	// Operation is the operation whose end set the state, at the fence it
	// was admitted at. Every state an operation's end sets has one.
	Operation *FencedOperation `json:"operation,omitempty"`
	// Reason says why the state is Unknown, only in Unknown.
	Reason DiskOSReason `json:"reason,omitempty"`
	// Since is when the state was recorded. Only NotRecorded has none.
	Since *metav1.Time `json:"since,omitempty"`
	// DriveSerials are the drives the record was made on, in lowercase: the
	// drives a wipe proved erased, or those discovery last read in the
	// server when an install or an adoption's claim recorded it. Only these
	// drives, read in another server, end the record, and a read of the
	// server that lists another set ends it too.
	DriveSerials []string `json:"driveSerials,omitempty"`
	// DrivesUnread says the record was made with no clean read of the
	// server's drives, so it lists none. The server's own read does not end
	// it; the first clean read after it records its drives.
	DrivesUnread bool `json:"drivesUnread,omitempty"`
	// Adoption is set only on ExistingSystem: the claim that recorded it,
	// and the record it replaced, so undoing the claim puts that back.
	Adoption *DiskAdoption `json:"adoption,omitempty"`
}

// DiskAdoption is the adoption claim that recorded ExistingSystem.
type DiskAdoption struct {
	// Allocation is the allocation whose claim recorded it.
	Allocation string `json:"allocation"`
	// Replaced is the record the claim replaced, whatever its state. Absent
	// means there was none.
	Replaced *DiskReplaced `json:"replaced,omitempty"`
}

// DiskReplaced is a record an adoption replaced, kept to put back when the
// claim is undone. It is never ExistingSystem: an adoption over another keeps
// what that one replaced. A stored one without a state is an Unknown record.
type DiskReplaced struct {
	State        DiskOSState      `json:"state,omitempty"`
	Image        *DiskImage       `json:"image,omitempty"`
	InstalledAt  *metav1.Time     `json:"installedAt,omitempty"`
	Operation    *FencedOperation `json:"operation,omitempty"`
	Reason       DiskOSReason     `json:"reason,omitempty"`
	Since        *metav1.Time     `json:"since,omitempty"`
	DriveSerials []string         `json:"driveSerials,omitempty"`
	DrivesUnread bool             `json:"drivesUnread,omitempty"`
}

// DiskOSState is what a server's boot disk holds.
type DiskOSState string

const (
	// DiskOSNotInstalled: a wipe proved every drive erased.
	DiskOSNotInstalled DiskOSState = "NotInstalled"
	// DiskOSInstalled: an install succeeded and wrote Image.
	DiskOSInstalled DiskOSState = "Installed"
	// DiskOSExistingSystem: a customer's adoption of the server says it runs
	// a workload Fleet did not install.
	DiskOSExistingSystem DiskOSState = "ExistingSystem"
	// DiskOSUnknown: the disk may have changed since anything proved what is
	// on it.
	DiskOSUnknown DiskOSState = "Unknown"
)

// DiskOSReason is why a boot disk's content is Unknown.
type DiskOSReason string

const (
	// DiskOSNotRecorded: nothing has recorded the disk, as for custody from
	// before the record existed. Only a summary reports it; custody leaves
	// the record absent.
	DiskOSNotRecorded DiskOSReason = "NotRecorded"
	// DiskOSInstallNotCompleted: an install ended without success after it
	// may have written the disk.
	DiskOSInstallNotCompleted DiskOSReason = "InstallNotCompleted"
	// DiskOSWipeNotCompleted: a wipe ended without proof after it may have
	// changed the disk.
	DiskOSWipeNotCompleted DiskOSReason = "WipeNotCompleted"
	// DiskOSWipeNotProven: a wipe succeeded without evidence for each
	// drive by serial number.
	DiskOSWipeNotProven DiskOSReason = "WipeNotProven"
	// DiskOSDisksWiped: a disk wipe cleared other disks of the server. It
	// never proves the boot disk blank.
	DiskOSDisksWiped DiskOSReason = "DisksWiped"
	// DiskOSImageNotRecorded: an install succeeded, but its image could not
	// be read when it ended.
	DiskOSImageNotRecorded DiskOSReason = "ImageNotRecorded"
	// DiskOSDriveMoved: one of the server's drives was read in another
	// server since.
	DiskOSDriveMoved DiskOSReason = "DriveMoved"
	// DiskOSDrivesChanged: a read of the server lists other drives than
	// the record was made on.
	DiskOSDrivesChanged DiskOSReason = "DrivesChanged"
	// DiskOSDeviceRecreated: the Device was recorded again under the same
	// name, which may be another server.
	DiskOSDeviceRecreated DiskOSReason = "DeviceRecreated"
)

// DiskImage is an image as the install recorded it.
type DiskImage struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	BuildDate   string `json:"buildDate,omitempty"`
}

// FencedOperation names one admission of an operation.
type FencedOperation struct {
	OperationReference `json:",inline"`
	Fence              int64 `json:"fence"`
}

// WipeProof is a verified wipe that shows a server clean, until one of its
// drives is used in another server.
type WipeProof struct {
	// Wipe and Fence name the DeviceWipe and the fence it was admitted at.
	Wipe  string `json:"wipe"`
	Fence int64  `json:"fence"`
	// Began is when the wipe began, and DriveSerials is each drive it erased,
	// in lowercase.
	Began        metav1.Time `json:"began"`
	DriveSerials []string    `json:"driveSerials,omitempty"`
	// Ended says why the wipe proves nothing any more. It is never cleared.
	Ended string `json:"ended,omitempty"`
}

// HeldServer names a server an allocation held by everything that identifies
// it, in lowercase, so it is found again under another Device name.
type HeldServer struct {
	// Allocation is the first allocation known to have held the server.
	Allocation    string   `json:"allocation"`
	SystemUUIDs   []string `json:"systemUUIDs,omitempty"`
	SerialNumbers []string `json:"serialNumbers,omitempty"`
	DriveSerials  []string `json:"driveSerials,omitempty"`
}

// DeviceReference names the Device. No spec holds an object UID: the Device
// incarnation is in the LabelDeviceUID label of the operation or custody,
// which the coordinator compares with the Device's UID.
type DeviceReference struct {
	Name string `json:"name"`
}

// LabelDeviceUID records the Device incarnation an operation or custody
// record is for. It is the same label the Metal provider puts on a
// MachineAllocation.
const LabelDeviceUID = "fleet.datumapis.com/device-uid"

// LabelAllocationUID records on custody the allocation that last took over a
// claim made under its name. Custody's spec names an allocation by name only,
// and a deleted allocation's name can be in use again. It stays when the
// server is free, where nothing reads it.
const LabelAllocationUID = "fleet.datumapis.com/allocation-uid"

// LabelInstallationUID records the Installation a DeviceInstallation
// fulfills. The operation's name hashes it, and admission checks the name.
const LabelInstallationUID = "fleet.datumapis.com/installation-uid"

// AnnotationPredecessor records, on an allocation's DeviceInstallation, the
// last one that may have changed the server when this one was asked for: a
// DeviceInstallation's name, or None. Admission refuses the installation once
// that is another one. One created before Fleet recorded it has none.
const AnnotationPredecessor = "fleet.datumapis.com/predecessor"

// AnnotationInstallationName records the name of the Installation a
// DeviceInstallation fulfills, so a Machine can name what its server runs
// after that Installation is deleted.
const AnnotationInstallationName = "fleet.datumapis.com/installation-name"

// AnnotationTakesOffSale, on a new DeviceCommissioningPlan, names the Devices
// its author means to take off sale, comma-separated. Admission refuses a
// plan that takes any other qualified Device off sale.
const AnnotationTakesOffSale = "fleet.datumapis.com/takes-off-sale"

// AnnotationLoginUser records, on a DeviceInstallation that carries a
// customer's SSH keys, the login user of the image it installs. The
// Installation reports it on success, even if the image is withdrawn or
// deleted by then. The site does not read it.
const AnnotationLoginUser = "fleet.datumapis.com/login-user"

// AnnotationImageDisplayName and AnnotationImageBuildDate record, on a new
// DeviceInstallation, the label and build date of the image definition Fleet
// admitted, when it has them. The Installation reports them with its resolved
// image, even if the image is withdrawn or deleted by then. The site does not
// read them.
const (
	AnnotationImageDisplayName = "fleet.datumapis.com/image-display-name"
	AnnotationImageBuildDate   = "fleet.datumapis.com/image-build-date"
)

type LocalReference struct {
	Name string `json:"name"`
}

// Holder is who holds the Device. AllocationRef is set only for Allocation
// and Release, and OpenGates only for Release.
type Holder struct {
	Type          HolderType      `json:"type"`
	AllocationRef *LocalReference `json:"allocationRef,omitempty"`
	OpenGates     []ReleaseGate   `json:"openGates,omitempty"`
	// Recovery is set only on a Release holder that a DeviceReleaseRecovery
	// took. Only that recovery closes the Cleaning gate.
	Recovery *LocalReference `json:"recovery,omitempty"`
	// ClaimFence is custody's fence when the claim took the Device, set only
	// on an Allocation holder. While the fence is unchanged nothing was
	// admitted since, so a claim for an allocation that is over can be
	// undone without a wipe.
	ClaimFence *int64 `json:"claimFence,omitempty"`
}

// OperationReference names an operation by kind and name. Custody always
// records it with the fence it was admitted at, which identifies the
// admission uniquely: a same-name operation created later is admitted at a
// higher fence.
type OperationReference struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// ActiveOperation is the one admitted operation. Custody retains its exact
// input digest and Device snapshot before anything is delivered, so delivery
// can be replayed from custody after a crash.
type ActiveOperation struct {
	OperationReference `json:",inline"`
	Fence              int64          `json:"fence"`
	Phase              Phase          `json:"phase"`
	AdmittedAt         metav1.Time    `json:"admittedAt"`
	Deadline           metav1.Time    `json:"deadline"`
	InputDigest        string         `json:"inputDigest"`
	Snapshot           DeviceSnapshot `json:"snapshot"`
	Creator            Creator        `json:"creator"`
	// Site is the site that served the Device at admission. Only that site
	// runs the operation and reports its result, also after the Device moves
	// to another site. It is empty when an earlier coordinator
	// admitted it, or when no configured site serves the Device.
	Site string `json:"site,omitempty"`
	// Stop is set once the coordinator stops the operation. It is set once
	// and never removed while the operation is active.
	Stop *OperationStop `json:"stop,omitempty"`
	// Progress is the canonical evidence of the site's latest progress
	// result, Dispatched or Verifying, while the operation runs. The
	// coordinator copies it to the operation's status evidence, and the
	// final result replaces it.
	Progress *runtime.RawExtension `json:"progress,omitempty"`
}

// CurrentFence is the fence the active operation's assignment and its
// accepted result carry: the stop's fence once it is stopping, and the
// admission fence before. Fence alone still identifies the admission.
func (a ActiveOperation) CurrentFence() int64 {
	if a.Stop != nil {
		return a.Stop.Fence
	}
	return a.Fence
}

// StopReason is why the coordinator stopped an operation.
type StopReason string

const (
	// StopRequested means the requester asked, or deleted the operation.
	StopRequested StopReason = "Requested"
	// StopHolderChanged means the Device's holder no longer matches the
	// operation's authority, such as after its allocation began releasing.
	StopHolderChanged StopReason = "HolderChanged"
)

// OperationStop records that the coordinator is stopping an active
// operation of a stoppable kind. The one custody update that sets it raises
// custody's fence to Fence, so the site stops the running worker, and keeps
// the deadline. The operation ends when custody accepts the site's result
// at Fence, or Failed at its deadline plus the clock-skew margin.
type OperationStop struct {
	Fence  int64       `json:"fence"`
	Reason StopReason  `json:"reason"`
	At     metav1.Time `json:"at"`
}

// DeviceSnapshot is what admission captured about the Device. The site
// checks the BMC against it before it sends anything.
type DeviceSnapshot struct {
	BMCEndpoint         string `json:"bmcEndpoint"`
	SystemUUID          string `json:"systemUUID"`
	BootMACAddress      string `json:"bootMACAddress,omitempty"`
	BMCPublicKeySHA256  string `json:"bmcPublicKeySHA256"`
	DeviceGeneration    int64  `json:"deviceGeneration"`
	DiscoveryObservedAt string `json:"discoveryObservedAt"`
	// Extra holds bounded fields a kind adds at admission, such as the reset
	// types discovery offered. The worker sees what admission saw.
	Extra map[string]string `json:"extra,omitempty"`
}

// OperationResult is how one operation ended, with its typed evidence.
type OperationResult struct {
	OperationReference `json:",inline"`
	Fence              int64                 `json:"fence"`
	Phase              Phase                 `json:"phase"`
	Reason             string                `json:"reason,omitempty"`
	Message            string                `json:"message,omitempty"`
	FinishedAt         metav1.Time           `json:"finishedAt"`
	Evidence           *runtime.RawExtension `json:"evidence,omitempty"`
	// Outcome is decided when the coordinator records the result, from the
	// site's cause, the kind's cause list and the proof rules. Only a kind
	// with an outcome records one.
	Outcome *Outcome `json:"outcome,omitempty"`
	// FinalPower is the site's read of the server's power after the
	// operation's last command, copied from the site's result. It is a
	// reading, never evidence: it proves no success, changes no phase and
	// closes no gate.
	FinalPower *PowerObservation `json:"finalPower,omitempty"`
}

// Phase is an operation phase.
type Phase string

const (
	PhasePending    Phase = "Pending"
	PhaseAdmitted   Phase = "Admitted"
	PhaseDispatched Phase = "Dispatched"
	PhaseVerifying  Phase = "Verifying"
	PhaseSucceeded  Phase = "Succeeded"
	PhaseFailed     Phase = "Failed"
	PhaseCancelled  Phase = "Cancelled"
)

// Ended reports whether an operation in this phase has finished.
func (p Phase) Ended() bool {
	return p == PhaseSucceeded || p == PhaseFailed || p == PhaseCancelled
}

// Running reports whether custody can name an operation in this phase as
// active.
func (p Phase) Running() bool {
	return p == PhaseAdmitted || p == PhaseDispatched || p == PhaseVerifying
}

// Creator is the authenticated caller that created an operation. A
// validating webhook rejects any other value and any change. UID is set only
// when the caller's credential carries one.
type Creator struct {
	Username string `json:"username"`
	UID      string `json:"uid,omitempty"`
}

// Authority is why an operation may act. Exactly one field is set.
type Authority struct {
	AllocationRef  *LocalReference `json:"allocationRef,omitempty"`
	ServiceRequest *ServiceRequest `json:"serviceRequest,omitempty"`
}

// ServiceRequest is a staff request. Reason is required.
type ServiceRequest struct {
	Reason string `json:"reason"`
}

// OperationEnvelope is the spec every operation kind starts with.
type OperationEnvelope struct {
	Creator   Creator         `json:"creator"`
	DeviceRef DeviceReference `json:"deviceRef"`
	Authority Authority       `json:"authority"`
}

// OperationStatus is the status every operation kind shares. The coordinator
// copies it from custody.
type OperationStatus struct {
	// Admission is the coordinator's record that it admitted this object.
	// It is written before custody names the operation, so custody matches
	// an operation only by its name and this fence; a same-name object
	// created later has none.
	Admission   *OperationAdmission `json:"admission,omitempty"`
	Phase       Phase               `json:"phase,omitempty"`
	Reason      string              `json:"reason,omitempty"`
	Message     string              `json:"message,omitempty"`
	Fence       int64               `json:"fence,omitempty"`
	AdmittedAt  *metav1.Time        `json:"admittedAt,omitempty"`
	Deadline    *metav1.Time        `json:"deadline,omitempty"`
	FinishedAt  *metav1.Time        `json:"finishedAt,omitempty"`
	InputDigest string              `json:"inputDigest,omitempty"`
	Snapshot    *DeviceSnapshot     `json:"snapshot,omitempty"`
	// ResolvedBootstrap is the bootstrap Secret admission resolved for an
	// installation that names one. Custody's admission snapshot is the
	// record; this is its copy.
	ResolvedBootstrap *ResolvedBootstrap `json:"resolvedBootstrap,omitempty"`
	// Evidence is the kind's typed result evidence, as recorded in custody.
	Evidence *runtime.RawExtension `json:"evidence,omitempty"`
	// Outcome is how the operation ended, copied from custody's result in
	// the write that ends the operation, or decided with that write for an
	// operation custody never admitted. It never changes after.
	Outcome *Outcome `json:"outcome,omitempty"`
	// FinalPower is the site's read of the server's power after the
	// operation's last command, copied from custody's result. It is absent
	// when the BMC did not answer, and is never evidence.
	FinalPower *PowerObservation `json:"finalPower,omitempty"`
	// Conditions holds ConditionWaiting while the operation is Pending, or
	// waits to be decided again after its custody was lost, and nothing once
	// it is admitted or ended, except that an operation the coordinator
	// refused after its custody was lost keeps ConditionCustodyLost.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Progress is the site's latest report of what the running operation is
	// doing. It is status, never evidence: custody never records it, and
	// nothing reads it to decide an outcome. It is set only while the
	// operation runs, only for a kind that declares steps, and only from the
	// fence the operation runs at.
	Progress *OperationProgress `json:"progress,omitempty"`
	// Steps is every step the operation took, kept after it ends, for a kind
	// that declares steps. The coordinator merges the site's step list into
	// it and never removes or reorders an entry, except to keep
	// MaxOperationSteps: the first entry and the latest ones. Like Progress,
	// it is status, never evidence, and custody never records it. Done says
	// only that the site moved on.
	Steps []OperationStep `json:"steps,omitempty"`
	// OmittedSteps counts the entries dropped from Steps to keep its bound.
	OmittedSteps int32 `json:"omittedSteps,omitempty"`
	// Waiting says why an accepted operation has not started: while it is
	// Pending, or admitted before the site reported its first step. It is
	// cleared in the write that copies the first step and in the write that
	// ends the operation.
	Waiting *OperationWaiting `json:"waiting,omitempty"`
}

// OperationProgress is one report of a running operation's step. The
// coordinator copies it from the site's handoff, and only a report later in
// order replaces it.
type OperationProgress struct {
	// Step is one of the steps the operation's kind declares.
	Step string `json:"step"`
	// StepStartedAt is when the site began the step.
	StepStartedAt metav1.Time `json:"stepStartedAt"`
	// StepDeadline is when the step must end by, for a step with its own
	// limit, such as the installer fetch.
	StepDeadline *metav1.Time `json:"stepDeadline,omitempty"`
	// LastReportAt is when the server last reported to the site: a boot file
	// it fetched or a post from its installer. It is unset until the server
	// reports.
	LastReportAt *metav1.Time `json:"lastReportAt,omitempty"`
	// ReportedAt is when the site wrote the report. It is shown only; it
	// orders nothing.
	ReportedAt metav1.Time `json:"reportedAt"`
	// Series is when the handoff the report came from was created, and
	// Sequence the report's number on it. Only a report with a later series,
	// or the same series and a higher sequence, replaces this one.
	Series   metav1.Time `json:"series"`
	Sequence int64       `json:"sequence"`
	// ReportExpected says whether the kind's step list expects the server to
	// report in this step. Readers mark a step stalled only when it is true
	// and the later of LastReportAt and StepStartedAt is more than
	// StallAfter ago. Status stores no stalled flag.
	ReportExpected bool `json:"reportExpected,omitempty"`
	// StalledMessage and OverdueMessage are the step's fixed staff sentences
	// for what to do next when the step is stalled, and when its deadline or
	// the operation's has passed before the result arrived. The kind
	// declares them with the step. Readers show them as written.
	StalledMessage string `json:"stalledMessage,omitempty"`
	OverdueMessage string `json:"overdueMessage,omitempty"`
	// Drives is each planned drive's erase, for a wipe. It is progress,
	// never proof: a drive's Complete proves nothing about that drive.
	Drives []DriveProgress `json:"drives,omitempty"`
}

// StallAfter is how long a step that expects reports may go without one
// before readers mark it stalled.
const StallAfter = 10 * time.Minute

// MaxProgressDrives bounds Progress.Drives: a wipe plans at most this many
// installer drives, and the BMC's erases add a few.
const MaxProgressDrives = 32

// DriveEraseState is how far one planned drive's erase has come.
type DriveEraseState string

const (
	// DriveWaiting is planned, with nothing written yet.
	DriveWaiting DriveEraseState = "Waiting"
	// DriveErasing has some bytes written, or the BMC's erase task runs.
	DriveErasing DriveEraseState = "Erasing"
	// DriveVerifying has every byte written, and is being read back.
	DriveVerifying DriveEraseState = "Verifying"
	// DriveComplete has every byte written and read back, or the BMC's
	// erase task is done.
	DriveComplete DriveEraseState = "Complete"
)

// Rank orders the states a drive moves through. An unknown state ranks -1.
func (s DriveEraseState) Rank() int {
	return slices.Index([]DriveEraseState{DriveWaiting, DriveErasing, DriveVerifying, DriveComplete}, s)
}

// DriveProgress is one planned drive's erase, keyed by the plan's name and
// never by serial.
type DriveProgress struct {
	Name   string          `json:"name"`
	State  DriveEraseState `json:"state"`
	Method CleaningMethod  `json:"method,omitempty"`
	// ErasedPercent is of the drive's bytes written, and VerifiedPercent of
	// the bytes its check reads back.
	ErasedPercent   int32 `json:"erasedPercent"`
	VerifiedPercent int32 `json:"verifiedPercent"`
	// StartedAt is when the drive left Waiting, and CompletedAt when it
	// reached Complete, each in the site's clock.
	StartedAt   *metav1.Time `json:"startedAt,omitempty"`
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// MaxOperationSteps bounds Status.Steps: the first entry and the latest
// MaxOperationSteps-1.
const MaxOperationSteps = 32

// StepState is how a kept step ended, or Running for the open one.
type StepState string

const (
	StepRunning StepState = "Running"
	// StepDone means the site moved on to a later step. It never means the
	// step's work happened.
	StepDone StepState = "Done"
	// StepFailed is the step a failed run stopped in, and the steps that
	// undid it.
	StepFailed StepState = "Failed"
	// StepSkipped is a declared step the run passed over.
	StepSkipped   StepState = "Skipped"
	StepCancelled StepState = "Cancelled"
	// StepUnknown is a step whose end nobody saw: the operation reached its
	// deadline, or was admitted again, while the step ran.
	StepUnknown StepState = "Unknown"
)

// OperationStep is one step an operation took. It is identified by its step
// and its start, and carries no fence: the status names the fence the
// operation runs at.
type OperationStep struct {
	Step      string       `json:"step"`
	StartedAt metav1.Time  `json:"startedAt"`
	EndedAt   *metav1.Time `json:"endedAt,omitempty"`
	State     StepState    `json:"state"`
}

// OperationWaiting is why an accepted operation has not started, and since
// when it waited for that reason. A new reason resets Since.
type OperationWaiting struct {
	Reason WaitingReason `json:"reason"`
	Since  metav1.Time   `json:"since"`
}

// WaitingReason is one of a closed set both portals name a wait by. Each
// has a fixed customer sentence; none quotes an operation message, which can
// name servers, sites or addresses.
type WaitingReason string

const (
	// WaitingPredecessorInstalling: another Installation of the Machine has
	// not ended. The Installation controller sets it before the operation
	// exists; the coordinator never does.
	WaitingPredecessorInstalling WaitingReason = "PredecessorInstalling"
	// WaitingServerBusy: earlier work on the server has not finished.
	WaitingServerBusy WaitingReason = "ServerBusy"
	// WaitingServerCheck: the server is being checked before the operation
	// starts.
	WaitingServerCheck WaitingReason = "ServerCheck"
	// WaitingSiteUnavailable: the server's site is not ready.
	WaitingSiteUnavailable WaitingReason = "SiteUnavailable"
	// WaitingAddressUnavailable: the network address the operation needs is
	// not there yet.
	WaitingAddressUnavailable WaitingReason = "AddressUnavailable"
	// WaitingForSite: admitted, and the site has taken no step. The default
	// after admission.
	WaitingForSite WaitingReason = "WaitingForSite"
	// WaitingDelayed: any other wait.
	WaitingDelayed WaitingReason = "Delayed"
)

// WaitingReasons is the closed set, in the order the table in the design
// lists them.
var WaitingReasons = []WaitingReason{WaitingPredecessorInstalling, WaitingServerBusy, WaitingServerCheck, WaitingSiteUnavailable,
	WaitingAddressUnavailable, WaitingForSite, WaitingDelayed}

// WaitingMessages are each reason's fixed customer sentence.
var WaitingMessages = map[WaitingReason]string{
	WaitingPredecessorInstalling: "Waiting for the install before it to finish.",
	WaitingServerBusy:            "Waiting for earlier work on this server to finish.",
	WaitingServerCheck:           "Datum is checking the server before the install starts.",
	WaitingSiteUnavailable:       "The server's site isn't ready yet. Datum keeps trying.",
	WaitingAddressUnavailable:    "Waiting for the network address the install needs.",
	WaitingForSite:               "Waiting for the site to start the install.",
	WaitingDelayed:               "Datum couldn't start the install yet. It keeps trying.",
}

// Before reports whether p comes before q in the order reports replace each
// other.
func (p OperationProgress) Before(q OperationProgress) bool {
	if !p.Series.Equal(&q.Series) {
		return p.Series.Before(&q.Series)
	}
	return p.Sequence < q.Sequence
}

// The steps operations report. Steps that mean the same in two kinds share
// a name. A step may be skipped, and some repeat. None of them says the
// operation succeeded.
const (
	// StepResuming: a new site process takes over a run an earlier one
	// began.
	StepResuming = "Resuming"
	// StepInspecting: the site reads the server's hardware and firmware over
	// its BMC. Commissioning only.
	StepInspecting        = "Inspecting"
	StepPoweringOff       = "PoweringOff"
	StepArmingBoot        = "ArmingBoot"
	StepPoweringOn        = "PoweringOn"
	StepAwaitingInstaller = "AwaitingInstaller"
	// StepInstallerRunning: the installer's configuration was fetched, and
	// it has not begun erasing or writing.
	StepInstallerRunning = "InstallerRunning"
	// StepBMCErasing: the BMC erases a drive behind a RAID controller. Wipe
	// only.
	StepBMCErasing = "BMCErasing"
	StepErasing    = "Erasing"
	StepVerifying  = "Verifying"
	// StepWritingImage: the installer is writing the image. Install only.
	StepWritingImage = "WritingImage"
	// StepWritingBootData: the installer is writing and checking the
	// first-boot data. Install only.
	StepWritingBootData = "WritingBootData"
	// StepRestartingToDisk: the disk is written; the site restores the boot
	// order and powers the server on from the disk. Install only.
	StepRestartingToDisk = "RestartingToDisk"
	// StepAwaitingFirstBoot: the site waits for the installed OS's
	// first-boot report. Install only.
	StepAwaitingFirstBoot = "AwaitingFirstBoot"
	// StepBurningIn: the burn-in image runs its workload. Commissioning only.
	StepBurningIn        = "BurningIn"
	StepCheckingEvidence = "CheckingEvidence"
	// StepUndoing: the run failed, and the site undoes what it did. Staff
	// read it as Stopping.
	StepUndoing = "Undoing"
)

// The staff sentences a declared step shows. Every step that expects
// reports stalls with StalledCheckConsole, and every step is overdue with
// OverdueCheckSite.
const (
	StalledCheckConsole = "Check the server's console."
	OverdueCheckSite    = "Check the site."
)

// DeclaredStep is one step a kind reports, with what readers need to show
// it.
type DeclaredStep struct {
	Name string
	// ReportExpected says the server reports during the step, so it can
	// stall.
	ReportExpected bool
	StalledMessage string
	OverdueMessage string
}

func silentStep(name string) DeclaredStep {
	return DeclaredStep{Name: name, OverdueMessage: OverdueCheckSite}
}

func reportingStep(name string) DeclaredStep {
	return DeclaredStep{Name: name, ReportExpected: true, StalledMessage: StalledCheckConsole, OverdueMessage: OverdueCheckSite}
}

// WipeSteps are the steps a DeviceWipe reports, in the order a hardware
// wipe takes them, except that BMCErasing follows InstallerRunning.
var WipeSteps = []DeclaredStep{silentStep(StepResuming), silentStep(StepBMCErasing), silentStep(StepPoweringOff), silentStep(StepArmingBoot),
	silentStep(StepPoweringOn), silentStep(StepAwaitingInstaller), reportingStep(StepInstallerRunning), reportingStep(StepErasing),
	reportingStep(StepVerifying), silentStep(StepCheckingEvidence), silentStep(StepUndoing)}

// InstallSteps are the steps a DeviceInstallation reports, in order. A
// virtual media install takes neither InstallerRunning nor WritingBootData.
var InstallSteps = []DeclaredStep{silentStep(StepResuming), silentStep(StepPoweringOff), silentStep(StepArmingBoot), silentStep(StepPoweringOn),
	silentStep(StepAwaitingInstaller), reportingStep(StepInstallerRunning), reportingStep(StepWritingImage), reportingStep(StepWritingBootData),
	silentStep(StepRestartingToDisk), silentStep(StepAwaitingFirstBoot), silentStep(StepCheckingEvidence), silentStep(StepUndoing)}

// CommissioningSteps are the steps a DeviceCommissioning burn-in reports,
// in order.
var CommissioningSteps = []DeclaredStep{silentStep(StepResuming), silentStep(StepInspecting), silentStep(StepPoweringOff), silentStep(StepArmingBoot),
	silentStep(StepPoweringOn), silentStep(StepAwaitingInstaller), reportingStep(StepBurningIn), silentStep(StepCheckingEvidence), silentStep(StepUndoing)}

// StepNames are the names of steps, in order.
func StepNames(steps []DeclaredStep) []string {
	names := make([]string, 0, len(steps))
	for _, step := range steps {
		names = append(names, step.Name)
	}
	return names
}

// ConditionWaiting is True while an operation waits to be admitted. Its
// reason and message are the status's own, and its transition time is when
// the wait was first recorded, however often the reason changes.
const ConditionWaiting = "Waiting"

// ConditionCustodyLost is True on an operation the coordinator refused after
// its custody was lost. It was admitted before that, so its site may have run
// it, and may go on until the operation's deadline. Its reason is the one the
// operation ended with. An operation custody holds the server for instead ends
// DeadlineExceeded at that deadline, without this condition.
const ConditionCustodyLost = "CustodyLost"

// OperationAdmission records the fence custody admitted an operation at.
type OperationAdmission struct {
	Fence int64 `json:"fence"`
}

// Operation is implemented by every operation kind.
type Operation interface {
	runtime.Object
	metav1.Object
	Envelope() *OperationEnvelope
	OperationStatus() *OperationStatus
}

// DeviceInstallation installs an image on an allocated Device. The Fleet
// provider for Metal creates it from an Installation.
type DeviceInstallation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceInstallationSpec `json:"spec"`
	Status            OperationStatus        `json:"status,omitempty"`
}

type DeviceInstallationSpec struct {
	HTTPSInstall      *HTTPSInstallInput `json:"httpsInstall,omitempty"`
	OperationEnvelope `json:",inline"`
	// The Installation this fulfills is in the name, which hashes the
	// Installation's UID, so a retried create collides and a same-name
	// Installation gets a new operation.
	Image     ImageInput   `json:"image"`
	Bootstrap *SealedInput `json:"bootstrap,omitempty"`
	// BootstrapSecretRef names the cloud-init Secret a staff installation
	// installs from, in the installation's namespace. The coordinator, not
	// the requester, reads and seals it. An installation sets at most one of
	// Bootstrap and BootstrapSecretRef.
	BootstrapSecretRef *BootstrapSecretReference `json:"bootstrapSecretRef,omitempty"`
	// PublicUserData is cloud-init user-data for the installed OS, 1 to
	// 8192 characters. Fleet checks its size and not what it says: any
	// cloud-init text passes, commands that run as root included. The whole
	// spec is at most 16 KiB as JSON. The text is not sealed, and
	// anyone who can read the installation can read it, so it must hold no
	// secret. Only an allocation's HTTPS installation sets it, and never
	// beside Bootstrap or BootstrapSecretRef.
	PublicUserData string `json:"publicUserData,omitempty"`
	// Hostname is the installed OS's default hostname, which bootstrap data
	// can override. An allocation's installation carries its Machine's name,
	// or none when that name is not a valid hostname. A staff installation
	// that sets none uses the Device's name.
	Hostname      string   `json:"hostname,omitempty"`
	BootInterface string   `json:"bootInterface"`
	TargetDisks   []string `json:"targetDisks"`
	// BootNetwork is the provisioning address for the network boot. It is
	// required at a site whose DHCP is synchronized and refused elsewhere.
	// A virtual media installation never carries one.
	BootNetwork *BootNetworkInput `json:"bootNetwork,omitempty"`
	// Delivery is how the image reaches the server. The requester selects
	// it when it creates the operation, and it never changes. Admission
	// requires it; the schema leaves it optional so installations stored
	// before it existed stay valid.
	Delivery                           DeliveryInput `json:"delivery"`
	OverwriteMembersWithAbsentPartners bool          `json:"overwriteMembersWithAbsentPartners,omitempty"`
}

type HTTPSInstallInput struct {
	BootMACAddress string `json:"bootMACAddress"`
}

// DeliveryMethod is how an operation's boot image reaches the server.
type DeliveryMethod string

const (
	// DeliveryNetworkBoot answers the boot NIC over DHCP and boots it over
	// the network, only while the operation runs.
	DeliveryNetworkBoot DeliveryMethod = "NetworkBoot"
	// DeliveryVirtualMedia has the BMC mount boot media from the site's
	// media service and boot from it once.
	DeliveryVirtualMedia DeliveryMethod = "VirtualMedia"
)

// DeliveryMethods is every method, in no preference order.
var DeliveryMethods = []DeliveryMethod{DeliveryNetworkBoot, DeliveryVirtualMedia}

// AddressMode is how the installed OS gets its addresses at first boot
// under virtual media. Network boot records none.
type AddressMode string

const (
	// AddressesDataNetwork means the network owner's DHCP on the
	// customer's network serves the Machine's addresses. The config medium
	// carries none.
	AddressesDataNetwork AddressMode = "DataNetwork"
)

// DeliveryInput is the delivery method an operation was admitted with and
// the method's own inputs. Each is copied from the site's declaration when
// the method is selected, so the worker never reads a mutable source after
// admission.
type DeliveryInput struct {
	Method DeliveryMethod `json:"method"`
	// Addresses is the site's address mode for virtual media.
	Addresses AddressMode `json:"addresses,omitempty"`
	// MediaService is the central media service for virtual media, as
	// https://IPv4:port: BMCs fetch media from it and the installed OS
	// posts its install report to it.
	MediaService string `json:"mediaService,omitempty"`
	// FetchWindow bounds how long the BMC may fetch the media, and
	// ReportWindow how long after that the installed OS has to post its
	// first-boot report. The operation's deadline is their sum.
	FetchWindow  *metav1.Duration `json:"fetchWindow,omitempty"`
	ReportWindow *metav1.Duration `json:"reportWindow,omitempty"`
	// ReportAddress is the Machine's address that IPAM bound for this
	// operation, claimed and checked as a boot address claim is. The
	// installed OS posts its first-boot report from it, and the media
	// service accepts the report from no other address. Virtual media
	// requires it.
	ReportAddress *BootNetworkInput `json:"reportAddress,omitempty"`
}

// Default virtual media phases: 15 minutes to fetch the media, then 30
// minutes for the install and the first-boot report. A site may set its
// own.
const (
	DefaultFetchWindow  = 15 * time.Minute
	DefaultReportWindow = 30 * time.Minute
)

// BootNetworkInput is the provisioning address the boot address source
// assigned to one operation. The site answers DHCP for the boot NIC with
// Address only while the operation runs. The requester claims the address
// before it creates the operation and releases the claim when the operation
// can no longer reach DHCP.
type BootNetworkInput struct {
	// AddressClaim is the operation's own address claim, by API group, kind
	// and its only name. Admission picks its check by the group and kind.
	// The claim's incarnation is pinned by that name, its labels, and its
	// creation no later than the operation's; no UID is held in spec.
	AddressClaim api.TypedReference `json:"addressClaim"`
	// Address is the bound host address, without a prefix length.
	Address string `json:"address"`
}

type ImageInput struct {
	// Name and Digest identify the image being installed. They do not name
	// the installer: an HTTPS install site boots the installer of its own
	// build, whatever the image.
	Name   string `json:"name"`
	Digest string `json:"digest"`
	// FirmwareModes are the image's firmware modes. The worker reads the
	// server's mode again before it sends anything.
	FirmwareModes []string `json:"firmwareModes,omitempty"`
	// Downloads are the artifacts the installer fetches during the
	// install, such as Talos's installer container image. Each is pinned
	// by digest; admission refuses one that is not.
	Downloads []DownloadInput `json:"downloads,omitempty"`
}

// DownloadInput is one artifact an installer downloads, by a reference
// that pins its digest, such as registry.example/installer@sha256:<hex>.
type DownloadInput struct {
	Name      string `json:"name"`
	Reference string `json:"reference"`
}

// SealedInput is an opaque reference into the sealed store and the digest of
// what it holds. Operations never carry the payload. Ref names a
// SealedPayload in the operation's namespace.
type SealedInput struct {
	Ref    string `json:"ref"`
	Digest string `json:"digest"`
}

// BootstrapSecretReference names a Secret of type
// fleet.datumapis.com/cloud-init by its local name. Digest, when set, pins
// the keyed digest an earlier installation recorded for that Secret's
// content; admission refuses any other content.
type BootstrapSecretReference struct {
	Name   string `json:"name"`
	Digest string `json:"digest,omitempty"`
}

// ResolvedBootstrap identifies the content admission read from a bootstrap
// Secret: which object, at which version, and its keyed digest under the
// coordinator's digest key DigestKey. Two digests compare only under the
// same key. It never holds the content.
type ResolvedBootstrap struct {
	SecretName            string      `json:"secretName"`
	SecretUID             string      `json:"secretUID"`
	SecretResourceVersion string      `json:"secretResourceVersion"`
	Digest                string      `json:"digest"`
	DigestKey             string      `json:"digestKey"`
	ResolvedAt            metav1.Time `json:"resolvedAt"`
}

// SealedPayload is the sealed store: one copy of a customer's bootstrap
// data for one operation, in the provider project. Only the coordinator,
// which includes the federation courier, can read it; the Fleet provider
// for Metal can only create it. Its spec never changes.
type SealedPayload struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SealedPayloadSpec `json:"spec"`
}

type SealedPayloadList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SealedPayload `json:"items"`
}

type SealedPayloadSpec struct {
	// OperationName and AllocationName are the operation the payload is
	// for, and its allocation. The sweep reads them. A copy the coordinator
	// seals from a bootstrap Secret is for a staff installation, which has
	// no allocation.
	OperationName  string `json:"operationName"`
	AllocationName string `json:"allocationName,omitempty"`
	// Digest covers Salt and Data, so a reader of the operation cannot
	// confirm a guessed value against it.
	Digest string `json:"digest"`
	Salt   []byte `json:"salt"`
	// Data is the bootstrap data, exactly as the customer stored it.
	Data []byte `json:"data"`
}

// InstallationEvidence is the result evidence of a DeviceInstallation.
type InstallationEvidence struct {
	Steps []StepEvidence `json:"steps,omitempty"`
	// InstallerVerifiedBootstrap is the salted digest of the bootstrap data
	// the installer read back from the target disk, never a hash of the data
	// alone. Success rests on the installer's check, not on the installed OS.
	InstallerVerifiedBootstrap string `json:"installerVerifiedBootstrap,omitempty"`
	// FirstBoot is the report the installed OS posted from its first boot,
	// as the boot endpoint received it and the worker checked it. A staff
	// installation succeeds only with it.
	FirstBoot                          *FirstBootEvidence          `json:"firstBoot,omitempty"`
	OverwrittenMembers                 []OverwrittenMemberEvidence `json:"overwrittenMembers,omitempty"`
	OverwriteMembersWithAbsentPartners bool                        `json:"overwriteMembersWithAbsentPartners,omitempty"`
	// Installer and Window are what a failed install's site read last of
	// the installer's status and of the boot window. The coordinator reads
	// the disk effect's proofs from them, never from the message.
	Installer *InstallerStatusEvidence `json:"installer,omitempty"`
	Window    *BootWindowEvidence      `json:"window,omitempty"`
}

type OverwrittenMemberEvidence struct {
	Device string `json:"device"`
	Type   string `json:"type"`
	UUID   string `json:"uuid"`
	Volume string `json:"volume,omitempty"`
	// PartnerAbsent marks a member overwritten although other members of its
	// volume or array were on no disk the installer could see. A site sends
	// it only to a coordinator whose snapshot accepts it.
	PartnerAbsent bool `json:"partnerAbsent,omitempty"`
}

// FirstBootEvidence is what the freshly installed OS measured about itself
// and reported at first boot.
type FirstBootEvidence struct {
	SystemUUID     string `json:"systemUUID"`
	RootDiskSerial string `json:"rootDiskSerial"`
	// ImageDigest is the image digest the installer verified and recorded
	// for the OS to report, as sha256:<hex>.
	ImageDigest string `json:"imageDigest"`
	// BootMode is UEFI or BIOS, as the running OS saw it.
	BootMode string `json:"bootMode"`
	// ReportedAt is when the boot endpoint received the report, by the
	// endpoint's clock. The coordinator checks it against its own clock, so
	// the endpoint host needs synchronized time.
	ReportedAt metav1.Time `json:"reportedAt"`
	// From is the source address the boot endpoint received the report from.
	From string `json:"from"`
}

// StepEvidence records one journaled step. It never carries a BMC response.
type StepEvidence struct {
	Name        string      `json:"name"`
	CompletedAt metav1.Time `json:"completedAt"`
}

// DeviceWipe cleans an allocation's disks during release, or a free server's
// for a DeviceWipeRequest. The release controller creates it.
type DeviceWipe struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceWipeSpec  `json:"spec"`
	Status            OperationStatus `json:"status,omitempty"`
}

type DeviceWipeSpec struct {
	OperationEnvelope `json:",inline"`
	// Step numbers the wipes of one release, from 1. The name is derived
	// from it.
	Step int32 `json:"step"`
	// Policy is the cleaning policy pinned at allocation, and Assurance what
	// it requires of every drive.
	Policy    CleaningPolicyReference `json:"policy"`
	Assurance Assurance               `json:"assurance"`
	// Drives is the plan: one step per drive, from the shared planner.
	Drives []PlannedDrive `json:"drives"`
	// BootInterface names the Device interface the wipe network-boots.
	// Admission requires it; the schema leaves it optional so wipes stored
	// before it existed stay valid.
	BootInterface string            `json:"bootInterface,omitempty"`
	BootNetwork   *BootNetworkInput `json:"bootNetwork,omitempty"`
	// Recovery names the DeviceReleaseRecovery the wipe is for. Its name is
	// then the recovery's and its step's, and admission plans it from the
	// recovery's acceptance, not from the allocation.
	Recovery *LocalReference `json:"recovery,omitempty"`
	// WipeRequest names the DeviceWipeRequest the wipe is for: a verified
	// wipe of a free server, with a serviceRequest authority. Its name is
	// then the request's and its step's, and admission plans it from the
	// request's acceptance.
	WipeRequest *LocalReference `json:"wipeRequest,omitempty"`
}

// WipeEvidence is the result evidence of a DeviceWipe.
type WipeEvidence struct {
	Steps        []StepEvidence `json:"steps,omitempty"`
	WipedDisks   []string       `json:"wipedDisks,omitempty"`
	PolicyDigest string         `json:"policyDigest,omitempty"`
	// Drives is what was done to each drive, by serial number. A site that
	// erases a physical server's drives always records it.
	Drives []DriveWipeEvidence `json:"drives,omitempty"`
	// SystemUUID is the server the cleaning environment ran on, and
	// SourceAddress the address it reported from.
	SystemUUID    string `json:"systemUUID,omitempty"`
	SourceAddress string `json:"sourceAddress,omitempty"`
	// BootEntries is what the wipe did with the firmware boot entries that
	// Fleet's installs left. It proves nothing about a drive. Nil means that
	// nobody recorded it, never that none are left.
	BootEntries *BootEntriesEvidence `json:"bootEntries,omitempty"`
	// Installer and Window are what a failed wipe's site read last of the
	// eraser's status and of the boot window, as on an install.
	Installer *InstallerStatusEvidence `json:"installer,omitempty"`
	Window    *BootWindowEvidence      `json:"window,omitempty"`
}

// BootEntriesEvidence is what a wipe did with the firmware boot entries that
// Fleet's installs left, after it erased and checked every drive.
type BootEntriesEvidence struct {
	// Outcome is Clean when the last read of the firmware found no such entry,
	// Incomplete when it still found one, or a one-time boot setting that
	// names a deleted one, and Unknown when the entries could not be read.
	Outcome string `json:"outcome"`
	// Deleted are the entries the last read shows gone, and Left the ones it
	// still shows, 16 of each at most. DeletedMore and LeftMore count the rest.
	Deleted     []BootEntryEvidence `json:"deleted,omitempty"`
	DeletedMore int32               `json:"deletedMore,omitempty"`
	Left        []BootEntryEvidence `json:"left,omitempty"`
	LeftMore    int32               `json:"leftMore,omitempty"`
	// BootNext is Cleared or Left when a one-time boot setting named a deleted
	// entry, and empty otherwise.
	BootNext string `json:"bootNext,omitempty"`
}

// BootEntryEvidence is one firmware boot entry: its number, four uppercase
// hex digits, and its label.
type BootEntryEvidence struct {
	Number string `json:"number"`
	Label  string `json:"label"`
}

// DriveWipeEvidence is one drive a wipe erased: every byte up to its capacity
// erased by Method, and read back as Verify says. For Overwrite,
// OverwrittenBytes counts the bytes written; for BlockErase, the bytes the
// drive's own sanitize covered, which is all of them once it reports done.
// Full verification reads every byte back; Canary reads back the Samples
// ranges that held random markers before a block erase.
type DriveWipeEvidence struct {
	Name          string         `json:"name"`
	SerialNumber  string         `json:"serialNumber"`
	CapacityBytes int64          `json:"capacityBytes"`
	Method        CleaningMethod `json:"method"`
	Verify        VerifyMode     `json:"verify"`
	// Samples is how many ranges a Canary verification checked. It is
	// zero for Full verification.
	Samples int32 `json:"samples,omitempty"`
	// OverwrittenBytes is how much of the drive was erased: written by an
	// overwrite, or covered by the drive's own block erase.
	OverwrittenBytes int64 `json:"overwrittenBytes"`
	// VerifiedBytes is how much was read back: every byte of the drive for
	// Full verification, and the bytes of the sampled ranges for Canary.
	// Both are zero for a drive the BMC erased: nothing reads it back.
	VerifiedBytes int64 `json:"verifiedBytes"`
	// BMCTask is the BMC's erase task for a drive behind a RAID controller,
	// the only proof of its erase. It is set only for BMCSecureErase.
	BMCTask *BMCTaskEvidence `json:"bmcTask,omitempty"`
}

// BMCTaskEvidence is one Drive.SecureErase the site sent to the BMC and the
// task the BMC ran for it, as the site last read it.
type BMCTaskEvidence struct {
	// Drive is the Redfish path of the drive the erase was sent to.
	Drive string `json:"drive"`
	// SerialNumber and CapacityBytes are what the BMC listed at Drive when
	// the site chose to erase it, which must be the planned drive's.
	SerialNumber  string `json:"serialNumber"`
	CapacityBytes int64  `json:"capacityBytes"`
	// Task is the task or task monitor URI the BMC answered with.
	Task string `json:"task"`
	// State and Status are the task's TaskState and TaskStatus, as the BMC
	// reported them from the task or its monitor.
	State  string `json:"state"`
	Status string `json:"status,omitempty"`
	// SentAt is when the site sent the erase, and CompletedAt when it read
	// the task ended, by the site's clock.
	SentAt      metav1.Time `json:"sentAt"`
	CompletedAt metav1.Time `json:"completedAt"`
}

func (in *DeviceInstallation) Envelope() *OperationEnvelope      { return &in.Spec.OperationEnvelope }
func (in *DeviceInstallation) OperationStatus() *OperationStatus { return &in.Status }
func (in *DeviceWipe) Envelope() *OperationEnvelope              { return &in.Spec.OperationEnvelope }
func (in *DeviceWipe) OperationStatus() *OperationStatus         { return &in.Status }

type DeviceCustodyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceCustody `json:"items"`
}

type DeviceInstallationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceInstallation `json:"items"`
}

type DeviceWipeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceWipe `json:"items"`
}

func addKnown(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceCustody{}, &DeviceCustodyList{}, &DeviceInstallation{}, &DeviceInstallationList{}, &DeviceWipe{}, &DeviceWipeList{}, &CleaningPolicy{}, &CleaningPolicyList{}, &SealedPayload{}, &SealedPayloadList{})
	if err := addPower(s); err != nil {
		return err
	}
	if err := addDiskWipe(s); err != nil {
		return err
	}
	if err := addBMCReset(s); err != nil {
		return err
	}
	if err := addSession(s); err != nil {
		return err
	}
	if err := addServerStatus(s); err != nil {
		return err
	}
	if err := addNotes(s); err != nil {
		return err
	}
	if err := addRecovery(s); err != nil {
		return err
	}
	if err := addWipeRequest(s); err != nil {
		return err
	}
	metav1.AddToGroupVersion(s, GroupVersion)
	return addCommissioning(s)
}

var AddToScheme = addKnown

func (in *DeviceCustody) DeepCopyObject() runtime.Object          { return deepCopy(in) }
func (in *DeviceCustodyList) DeepCopyObject() runtime.Object      { return deepCopy(in) }
func (in *DeviceInstallation) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *DeviceInstallationList) DeepCopyObject() runtime.Object { return deepCopy(in) }
func (in *DeviceWipe) DeepCopyObject() runtime.Object             { return deepCopy(in) }
func (in *DeviceWipeList) DeepCopyObject() runtime.Object         { return deepCopy(in) }
func (in *SealedPayload) DeepCopyObject() runtime.Object          { return deepCopy(in) }
func (in *SealedPayloadList) DeepCopyObject() runtime.Object      { return deepCopy(in) }

// DeepCopy returns a copy of custody.
func (in *DeviceCustody) DeepCopy() *DeviceCustody { return deepCopy(in) }

func deepCopy[T any](in *T) *T {
	out := new(T)
	b, _ := json.Marshal(in)
	_ = json.Unmarshal(b, out)
	return out
}
