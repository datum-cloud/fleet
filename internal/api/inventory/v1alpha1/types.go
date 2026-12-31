// Package v1alpha1 holds the observational physical inventory kinds in
// fleet.datumapis.com: Manufacturer, DeviceType, Site, Facility, Rack,
// PowerPanel, PowerFeed, Cable, DeviceClaim and Device. A DeviceClaim
// describes one planned installation by typed placement without accepting it.
//
// All are operator-written records. Registering a Device authorizes no
// hardware effect and creates or changes no MachineCapacity. Device status has
// one writer, read-only BMC discovery (internal/bmcdiscovery); every other
// kind's status is reserved and has no writer.
package v1alpha1

import (
	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var GroupVersion = schema.GroupVersion{Group: "fleet.datumapis.com", Version: "v1alpha1"}

// DeviceClaim records one typed observational installation.
type DeviceClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceClaimSpec   `json:"spec"`
	Status            DeviceClaimStatus `json:"status,omitempty"`
}

type DeviceClaimSpec struct {
	DisplayName string `json:"displayName,omitempty"`
	// Lifecycle is required and is always ClaimInstallation.
	Lifecycle string           `json:"lifecycle"`
	CableRefs []LocalReference `json:"cableRefs,omitempty"`
	// DeviceTypeRef is the planned hardware model: a DeviceType in the
	// claim's namespace. It is required. What the model is for, its class,
	// comes from the DeviceType. Registration admission refuses a create, or
	// an update that changes it, when the DeviceType does not exist or a
	// RackUnits placement's height differs from the model's recorded height.
	DeviceTypeRef LocalReference `json:"deviceTypeRef"`
	// ExpectedSerial is the serial number of the planned unit. It is usually
	// unknown at plan time and is optional.
	ExpectedSerial string    `json:"expectedSerial,omitempty"`
	Placement      Placement `json:"placement"`
}

// ClaimInstallation is the only DeviceClaim lifecycle.
const ClaimInstallation = "Installation"

// Placement is the typed installation scope. Facility scope names a
// FacilityRef; the rack scopes name a RackRef. RackMembership is in the rack
// with no position. RackUnits also needs Position, Height and Face. ZeroU is
// equipment that takes no rack units, such as a vertical PDU: it forbids
// Position and Height and may record Face and Side. Placement is immutable.
type Placement struct {
	Scope       string          `json:"scope"`
	FacilityRef *LocalReference `json:"facilityRef,omitempty"`
	RackRef     *LocalReference `json:"rackRef,omitempty"`
	Position    int32           `json:"position,omitempty"`
	Height      int32           `json:"height,omitempty"`
	// Face is the mounted rack face: the rack face the chassis front points
	// toward. See ReportedPlacement.Face. For ZeroU it is the face whose
	// side channel holds the equipment.
	Face string `json:"face,omitempty"`
	// Side is the rack side, left or right as seen from Face, that holds
	// ZeroU equipment. Only ZeroU takes it, and it needs Face: a side means
	// nothing without the face it is seen from.
	Side RackSide `json:"side,omitempty"`
}

// Placement scopes.
const (
	PlacementFacility       = "Facility"
	PlacementRackMembership = "RackMembership"
	PlacementRackUnits      = "RackUnits"
	PlacementZeroU          = "ZeroU"
)

// RackSide is the side of a rack, left or right as seen from a rack face.
type RackSide string

const (
	RackSideLeft  RackSide = "left"
	RackSideRight RackSide = "right"
)

// DeviceClaimStatus is reserved for verifiers. Nothing writes it yet.
type DeviceClaimStatus struct{}

// Device is one actual asset, created by the registrar when detected hardware
// is bound to a claim. Its identity and claim binding are immutable: a hardware
// swap is a new Device.
type Device struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceSpec   `json:"spec"`
	Status            DeviceStatus `json:"status,omitempty"`
}

