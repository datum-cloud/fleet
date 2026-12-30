package v1alpha1

import (
	api "go.datum.net/fleet/internal/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ServerStatus is the read-only summary of one physical server: its
// lifecycle stage, its health with reasons, the next step, who holds it and
// who it is reserved for. Fleet's server status projector is its only writer
// (internal/serverstatus). It joins the Device, its MachineCapacity, its
// DeviceCustody and the MachineAllocation that names it, so staff, the CLI
// and agents read one verdict instead of deriving it from eight kinds.
//
// A ServerStatus is named after its Device, in the Device's namespace. A
// MachineCapacity whose Device does not exist gets one under the Device name
// it references. Nothing reads a ServerStatus to make a decision: the
// allocator and the coordinator keep reading live inputs.
type ServerStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Status            ServerStatusStatus `json:"status,omitempty"`
}

// ServerStage is one of the nine lifecycle stages, in order. A server is in
// exactly one.
type ServerStage string

const (
	// StagePlanned: no hardware identity is recorded for the server yet.
	StagePlanned ServerStage = "Planned"
	// StageReceived: a Device with a serial number or system UUID exists.
	StageReceived ServerStage = "Received"
	// StageRacked: the Device's reported placement names a rack.
	StageRacked ServerStage = "Racked"
	// StageReachable: BMC discovery matched the hardware, is current, and
	// the BMC key is approved.
	StageReachable ServerStage = "Reachable"
	// StageQualified: commissioning passed under the current approved plan.
	StageQualified ServerStage = "Qualified"
	// StageOffered: for sale, in a Location, and allocatable now.
	StageOffered ServerStage = "Offered"
	// StageInUse: an allocation names the server.
	StageInUse ServerStage = "InUse"
	// StageReleasing: the server is being taken back and wiped.
	StageReleasing ServerStage = "Releasing"
	// StageRetired: the Device is being decommissioned or is retired.
	StageRetired ServerStage = "Retired"
)

// ServerStages lists the stages in lifecycle order.
var ServerStages = []ServerStage{StagePlanned, StageReceived, StageRacked, StageReachable, StageQualified, StageOffered, StageInUse, StageReleasing, StageRetired}

// ServerHealth is OK, NeedsAction or Unknown. Unknown is never OK: the
// projector could not show the server's state.
type ServerHealth string

const (
	HealthOK          ServerHealth = "OK"
	HealthNeedsAction ServerHealth = "NeedsAction"
	HealthUnknown     ServerHealth = "Unknown"
)

// ServerHolderType says who holds the server now.
type ServerHolderType string

const (
	HeldByNoOne    ServerHolderType = "None"
	HeldByCustomer ServerHolderType = "Customer"
	HeldByRelease  ServerHolderType = "Release"
	HeldByService  ServerHolderType = "Service"
	HeldByRetired  ServerHolderType = "Retired"
)

