package v1alpha1

import (
	"encoding/json"
	"time"

	"go.datum.net/fleet/internal/api"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var GroupVersion = schema.GroupVersion{Group: "metal.datumapis.com", Version: "v1alpha1"}

type ConditionedStatus struct {
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// MachineClassSpec is a consumer project's view of one provider offering.
// The provider's publisher writes it; it holds no product definition of its
// own, only the offering it refers to.
type MachineClassSpec struct {
	Source ClassSource `json:"source"`
}

// ClassSource names the offering a MachineClass publishes: the provider
// project that publishes it, as a typed reference, and the MachineOffering
// in that project.
type ClassSource struct {
	PublisherRef       TypedReference `json:"publisherRef"`
	MachineOfferingRef LocalReference `json:"machineOfferingRef"`
}

// AccessPolicy is the management access an offering includes.
type AccessPolicy struct {
	ConsoleModes []string `json:"consoleModes,omitempty"`
	PowerControl bool     `json:"powerControl,omitempty"`
	// ManagementSessionProfiles are the BMC session profiles a customer may
	// open on an allocated Machine. Power and Boot need PowerControl.
	ManagementSessionProfiles []ops.ManagementProfile `json:"managementSessionProfiles,omitempty"`
}

// SourceReference names the provider object a published consumer object
// copies: the provider that publishes it, as a typed reference, and the
// source's name.
type SourceReference struct {
	PublisherRef TypedReference `json:"publisherRef"`
	Name         string         `json:"name"`
}

// ProfilePolicy is which profiles an offering supports. On a MachineClass's
// status it is what this consumer may acquire.
type ProfilePolicy struct {
	AllowedProfiles []LocalReference    `json:"allowedProfiles,omitempty"`
	CustomProfiles  CustomProfilePolicy `json:"customProfiles,omitempty"`
}
type CustomProfilePolicy struct {
	Enabled bool `json:"enabled,omitempty"`
}
type LocalReference struct {
	Name string `json:"name"`
}

type TypedLocalReference struct {
	APIGroup string `json:"apiGroup"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}
type TypedNamespacedReference struct {
	APIGroup  string `json:"apiGroup"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// MachineClassStatus is the publisher's permitted summary for this consumer.
type MachineClassStatus struct {
	EvaluatedRevision string             `json:"evaluatedRevision,omitempty"`
	ResolvedClass     *ResolvedClass     `json:"resolvedClass,omitempty"`
	Conditions        []metav1.Condition `json:"conditions,omitempty"`
}

// ResolvedClass is what the consumer may acquire through the class: the
// local names of the profiles its assignments grant, whether it may use
// custom profiles, the offering's management access, and the Locations it
// has servers in for this consumer.
type ResolvedClass struct {
	ProfilePolicy ProfilePolicy `json:"profilePolicy,omitempty"`
	Access        AccessPolicy  `json:"access,omitempty"`
	// Locations names, sorted, each Location where the offering has a
	// server this consumer could be allocated: one on sale and shared, or
	// one reserved for this consumer whose reservation counts. It lists no
	// counts and says nothing about whether a server is free now.
	Locations []LocalReference `json:"locations,omitempty"`
}
type MachineClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineClassSpec   `json:"spec,omitempty"`
	Status            MachineClassStatus `json:"status,omitempty"`
}
type MachineClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineClass `json:"items"`
}

type Constraint struct {
	Min   *int64 `json:"min,omitempty"`
	Max   *int64 `json:"max,omitempty"`
	Exact *int64 `json:"exact,omitempty"`
}
type QuantityConstraint struct {
	Min   string `json:"min,omitempty"`
	Max   string `json:"max,omitempty"`
	Exact string `json:"exact,omitempty"`
}

// CPURequirement requests an exact CPU shape. Cores counts physical cores
// across all sockets; ranges and minimums are intentionally not expressible.
type CPURequirement struct {
	Architecture string `json:"architecture"`
	Cores        int64  `json:"cores"`
}

// MemoryRequirement requests an exact installed RAM capacity as a positive
// integer byte quantity such as "32Gi". Ranges are intentionally not
// expressible.
type MemoryRequirement struct {
	Capacity string `json:"capacity"`
}
type MachineProfileSpec struct {
	CPU        CPURequirement         `json:"cpu"`
	Memory     MemoryRequirement      `json:"memory"`
	GPUs       *GPURequirement        `json:"gpus,omitempty"`
	Disks      []DiskRequirement      `json:"disks,omitempty"`
	Interfaces []InterfaceRequirement `json:"interfaces,omitempty"`
}
type GPURequirement struct {
	Count           Constraint         `json:"count"`
	Vendor          string             `json:"vendor,omitempty"`
	Models          []string           `json:"models,omitempty"`
	MemoryPerDevice QuantityConstraint `json:"memoryPerDevice,omitempty"`
}
type DiskRequirement struct {
	Name      string             `json:"name"`
	Count     Constraint         `json:"count"`
	Capacity  QuantityConstraint `json:"capacity"`
	Media     string             `json:"media,omitempty"`
	Interface string             `json:"interface,omitempty"`
}
type InterfaceRequirement struct {
	Name  string             `json:"name"`
	Type  string             `json:"type,omitempty"`
	Speed QuantityConstraint `json:"speed,omitempty"`
}
type MachineProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineProfileSpec `json:"spec"`
	Status            ConditionedStatus  `json:"status,omitempty"`
}
type MachineProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineProfile `json:"items"`
}

type Hardware struct {
	CPU HardwareCPU `json:"cpu,omitempty"`
	// Firmware is the server's boot firmware. An image installs only on a
	// server whose firmware mode it lists; an unknown mode installs none.
	Firmware   *HardwareFirmware   `json:"firmware,omitempty"`
	Memory     HardwareMemory      `json:"memory,omitempty"`
	GPUs       []HardwareGPU       `json:"gpus,omitempty"`
	Disks      []HardwareDisk      `json:"disks,omitempty"`
	Interfaces []HardwareInterface `json:"interfaces,omitempty"`
}
type HardwareCPU struct {
	Architecture string `json:"architecture,omitempty"`
	Model        string `json:"model,omitempty"`
	Sockets      int64  `json:"sockets,omitempty"`
	Cores        int64  `json:"cores,omitempty"`
	Threads      int64  `json:"threads,omitempty"`
}

// Firmware boot modes.
const (
	FirmwareUEFI = "UEFI"
	FirmwareBIOS = "BIOS"
)

