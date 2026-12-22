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

/** The reason Fleet writes on Ready when it binds a server without installing or powering it. */
export const ALLOCATION_ONLY_REASON = 'AllocationOnly';

/** The reason Fleet writes on Ready when it cannot show that nothing ran on an allocation-only server being released. */
export const RELEASE_UNPROVEN_REASON = 'ReleaseUnproven';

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
    sentence: "The server's power can't be read right now, so it isn't known whether the server is on or off.",
  },
  failed: {
    staff: 'Power request failed',
    customer: 'Power request failed',
    sentence: "The last power request failed and won't be repeated. Choose Power on or Power off to ask again.",
  },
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
  dedicatedSince: 'Dedicated to you since',
  releasingSince: 'Releasing since',
  /** The server is observed on, and an operating system is installed. */
  running: 'Running',
  /** The page offers a first install. */
  readyForSystem: 'Ready for an operating system',
  /** The customer holds the server, and nothing is known to run on it. Power is said only when it was observed. */
  assigned: { On: 'Assigned · on', Off: 'Assigned · off', Unknown: 'Assigned' },
  menus: { power: 'Power', more: 'More', restart: 'Restart', release: 'Release', turn: { On: 'Power on', Off: 'Power off' } },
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
    addressAtFirstBoot: 'Address set at first boot',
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
    /** Shown for as long as any reading is not measured. */
    sample: 'Sample data',
    range: 'Time range',
    ranges: { '1h': '1 hour', '24h': '24 hours', '7d': '7 days' },
    names: { power: 'Power draw', fan: 'Fan speed' },
    average: 'Average',
    peak: 'Peak',
    now: 'Now',
    chart: (name: string, range: string, sample: boolean, now: string, average: string, peak: string) =>
      `${name}, last ${range}${sample ? ', sample data' : ''}. Now ${now}, average ${average}, peak ${peak}.`,
    chartFailed: "Couldn't load the chart",
    chartLoading: 'Loading the chart',
  },
  details: {
    title: 'Details',
    type: 'Machine type',
    typeDiffers: (requested: string) => `Differs from the requested ${requested}`,
    class: 'Class',
    gpus: 'GPUs',
    drives: 'Drives',
    interfaces: 'Interfaces',
    power: 'Power',
    powerReported: 'Power reported',
    location: 'Location',
    created: 'Created',
    noAddress: 'No address',
    notReady: 'Not ready',
    unnamedInterface: 'Unnamed interface',
  },
  history: {
    title: 'History',
    incomplete: "This may be incomplete. The machine's installs couldn't be read.",
    loading: 'Loading installs',
    created: 'Machine requested',
    accepted: 'Request accepted',
    assigned: 'Server assigned',
    requested: (image: string) => `${image} requested`,
    /** Fleet took the install on. It may not have begun on the server. */
    installAccepted: (image: string) => `${image} install accepted`,
    installed: (image: string) => `${image} installed`,
    failed: (image: string) => `${image} install failed`,
    /** The second of two installs asked for at about the same time. */
    notRun: (image: string) => `${image} install didn't run`,
    takenBack: (image: string) => `${image} install didn't run because the server was taken back`,
    /** No record is left of what the install did, so it may have run. */
    takenBackUnrecorded: (image: string) => `${image} install has no recorded result. The server was taken back.`,
    released: 'Release requested',
  },
} as const;

// ---- Operating system slot and install dialog (customer machine page) ----

/**
 * Every word of the Operating system slot, the install dialog and the lines
 * other dialogs add while an install runs. Customer pages never show an
 * Installation's messages, only these.
 */
