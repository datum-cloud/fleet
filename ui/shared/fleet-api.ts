// Shared by ui/consumer and ui/provider. Keep this file free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either. Only the components in ui/shared/ui import packages.
//
// Wire shapes of metal.datumapis.com/v1alpha1, transcribed by hand from
// internal/api/v1alpha1/types.go and config/base/crd/metal.datumapis.com.yaml
// as of api/machine-allocation-model (#44), which renames MachineClaim to
// Machine and Machine to MachineCapacity. Fields
// keep the Go JSON names; `omitempty` fields are optional. Installation and
// MachineImage are in installation-api.ts.

import type { Condition } from './conditions';

// The resources moved from fleet.datumapis.com in #46; label, annotation and
// finalizer keys below still use the fleet.datumapis.com prefix.
export const METAL_API_GROUP = 'metal.datumapis.com';
export const METAL_API_VERSION = 'v1alpha1';

export interface ObjectMeta {
  name: string;
  namespace?: string;
  uid?: string;
  resourceVersion?: string;
  generation?: number;
  creationTimestamp?: string;
  /** Set while finalizers (such as Machine release) are still running. */
  deletionTimestamp?: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  // fieldsV1 is the server's field set, as nested `f:<field>` keys.
  managedFields?: { manager?: string; subresource?: string; fieldsV1?: Record<string, unknown> }[];
  finalizers?: string[];
}

export interface List<T> {
  items?: T[];
  metadata?: { continue?: string; resourceVersion?: string };
}

export interface LocalReference {
  name: string;
}

export interface TypedLocalReference {
  apiGroup: string;
  kind: string;
  name: string;
}

export interface TypedNamespacedReference extends TypedLocalReference {
  namespace: string;
}

export interface LabelSelector {
  matchLabels?: Record<string, string>;
  matchExpressions?: { key: string; operator: string; values?: string[] }[];
}

// ---- Observed hardware (MachineCapacity status and Machine allocatedHardware) ----
// A Machine's allocatedHardware carries no disks; its status.storage lists them.

export interface Hardware {
  firmware?: { bootMode?: string };
  cpu?: { architecture?: string; model?: string; sockets?: number; cores?: number; threads?: number };
  memory?: { capacity?: string };
  /** Omitted when empty, so an absent list does not prove there are no GPUs. */
  gpus?: { name: string; vendor?: string; model?: string; memory?: string }[];
  disks?: { name: string; capacity?: string; media?: string; interface?: string }[];
  interfaces?: { name: string; type?: string; speed?: string }[];
}

/** One drive of a Machine's server. Nothing on it names the physical drive. */
export interface MachineDrive {
  /** disk-0, disk-1 and so on; not for display. */
  name: string;
  sizeBytes?: number;
  type?: 'NVMe' | 'SSD' | 'HDD';
  /** The drive an install writes. At most one drive has it. */
  boot?: boolean;
  /** The drive's erase while a release erases the server. Progress, not proof. */
  erase?: DriveErase;
}

/** One drive's erase during a release, copied from the release wipe's progress. */
export interface DriveErase {
  state: 'Pending' | 'Erasing' | 'Erased' | 'Failed';
  /** Whole percent erased; unset while the drive verifies or reports none. */
  percent?: number;
  startedAt?: string;
  /** Set once the drive reads Erased. */
  erasedAt?: string;
}

/** The customer step of a release wipe. */
export type EraseStep = 'Preparing' | 'StartingEraser' | 'Erasing' | 'Verifying';

// ---- MachineClass (cluster-scoped, consumer projects only) ----

export interface ProfilePolicy {
  allowedProfiles?: LocalReference[];
  customProfiles?: { enabled?: boolean };
}

export interface AccessPolicy {
  consoleModes?: string[];
  powerControl?: boolean;
}

/**
 * A consumer project's published view of one provider MachineOffering. The
 * provider's publisher writes it; the spec only names the offering, and the
 * status carries what this project may acquire through it.
 */
export interface MachineClass {
  metadata: ObjectMeta;
  spec?: {
    source?: { publisherRef: TypedLocalReference; machineOfferingRef: LocalReference };
  };
  status?: {
    evaluatedRevision?: string;
    resolvedClass?: { profilePolicy?: ProfilePolicy; access?: AccessPolicy; locations?: { name: string }[] };
    /** SourceResolved. */
    conditions?: Condition[];
  };
}

