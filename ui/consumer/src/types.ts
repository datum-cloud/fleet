// View model for the machine list. The wire shape is the shared
// metal.datumapis.com/v1alpha1 Machine in ui/shared/fleet-api.ts.

import { findCondition, isConditionTrue, type Condition } from '../../shared/conditions';
import type {
  Machine as RawMachine,
  MachineClass as RawMachineClass,
  MachineProfile as RawMachineProfile,
  NetworkInterfaceStatus,
} from '../../shared/fleet-api';
import { toServerHardware, type ServerHardware } from './hardware';
import {
  currentPower,
  powerSource,
  readDrive,
  readErase,
  readOsStatus,
  readPorts,
  readPower,
  type DriveView,
  type EraseView,
  type OsStatusView,
  type PortView,
  type PowerSource,
  type PowerView,
} from '../../shared/machine-status';
import { customerAddresses, readMachineAddresses, type AddressView } from '../../shared/addresses';
import { summarizeProfile, type ProfileSummary } from '../../shared/profile-summary';
import {
  ADOPTED_REASONS,
  CUSTODY_LOST_REASON,
  MACHINE_PAGE_WORDS,
  MACHINE_STEP_WORDS,
  MACHINE_WORDS,
  REASON_WORDS,
  STEP_STATE_WORDS,
  machineWordKey,
  reclaimedCondition,
  type MachineWordKey,
} from '../../shared/wording';

export type { AddressView, Condition, RawMachine };

export type MachinePhase = 'Pending' | 'Bound' | 'Ready' | 'Releasing' | 'Rejected';

export interface Machine {
  name: string;
  phase: MachinePhase;
  phaseReason?: string;
  /** The shared machine word (ui/shared/wording.ts): what the status reads on every page. */
  word: MachineWordKey;
  machineClass: string;
  machineProfile: string;
  location: string;
  /** Requested power state (spec): the lasting setting. Absent when the Machine leaves its power unmanaged. */
  powerIntent?: 'On' | 'Off';
  /**
   * The current power: the reading, or Unknown once it is stale. Absent until
   * reported, and without a server. For decisions; `power` is what is shown.
   */
  powerObserved?: 'On' | 'Off' | 'Unknown';
  /** What readPower reads, kept so the page reads it again as the reading ages. Absent without a server. */
  powerSource?: PowerSource;
  /** The one OS status (status.operatingSystem); absent while the Machine holds no server. */
  os?: OsStatusView;
  /** Requested CPU pinned in status.requestedHardware; absent until resolved. */
  cpu?: string;
  /** Requested memory pinned in status.requestedHardware; absent until resolved. */
  memory?: string;
  /**
   * The server's own addresses (status.addresses): primary first, then IPv4
   * before IPv6. Empty while the Machine holds no server.
   */
  serverAddresses: AddressView[];
  /** Every address to find the Machine by: the server's own, then each interface's, once each. */
  addresses: string[];
  createdAt?: string;
  /** Tells this Machine from an earlier one of the same name. */
  uid?: string;
}

// Ready is 'ok', drawn in a neutral colour: green is kept for verified
// state, which the consumer UI has none of.
export type StatusTone = 'ok' | 'warning' | 'danger' | 'muted';

const WORD_TONE: Record<MachineWordKey, StatusTone> = {
  pending: 'muted',
  waiting: 'warning',
  // Planned and reserved, not delivered yet: a calm wait, never an error.
  'awaiting-delivery': 'muted',
  preparing: 'warning',
  ready: 'ok',
  allocated: 'ok',
  releasing: 'muted',
  'release-unproven': 'muted',
  reclaimed: 'muted',
  rejected: 'danger',
};

// Words for a Machine that is still changing: its status spins, and its list
// polls faster. An allocation-only Machine reads Ready and is settled.
const SETTLING = new Set<MachineWordKey>(['pending', 'waiting', 'preparing', 'releasing', 'release-unproven']);
export const isSettling = (word: MachineWordKey) => SETTLING.has(word);

/**
 * The label and colour a Machine's status shows as, in the list and on its
 * page. The label is the customer word from the shared wording table, so it
 * matches the word staff pages show beside theirs.
 */
export function machineStatus(machine: Pick<Machine, 'word'>): { tone: StatusTone; label: string } {
  return { tone: WORD_TONE[machine.word], label: MACHINE_WORDS[machine.word].customer };
}

// ---- Customer words for Fleet's condition reasons ----