type HardwareFirmware struct {
	BootMode string `json:"bootMode,omitempty"`
}
type HardwareMemory struct {
	Capacity string `json:"capacity,omitempty"`
}
type HardwareGPU struct {
	Name   string `json:"name"`
	Vendor string `json:"vendor,omitempty"`
	Model  string `json:"model,omitempty"`
	Memory string `json:"memory,omitempty"`
}
type HardwareDisk struct {
	Name      string `json:"name"`
	Capacity  string `json:"capacity,omitempty"`
	Media     string `json:"media,omitempty"`
	Interface string `json:"interface,omitempty"`
}
type HardwareInterface struct {
	Name  string `json:"name"`
	Type  string `json:"type,omitempty"`
	Speed string `json:"speed,omitempty"`
}
type MachineCapacitySpec struct {
	HTTPSInstall *HTTPSInstallTarget `json:"httpsInstall,omitempty"`
	// DeviceClaimRef names the DeviceClaim, the planned rack slot, the
	// capacity belongs to. It is required and immutable, and the capacity
	// name is derived from it, so a slot has at most one capacity.
	DeviceClaimRef LocalReference `json:"deviceClaimRef"`
	// DeviceRef names the Device attached to the slot. Unset means the
	// capacity is planned: it is not a real machine, is never available
	// supply and can never be Enabled. It is set once and then can be neither
	// changed nor cleared. Read it through HasDevice and DeviceName.
	DeviceRef *LocalReference `json:"deviceRef,omitempty"`
	// ExpectedMachineProfileRef is the MachineProfile staff expect the
	// slot's machine to satisfy. It is a declaration, not evidence, and is
	// required while no Device is attached.
	ExpectedMachineProfileRef *LocalReference `json:"expectedMachineProfileRef,omitempty"`
	// ExpectedDelivery is the date, YYYY-MM-DD, staff expect the machine to
	// arrive. It is staff information only and is never shown to a consumer.
	ExpectedDelivery  string         `json:"expectedDelivery,omitempty"`
	AllocationPolicy  string         `json:"allocationPolicy"`
	CleaningPolicyRef LocalReference `json:"cleaningPolicyRef"`
	// ReclaimPolicy is the asset's disposal policy, separate from consumer
	// release. Retain is the only value.
	ReclaimPolicy string `json:"reclaimPolicy"`
	// LocationRef names the Location the server is in, by the same name a
	// Machine puts in its spec.locationRef. The provider sets it. A new
	// allocation selects only capacity in the Machine's Location, so
	// capacity without one is never allocated. Changing it later does not
	// move a server an allocation already holds.
	LocationRef *LocalReference `json:"locationRef,omitempty"`
	// ReservedFor dedicates the server to one consumer. Only that
	// consumer's Machines are allocated it. The provider sets and clears
	// it. A server an allocation already holds stays with it unless
	// ReservationReleasePolicy is Reclaim.
	ReservedFor *TypedReference `json:"reservedFor,omitempty"`
	// ReservationReleasePolicy says what happens to a Machine bound through
	// a reserved-only offering when ReservedFor stops naming its consumer,
	// because the reservation was cleared or moved: Retain keeps the
	// Machine on its server, Reclaim releases the server. It sits beside
	// ReservedFor, not inside it, so it is still read once the reservation
	// is cleared. Empty means Retain.
	ReservationReleasePolicy string `json:"reservationReleasePolicy,omitempty"`
	// Adoption marks reserved capacity whose server already runs the
	// consumer's workload, installed by another tool. A Machine of a
	// reserved-only offering of the project in ReservedFor binds it without
	// commissioning and without any hardware effect: no power, boot, wipe,
	// install, network attachment or address claim. Nothing else is ever
	// given it. Staff set it only while AllocationPolicy is Disabled,
	// ReservedFor names a Project, the ReservationReleasePolicy is Retain
	// and no allocation holds the capacity; it cannot change while one
	// does. The release of an adopted Machine always wipes the server, and
	// the server rejoins the pool only through a commissioning that passes
	// after the adoption.
	Adoption *MachineAdoption `json:"adoption,omitempty"`
}

// MachineAdoption is the adoption of a server already in use. BMC discovery
// records no CPU or memory and Fleet has inspected nothing, so the hardware
// staff declare is what a Machine's profile is matched against and what the
// Machine reports.
type MachineAdoption struct {
	// Hardware is the declared hardware. CPU architecture and cores and the
	// memory capacity are required.
	Hardware Hardware `json:"hardware"`
}

type HTTPSInstallTarget struct {
	BootInterface    string `json:"bootInterface"`
	TargetDiskSerial string `json:"targetDiskSerial"`
}

// Reservation release policies.
const (
	ReservationReleaseRetain  = "Retain"
	ReservationReleaseReclaim = "Reclaim"
)

// ReclaimsOnReservationRelease reports whether a server bound through a
// reserved-only offering is taken back once the reservation no longer names
// its consumer.
func (s MachineCapacitySpec) ReclaimsOnReservationRelease() bool {
	return s.ReservationReleasePolicy == ReservationReleaseReclaim
}

// HasDevice reports whether a Device is attached. Capacity without one is
// planned and is never treated as a real machine: it is never a candidate,
// never supply, never Prepared, Healthy or Available, never bound and never
// the subject of custody or a hardware operation.
func (s MachineCapacitySpec) HasDevice() bool {
	return s.DeviceRef != nil && s.DeviceRef.Name != ""
}

// HasSlot reports whether the capacity names its DeviceClaim. Stored capacity
// that predates the slot model has none and no longer satisfies the schema:
// Fleet never allocates from it, offers it or counts it as supply.
func (s MachineCapacitySpec) HasSlot() bool {
	return s.DeviceClaimRef.Name != ""
}

// DeviceName is the attached Device's name, or empty for planned capacity.
// Callers check HasDevice first; an empty name is never read.
func (s MachineCapacitySpec) DeviceName() string {
	if !s.HasDevice() {
		return ""
	}
	return s.DeviceRef.Name
}

// ConditionDelivered says whether the slot's machine has arrived and been
// attached. The capacity projector writes it from the DeviceClaim, the Devices
// recorded at it and the capacity's spec. It is staff information: nothing
// reads it to decide allocation, supply or what a consumer is told.
const ConditionDelivered = "Delivered"

// Delivered reasons. ReasonAwaitingDelivery is also the reason a Machine
// gives while its project's reservation for the requested machine type and
// Location is on capacity that is not yet on sale.
const (
	// ReasonAwaitingDelivery: no identified, non-Retired Device is recorded
	// at the slot.
	ReasonAwaitingDelivery = "AwaitingDelivery"
	// ReasonArrived: exactly one identified, non-Retired Device is recorded at
	// the slot, it is the model the slot expects and its identity is complete.
	// It is not attached.
	ReasonArrived = "Arrived"
	// ReasonIdentityIncomplete: the one Device at the slot is the expected
	// model, but lacks identity that attaching it requires. The message names
	// what is missing.
	ReasonIdentityIncomplete = "IdentityIncomplete"
	// ReasonMismatch: the Device at the slot is not the expected model, or
	// more than one candidate Device is recorded there.
	ReasonMismatch = "Mismatch"
	// ReasonAttached: a Device is attached to the capacity.
	ReasonAttached = "Attached"
	// ReasonSlotContested: a Device is attached, and another identified,
	// non-Retired Device is also recorded at the slot. Delivery stays True;
	// allocation and availability are unchanged.
	ReasonSlotContested = "SlotContested"
	// ReasonSlotMissing: the capacity names no DeviceClaim, so it predates
	// the slot model. It is never sold; delete it and register it again.
	ReasonSlotMissing = "SlotMissing"
	// ReasonDeviceClaimMissing: the slot's DeviceClaim does not exist, so
	// delivery is Unknown.
	ReasonDeviceClaimMissing = "DeviceClaimMissing"
	// ReasonInventoryUnreadable: the DeviceClaim or the Devices could not be
	// read, so delivery is Unknown.
	ReasonInventoryUnreadable = "InventoryUnreadable"
)

