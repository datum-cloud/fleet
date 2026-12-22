// Shared by ui/consumer and ui/provider. Keep this directory free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either.
//
// One wording table for staff and customer pages (asset-clarity proposal §2,
// §3b "Same words on both sides", slice 8). Every entry names the staff word
// and the customer word side by side. A customer word is coarse: it never
// names a server, a pool, another tenant or a count (decision D17). `null`
// means customers never see that state at all.

import { findCondition, type Condition } from './conditions';

// ---- Server lifecycle: the nine stages ----

export type StageKey = 'planned' | 'received' | 'racked' | 'reachable' | 'qualified' | 'offered' | 'in-use' | 'releasing' | 'retired';

export interface StageWords {
  key: StageKey;
  staff: string;
  /** What the stage means, in one line, for help text and tooltips. */
  means: string;
  /**
   * Customers never see a server's stage. An offered server only adds to the
   * coarse availability word of its class and location (AVAILABILITY_WORDS).
   */
  customer: null;
}

/**
 * The nine stages in lifecycle order. A server is in exactly one. The server
 * summary API (internal/serverstatus) names the same stages; keep the two
 * lists in step.
 */
export const STAGES: readonly StageWords[] = [
  { key: 'planned', staff: 'Planned', means: 'A planned slot exists; no hardware is recorded.', customer: null },
  { key: 'received', staff: 'Received', means: 'A device with a serial or system UUID is recorded.', customer: null },
  { key: 'racked', staff: 'Racked', means: 'Placement and cables are recorded.', customer: null },
  { key: 'reachable', staff: 'Reachable', means: 'BMC discovery read the hardware and its key is approved.', customer: null },
  { key: 'qualified', staff: 'Qualified', means: 'Qualification passed under the current approved plan.', customer: null },
  { key: 'offered', staff: 'Offered', means: 'For sale, and an active offering draws from its pool.', customer: null },
  { key: 'in-use', staff: 'In use', means: 'An allocation is active.', customer: null },
  { key: 'releasing', staff: 'Releasing', means: 'The server is being taken back and wiped.', customer: null },
  { key: 'retired', staff: 'Retired', means: 'The device is retired.', customer: null },
];

// ---- Server health: separate from the stage ----

export type HealthKey = 'ok' | 'needs-action' | 'unknown';

/** Health is a staff word only; Unknown is never counted as OK or as failed. */
export const HEALTH_WORDS: Record<HealthKey, { staff: string; customer: null }> = {
  ok: { staff: 'OK', customer: null },
  'needs-action': { staff: 'Needs action', customer: null },
  unknown: { staff: 'Unknown', customer: null },
};

// ---- Availability: the customer's coarse word per class and location ----

/**
 * D17: customers see one of these per machine class and location, never a
 * count. Nothing computes it yet: the word will come from the server summary
 * and show on the Deploy dialog.
 */
export const AVAILABILITY_WORDS = ['Available', 'Limited', 'Waiting list'] as const;
export type AvailabilityWord = (typeof AVAILABILITY_WORDS)[number];

// ---- Machines: the customer's handle on one server ----

export type MachineWordKey =
  | 'pending'
  | 'waiting'
  | 'awaiting-delivery'
  | 'preparing'
  | 'ready'
  | 'allocated'
  | 'releasing'
  | 'release-unproven'
  | 'reclaimed'
  | 'rejected';

export interface MachineWords {
  /** The word on staff pages, before any detail ("Waiting for capacity · 0 free of 2"). */
  staff: string;
  /** The word on customer pages. Staff pages show it beside theirs. */
  customer: string;
}

export const MACHINE_WORDS: Record<MachineWordKey, MachineWords> = {
  pending: { staff: 'Pending', customer: 'Pending' },
  waiting: { staff: 'Waiting for capacity', customer: 'Waiting for capacity' },
  // A server reserved for the project is planned and not delivered yet. Never
  // ready, never an error; no delivery date is ever shown to the customer.
  'awaiting-delivery': { staff: 'Awaiting delivery', customer: 'Awaiting delivery' },
  preparing: { staff: 'Preparing', customer: 'Preparing' },
  ready: { staff: 'Ready', customer: 'Ready' },
  // Fleet bound the server without installing or powering it (Ready reason
  // AllocationOnly). The customer's machine is handed over; the power the
  // customer pages show beside it is the observed one.
  allocated: { staff: 'Allocated, not provisioned', customer: 'Ready' },
  releasing: { staff: 'Releasing', customer: 'Releasing' },
  // Fleet could not show the server was clean; that stays a staff detail.
  'release-unproven': { staff: 'Release not confirmed', customer: 'Releasing' },
  reclaimed: { staff: 'Taken back', customer: 'Taken back' },
  rejected: { staff: 'Rejected', customer: 'Rejected' },
};

/** The reason Fleet writes on Bound while the project's reserved server has not been delivered. */
export const AWAITING_DELIVERY_REASON = 'AwaitingDelivery';

/** The reason Fleet writes on Bound and Ready once the provider takes a Machine's server back. */
export const RECLAIMED_REASON = 'ReclaimedByProvider';

/**
 * The Machine's Bound or Ready condition that says its server was taken back,
 * if one does: any status but True. A Machine bound again (Bound True) is not
 * taken back, whatever a stale Ready still says.
 */
export function reclaimedCondition(conditions: Condition[]): Condition | undefined {
  if (findCondition(conditions, 'Bound')?.status === 'True') return undefined;
  return ['Bound', 'Ready']
    .map((type) => findCondition(conditions, type))
    .find((c) => c && c.status !== 'True' && c.reason === RECLAIMED_REASON);
}

/**
 * Which machine word a Machine's own conditions call for. Both plugins call
 * this, so a phase reads the same on staff and customer pages. Only an
 * explicit True moves a Machine forward; a deleted Machine stays listed,
 * held by Fleet's finalizer, until release and cleanup complete.
 */
export function machineWordKey(conditions: Condition[], deleting = false): MachineWordKey {
  const ready = findCondition(conditions, 'Ready');
  if (deleting) return ready?.reason === 'ReleaseUnproven' ? 'release-unproven' : 'releasing';
  // Final: a Machine whose server was taken back is never bound again.
  if (reclaimedCondition(conditions)) return 'reclaimed';
  const accepted = findCondition(conditions, 'Accepted');
  if (accepted?.status === 'False') return 'rejected';
  if (ready?.status === 'True') return 'ready';
  if (findCondition(conditions, 'Bound')?.status === 'True') return ready?.reason === 'AllocationOnly' ? 'allocated' : 'preparing';
  if (accepted?.status !== 'True') return 'pending';
  return findCondition(conditions, 'Bound')?.reason === AWAITING_DELIVERY_REASON ? 'awaiting-delivery' : 'waiting';
}

// ---- Power: observed and requested ----

export type PowerWordKey = 'On' | 'Off' | 'Unknown';

/**
 * Power words, keyed by the state Fleet writes in a Machine's
 * spec.powerState (requested) and status.power.state (observed).
 */
export const POWER_WORDS: Record<PowerWordKey, MachineWords> = {
  On: { staff: 'On', customer: 'On' },
  Off: { staff: 'Off', customer: 'Off' },
  Unknown: { staff: 'Unknown', customer: 'Unknown' },
};

/**
 * Where a power request stands when the requested and reported power do not
 * simply agree. `pending` is the normal wait while a server changes state;
 * `unknown` is a server whose power Fleet cannot read right now; `failed` is
 * a request Fleet reports as failed. Only `failed` tells the customer to ask
 * again: Fleet never repeats a failed request for the same Machine
 * generation, so asking again means choosing a power state.
 */
export type PowerRequestKey = 'pending' | 'unknown' | 'failed';

export interface PowerRequestWords extends MachineWords {
  /** One or two sentences for the customer's machine page and power dialog. */
  sentence: string;
}

export const POWER_REQUEST_WORDS: Record<PowerRequestKey, PowerRequestWords> = {
  pending: {
    staff: 'Power change pending',
    customer: 'Power change pending',
    sentence: "The server hasn't reported the requested power yet. This is normal while it changes state.",
  },
  unknown: {
    staff: 'Power state unknown',
    customer: 'Power state unknown',
    sentence: "Fleet can't read the server's power right now, so it can't say whether the server is on or off.",
  },
  failed: {
    staff: 'Power request failed',
    customer: 'Power request failed',
    sentence: "The last power request failed, and Fleet doesn't repeat it. Choose Power on or Power off to ask again.",
  },
};

// ---- Machine progress: the customer's steps ----

/**
 * The steps a customer's machine page shows, keyed by the Machine condition
 * behind each. `Installed` is not a condition: the page derives it from the
 * Ready condition, and shows it only for a Machine that installs an OS.
 */
export type MachineStepKey = 'Accepted' | 'Bound' | 'NetworkReady' | 'Installed' | 'Ready';

export const MACHINE_STEP_WORDS: Record<MachineStepKey, MachineWords> = {
  Accepted: { staff: 'Accepted', customer: 'Accepted' },
  Bound: { staff: 'Server assigned', customer: 'Server assigned' },
  NetworkReady: { staff: 'Network', customer: 'Network' },
  Installed: { staff: 'Installing OS', customer: 'Installing OS' },
  Ready: { staff: 'Ready', customer: 'Ready' },
};

/** What a step says when its reason has no word of its own. */
export const STEP_STATE_WORDS: Record<'done' | 'current' | 'failed', MachineWords> = {
  done: { staff: 'Done', customer: 'Done' },
  current: { staff: 'In progress', customer: 'In progress' },
  failed: { staff: 'Not accepted', customer: 'Not accepted' },
};

// ---- Reasons Fleet writes on a Machine ----

export interface ReasonWords {
  /** Staff: a short label and one sentence. */
  staff?: { label: string; sentence: string };
  /**
   * Customer: a short word. Absent when the reason has no customer word, and
   * the customer page shows its phase word instead.
   */
  customer?: string;
}

/**
 * Plain words for the reasons Fleet writes on a Machine
 * (internal/staging/handler.go, internal/requestedhardware,
 * internal/allocation/network.go). Condition messages are written for
 * operators and can describe other tenants' capacity, so customer pages show
 * only the customer word, never a message.
 */