type ServerStatusStatus struct {
	// DisplayName is the Device's display name, else its name.
	DisplayName string `json:"displayName,omitempty"`
	// DeviceRef names the Device and the incarnation summarised. It is
	// absent when a MachineCapacity names a Device that does not exist.
	DeviceRef *ServerDeviceReference `json:"deviceRef,omitempty"`
	// MachineCapacityRef names the sale record, when one exists.
	MachineCapacityRef *LocalReference `json:"machineCapacityRef,omitempty"`
	// Stage is the lifecycle stage.
	Stage ServerStage `json:"stage"`
	// StageSince is when the projector first saw the server in Stage.
	StageSince *metav1.Time `json:"stageSince,omitempty"`
	// Health is OK, NeedsAction or Unknown.
	Health ServerHealth `json:"health"`
	// Reasons explain Health, most important first. The first one's
	// Reason is a stable code that policies and filters can match.
	Reasons []ServerHealthReason `json:"reasons,omitempty"`
	// Summary is one plain sentence: why the server is in its stage and
	// health.
	Summary string `json:"summary,omitempty"`
	// Next is what staff do next, in the words the Server page shows.
	Next string `json:"next,omitempty"`
	// ForSale reports whether the sale record's allocation policy is
	// Enabled.
	ForSale bool `json:"forSale,omitempty"`
	// HeldBy is who holds the server now.
	HeldBy ServerHolder `json:"heldBy"`
	// ReservedFor is the consumer the server is set aside for, and
	// ReservationSource the record that says so.
	ReservedFor       *api.TypedReference `json:"reservedFor,omitempty"`
	ReservationSource string              `json:"reservationSource,omitempty"`
	// Operation is the operation custody records as running.
	Operation *ServerOperation `json:"operation,omitempty"`
	// OperatingSystem is what is on the server's boot disk, copied from
	// custody. It reads Unknown with NotRecorded when custody records
	// nothing. While Operation names an install or a wipe, the disk may be
	// changing.
	OperatingSystem *DiskOperatingSystem `json:"operatingSystem,omitempty"`
	// Placement is where the Device reports it is mounted.
	Placement *ServerPlacement `json:"placement,omitempty"`
	Model     string           `json:"model,omitempty"`
	Serial    string           `json:"serial,omitempty"`
	// Location and Pool are the sale record's Location and pool label.
	Location string `json:"location,omitempty"`
	Pool     string `json:"pool,omitempty"`
	// BurnInImageDigest is the digest a commissioning plan pins to run the
	// burn-in image that the server's site serves, as the site reports it.
	// It is empty when the site serves none or does not say.
	BurnInImageDigest string `json:"burnInImageDigest,omitempty"`
	// ComputedAt is when the projector derived this summary. A reader
	// should treat a summary much older than the projector's pass interval
	// as Unknown.
	ComputedAt metav1.Time `json:"computedAt"`
}

// ServerDeviceReference names a Device incarnation.
type ServerDeviceReference struct {
	Name string `json:"name"`
	UID  string `json:"uid,omitempty"`
}

// ServerHealthReason is one reason for the server's health.
type ServerHealthReason struct {
	// Reason is a stable CamelCase code, such as CommissioningFailed.
	Reason string `json:"reason"`
	// Message is one plain sentence.
	Message string `json:"message,omitempty"`
}

// ServerHolder is who holds the server.
type ServerHolder struct {
	Type ServerHolderType `json:"type"`
	// Summary is the holder in a few words: the customer project, or the
	// holder type.
	Summary string `json:"summary,omitempty"`
	// ConsumerRef and Project name the customer of an allocation; Project
	// is set when the consumer is a Milo Project. On a Release holder they
	// name the customer the server comes from, which no longer holds it.
	ConsumerRef *api.TypedReference `json:"consumerRef,omitempty"`
	Project     string              `json:"project,omitempty"`
	// Machine names the customer's Machine and AllocationPhase the phase of
	// the allocation that binds it.
	Machine         *NamespacedName `json:"machine,omitempty"`
	AllocationPhase string          `json:"allocationPhase,omitempty"`
}

// NamespacedName names an object in a namespace.
type NamespacedName struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ServerOperation is a running operation.
type ServerOperation struct {
	Kind       string       `json:"kind"`
	Name       string       `json:"name"`
	Phase      Phase        `json:"phase,omitempty"`
	AdmittedAt *metav1.Time `json:"admittedAt,omitempty"`
	Deadline   *metav1.Time `json:"deadline,omitempty"`
}

// ServerPlacement is the Device's reported placement.
type ServerPlacement struct {
	Facility string   `json:"facility,omitempty"`
	Rack     string   `json:"rack,omitempty"`
	Position *float64 `json:"position,omitempty"`
}

type ServerStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ServerStatus `json:"items"`
}

func (in *ServerStatus) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *ServerStatusList) DeepCopyObject() runtime.Object { return deepCopy(in) }

// DeepCopy returns a copy of the summary.
func (in *ServerStatus) DeepCopy() *ServerStatus { return deepCopy(in) }

func addServerStatus(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &ServerStatus{}, &ServerStatusList{})
	return nil
}