// Condition messages are written for operators and can describe other
// tenants' capacity ("…allocated to another consumer"), so the consumer UI
// never renders one. Known reasons map to a short word from the shared
// wording table; any other reason shows a generic word, with the reason
// itself only in a tooltip.

// A Kubernetes reason is one CamelCase token. Anything else may be message
// text, so it is never shown, not even in a tooltip.
const REASON_TOKEN = /^[A-Za-z][A-Za-z0-9]*$/;

export interface ReasonText {
  word: string;
  /** The raw reason, only when it is unmapped and a plain token. */
  tooltip?: string;
}

/** The customer word for a condition reason; `fallback` when it has none. */
export function reasonText(reason: string | undefined, fallback: string): ReasonText {
  const word = reason ? REASON_WORDS[reason]?.customer : undefined;
  if (word) return { word };
  return { word: fallback, tooltip: reason && REASON_TOKEN.test(reason) ? reason : undefined };
}

// Only an explicit True moves a machine past Pending. A deleted machine stays
// listed, held by Fleet's finalizer, until release and cleanup complete.
export function machinePhase(
  conditions: Condition[],
  deleting = false
): { phase: MachinePhase; reason?: string } {
  const isTrue = (type: string) => isConditionTrue(conditions, type);
  if (deleting) return { phase: 'Releasing' };
  const accepted = findCondition(conditions, 'Accepted');
  if (accepted?.status === 'False') return { phase: 'Rejected', reason: accepted.reason };
  if (isTrue('Ready')) return { phase: 'Ready' };
  if (isTrue('Bound')) return { phase: 'Bound', reason: findCondition(conditions, 'Ready')?.reason };
  return { phase: 'Pending', reason: findCondition(conditions, 'Bound')?.reason };
}

const interfaceAddresses = (i: NetworkInterfaceStatus): string[] =>
  (i.addresses ?? []).map((a) => a.address).filter(Boolean);

// The CRD leaves interfaces and allocated hardware open, and a status can be
// read while it is still being filled in, so a nested field the wire type
// requires may be missing. One such Machine must not fail the whole list.
export function toMachine(raw: RawMachine): Machine {
  const conditions = raw.status?.conditions ?? [];
  const deleting = !!raw.metadata.deletionTimestamp;
  const { phase, reason } = machinePhase(conditions, deleting);
  const word = machineWordKey(conditions, deleting);
  // Listings show what was requested, never a guess: an unresolved request
  // stays blank rather than falling back to the profile or allocation.
  const requested = raw.status?.requestedHardware;
  const cpu = [requested?.cpu?.cores && `${requested.cpu.cores} cores`, requested?.cpu?.architecture];
  const held = hasServer({ word, conditions, assigned: !!raw.status?.allocatedHardware });
  // An address read before the server was taken back is no longer this machine's.
  const serverAddresses = held ? customerAddresses(readMachineAddresses(raw.status?.addresses)) : [];
  return {
    name: raw.metadata.name,
    phase,
    phaseReason: reason,
    machineClass: raw.spec.machineClassRef.name,
    machineProfile: raw.spec.machineProfileRef.name,
    location: raw.spec.locationRef.name,
    powerIntent: raw.spec.powerState,
    // What was last read of a server says nothing once the Machine has none.
    ...(held && {
      powerObserved: raw.status?.power?.state ? currentPower(readPower(raw, Date.now())) : undefined,
      powerSource: powerSource(raw),
    }),
    os: readOsStatus(raw.status?.operatingSystem),
    cpu: cpu.filter(Boolean).join(' · ') || undefined,
    memory: requested?.memory?.capacity,
    serverAddresses,
    addresses: [...new Set([...serverAddresses.map((a) => a.address), ...(raw.status?.network?.interfaces ?? []).flatMap(interfaceAddresses)])],
    createdAt: raw.metadata.creationTimestamp,
    uid: raw.metadata.uid,
    word,
  };
}

// ---- Catalog: what this project can deploy ----

export type { RawMachineClass, RawMachineProfile };

export interface CatalogProfile extends ProfileSummary {
  name: string;
  /** False when the class allows it but no profile of that name is in the project yet. */
  published: boolean;
}

export interface CatalogOffering {
  /** The project-local class name a machine references. */
  className: string;
  /** Unavailable offerings are listed so a missing publication is visible, not silent. */
  available: boolean;
  /** Fleet said this class can't resolve or was rejected, as opposed to not having answered yet. */
  failed: boolean;
  powerControl: boolean;
  profiles: CatalogProfile[];
  /** The Locations the class has servers in for this project, sorted. */
  locations: string[];
}