export const REASON_WORDS: Record<string, ReasonWords> = {
  // Request and access
  SyntheticFixtureAccepted: { customer: 'Accepted' },
  AccessNotGranted: { staff: { label: 'Not granted', sentence: 'No active access grant gives this project the offering or hardware profile.' } },
  AuthorizationUnavailable: { customer: "Couldn't check access" },
  InitialInstallationUnsupported: { customer: 'Initial installation not supported' },
  QuotaPending: { customer: 'Checking quota' },
  QuotaDenied: { customer: 'Over quota' },
  DependenciesPending: { customer: 'In progress' },
  // Publication
  MachineClassPending: { staff: { label: 'Offering not published yet', sentence: "The offering is not published to the project's machine classes yet." } },
  MachineProfilePending: { staff: { label: 'Hardware profile not published yet', sentence: 'The hardware profile is not published to the project yet.' } },
  SourceMachineProfilePending: { staff: { label: 'Hardware profile not published yet', sentence: "The provider's hardware profile behind it is not published yet." } },
  PublicationPending: { staff: { label: 'Publishing', sentence: 'The offering is being published to the project.' } },
  PublicationDrift: { staff: { label: 'Machine class out of date', sentence: "The project's copy of the offering differs from the provider's." } },
  UnresolvedPublication: { staff: { label: 'Machine class unreadable', sentence: "Fleet could not match the project's offering to the provider's." } },
  // Hardware profile
  RequestedHardwareConflict: { staff: { label: 'Hardware request changed', sentence: 'The hardware the Machine asks for changed after it was accepted.' } },
  ProfileNotAllowed: { customer: 'Hardware profile not offered' },
  ProfileNotFound: { customer: 'Hardware profile not offered' },
  ProfileUnsupported: { customer: 'Hardware profile not offered' },
  ProfileInvalid: {
    staff: { label: 'Hardware profile invalid', sentence: 'The hardware profile the Machine asks for does not name exact hardware.' },
    customer: 'Hardware profile not offered',
  },
  ProfileDeleting: { staff: { label: 'Hardware profile being deleted', sentence: 'The hardware profile the Machine asks for is being deleted.' } },
  // Capacity and custody
  InsufficientCapacity: {
    staff: { label: MACHINE_WORDS.waiting.staff, sentence: 'No free server fits the request.' },
    customer: MACHINE_WORDS.waiting.customer,
  },
  [AWAITING_DELIVERY_REASON]: {
    staff: { label: MACHINE_WORDS['awaiting-delivery'].staff, sentence: 'A server reserved for the project is planned and not delivered yet.' },
    customer: MACHINE_WORDS['awaiting-delivery'].customer,
  },
  ExclusiveBinding: { customer: 'Dedicated to you' },
  MachineAllocationCommitted: { customer: 'Dedicated to you' },
  CustodyLost: { staff: { label: 'Server custody lost', sentence: 'Fleet no longer holds the server this Machine was given.' } },
  [RECLAIMED_REASON]: {
    staff: { label: MACHINE_WORDS.reclaimed.staff, sentence: "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again." },
    customer: MACHINE_WORDS.reclaimed.customer,
  },
  CleanupBlocked: { customer: 'Release delayed' },
  // Network
  NoAttachmentsRequired: { customer: 'No network requested' },
  AttachmentsVerified: { customer: 'Connected' },
  NetworkPending: {
    staff: { label: 'Network pending', sentence: 'The network attachment is being programmed.' },
    customer: 'Connecting',
  },
  NetworkNotAvailableInLocation: { customer: 'Network not offered here' },
  AddressFamilyNotCarried: { customer: 'Address type not offered' },
  NetworkAttachmentUnsupported: { staff: { label: 'Network not supported', sentence: "The server's site cannot attach the requested network." } },
  NetworkUseNotAuthorized: { staff: { label: 'Network not permitted', sentence: 'The project may not use the requested network.' } },
  NetworkNotReady: { staff: { label: 'Network not ready', sentence: 'The requested network is not ready.' } },
  InterfaceNameTooLong: { staff: { label: 'Interface name too long', sentence: 'A requested network interface has a name longer than 15 characters.' } },
  AttachmentPointUnknown: { staff: { label: 'Network port unknown', sentence: "Fleet does not know which switch port the server's interface uses." } },
  NetworkConfigurationChanged: { staff: { label: 'Network changed', sentence: 'The network configuration changed and is being applied again.' } },
  // Installation (internal/standalone/runner.go writes Installing on Ready)
  Installing: { customer: MACHINE_STEP_WORDS.Installed.customer },
  // Hand-over
  PoweredOffHandoff: { customer: 'Handed over' },
  ServerHandedOver: { customer: 'Handed over' },
  SyntheticHandoffReady: { customer: 'Handed over' },
};

// ---- Servers list at fleet scale (asset-clarity §3, slice P1) ----

/** Who holds a server now (DeviceCustody holder, staff words). */
export type HeldByKey = 'none' | 'customer' | 'release' | 'service' | 'retired';

export const HELD_BY_WORDS: Record<HeldByKey, { staff: string; customer: null }> = {
  none: { staff: 'No one', customer: null },
  customer: { staff: 'Customer', customer: null },
  release: { staff: 'Release', customer: null },
  service: { staff: 'Service', customer: null },
  retired: { staff: 'Retired', customer: null },
};

export const HELD_BY_ORDER: readonly HeldByKey[] = ['customer', 'none', 'release', 'service', 'retired'];

/**
 * Why a server needs action or reads Unknown, short enough for a facet. Keys
 * are the reason codes Fleet writes (the capacity conditions today; the server
 * summary's `reasons[].reason` later), plus a few the list derives itself.
 */
export const HEALTH_REASON_WORDS: Record<string, string> = {
  // Written by Fleet's server summary (internal/serverstatus/verdict.go).
  Available: 'Available',
  Reserved: 'Reserved',
  NotRegistered: 'Not for sale yet',
  AllocationDisabled: 'Not for sale',
  NoLocation: 'No location',
  BMCUnreachable: 'BMC unreachable',
  BMCKeyNotApproved: 'BMC key not approved',
  BMCKeyChanged: 'BMC key changed',
  BMCAuthFailed: 'BMC sign-in failed',
  BMCNotRead: 'Hardware not read',
  BMCNotRecorded: 'No BMC recorded',
  BMCKeyShared: 'BMC key shared',
  IdentityMismatch: 'Identity mismatch',
  CheckPending: 'Health check behind',
  DiscoveryPending: 'Waiting for discovery',
  NotChecked: 'Not checked yet',
  CheckIncomplete: 'Check incomplete',
  NotHealthy: 'Unhealthy',
  NotPrepared: 'Not prepared',
  NotAllocatable: 'Not allocatable',
  AvailabilityUnknown: 'Availability unknown',
  AllocationPhaseUnknown: 'Allocation unclear',
  AllocationsAmbiguous: 'Several allocations',
  CapacityAmbiguous: 'Several sale records',
  NoInventoryRecord: 'No inventory record',
  NoRecords: 'No records',
  ReclaimRefused: 'Take back refused',
  // Capacity conditions the summary passes through.
  DeviceUnidentified: 'No serial recorded',
  DeviceReplaced: 'Device replaced',
  NotCommissioned: 'Not qualified',
  CommissioningFailed: 'Qualification failed',
  NoCurrentPlan: 'No qualification plan',
  PlanAmbiguous: 'Several qualification plans',
  PlanChanged: 'Qualification plan changed',
  DiscoveryNotCurrent: 'Discovery stale',
  IdentityChanged: 'Identity changed',
  CustodyMissing: 'No custody record',
  WipeProofEnded: 'Keep out of use',
  WipeRequired: 'Needs a wipe',
  NoReleaseWipe: 'Site does not wipe',
  DrivesNotErasable: 'Site cannot erase drives',
  StillAllocated: 'Still allocated',
  // Why a server a customer let go, or lost, stays held.
  WaitingForDrive: 'Waiting for a drive',
  WipeFailed: 'Wipe failed',
  WipeUnproven: 'Wipe not proven',
  NoWipeMethod: 'Site cannot wipe',
  NoDriveToWipe: 'No drive to wipe',
  DriveMissing: 'Drive missing',
  DriveUncovered: 'Drive not covered',
  CleaningStopped: 'Release stopped',
  CustodyLost: 'Custody lost',
  DeviceRecreated: 'Device recorded again',
  HolderEnded: 'Held for an ended allocation',
  NotACustomer: 'Project is no customer',
  Recovering: 'Being recovered',
  RecoveryFailed: 'Recovery failed',
  IdentityConflict: 'Duplicate device',
  CleaningPolicyUnresolved: 'Cleaning policy missing',
  CleaningPolicyUnknown: 'Cleaning policy unchecked',
  ReleaseWipeUnknown: 'Site wipe unchecked',
  // The list's own, when no current summary was read.
  IdentityNotChecked: 'Identity not checked',
  DiscoveryStale: 'Discovery stale',
  SummaryMissing: 'No summary',
  SummaryStale: 'Summary out of date',
};

/** A running operation, as the Operation column says it. */
export const OPERATION_WORDS = {
  allocating: 'Allocating',
  wiping: 'Wiping',
  reclaiming: 'Taking back',
  service: 'Staff work',
  power: 'Power',
  running: 'Operation running',
  none: '—',
} as const;
export type OperationKey = keyof typeof OPERATION_WORDS;

/** The facets in the Filter panel, in order, with their labels. */
export type ServerFacetKey = 'stage' | 'health' | 'reason' | 'capacity' | 'facility' | 'rack' | 'hardware' | 'model' | 'offering' | 'held' | 'customer' | 'operation';

export const SERVER_FACET_WORDS: Record<ServerFacetKey, string> = {
  stage: 'Stage',
  health: 'Health',
  reason: 'Reason',
  facility: 'Site › Facility',
  rack: 'Rack',
  hardware: 'Hardware',
  model: 'Hardware model',
  offering: 'Offering',
  held: 'Held by',
  customer: 'Customer',
  capacity: 'Capacity',
  operation: 'Running now',
};