export const INSTALL_WORDS = {
  title: 'Operating system',
  loading: 'Loading the operating system',
  loadFailed: "Couldn't load the operating system",
  refreshWhat: 'the operating system',
  retry: 'Retry',
  none: 'Not installed',
  /** With the button of a first install. */
  start: 'Install an operating system to start using it',
  startNote: 'Pick an image and add your SSH key. It takes about 20 minutes, then you can log in.',
  /** Fleet does not install on this server (AllocationOnly). */
  unavailable: "Operating system installs aren't set up for this server yet. Contact support.",
  /** The release of an allocation-only server is not confirmed (ReleaseUnproven). It claims nothing about the disk. */
  releaseUnproven: "This machine is still being released, so nothing can be installed on it.",
  /** The server ran a workload before Fleet took it over (ADOPTED_REASONS). */
  existing: 'Existing system',
  /** The Machine holds no server, so nothing can be said of a disk. */
  noServer: 'No server assigned',
  waiting: 'Waiting',
  installing: (image: string) => `Installing ${image}`,
  soFar: (time: string) => `${time} so far`,
  /** A finished install whose record is gone, so its image and date are not known. */
  installed: 'Installed',
  addressNote: 'Address at first boot',
  loginMissing: 'No login reported',
  hostKeyNote: 'If SSH refuses to connect after the reinstall',
  copy: (command: string) => `Copy ${command}`,
  copied: 'Copied',
  copyShort: 'Copy',
  failed: 'Install failed',
  reinstallFailed: 'Reinstall failed',
  diskUnchanged: "The disk wasn't changed.",
  diskChanged: 'The disk may have been changed.',
  /** The failed install shown left the disk alone, and one before it may not have. */
  diskChangedEarlier: 'An earlier install may have changed the disk.',
  previousGone: 'The previous system may be gone.',
  previousKept: 'The previous system is still installed.',
  /** The server was taken back, and the install may have run (ServerTakenBack with a changed disk). */
  takenBackUnrecorded: "The provider took the server back, and there's no record of what this install did. To install, use another machine.",
  /** The second of two installs asked for at about the same time. */
  secondWaiting: 'A second install was also requested. It waits for this one to end.',
  secondRefused: "A second install was also requested. It didn't run, because another one ran first.",
  actions: { install: 'Install operating system', reinstall: 'Reinstall', retry: 'Try again', cancel: 'Cancel' },
  powerOff: 'Not available while an operating system is installing',
  releaseNote: 'An install is running. The release waits until it ends.',
  dialog: {
    title: 'Install an operating system',
    image: 'Image',
    chooseImage: 'Choose an image',
    noImages: 'No images are available to this project yet',
    imagesFailed: "Couldn't load images",
    imagesLoading: 'Loading images',
    keys: 'SSH public keys',
    keysHint: 'One per line, up to 5. Anyone who can view this project can see them.',
    keysPlaceholder: 'ssh-ed25519 AAAA...',
    disk: 'Disk',
    diskValue: "This server's install disk",
    erased: 'Everything on this disk is erased.',
    confirm: (machine: string) => `Type ${machine} to confirm`,
    confirmMismatch: "The name doesn't match.",
    cancel: 'Cancel',
    submit: 'Install',
    submitting: 'Requesting...',
    requested: (image: string, machine: string) => `Requested ${image} on ${machine}`,
  },
  keys: {
    none: 'Add at least one SSH public key.',
    tooMany: 'Add at most 5 keys.',
    private: 'This is a private key. Remove it and paste the public key, from the file that ends in .pub.',
    options: (line: number) => `Line ${line}: remove the options before the key type.`,
    type: (line: number) => `Line ${line}: not an SSH public key. It should start with a type such as ssh-ed25519.`,
    several: (line: number) => `Line ${line}: more than one key. Put each key on its own line.`,
    rsaSize: (line: number) => `Line ${line}: an RSA key must have 2048 to 16384 bits. Use another key.`,
    malformed: (line: number) => `Line ${line}: the key is incomplete or damaged. Copy it again.`,
  },
  errors: {
    keysUnsupported: "Installs with SSH keys aren't available here yet. Nothing was requested.",
    forbidden: "You don't have permission to install on this machine.",
    refused: "The install wasn't accepted. Nothing was requested.",
    replaced: (machine: string) => `${machine} was released, and a new machine has its name. Nothing was requested.`,
    unavailable: (machine: string) => `${machine} has changed, so an operating system can't be installed on it. Nothing was requested.`,
    unchecked: "This machine couldn't be checked. Nothing was requested. Try again.",
    unconfirmed: "The install couldn't be confirmed. Check the machine's page before you try again.",
  },
  cancel: {
    done: 'Install request removed',
    changed: 'The install already started or changed, so it was not cancelled.',
    forbidden: "You don't have permission to cancel this install.",
    failed: "Couldn't cancel the install.",
  },
} as const;