// Every class is the provider publisher's view of an offering, and is only
// usable once the publisher writes status.resolvedClass.
export function toCatalogOffering(
  raw: RawMachineClass,
  profiles: RawMachineProfile[]
): CatalogOffering {
  const conditions = raw.status?.conditions ?? [];
  const resolved = raw.status?.resolvedClass;
  const policy = resolved?.profilePolicy;
  const access = resolved?.access;

  const failed = findCondition(conditions, 'SourceResolved')?.status === 'False';
  const available = !!policy && !failed;

  const byName = new Map(profiles.map((p) => [p.metadata.name, p]));
  return {
    className: raw.metadata.name,
    available,
    failed,
    powerControl: !!access?.powerControl,
    locations: [...new Set((resolved?.locations ?? []).map(({ name }) => name).filter(Boolean))].sort(),
    profiles: (policy?.allowedProfiles ?? []).map(({ name }) => {
      const profile = byName.get(name);
      return profile
        ? { name, published: true, ...summarizeProfile(profile.spec) }
        : { name, published: false, cpu: '—', memory: '—', disks: 0, interfaces: 0 };
    }),
  };
}

export function toCatalog(classes: RawMachineClass[], profiles: RawMachineProfile[]): CatalogOffering[] {
  return classes
    .map((c) => toCatalogOffering(c, profiles))
    .sort((a, b) => a.className.localeCompare(b.className));
}

// ---- Machine detail ----

/** The conditions Fleet writes on a machine, in lifecycle order. */
export const MACHINE_CONDITIONS = ['Accepted', 'Bound', 'NetworkReady', 'Ready'] as const;

/** A lifecycle condition without its message, which is never shown. */
export interface MachineCondition {
  type: string;
  status: 'True' | 'False' | 'Unknown';
  reason?: string;
  lastTransitionTime?: string;
}

export interface MachineDetail extends Machine {
  /** Set while Fleet releases the machine after deletion. */
  deletingSince?: string;
  /** The profile Fleet accepted; differs from the request only if Fleet says so. */
  acceptedProfile?: string;
  placement?: string;
  /** True once Fleet has given the Machine a server, even before its hardware is reported. */
  assigned: boolean;
  /** The server's hardware; absent until there is a part to show. */
  hardware?: ServerHardware;
  /** What was asked for, shown until the server's own hardware is reported. */
  requested?: ServerHardware;
  hardwareObservedAt?: string;
  /** Each port of the server, with the network attached to it. */
  ports: PortView[];
  /** The Machine's drive summary, in bay order, with each drive's erase during a release. */
  drives: DriveView[];
  /** The name of the Installation the server runs. Fleet sets it on success only. */
  currentInstallation?: string;
  /** The release erase's customer steps, once it reports one, and whether its result proved it. */
  erase?: EraseView;
  /** The four lifecycle conditions, in order; others are not shown. */
  conditions: MachineCondition[];
}

export function toMachineDetail(raw: RawMachine): MachineDetail {
  const status = raw.status ?? {};
  const conditions = status.conditions ?? [];
  return {
    ...toMachine(raw),
    deletingSince: raw.metadata.deletionTimestamp,
    acceptedProfile: status.acceptedProfileRef?.name,
    placement: status.placement?.locationRef?.name,
    assigned: !!status.allocatedHardware,
    hardware: toServerHardware(status.allocatedHardware?.hardware, status.storage?.drives),
    requested: toServerHardware(status.requestedHardware),
    hardwareObservedAt: status.allocatedHardware?.observedAt,
    ports: readPorts(raw),
    drives: (status.storage?.drives ?? []).map((drive) => readDrive(drive)),
    currentInstallation: status.currentInstallationRef?.name,
    erase: readErase(raw),
    // An absent condition is Unknown. The message is dropped here so no
    // component can render it.
    conditions: MACHINE_CONDITIONS.map((type) => {
      const c = findCondition(conditions, type);
      if (!c) return { type, status: 'Unknown' as const };
      return { type, status: c.status, reason: c.reason, lastTransitionTime: c.lastTransitionTime };
    }),
  };
}

// ---- Why a Machine is not ready ----

const HOLD = MACHINE_PAGE_WORDS.hold;