/**
 * What a server adds to capacity (proposal §3a): Free and Reserved are
 * Offered; Not ready is Received through Qualified, plus Releasing, so staff
 * see what is coming.
 */
export type CapacityKey = 'free' | 'reserved' | 'in-use' | 'not-ready' | 'retired';
export const CAPACITY_WORDS: Record<CapacityKey, string> = {
  free: 'Free',
  reserved: 'Reserved',
  'in-use': 'In use',
  'not-ready': 'Not ready',
  retired: 'Retired',
};
export const CAPACITY_ORDER: readonly CapacityKey[] = ['free', 'reserved', 'in-use', 'not-ready', 'retired'];

/** What a facet value reads when the server has none. */
export const FACET_NONE_WORDS: Partial<Record<ServerFacetKey, string>> = {
  capacity: 'No sale stage',
  stage: 'No summary',
  facility: 'No placement',
  rack: 'No rack',
  hardware: 'Hardware unknown',
  model: 'No model',
  offering: 'No offering',
  customer: 'No customer',
};

/** Servers › Overview (proposal §3a, slice P2). */
export const FLEET_OVERVIEW_WORDS = {
  /** The three pages the rail lists under Infrastructure, as their headings read. */
  pages: { overview: 'Sites', all: 'All servers', operations: 'Operations' },
  totals: 'Fleet totals',
  /** The totals in the portal's breadcrumb row: its accessible name, and the counts the Sites page adds to a site's. */
  inThisView: 'Totals for this page',
  totalSites: 'Total Sites',
  totalRacks: 'Total Racks',
  totalServers: 'Total Servers',
  servers: 'Servers',
  inUse: 'In use',
  free: 'Free',
  needsAction: 'Needs action',
  unknown: 'Unknown',
  running: 'Running',
  retired: 'Retired',
  health: 'Health',
  capacity: 'Capacity by site',
  view: 'View',
  cards: 'Cards',
  table: 'Table',
  by: 'Rows',
  sort: 'Sort',
  sortBy: { code: 'Site code', servers: 'Most servers', 'needs-action': 'Most needing action', free: 'Most free' },
  status: 'Status',
  statusIs: { all: 'All', 'needs-action': 'Needs action', ok: 'OK', unknown: 'Unknown' },
  searchSites: 'Search sites',
  noSiteMatches: 'No site matches these choices.',
  bySite: 'Site',
  byModel: 'Hardware model',
  byOffering: 'Offering',
  total: 'Total',
  sold: 'Sold',
  rated: 'Rated power',
  capacityNote: 'Not ready = Received through Qualified, plus Releasing: what is coming. Rated = recorded feed supply at the 80% continuous limit. Each number opens All servers with that filter.',
  runningNow: 'Running now',
  runningHint: 'Operations Fleet records as holding a server',
  // A facility card (proposal §3a, "Facility cards").
  card: {
    healthPill: (count: number) => `${count.toLocaleString('en-US')} need action`,
    ok: 'OK',
    unknown: 'Unknown',
    power: 'Power',
    rated: (kw: string) => `Rated ${kw} cont.`,
    feeds: (count: number) => `${count} ${count === 1 ? 'feed' : 'feeds'}`,
    ratingMissing: 'Rating not recorded',
    noFeeds: 'No power feeds recorded',
    status: 'Status',
    servers: 'Servers',
    models: 'Models',
    offerings: 'Offerings',
    racks: 'Racks',
    withServers: 'with servers',
    noServers: 'no servers',
    noRacks: 'No racks recorded',
    running: 'Running',
    more: (count: number) => `+${count.toLocaleString('en-US')} more`,
    allServers: 'All servers',
    elevations: 'Elevations',
    feedsLink: 'Power feeds',
    unplaced: 'Unplaced',
    noServersHere: 'No servers placed here',
    unknownFromRecords: (count: number) => `${count.toLocaleString('en-US')} ${count === 1 ? 'server has' : 'servers have'} no current Fleet summary, so the stage comes from records and health reads Unknown.`,
    unplacedHint: 'No rack, facility, Location, pool or name points at a facility. Record a placement to put them on a card.',
  },
  noPlacement: 'Unplaced',
} as const;

/** Sites › one site: everything recorded at it, servers first. */
export const SITE_PAGE_WORDS = {
  back: 'All sites',
  site: 'Site',
  facility: (count: number) => (count === 1 ? 'Facility' : 'Facilities'),
  location: 'Location',
  racks: 'Racks',
  noRacks: 'No racks recorded',
  functions: { racks: 'Racks', servers: 'Servers', network: 'Network', power: 'Power', passive: 'Passive', unclassified: 'Unclassified' },
  unclassifiedHint: 'No function recorded on the Device or its hardware model.',
  servers: 'Servers',
  of: 'of',
  equipment: 'Other equipment',
  equipmentKinds: 'Equipment by kind',
  none: 'None recorded here',
  inInventory: 'Open in Inventory',
  elevations: 'Elevations',
  head: { device: 'Device', model: 'Model', facility: 'Facility', rack: 'Rack', position: 'Position', face: 'Face' },
  notRacked: 'Not in a rack',
  noPosition: 'Not recorded',
  notFound: 'No site or facility by this name.',
  devicesUnread: 'Devices could not be read, so the equipment here is unknown.',
  modelsUnread: 'Hardware models could not be read, so which Devices are servers is unknown.',
  open: (name: string) => `Open ${name}`,
  racksSection: 'Racks',
  unitsLine: (used: number, planned: number, unrecorded: number, height: number) => `${used}U used, ${planned}U planned, ${unrecorded}U not recorded, of ${height}U`,
  unitWords: { used: 'used', planned: 'planned', unrecorded: 'not recorded' },
  unitsUnknown: 'Units unknown: placements could not be read',
  chip: {
    server: (n: number) => (n === 1 ? 'server' : 'servers'),
    network: () => 'network',
    power: () => 'power',
    passive: () => 'passive',
    unclassified: () => 'unclassified',
  },
  rackHead: { rack: 'Rack', height: 'Height', used: 'Used', planned: 'Planned', unrecorded: 'Not recorded', devices: 'Devices' },
  rackCount: (count: number) => `${count.toLocaleString('en-US')} ${count === 1 ? 'rack' : 'racks'}`,
  unracked: 'Unracked',
  unrackedHint: 'Placed at this facility, in no rack Fleet lists.',
  noHeight: 'Height not recorded',
  elevation: 'Elevation',
  elevationOf: (rack: string) => `Elevation of ${rack}`,
  show: (rack: string) => `Show devices in ${rack}`,
  hide: (rack: string) => `Hide devices in ${rack}`,
  empty: 'No devices recorded in it',
  deviceHead: { unit: 'U', face: 'Face', device: 'Device', function: 'Function', model: 'Model' },
  unitUnknown: 'Not recorded',
  noFacilityRacks: 'No racks recorded at this facility',
} as const;

/** Group by: the choices above the table. */
export type ServerGroupKey = 'none' | 'facility' | 'rack' | 'hardware' | 'stage' | 'offering' | 'customer';

export const SERVER_GROUP_WORDS: Record<ServerGroupKey, string> = {
  none: 'No grouping',
  facility: 'Facility',
  rack: 'Rack',
  hardware: 'Hardware',
  stage: 'Stage',
  offering: 'Offering',
  customer: 'Customer',
};

/** Built-in views: tabs above the table. Each is a preset of facet values in the address. */
export type ServerViewKey = 'all' | 'needs-attention' | 'for-sale' | 'in-use' | 'retiring';

export const SERVER_VIEW_WORDS: Record<ServerViewKey, string> = {
  all: 'All',
  'needs-attention': 'Needs attention',
  'for-sale': 'For sale',
  'in-use': 'In use',
  retiring: 'Retiring',
};

/** The Servers table's column headings and the list's own lines. */
export const SERVER_LIST_WORDS = {
  server: 'Server',
  where: 'Where',
  serial: 'Serial',
  stage: 'Stage',
  /** The mark after a stage the records imply, and its footnote under the table. */
  fromRecordsMark: '*',
  fromRecordsNote: '* Stage from records: Fleet has no current summary for these servers, so their health reads Unknown.',
  health: 'Health',
  operation: 'Operation',
  customer: 'Customer',
  machine: 'Machine',
  offering: 'Offering',
  hardware: 'Hardware',
  next: 'Next step',
  groupBy: 'Group by',
  copyLink: 'Copy link',
  copied: 'Link copied',
  copyFailed: "Couldn't copy the link",
  servers: (count: number) => `${count.toLocaleString('en-US')} ${count === 1 ? 'server' : 'servers'}`,
  /** A facet's dropdown with no option chosen. */
  allOptions: 'All',
  stageTotals: 'Servers by stage',
  /** When the summaries were last read: "Updated 40 s ago". */
  updated: (age: string) => `Updated ${age} ago`,
  /** The Stage facet's value for a server Device with no sale record. */
  noSaleRecord: 'No sale record',
  placementUnread: 'Some sites, facilities, racks or hardware models could not be read, so those facets and groups are incomplete.',
} as const;

// ---- Who holds a server (DeviceCustody.holder, through the summary) ----

export type HolderKey = 'None' | 'Customer' | 'Release' | 'Service' | 'Retired';

/** "Held by" words (proposal §2). Staff only. */
export const HOLDER_WORDS: Record<HolderKey, { staff: string; customer: null }> = {
  None: { staff: 'No one', customer: null },
  Customer: { staff: 'Customer', customer: null },
  Release: { staff: 'Being released', customer: null },
  Service: { staff: 'Service', customer: null },
  Retired: { staff: 'Retired', customer: null },
};

// ---- The Server page (proposal §3 "The Server page", slice 6) ----

/**
 * Every word the staff Server page shows that is not a stage, health, holder
 * or machine word. Actions whose API is not built yet stay listed, disabled,
 * with the reason in `notBuilt`; the slice that builds each is named so the
 * reason goes away with it.
 */
