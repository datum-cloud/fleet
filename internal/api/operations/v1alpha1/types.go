// Package v1alpha1 holds Device custody and the Device operation kinds in
// fleet.datumapis.com, as proposed in datum-cloud/fleet#174 at d4d17f9.
//
// DeviceCustody is a coordination record, like a Lease: its fields live in
// spec and the coordinator is their only writer. Every operation kind shares
// one envelope (OperationEnvelope) and one status (OperationStatus). The
// coordinator is the only writer of operation status. Requesters write an
// operation's spec once, at create; it is immutable afterwards.
//
// Nothing here sends anything to a BMC. These kinds live only in the provider
// project and are never served to consumer projects.
package v1alpha1

import (
	"encoding/json"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"go.datum.net/fleet/internal/api"
	"go.datum.net/fleet/internal/diskpreparation"
)

var GroupVersion = schema.GroupVersion{Group: "fleet.datumapis.com", Version: "v1alpha1"}

// CustodyFinalizer keeps custody until its holder is Retired.
const CustodyFinalizer = "fleet.datumapis.com/custody"

// DeviceCustody names who holds one Device, the one operation running on it,
// and its fence. It has the same name and namespace as its Device.
type DeviceCustody struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceCustodySpec `json:"spec"`
}

type CustodyState string

const (
	CustodyVerified   CustodyState = "Verified"
	CustodyUnverified CustodyState = "Unverified"
)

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
	State     CustodyState    `json:"state"`
	Holder    Holder          `json:"holder"`
	// Fence rises when an operation is admitted and when custody is rebuilt.
	Fence           int64            `json:"fence"`
	ActiveOperation *ActiveOperation `json:"activeOperation,omitempty"`
	LastResult      *OperationResult `json:"lastResult,omitempty"`
	RecoveryHold    *RecoveryHold    `json:"recoveryHold,omitempty"`
	// Conflicts says why Unverified custody cannot be verified yet.
	Conflicts []string `json:"conflicts,omitempty"`
	// RejectedResults counts site results refused for a stale fence.
	RejectedResults *RejectedResults `json:"rejectedResults,omitempty"`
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

// LabelInstallationUID records the Installation a DeviceInstallation
// fulfills. The operation's name hashes it, and admission checks the name.
const LabelInstallationUID = "fleet.datumapis.com/installation-uid"

type LocalReference struct {
	Name string `json:"name"`
}

// Holder is who holds the Device. AllocationRef is set only for Allocation
// and Release, and OpenGates and DisposedDrives only for Release.
type Holder struct {
	Type          HolderType      `json:"type"`
	AllocationRef *LocalReference `json:"allocationRef,omitempty"`
	OpenGates     []ReleaseGate   `json:"openGates,omitempty"`
	// DisposedDrives are pinned drives staff recorded as destroyed or
	// removed with DisposeDrive. The release's wipes omit them. The record
	// ends when the holder leaves Release.
	DisposedDrives []DisposedDrive `json:"disposedDrives,omitempty"`
}

// HeldDrive is one drive a held wipe could not clean, as its plan named it.
type HeldDrive struct {
	Name         string     `json:"name"`
	SerialNumber string     `json:"serialNumber"`
	State        DriveState `json:"state"`
}

// DisposedDrive is one drive a DisposeDrive recovery settled.
type DisposedDrive struct {
	Name         string             `json:"name"`
	SerialNumber string             `json:"serialNumber"`
	Method       DiskDisposalMethod `json:"method"`
	Reference    string             `json:"reference"`
	// Recovery names the DeviceRecovery that recorded the disposal, for
	// audit. It is not a join key; recoveries get generated names.
	Recovery string `json:"recovery"`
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
	// Settles names the recovery hold this operation was admitted to settle.
	Settles *HeldOperationReference `json:"settles,omitempty"`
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
	// types discovery offered. The worker and recovery see what admission
	// saw.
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
}

// RecoveryHold is an operation whose outcome is unknown. Only the settling
// operations its kind allows are admitted while it exists.
type RecoveryHold struct {
	OperationReference `json:",inline"`
	Fence              int64 `json:"fence"`
	// Since is when the held operation ended with an unknown outcome.
	Since  metav1.Time `json:"since"`
	Reason string      `json:"reason"`
	// Deadline is the held operation's deadline, when it was known.
	Deadline *metav1.Time `json:"deadline,omitempty"`
	// Snapshot is the Device snapshot the held operation was admitted with.
	Snapshot *DeviceSnapshot `json:"snapshot,omitempty"`
	// Drives are the drives a wipe held at admission could not clean. Only
	// these can be settled with DisposeDrive, so a same-name wipe created
	// later never authorizes a disposal.
	Drives []HeldDrive `json:"drives,omitempty"`
	// RetryAuthorizedBy names the DeviceRecovery with Retry, and the fence it
	// was admitted at, that lets the held operation's requester create one
	// settling operation.
	RetryAuthorizedBy *HeldOperationReference `json:"retryAuthorizedBy,omitempty"`
	// Retries counts the DeviceRecovery Retry decisions for the held
	// operation. An operation created after a Retry is named RetryName (the
	// held operation's name when empty) plus "-retry-" and this count.
	Retries int32 `json:"retries,omitempty"`
	// RetryName is the name retries are named from. It is set when a retried
	// operation itself ends unknown, so its retries keep the original
	// operation's name and count on.
	RetryName string `json:"retryName,omitempty"`
	// Waiting, when set, says why no operation can settle the hold yet, so
	// staff see it: the held installation's delivery method is one no site
	// serving the Device offers any more. The coordinator sets and clears it.
	Waiting *HoldWaiting `json:"waiting,omitempty"`
}