type MachineCapacityStatus struct {
	Hardware   Hardware           `json:"hardware,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
type MachineCapacity struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineCapacitySpec   `json:"spec"`
	Status            MachineCapacityStatus `json:"status,omitempty"`
}
type MachineCapacityList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineCapacity `json:"items"`
}

type MachineSpec struct {
	MachineClassRef        LocalReference  `json:"machineClassRef"`
	MachineProfileRef      LocalReference  `json:"machineProfileRef"`
	LocationRef            LocalReference  `json:"locationRef"`
	InitialInstallationRef *LocalReference `json:"initialInstallationRef,omitempty"`
	// NetworkInterfaces asks for at most 16 interfaces, as many as the
	// MachineAllocation records in status.network.
	NetworkInterfaces []NetworkInterfaceRequest `json:"networkInterfaces,omitempty"`
	PowerState        string                    `json:"powerState,omitempty"`
	// RestartRequest asks for one restart of the Machine's server. Each new
	// value asks for one restart; setting the same value again, or clearing
	// it, asks for nothing. A value the Machine already carried when Fleet
	// bound its server asks for nothing either.
	RestartRequest string `json:"restartRequest,omitempty"`
	// Creator is the authenticated caller that created the Machine. Fleet's
	// admission webhooks set it on create and refuse any other value or any
	// change, so a client cannot choose it.
	Creator *MachineCreator `json:"creator,omitempty"`
}

// MachineCreator names the caller that created a Machine.
type MachineCreator struct {
	Username string `json:"username"`
	UID      string `json:"uid"`
}
type NamespacedReference struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// NetworkInterfaceRequest asks for one interface on a customer Network.
type NetworkInterfaceRequest struct {
	// Name is the profile slot and the Device inventory interface it names,
	// at most 63 characters, the limit of that interface and of the
	// MachineAllocation's record. A network owner may take fewer.
	Name string `json:"name"`
	// Network is at most 63 characters of namespace and 253 of name, as
	// Kubernetes allows.
	Network       NamespacedReference `json:"network"`
	IPFamilies    []string            `json:"ipFamilies,omitempty"`
	Addresses     []AddressRequest    `json:"addresses,omitempty"`
	ReclaimPolicy string              `json:"reclaimPolicy,omitempty"`
}
type AddressRequest struct {
	ClassRef LocalReference `json:"classRef"`
}
type NetworkInterfaceStatus struct {
	Name              string                      `json:"name"`
	Network           NetworkReference            `json:"network"`
	MACAddress        string                      `json:"macAddress,omitempty"`
	MTU               int32                       `json:"mtu,omitempty"`
	Addresses         []AddressAssignment         `json:"addresses,omitempty"`
	ExternalAddresses []ExternalAddressAssignment `json:"externalAddresses,omitempty"`
	Routes            []NetworkRoute              `json:"routes,omitempty"`
	DNS               *NetworkDNS                 `json:"dns,omitempty"`
	Conditions        []metav1.Condition          `json:"conditions,omitempty"`
}
type NetworkReference struct {
	APIGroup  string `json:"apiGroup"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}