// ---- provider.metal.datumapis.com (cluster-scoped, provider project only) ----
//
// Transcribed from internal/api/provider/v1alpha1/types.go and
// config/base/crd/provider.metal.datumapis.com.yaml.

export const PROVIDER_METAL_API_GROUP = 'provider.metal.datumapis.com';

/** The provider's definition of a class. It has no status. */
export interface MachineOffering {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta;
  spec: {
    profilePolicy: ProfilePolicy;
    access?: AccessPolicy;
    /** Fleet's supply selection; never published to a consumer. */
    capacity: { machineCapacities: { namespace: string; selector?: LabelSelector } };
  };
}

export type AssignmentProfileMode = 'AllSupported' | 'Selected';
export type AssignmentState = 'Active' | 'Suspended';

/** Grants one offering to an audience. The offering and the audience are immutable. */
export interface MachineOfferingAssignment {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta & { generateName?: string };
  spec: {
    machineOfferingRef: LocalReference;
    /** Omitted means AllSupported. Selected needs a nonempty list; AllSupported forbids one. */
    profiles?: { mode: AssignmentProfileMode; allowedProfiles?: LocalReference[] };
    /** Exactly one of the two. */
    audience: { entitledProjects?: { enabled: true }; projectRef?: LocalReference };
    state: AssignmentState;
  };
  status?: {
    observedGeneration?: number;
    delivery?: { eligibleProjects: number; publishedProjects: number };
    /** Accepted, Published and Revoked. */
    conditions?: Condition[];
  };
}

// ---- MachineProfile (cluster-scoped) ----

/** Exact CPU request: physical cores across sockets. No ranges. */
export interface CPURequirement {
  architecture: string;
  cores: number;
}

/** Exact installed RAM as a positive integer byte quantity, such as "32Gi". */
export interface MemoryRequirement {
  capacity: string;
}

/** Ranges remain for GPU, disk and interface requirements only. */
export interface Constraint {
  min?: number;
  max?: number;
  exact?: number;
}

/** Kubernetes quantities, such as "128Gi". */
export interface QuantityConstraint {
  min?: string;
  max?: string;
  exact?: string;
}

export interface MachineProfile {
  metadata: ObjectMeta;
  spec: {
    cpu: CPURequirement;
    memory: MemoryRequirement;
    gpus?: { count: Constraint; vendor?: string; models?: string[]; memoryPerDevice?: QuantityConstraint };
    disks?: { name: string; count: Constraint; capacity: QuantityConstraint; media?: string; interface?: string }[];
    interfaces?: { name: string; type?: string; speed?: QuantityConstraint }[];
  };
  status?: { conditions?: Condition[] };
}

// ---- MachineCapacity (namespaced, provider project only) ----

export type AllocationPolicy = 'Enabled' | 'Disabled';

/** What happens to a Machine bound through a reserved-only offering when the reservation is removed or moved. */
export type ReservationReleasePolicy = 'Retain' | 'Reclaim';

export interface HTTPSInstallTarget { bootInterface: string; targetDiskSerial: string }

export interface MachineCapacity {
  metadata: ObjectMeta;
  spec: {
    /** The DeviceClaim, the rack slot, the capacity belongs to. Required and immutable; the capacity is named after it. */
    deviceClaimRef: LocalReference;
    /** The attached Device. Absent means planned: no server yet. Set once, then never changed or cleared. Registration records the Device UID and version in annotations. */
    deviceRef?: LocalReference;
    /** The MachineProfile staff expect the slot's machine to satisfy; required while no Device is attached. */
    expectedMachineProfileRef?: LocalReference;
    /** YYYY-MM-DD, staff only; never shown to a consumer. */
    expectedDelivery?: string;
    /** Defaults to Disabled. */
    allocationPolicy: AllocationPolicy;
    cleaningPolicyRef: LocalReference;
    reclaimPolicy: 'Retain';
    /** The one consumer whose Machines may be allocated this server. */
    reservedFor?: { apiGroup?: string; kind: string; name: string };
    /** Defaults to Retain: the bound Machine keeps the server. Reclaim releases it from the Machine once the reservation no longer names its project. */
    reservationReleasePolicy?: ReservationReleasePolicy;
    /** The server already runs its project's workload: a reserved-only Machine of the project binds it with no hardware effect. The hardware is declared, not inspected. */
    adoption?: { hardware: Hardware };
    /** The Device interface customers' installations boot from and the serial of the disk they write. Attached capacity only; without it the server is assigned with no operating system install. */
    httpsInstall?: HTTPSInstallTarget;
  };
  status?: {
    hardware?: Hardware;
    /** Prepared, Healthy, Available and Delivered. */
    conditions?: Condition[];
  };
}

