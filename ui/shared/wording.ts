// Shared by ui/consumer and ui/provider. Keep this file free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either. Only the components in ui/shared/ui import packages.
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

/** The reason Fleet writes on Ready when it binds a server without installing or powering it. */
export const ALLOCATION_ONLY_REASON = 'AllocationOnly';

/** The reason Fleet writes on Ready when it cannot show that nothing ran on an allocation-only server being released. */
export const RELEASE_UNPROVEN_REASON = 'ReleaseUnproven';

/** The reason Fleet writes on Ready when the release of a deleted Machine cannot go on. */
export const RELEASE_BLOCKED_REASON = 'ReleaseBlocked';

/** The reasons Fleet writes on Ready while it releases a deleted Machine. They replace what Ready said of the server. */
export const RELEASE_REASONS: ReadonlySet<string> = new Set(['Releasing', RELEASE_BLOCKED_REASON, RELEASE_UNPROVEN_REASON]);

/** The reasons Fleet writes on Ready for a bound server that ran a workload before Fleet took it over. */
export const ADOPTED_REASONS: ReadonlySet<string> = new Set(['Adopted', 'AdoptedUnobserved', 'AdoptedNetworkNotAttached']);

/** The reason Fleet writes on Bound when it no longer holds the server a Machine was given. */
export const CUSTODY_LOST_REASON = 'CustodyLost';

/** The reason Fleet writes on Bound and Ready once the provider takes a Machine's server back. */
export const RECLAIMED_REASON = 'ReclaimedByProvider';

/** The same, once staff recovered the server. The customer only reads that it was taken back. */
export const RECOVERED_REASON = 'RecoveredByStaff';

const TAKEN_BACK_REASONS: ReadonlySet<string> = new Set([RECLAIMED_REASON, RECOVERED_REASON]);

/**
 * The Machine's Bound or Ready condition that says its server was taken back,
 * if one does: any status but True. A Machine bound again (Bound True) is not
 * taken back, whatever a stale Ready still says.
 */
export function reclaimedCondition(conditions: Condition[]): Condition | undefined {
  if (findCondition(conditions, 'Bound')?.status === 'True') return undefined;
  return ['Bound', 'Ready']
    .map((type) => findCondition(conditions, type))
    .find((c) => c && c.status !== 'True' && TAKEN_BACK_REASONS.has(c.reason ?? ''));
}

/**
 * Which machine word a Machine's own conditions call for. Both plugins call
 * this, so a phase reads the same on staff and customer pages. Only an
 * explicit True moves a Machine forward; a deleted Machine stays listed,
 * held by Fleet's finalizer, until release and cleanup complete.
 */