// HoldWaiting is why a recovery hold cannot be settled yet.
type HoldWaiting struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// RejectedResults records site results the coordinator refused because their
// fence did not match the active operation. Monitoring reads it.
type RejectedResults struct {
	Count int64          `json:"count"`
	Last  RejectedResult `json:"last"`
}

type RejectedResult struct {
	Kind       string      `json:"kind"`
	Name       string      `json:"name"`
	Fence      int64       `json:"fence"`
	Site       string      `json:"site"`
	RejectedAt metav1.Time `json:"rejectedAt"`
}

// Phase is an operation phase.
type Phase string

const (
	PhasePending        Phase = "Pending"
	PhaseAdmitted       Phase = "Admitted"
	PhaseDispatched     Phase = "Dispatched"
	PhaseVerifying      Phase = "Verifying"
	PhaseSucceeded      Phase = "Succeeded"
	PhaseFailed         Phase = "Failed"
	PhaseCancelled      Phase = "Cancelled"
	PhaseOutcomeUnknown Phase = "OutcomeUnknown"
)

// Ended reports whether an operation in this phase has finished.
// OutcomeUnknown ends the operation; its hold lives on in custody.
func (p Phase) Ended() bool {
	return p == PhaseSucceeded || p == PhaseFailed || p == PhaseCancelled || p == PhaseOutcomeUnknown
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
	// Evidence is the kind's typed result evidence, as recorded in custody.
	Evidence *runtime.RawExtension `json:"evidence,omitempty"`
}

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
	OperationEnvelope `json:",inline"`
	// The Installation this fulfills is in the name, which hashes the
	// Installation's UID, so a retried create collides and a same-name
	// Installation gets a new operation.
	Image         ImageInput   `json:"image"`
	Bootstrap     *SealedInput `json:"bootstrap,omitempty"`
	BootInterface string       `json:"bootInterface"`
	TargetDisks   []string     `json:"targetDisks"`
	// BootNetwork is the provisioning address for the network boot. It is
	// required at a site whose DHCP is synchronized and refused elsewhere.
	// A virtual media installation never carries one.
	BootNetwork    *BootNetworkInput           `json:"bootNetwork,omitempty"`
	RuntimeNetwork *RuntimeNetworkInput        `json:"runtimeNetwork,omitempty"`
	RuntimeV2      *RuntimeInstallationV2Input `json:"runtimeV2,omitempty"`
	// Delivery is how the image reaches the server. The requester selects
	// it when it creates the operation, and it never changes. Admission
	// requires it; the schema leaves it optional so installations stored
	// before it existed stay valid.
	Delivery DeliveryInput `json:"delivery"`
}

type RuntimeInstallationV2Input struct {
	DiskPreparation *diskpreparation.Plan `json:"diskPreparation,omitempty"`
	ConfigDigest    string                `json:"configDigest"`
	Config          string                `json:"config"`
	NetworkInput    string                `json:"networkInput"`
	ProofAddress    string                `json:"proofAddress"`
}

type RuntimeNetworkInput struct {
	InstallationIncarnation string                `json:"installationIncarnation"`
	Disk                    string                `json:"disk"`
	Firmware                string                `json:"firmware"`
	Scope                   string                `json:"scope"`
	SubnetID                uint32                `json:"subnetID"`
	Interface               string                `json:"interface"`
	Claim                   RuntimeClaimReference `json:"claim"`
	Address                 string                `json:"address"`
	ConfigDigest            string                `json:"configDigest"`
}

type RuntimeClaimReference struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

const RetainNetworkClaimsAnnotation = "fleet.datumapis.com/retain-network-claims"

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
	// for, and its allocation. The sweep reads them.
	OperationName  string `json:"operationName"`
	AllocationName string `json:"allocationName"`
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
}

// StepEvidence records one journaled step. It never carries a BMC response.
type StepEvidence struct {
	Name        string      `json:"name"`
	CompletedAt metav1.Time `json:"completedAt"`
}

// DeviceWipe cleans an allocation's disks during release. The release
// controller creates it.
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
}