// ---- Machine (namespaced, consumer project) ----

export type PowerState = 'On' | 'Off';

export interface NetworkInterfaceRequest {
  name: string;
  network: { namespace?: string; name: string };
  ipFamilies?: ('IPv4' | 'IPv6')[];
  addresses?: { classRef: LocalReference }[];
  reclaimPolicy?: 'Delete' | 'Retain';
}

export interface NetworkInterfaceStatus {
  name: string;
  network: TypedNamespacedReference;
  macAddress?: string;
  mtu?: number;
  addresses?: { address: string; family: string; gateway?: string; primary?: boolean }[];
  externalAddresses?: { address: string; family: string; classRef: LocalReference }[];
  routes?: { destination: string; gateway?: string }[];
  dns?: { servers?: string[]; searchDomains?: string[] };
  conditions?: Condition[];
}

/**
 * Controller-maintained snapshot of the exact CPU and memory resolved from the
 * Machine's MachineProfile. Absent until resolved (see the RequestResolved
 * condition) and pinned afterwards: profile changes never rewrite it.
 */
export interface RequestedHardware {
  cpu: CPURequirement;
  memory: MemoryRequirement;
  source: {
    machineGeneration: number;
    profileRef: LocalReference;
    profileGeneration: number;
    /** "sha256:<hex>" over the complete resolved profile spec. */
    profileDigest: string;
  };
}

export interface Machine {
  metadata: ObjectMeta;
  spec: {
    machineClassRef: LocalReference;
    machineProfileRef: LocalReference;
    locationRef: LocalReference;
    initialInstallationRef?: LocalReference;
    networkInterfaces?: NetworkInterfaceRequest[];
    /** Unset leaves the server's power unmanaged. */
    powerState?: PowerState;
    /** Each new value asks for one restart of the server. */
    restartRequest?: string;
  };
  status?: {
    /** Free-form; the controllers write Pending and Ready so far. */
    phase?: string;
    placement?: { locationRef: LocalReference };
    acceptedProfileRef?: LocalReference;
    /** What was asked for; independent of allocation. */
    requestedHardware?: RequestedHardware;
    /** What was actually assigned; absent until bound. */
    allocatedHardware?: { observedAt?: string; hardware: Hardware };
    /** One row per drive of the allocation's drive manifest; absent without one. */
    storage?: { drives: MachineDrive[] };
    /** How a deleted Machine's release stands; erase is absent unless an erase reports a step. */
    release?: { erase?: { step: EraseStep } };
    currentInstallationRef?: LocalReference;
    /** What is on the disk, and the install that waits or runs. Absent while the Machine holds no server. */
    operatingSystem?: MachineOperatingSystem;
    /**
     * The server's own addresses, from the provider's inventory: primary
     * first, then IPv4 before IPv6. Absent while the Machine holds no server.
     */
    addresses?: MachineAddress[];
    network?: { revision?: string; interfaces?: NetworkInterfaceStatus[] };
    /**
     * The server's power. A reading older than ten minutes keeps its state but
     * counts as no reading; pendingSince is when the setting started to differ.
     */
    power?: {
      state: PowerState | 'Unknown';
      observedAt?: string;
      pendingSince?: string;
      bootOverride?: { enabled: 'Disabled' | 'Once' | 'Continuous'; target?: string };
    };
    /** RequestResolved, Accepted, Bound, NetworkReady and Ready. */
    conditions?: Condition[];
  };
}

export type AddressFamily = 'IPv4' | 'IPv6';

/** One Machine status.addresses entry: a bare IP and its prefix length. */
export interface MachineAddress {
  address: string;
  prefixLength: number;
  family: AddressFamily;
  primary?: boolean;
}

/** One Device spec.addresses entry: an address in CIDR form, on an interface when recorded. */
export interface DeviceAddress {
  address: string;
  family: AddressFamily;
  interface?: string;
  primary?: boolean;
}