/** What a waiting install waits for, by the reason Fleet writes on it (internal/staging/installation.go, internal/catalog). */
export const INSTALL_WAIT_WORDS: Record<string, string> = {
  MachineNotBound: 'For a server to be assigned',
  MachineNotFound: 'For the machine to be ready',
  MachineDeleting: 'For the machine to be ready',
  InstallationInProgress: 'For another install to end',
  PredecessorInstalling: 'For another install to end',
  ServerBusy: 'For earlier work on the server to end',
  AwaitingAdmission: 'For the server to be free',
  AddressUnavailable: 'For a network address',
  SiteUnavailable: "For the server's site to answer",
  AuthorizationUnavailable: 'For an access check',
  InstallationDelayed: 'Delayed, still trying',
};
export const INSTALL_WAIT_DEFAULT = 'To start';

const FAILED = {
  prepared: "The checks for this install didn't pass. Contact support.",
  network: "The network an install needs couldn't be set up. Contact support.",
  target: "This server can't be installed right now. Contact support.",
  connection: "A trusted connection to the server couldn't be made. Contact support.",
  controller: "The server's management controller couldn't be reached.",
  delivery: "There's no working way to install on this server. Contact support.",
  keys: "The first-boot data for this install couldn't be used.",
  image: "This image can't be installed on this server. Choose another image.",
  imageGone: "This image isn't available to the project any more. Choose another image.",
  replaced: 'The machine this install was for was replaced.',
} as const;

/** The reason Fleet ends an install with when the Machine's server was taken back before it ran. */
export const SERVER_TAKEN_BACK_REASON = 'ServerTakenBack';

/**
 * What happened to a failed install, by the reason Fleet writes on it. The
 * causes follow internal/staging/installation_result.go. A reason that is not
 * here reads as INSTALL_FAILURE_DEFAULT.
 */