export function machineWordKey(conditions: Condition[], deleting = false): MachineWordKey {
  const ready = findCondition(conditions, 'Ready');
  if (deleting) return ready?.reason === RELEASE_UNPROVEN_REASON ? 'release-unproven' : 'releasing';
  // Final: a Machine whose server was taken back is never bound again.
  if (reclaimedCondition(conditions)) return 'reclaimed';
  const accepted = findCondition(conditions, 'Accepted');
  if (accepted?.status === 'False') return 'rejected';
  if (ready?.status === 'True') return 'ready';
  if (findCondition(conditions, 'Bound')?.status === 'True') return ready?.reason === ALLOCATION_ONLY_REASON ? 'allocated' : 'preparing';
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

// ---- Getting a machine ready ----

/** The Machine conditions a customer waits for, in order. */
export type MachineStepKey = 'Accepted' | 'Bound' | 'NetworkReady' | 'Ready';

export const MACHINE_STEP_WORDS: Record<MachineStepKey, MachineWords> = {
  Accepted: { staff: 'Accepted', customer: 'Accepted' },
  Bound: { staff: 'Server assigned', customer: 'Server assigned' },
  NetworkReady: { staff: 'Network', customer: 'Network' },
  Ready: { staff: 'Ready', customer: 'Ready' },
};

/** What a Machine waits for, or was refused for, when the reason has no word of its own. */
export const STEP_STATE_WORDS: Record<'current' | 'failed', MachineWords> = {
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
  [CUSTODY_LOST_REASON]: { staff: { label: 'Server custody lost', sentence: 'Fleet no longer holds the server this Machine was given.' } },
  [RECLAIMED_REASON]: {
    staff: { label: MACHINE_WORDS.reclaimed.staff, sentence: "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again." },
    customer: MACHINE_WORDS.reclaimed.customer,
  },
  [RECOVERED_REASON]: {
    staff: { label: MACHINE_WORDS.reclaimed.staff, sentence: "Staff recovered this Machine's server; this Machine will not be bound again." },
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
  Installing: { customer: 'Installing' },
  // Hand-over
  PoweredOffHandoff: { customer: 'Handed over' },
  ServerHandedOver: { customer: 'Handed over' },
  SyntheticHandoffReady: { customer: 'Handed over' },
};

// ---- The customer's machine page ----

/** Every word of the page outside the operating system slot. Customer words never name Fleet, which is an internal service. Status words are in MACHINE_WORDS. */
export const MACHINE_PAGE_WORDS = {
  releasingSince: 'Releasing since',
  /** The server is observed on, and an operating system is installed. */
  running: 'Running',
  /** The page offers a first install. */
  readyForSystem: 'Ready for an operating system',
  /** The customer holds the server, and nothing is known to run on it. Power is said only when it was observed. */
  assigned: { On: 'Assigned · on', Off: 'Assigned · off', Unknown: 'Assigned' },
  menus: {
    power: 'Power',
    more: 'More',
    restart: 'Restart',
    /** Fleet refuses a restart while the lasting setting is Off. */
    restartRefused: 'Power is set to Off. Power on first.',
    release: 'Release',
    turn: { On: 'Power on', Off: 'Power off' },
  },
  server: {
    title: 'Server',
    processor: 'Processor',
    memory: 'Memory',
    storage: 'Storage',
    network: 'Network',
    notReported: 'Not reported',
    requested: 'Requested',
    dedicated: 'Dedicated to this machine',
    sizeNotReported: 'Size not reported',
    connected: (count: number) => `${count} connected`,
    cores: (count: number) => (count === 1 ? '1 core' : `${count} cores`),
    ports: (count: number) => (count === 1 ? '1 port' : `${count} ports`),
    drives: (count: number, nvme: boolean) => `${count}${nvme ? ' NVMe' : ''} ${count === 1 ? 'drive' : 'drives'}`,
    /** A server is still to come. */
    onItsWay: 'Your server is on its way',
    /** There is no server and none is coming. */
    none: 'No server assigned',
    hardwarePending: "The server's hardware isn't reported yet",
    front: (drives: string) => `Front of the server: ${drives}`,
    noDrives: 'no drives reported',
    lightsOn: 'power on',
    lightsOff: 'lights off',
  },
  /** Why a machine has no server, where its status word does not say enough. */
  hold: {
    waiting: 'No free server matches this machine type yet. One is assigned as soon as capacity frees up.',
    'awaiting-delivery': "The server reserved for you hasn't been delivered yet.",
    custodyLost: 'This machine no longer holds its server.',
    reclaimed: 'The provider took this server back.',
    /** Fleet attaches no network to a server that ran a workload before Fleet took it over. */
    networkNotAttached: "Network: the requested interfaces aren't attached on this server",
    hint: (name: string) => `Release this machine, or contact support with its name, ${name}.`,
  },
  readings: {
    title: 'Power and cooling',
    names: { power: 'Power draw', fan: 'Fan speed' },
    comingSoon: 'Metrics coming soon',
  },
  details: {
    title: 'Details',
    type: 'Machine type',
    typeDiffers: (requested: string) => `Differs from the requested ${requested}`,
    class: 'Class',
    gpus: 'GPUs',
    power: 'Power',
    location: 'Location',
    created: 'Created',
  },
  history: {
    title: 'History',
    /** The feed's accessible name. */
    label: 'Machine history',
    empty: 'Nothing recorded in the last 30 days.',
    viewAll: 'View all activity',
  },
} as const;

// ---- Operating system slot and install dialog (customer machine page) ----

/**
 * The words of the Operating system slot, the install dialog and the lines
 * other dialogs add while an install runs. The OS state, outcome, disk and
 * step labels are in the shared tables below; why an install failed or waits
 * is the API's own sentence.
 */
export const INSTALL_WORDS = {
  title: 'Operating system',
  refreshWhat: 'the operating system',
  retry: 'Retry',
  /** With the button of a first install. */
  start: 'Install an operating system to start using it',
  startNote: 'Pick an image and add your SSH key. It takes about 20 minutes, then you can log in.',
  /** Fleet does not install on this server (AllocationOnly). */
  unavailable: "Operating system installs aren't set up for this server yet. Contact support.",
  /** The Machine holds a server, and Fleet reports no OS status for it yet. */
  unreported: "This server's operating system isn't known yet.",
  /** The release cannot go on (ReleaseBlocked). */
  releaseBlocked: "This machine's release is blocked. Contact support.",
  soFar: (time: string) => `${time} so far`,
  /** A reinstall of the same image with another build: "1 Dec → 15 Dec build". */
  buildChange: (from: string, to: string) => `${from} → ${to} build`,
  /** A reinstall that changes the image. */
  replacesImage: (label: string) => `Replaces ${label}`,
  /** The rows and steps of how the last attempt ended. */
  lastAttempt: 'Last install',
  /** Before the time the current install succeeded. */
  installed: 'Installed',
  addressNote: 'Address at first boot',
  loginMissing: 'No login reported',
  loginNoAddress: (user: string) => `Log in as ${user}. The address isn't known. Contact support to get it.`,
  hostKeyNote: 'If SSH refuses to connect after the reinstall',
  actions: { install: 'Install operating system', reinstall: 'Reinstall', retry: 'Try again' },
  powerOff: 'Not available while an install is under way',
  releaseNote: 'An install is under way. The release waits until it ends.',
  dialog: {
    title: 'Install an operating system',
    reinstallTitle: (machine: string) => `Reinstall ${machine}`,
    image: 'Image',
    chooseImage: 'Choose an image',
    noImages: 'No images are available to this project yet',
    imagesFailed: "Couldn't load images",
    imagesLoading: 'Loading images',
    keys: 'SSH public keys',
    keysHint: 'One per line, up to 5. Anyone who can view this project can see them.',
    keysPlaceholder: 'ssh-ed25519 AAAA...',
    /** An image that takes SSH keys, installed without one. */
    noKey: 'No SSH key. No one can log in.',
    /** An image that takes none, such as Talos. */
    takesNoKeys: (image: string) => `${image} takes no SSH keys`,
    /** The label of an image beside another of the same label: "Debian 12 · 15 Dec build". */
    imageBuild: (label: string, build: string) => `${label} · ${build}`,
    /** "960 GB NVMe", or nothing when the Machine doesn't report its boot disk. */
    diskFirst: (disk?: string) => (disk ? `Installs to the ${disk} boot disk` : 'Installs to the boot disk'),
    /** What a reinstall replaces: "Debian 12 (1 Dec build)", and the disk's size. */
    diskReplaces: (what: string, size?: string) => `Replaces ${what} and erases the ${size ? `${size} ` : ''}boot disk`,
    replacesWhat: (label: string, build?: string) => (build ? `${label} (${build})` : label),
    /** No current system known, after an attempt that may have changed the disk. */
    diskUnknown: (size?: string) => `Erases whatever is on the ${size ? `${size} ` : ''}boot disk`,
    otherDrives: 'Other drives are left as they are',
    powersOn: 'Powers on to install, then turns off again',
    cancel: 'Cancel',
    submit: 'Install',
    submitting: 'Requesting...',
    requested: (image: string, machine: string) => `Requested ${image} on ${machine}`,
  },
  keys: {
    none: 'Add at least one SSH public key.',
    tooMany: 'Add at most 5 keys.',
    private: 'That was a private key, so it was removed. Replace that key pair, then paste the new public key, from the file that ends in .pub.',
    options: (line: number) => `Line ${line}: remove the options before the key type.`,
    type: (line: number) => `Line ${line}: not an SSH public key. It should start with a type such as ssh-ed25519.`,
    several: (line: number) => `Line ${line}: more than one key. Put each key on its own line.`,
    rsaSize: (line: number) => `Line ${line}: an RSA key must have 2048 to 16384 bits. Use another key.`,
    malformed: (line: number) => `Line ${line}: the key is incomplete or damaged. Copy it again, with the whole key on one line.`,
    tooLong: (line: number) => `Line ${line}: too long. Shorten the comment after the key.`,
    tooLongTogether: 'These keys are too long together. Use fewer keys, or shorter ones.',
  },
  errors: {
    forbidden: "You can't install an operating system on this machine. Ask a project owner for access.",
    refused: "The install wasn't accepted. Nothing was requested.",
    privateKey: 'One of the keys is a private key. Nothing was requested. Replace that key pair, then use the new public key.',
    tooManyKeys: 'An install takes at most 5 keys. Nothing was requested.',
    keyTooLong: 'One of the keys is too long. Nothing was requested.',
    invalidKey: "One of the keys isn't a valid SSH public key. Nothing was requested. Put each key on its own line, with no options before it.",
    replaced: (machine: string) => `${machine} was released, and a new machine has its name. Nothing was requested.`,
    unavailable: (machine: string) => `${machine} has changed, so an operating system can't be installed on it. Nothing was requested.`,
    unchecked: "This machine couldn't be checked. Nothing was requested. Try again.",
    /** The OS or the current install changed while the dialog was open. */
    changed: (machine: string) => `${machine} changed while this was open. Nothing was requested. Check it, then try again.`,
    /** Another install of the Machine has not ended. */
    unfinished: (image: string) => `The ${image} install on this machine hasn't finished. Nothing was requested.`,
    /** The dialog's name was taken by another request. */
    nameTaken: "An install was already requested from this dialog. Check the machine's page.",
    unconfirmed: "The install couldn't be confirmed. Check the machine's page before you try again.",
  },
} as const;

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
  BMCSystemUnanswered: 'BMC not answering for the server',
  BMCRedfishStuck: 'BMC Redfish service stuck',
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
  ExternalWorkload: 'Runs another workload',
  WipeProofEnded: 'Keep out of use',
  WipeRequired: 'Needs a wipe',
  NoReleaseWipe: 'Site does not wipe',
  DrivesNotErasable: 'Site cannot erase drives',
  StillAllocated: 'Still allocated',
  OperationInProgress: 'Earlier work running',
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
  ReleaseUnproven: 'Release not confirmed',
  HolderEnded: 'Held for an ended allocation',
  NotACustomer: 'Project is no customer',
  Recovering: 'Being recovered',
  RecoveryFailed: 'Recovery failed',
  IdentityConflict: 'Duplicate device',
  CleaningPolicyUnresolved: 'Cleaning policy missing',
  CleaningPolicyUnknown: 'Cleaning policy unchecked',
  ReleaseWipeUnknown: 'Site wipe unchecked',
  EarlierWorkUnknown: 'Earlier work unchecked',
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

/** The card a site's Hardware cell opens: the server's profile, then its hardware part by part. */
export const HARDWARE_CARD_WORDS = {
  noProfile: 'No hardware profile',
  expected: 'Expected',
  matches: 'Matches',
  matchesBmc: 'Matches per BMC',
  matchesBmcHint: 'Commissioning has not confirmed this hardware yet.',
  notDiscovered: 'Not discovered yet',
  parts: { gpus: 'GPUs', cpu: 'CPU', memory: 'Memory', storage: 'Storage', network: 'Network' },
} as const;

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
  /** A site's list: the Machine's address, and who holds a server nobody does. */
  address: 'Address',
  status: 'Status',
  available: 'Available',
  notForSale: 'Not for sale',
  power: { On: 'Powered on', Off: 'Powered off', unknown: 'Power state not reported', stale: (state: string, why: string) => `${state} when last read. ${why}` },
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

/** What stands before the project a server comes from, while a release holds it. Staff only. */
export const RELEASED_FROM_WORDS = { released: 'Released by', reclaimed: 'Taken back from' } as const;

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
    wipe: 'Wipe',
    recover: 'Recover',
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
      addresses: 'Addresses',
      address: 'Address',
      primary: 'Primary',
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
    history: { title: 'History', allOperations: 'All operations' },
    records: { title: 'Records' },
    lifecycle: {
      title: 'Lifecycle',
      sale: 'Sale record',
      stage: 'Stage',
      since: (age: string) => `for ${age}`,
      record: 'Record',
    },
    /**
     * The Lifecycle card's OS row, under Sale record: what is on the boot
     * disk, from the server summary's status.operatingSystem. The state words
     * are OS_STATE_WORDS'; why a disk is Unknown is DISK_OS_REASON_WORDS.
     */
    os: {
      label: 'OS',
      /** "Debian 12 · 15 Dec build · installed" before the relative time. */
      installed: 'installed',
      unknown: 'Unknown',
      /** The row for NotRecorded: nothing has recorded the disk yet. */
      notRecorded: 'Not recorded yet',
      /** ExistingSystem's tooltip. */
      existing: 'Datum did not install it.',
      /** The summary could not be read, or is missing or out of date. */
      unreadable: "This server's details could not be read.",
      notCurrent: "This server's details are out of date.",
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
 * Who a server is reserved for, and what ending the reservation does to it,
 * needs a permission of its own beside editing the sale record.
 */
export const RESERVE_WORDS = {
  permission: {
    checking: 'Checking whether you may change reservations…',
    unknown: 'Whether you may change reservations could not be checked.',
    denied: 'You can’t change reservations: your role does not allow reserving servers.',
  },
  /** Before the reason above, on Delete for a server that is reserved or adopted. */
  deleteEnds: (blocked: string) => `Deleting it ends its reservation. ${blocked}`,
} as const;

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
  releasing: (machine: string, project: string) => `Being released from ${machine} (${project}). A change applies from the next assignment.`,
  pending: (machine: string, project: string) => `Being assigned to ${machine} (${project}). A change may or may not reach this assignment.`,
  bindingUnread: 'Whether a machine uses this server could not be read. A change never reaches a machine already on it.',
  wipeNow: 'A customer used this server, and no verified wipe followed. With install settings, Fleet stops assigning it until staff wipe it from its Server page. Clear the settings to offer it as bare hardware again, to a project it is reserved for. Fleet does not wipe it first, so the next holder may find the last one’s data.',
  wipeAfterRelease: 'This machine’s release will not wipe the server. With install settings, Fleet will not assign it again afterwards until staff wipe it from its Server page. Clear the settings to offer it as bare hardware again, to a project it is reserved for. Fleet does not wipe it first, so the next holder may find the last one’s data.',
  wipeNew: 'No verified wipe is recorded for this server. With install settings, Fleet stops assigning it unless Fleet is set to accept new servers without a wipe, or staff wipe it from its Server page.',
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

/**
 * The operation custody records as running, as a staff sentence, by its kind.
 * A blocked control's tooltip says it. It never names the kind or the object.
 */
export const RUNNING_OPERATION_WORDS: Record<string, string> = {
  DeviceInstallation: 'An install is running',
  DeviceWipe: 'A wipe is running',
  DeviceDiskWipe: 'A drive wipe is running',
  DevicePowerOperation: 'A power operation is running',
  DeviceCommissioning: 'Qualification is running',
  DeviceBMCReset: 'A BMC reset is running',
  DeviceManagementSession: 'A BMC session is open',
};

/** The sentence for a running operation of this kind, or a plain one for a kind with no words. */
export function runningOperationWords(kind: string | undefined): string {
  return (kind && RUNNING_OPERATION_WORDS[kind]) || 'An operation is running';
}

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
  endsWipe: 'This server has install settings and a verified wipe. Qualifying it replaces that wipe, even if the burn-in fails, and Fleet then stops assigning the server until it is wiped again. Clear the install settings to offer it as bare hardware, to a project it is reserved for. Fleet does not wipe it first, so the next holder may find the last one’s data.',
  confirm: (server: string) => `Type ${server} to confirm`,
  send: 'Qualify',
  sending: 'Sending…',
  cancel: 'Cancel',
  close: 'Close',
  busy: 'An operation is running on this server.',
  tooEarly: 'The BMC has not been read yet.',
  checking: 'Checking access…',
  reads: { device: 'The server record', custody: 'Who holds the server', plans: 'Qualification plans', requests: 'Earlier qualification requests' },
  blocked: {
    unread: (what: string, why: string) => `${what} could not be read. ${why}.`,
    gone: 'Fleet has no record of this server any more.',
    replaced: 'This server’s record was replaced since the page read it. Reload the page.',
    retired: 'The server is retired.',
    decommissioning: 'The server is being decommissioned.',
    held: 'A customer’s machine holds this server.',
    releasing: 'The server is being released from a customer. Wait until the release finishes.',
    staff: 'The server is held for a staff operation.',
    /** The operation by the kind custody records. */
    running: (kind?: string) => `${runningOperationWords(kind)}.`,
    requested: (name: string) => `A qualification is already requested: ${name}.`,
    adopted: 'The server may run a workload Fleet did not install. Clear the adoption on its sale record first.',
    externalWorkload: 'The server runs a workload Fleet did not install. Record that it ended first.',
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
    unknown: 'Fleet’s answer never came, so the qualification may have been requested. Look in All operations before you do anything else. Reload the page to ask again.',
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

/**
 * Wipe on the Server page: a staff DeviceWipeRequest, a verified wipe of a
 * free server. Reasons are tooltips; the dialog names the server and asks for a reason.
 */
export const WIPE_WORDS = {
  action: 'Wipe',
  /** The Servers row menu's entry. */
  menu: 'Wipe…',
  /** The row's Device was read again as another incarnation. */
  changed: 'Server changed · refresh the list',
  title: (server: string) => `Wipe · ${server}`,
  reason: 'Reason',
  confirm: (server: string) => `Erase every drive of ${server}?`,
  send: (server: string) => `Wipe ${server}`,
  sending: 'Sending…',
  cancel: 'Cancel',
  back: 'Back',
  next: 'Continue',
  discard: 'Discard this wipe request?',
  requested: 'Wipe requested',
  checking: 'Checking access…',
  blocked: {
    notActive: (lifecycle: string) => lifecycle === 'Retired' ? 'Retired' : `${lifecycle}, not Active`,
    externalWorkload: 'Runs a workload Fleet did not install',
    noUUID: 'No system UUID recorded',
    custodyDenied: 'Custody unreadable',
    custodyFailed: 'Custody could not be read',
    checkingCustody: 'Checking custody…',
    noCustody: 'No custody record',
    allocated: 'Allocated to a customer',
    releasing: 'Releasing',
    retired: 'Retired',
    /** The operation by the kind custody records. */
    running: (kind?: string) => runningOperationWords(kind),
    held: 'Held for a staff operation',
    requested: (name: string) => `Wipe ${name} is in progress`,
    caller: 'Your username could not be read',
    requestsUnreadable: 'Wipe requests unreadable',
    checkingRequests: 'Checking wipe requests…',
    uncertain: 'Outcome unknown · check Operations, then reload the page',
  },
  outcome: {
    denied: 'Wipe access is no longer valid. Nothing was created.',
    rejected: 'Rejected (422). Nothing was created.',
    notSent: 'Nothing was sent. Try again.',
    sessionChanged: 'The session changed. Nothing was sent.',
    unknownSent: 'Outcome unknown: the session changed after sending. Check Operations before another request.',
    unknown: 'Outcome unknown. Check Operations before another request.',
  },
  phases: { Pending: 'Pending', Wiping: 'Wiping', Succeeded: 'Wiped', Failed: 'Failed', Cancelled: 'Cancelled', Expired: 'Expired', Refused: 'Refused' },
  /** A request's wipe, for the tooltip: "Wipe 1 · Succeeded". */
  wipe: (step: number, phase: string) => `Wipe ${step} · ${phase}`,
} as const;

/** Staff recovery of a server whose release stopped (DeviceReleaseRecovery): the Server page and the Servers row menu. */
export const RECOVER_WORDS = {
  action: 'Recover',
  /** The Servers row menu's entry. */
  menu: 'Recover…',
  title: (server: string) => `Recover · ${server}`,
  reason: 'Reason',
  /** The custody the request names, so staff see what they act on. */
  names: (allocation: string, holder: string, fence: number) => `Allocation ${allocation} · holder ${holder} · fence ${fence}`,
  /** The last recovery that did not succeed, with Fleet's reason. */
  last: (name: string, label: string, why?: string) => `Last recovery ${name}: ${label}${why ? ` · ${why}` : ''}`,
  confirm: (server: string) => `Erase every drive of ${server} and release it?`,
  send: (server: string) => `Recover ${server}`,
  sending: 'Sending…',
  cancel: 'Cancel',
  back: 'Back',
  next: 'Continue',
  discard: 'Discard this recovery?',
  requested: 'Recovery requested',
  checking: 'Checking access…',
  /** Custody or the allocation changed while the confirmation was open. */
  moved: 'Server changed. Nothing was sent. Check it, then continue again.',
  blocked: {
    notNext: 'A recovery is not the next step now',
    externalWorkload: 'Runs a workload Fleet did not install',
    noUUID: 'No system UUID recorded',
    custodyDenied: 'Custody unreadable',
    custodyFailed: 'Custody could not be read',
    checkingCustody: 'Checking custody…',
    noCustody: 'No custody record',
    /** The operation by the kind custody records. */
    running: (kind?: string) => runningOperationWords(kind),
    retired: 'Retired',
    checkingAllocation: 'Checking allocations…',
    allocationsUnreadable: 'Allocations unreadable',
    noAllocation: 'No single allocation names the server',
    requested: (name: string) => `Recovery ${name} is in progress`,
    caller: 'Your username could not be read',
    requestsUnreadable: 'Recoveries unreadable',
    checkingRequests: 'Checking recoveries…',
    uncertain: 'Outcome unknown · reload the page and check for a new recovery',
  },
  outcome: {
    denied: 'Recovery access is no longer valid. Nothing was created.',
    rejected: 'Rejected (422). Nothing was created.',
    notSent: 'Nothing was sent. Try again.',
    sessionChanged: 'The session changed. Nothing was sent.',
    unknownSent: 'Outcome unknown: the session changed after sending. Reload the page and check for a new recovery before another.',
    unknown: 'Outcome unknown. Reload the page and check for a new recovery before another.',
  },
  phases: { Pending: 'Pending', Accepted: 'Accepted', Wiping: 'Wiping', Releasing: 'Releasing', Succeeded: 'Recovered', Failed: 'Failed', Cancelled: 'Cancelled', Expired: 'Expired', Refused: 'Refused' },
} as const;

/** Long-running operations (proposal slice P4): the row, the Server page and Servers › Operations read these. */
export const OPERATIONS_WORDS = {
  tab: 'Operations',
  kinds: {
    DevicePowerOperation: { running: 'Power', ended: 'Power' },
    DeviceCommissioning: { running: 'Qualifying', ended: 'Qualification' },
    DeviceWipe: { running: 'Wiping', ended: 'Wipe' },
    DeviceWipeRequest: { running: 'Wipe request', ended: 'Wipe request' },
    DeviceInstallation: { running: 'Installing', ended: 'Install' },
    DeviceBMCReset: { running: 'Resetting BMC', ended: 'BMC reset' },
  },
  kindFilter: {
    DevicePowerOperation: 'Power',
    DeviceCommissioning: 'Qualification',
    DeviceWipe: 'Wipe',
    DeviceWipeRequest: 'Wipe request',
    DeviceInstallation: 'Install',
    DeviceBMCReset: 'BMC reset',
  },
  phases: {
    Pending: 'Waiting to start',
    Admitted: 'Starting',
    Dispatched: 'Sent to the site',
    Verifying: 'Verifying',
    /** A wipe request's: its wipes are made. */
    Wiping: 'Wiping',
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
  /** A running wipe's step, as the site reports it, in place of its phase. */
  steps: {
    Resuming: 'Resuming',
    BMCErasing: 'BMC erasing',
    PoweringOff: 'Powering off',
    ArmingBoot: 'Arming boot',
    PoweringOn: 'Powering on',
    AwaitingInstaller: 'Awaiting installer',
    InstallerRunning: 'Installer running',
    Erasing: 'Erasing',
    Verifying: 'Verifying',
    CheckingEvidence: 'Checking evidence',
    Undoing: 'Undoing',
    Inspecting: 'Inspecting',
    BurningIn: 'Burning in',
    WritingImage: 'Writing image',
    WritingBootData: 'Writing boot data',
    RestartingToDisk: 'Restarting to disk',
    AwaitingFirstBoot: 'Awaiting first boot',
  } as Record<string, string>,
  /** Since the server's last report: "report 2 min ago". */
  reported: (age: string) => `report ${age} ago`,
  /** The step line's tooltip. */
  stepHint: (since: string, due?: string, last?: string) => [`Step since ${since}`, due && `due ${due}`, last ? `last report ${last}` : 'no report yet'].filter(Boolean).join(' · '),
  timing: {
    stalled: (age: string) => `No report for ${age}`,
    stalledHint: 'The installer posts at least every 5 minutes while it runs. Check the server\'s console and the site.',
    slow: 'Taking longer than expected',
    slowHint: (expected: string) => `Past its expected ${expected}.`,
    overdue: 'Needs action',
    overdueHint: (deadline: string) => `Past the deadline Fleet set when it admitted the operation (${deadline}). Fleet fails it shortly after; check the site.`,
  },
  columns: { server: 'Server', operation: 'Operation', started: 'Started (UTC)', deadline: 'Deadline (UTC)', request: 'Request', outcome: 'Outcome' },
  filters: { kind: 'Kind', facility: 'Facility', request: 'Request', server: 'Server', clear: 'Show all servers', all: 'All' },
  none: 'No operations running or ended in the last 24 hours.',
  noneForServer: 'No operations recorded for this server.',
  noneMatch: 'No operations match these filters.',
  unreadable: (kinds: string) => `These could not be read, so they are not listed: ${kinds}.`,
  blank: '—',
  unknown: 'Not known: custody could not be read',
  running: (count: number) => `${count.toLocaleString('en-US')} running`,
  ended: (count: number) => `${count.toLocaleString('en-US')} ended in the last 24 h`,
  /** One server's: every ended operation, however old. */
  endedAll: (count: number) => `${count.toLocaleString('en-US')} ended`,
  bulk: {
    title: 'Bulk requests',
    line: (action: string, done: number, total: number, running: boolean) => `${action} · ${done.toLocaleString('en-US')} of ${total.toLocaleString('en-US')} sent${running ? '' : ' · finished'}`,
    open: 'Open results in All servers',
    filter: 'Show its operations',
    hint: 'A bulk request runs in this tab and is one group here; its power operations carry its request ID.',
  },
} as const;

/**
 * The Server page's operation banner: one row under the header's facts line
 * while an install, wipe, BMC reset or qualification runs, or after one ended
 * in a way that needs action. Leads are noun-first ("Install stalled"); only a
 * running step leads with a verb ("Installing Debian 12"). The Next text is
 * the API's own sentence (progress.stalledMessage, progress.overdueMessage,
 * outcome.nextMessage), never written here. Staff only.
 */
export const OPERATION_BANNER_WORDS = {
  kinds: {
    DeviceInstallation: { noun: 'Install', running: 'Installing', rerun: 'Reinstalling' },
    DeviceWipe: { noun: 'Wipe', running: 'Wiping', rerun: 'Wiping' },
    DeviceBMCReset: { noun: 'BMC reset', running: 'Resetting the BMC', rerun: 'Resetting the BMC' },
    DeviceCommissioning: { noun: 'Qualification', running: 'Qualifying', rerun: 'Qualifying' },
  },
  waiting: (noun: string) => `${noun} waiting to start`,
  starting: (noun: string) => `${noun} starting`,
  resuming: (noun: string) => `${noun} resuming`,
  stopping: (noun: string) => `${noun} stopping`,
  stalled: (noun: string) => `${noun} stalled`,
  overdue: (noun: string) => `${noun} overdue`,
  /**
   * An ended lead: "Install failed". An install's Unknown reads "not
   * confirmed", the word INSTALL_RESULT_WORDS uses for the same outcome.
   * Wipes, BMC resets and qualifications have no result table yet, so they
   * keep "result unknown".
   */
  ended: { Failed: 'failed', Refused: 'refused', Unknown: 'result unknown', Interrupted: 'interrupted', Stopped: 'stopped' } as Record<string, string>,
  endedByKind: { DeviceInstallation: { Unknown: 'not confirmed' } } as Partial<Record<string, Record<string, string>>>,
  /** After an ended lead, muted: "at Writing image". */
  at: (step: string) => `at ${step}`,
  soFar: (duration: string) => `${duration} so far`,
  noReport: (duration: string) => `No report for ${duration}`,
  /** Before an absolute time. */
  mustFinishBy: 'Must finish by',
  wasDue: 'Was due',
  /** An ended operation's disk effect, from DISK_EFFECT_WORDS's label: "Disk may have changed", "Nothing sent". */
  disk: (effect: string, label: string) => (effect === 'NothingSent' ? label : `Disk ${label.charAt(0).toLowerCase()}${label.slice(1)}`),
  /** status.waiting.reason, as staff read it. */
  waitingFor: {
    PredecessorInstalling: 'Waiting for the install before it',
    ServerBusy: 'Waiting for earlier work',
    ServerCheck: 'Checking the server',
    SiteUnavailable: 'Site not ready',
    AddressUnavailable: 'Waiting for an address',
    WaitingForSite: 'Waiting for the site',
    Delayed: 'Delayed',
  } as Record<string, string>,
  next: 'Next:',
  open: 'Open detail',
  unreadable: 'Operations could not be read',
  unreadableTip: "This server's operations could not be listed, so one may be running. Reload to try again.",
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

// ---- Operating system, operation outcomes and progress (both portals) ----
//
// Labels only. Every sentence about why, what next or what an install waits for
// is the API's own (an outcome's cause.message and retry.reason, a waiting
// install's Ready message, a step's stalledMessage), and readers in
// machine-status.ts return it as written.

/** A Machine's status.operatingSystem.state. */
export type OsStateKey = 'NotInstalled' | 'ExistingSystem' | 'Waiting' | 'Installing' | 'Reinstalling' | 'Installed' | 'Unknown' | 'Erasing';

export const OS_STATE_WORDS: Record<OsStateKey, MachineWords> = {
  NotInstalled: { staff: 'Not installed', customer: 'Not installed' },
  ExistingSystem: { staff: 'Existing system', customer: 'Existing system' },
  Waiting: { staff: 'Waiting', customer: 'Waiting' },
  Installing: { staff: 'Installing', customer: 'Installing' },
  Reinstalling: { staff: 'Reinstalling', customer: 'Reinstalling' },
  Installed: { staff: 'Installed', customer: 'Installed' },
  Unknown: { staff: 'OS unknown', customer: 'OS unknown' },
  Erasing: { staff: 'Erasing', customer: 'Erasing' },
};

/**
 * Why a server's boot disk reads Unknown, by the API's reason code
 * (status.operatingSystem.reason on a ServerStatus): one short staff
 * sentence each, the OS row's tooltip. A code not here reads `other`.
 */
export const DISK_OS_REASON_WORDS = {
  reasons: {
    NotRecorded: 'No install or wipe has recorded this disk yet.',
    InstallNotCompleted: 'An install ended without success and may have written the disk.',
    ImageNotRecorded: 'An install succeeded, but its image was not recorded.',
    WipeNotProven: 'The wipe finished, but it did not prove every drive was erased.',
    WipeNotCompleted: 'A wipe ended without proof and may have changed the disk.',
    DisksWiped: 'Only the other disks were wiped, so this one is unproven.',
    DriveMoved: 'One of its drives was read in another server since.',
    DeviceRecreated: "This server's record was deleted and created again, so it may be a different machine.",
    DrivesChanged: 'Its drives changed since the disk was recorded.',
  } as Record<string, string>,
  other: 'Nothing proves what is on the disk.',
};

/**
 * The marker beside the OS state while status.operatingSystem.lastFailure is
 * set, by the attempt's result. Never a state of its own. Only Failed is red;
 * a Cancelled attempt, or a result not here, has no marker.
 */
export const LAST_INSTALL_WORDS: Record<'Failed' | 'Interrupted' | 'NotConfirmed' | 'NotAccepted', MachineWords> = {
  Failed: { staff: 'Last install failed', customer: 'Last install failed' },
  Interrupted: { staff: 'Last install interrupted', customer: 'Last install interrupted' },
  NotConfirmed: { staff: 'Last install not confirmed', customer: 'Last install not confirmed' },
  NotAccepted: { staff: 'Last install refused', customer: 'Last install not accepted' },
};

/** An Installation's status.outcome.result. NotAccepted is the same outcome staff call Install refused. */
export type InstallResultKey = 'Installed' | 'Failed' | 'NotAccepted' | 'NotConfirmed' | 'Interrupted' | 'Cancelled';

export const INSTALL_RESULT_WORDS: Record<InstallResultKey | 'Replaced', MachineWords> = {
  Installed: { staff: 'Installed', customer: 'Installed' },
  Failed: { staff: 'Install failed', customer: 'Install failed' },
  NotAccepted: { staff: 'Install refused', customer: 'Install not accepted' },
  NotConfirmed: { staff: 'Install not confirmed', customer: 'Install not confirmed' },
  Interrupted: { staff: 'Install interrupted', customer: 'Install interrupted' },
  Cancelled: { staff: 'Install cancelled', customer: 'Install cancelled' },
  /** The phase Replaced: a later install succeeded on the same disk. */
  Replaced: { staff: 'Replaced', customer: 'Replaced' },
};

/** Whose side an outcome's cause is on (cause.side), for a short label. */
export const CAUSE_SIDE_WORDS: Record<'NeedsYou' | 'ProviderSide', MachineWords> = {
  NeedsYou: { staff: 'Customer side', customer: 'Needs your action' },
  ProviderSide: { staff: 'Provider side', customer: "On Datum's side" },
};

/** A device operation's status.outcome.result (DeviceInstallation, DeviceWipe, DeviceCommissioning, DeviceBMCReset). Staff only. */
export type OperationResultKey = 'Succeeded' | 'Failed' | 'Refused' | 'Interrupted' | 'Unknown' | 'Stopped' | 'Cancelled';

export const OPERATION_RESULT_WORDS: Record<OperationResultKey, { staff: string; customer: null }> = {
  Succeeded: { staff: 'Succeeded', customer: null },
  Failed: { staff: 'Failed', customer: null },
  Refused: { staff: 'Refused', customer: null },
  Interrupted: { staff: 'Interrupted', customer: null },
  Unknown: { staff: 'Result unknown', customer: null },
  Stopped: { staff: 'Stopped', customer: null },
  Cancelled: { staff: 'Cancelled', customer: null },
};

/** An outcome's diskEffect: a short label for a row, and the sentence for a panel. */
export type DiskEffectKey = 'NothingSent' | 'Unchanged' | 'MayHaveChanged' | 'Written';

export const DISK_EFFECT_WORDS: Record<DiskEffectKey, { label: string; sentence: string }> = {
  NothingSent: { label: 'Nothing sent', sentence: 'Nothing reached the server.' },
  Unchanged: { label: 'Unchanged', sentence: "The disk wasn't changed." },
  MayHaveChanged: { label: 'May have changed', sentence: 'The disk may have been changed.' },
  Written: { label: 'Written', sentence: 'The disk was written.' },
};

/** The five customer steps of an install (Installation status.progress.steps), in order. */
export type InstallStepKey = 'WaitingForSite' | 'PreparingServer' | 'StartingInstaller' | 'WritingDisk' | 'FirstBoot';

export const INSTALL_STEP_WORDS: Record<InstallStepKey, MachineWords> = {
  WaitingForSite: { staff: 'Waiting for the site', customer: 'Waiting for the site' },
  PreparingServer: { staff: 'Preparing the server', customer: 'Preparing the server' },
  StartingInstaller: { staff: 'Starting the installer', customer: 'Starting the installer' },
  WritingDisk: { staff: 'Writing the disk', customer: 'Writing the disk' },
  FirstBoot: { staff: 'First boot', customer: 'First boot' },
};

/** The customer step of a release erase (Machine status.release.erase.step). */
export type EraseStepKey = 'Preparing' | 'StartingEraser' | 'Erasing' | 'Verifying';

export const ERASE_STEP_WORDS: Record<EraseStepKey, MachineWords> = {
  Preparing: { staff: 'Preparing the server', customer: 'Preparing the server' },
  StartingEraser: { staff: 'Starting the eraser', customer: 'Starting the eraser' },
  Erasing: { staff: 'Erasing disks', customer: 'Erasing disks' },
  Verifying: { staff: 'Verifying', customer: 'Verifying' },
};

/** A step's state, read out beside its mark. Stalled is a reader's, never the API's. */
export type StepStateKey = 'Pending' | 'Running' | 'Stopping' | 'Done' | 'Skipped' | 'Failed' | 'Cancelled' | 'Unknown' | 'Stalled';

export const STEP_WORDS = {
  states: {
    Pending: 'Not started',
    Running: 'In progress',
    Stopping: 'Stopping',
    Done: 'Done',
    Skipped: 'Skipped',
    Failed: 'Failed',
    Cancelled: 'Cancelled',
    Unknown: 'Unknown',
    Stalled: 'Stalled',
  } satisfies Record<StepStateKey, string>,
  /** The done steps folded into one row. */
  folded: (count: number) => `${count} steps`,
  more: (count: number) => `${count} more`,
  lastReport: 'Server last reported',
  noReport: 'No report from the server yet',
  deadline: 'Must finish by',
  stepDeadline: 'This step must finish by',
  stalledTitle: 'No report for over 10 minutes',
  soFar: (duration: string) => `${duration} so far`,
} as const;

/** A drive's erase during a release (Machine status.storage.drives[].erase.state). */
export const DRIVE_ERASE_WORDS: Record<'Pending' | 'Erasing' | 'Erased' | 'Failed', MachineWords> = {
  Pending: { staff: 'Waiting to erase', customer: 'Waiting to erase' },
  Erasing: { staff: 'Erasing', customer: 'Erasing' },
  Erased: { staff: 'Erased', customer: 'Erased' },
  Failed: { staff: 'Erase failed', customer: 'Erase failed' },
};

export const DRIVE_WORDS = {
  boot: 'Boot disk',
  sizeUnknown: 'Size not reported',
  percent: (value: number) => `${value}%`,
  details: (drive: string) => `Details of ${drive}`,
} as const;

/** The power reading's labels. The reason a request is slow is the PowerRequestFulfilled message. */
export const POWER_READING_WORDS = {
  pending: { On: 'Powering on', Off: 'Powering off' },
  staleTitle: 'Power reading is out of date',
  slowTitle: 'Waiting for the server to respond',
  lastRead: 'Last read',
  read: 'Read',
  requested: 'Requested',
} as const;

/** The release erase, once its result proved it. */
export const ERASE_WORDS = {
  title: 'Erase steps',
  proven: 'Disks erased',
} as const;

/**
 * The three conditions Fleet copies from the network onto each interface
 * (Machine status.network.interfaces[].conditions), in the order they come
 * true. Each has a customer sentence for while it waits and once it failed.
 */
export const NETWORK_ATTACH_STEPS = ['Allocated', 'Prepared', 'Programmed'] as const;

export const NETWORK_ATTACH_WORDS: Record<(typeof NETWORK_ATTACH_STEPS)[number], { waiting: string; failing: string }> = {
  Allocated: { waiting: "The network hasn't given this port its addresses yet.", failing: "The network couldn't give this port its addresses." },
  Prepared: { waiting: 'The network is preparing this port.', failing: "The network couldn't prepare this port." },
  Programmed: { waiting: 'The switch port is being set up.', failing: "The switch port couldn't be set up." },
};

/** The Network card: one row per port. */
export const NETWORK_WORDS = {
  title: 'Network',
  public: 'Public',
  /** The one mark of a port that attaches, and of one that failed to. */
  waiting: 'Connecting',
  failing: 'Not attached',
  waitingTitle: 'Waiting for the network',
  failingTitle: "The network couldn't attach this port",
  since: 'Since',
  mac: 'MAC',
  mtu: 'MTU',
  gateway: 'Gateway',
  routes: 'Routes',
  dns: 'DNS',
  search: 'Search',
  route: (destination: string, gateway?: string) => {
    const where = destination === '0.0.0.0/0' || destination === '::/0' ? 'Default' : destination;
    return gateway ? `${where} via ${gateway}` : where;
  },
  details: (port: string) => `Details of ${port}`,
  none: 'No ports reported',
  /** The server's own addresses, above its ports. */
  addresses: 'Addresses',
  /** A muted mark on the address to connect to, never a pill. */
  primary: 'Primary',
  /** A private address, such as one on the site's internal network. */
  internal: 'Internal',
} as const;

/** The Storage card: one row per drive, numbered as the bays of the server's front. */
export const STORAGE_WORDS = {
  title: 'Storage',
  bay: (n: number) => `Bay ${n}`,
  none: 'No drives reported',
} as const;

/** The rows under how an install ended. The cause and the disk are the API's sentence and the shared disk label. */
export const OUTCOME_FACT_WORDS = {
  cause: 'Cause',
  disk: 'Disk',
  next: 'Next',
  /** Title of a Try again that is not offered; the reason is the API's retry.reason. */
  /** Why Try again isn't offered, with the API's reason, a clause such as "the provider must act first". */
  retryRefused: (reason?: string) => (reason ? `Can't try the same install again because ${reason.replace(/[.\s]+$/, '')}.` : "Can't try the same install again."),
} as const;

/** The copyable command block. */
export const COMMAND_WORDS = {
  copy: (command: string) => `Copy ${command}`,
  copyShort: 'Copy',
  copied: 'Copied',
} as const;