/** An image as the catalog labelled it when the install was admitted. */
export interface MachineOSImage {
  name: string;
  displayName?: string;
  buildDate?: string;
}

/** Machine status.operatingSystem. The OS projector is its only writer. */
export interface MachineOperatingSystem {
  state:
    | 'NotInstalled'
    | 'ExistingSystem'
    | 'Waiting'
    | 'Installing'
    | 'Reinstalling'
    | 'Installed'
    | 'Unknown'
    | 'Erasing'
    | (string & {});
  /** The last OS an install proved on the disk. */
  current?: { installationRef: LocalReference; image?: MachineOSImage; installedAt?: string };
  /** The install that waits or runs. */
  attempt?: { installationRef: LocalReference; image?: MachineOSImage };
  /** The newest attempt after current that ended without success and was not cancelled. A marker, never a state. */
  lastFailure?: { installationRef: LocalReference; image?: MachineOSImage; outcome: string; endedAt?: string };
}

/** Held on a Machine until Fleet's release and cleanup complete. */
export const MACHINE_FINALIZER = 'fleet.datumapis.com/machine-protection';

// Physical inventory: fleet.datumapis.com/v1alpha1 DeviceClaim and Device,
// transcribed from internal/api/inventory/v1alpha1/types.go and
// config/components/inventory/crds/fleet.datumapis.com.yaml. Operators write
// both specs. DeviceClaim status is reserved; Device status is written only by
// BMC discovery, through the status subresource.

export const INVENTORY_API_GROUP = 'fleet.datumapis.com';
export const INVENTORY_API_VERSION = 'v1alpha1';

/** What a Device is deployed as, or what a hardware model is built as. */
export type DeviceFunction = 'server' | 'network' | 'power' | 'passive';

export interface DeviceClaim {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta;
  spec: {
    /** The planned hardware model: a DeviceType in the claim's namespace. Its class says what the slot is for. */
    deviceTypeRef: LocalReference;
    expectedSerial?: string;
    lifecycle: 'Installation';
    displayName?: string;
    cableRefs?: LocalReference[];
    // ZeroU takes no rack units: it may record the face and, with it, the side seen from that face.
    placement: { scope: 'Facility' | 'RackMembership' | 'RackUnits' | 'ZeroU'; facilityRef?: LocalReference; rackRef?: LocalReference; position?: number; height?: number; face?: RackFace; side?: RackSide };
  };
}

export interface Device {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta;
  spec: {
    reportedPlacement?: ReportedPlacement;
    deviceTypeRef?: LocalReference;
    claimRef: LocalReference;
    // unidentified records deliberately that no serial or system UUID exists;
    // it excludes both and requires unidentifiedReason.
    identity: { manufacturer?: string; model: string; serial?: string; systemUUID?: string; unidentified?: boolean; unidentifiedReason?: string };
    assetTag?: string;
    displayName?: string;
    modelShape?: ModelShape;
    providerHostRef?: ExternalReference;
    topologyAuthority?: 'Cable';
    components?: PhysicalComponent[];
    internalMappings?: { from: ComponentPosition; to: ComponentPosition }[];
    serviceAssociations?: { serviceRef: ExternalReference; componentID: string }[];
    bmc?: { endpoint: string };
    interfaces?: { name: string; macAddress?: string }[];
    /** The server's addresses as the provider's inventory records them. */
    addresses?: DeviceAddress[];
    unmappedMACAddresses?: string[];
    // lifecycle defaults to Active. Active and Decommissioning move between
    // each other, Decommissioning moves to Retired, and Retired is terminal.
    lifecycle?: DeviceLifecycle;
    /** A workload Fleet did not install. Any state but Ended counts as running. */
    externalWorkload?: { state: 'Running' | 'Ended'; revision: number; reason: string; reference?: string };
    /** What this box is deployed as; unset means its DeviceType's class decides. */
    function?: DeviceFunction;
  };
  status?: DeviceStatus;
}

/** What read-only BMC discovery observed. spec.identity stays authoritative. */
export interface DeviceStatus {
  observedGeneration?: number;
  /** A failed attempt never clears it: each observation keeps its own time and endpoint. */
  discovery?: DeviceDiscovery;
  /** Reachable, Authenticated, Discovered, IdentityMatched and PublicKeyUnique. */
  conditions?: Condition[];
}