/**
 * The Device page for a network, power or passive Device: the Server page's
 * header and cards (SERVER_PAGE.cards), with these cards of its own.
 */
export const DEVICE_PAGE = {
  actions: { label: 'Device actions', power: 'Power' },
  health: {
    fromBmc: 'From the BMC discovery conditions',
    none: 'Fleet reads no health for this device',
  },
  ports: { title: 'Ports and cabling' },
  outlets: {
    title: 'Outlets and feeds',
    port: 'Outlet or inlet',
    type: 'Type',
    powers: 'Connected to',
    cable: 'Cable',
    draw: 'Draw',
    peersUnknown: 'Cable records cannot be read, so what each outlet connects to is unknown.',
    noCables: 'No cable is recorded on any outlet or inlet.',
  },
  management: {
    title: 'Management',
    address: 'Management address',
    providerHost: 'Provider host',
    bmc: 'BMC',
  },
  records: {
    device: 'Device',
    model: 'Hardware model',
    slot: 'Planned slot',
  },
} as const;

export const SERVER_PAGE = {
  kind: 'Server',
  ladder: { label: 'Lifecycle stage', current: 'current stage', since: (age: string) => `since ${age}` },
  actions: {
    label: 'Server actions',
    power: 'Power',
    qualify: 'Qualify',
  },
  who: {
    title: 'Who’s using it?',
    description: 'From the server summary. Customer and project names are read from the host.',
    holder: 'Held by',
    customer: 'Customer',
    project: 'Project',
    machine: 'Machine',
    allocation: 'Allocation',
    reservedFor: 'Reserved for',
    nobody: 'No one',
    unknown: 'Unknown',
    unknownReason: 'Fleet has no current summary for this server, so who holds it is not known.',
  },
  /** The server page's header and its six cards. Anything Fleet does not record reads notRecorded. */
  cards: {
    notRecorded: 'Not recorded',
    model: 'Model',
    location: 'Location',
    power: 'Power',
    identity: {
      title: 'Identity',
      model: 'Model',
      manufacturer: 'Manufacturer',
      serial: 'Serial',
      assetTag: 'Asset tag',
      systemUUID: 'System UUID',
      hardware: 'Hardware',
      installed: 'Installed hardware & MAC addresses',
      catalogUnavailable: 'Hardware models unavailable · showing recorded observation',
      observation: 'Recorded observation, no shared hardware model',
      cores: (cores: number) => `${cores} ${cores === 1 ? 'core' : 'cores'}`,
      memory: (gib: number) => `${gib} GiB`,
      drives: (drives: number) => `${drives} ${drives === 1 ? 'drive' : 'drives'}`,
    },
    place: {
      title: 'Location',
      elevation: 'Elevation',
      site: 'Site',
      facility: 'Facility',
      rack: 'Rack',
      units: 'Units',
      face: 'Face',
      recordedBy: 'Recorded by',
      reported: (revision: number, date?: string) => `Placement report · revision ${revision}${date ? ` · ${date}` : ''}`,
      evidence: 'Report evidence',
      plannedSlot: 'Planned slot',
      depth: 'Depth',
      bothFaces: 'occupies both rack faces',
      oneFace: 'occupies its mounted face only',
      size: 'Size',
      fullDepth: 'full depth',
      halfDepth: 'half depth',
      planned: 'Planned slot',
    },
    health: {
      title: 'Power and health',
      power: 'Power state',
      observed: (age: string) => `observed ${age} ago`,
      bmc: 'BMC',
      health: 'Health',
      why: 'Why',
      next: 'Next step',
      lastCheck: 'Last check',
      ago: (age: string) => `${age} ago`,
      firmware: 'BMC firmware',
      draw: 'Draw',
    },
    network: {
      title: 'Network',
      bmcAddress: 'BMC address',
      bmcRow: 'BMC',
      port: 'Port',
      ports: 'Ports',
      interfaces: 'Interfaces',
      connectedTo: 'Connected to',
      traffic: 'Switch traffic · 10 min',
      peersUnknown: 'Cable records cannot be read, so what each port connects to is unknown.',
      interface: 'Interface',
      mac: 'MAC',
      link: 'Link',
      speed: 'Speed',
      none: 'No interfaces recorded.',
    },
    hardware: {
      title: 'Hardware',
      cpu: 'CPU',
      cores: 'Cores',
      memory: 'Memory',
      disks: 'Disks',
      nics: 'NICs',
      gpus: 'GPUs',
      bootMode: 'Boot mode',
      drives: 'Drives',
      drive: 'Drive',
      capacity: 'Capacity',
      protocol: 'Protocol',
      media: 'Media',
      serial: 'Serial',
      coreCount: (n: number) => `${n} ${n === 1 ? 'core' : 'cores'}`,
      threadCount: (n: number) => `${n} ${n === 1 ? 'thread' : 'threads'}`,
      socketCount: (n: number) => `${n} ${n === 1 ? 'socket' : 'sockets'}`,
      notReported: (labels: string) => `Not reported: ${labels}`,
    },
    powerFeeds: { title: 'Power feeds', none: 'No power inlets recorded.' },
    firmware: { title: 'Firmware', bmc: 'BMC', drives: 'Drives', notRecorded: (labels: string) => `Not recorded: ${labels}` },
    components: { title: 'Components and cabling' },
    discovery: { title: 'BMC and discovery' },
    history: { title: 'History' },
    records: { title: 'Records' },
    lifecycle: {
      title: 'Lifecycle',
      sale: 'Sale record',
      stage: 'Stage',
      since: (age: string) => `for ${age}`,
      record: 'Record',
    },
    operations: {
      title: 'Recent operations',
      all: 'All operations',
      operation: 'Operation',
      result: 'Result',
      started: 'Started',
      finished: 'Finished',
      detail: 'Detail',
      running: 'Running',
      none: 'No operations recorded for this server.',
      unreadable: (kinds: string) => `Not readable: ${kinds}`,
    },
  },
  records: {
    /** After a value the page read from records because no current summary exists. */
    hint: 'from records',
    /** The one line the page shows when the summary is missing, old or unreadable. */
    summaryMissing: 'Health and the next step come from Fleet’s server summary, which is not current here. Everything else on this page reads the records.',
    whoDescription: 'From the sale record and its allocation.',
    saleDescription: 'From the sale record. Change the Location in the header.',
    noSaleRecord: 'No sale record',
  },
  glance: {
    label: 'At a glance',
    seeOperations: 'See the Operations tab',
    uplinks: 'Uplinks',
    ports: (ports: number, cabled: number) => `${cabled} of ${ports} cabled`,
    linkFuture: 'Switch link state · needs RF4',
    power: 'Power',
    psus: (psus: number, feeds: number) => `${psus} ${psus === 1 ? 'PSU' : 'PSUs'} · ${feeds} ${feeds === 1 ? 'feed' : 'feeds'}`,
    draw: 'Draw',
    drawFuture: 'needs RF1 (PDU collector)',
    qualification: 'Qualification',
    passed: 'Passed',
    failed: 'Failed',
    notQualified: 'Not qualified',
    planFuture: 'Plan and date · slice 13',
    running: 'Running now',
    nothingRunning: 'Nothing running',
    unknown: 'Unknown',
  },
  overview: {
    sale: 'Sale',
    saleDescription: 'From the server summary. Change the Location in the header.',
    forSale: 'For sale',
    on: 'On',
    off: 'Off',
    pool: 'Pool',
    location: 'Location',
    model: 'Model',
    serial: 'Serial',
    record: 'Records',
    recordDescription: 'The API records behind this page.',
    device: 'Device',
    capacity: 'Sale record',
    summary: 'Server summary',
    none: 'None',
  },
  history: {
    title: 'History',
  },
  hardware: {
    uplinks: 'Network uplinks',
    uplinksDescription: 'Peer from Cable records (lanes); link and speed as the server’s BMC last reported; traffic is the switch port’s counters.',
    port: 'Port',
    peer: 'Recorded peer (switch › port)',
    speed: 'Speed',
    link: 'Link (BMC)',
    traffic: 'Switch traffic · 10 min',
    noPorts: 'No network ports recorded.',
    peersUnknown: 'Peers are unknown: Cable records cannot be read.',
    uplinksNote: 'VLAN and bonding belong to networking. Switch-side state and LLDP come with slice RF4.',
    power: 'Power',
    powerDescription: 'Path from Cable records and PDU internal mappings. Draw is telemetry, shown with its age.',
    psu: 'PSU',
    feed: 'Feed',
    outlet: 'PDU › outlet',
    rated: 'Rated',
    draw: 'Draw',
    noPsus: 'No power inlets recorded.',
    feedsUnknown: 'Feeds are unknown: Cable records cannot be read.',
    powerNote: 'Draw needs the PDU collector (slice RF1). Outlet control is not offered.',
    placement: 'Placement',
    openRack: 'Open rack elevation',
    components: 'Hardware',
    componentsDescription: 'Recorded components and their cables.',
    management: 'Hardware & management',
    firmware: 'Firmware',
    firmwareDescription: 'What Fleet records today: the BMC from discovery and each drive.',
    bios: 'BIOS',
    nic: 'NIC',
    firmwareNote: 'BIOS, NIC and controller versions read Not recorded until slice RF3.',
    bmcFirmware: 'BMC',
    drive: (id: string) => `Drive ${id}`,
    sensors: 'Sensors',
    sensorsNote: 'No sensor collector yet (slice RF2). Never shown as OK.',
    notRecorded: 'Not recorded',
    notReported: 'Not reported',
    readAgo: (age: string) => `read ${age} ago`,
  },
  noSummary: 'Fleet has not written a summary for this server yet.',
} as const;

// ---- Put up for sale / Take off sale (proposal §8 slice 7, journey J2) ----

/**
 * Every word of the sale dialog. One dialog sets a server's sale record
 * (MachineCapacity): pool, Location, cleaning policy and For sale, so staff
 * never need kubectl. Each write carries the staff reason and a request ID
 * in the change-reason annotation the activity policies read.
 */