export interface MachineHold {
  /** A customer word for what it waits for, or why it was refused. */
  word: string;
  /** The raw reason, when it has no customer word and is a plain token. */
  tooltip?: string;
}

/**
 * What a Machine waits for: the first lifecycle condition that is not True.
 * Absent once it is ready, handed over or being released. Messages are never
 * shown (see reasonText).
 */
export function machineHold(machine: Pick<MachineDetail, 'word' | 'conditions'>): MachineHold | undefined {
  const { word: status, conditions } = machine;
  if (isCustodyLost(conditions)) return { word: HOLD.custodyLost };
  if (!serverGone(machine)) {
    // Nothing is being prepared on a server that Fleet took over as it was.
    if (isExistingSystem(machine)) {
      return findCondition(conditions, 'NetworkReady')?.status === 'False' ? { word: HOLD.networkNotAttached } : undefined;
    }
    if (!['pending', 'waiting', 'awaiting-delivery', 'preparing'].includes(status)) return undefined;
  } else if (reclaimedCondition(conditions)) return { word: HOLD.reclaimed };
  const type = MACHINE_CONDITIONS.find((t) => findCondition(conditions, t)?.status !== 'True');
  if (!type) return undefined;
  const state = serverGone(machine) ? 'failed' : 'current';
  const { word, tooltip } = reasonText(findCondition(conditions, type)?.reason, STEP_STATE_WORDS[state].customer);
  return { word: type === 'NetworkReady' ? `${MACHINE_STEP_WORDS[type].customer}: ${word}` : word, tooltip };
}

type Conditions = Pick<MachineDetail, 'conditions'>;

const isCustodyLost = (conditions: MachineCondition[]) =>
  ['Bound', 'Ready'].some((type) => {
    const condition = findCondition(conditions, type);
    return condition?.status !== 'True' && condition?.reason === CUSTODY_LOST_REASON;
  });

/** The server ran a workload before Fleet took it over, and an install would erase it. */
export const isExistingSystem = ({ conditions }: Conditions) =>
  ADOPTED_REASONS.has(findCondition(conditions, 'Ready')?.reason ?? '');

/**
 * Whether the Machine was refused, or lost its server, also while it is being
 * released. What was reported of that server is no longer its own. These
 * reasons also replace the one that marks an existing system, so nothing may
 * then be said of a disk.
 */
export const serverGone = ({ conditions }: Conditions) =>
  !!reclaimedCondition(conditions) || findCondition(conditions, 'Accepted')?.status === 'False' || isCustodyLost(conditions);

/** Whether a server is still to come. One taken back, refused or lost is not replaced. */
export const serverComing = (machine: Pick<MachineDetail, 'word' | 'conditions'>) =>
  ['pending', 'waiting', 'awaiting-delivery'].includes(machine.word) && !serverGone(machine);

/** Whether the Machine has a server now. When it has none, the server card says so. */
export const hasServer = (machine: Pick<MachineDetail, 'word' | 'conditions' | 'assigned'>) =>
  !serverGone(machine) && !serverComing(machine) && (machine.assigned || isConditionTrue(machine.conditions, 'Bound'));

/**
 * How long the Machine has been getting ready: from its creation to `now`.
 * Absent without a creation time, and once Ready is True.
 */
export function elapsedMs(machine: Pick<MachineDetail, 'createdAt' | 'conditions'>, now: number): number | undefined {
  if (!machine.createdAt) return undefined;
  const ready = machine.conditions.find((c) => c.type === 'Ready');
  if (ready?.status === 'True') return undefined;
  const ms = now - Date.parse(machine.createdAt);
  return Number.isFinite(ms) && ms >= 0 ? ms : undefined;
}

/** "45 s", "9 min", "2 h 5 min", "3 d 4 h". */
export function formatElapsed(ms: number): string {
  const s = Math.floor(ms / 1000);
  if (s < 60) return `${s} s`;
  const min = Math.floor(s / 60);
  if (min < 60) return `${min} min`;
  const h = Math.floor(min / 60);
  if (h < 24) return min % 60 ? `${h} h ${min % 60} min` : `${h} h`;
  const d = Math.floor(h / 24);
  return h % 24 ? `${d} d ${h % 24} h` : `${d} d`;
}

/** The power reading as of `now`, for display. */
export const machinePower = (machine: Pick<Machine, 'powerSource'>, now: number): PowerView | undefined =>
  machine.powerSource && readPower(machine.powerSource, now);