type NetworkRoute struct {
	Destination string `json:"destination"`
	Gateway     string `json:"gateway,omitempty"`
}
type NetworkDNS struct {
	Servers       []string `json:"servers,omitempty"`
	SearchDomains []string `json:"searchDomains,omitempty"`
}
type AddressAssignment struct {
	Address string `json:"address"`
	Family  string `json:"family"`
	Gateway string `json:"gateway,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}
type ExternalAddressAssignment struct {
	Address  string         `json:"address"`
	Family   string         `json:"family"`
	ClassRef LocalReference `json:"classRef"`
}
type Placement struct {
	LocationRef LocalReference `json:"locationRef"`
}

// AllocatedHardwareStatus is the hardware of the Machine's server when Fleet
// allocated it. Its hardware carries no disks: status.storage lists the
// server's drives.
type AllocatedHardwareStatus struct {
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
	Hardware   Hardware     `json:"hardware"`
}

// MachineStorage is the Machine's drive summary: every drive of its
// allocation's drive manifest and no other. A drive added to the server after
// allocation is not listed.
type MachineStorage struct {
	Drives []MachineDrive `json:"drives"`
}

// Machine drive types.
const (
	DriveNVMe = "NVMe"
	DriveSSD  = "SSD"
	DriveHDD  = "HDD"
)

// MachineDrive is one drive of the Machine's server. No field names the
// physical drive: no serial number, model, firmware or location label.
type MachineDrive struct {
	// Name is the drive's manifest name, disk-0, disk-1 and so on. It is
	// stable for the Machine's life and names nothing physical.
	Name string `json:"name"`
	// SizeBytes is the drive's capacity. Zero means it was not reported.
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// Type is NVMe when the drive's protocol is NVMe, and otherwise SSD or
	// HDD from its media. It is empty when neither is known.
	Type string `json:"type,omitempty"`
	// Boot marks the drive an install writes: the allocation's one install
	// target, resolved by serial number. At most one drive has it.
	Boot bool `json:"boot,omitempty"`
	// Erase is the drive's erase while a release erases the server. It is
	// progress, never proof: only the release wipe's checked result marks
	// the drives erased.
	Erase *DriveErase `json:"erase,omitempty"`
}

// Drive erase states.
const (
	DriveErasePending = "Pending"
	DriveErasing      = "Erasing"
	DriveErased       = "Erased"
	// DriveEraseFailed is for the drive whose own erase the wipe's result
	// names as failed. No wipe result names a drive yet, so a failed wipe
	// removes every drive's erase instead.
	DriveEraseFailed = "Failed"
)

// DriveErase is one drive's erase, copied from the release wipe's progress
// by the drive's manifest name.
type DriveErase struct {
	// State is Pending, Erasing, Erased or Failed.
	State string `json:"state"`
	// Percent is the whole percent erased. It is unset while the drive
	// verifies or reports none.
	Percent *int32 `json:"percent,omitempty"`
	// StartedAt is when the drive's erase began, and ErasedAt when it read
	// Erased, each in the site's clock.
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	ErasedAt  *metav1.Time `json:"erasedAt,omitempty"`
}

// MachineReleaseStatus is what a deleted Machine shows of its release.
type MachineReleaseStatus struct {
	// Erase is the erase of the server's disks. It is absent unless the
	// release wipe runs and has reported a step at the fence custody names.
	Erase *MachineReleaseErase `json:"erase,omitempty"`
}

// Customer erase steps.
const (
	EraseStepPreparing      = "Preparing"
	EraseStepStartingEraser = "StartingEraser"
	EraseStepErasing        = "Erasing"
	EraseStepVerifying      = "Verifying"
)

// MachineReleaseErase is the customer step of the release wipe.
type MachineReleaseErase struct {
	// Step is Preparing, StartingEraser, Erasing or Verifying.
	Step string `json:"step"`
}
type NetworkStatus struct {
	Revision   string                   `json:"revision,omitempty"`
	Interfaces []NetworkInterfaceStatus `json:"interfaces,omitempty"`
}

// PowerStatus is the server's power as Fleet last read it. State is the
// newest reading that counts, whatever its age, and Unknown only when no
// reading counts. A reading older than PowerReadingStaleAfter is stale:
// clients compare ObservedAt with it, and Fleet decides nothing on it.
type PowerStatus struct {
	State string `json:"state"`
	// ObservedAt is when the reading behind State was taken, to the second.
	// It is absent with Unknown.
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
	// PendingSince is when a current reading first differed from
	// spec.powerState while no other work held the server. It is kept
	// through retries, waits and Unknown, and cleared by a current reading
	// that matches, or by a cleared or changed setting.
	PendingSince *metav1.Time `json:"pendingSince,omitempty"`
	// BootOverride is the server's boot override, from the same discovery
	// read as the power reading. It is absent when that read reported none
	// or an unknown Enabled value, or when no discovery read counts.
	BootOverride *BootOverrideStatus `json:"bootOverride,omitempty"`
}

// BootOverrideStatus is the server's boot source override as its management
// controller reports it.
type BootOverrideStatus struct {
	// Enabled is Disabled, Once or Continuous.
	Enabled string `json:"enabled"`
	// Target is the boot source the override names, such as Pxe or Hdd.
	Target string `json:"target,omitempty"`
}

// PowerReadingStaleAfter is the age at which a power reading is stale. It
// keeps its value, and Fleet starts nothing on it.
const PowerReadingStaleAfter = 10 * time.Minute

// RequestedHardwareStatus is the controller-maintained snapshot of the exact
// CPU and memory resolved from the Machine's MachineProfile. It is written once,
// when the request is accepted, and is then pinned: later profile changes,
// deletion, or recreation never rewrite it. It describes the request, not the
// assigned hardware; see AllocatedHardwareStatus for the latter.
type RequestedHardwareStatus struct {
	CPU    CPURequirement          `json:"cpu"`
	Memory MemoryRequirement       `json:"memory"`
	Source RequestedHardwareSource `json:"source"`
}

// RequestedHardwareSource records the exact inputs the snapshot was resolved
// from. Names, not object UIDs, are exposed; the digest distinguishes profile
// contents across same-name recreation.
type RequestedHardwareSource struct {
	// MachineGeneration is the Machine metadata.generation at resolution.
	MachineGeneration int64 `json:"machineGeneration"`
	// ProfileRef names the MachineProfile that was resolved.
	ProfileRef LocalReference `json:"profileRef"`
	// ProfileGeneration is the MachineProfile metadata.generation at resolution.
	ProfileGeneration int64 `json:"profileGeneration"`
	// ProfileDigest is "sha256:<hex>" over the complete resolved profile spec.
	ProfileDigest string `json:"profileDigest"`
}

// ConditionPowerRequestFulfilled says whether the power a Machine asks for,
// with spec.powerState or spec.restartRequest, was carried out, and if not,
// why. A Machine that asks for nothing does not have it. The manager's power
// projector is its only writer.
const ConditionPowerRequestFulfilled = "PowerRequestFulfilled"

// PowerRequestFulfilled reasons. A customer reads them, so they name nothing
// about the provider's server, its management controller or its staff.
const (
	// ReasonPowerFulfilled: True. The server is in the requested state, or
	// the request was carried out.
	ReasonPowerFulfilled = "Fulfilled"
	// ReasonPowerInProgress: False. Fleet is carrying out the request.
	ReasonPowerInProgress = "InProgress"
	// ReasonPowerWaitingForOtherWork: False. Other work on the server comes
	// first.
	ReasonPowerWaitingForOtherWork = "WaitingForOtherWork"
	// ReasonPowerWaitingForReading: Unknown. Fleet has no current reading of
	// the server's power.
	ReasonPowerWaitingForReading = "WaitingForPowerReading"
	// ReasonPowerServerNotResponding: Unknown. Fleet has no current reading
	// because the server's management controller does not answer.
	ReasonPowerServerNotResponding = "ServerNotResponding"
	// ReasonPowerWaitingForProvider: False. The provider must resolve a
	// problem with the server first.
	ReasonPowerWaitingForProvider = "WaitingForProvider"
	// ReasonPowerNotSupported: False. Fleet cannot do this on the server.
	ReasonPowerNotSupported = "NotSupported"
	// ReasonPowerRefused: False. The request was refused.
	ReasonPowerRefused = "Refused"
	// ReasonPowerRetrying: False. The last attempt to apply powerState
	// ended without the setting shown, or the server left it, and Fleet
	// tries again.
	ReasonPowerRetrying = "Retrying"
	// ReasonPowerFailed: False. A restart ended without restarting the
	// server.
	ReasonPowerFailed = "Failed"
	// ReasonPowerResultUnknown: Unknown. A restart ended and Fleet could not
	// confirm what it did.
	ReasonPowerResultUnknown = "ResultUnknown"
)

type MachineStatus struct {
	Phase              string                   `json:"phase,omitempty"`
	Placement          *Placement               `json:"placement,omitempty"`
	AcceptedProfileRef *LocalReference          `json:"acceptedProfileRef,omitempty"`
	RequestedHardware  *RequestedHardwareStatus `json:"requestedHardware,omitempty"`
	AllocatedHardware  *AllocatedHardwareStatus `json:"allocatedHardware,omitempty"`
	// Storage is the drive summary. It is absent unless the allocation
	// pins a drive manifest, which an allocation-only Machine does not.
	Storage *MachineStorage `json:"storage,omitempty"`
	// Release is how the release of a deleted Machine's server stands. The
	// release path of the Machine status reconciler is its only writer.
	Release                *MachineReleaseStatus `json:"release,omitempty"`
	CurrentInstallationRef *LocalReference       `json:"currentInstallationRef,omitempty"`
	// OperatingSystem is the one OS status every reader uses. The OS
	// projector is its only writer. It is absent while the Machine holds no
	// server.
	OperatingSystem *OperatingSystemStatus `json:"operatingSystem,omitempty"`
	Network         *NetworkStatus         `json:"network,omitempty"`
	// Addresses are the host IP addresses of the Machine's server, copied
	// from the inventory record of the bound server, so a renumbering
	// there shows here. They are the provider's record, not a network
	// owner's attachment, which status.network reports. Primary comes
	// first, then IPv4 before IPv6, then by address. Absent while the
	// Machine holds no server and once its release starts.
	Addresses  []MachineAddress   `json:"addresses,omitempty"`
	Power      *PowerStatus       `json:"power,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// MachineAddress is one host IP address of a Machine's server.
type MachineAddress struct {
	// Address is the bare IP, e.g. 203.0.113.10.
	Address string `json:"address"`
	// PrefixLength is the length of the address's network prefix.
	PrefixLength int32 `json:"prefixLength"`
	// Family is IPv4 or IPv6.
	Family string `json:"family"`
	// Primary marks the server's primary address of its family.
	Primary bool `json:"primary,omitempty"`
}

// OS states of a Machine, as status.operatingSystem.state says.
const (
	// OSNotInstalled: nothing Fleet installed is on the disk.
	OSNotInstalled = "NotInstalled"
	// OSExistingSystem: the server was adopted with a workload Fleet did
	// not install.
	OSExistingSystem = "ExistingSystem"
	// OSWaiting: an install waits to be admitted.
	OSWaiting = "Waiting"
	// OSInstalling and OSReinstalling: an admitted install runs. It
	// reinstalls when it replaces an installation or a workload.
	OSInstalling   = "Installing"
	OSReinstalling = "Reinstalling"
	// OSInstalled: the last install that succeeded is on the disk.
	OSInstalled = "Installed"
	// OSUnknown: an attempt after the last success may have changed the
	// disk. Only an install that succeeds makes the OS known again.
	OSUnknown = "Unknown"
	// OSErasing: the Machine is being deleted and its server is released.
	OSErasing = "Erasing"
)

// OperatingSystemStatus is what is on the Machine's disk, and the install
// that waits or runs. It holds no IDs, digests, sites or provider names, and
// every time in it is a whole second.
type OperatingSystemStatus struct {
	State string `json:"state"`
	// Current is the last OS an install proved on the disk. It is set in
	// Installed, and in Waiting, Installing and Reinstalling while that OS
	// is still on the disk. Its installationRef copies
	// currentInstallationRef. It is absent when the Machine does not name
	// that install and its Installation is gone.
	Current *OperatingSystemInstall `json:"current,omitempty"`
	// Attempt is the install that waits or runs: only in Waiting,
	// Installing and Reinstalling.
	Attempt *OperatingSystemInstall `json:"attempt,omitempty"`
	// LastFailure is the newest attempt after Current, or since the
	// Machine got its server, that ended without success and was not
	// cancelled. It is a marker, never a state.
	LastFailure *OperatingSystemFailure `json:"lastFailure,omitempty"`
}

// OperatingSystemImage is an image as the image catalog labelled it when the
// install was admitted. DisplayName and BuildDate are empty for an image
// released without them.
type OperatingSystemImage struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	BuildDate   string `json:"buildDate,omitempty"`
}