type DeviceSpec struct {
	DeviceTypeRef       *LocalReference      `json:"deviceTypeRef,omitempty"`
	ReportedPlacement   *ReportedPlacement   `json:"reportedPlacement,omitempty"`
	DisplayName         string               `json:"displayName,omitempty"`
	ModelShape          *ModelShape          `json:"modelShape,omitempty"`
	AssetTag            string               `json:"assetTag,omitempty"`
	ProviderHostRef     *ExternalReference   `json:"providerHostRef,omitempty"`
	Components          []InstalledComponent `json:"components,omitempty"`
	InternalMappings    []InternalMapping    `json:"internalMappings,omitempty"`
	ServiceAssociations []ServiceAssociation `json:"serviceAssociations,omitempty"`
	TopologyAuthority   string               `json:"topologyAuthority,omitempty"`
	ClaimRef            LocalReference       `json:"claimRef"`
	Identity            DeviceIdentity       `json:"identity"`
	BMC                 *BMC                 `json:"bmc,omitempty"`
	Interfaces          []Interface          `json:"interfaces,omitempty"`
	// UnmappedMACAddresses are MACs detected on the asset that the registrar
	// could not attribute to a named interface.
	UnmappedMACAddresses []string `json:"unmappedMACAddresses,omitempty"`
	// Addresses are the server's host IP addresses as the inventory source,
	// such as NetBox, records them. The importer is their only writer, and
	// they change when the source changes: unlike identity they are not
	// evidence of the hardware. Fleet copies them onto the status of the
	// Machine bound to this Device. At most 32, each address once, and at
	// most one primary per family.
	Addresses []DeviceAddress `json:"addresses,omitempty"`
	// Lifecycle is the asset's service state. The CRD defaults it to Active and
	// allows Active and Decommissioning to move between each other and
	// Decommissioning to move to Retired, which is terminal. Only an Active
	// Device can back new capacity.
	Lifecycle DeviceLifecycle `json:"lifecycle,omitempty"`
	// Function is what this box is deployed as: server, network, power or
	// passive. It is optional and mutable.
	//
	// Unset means the device is deployed as its DeviceType's class. Set it
	// only when this box is used differently from its model, such as an
	// appliance model deployed as a router in one rack and a compute host in
	// the next.
	//
	// A Device with no function whose DeviceType has no class, or that names
	// no DeviceType, has no function at all. Consumers such as the capacity
	// registration picker must treat it as not offerable (see IsServer).
	// Read the effective function with FunctionOf, never this field or the
	// class alone. It is a field selector.
	Function DeviceFunction `json:"function,omitempty"`
	// ExternalWorkload records that the server runs, or ran, a workload Fleet
	// did not install, such as a node of a running cluster. While it is
	// Running, Fleet refuses staff operations on the server and gives it to
	// no customer, except by adoption. Once set it cannot be removed, only
	// moved to Ended.
	ExternalWorkload *ExternalWorkload `json:"externalWorkload,omitempty"`
}

// ExternalWorkload is a staff statement about a workload Fleet did not
// install. Fleet never sets it and never checks it against the server.
type ExternalWorkload struct {
	State ExternalWorkloadState `json:"state"`
	// Revision starts at 1 and rises by one with every change.
	Revision int32 `json:"revision"`
	// Reason says why the state holds.
	Reason string `json:"reason"`
	// Reference optionally names the evidence, such as a ticket.
	Reference string `json:"reference,omitempty"`
}

// ExternalWorkloadState is whether the workload still runs.
type ExternalWorkloadState string

const (
	ExternalWorkloadRunning ExternalWorkloadState = "Running"
	ExternalWorkloadEnded   ExternalWorkloadState = "Ended"
)

// RunsExternalWorkload reports whether staff recorded that the Device runs a
// workload Fleet did not install. Any recorded state but Ended counts as
// running.
func RunsExternalWorkload(device *Device) bool {
	return device.Spec.ExternalWorkload != nil && device.Spec.ExternalWorkload.State != ExternalWorkloadEnded
}

// DeviceFunction is one of the four kinds of rack equipment. It is the value
// of both DeviceType.spec.class, what kind of hardware a model is, and
// Device.spec.function, what one box is deployed as.
type DeviceFunction string