// WipeEvidence is the result evidence of a DeviceWipe.
type WipeEvidence struct {
	Steps        []StepEvidence `json:"steps,omitempty"`
	WipedDisks   []string       `json:"wipedDisks,omitempty"`
	PolicyDigest string         `json:"policyDigest,omitempty"`
}

// DeviceRecovery is a staff decision about a recovery hold or about
// Unverified custody. It sends nothing to the server.
type DeviceRecovery struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceRecoverySpec `json:"spec"`
	Status            OperationStatus    `json:"status,omitempty"`
}

type RecoveryDecision string

const (
	DecisionSettle  RecoveryDecision = "Settle"
	DecisionRetry   RecoveryDecision = "Retry"
	DecisionRetire  RecoveryDecision = "Retire"
	DecisionResolve RecoveryDecision = "Resolve"
	// DecisionDisposeDrive records that a drive a held wipe could not clean
	// was destroyed or removed, and clears that hold.
	DecisionDisposeDrive RecoveryDecision = "DisposeDrive"
)

type DeviceRecoverySpec struct {
	OperationEnvelope `json:",inline"`
	Decision          RecoveryDecision `json:"decision"`
	// Hold names the held operation the decision is about. Required for
	// Settle, Retry and Retire under a hold.
	Hold *HeldOperationReference `json:"hold,omitempty"`
	// Evidence is what staff observed. The held kind validates it for Settle.
	Evidence RecoveryEvidence `json:"evidence"`
	// DiskDisposal is required to Retire from Release.
	DiskDisposal *DiskDisposal `json:"diskDisposal,omitempty"`
	// Resolve names the holder of Unverified custody.
	Resolve *ResolveInput `json:"resolve,omitempty"`
	// Drive names the drive a DisposeDrive disposed of and how. Required for
	// DisposeDrive only.
	Drive *DriveDisposal `json:"drive,omitempty"`
}

// DriveDisposal is how one drive a held wipe could not clean was disposed of.
type DriveDisposal struct {
	Name      string             `json:"name"`
	Method    DiskDisposalMethod `json:"method"`
	Reference string             `json:"reference"`
}

func (spec DeviceRecoverySpec) ResolvesToNone() bool {
	return spec.Decision == DecisionResolve && spec.Resolve != nil && spec.Resolve.Holder == HolderNone && spec.Resolve.AllocationRef == nil && spec.Hold == nil && spec.Drive == nil && spec.DiskDisposal == nil
}

// HeldOperationReference names an operation and the fence it was admitted
// at.
type HeldOperationReference struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Fence int64  `json:"fence"`
}

// RecoveryEvidence is bounded, typed staff evidence. Data holds the held
// kind's own evidence fields; the kind validates them.
type RecoveryEvidence struct {
	ObservedAt metav1.Time       `json:"observedAt"`
	Summary    string            `json:"summary"`
	Data       map[string]string `json:"data,omitempty"`
}

type DiskDisposalMethod string

const (
	DisposalDestroyed DiskDisposalMethod = "Destroyed"
	DisposalRemoved   DiskDisposalMethod = "Removed"
)

type DiskDisposal struct {
	Method    DiskDisposalMethod `json:"method"`
	Reference string             `json:"reference"`
}

type ResolveInput struct {
	Holder        HolderType      `json:"holder"`
	AllocationRef *LocalReference `json:"allocationRef,omitempty"`
}

// RecoveryResultEvidence is the result evidence of a DeviceRecovery: the
// decision applied and the site fence that confirmed the held worker stopped.
type RecoveryResultEvidence struct {
	Decision       RecoveryDecision `json:"decision"`
	ConfirmedFence int64            `json:"confirmedFence"`
}

func (in *DeviceInstallation) Envelope() *OperationEnvelope      { return &in.Spec.OperationEnvelope }
func (in *DeviceInstallation) OperationStatus() *OperationStatus { return &in.Status }
func (in *DeviceWipe) Envelope() *OperationEnvelope              { return &in.Spec.OperationEnvelope }
func (in *DeviceWipe) OperationStatus() *OperationStatus         { return &in.Status }
func (in *DeviceRecovery) Envelope() *OperationEnvelope          { return &in.Spec.OperationEnvelope }
func (in *DeviceRecovery) OperationStatus() *OperationStatus     { return &in.Status }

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

type DeviceRecoveryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceRecovery `json:"items"`
}

func addKnown(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceCustody{}, &DeviceCustodyList{}, &DeviceInstallation{}, &DeviceInstallationList{}, &DeviceWipe{}, &DeviceWipeList{}, &DeviceRecovery{}, &DeviceRecoveryList{}, &CleaningPolicy{}, &CleaningPolicyList{}, &SealedPayload{}, &SealedPayloadList{})
	if err := addPower(s); err != nil {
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
func (in *DeviceRecovery) DeepCopyObject() runtime.Object         { return deepCopy(in) }
func (in *DeviceRecoveryList) DeepCopyObject() runtime.Object     { return deepCopy(in) }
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
