package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"go.datum.net/fleet/internal/api"
)

// DeviceReleaseRecovery is a staff request to take back a server whose
// release stopped, or that nothing releases. It is a request, like an
// AssetNote is a record: custody never admits it as an operation. The
// release controller consumes it, decides from live reads whether the
// server is stranded, records what it accepted before it changes anything,
// moves custody to a release that the recovery holds, wipes the server with
// its own DeviceWipes, and lets the server's release finish.
//
// The spec names no object UID. ExpectedHolder, ExpectedFence and
// AllocationRef pin the custody the staff member read: the fence only rises,
// so a server that changed hands since is refused. The device-uid label pins
// the Device incarnation, and the allocation-uid label, when set, the
// allocation's.
type DeviceReleaseRecovery struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceReleaseRecoverySpec   `json:"spec"`
	Status            DeviceReleaseRecoveryStatus `json:"status,omitempty"`
}

type DeviceReleaseRecoverySpec struct {
	// The envelope's authority is always a serviceRequest, with its reason.
	OperationEnvelope  `json:",inline"`
	ExpectedSystemUUID string `json:"expectedSystemUUID"`
	// AllocationRef is the allocation custody names as holder or, when
	// custody lost it, the Active allocation that still names the server.
	AllocationRef  LocalReference `json:"allocationRef"`
	ExpectedHolder HolderType     `json:"expectedHolder"`
	ExpectedFence  int64          `json:"expectedFence"`
}

// RecoveryFinalizer keeps a recovery until its wipes' boot claims are
// released. The release controller adds it when it accepts the recovery.
const RecoveryFinalizer = "fleet.datumapis.com/recovery"

// RecoveryPhase is where a recovery is.
type RecoveryPhase string

const (
	// RecoveryPending: the release controller has not decided yet.
	RecoveryPending RecoveryPhase = "Pending"
	// RecoveryAccepted: the acceptance is recorded and custody is not
	// changed yet.
	RecoveryAccepted RecoveryPhase = "Accepted"
	// RecoveryWiping: the recovery holds the server and wipes it.
	RecoveryWiping RecoveryPhase = "Wiping"
	// RecoveryReleasing: a wipe proved the server clean, and the release
	// finishes.
	RecoveryReleasing RecoveryPhase = "Releasing"
	RecoverySucceeded RecoveryPhase = "Succeeded"
	RecoveryFailed    RecoveryPhase = "Failed"
	RecoveryCancelled RecoveryPhase = "Cancelled"
)

// Ended reports whether a recovery in this phase has finished.
func (p RecoveryPhase) Ended() bool {
	return p == RecoverySucceeded || p == RecoveryFailed || p == RecoveryCancelled
}

// RecoveryState is why a server is stranded, as the recovery found it.
type RecoveryState string

const (
	// RecoveryWipeFailed and RecoveryWipeUnproven: the release stopped at
	// its Cleaning gate.
	RecoveryWipeFailed   RecoveryState = "WipeFailed"
	RecoveryWipeUnproven RecoveryState = "WipeUnproven"
	// RecoveryCustodyLost: custody no longer names the Active allocation
	// that holds the server, and its release was asked for or its project
	// departed.
	RecoveryCustodyLost RecoveryState = "CustodyLost"
	// RecoveryHolderEnded: custody holds the server for an allocation that
	// is Released, deleted or names another Device.
	RecoveryHolderEnded RecoveryState = "HolderEnded"
	// RecoveryNotACustomer: the allocation's project is gone or is no longer
	// a customer, so nothing releases the server.
	RecoveryNotACustomer RecoveryState = "NotACustomer"
	// RecoveryTakeover: an earlier recovery holds the server and failed.
	RecoveryTakeover RecoveryState = "RecoveryFailed"
)

// MaxRecoveryWipes bounds the wipes one recovery records.
const MaxRecoveryWipes = 16

type DeviceReleaseRecoveryStatus struct {
	Phase   RecoveryPhase `json:"phase,omitempty"`
	Reason  string        `json:"reason,omitempty"`
	Message string        `json:"message,omitempty"`
	// Acceptance is what the release controller accepted, written before
	// any effect.
	Acceptance *RecoveryAcceptance `json:"acceptance,omitempty"`
	// Wipes are the recovery's own DeviceWipes, recorded before each is
	// created.
	Wipes []RecoveryWipe `json:"wipes,omitempty"`
	// BootClaims are the boot claims made for the recovery's wipes, kept
	// until each release is verified.
	BootClaims []BootClaimRecord  `json:"bootClaims,omitempty"`
	FinishedAt *metav1.Time       `json:"finishedAt,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// RecoveryAcceptance is the record of what a recovery accepted: the spec it
// read, custody as it found it, the state it decided on, and the cleaning
// inputs its wipes are planned from.
type RecoveryAcceptance struct {
	At          metav1.Time `json:"at"`
	InputDigest string      `json:"inputDigest"`
	Fence       int64       `json:"fence"`
	Holder      HolderType  `json:"holder"`
	// States says why the server is stranded. Each is a RecoveryState.
	States []RecoveryState `json:"states"`
	// AllocationPhase is the allocation's phase, or empty when it is
	// deleted.
	AllocationPhase string `json:"allocationPhase,omitempty"`
	// Departed is set when the allocation's project was gone or no longer a
	// customer.
	Departed bool        `json:"departed,omitempty"`
	Pin      RecoveryPin `json:"pin"`
}

// RecoveryPin is what the recovery's wipes are planned and admitted from.
type RecoveryPin struct {
	CleaningPolicy PinnedCleaningPolicy `json:"cleaningPolicy"`
	Drives         []ManifestDrive      `json:"drives"`
	BootInterface  string               `json:"bootInterface"`
	// Physical means a wipe proves the server clean only with physical
	// evidence for each drive.
	Physical bool `json:"physical,omitempty"`
}

// RecoveryWipe is one wipe of a recovery, by name and step, with how it
// ended.
type RecoveryWipe struct {
	Name   string `json:"name"`
	Step   int32  `json:"step"`
	Phase  Phase  `json:"phase,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// BootClaimRecord is one boot claim a requester made for an operation, kept
// until its release is verified.
type BootClaimRecord struct {
	OperationKind string             `json:"operationKind"`
	Operation     string             `json:"operation"`
	Claim         api.TypedReference `json:"claim"`
}

type DeviceReleaseRecoveryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceReleaseRecovery `json:"items"`
}

func (in *DeviceReleaseRecovery) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *DeviceReleaseRecoveryList) DeepCopyObject() runtime.Object { return deepCopy(in) }

// DeepCopy returns a copy of the recovery.
func (in *DeviceReleaseRecovery) DeepCopy() *DeviceReleaseRecovery { return deepCopy(in) }

func addRecovery(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceReleaseRecovery{}, &DeviceReleaseRecoveryList{})
	return nil
}