const (
	// DeviceFunctionServer is a host Fleet can qualify and sell, with or
	// without a BMC recorded yet.
	DeviceFunctionServer DeviceFunction = "server"
	// DeviceFunctionNetwork is a switch, router, firewall or console server.
	DeviceFunctionNetwork DeviceFunction = "network"
	// DeviceFunctionPower is a PDU, ATS or other power distribution unit.
	DeviceFunctionPower DeviceFunction = "power"
	// DeviceFunctionPassive is unpowered rack equipment: a patch panel, cable
	// manager or blanking panel.
	DeviceFunctionPassive DeviceFunction = "passive"
)

// DeviceLifecycle is the service state of a Device.
type DeviceLifecycle string

const (
	DeviceActive          DeviceLifecycle = "Active"
	DeviceDecommissioning DeviceLifecycle = "Decommissioning"
	DeviceRetired         DeviceLifecycle = "Retired"
)

// FunctionOf returns the Device's effective function: its own spec.function
// when set, else the class of the DeviceType its deviceTypeRef names, else
// none. Every consumer that asks what a box does (the capacity registration
// picker, the Servers list's "is this a server" test, facility card counts)
// must read this, never DeviceType.spec.class directly: two boxes of one
// model can be deployed differently.
//
// deviceType is the DeviceType the caller read for the Device's reference; it
// may be nil when the Device sets its own function. A nil or differently
// named DeviceType contributes no class rather than another model's.
func FunctionOf(device *Device, deviceType *DeviceType) DeviceFunction {
	if device == nil {
		return ""
	}
	if device.Spec.Function != "" {
		return device.Spec.Function
	}
	if device.Spec.DeviceTypeRef == nil || deviceType == nil ||
		deviceType.Name != device.Spec.DeviceTypeRef.Name || deviceType.Namespace != device.Namespace {
		return ""
	}
	return deviceType.Spec.Class
}

// IsServer reports whether the Device's effective function (FunctionOf) is
// server. It is the test the capacity registration picker and the Servers
// list's "is this a server" check must use. A Device with no effective
// function, because it sets no function and its DeviceType has no class or
// was not read, is not a server and is not offerable as capacity: an unknown
// deployment is never assumed to be compute.
func IsServer(device *Device, deviceType *DeviceType) bool {
	return FunctionOf(device, deviceType) == DeviceFunctionServer
}

// LifecycleOf returns the Device's lifecycle, treating an unset value as
// Active, which is the CRD default.
func LifecycleOf(device *Device) DeviceLifecycle {
	if device.Spec.Lifecycle == "" {
		return DeviceActive
	}
	return device.Spec.Lifecycle
}

type ReportedPlacement struct {
	Revision   int32       `json:"revision"`
	ObservedAt metav1.Time `json:"observedAt"`
	// Reason and Reference explain and evidence the report. Both are required.
	Reason      string          `json:"reason"`
	Reference   string          `json:"reference"`
	FacilityRef *LocalReference `json:"facilityRef,omitempty"`
	RackRef     *LocalReference `json:"rackRef,omitempty"`
	Position    *float64        `json:"position,omitempty"`
	Height      *float64        `json:"height,omitempty"`
	// Face is the mounted rack face, front or rear: the rack face the
	// chassis front points toward, as NetBox records it. A half-depth device
	// sits on that face's rails and occupies only that face; a full-depth
	// device occupies both faces. A switch mounted reversed, with its ports
	// toward the rack rear, has face rear when its ports are on the chassis
	// front. A chassis-relative component face maps to a rack face through
	// this value: Front lands on Face, Rear on the opposite face.
	Face string `json:"face,omitempty"`
	// FullDepth is the reported depth for this installation. When unset,
	// readers fall back to the Device's and then the DeviceType's model
	// shape. A depth still unknown is counted as full depth for occupancy
	// and conflicts only, and is labelled unknown; it is never defaulted.
	FullDepth *bool `json:"fullDepth,omitempty"`
	// Side reports zero-U equipment, such as a vertical PDU, on the left or
	// right side of the rack as seen from Face. It needs RackRef and Face and
	// excludes Position, Height and FullDepth.
	Side RackSide `json:"side,omitempty"`
}

type LocalReference struct {
	Name string `json:"name"`
}