export const SALE_WORDS = {
  putUp: 'Put up for sale',
  takeOff: 'Take off sale',
  title: (verb: string, server: string) => `${verb}: ${server}`,
  putUpEffect: 'New machines can land on this server once an offering sells its pool. Nothing is written until you confirm.',
  takeOffEffect: 'New machines can no longer land on this server. Nothing is written until you confirm.',
  pool: 'Pool',
  poolHint: 'The capacity pool an offering selects.',
  poolNew: 'New pool…',
  poolNewName: 'New pool name',
  poolNewWarning: (pool: string) => `No server is in pool ${pool} yet, so no offering sells it. Create or edit an offering to sell it.`,
  location: 'Location',
  locationHint: 'Machines name it to land here.',
  cleaning: 'Cleaning policy',
  cleaningHint: 'How Fleet wipes the drives before the next customer.',
  noCleaning: 'No cleaning policy exists in this namespace, so the server cannot go on sale. Create one first.',
  noLocation: 'No Location is ready to place servers in.',
  choose: (what: string) => `Choose a ${what.toLowerCase()}`,
  reason: 'Reason',
  reasonHint: 'Required. It goes to the server’s History with the request ID.',
  reasonPlaceholder: 'For example: qualified, rack A01 ready for sale',
  review: 'Check changes',
  reviewing: 'Checking…',
  reviewAgain: 'Check again',
  reviewStale: 'The form changed after the check. Check again before you apply.',
  preflight: 'Preflight · before any write',
  willChange: 'Will change',
  alreadyDone: 'Already done',
  alreadyDoneText: (verb: string) => `Nothing to change: the server is already ${verb === 'putUp' ? 'for sale with these settings' : 'off sale'}.`,
  field: 'Field',
  before: 'Now',
  after: 'After',
  forSale: 'For sale',
  on: 'On',
  off: 'Off',
  none: 'None',
  dryRun: 'Impact, from a server-side dry run',
  dryRunPassed: 'The API accepted this change in a dry run. Nothing was written.',
  sells: (offerings: string) => `Offerings that will sell it: ${offerings}.`,
  stopsSelling: (offerings: string) => `Offerings that stop selling it: ${offerings}.`,
  noOffering: (pool: string) => `No offering sells pool ${pool}, so the server will read “For sale, but no offering sells pool ${pool}” until one does.`,
  offeringsUnread: 'Offerings could not be read, so which offerings sell it is not known.',
  reserved: (project: string) => `Reserved for ${project}. The reservation stays. ${project} cannot get this server for a new machine until it is put up for sale again.`,
  inUse: (machine: string, project: string) => `In use by ${machine} (${project}). It keeps running: Fleet never evicts a machine. The server comes back only when the customer releases it, and it is not offered again while off sale.`,
  releaseStopped: 'The release of its machine has stopped, so the server stays held. It is not offered again while off sale.',
  releasing: 'Its machine is being released. Release finishes as usual; the server is then not offered again while off sale.',
  holderUnknown: 'Whether a machine holds this server could not be read. Taking it off sale never evicts one.',
  idle: 'No machine holds this server and no project has it reserved.',
  confirm: (server: string) => `I understand this writes to the live sale record of ${server}.`,
  applying: 'Writing…',
  cancel: 'Cancel',
  request: (id: string) => `Request ${id} goes to the server’s History with your reason.`,
  reasonNotRecorded: 'This API does not accept the change reason yet, so History will not show your reason. The change itself passed the dry run.',
  applyWithoutReason: 'Apply without recording the reason',
  done: (server: string, verb: string, id: string) => `${server}: ${verb === 'putUp' ? 'put up for sale' : 'taken off sale'}. Request ${id}.`,
  doneNoReason: (server: string, verb: string, id: string) => `${server}: ${verb === 'putUp' ? 'put up for sale' : 'taken off sale'}. Request ${id}; the reason is not in History.`,
  unknown: (id: string) => `Not confirmed: the API did not answer. Reload the server to see whether it changed before trying again. Request ${id}.`,
  changed: 'Someone changed this server’s sale record since you opened the dialog. It has been read again; check the changes again.',
  reading: 'Reading…',
  denied: 'You can’t change sale settings: your role does not allow updating this server’s sale record.',
  permissionUnknown: 'Whether you may change sale settings could not be checked.',
  permissionChecking: 'Checking whether you may change sale settings…',
  noSaleRecord: 'No sale record: register the server first.',
  deleting: 'The sale record is being deleted.',
  enabledLocked: 'While a server is for sale, only its Location can change here. Take it off sale to change its pool or cleaning policy.',
  refusal: {
    noCleaning: 'Refused: the server needs a cleaning policy to go on sale.',
    cleaningMissing: (policy: string) => `Refused: cleaning policy ${policy} does not exist.`,
    cleaningOwner: 'Refused: Fleet could not read cleaning policies just now. Try again shortly.',
    noPool: 'Refused: the server needs a pool to go on sale.',
    deviceState: (detail: string) => `Refused: ${detail}.`,
    duplicate: 'Refused: another Device shares this server’s hardware identity. Resolve the duplicate first.',
    enabledLocked: 'Refused: while a server is for sale, its pool and cleaning policy cannot change. Take it off sale first.',
    reasonAnnotation: 'Refused: this API does not accept the change reason yet.',
    denied: 'Refused: your role does not allow this change.',
    notFound: 'Refused: the sale record no longer exists.',
    /** The portal's own words, for a rule it checked before it sent anything. */
    local: (problem: string) => `Refused: ${problem}`,
    /** Fleet's own reason, when none of the above says it better. */
    fleet: (refusal: string) => `${refusal}.`,
    /** Any other answer. The API's text is not shown. */
    other: (status: number) => `Refused: the API did not accept the change (${status}).`,
  },
} as const;

/** A write Fleet refused, in the forms with no words of their own for it. `refusal` is fleetRefusal's text. */
export const REFUSED_WORDS = {
  /** The form stays locked while the record is unchanged, so only a reload opens it again. */
  notSaved: (refusal: string) => `${refusal}. Nothing was saved. Reload the page to try again.`,
  notCreated: (refusal: string) => `${refusal}. Nothing was created.`,
  /** The form is locked, with the input still in view. */
  locked: (refusal: string) => `${refusal}. Nothing was saved. Close and reopen the form to try again.`,
  inputKept: (refusal: string) => `${refusal}. Nothing was saved. Your input is kept here.`,
} as const;