// OperatingSystemInstall is one Installation and its image.
type OperatingSystemInstall struct {
	InstallationRef LocalReference        `json:"installationRef"`
	Image           *OperatingSystemImage `json:"image,omitempty"`
	// InstalledAt is when the current install succeeded. Only Current has
	// it.
	InstalledAt *metav1.Time `json:"installedAt,omitempty"`
}

// OperatingSystemFailure is an attempt that ended without success. Outcome
// copies the Installation's status.outcome.result.
type OperatingSystemFailure struct {
	InstallationRef LocalReference        `json:"installationRef"`
	Image           *OperatingSystemImage `json:"image,omitempty"`
	Outcome         string                `json:"outcome"`
	EndedAt         *metav1.Time          `json:"endedAt,omitempty"`
}

type Machine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineSpec   `json:"spec"`
	Status            MachineStatus `json:"status,omitempty"`
}
type MachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Machine `json:"items"`
}

type MachineReference struct {
	Name string `json:"name"`
}

// PredecessorExistingWorkload is the InstallationPredecessor type that says the
// install may erase a workload Fleet did not install. An adopted server needs
// it until an installation has succeeded there. It has no name, and like None
// it never replaces an installation. An older manager refuses it, because it
// takes only None when the Machine has no current installation.
const PredecessorExistingWorkload = "ExistingWorkload"

// InstallationPredecessor is what an Installation replaces. Type is None,
// Installation with the Name of the Machine's current one, or
// PredecessorExistingWorkload.
type InstallationPredecessor struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}
type InstallationSpec struct {
	Creator             *MachineCreator         `json:"creator,omitempty"`
	MachineRef          MachineReference        `json:"machineRef"`
	ExpectedPredecessor InstallationPredecessor `json:"expectedPredecessor"`
	ImageRef            LocalReference          `json:"imageRef"`
	// BootstrapConfigRef takes only SSHKeysBootstrapName from a customer, and
	// only together with SSHAuthorizedKeys. Fleet refuses any other name.
	BootstrapConfigRef *LocalReference `json:"bootstrapConfigRef,omitempty"`
	// SSHAuthorizedKeys are at most five OpenSSH public keys that may log in
	// to the installed OS as the image's login user. They are public: anyone
	// who can read the Installation can read them.
	//
	// They need BootstrapConfigRef to be SSHKeysBootstrapName.
	SSHAuthorizedKeys []string `json:"sshAuthorizedKeys,omitempty"`
}

// SSHKeysBootstrapName is the name in BootstrapConfigRef that an Installation
// with SSHAuthorizedKeys must have. It names no Secret. An older manager could
// ignore the keys, but it refuses every BootstrapConfigRef before it creates a
// server job, so the name keeps it from running the Installation.
const SSHKeysBootstrapName = "ssh-authorized-keys"

// NamesBootstrapSecret says whether BootstrapConfigRef names a Secret, and is
// not the fixed name that goes with SSH keys.
func (s *InstallationSpec) NamesBootstrapSecret() bool {
	return s.BootstrapConfigRef != nil && s.BootstrapConfigRef.Name != SSHKeysBootstrapName
}

// How an Installation ended, as status.outcome.result says.
const (
	InstallResultInstalled    = "Installed"
	InstallResultFailed       = "Failed"
	InstallResultNotAccepted  = "NotAccepted"
	InstallResultNotConfirmed = "NotConfirmed"
	InstallResultInterrupted  = "Interrupted"
	InstallResultCancelled    = "Cancelled"
)

// The five customer steps of an install, in order. Each holds one or more of
// the install operation's staff steps.
const (
	InstallStepWaitingForSite    = "WaitingForSite"
	InstallStepPreparingServer   = "PreparingServer"
	InstallStepStartingInstaller = "StartingInstaller"
	InstallStepWritingDisk       = "WritingDisk"
	InstallStepFirstBoot         = "FirstBoot"
)

// InstallSteps is the customer steps in order.
var InstallSteps = []string{InstallStepWaitingForSite, InstallStepPreparingServer, InstallStepStartingInstaller, InstallStepWritingDisk, InstallStepFirstBoot}

// States of a customer step.
const (
	InstallStepPending   = "Pending"
	InstallStepRunning   = "Running"
	InstallStepStopping  = "Stopping"
	InstallStepDone      = "Done"
	InstallStepSkipped   = "Skipped"
	InstallStepFailed    = "Failed"
	InstallStepCancelled = "Cancelled"
	InstallStepUnknown   = "Unknown"
)

// Sides of an install cause a customer reads.
const (
	InstallSideNeedsYou     = "NeedsYou"
	InstallSideProviderSide = "ProviderSide"
)

// Requests a customer can make after an install ended, as status.outcome.next
// says. Clients fill in the Machine's state when they build one.
const (
	InstallNextTryAgain           = "TryAgain"
	InstallNextReinstall          = "Reinstall"
	InstallNextChooseImage        = "ChooseImage"
	InstallNextFixKeys            = "FixKeys"
	InstallNextInstallWithoutKeys = "InstallWithoutKeys"
	InstallNextReplaceWorkload    = "ReplaceWorkload"
	InstallNextNewMachine         = "NewMachine"
	InstallNextContactSupport     = "ContactSupport"
	InstallNextNone               = "None"
)

// InstallationOutcome is how an Installation ended, in customer words. The
// Installation controller writes it once, in the write that holds the result
// and the login, and nothing changes it after.
type InstallationOutcome struct {
	// Result is one of the InstallResult values.
	Result string `json:"result"`
	// StoppedAt is the customer step the install stopped in. It is unset on
	// NotAccepted and Cancelled. It chooses words, and never proves the
	// disk effect.
	StoppedAt string `json:"stoppedAt,omitempty"`
	// Cause is unset on Installed.
	Cause *InstallationCause `json:"cause,omitempty"`
	// DiskEffect is NothingSent, Unchanged, MayHaveChanged or Written, and
	// DiskProof the evidence it rests on, copied from the operation.
	DiskEffect string `json:"diskEffect"`
	DiskProof  string `json:"diskProof,omitempty"`
	// Retry says whether offering the same request again is safe, fixed
	// when the Installation ended.
	Retry InstallationRetry `json:"retry"`
	// Next is the kind of request to make next.
	Next string `json:"next"`
}