export interface DeviceDiscovery {
  lastAttemptAt?: string;
  lastAttemptEndpoint?: string;
  tls?: ObservedTLS;
  serviceRoot?: ObservedServiceRoot;
  inventory?: ObservedInventory;
}

export interface ObservedTLS {
  observedAt: string;
  endpoint: string;
  /** Lowercase hex SHA-256 of the leaf public key. */
  publicKeySHA256: string;
  notAfter?: string;
  selfSigned?: boolean;
}

export interface ObservedServiceRoot {
  observedAt: string;
  endpoint: string;
  redfishVersion?: string;
  uuid?: string;
  vendor?: string;
  product?: string;
}

export interface ObservedInventory {
  observedAt: string;
  endpoint: string;
  managers?: ObservedManager[];
  systems?: ObservedSystem[];
}

export interface ObservedManager {
  id: string;
  model?: string;
  firmwareVersion?: string;
  networkInterfaces?: ObservedNetworkInterface[];
}

export interface ObservedSystem {
  storage?: { drives?: ObservedDrive[] };
  id: string;
  uuid?: string;
  manufacturer?: string;
  model?: string;
  serialNumber?: string;
  sku?: string;
  powerState?: string;
  networkInterfaces?: ObservedNetworkInterface[];
  /** The ComputerSystem.Reset types the BMC advertises, read but never invoked. */
  resetTypes?: string[];
  resetTypesObserved?: boolean;
  /** The System's processors as Redfish summarises them; cores and threads are totals across sockets. */
  processors?: { model?: string; sockets?: number; cores?: number; threads?: number };
  memoryMiB?: number;
}

export interface ObservedDrive {
  id: string;
  serialNumber?: string;
  model?: string;
  firmware?: string;
  protocol?: string;
  mediaType?: string;
  capacityBytes?: number;
  encryptionStatus?: string;
  inVolume?: boolean;
  /** The BMC lists the bay but reports no drive in it. */
  absent?: boolean;
}

export interface ObservedNetworkInterface {
  id: string;
  macAddress?: string;
  linkStatus?: string;
  speedMbps?: number;
}

/** What a server's own operating system last reported, named after its Device. Absent values are unknown. */
export interface DeviceHostReport {
  metadata: ObjectMeta;
  spec: {
    deviceRef: { name: string; uid: string };
    systemUUID: string;
    source: 'RunningOS' | 'BootImage';
    observedAt: string;
    networkPorts?: HostNetworkPort[];
  };
}

export interface HostNetworkPort {
  name: string;
  macAddress: string;
  pciAddress?: string;
  vendorID?: string;
  deviceID?: string;
  model?: string;
  driver?: string;
  firmware?: string;
  speedMbps?: number;
  linkUp?: boolean;
}

export type DeviceLifecycle = 'Active' | 'Decommissioning' | 'Retired';

export interface ReportedPlacement {
  revision: number;
  observedAt: string;
  reason: string;
  reference: string;
  facilityRef?: LocalReference;
  rackRef?: LocalReference;
  position?: number;
  height?: number;
  face?: RackFace;
  fullDepth?: boolean;
  // A zero-U side, seen from face. It needs rackRef and face and excludes unit geometry.
  side?: RackSide;
}