// DeviceIdentity is the detected chassis identity. Serial and SystemUUID are
// matching evidence, not authenticators. A Device carries at least one of
// them, or sets Unidentified with neither.
type DeviceIdentity struct {
	Manufacturer string `json:"manufacturer,omitempty"`
	Model        string `json:"model"`
	Serial       string `json:"serial,omitempty"`
	// SystemUUID is the SMBIOS system UUID in lowercase canonical form.
	SystemUUID string `json:"systemUUID,omitempty"`
	// Unidentified records deliberately that the equipment has no serial or
	// system UUID on record, such as a patch panel. It may only be true, needs
	// UnidentifiedReason, and excludes Serial and SystemUUID. Like the rest of
	// identity it is immutable: recording a serial later is a new Device. An
	// unidentified Device cannot back MachineCapacity.
	Unidentified       bool   `json:"unidentified,omitempty"`
	UnidentifiedReason string `json:"unidentifiedReason,omitempty"`
}

// BMC records where the management controller was reached: https://IPv4:port,
// the only form discovery contacts. Every inventory viewer can read it, so it
// carries no credentials, path, query, or fragment.
type BMC struct {
	Endpoint string `json:"endpoint"`
}

// Interface names a detected network interface and its MAC address. Cable
// records carry what it connects to.
type Interface struct {
	Name       string `json:"name"`
	MACAddress string `json:"macAddress,omitempty"`
}

// DeviceAddress is one host IP address the inventory source records for the
// server.
type DeviceAddress struct {
	// Address is the host address with its prefix, in canonical CIDR form,
	// e.g. 203.0.113.10/24. Host bits are allowed.
	Address string `json:"address"`
	// Family is IPv4 or IPv6, matching Address.
	Family string `json:"family"`
	// Interface is the source's name for the interface carrying the
	// address. It may be a bond or a VLAN, not necessarily one of
	// spec.interfaces. Optional.
	Interface string `json:"interface,omitempty"`
	// Primary marks the server's primary address of its family. At most
	// one per family.
	Primary bool `json:"primary,omitempty"`
}

// Address families of a DeviceAddress.
const (
	AddressFamilyIPv4 = "IPv4"
	AddressFamilyIPv6 = "IPv6"
)