// InstallationCause is why an install did not succeed. Side is NeedsYou or
// ProviderSide, and unset when the side needs no explaining. Message is the
// cause's customer words, which name no site, server, BMC or controller.
type InstallationCause struct {
	Reason  string `json:"reason"`
	Side    string `json:"side,omitempty"`
	Message string `json:"message"`
}

// InstallationRetry is Safe to offer Try again, and AfterFix or Unsafe
// otherwise, with Reason saying why in customer words.
type InstallationRetry struct {
	Safety string `json:"safety"`
	Reason string `json:"reason,omitempty"`
}

// InstallationProgress is the install operation's steps as the five customer
// steps. It names no staff step, fence, site or server. It appears at
// admission and stays until the Installation is deleted.
type InstallationProgress struct {
	// Steps always holds the five customer steps in order.
	Steps []InstallationStep `json:"steps"`
	// LastReportAt is when the server last reported. It is unset until it
	// reports, and after the install ends.
	LastReportAt *metav1.Time `json:"lastReportAt,omitempty"`
	// ReportExpected says the server is expected to report in the current
	// step, so a reader may mark it stalled.
	ReportExpected bool `json:"reportExpected,omitempty"`
	// StepDeadline is when the current step must end by, where it has its
	// own limit, and Deadline when the whole install must end by. Both are
	// unset after the install ends.
	StepDeadline *metav1.Time `json:"stepDeadline,omitempty"`
	Deadline     *metav1.Time `json:"deadline,omitempty"`
}

// InstallationStep is one customer step. StartedAt is the start of the first
// staff step in it, and EndedAt the start of the next customer step or the
// end of the install.
type InstallationStep struct {
	Name      string       `json:"name"`
	State     string       `json:"state"`
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	EndedAt   *metav1.Time `json:"endedAt,omitempty"`
}

// InstallationLogin is how to log in to an installed OS with SSH.
type InstallationLogin struct {
	// User is the image's login user.
	User string `json:"user"`
	// Address is the public IP address the OS reported its first boot from.
	// It is empty when Fleet cannot confirm one, and it is not updated when
	// the server's address changes. Fleet removes the login before it releases
	// the server, because another server may get the address next. When the
	// provider takes the server back, the removal can come shortly after.
	Address string `json:"address,omitempty"`
}

type InstallationStatus struct {
	Phase string `json:"phase,omitempty"`
	// MachineUID is the Machine this Installation is for, recorded the first
	// time Fleet finds one of the name spec.machineRef gives. A Machine
	// recreated under that name is another one, and Fleet does not install on
	// it for this Installation.
	MachineUID string `json:"machineUID,omitempty"`
	// PredecessorUID is the Installation that spec.expectedPredecessor named
	// when Fleet first resolved it, or None. Another one created later under
	// that name is not the predecessor.
	PredecessorUID string `json:"predecessorUID,omitempty"`
	// LastRunUID is the last Installation that had ended and may have changed
	// the Machine's server when Fleet first saw this one, or None. Once
	// another one may have, this one does not run, unless it is the
	// predecessor.
	LastRunUID string `json:"lastRunUID,omitempty"`
	// ResolvedImage is the provider image and digest Fleet admitted.
	ResolvedImage *ResolvedImage `json:"resolvedImage,omitempty"`
	// Login is how to log in. Only an Installation that succeeded and set SSH
	// keys has it. It is written together with the result, and removed when
	// the Machine gives up its server.
	Login *InstallationLogin `json:"login,omitempty"`
	// CompletedAt is set on every final result, a refusal included.
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// Outcome is how the Installation ended. It is written with the result
	// and never changes after.
	Outcome *InstallationOutcome `json:"outcome,omitempty"`
	// Progress is the install's customer steps, from admission on.
	Progress *InstallationProgress `json:"progress,omitempty"`
	// ReplacedBy names the later install that succeeded and replaced this
	// one, and ReplacedAt is when it completed. They are set only with the
	// phase Replaced.
	ReplacedBy *LocalReference    `json:"replacedBy,omitempty"`
	ReplacedAt *metav1.Time       `json:"replacedAt,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

type ResolvedImage struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
	// DisplayName and BuildDate are the admitted definition's, recorded when
	// Fleet created the installation, so they outlive the image. Both are
	// empty for an image released without them.
	DisplayName string `json:"displayName,omitempty"`
	BuildDate   string `json:"buildDate,omitempty"`
}

// MachineImage is one OS image release. In the provider project it holds a
// definition: what the image is and the digest of its artifact manifest. In a
// consumer project it names its provider source; only the provider's
// publisher writes it there. The definition and the source never change.
type MachineImage struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineImageSpec   `json:"spec"`
	Status            MachineImageStatus `json:"status,omitempty"`
}
type MachineImageList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineImage `json:"items"`
}

// Image availability. A withdrawn image admits no new installation.
const (
	ImageAvailable = "Available"
	ImageWithdrawn = "Withdrawn"
)

type MachineImageSpec struct {
	Definition *ImageDefinition `json:"definition,omitempty"`
	Source     *SourceReference `json:"source,omitempty"`
	// Availability is set only on a definition, and is its only mutable
	// field.
	Availability string `json:"availability,omitempty"`
}

// Bootstrap formats an image can read on first boot.
const BootstrapNoCloud = "NoCloud"

type ImageDefinition struct {
	HTTPSInstall *HTTPSInstallArtifacts `json:"httpsInstall,omitempty"`
	// DisplayName is the plain-text label customers see, such as Example
	// Linux 1.2. The schema refuses a new definition without it, and keeps
	// it optional so a definition published before it still validates.
	DisplayName string `json:"displayName,omitempty"`
	// BuildDate is the day the provider built this release, as YYYY-MM-DD
	// with no zone. It is required and optional as DisplayName is.
	BuildDate        string   `json:"buildDate,omitempty"`
	Family           string   `json:"family"`
	Version          string   `json:"version"`
	Architecture     string   `json:"architecture"`
	FirmwareModes    []string `json:"firmwareModes"`
	BootstrapFormats []string `json:"bootstrapFormats,omitempty"`
	// LoginUser is the image's default cloud-init user, such as debian, who
	// gets an Installation's SSH keys. An image without one takes no keys.
	LoginUser string `json:"loginUser,omitempty"`
	// Digest is the digest of the image's artifact manifest.
	Digest string `json:"digest"`
}

// HTTPSInstallArtifacts is what an HTTPS install writes to the disk. It
// names no installer: a site installs the image with the installer of its
// own build.
type HTTPSInstallArtifacts struct {
	// OSReference is the https URL or gs:// location of the raw OS image, pinned by digest.
	OSReference string `json:"osReference"`
}
type MachineImageStatus struct {
	// Resolved is the provider definition, for display. Admission reads
	// the publication record, never this.
	Resolved   *ImageDefinition   `json:"resolved,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// MachineImagePublication is a protected record in the provider project
// that one consumer MachineImage was published from one provider
// MachineImage incarnation. Its name derives from the consumer project,
// copy and provider image UIDs, so a recreated object finds no record and
// is not the published one. Admission resolves the digest from it.
type MachineImagePublication struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineImagePublicationSpec `json:"spec"`
}
type MachineImagePublicationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineImagePublication `json:"items"`
}
type MachineImagePublicationSpec struct {
	ConsumerRef TypedReference `json:"consumerRef"`
	Image       PublishedImage `json:"image"`
	Source      LocalReference `json:"source"`
	Digest      string         `json:"digest"`
}