export interface ExternalReference { system: string; type: string; id: string }
export interface ComponentPosition { componentID: string; position: number }
export interface PhysicalComponent {
  id: string;
  name: string;
  type: 'NetworkPort' | 'PowerInlet' | 'PowerOutlet' | 'ConsolePort' | 'ConsoleServerPort' | 'FrontPort' | 'RearPort' | 'Module' | 'InventoryItem' | 'DeviceBay';
  connector?: string;
  positions?: number;
  serial?: string;
  assetTag?: string;
}
// The mounted rack face: the rack face the chassis front points toward.
export type RackFace = 'front' | 'rear';
// A side of the rack, left or right as seen from a rack face.
export type RackSide = 'left' | 'right';
// A side of the chassis itself, never of the rack. Unset means unknown.
export type ChassisFace = 'Front' | 'Rear';
// A DeviceType component template. A Device component inherits its face from
// the template whose id equals the component id.
export interface ComponentTemplate extends Omit<PhysicalComponent, 'serial' | 'assetTag'> {
  face?: ChassisFace;
  // Cells of one faceplate bank on the template's own face. Unset means its
  // position is not recorded.
  layout?: TemplateLayout;
}
// A nominal bank-grid position: 1-based row and column; span counts columns
// and is 1 when unset.
export interface TemplateLayout { bank: string; row: number; column: number; span?: number }
// Nominal cell size in millimetres, for module cells such as PSUs and bays.
export interface CellSize { width: number; height: number }
// One grid of cells on one chassis face. offset is the left edge as a
// fraction of the usable face width; on a face it is set on every bank or
// none, and with none the banks flow left to right in list order.
export interface FaceplateBank { id: string; face: ChassisFace; rows: number; columns: number; offset?: number; cellMM?: CellSize }
// DeviceType only. Unset means the layout is not recorded.
export interface Faceplate { banks: FaceplateBank[] }
// Nominal chassis width. Unset is unknown; drawings assume Full and say so.
export type ChassisWidth = 'Full' | 'Half';
export interface ModelShape { heightUnits?: number; fullDepth?: boolean; width?: ChassisWidth }
export interface CableEndpoint extends ComponentPosition {
  deviceRef?: LocalReference;
  powerFeedRef?: LocalReference;
  // Which strand of a breakout cable lands here, 1 to 8. Unset means the
  // cable occupies the whole position.
  breakoutLane?: number;
}
export interface PhysicalRecord {
  metadata: ObjectMeta;
  kind: 'Site' | 'Facility' | 'Rack' | 'Cable' | 'PowerFeed' | 'Manufacturer' | 'DeviceType';
  spec: {
    displayName: string;
    code?: string;
    canonicalName?: string;
    aliases?: string[];
    manufacturerRef?: LocalReference;
    model?: string;
    modelShape?: ModelShape;
    // DeviceType only. modelShape.fullDepth unset means depth unknown; a
    // Device's own value overrides it.
    componentTemplates?: ComponentTemplate[];
    faceplate?: Faceplate;
    // DeviceType only. What the model is built as; unset means nobody has said.
    class?: DeviceFunction;
    facilityRefs?: LocalReference[];
    identifiers?: { provider: string; type: 'PremisesCode' | 'PremisesAlias' | 'PremisesID'; value: string }[];
    facilityRef?: LocalReference;
    rackRef?: LocalReference;
    locationRef?: LocalReference;
    heightUnits?: number;
    medium?: string;
    lanes?: { id: string; a: CableEndpoint; b: CableEndpoint }[];
    supply?: { type: string; voltageV?: number; currentA?: number; phase?: string };
    terminations?: PhysicalComponent[];
    upstreamSources?: ExternalReference[];
  };
}

// Device custody and power operations: fleet.datumapis.com/v1alpha1
// DeviceCustody and DevicePowerOperation, transcribed from
// internal/api/operations/v1alpha1. The coordinator is the only writer of
// custody and of operation status; a requester writes an operation's spec
// once, at create. No spec holds an object UID: the Device incarnation is the
// LABEL_DEVICE_UID label on an operation and on custody, and custody names an
// operation by kind, name and the fence it was admitted at.

/** The Device incarnation an operation or custody record is for. */
export const LABEL_DEVICE_UID = 'fleet.datumapis.com/device-uid';
/** The incarnation of the allocation a recovery names. */
export const LABEL_ALLOCATION_UID = 'fleet.datumapis.com/allocation-uid';

export type CustodyHolderType = 'None' | 'Allocation' | 'Release' | 'Service' | 'Retired';
export type OperationPhase = 'Pending' | 'Admitted' | 'Dispatched' | 'Verifying' | 'Succeeded' | 'Failed' | 'Cancelled';

export interface OperationReference { kind: string; name: string }
export interface OperationCreator { username: string; uid?: string }

export interface DeviceCustody {
  metadata: ObjectMeta;
  spec: {
    deviceRef: { name: string };
    holder: { type: CustodyHolderType; allocationRef?: LocalReference; openGates?: string[] };
    fence: number;
    activeOperation?: OperationReference & { fence: number; phase: OperationPhase; admittedAt: string; deadline: string; creator: OperationCreator };
    /** `evidence` is a power operation's only when `kind` is DevicePowerOperation. */
    lastResult?: OperationReference & { fence: number; phase: OperationPhase; reason?: string; message?: string; finishedAt: string; evidence?: PowerEvidence };
    /** The same for operations that reach only the BMC, which leave lastResult standing. */
    lastBMCResult?: OperationReference & { fence: number; phase: OperationPhase; finishedAt: string };
    /** Set by the first allocation that held the server, and never removed. */
    held?: { allocation: string };
  };
}