// DeviceStatus is what read-only BMC discovery observed, and how it compares
// with spec. BMC discovery is its only writer, through the status subresource;
// it never writes spec. Observed identity here is evidence only: spec.identity
// stays the authoritative, immutable record, and a mismatch is reported as a
// condition, never corrected.
type DeviceStatus struct {
	// ObservedGeneration is the spec generation the conditions were computed
	// against.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// ObservedSpec records which spec the conditions at its generation were
	// computed against, so that a change to spec.addresses alone leaves them
	// current. See ConditionCurrent.
	ObservedSpec *ObservedSpec `json:"observedSpec,omitempty"`
	// Discovery holds the latest observations. A failed attempt never clears
	// them: each keeps its own time and endpoint.
	Discovery *DeviceDiscovery `json:"discovery,omitempty"`
	// Conditions are Reachable, Authenticated, Discovered, IdentityMatched,
	// PublicKeyUnique, ResetTypesRead and DocumentsRead.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Device status condition types and reasons.
const (
	ConditionReachable       = "Reachable"
	ConditionAuthenticated   = "Authenticated"
	ConditionDiscovered      = "Discovered"
	ConditionIdentityMatched = "IdentityMatched"
	ConditionPublicKeyUnique = "PublicKeyUnique"
	ConditionResetTypesRead  = "ResetTypesRead"
	ConditionDocumentsRead   = "DocumentsRead"
)

const ReasonStorageUnread = "StorageUnread"

// DeviceDiscovery is the retained BMC observation of a Device.
type DeviceDiscovery struct {
	// LastAttemptAt is when discovery last contacted the BMC.
	LastAttemptAt *metav1.Time `json:"lastAttemptAt,omitempty"`
	// LastAttemptEndpoint is the spec.bmc.endpoint of that attempt.
	LastAttemptEndpoint string `json:"lastAttemptEndpoint,omitempty"`
	// TLS is the certificate the BMC last presented in an unauthenticated
	// handshake.
	TLS *ObservedTLS `json:"tls,omitempty"`
	// ServiceRoot is the last anonymous read of /redfish/v1.
	ServiceRoot *ObservedServiceRoot `json:"serviceRoot,omitempty"`
	// Inventory is the last complete authenticated read.
	Inventory      *ObservedInventory `json:"inventory,omitempty"`
	LastCredential *CredentialAttempt `json:"lastCredential,omitempty"`
	// Power is the last power-only read, which discovery makes every few
	// minutes for a server whose custody names an allocation. A failed read
	// leaves it as it was.
	Power *ObservedPower `json:"power,omitempty"`
}

// ObservedPower is one power-only read of the Device's recorded System. It
// counts only from the current spec.bmc.endpoint and for the recorded
// system UUID.
type ObservedPower struct {
	State      string      `json:"state"`
	ObservedAt metav1.Time `json:"observedAt"`
	Endpoint   string      `json:"endpoint"`
	SystemUUID string      `json:"systemUUID"`
	// BootOverride is the System's boot override in the same read.
	BootOverride *ObservedBootOverride `json:"bootOverride,omitempty"`
}

// ObservedBootOverride is a System's BootSourceOverrideEnabled and
// BootSourceOverrideTarget, as read.
type ObservedBootOverride struct {
	Enabled string `json:"enabled"`
	Target  string `json:"target,omitempty"`
}

type CredentialAttempt struct {
	SentAt              metav1.Time `json:"sentAt"`
	Endpoint            string      `json:"endpoint"`
	SecretVersionSHA256 string      `json:"secretVersionSHA256"`
	Accepted            bool        `json:"accepted,omitempty"`
}

// ObservedTLS identifies the BMC's TLS key. PublicKeySHA256 is the value an
// operator verifies out of band and approves in the credential Secret.
type ObservedTLS struct {
	ObservedAt      metav1.Time  `json:"observedAt"`
	Endpoint        string       `json:"endpoint"`
	PublicKeySHA256 string       `json:"publicKeySHA256"`
	NotAfter        *metav1.Time `json:"notAfter,omitempty"`
	SelfSigned      bool         `json:"selfSigned,omitempty"`
}

// ObservedServiceRoot is the unauthenticated Redfish service root.
type ObservedServiceRoot struct {
	ObservedAt     metav1.Time `json:"observedAt"`
	Endpoint       string      `json:"endpoint"`
	RedfishVersion string      `json:"redfishVersion,omitempty"`
	UUID           string      `json:"uuid,omitempty"`
	Vendor         string      `json:"vendor,omitempty"`
	Product        string      `json:"product,omitempty"`
}

// ObservedInventory is one complete, authenticated, read-only inventory.
type ObservedInventory struct {
	ObservedAt metav1.Time       `json:"observedAt"`
	Endpoint   string            `json:"endpoint"`
	Managers   []ObservedManager `json:"managers,omitempty"`
	Systems    []ObservedSystem  `json:"systems,omitempty"`
}

// ObservedManager is one Redfish Manager, the BMC itself.
type ObservedManager struct {
	ID                string                     `json:"id"`
	Model             string                     `json:"model,omitempty"`
	FirmwareVersion   string                     `json:"firmwareVersion,omitempty"`
	NetworkInterfaces []ObservedNetworkInterface `json:"networkInterfaces,omitempty"`
}

// ObservedSystem is one Redfish ComputerSystem. PowerState is an observation
// only; discovery never changes power. ResetTypes are the ComputerSystem.Reset
// types the BMC advertises for the System, read but never invoked.
// ResetTypesObserved is true only when discovery read an advertised list of
// them, which may be empty; otherwise the offered types are unknown. Readers
// use it rather than whether ResetTypes is empty, which is not serialized.
type ObservedSystem struct {
	ID                 string                     `json:"id"`
	UUID               string                     `json:"uuid,omitempty"`
	Manufacturer       string                     `json:"manufacturer,omitempty"`
	Model              string                     `json:"model,omitempty"`
	SerialNumber       string                     `json:"serialNumber,omitempty"`
	SKU                string                     `json:"sku,omitempty"`
	PowerState         string                     `json:"powerState,omitempty"`
	NetworkInterfaces  []ObservedNetworkInterface `json:"networkInterfaces,omitempty"`
	ResetTypes         []string                   `json:"resetTypes,omitempty"`
	ResetTypesObserved bool                       `json:"resetTypesObserved,omitempty"`
	// BootOverride is the System's boot override, when the BMC reported one.
	BootOverride *ObservedBootOverride `json:"bootOverride,omitempty"`
	// Storage is the System's drives. Nil means the BMC reported no Storage
	// collection, which is unknown, not a verified empty list.
	Storage *ObservedStorage `json:"storage,omitempty"`
	// Processors is the System's processor summary. Nil means the BMC
	// reported none, which is unknown.
	Processors *ObservedProcessors `json:"processors,omitempty"`
	// MemoryMiB is the System's total memory in MiB. Zero means the BMC
	// reported none, which is unknown.
	MemoryMiB int64 `json:"memoryMiB,omitempty"`
}

// ObservedProcessors is a System's Redfish ProcessorSummary. A count of zero
// means the BMC did not report it.
type ObservedProcessors struct {
	Model   string `json:"model,omitempty"`
	Sockets int32  `json:"sockets,omitempty"`
	Cores   int32  `json:"cores,omitempty"`
	Threads int32  `json:"threads,omitempty"`
}

// ObservedStorage is every drive a System's Storage collection reports.
type ObservedStorage struct {
	Drives []ObservedDrive `json:"drives,omitempty"`
}

// ObservedDrive is one Redfish Drive. The serial number is an identity claim
// to match, not proof.
type ObservedDrive struct {
	ID            string `json:"id"`
	SerialNumber  string `json:"serialNumber,omitempty"`
	Model         string `json:"model,omitempty"`
	Firmware      string `json:"firmware,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
	MediaType     string `json:"mediaType,omitempty"`
	CapacityBytes int64  `json:"capacityBytes,omitempty"`
	// EncryptionStatus is what the BMC reports. It cannot tell always-on
	// encryption from encryption a customer enabled.
	EncryptionStatus string `json:"encryptionStatus,omitempty"`
	// InVolume means the drive backs a RAID volume, so the host does not
	// address it directly.
	InVolume bool `json:"inVolume,omitempty"`
	Absent   bool `json:"absent,omitempty"`
	// BehindRAIDController means discovery reads the drive as hidden from
	// the host, so only the BMC erases it: a Storage whose controller lists
	// a RAID type, or that offers an OEM CreateVolume action, and that holds
	// no volume, lists it under a HA-RAID storage enclosure. The controller's
	// passthrough mode is not read. A drive at any other path is not marked.
	BehindRAIDController bool `json:"behindRAIDController,omitempty"`
}

// ObservedNetworkInterface is one Redfish EthernetInterface.
type ObservedNetworkInterface struct {
	ID         string `json:"id"`
	MACAddress string `json:"macAddress,omitempty"`
	LinkStatus string `json:"linkStatus,omitempty"`
	SpeedMbps  int64  `json:"speedMbps,omitempty"`
}

type DeviceClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceClaim `json:"items"`
}

type DeviceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Device `json:"items"`
}

func addKnown(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &Manufacturer{}, &ManufacturerList{}, &DeviceType{}, &DeviceTypeList{})
	s.AddKnownTypes(GroupVersion, &Site{}, &SiteList{}, &DeviceClaim{}, &DeviceClaimList{}, &Device{}, &DeviceList{}, &Facility{}, &FacilityList{}, &Rack{}, &RackList{}, &Cable{}, &CableList{}, &PowerPanel{}, &PowerPanelList{}, &PowerFeed{}, &PowerFeedList{})
	s.AddKnownTypes(GroupVersion, &DeviceHostReport{}, &DeviceHostReportList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

var AddToScheme = addKnown

func (in *DeviceClaim) DeepCopyObject() runtime.Object {
	out := new(DeviceClaim)
	deepCopy(in, out)
	return out
}
func (in *DeviceClaimList) DeepCopyObject() runtime.Object {
	out := new(DeviceClaimList)
	deepCopy(in, out)
	return out
}
func (in *Device) DeepCopyObject() runtime.Object {
	out := new(Device)
	deepCopy(in, out)
	return out
}
func (in *DeviceList) DeepCopyObject() runtime.Object {
	out := new(DeviceList)
	deepCopy(in, out)
	return out
}

func deepCopy[T any](in *T, out *T) { b, _ := json.Marshal(in); _ = json.Unmarshal(b, out) }