// PublishedImage names the consumer MachineImage. The record's name pins
// its incarnation and its tenant's.
type PublishedImage struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// MachineAllocation is a protected, service-owned record in the provider
// project, in the namespace of its Device. It holds an allocation's private
// facts: which Machine holds which Device, the contract Fleet accepted, the
// hardware it saw, and the authority it acted on. Nothing secret is on it.
// Its name derives from the Machine's UID, so each Machine gets one
// allocation. Fleet writes the spec once and the API server keeps it
// immutable; status carries the lifecycle, and release is terminal.
type MachineAllocationSpec struct {
	CleanHandoff *CleanHandoff          `json:"cleanHandoff,omitempty"`
	HTTPSInstall *ops.HTTPSInstallInput `json:"httpsInstall,omitempty"`
	// ConsumerRef is the consumer the Machine belongs to: a Milo Project, or
	// a Namespace in standalone mode. It stays in spec because release needs
	// it after the consumer is deleted.
	ConsumerRef        TypedReference            `json:"consumerRef"`
	MachineRef         AllocatedMachineReference `json:"machineRef"`
	MachineCapacityRef NamespacedReference       `json:"machineCapacityRef"`
	DeviceRef          AllocatedDeviceReference  `json:"deviceRef"`
	Accepted           AcceptedContract          `json:"accepted"`
	// Hardware is the capacity's hardware when Fleet allocated it.
	Hardware  Hardware            `json:"hardware"`
	Authority AllocationAuthority `json:"authority"`
	// QuotaClaimRef names the quota claim Fleet reserved before the
	// allocation, in the Machine's namespace. It is absent where no quota
	// system serves the consumer.
	QuotaClaimRef *LocalReference `json:"quotaClaimRef,omitempty"`
	// CleaningPolicy is the copy of the capacity's cleaning policy the
	// release wipes under. It is pinned at allocation.
	CleaningPolicy ops.PinnedCleaningPolicy `json:"cleaningPolicy"`
	// Drives is the media manifest: every drive the server had when Fleet
	// allocated it, named for this allocation and matched to a rule of the
	// pinned policy. Release cleans every one of them. It is empty on an
	// allocation-only allocation, whose server Fleet never wipes.
	Drives []ops.ManifestDrive `json:"drives"`
	// BootInterface and TargetDisks are what installations and wipes for
	// this allocation use. Every allocation that is not AllocationOnly
	// carries both.
	BootInterface string   `json:"bootInterface,omitempty"`
	TargetDisks   []string `json:"targetDisks,omitempty"`
	// AllocationOnly marks an allocation that binds its Device without boot
	// or install inputs. Fleet creates no installation and no wipe for it,
	// and releases it only while custody shows no operation was admitted
	// since its claim.
	AllocationOnly bool `json:"allocationOnly,omitempty"`
	// ReservedOnly marks an allocation made through a reserved-only
	// offering. Until it holds its Device, the capacity must stay reserved
	// for its consumer, or the allocation is withdrawn. Once it holds it,
	// the capacity's ReservationReleasePolicy decides whether losing the
	// reservation releases it.
	ReservedOnly bool `json:"reservedOnly,omitempty"`
	// Adoption is the capacity's adoption this allocation was made under,
	// pinned at allocation, so later capacity edits cannot change how it is
	// treated. An adopted allocation pins the cleaning policy, the drive
	// manifest and a boot interface, so its release always wipes, and it
	// pins an install target only when staff declared an HTTPS install
	// target for the server, and no clean handoff: the disks hold its own
	// consumer's workload. Fleet runs nothing on its server that the
	// Machine's owner did not ask for after the bind, and does not attach
	// its network.
	Adoption *MachineAdoption `json:"adoption,omitempty"`
	// MachineGeneration is the Machine's generation when Fleet made the
	// allocation, InitialRestartRequest its spec.restartRequest then, and
	// InitialPowerState its spec.powerState. Those values ask for nothing.
	// An adopted allocation serves powerState only once the Machine's owner
	// makes it differ from InitialPowerState, so binding a server that runs a
	// workload changes nothing on it.
	//
	// InstallationsAtBind names the Installations that named the Machine
	// just before it was bound. An adopted allocation installs none of them,
	// since their owner asked before the bind and did not know which server
	// the Machine would hold. Nil on an adopted allocation means the record
	// was not made, and then no Installation is served. One created while
	// the allocation was being made is in status.installationsSeenAfterBind.
	MachineGeneration     int64  `json:"machineGeneration,omitempty"`
	InitialRestartRequest string `json:"initialRestartRequest,omitempty"`
	InitialPowerState     string `json:"initialPowerState,omitempty"`
	// InstallationsAtBind is recorded with the allocation, so it is never
	// rewritten.
	InstallationsAtBind *[]string `json:"installationsAtBind,omitempty"`
}

// Adopted reports whether the allocation adopted a server that runs a
// workload Fleet did not install.
func (s MachineAllocationSpec) Adopted() bool {
	return s.Adoption != nil
}

type CleanHandoff struct {
	Wipe  string `json:"wipe"`
	Fence int64  `json:"fence"`
}

// Labels that pin the object incarnations a MachineAllocation was made for.
// No spec holds an object UID: the allocation's name hashes the consumer
// project and Machine UIDs, and these labels let a reader confirm them, so a
// same-name Machine, project or Device never inherits the allocation.
const (
	LabelMachineUID  = "fleet.datumapis.com/machine-uid"
	LabelConsumerUID = "fleet.datumapis.com/consumer-uid"
	LabelDeviceUID   = "fleet.datumapis.com/device-uid"
)

type TypedReference = api.TypedReference

// AllocatedMachineReference names the Machine within its consumer. The
// incarnation is in the allocation's name and labels.
type AllocatedMachineReference struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// AllocatedDeviceReference names the Device in the allocation's namespace.
// The incarnation is in the allocation's device-uid label.
type AllocatedDeviceReference struct {
	Name string `json:"name"`
}

// AcceptedContract is what Fleet accepted: the consumer's class, the
// provider offering it referred to, and the profile, each pinned by
// generation and digest, with the exact CPU and memory it allocated
// against. Later offering or assignment changes never rewrite it.
type AcceptedContract struct {
	MachineClassRef    ContentReference  `json:"machineClassRef"`
	MachineOfferingRef ContentReference  `json:"machineOfferingRef"`
	MachineProfileRef  ContentReference  `json:"machineProfileRef"`
	CPU                CPURequirement    `json:"cpu"`
	Memory             MemoryRequirement `json:"memory"`
	// Access is the offering's management access when Fleet allocated.
	// A session needs its profile both here and in the current offering.
	Access AccessPolicy `json:"access,omitempty"`
}

// ContentReference pins an object's content by its generation and a digest
// of its spec, which also tells same-name recreations apart.
type ContentReference struct {
	Name       string `json:"name"`
	Generation int64  `json:"generation"`
	// Digest is "sha256:<hex>" over the object's complete spec.
	Digest string `json:"digest"`
}