export const INSTALL_FAILURE_WORDS: Record<string, string> = {
  StepFailed: "The installation couldn't be finished.",
  DeadlineExceeded: "The installation didn't finish in the time allowed.",
  InvalidEvidence: "The result of the installation couldn't be confirmed.",
  Withdrawn: 'The installation was withdrawn before it reached the server.',
  Stale: 'The time for the installation ran out.',
  Expired: "The installation didn't start in time.",
  Superseded: 'Newer work on the server replaced this installation.',
  Stopped: 'The installation was stopped. Contact support.',
  OlderWorkerRunning: "Earlier work on the server didn't stop in time.",
  DeviceUnplaced: 'No site was ready to run the installation.',
  OperationInProgress: 'Other work was running on the server.',
  HolderMismatch: "It couldn't be confirmed that this machine holds its server. Contact support.",
  AdoptedDevice: 'The server is protected because it may run an existing workload. Contact support.',
  DeviceNotActive: "The server isn't in service. Contact support.",
  DeviceIdentityMismatch: "The server's identity couldn't be confirmed. Contact support.",
  TargetDisksUnknown: "The server's disks couldn't be confirmed as ready. Contact support.",
  InstallDownloadUnpinned: FAILED.image,
  ImageIncompatible: FAILED.image,
  ImageNotFound: FAILED.imageGone,
  ImageNotEntitled: FAILED.imageGone,
  ImageWithdrawn: FAILED.imageGone,
  TargetUnsupported: FAILED.target,
  UnsupportedKind: FAILED.target,
  UnsupportedInstallation: FAILED.target,
  AllocationOnly: "Operating system installs aren't set up for this server yet. Contact support.",
  CreatedBeforeAdoption: 'The installation was requested before the machine had its server.',
  MachineReplaced: FAILED.replaced,
  MachineConflict: FAILED.replaced,
  CredentialMissing: FAILED.connection,
  PinNotApproved: FAILED.connection,
  PublicKeyMismatch: FAILED.connection,
  SharedPublicKey: FAILED.connection,
  NotEnrolled: FAILED.connection,
  BMCUnavailable: FAILED.controller,
  BMCSystemUnanswered: FAILED.controller,
  InputMismatch: FAILED.prepared,
  InputsUnreadable: FAILED.prepared,
  ServiceInstallInputs: FAILED.prepared,
  DeliveryInputsMismatch: FAILED.prepared,
  CreatorNotPermitted: FAILED.prepared,
  NameMismatch: FAILED.prepared,
  SnapshotInvalid: FAILED.prepared,
  BootInterfaceUnknown: FAILED.network,
  BootAddressUnavailable: FAILED.network,
  BootAddressClaimMismatch: FAILED.network,
  UnsupportedBootAddressClaim: FAILED.network,
  BootNetworkRequired: FAILED.network,
  BootNetworkUnsupported: FAILED.network,
  ReportAddressRequired: FAILED.network,
  DeliveryMethodNotOffered: FAILED.delivery,
  DeliveryMethodUnqualified: FAILED.delivery,
  DeliveryMethodMismatch: FAILED.delivery,
  VirtualMediaTLSUnverified: FAILED.delivery,
  MediaWindowRefused: FAILED.delivery,
  SSHKeyInvalid: "One of the SSH keys couldn't be used. Try again with another key.",
  SSHLoginUnavailable: "SSH login isn't available at this location yet. Nothing was installed.",
  [SERVER_TAKEN_BACK_REASON]: 'The provider took the server back before the install started. Nothing was installed. To install, use another machine.',
  BootstrapUnsupported: "SSH keys can't be delivered to this server yet.",
  BootstrapUnavailable: FAILED.keys,
  BootstrapUnverified: FAILED.keys,
  BootstrapNotFound: FAILED.keys,
  BootstrapInvalid: FAILED.keys,
  BootstrapDigestMismatch: FAILED.keys,
};
export const INSTALL_FAILURE_DEFAULT = "The installation didn't complete.";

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
export type ServerFacetKey = 'stage' | 'health' | 'reason' | 'capacity' | 'facility' | 'rack' | 'model' | 'offering' | 'held' | 'customer' | 'operation';

export const SERVER_FACET_WORDS: Record<ServerFacetKey, string> = {
  stage: 'Stage',
  health: 'Health',
  reason: 'Reason',
  facility: 'Site › Facility',
  rack: 'Rack',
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
export type ServerGroupKey = 'none' | 'facility' | 'rack' | 'stage' | 'offering' | 'customer';

export const SERVER_GROUP_WORDS: Record<ServerGroupKey, string> = {
  none: 'No grouping',
  facility: 'Facility',
  rack: 'Rack',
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
  stage: 'Stage',
  /** The mark after a stage the records imply, and its footnote under the table. */
  fromRecordsMark: '*',
  fromRecordsNote: '* Stage from records: Fleet has no current summary for these servers, so their health reads Unknown.',
  health: 'Health',
  operation: 'Operation',
  customer: 'Customer',
  machine: 'Machine',
  offering: 'Offering',
  model: 'Model',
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
      mount: (mount: string) => `Mount: ${mount}`,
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
    invalid: (detail: string) => `Refused: ${detail}`,
    other: (detail: string) => `The API refused the change: ${detail}`,
  },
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