/** Install settings: the disk and network port a customer's operating system install uses (MachineCapacity spec.httpsInstall). */
export const INSTALL_SETTINGS_WORDS = {
  action: 'Install settings',
  title: (server: string) => `Install settings: ${server}`,
  disk: 'Install disk',
  port: 'Network port',
  chooseDisk: 'Choose a disk',
  choosePort: 'Choose a network port',
  current: 'Now',
  notSetUp: 'Not set up',
  target: (serial: string, port: string) => `Disk ${serial}, port ${port}`,
  portsUnrecorded: 'Seen by the BMC, not on the device record',
  /** Add to record: copies a port only the BMC reports onto the Device record. */
  addPort: {
    action: 'Add to record',
    actionFor: (port: string) => `Add ${port} to the record`,
    title: (server: string) => `Add port: ${server}`,
    effect: 'Changes the server’s record in Fleet. Nothing is sent to the server.',
    mac: 'MAC address',
    netbox: 'If NetBox later records this port differently, its updates to this server stop until one entry is removed.',
    checking: 'Checking…',
    sending: 'Adding…',
    added: (port: string) => `${port} is on the record.`,
    taken: (servers: string) => `Another device has this MAC address: ${servers}.`,
    takenRetired: (servers: string) => `A retired device still has this MAC address: ${servers}. Once its release has finished, delete its record outside the portal.`,
    unchecked: (why: string) => `Whether another device has this MAC address could not be checked. ${why}.`,
    denied: 'You can’t change device records.',
    permissionUnknown: 'Whether you may change device records could not be checked.',
    notEditable: 'This record can’t be changed here: it is being deleted, or GitOps manages it.',
    identity: 'Fleet has not confirmed that this BMC belongs to this server.',
    old: 'Fleet has not read this BMC recently enough to trust its ports.',
    full: 'The device record already has 32 ports, the most it can hold.',
    badMac: 'This MAC address can’t name one port.',
    sharedMac: 'The BMC reports this MAC address on two ports.',
    unmapped: 'The device record already lists this MAC address without a port.',
    nameTaken: 'Another port has this name.',
    outcome: {
      changed: 'The record changed, or Fleet refused the port. Nothing was written. Go back and look again.',
      denied: 'Your access no longer allows changing device records. Nothing was written.',
      refused: 'Fleet refused the change. Nothing was written.',
      refusedBecause: (refusal: string) => `${refusal}. Nothing was written.`,
      sessionChanged: 'The session changed. Nothing was written.',
      notSent: 'Nothing was written. Go back and try again.',
      unknown: 'Fleet’s answer never came, so the port may be on the record. Go back to check.',
    },
  },
  noLink: 'no link',
  noSerial: 'no serial number',
  unknownModel: 'Unknown model',
  noSize: 'size unknown',
  noMac: 'no MAC address',
  clear: 'Clear settings',
  back: 'Back',
  save: 'Save settings',
  saving: 'Saving…',
  reading: 'Reading…',
  cancel: 'Cancel',
  /** Why a disk or port cannot be chosen. */
  diskIssue: {
    noSerial: 'The BMC reports no serial number for this disk.',
    badSerial: 'Fleet can’t use this serial number: it has unsupported characters or is too long.',
    duplicate: 'Two disks report this serial number.',
    inVolume: 'This disk is part of a RAID volume.',
    absent: 'The BMC reports this disk as missing.',
    tooSmall: 'This disk is smaller than 8 GiB.',
    noSize: 'The BMC reports no size for this disk.',
  },
  portIssue: {
    noMac: 'The device record has no MAC address for this port.',
    badMac: 'The MAC address on the device record is not usable.',
    duplicateMac: 'Another port on the device record has this MAC address.',
    duplicateName: 'Two ports on the device record have this name.',
    longName: 'This port name is longer than 63 characters.',
  },
  noDisks: 'Fleet has not seen any disks in this server yet, so no install disk can be chosen.',
  noPorts: 'The device record has no network ports, so none can be chosen yet.',
  diskGone: (serial: string) => `The current disk, ${serial}, can’t be used now. Choose another.`,
  portGone: (port: string) => `The current port, ${port}, can’t be used now. Choose another.`,
  serverDisks: (problem: string) => `Fleet can’t assign this server for installs until every disk can be wiped. ${problem}`,
  tooManyDisks: 'It has more than 16 disks.',
  diskProblem: (disk: string, problem: string) => `${disk}: ${problem}`,
  noVersion: 'The sale record was read without a version, so a write cannot be guarded.',
  noDevice: 'No server is attached yet. Set this after it arrives.',
  /** What the change does not touch, and what it costs. */
  inUse: (machine: string, project: string) => `In use by ${machine} (${project}). A change applies from the next assignment, not to this machine.`,
  pending: (machine: string, project: string) => `Being assigned to ${machine} (${project}). A change may or may not reach this assignment.`,
  bindingUnread: 'Whether a machine uses this server could not be read. A change never reaches a machine already on it.',
  wipeNow: 'A customer used this server, and no verified wipe followed. With install settings, Fleet stops assigning it, and nothing staff can run today counts as that wipe. Clear the settings to offer it as bare hardware again, to a project it is reserved for. Fleet does not wipe it first, so the next holder may find the last one’s data.',
  wipeAfterRelease: 'This machine’s release will not wipe the server. With install settings, Fleet will not assign it again afterwards, and nothing staff can run today counts as a wipe. Clear the settings to offer it as bare hardware again, to a project it is reserved for. Fleet does not wipe it first, so the next holder may find the last one’s data.',
  wipeNew: 'No verified wipe is recorded for this server. With install settings, Fleet stops assigning it unless Fleet is set to accept new servers without a wipe. Nothing staff can run today counts as that wipe.',
  wipeUnread: 'Whether this server has a verified wipe could not be read. Without one, Fleet may stop assigning it once these settings are saved.',
  wipeConfirm: 'I understand this can take the server out of use.',
  /** The install disk of a server that runs a workload, or may. */
  eraseDisk: (disk: string) => `This server runs a workload. An operating system install erases disk ${disk}.`,
  /** A machine has the server, and keeps the disk pinned when it was assigned. */
  eraseDiskNext: (disk: string) => `The machine on this server keeps its current disk. From the next assignment, an operating system install erases disk ${disk}.`,
  /** Bare hardware has no install disk to keep. */
  eraseDiskBare: (disk: string) => `The machine on this server can’t install an operating system. An install for a later machine erases disk ${disk}.`,
  /** Fleet can make a pending assignment again with the new disk. */
  eraseDiskPending: (disk: string) => `This server is being assigned to a machine. An operating system install erases disk ${disk}.`,
  eraseDiskUnread: (disk: string) => `Whether this server runs a workload could not be read. An operating system install erases disk ${disk}.`,
  eraseConfirm: (disk: string) => `I understand an install erases ${disk}.`,
  /** The checks that run again when staff save. */
  choiceGone: (what: string) => `${what} can’t be used any more. Nothing was saved. Choose again.`,
  diskNamed: (serial: string) => `Disk ${serial}`,
  portNamed: (port: string) => `Port ${port}`,
  nowRuns: 'This server may run a workload now. Nothing was saved. Look again.',
  recheckFailed: (why: string) => `The server could not be checked again, so nothing was saved. ${why}.`,
  clearEffect: 'Without these settings, customers can’t install an operating system on this server.',
  /** Bare hardware is assigned with no wipe and no check for an earlier holder. */
  clearUnwiped: 'This server goes on offer without a wipe. The next holder may find the last one’s data.',
  clearUnread: 'Whether anyone had this server before could not be read. It goes on offer without a wipe, so the next holder may find the last one’s data.',
  clearConfirm: 'I understand the next holder may find the last one’s data.',
  clearAdopted: 'This server was adopted with a workload on it. Until its project’s machine holds it, Fleet needs these settings to hand it over, because they say how to wipe it on release.',
  saved: (server: string) => `${server}: install settings saved.`,
  cleared: (server: string) => `${server}: install settings cleared.`,
  /** The sale record's row. */
  row: 'OS installs',
  setUp: 'Set up',
  setUpUnusable: 'Set up, not usable',
  unusable: (problem: string) => `An install would fail now. ${problem}`,
  notSetUpReason: 'Customers can’t install an operating system on this server.',
  /** Put up for sale and Reserve, when nothing is set. */
  warning: 'Customers won’t be able to install an operating system on this server: its install settings are empty.',
  warningUnreserved: 'Fleet assigns it only to a project it is reserved for.',
  warningBulk: (count: number, servers: string) => `Customers won’t be able to install an operating system on ${count.toLocaleString('en-US')} of these servers, because their install settings are empty: ${servers}.`,
  more: (count: number) => `${count.toLocaleString('en-US')} more`,
} as const;

/** The Rack page's elevation (proposal slice N3). Blank units are never called free. */
export const RACK_WORDS = {
  notRecorded: 'not recorded',
  notRecordedHint: 'No record places equipment here. Unknown, not free.',
  planned: 'Planned slot',
  /** Why a device named in a rack banner is placed where it is: plain words, never "planned-slot fallback". */
  issue: {
    /** Its installation plan names the rack but no unit, and it reports no placement. */
    noUnit: 'no unit recorded',
    /** Its place comes from its installation plan: nothing reports where it is. */
    planOnly: 'planned, no placement reported',
  },
  /** Zero-U equipment: a strip on a rack side, or the tray when its side is not recorded. */
  zeroU: {
    /** "0U rear left", "0U rear", "0U": what the records say, nothing invented. */
    label: (face?: string, side?: string) => ['0U', face, side].filter(Boolean).join(' '),
    unsided: 'side not recorded',
    tray: 'Zero-U, side not recorded',
    trayHint: 'Zero-U equipment with no recorded side or face. Record both in a placement report to draw it on its strip.',
    conflict: 'records disagree: more than one device on this zero-U strip',
    disagree: (count: number, face: string, side: string) => `${count} placements disagree on the ${face} ${side} zero-U strip. Flagged, not blocked:`,
  },
  fromRecordsMark: '*',
  /** A server unit's stage and health, for its tooltip and accessible name. */
  mark: (stage: string, fromRecords: boolean, health: string) => `stage ${stage}${fromRecords ? ' from records' : ''}, health ${health}`,
  unread: '?',
  units: {
    title: 'Units',
    server: 'Servers',
    used: 'Used',
    other: 'Other devices',
    planned: 'Planned',
    unrecorded: 'Not recorded',
    unrecordedHint: 'unknown, never free',
    noHeight: 'Rack height is not recorded, so its units are not counted.',
    incomplete: 'Some records are unavailable; unit counts are incomplete.',
    of: (height: number) => `${height}U`,
    value: (units: number) => `${units}U`,
  },
  servers: {
    title: 'Servers in this rack',
    none: 'No servers recorded in this rack.',
    unavailable: 'Device records are unavailable, so the servers in this rack are unknown.',
    select: 'Select rack servers',
    selectHint: 'Opens All servers filtered to this rack, with its servers selected for a bulk action.',
    fromRecords: '* Stage from records: no current summary.',
    noStage: 'No stage',
  },
  facility: {
    totals: (racks: number) => `Units across ${racks.toLocaleString('en-US')} ${racks === 1 ? 'rack' : 'racks'}`,
    unmeasured: (racks: number) => `${racks.toLocaleString('en-US')} without a recorded height, not counted`,
  },
} as const;