/** One command; each value is the Redfish ComputerSystem.Reset type of the same name. */
export type PowerAction = 'On' | 'ForceOff' | 'ForceRestart' | 'PowerCycle' | 'GracefulRestart';
export type ObservedPowerState = 'On' | 'Off' | 'PoweringOn' | 'PoweringOff' | 'Paused';

/** Power result evidence. It never carries a credential or BMC response content. */
export interface PowerEvidence {
  requestSentAt?: string;
  power?: { before?: { state: ObservedPowerState; observedAt: string }; after?: { state: ObservedPowerState; observedAt: string } };
  resetEvidence?: 'LastResetTime' | 'ObservedOff';
}

export interface DevicePowerOperation {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta & { generateName?: string };
  spec: {
    creator: OperationCreator;
    deviceRef: { name: string };
    /** Exactly one: a staff serviceRequest, or the Metal provider's allocationRef. */
    authority: { serviceRequest?: { reason: string }; allocationRef?: LocalReference };
    action: PowerAction;
    /** Staff only: the server staff expect behind the BMC. */
    expectedSystemUUID?: string;
    /** Provider only. */
    machineGeneration?: number;
  };
  status?: {
    /** The fence custody admitted this object at, written before custody names it; a same-name object created later has none. */
    admission?: { fence: number };
    phase?: OperationPhase;
    reason?: string;
    message?: string;
    fence?: number;
    admittedAt?: string;
    deadline?: string;
    finishedAt?: string;
    evidence?: PowerEvidence;
  };
}

// DeviceWipeRequest: a staff request for a verified wipe of a free server
// (internal/api/operations/v1alpha1/wiperequest.go). It is a request, not an
// operation: custody never names it. The release controller decides it,
// records its acceptance before any effect, and creates up to three ordinary
// DeviceWipes named "<request>-wipe-<step>", each with spec.wipeRequest
// naming it.

export type WipeRequestPhase = 'Pending' | 'Wiping' | 'Succeeded' | 'Failed' | 'Cancelled';

/** One of a request's DeviceWipes: its name, step, the fence it may be admitted at, and how it ended. */
export interface RequestWipe { name: string; step: number; fence: number; phase?: OperationPhase; reason?: string }

export interface DeviceWipeRequest {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta & { generateName?: string };
  spec: {
    creator: OperationCreator;
    deviceRef: { name: string };
    /** Always a staff serviceRequest. */
    authority: { serviceRequest?: { reason: string }; allocationRef?: LocalReference };
    /** The server staff expect behind the BMC, lowercase. */
    expectedSystemUUID: string;
  };
  status?: {
    phase?: WipeRequestPhase;
    reason?: string;
    message?: string;
    acceptance?: { at: string; inputDigest: string; fence: number; pin: Record<string, unknown> };
    /** At most three. */
    wipes?: RequestWipe[];
    finishedAt?: string;
  };
}

// DeviceReleaseRecovery: a staff request to wipe and release a server whose
// release stopped, or that nothing releases
// (internal/api/operations/v1alpha1/recovery.go). The release controller
// decides it from live reads and records its acceptance before any effect.

export type RecoveryPhase = 'Pending' | 'Accepted' | 'Wiping' | 'Releasing' | 'Succeeded' | 'Failed' | 'Cancelled';

export interface DeviceReleaseRecovery {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta & { generateName?: string };
  spec: {
    creator: OperationCreator;
    deviceRef: { name: string };
    /** Always a staff serviceRequest. */
    authority: { serviceRequest?: { reason: string }; allocationRef?: LocalReference };
    /** The server staff expect behind the BMC, lowercase. */
    expectedSystemUUID: string;
    /** The allocation custody names or, when custody lost it, the Active one that names the server. */
    allocationRef: LocalReference;
    /** Custody's holder and fence as staff read them: the fence only rises, so a server that changed hands since is refused. */
    expectedHolder: CustodyHolderType;
    expectedFence: number;
  };
  status?: {
    phase?: RecoveryPhase;
    reason?: string;
    message?: string;
    acceptance?: { at: string; fence: number; [field: string]: unknown };
    wipes?: Omit<RequestWipe, 'fence'>[];
    finishedAt?: string;
  };
}