// AllocationAuthority is the admission decision Fleet acted on.
type AllocationAuthority struct {
	Principal string `json:"principal"`
	Decision  string `json:"decision"`
}

// MachineAllocation phases.
const (
	AllocationPending   = "Pending"
	AllocationActive    = "Active"
	AllocationReleasing = "Releasing"
	AllocationReleased  = "Released"
)

type MachineAllocationStatus struct {
	Phase string `json:"phase,omitempty"`
	// FirstSeenPowerState is the powerState a Machine carried when Fleet
	// first read an adopted allocation that records no bind-time value,
	// which only an allocation made before the Machine generation was
	// recorded lacks. It stands in for that value. Empty means the Machine
	// asked for no power state then.
	FirstSeenPowerState *string `json:"firstSeenPowerState,omitempty"`
	// PowerStateChanged is set once Fleet reads an adopted allocation's
	// Machine with a powerState other than the bind-time value. From then on
	// the Machine's powerState is the owner's request, whatever value it
	// takes, so setting it back to the bind-time value asks for that state.
	PowerStateChanged bool `json:"powerStateChanged,omitempty"`
	// InstallationsSeenAfterBind names the Installations that named an
	// adopted allocation's Machine when Fleet first listed them after the
	// allocation existed. An adopted allocation installs none of them, so an
	// Installation created while the Machine was being bound never runs. It
	// is written once, with the resource version it was decided on. Nil
	// means the list was not taken yet, and then no Installation is served.
	InstallationsSeenAfterBind *[]string `json:"installationsSeenAfterBind,omitempty"`
	// LastRestartRequest is the newest restartRequest Fleet decided to serve.
	// It is written before the restart operation is created, so a token is
	// served at most once, whether or not the operation still exists.
	LastRestartRequest string `json:"lastRestartRequest,omitempty"`
	// Wipe is the latest DeviceWipe the release created.
	Wipe *WipeReference `json:"wipe,omitempty"`
	// BootClaims are the boot claims the allocator made for its
	// operations, each recorded before the claim is created and removed
	// only once its release is verified.
	BootClaims []BootClaimRecord `json:"bootClaims,omitempty"`
	// Network is the allocation's attached interfaces. The Metal provider
	// is its only writer.
	Network    *AllocationNetwork `json:"network,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// BootClaimRecord is one boot claim an allocation's requester made for an
// operation, by the operation's kind and name and the claim's typed
// reference.
type BootClaimRecord struct {
	OperationKind string         `json:"operationKind"`
	Operation     string         `json:"operation"`
	Claim         TypedReference `json:"claim"`
}

// AllocationNetwork records each Machine interface Fleet asked NSO to
// attach, the physical attachment point it named, and the interface claim
// it created. A network owner's realizer checks an attachment point against
// this record before it connects a switch port.
type AllocationNetwork struct {
	Interfaces []AllocatedInterface `json:"interfaces,omitempty"`
}

// AllocatedInterface is one Machine interface on the allocated Device.
type AllocatedInterface struct {
	// Name is the Machine interface, which is also the MachineProfile slot
	// and the Device inventory interface.
	Name       string              `json:"name"`
	Network    NamespacedReference `json:"network"`
	Attachment AttachmentPoint     `json:"attachment"`
	// Claim is the NSO interface claim. Its name is recorded before Fleet
	// creates it and its UID after, so a crash between the two is recovered
	// by name.
	Claim ClaimReference `json:"claim"`
}

// AttachmentPoint is where a host interface meets the network: its MAC, from
// Device inventory, and the switch port inventory's cable record lands it on.
type AttachmentPoint struct {
	MACAddress string `json:"macAddress"`
	Switch     string `json:"switch"`
	Port       string `json:"port"`
}

// ClaimReference names an interface claim, and its UID once created.
type ClaimReference struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid,omitempty"`
}

// WipeReference names a release's DeviceWipe and its step.
type WipeReference struct {
	Name string `json:"name"`
	Step int32  `json:"step"`
}

type MachineAllocation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineAllocationSpec   `json:"spec"`
	Status            MachineAllocationStatus `json:"status,omitempty"`
}

type MachineAllocationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineAllocation `json:"items"`
}
type Installation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              InstallationSpec   `json:"spec"`
	Status            InstallationStatus `json:"status,omitempty"`
}
type InstallationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Installation `json:"items"`
}

func addKnown(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &MachineClass{}, &MachineClassList{}, &MachineProfile{}, &MachineProfileList{}, &MachineCapacity{}, &MachineCapacityList{}, &Machine{}, &MachineList{}, &MachineAllocation{}, &MachineAllocationList{}, &Installation{}, &InstallationList{}, &MachineManagementSession{}, &MachineManagementSessionList{}, &MachineImage{}, &MachineImageList{}, &MachineImagePublication{}, &MachineImagePublicationList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

var AddToScheme = addKnown

func (in *MachineClass) DeepCopyObject() runtime.Object {
	out := new(MachineClass)
	deepCopy(in, out)
	return out
}
func (in *MachineClassList) DeepCopyObject() runtime.Object {
	out := new(MachineClassList)
	deepCopy(in, out)
	return out
}
func (in *MachineProfile) DeepCopyObject() runtime.Object {
	out := new(MachineProfile)
	deepCopy(in, out)
	return out
}
func (in *MachineProfileList) DeepCopyObject() runtime.Object {
	out := new(MachineProfileList)
	deepCopy(in, out)
	return out
}
func (in *MachineCapacity) DeepCopyObject() runtime.Object {
	out := new(MachineCapacity)
	deepCopy(in, out)
	return out
}
func (in *MachineCapacityList) DeepCopyObject() runtime.Object {
	out := new(MachineCapacityList)
	deepCopy(in, out)
	return out
}
func (in *Machine) DeepCopyObject() runtime.Object {
	out := new(Machine)
	deepCopy(in, out)
	return out
}
func (in *MachineList) DeepCopyObject() runtime.Object {
	out := new(MachineList)
	deepCopy(in, out)
	return out
}
func (in *MachineAllocation) DeepCopyObject() runtime.Object {
	out := new(MachineAllocation)
	deepCopy(in, out)
	return out
}
func (in *MachineAllocationList) DeepCopyObject() runtime.Object {
	out := new(MachineAllocationList)
	deepCopy(in, out)
	return out
}
func (in *Installation) DeepCopyObject() runtime.Object {
	out := new(Installation)
	deepCopy(in, out)
	return out
}
func (in *InstallationList) DeepCopyObject() runtime.Object {
	out := new(InstallationList)
	deepCopy(in, out)
	return out
}

func deepCopy[T any](in *T, out *T) { b, _ := json.Marshal(in); _ = json.Unmarshal(b, out) }

func (in *MachineImage) DeepCopyObject() runtime.Object {
	out := new(MachineImage)
	deepCopy(in, out)
	return out
}
func (in *MachineImageList) DeepCopyObject() runtime.Object {
	out := new(MachineImageList)
	deepCopy(in, out)
	return out
}
func (in *MachineImagePublication) DeepCopyObject() runtime.Object {
	out := new(MachineImagePublication)
	deepCopy(in, out)
	return out
}
func (in *MachineImagePublicationList) DeepCopyObject() runtime.Object {
	out := new(MachineImagePublicationList)
	deepCopy(in, out)
	return out
}