/** Bulk actions on the Servers list (proposal slice P3, decision D15 A). */
export const BULK_WORDS = {
  selected: (count: number) => `${count.toLocaleString('en-US')} selected`,
  facilities: (count: number) => `${count.toLocaleString('en-US')} facilities`,
  clear: 'Clear',
  selectRow: (name: string) => `Select ${name}`,
  selectShown: 'Select every server shown',
  selectGroup: 'Select group',
  selectGroupItem: (title: string, count: number) => `${title} (${count.toLocaleString('en-US')})`,
  actions: {
    putUp: 'Put up for sale',
    takeOff: 'Take off sale',
    qualify: 'Qualify',
    retryDiscovery: 'Retry discovery',
    retire: 'Retire',
  },
  /** The bar's one Actions menu: its trigger, and its groups. */
  menu: {
    trigger: (count: number) => `Actions (${count.toLocaleString('en-US')})`,
    groups: { sale: 'Sale', power: 'Power', lifecycle: 'Lifecycle' },
    power: { On: 'On', ForceOff: 'Force off', ForceRestart: 'Force restart', PowerCycle: 'Cycle' },
  },
  /** Actions whose slices are not built yet: shown disabled with the reason. */
  later: {
    qualify: 'Bulk qualification comes with slice 13.',
    retryDiscovery: 'Bulk discovery retries come with slice 14.',
    retire: 'Bulk retirement comes with slice 15.',
  },
  title: (action: string, count: number) => `${action} · ${count.toLocaleString('en-US')} ${count === 1 ? 'server' : 'servers'}`,
  intro: {
    putUp: 'Each server goes on sale in the pool, Location and cleaning policy below. Servers that are not qualified are skipped.',
    takeOff: 'New machines can no longer land on these servers. Machines already running keep running until their customers release them.',
    power: 'Fleet sends one power operation per server through its BMC. Servers held by a customer or by another operation are skipped.',
  },
  preflight: {
    title: 'Preflight · before any write',
    change: 'Will change',
    done: 'Already done',
    skip: 'Skipped',
    none: '—',
    check: 'Check with the API',
    checking: 'Checking…',
    checked: 'Checked with a server-side dry run. Nothing was written.',
    stale: 'The choices changed since the check. Check again.',
    impact: 'Impact, from a server-side dry run',
    noImpact: 'No offering gains or loses free servers.',
    gains: (offering: string, count: number) => `Offering ${offering} gains ${count.toLocaleString('en-US')} free ${count === 1 ? 'server' : 'servers'}.`,
    drops: (offering: string, count: number) => `Offering ${offering} loses ${count.toLocaleString('en-US')} free ${count === 1 ? 'server' : 'servers'}.`,
    power: (count: number) => `${count.toLocaleString('en-US')} power ${count === 1 ? 'operation' : 'operations'} would be created.`,
    keepRunning: (count: number) => `${count.toLocaleString('en-US')} ${count === 1 ? 'server is' : 'servers are'} in use. Their customers keep running:`,
    customer: (label: string, count: number) => `${label} · ${count.toLocaleString('en-US')} ${count === 1 ? 'server' : 'servers'}`,
    refusedInCheck: (text: string) => `Refused in the check: ${text}`,
    unknownInCheck: 'The check got no answer for this server.',
    reading: 'Reading custody and power state…',
    reasonNotRecorded: 'This API does not accept the change-reason annotation yet (fleet#441 is not deployed here), so the check ran without it. Running writes the change without that annotation; the results panel keeps the reason and the request ID.',
  },
  skip: {
    noSaleRecord: 'No sale record: register the server first.',
    planned: 'Planned: no server is attached yet, so it cannot be put on sale.',
    deleting: 'Its sale record is being deleted.',
    otherNamespace: 'Its sale record is in another namespace; put it up for sale on its own.',
    qualifyFirst: (stage: string) => `Stage ${stage}: qualify first.`,
    retired: 'Retired.',
    noDevice: 'No Device record, so no BMC to send it to.',
    notOffered: (action: string) => `${action} is not offered by its BMC.`,
    readFailed: 'Custody or power operations could not be read.',
  },
  done: {
    forSale: 'Already for sale.',
    offSale: 'Already off sale.',
    on: 'Already on.',
    off: 'Already off.',
  },
  reason: 'Reason (required, goes to each server\'s History)',
  reasonHint: 'Say why, for History: a ticket, a change number, a delivery.',
  typeCount: (count: number) => `Type ${count.toLocaleString('en-US')} to confirm`,
  request: (id: string, count: number) => `Request ${id} groups all ${count.toLocaleString('en-US')} writes in History.`,
  cancel: 'Cancel',
  run: (action: string, count: number) => `${action} · ${count.toLocaleString('en-US')}`,
  runWithoutReason: (action: string, count: number) => `${action} without the reason · ${count.toLocaleString('en-US')}`,
  nothingToDo: 'No selected server would change.',
  results: {
    title: (action: string, count: number) => `${action} · ${count.toLocaleString('en-US')} ${count === 1 ? 'server' : 'servers'}`,
    running: 'Running',
    finished: 'Finished',
    meta: (id: string, reason: string) => `Request ${id} · reason: ${reason}`,
    done: 'Done',
    failed: 'Failed',
    unknown: 'Unknown',
    skipped: 'Skipped',
    queued: 'Queued',
    sent: 'Sent',
    failedFirst: 'Failed first',
    noRollback: 'Servers that succeeded keep the change; nothing is rolled back. Unknown is not counted as done or failed.',
    lostReply: 'Sent; no answer. It may have applied: check again.',
    notSeenYet: 'Checked again: not seen yet. It may still apply; check again later.',
    retried: (id: string) => `Retried under request ${id}`,
    runningBlock: 'A batch is running. Wait for it to finish.',
    unknownBlock: 'Check or dismiss the last results first: some servers are still Unknown.',
    leaveWarning: 'A bulk action is still running in this tab. Leaving stops the servers not yet sent.',
    doneCount: (count: number) => `${count.toLocaleString('en-US')} ${count === 1 ? 'server' : 'servers'}`,
    retryFailed: (count: number) => `Retry failed (${count.toLocaleString('en-US')})`,
    selectFailed: 'Select failed and unknown',
    checkUnknown: 'Check unknown',
    dismiss: 'Dismiss results',
    openServer: 'Open server',
    retryNote: 'Retry runs preflight again on the failed servers only.',
    tabNote: 'Keep this tab open while it runs: the batch runs in your browser (D15 A).',
  },
  permission: {
    sale: (reason: string) => `Sale settings: ${reason}`,
    power: 'Power operator permission is not available.',
    checking: 'Checking permission…',
  },
} as const;

/** Qualify on the Server page and in the Servers list's row menu: the dialog, what stands in the way, and what became of the request. */
export const QUALIFY_WORDS = {
  menu: 'Qualify…',
  title: (server: string) => `Qualify: ${server}`,
  effect: (duration: string) => `Shuts the server down, runs the burn-in for ${duration}, and leaves it off.`,
  effectNoPlan: 'Shuts the server down, runs its plan’s burn-in, and leaves it off.',
  reading: 'Checking what Fleet needs…',
  readAgain: 'Check again',
  plan: 'Plan',
  burnIn: 'Burn-in',
  expects: 'Expects',
  /** What the plan expects the BMC to report. */
  expectation: ({ architecture, cores, memory, disks, minDisk, interfaces }: { architecture: string; cores: number; memory: string; disks: number; minDisk: string; interfaces: number }) =>
    `${architecture} · ${cores} ${cores === 1 ? 'core' : 'cores'} · ${memory} memory · ${disks} ${disks === 1 ? 'disk' : 'disks'} of ${minDisk} or more · ${interfaces} ${interfaces === 1 ? 'network interface' : 'network interfaces'}`,
  firmware: 'Firmware',
  blockedTitle: 'This server cannot be qualified yet',
  waitsTitle: 'Fleet will wait for this first',
  waitsNote: 'If it does not clear within a few minutes, Fleet cancels the request.',
  unreadTitle: 'Not checked here',
  serverDecides: (networkBoot: boolean) => `Fleet checks the rest after you send: how recent discovery is, and that this server’s site runs the plan’s burn-in image${networkBoot ? ' and offers network boot' : ''}.`,
  reason: 'Reason',
  reasonHint: 'Required. It is kept with the qualification.',
  reasonPlaceholder: 'For example: new delivery, ready to qualify',
  reasonRequired: 'A reason is required.',
  reasonTooLong: (length: number) => `The reason is ${length} characters; the limit is 512.`,
  /** The sale record has install settings, and the server's latest operation is a verified wipe. */
  endsWipe: 'This server has install settings and a verified wipe. Qualifying it replaces that wipe, even if the burn-in fails, and Fleet then stops assigning the server. Nothing staff can run today counts as a new wipe. Clear the install settings to offer it as bare hardware, to a project it is reserved for. Fleet does not wipe it first, so the next holder may find the last one’s data.',
  confirm: (server: string) => `Type ${server} to confirm`,
  send: 'Qualify',
  sending: 'Sending…',
  cancel: 'Cancel',
  close: 'Close',
  busy: 'An operation is running on this server.',
  tooEarly: 'The BMC has not been read yet.',
  checking: 'Checking access…',
  reads: { device: 'The server record', custody: 'Who holds the server', plans: 'Qualification plans', requests: 'Earlier qualification requests' },
  kinds: { DevicePowerOperation: 'a power operation', DeviceCommissioning: 'a qualification', DeviceWipe: 'a wipe', DeviceInstallation: 'an install' } as Record<string, string>,
  blocked: {
    unread: (what: string, why: string) => `${what} could not be read. ${why}.`,
    gone: 'Fleet has no record of this server any more.',
    replaced: 'This server’s record was replaced since the page read it. Reload the page.',
    retired: 'The server is retired.',
    decommissioning: 'The server is being decommissioned.',
    held: 'A customer’s machine holds this server.',
    releasing: 'The server is being released from a customer. Wait until the release finishes.',
    staff: 'The server is held for a staff operation.',
    running: (kind: string, name: string) => `Fleet is running ${kind} on this server: ${name}.`,
    requested: (name: string) => `A qualification is already requested: ${name}.`,
    adopted: 'The server may run a workload Fleet did not install. Clear the adoption on its sale record first.',
    noBMC: 'No BMC address is recorded.',
    noUUID: 'No system UUID is recorded.',
    noSerial: 'No serial number is recorded, and the site refuses a server without one. A recorded identity cannot change, so it needs a new server record.',
    identity: 'The BMC reports another identity than the server record.',
    sharedKey: (servers: string) => `Another server records the same BMC key: ${servers}.`,
    noPlan: 'No qualification plan matches this server.',
    ambiguous: (names: string) => `More than one qualification plan applies: ${names}. Exactly one must apply.`,
    methodRemoved: (plan: string) => `Plan ${plan} uses a burn-in method Fleet no longer runs. It needs a new plan.`,
    methodUnknown: (plan: string, method: string) => `Plan ${plan} uses a burn-in method this page does not know: ${method}.`,
    diagnostic: (plan: string) => `Plan ${plan} is a diagnostic, which needs a preflight record. Request it with the commissioning-request tool.`,
    duration: (plan: string, duration: string) => `Plan ${plan} runs its burn-in for ${duration}. Fleet runs one for 1 to 30 minutes.`,
    bootInterface: 'The server record has no interface named “primary” with a MAC address, which this plan boots from.',
    insecure: 'This page is not served over HTTPS, so the browser cannot work out the plan’s digest.',
    caller: 'Your username could not be read, so the request could not name you.',
  },
  waits: {
    identity: 'Discovery has not matched the BMC’s identity to the current server record.',
    discovery: 'Discovery has not read the BMC’s hardware.',
    key: 'Discovery has not read the BMC key at the current address.',
  },
  unread: {
    adoption: 'Whether the server runs a workload Fleet did not install.',
    key: 'Whether another server records the same BMC key.',
    installSettings: 'Whether the server has install settings. If it does, qualifying it replaces its verified wipe, and Fleet stops assigning it.',
  },
  facts: {
    title: 'This server',
    model: 'Model',
    serial: 'Serial',
    architecture: 'Architecture',
    cores: 'Cores',
    memory: 'Memory',
    disks: 'Disks',
    disk: (count: number, smallest?: string) => `${count}${smallest ? `, smallest ${smallest}` : ''}`,
    interfaces: 'Network interfaces',
    unknown: 'Not known',
  },
  permission: {
    checking: 'Checking whether you may qualify servers…',
    unknown: 'Whether you may qualify servers could not be checked.',
    denied: 'You can’t qualify servers: your role does not allow requesting a qualification.',
  },
  outcome: {
    requested: (server: string) => `${server}: qualification requested.`,
    refused: 'Fleet refused the request. Nothing was created.',
    refusedBecause: (refusal: string) => `${refusal}. Nothing was created.`,
    denied: 'Your access no longer allows qualifying servers. Nothing was created.',
    notSent: 'Nothing was sent. Try again.',
    sessionChanged: 'The session changed. Nothing was sent.',
    changed: 'Something changed since the check. Nothing was sent; look again.',
    unknown: 'Fleet’s answer never came, so the qualification may have been requested. Look in Recent operations before you do anything else. Reload the page to ask again.',
  },
} as const;

/** Create plan, from the Qualify dialog of a server that no usable plan selects. */
export const PLAN_WORDS = {
  open: 'Create plan…',
  title: (server: string) => `Create plan: ${server}`,
  effect: 'Records what this server must report to qualify. Nothing is sent to the server.',
  unavailable: 'A plan cannot be created here.',
  applies: 'Applies to',
  onlyThis: 'This server only',
  replaces: 'Replaces',
  image: 'Burn-in image',
  /** The image has no version of its own, only its digest. */
  current: 'The site’s current image',
  fields: { architecture: 'Architecture', cores: 'Cores', memory: 'Memory', disks: 'Disks, at least', minDisk: 'Smallest disk', interfaces: 'Network interfaces, at least', minutes: 'Burn-in, minutes' },
  hints: { memory: 'Must match exactly, such as 512Gi.', cores: 'Must match exactly.' },
  /** An earlier inspection filled the value in, and the BMC's own total is another. */
  differs: (bmc: string) => `From the last inspection. The BMC now reports ${bmc}. Must match exactly.`,
  choose: 'Choose…',
  confirm: 'I checked these values against the server',
  back: 'Back',
  send: 'Create plan',
  sending: 'Creating…',
  created: 'Plan created. Nothing was sent to the server.',
  problem: {
    architecture: 'Choose the architecture.',
    count: (max: number) => `Enter a whole number from 1 to ${max}.`,
    size: 'Enter a size such as 512Gi.',
  },
  refused: {
    qualified: 'The server is qualified now. A new plan would end that and take it off sale.',
    qualifiedUnread: 'Whether the server is qualified now could not be read, and a new plan would end that.',
    summaryUnread: (why: string) => `Which burn-in image the server’s site runs could not be read. ${why}.`,
    summaryStale: 'Fleet has no current summary of this server, so the burn-in image its site runs is not known.',
    noImage: 'The server’s site does not report which burn-in image it runs.',
    noLabels: 'The server was not imported from NetBox, so a plan has nothing to select it by.',
    devicesUnread: (why: string) => `The other servers could not be read, so a plan might select more than this one. ${why}.`,
    shared: 'Another record has the same NetBox ID, so a plan would not select this server only.',
    tooMany: (count: number) => `${count} plans select this server, and a new plan can replace at most 16. Delete the ones no longer used first.`,
  },
  permission: {
    checking: 'Checking whether you may create plans…',
    unknown: 'Whether you may create plans could not be checked.',
    denied: 'Your role does not allow creating qualification plans.',
  },
  outcome: {
    refused: 'Fleet refused the plan. Nothing was created.',
    refusedBecause: (refusal: string) => `${refusal}. Nothing was created.`,
    denied: 'Your access no longer allows creating plans. Nothing was created.',
    notSent: 'Nothing was sent. Try again.',
    sessionChanged: 'The session changed. Nothing was sent.',
    changed: 'Something changed since the check. Nothing was sent; go back and look again.',
    unknown: 'Fleet’s answer never came, so the plan may exist. Go back to check. Trying again cannot create a second one.',
  },
} as const;

/** Long-running operations (proposal slice P4): the row, the Server page and Servers › Operations read these. */
export const OPERATIONS_WORDS = {
  tab: 'Operations',
  kinds: {
    DevicePowerOperation: { running: 'Power', ended: 'Power' },
    DeviceCommissioning: { running: 'Qualifying', ended: 'Qualification' },
    DeviceWipe: { running: 'Wiping', ended: 'Wipe' },
    DeviceInstallation: { running: 'Installing', ended: 'Install' },
  },
  kindFilter: {
    DevicePowerOperation: 'Power',
    DeviceCommissioning: 'Qualification',
    DeviceWipe: 'Wipe',
    DeviceInstallation: 'Install',
  },
  phases: {
    Pending: 'Waiting to start',
    Admitted: 'Admitted',
    Dispatched: 'Sent to the site',
    Verifying: 'Verifying',
    Succeeded: 'Succeeded',
    Failed: 'Failed',
    Cancelled: 'Cancelled',
    unknown: 'Phase not reported',
  },
  /**
   * How a qualification ended. Fleet's phase says whether the run finished, not what it found: a server that failed
   * its burn-in ends Succeeded with a Failed result, and phase Failed means refused, or no result was recorded.
   */
  qualification: {
    passed: 'Passed',
    failed: 'Failed',
    refused: 'Refused',
    noResult: 'No result',
    failedAt: { Inspect: 'Failed the hardware inspection', Firmware: 'Failed the firmware check', BurnIn: 'Failed the burn-in' } as Record<string, string>,
    failedSomewhere: 'Failed its qualification',
    /** A diagnostic tests network boot only: Fleet records it as Failed even when the boot was delivered, as it never qualifies a server. */
    diagnostic: { delivered: 'Boot delivered', notDelivered: 'Boot not delivered' },
  },
  timing: {
    slow: 'Taking longer than expected',
    slowHint: (expected: string) => `Past its expected ${expected}.`,
    overdue: 'Needs action',
    overdueHint: (deadline: string) => `Past the deadline Fleet set when it admitted the operation (${deadline}). Fleet fails it shortly after; check the site.`,
  },
  columns: { server: 'Server', operation: 'Operation', started: 'Started', deadline: 'Deadline', request: 'Request', outcome: 'Outcome' },
  filters: { kind: 'Kind', facility: 'Facility', request: 'Request', all: 'All' },
  none: 'No operations running or ended in the last 24 hours.',
  noneMatch: 'No operations match these filters.',
  unreadable: (kinds: string) => `These could not be read, so they are not listed: ${kinds}.`,
  blank: '—',
  unknown: 'Not known: custody could not be read',
  running: (count: number) => `${count.toLocaleString('en-US')} running`,
  ended: (count: number) => `${count.toLocaleString('en-US')} ended in the last 24 h`,
  bulk: {
    title: 'Bulk requests',
    line: (action: string, done: number, total: number, running: boolean) => `${action} · ${done.toLocaleString('en-US')} of ${total.toLocaleString('en-US')} sent${running ? '' : ' · finished'}`,
    open: 'Open results in All servers',
    filter: 'Show its operations',
    hint: 'A bulk request runs in this tab and is one group here; its power operations carry its request ID.',
  },
} as const;

/** Server page › History (proposal slice P5): changes, operations and notes in one timeline, newest first. */
export const HISTORY_WORDS = {
  title: 'History',
  filters: { all: 'All', change: 'Changes', operation: 'Operations', note: 'Notes' },
  actors: { label: 'Actor', all: 'All', person: 'People', fleet: 'Fleet controllers' },
  categories: { change: 'Change', operation: 'Operation', note: 'Note' },
  fleet: 'Fleet',
  today: 'Today',
  yesterday: 'Yesterday',
  noTime: '—',
  time: (hhmm: string) => `${hhmm} UTC`,
  dateTime: (date: string, hhmm: string) => `${date} ${hhmm} UTC`,
  /** Dates read as "10 Dec 2026", in UTC, the same for staff in every office. */
  date: (at: Date) => at.toLocaleDateString('en-GB', { day: 'numeric', month: 'short', year: 'numeric', timeZone: 'UTC' }),
  reason: 'Reason',
  bulk: (id: string) => `Part of request ${id}`,
  bulkCount: (servers: number) => `${servers.toLocaleString('en-US')} ${servers === 1 ? 'server' : 'servers'}`,
  bulkTitle: (id: string) => `Request ${id}`,
  bulkDescription: 'The writes made under this request across servers, newest first, read from the 30 days that hold this entry and the 30 days before. Fleet’s outcomes of those writes are on each server’s History.',
  bulkPartial: (shown: number) => `Showing the first ${shown.toLocaleString('en-US')} entries; the request wrote more.`,
  bulkLoading: 'Reading the request’s entries…',
  bulkClose: 'Close',
  loadOlder: 'Load older entries',
  loading: 'Reading the history…',
  empty: 'No changes or operations recorded for this server in this window.',
  emptyFiltered: 'Nothing matches these filters.',
  window: (days: number) => `Last ${days} days`,
  unreadable: (reason: string) => `History could not be read: ${reason}`,
  count: (count: number) => `${count.toLocaleString('en-US')} ${count === 1 ? 'entry' : 'entries'}`,
  source: 'From Fleet’s activity policies, as Milo records them.',
  notes: {
    coming: 'Notes are coming: this API does not serve them yet.',
    unreadable: (reason: string) => `Notes could not be read: ${reason}`,
    title: 'Add a note',
    types: { Note: 'Note', WipeRecord: 'Wipe record', Ticket: 'Ticket' } as Record<string, string>,
    type: 'Type',
    text: 'Note',
    textHint: 'Notes cannot be changed or withdrawn; the API records you as the author. Do not paste passwords or secrets.',
    link: 'Link (ticket, photo, doc), optional',
    linkInvalid: 'A link must start with https:// and have no spaces.',
    add: 'Add note',
    adding: 'Adding…',
    added: 'Note added.',
    failed: (reason: string) => `The note was not added: ${reason}`,
    noCaller: (reason: string) => `Your username could not be read, so the note was not sent: ${reason}`,
    textCount: (used: number, max: number) => `${used.toLocaleString('en-US')} of ${max.toLocaleString('en-US')} characters`,
    by: (author: string) => `Added by ${author}`,
    openLink: 'Open link',
  },
} as const;
