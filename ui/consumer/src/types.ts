// View model for the machine list. The wire shape is the shared
// metal.datumapis.com/v1alpha1 Machine in ui/shared/fleet-api.ts.

import { findCondition, isConditionTrue, type Condition } from '../../shared/conditions';
import type {
  Machine as RawMachine,
  MachineClass as RawMachineClass,
  MachineProfile as RawMachineProfile,
  NetworkInterfaceStatus,
} from '../../shared/fleet-api';
import { summarizeProfile, type ProfileSummary } from '../../shared/profile-summary';
import {
  MACHINE_STEP_WORDS,
  type PowerRequestKey,
  MACHINE_WORDS,
  REASON_WORDS,
  STEP_STATE_WORDS,
  machineWordKey,
  type MachineStepKey,
  type MachineWordKey,
} from '../../shared/wording';

export type { Condition, RawMachine };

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
  /** Requested power state (spec). */
  // powerIntent is absent when the Machine leaves its power unmanaged.
  powerIntent?: 'On' | 'Off';
  /** Observed power state (status); absent until reported. */
  powerObserved?: 'On' | 'Off' | 'Unknown';
  /**
   * True when Fleet reports the last power request failed. Nothing sets it
   * yet: the Machine's PowerRequestFulfilled condition carries the failure,
   * and the plugin does not read it. The page keeps the retry wording for
   * when it does.
   */
  powerFailed?: boolean;
  /** Requested CPU pinned in status.requestedHardware; absent until resolved. */
  cpu?: string;
  /** Requested memory pinned in status.requestedHardware; absent until resolved. */
  memory?: string;
  /** Every interface address Fleet reports, in interface order. */
  addresses: string[];
  createdAt?: string;
  /** The Installation the Machine runs or asked for; absent for an allocation-only Machine. */
  installation?: string;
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
  return {
    name: raw.metadata.name,
    phase,
    phaseReason: reason,
    machineClass: raw.spec.machineClassRef.name,
    machineProfile: raw.spec.machineProfileRef.name,
    location: raw.spec.locationRef.name,
    powerIntent: raw.spec.powerState,
    powerObserved: raw.status?.power?.state,
    cpu: cpu.filter(Boolean).join(' · ') || undefined,
    memory: requested?.memory?.capacity,
    addresses: (raw.status?.network?.interfaces ?? []).flatMap(interfaceAddresses),
    createdAt: raw.metadata.creationTimestamp,
    installation: raw.status?.currentInstallationRef?.name ?? raw.spec.initialInstallationRef?.name,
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

export interface MachineInterface {
  /** Absent until reported. */
  name?: string;
  /** The network's name; its namespace is internal. Absent until reported. */
  network?: string;
  addresses: string[];
  ready?: 'True' | 'False' | 'Unknown';
}

export interface MachineDetail extends Machine {
  /** Set while Fleet releases the machine after deletion. */
  deletingSince?: string;
  /** The profile Fleet accepted; differs from the request only if Fleet says so. */
  acceptedProfile?: string;
  placement?: string;
  /** True once Fleet has given the Machine a server, even before its hardware is reported. */
  assigned: boolean;
  /** Allocated hardware, one line per part; absent until there is a part to show. */
  hardware?: { label: string; value: string }[];
  hardwareObservedAt?: string;
  interfaces: MachineInterface[];
  /** The four lifecycle conditions, in order; others are not shown. */
  conditions: MachineCondition[];
}

const partLabel = (kind: string, name?: string) => (name ? `${kind} ${name}` : kind);

function hardwareLines(hw: NonNullable<NonNullable<RawMachine['status']>['allocatedHardware']>['hardware']) {
  const lines: { label: string; value: string }[] = [];
  const cpu = hw.cpu;
  if (cpu) {
    const counts = [
      cpu.sockets != null && `${cpu.sockets} sockets`,
      cpu.cores != null && `${cpu.cores} cores`,
      cpu.threads != null && `${cpu.threads} threads`,
    ].filter(Boolean);
    const value = [cpu.model, counts.join(' / '), cpu.architecture].filter(Boolean).join(' · ');
    if (value) lines.push({ label: 'CPU', value });
  }
  if (hw.memory?.capacity) lines.push({ label: 'Memory', value: hw.memory.capacity });
  for (const gpu of hw.gpus ?? []) {
    lines.push({ label: partLabel('GPU', gpu.name), value: [gpu.vendor, gpu.model, gpu.memory].filter(Boolean).join(' · ') || '—' });
  }
  for (const disk of hw.disks ?? []) {
    lines.push({ label: partLabel('Disk', disk.name), value: [disk.capacity, disk.media, disk.interface].filter(Boolean).join(' · ') || '—' });
  }
  for (const nic of hw.interfaces ?? []) {
    lines.push({ label: partLabel('NIC', nic.name), value: [nic.type, nic.speed].filter(Boolean).join(' · ') || '—' });
  }
  return lines.length > 0 ? lines : undefined;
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
    hardware: hardwareLines(status.allocatedHardware?.hardware ?? {}),
    hardwareObservedAt: status.allocatedHardware?.observedAt,
    interfaces: (status.network?.interfaces ?? []).map((i) => ({
      name: i.name || undefined,
      network: i.network?.name,
      addresses: interfaceAddresses(i),
      ready: findCondition(i.conditions ?? [], 'Ready')?.status,
    })),
    // An absent condition is Unknown. The message is dropped here so no
    // component can render it.
    conditions: MACHINE_CONDITIONS.map((type) => {
      const c = findCondition(conditions, type);
      if (!c) return { type, status: 'Unknown' as const };
      return { type, status: c.status, reason: c.reason, lastTransitionTime: c.lastTransitionTime };
    }),
  };
}

// ---- Progress: the four lifecycle conditions as ordered steps ----

export type StepState = 'done' | 'current' | 'upcoming' | 'failed';

export interface MachineStep {
  type: MachineStepKey;
  label: string;
  state: StepState;
  /** A customer word for the condition's reason; blank on upcoming steps. */
  detail?: string;
  /** The raw reason, when it has no customer word and is a plain token. */
  detailTooltip?: string;
  at?: string;
}

// The reason Fleet writes on Ready while an Installation runs.
const INSTALLING_REASON = 'Installing';

/** True when the page shows the Installing OS step for this Machine. */
export function installs(machine: Pick<MachineDetail, 'installation' | 'conditions'>): boolean {
  return !!machine.installation || machine.conditions.some((c) => c.type === 'Ready' && c.reason === INSTALLING_REASON);
}

// A Machine that installs an OS has an Installing OS step before Ready. No
// condition of its own backs it: Fleet says Installing on Ready while the
// install runs, and Ready True once it is verified.
function installStep(ready: MachineCondition | undefined): MachineCondition {
  if (ready?.status === 'True') return { type: 'Installed', status: 'True', lastTransitionTime: ready.lastTransitionTime };
  if (ready?.reason === INSTALLING_REASON) return { type: 'Installed', status: 'Unknown', reason: INSTALLING_REASON, lastTransitionTime: ready.lastTransitionTime };
  return { type: 'Installed', status: 'Unknown' };
}

// A condition Fleet hasn't written yet is a step still to come, not "Unknown".
// The first step that isn't True is the current one; a False Accepted means
// the request was rejected. Messages are never shown (see reasonText).
export function machineSteps(machine: Pick<MachineDetail, 'installation' | 'conditions'>): MachineStep[] {
  const { conditions } = machine;
  const ready = conditions.find((c) => c.type === 'Ready');
  const types: MachineStepKey[] = installs(machine)
    ? ['Accepted', 'Bound', 'NetworkReady', 'Installed', 'Ready']
    : ['Accepted', 'Bound', 'NetworkReady', 'Ready'];
  let reachedCurrent = false;
  return types.map((type) => {
    const c = type === 'Installed' ? installStep(ready) : conditions.find((x) => x.type === type);
    const label = MACHINE_STEP_WORDS[type].customer;
    if (reachedCurrent) return { type, label, state: 'upcoming' };
    const state: StepState =
      c?.status === 'True' ? 'done' : type === 'Accepted' && c?.status === 'False' ? 'failed' : 'current';
    if (state !== 'done') reachedCurrent = true;
    const { word, tooltip } = reasonText(c?.reason, STEP_STATE_WORDS[state].customer);
    // A reason word that repeats the step's label adds nothing.
    return { type, label, state, detail: word === label ? undefined : word, detailTooltip: tooltip, at: c?.lastTransitionTime };
  });
}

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

// ---- Power requests ----

/**
 * Where the Machine's power request stands, when there is anything to say:
 * failed when Fleet reports it, unknown when the reported power is Unknown,
 * pending while a requested state is not reported yet. A request that is
 * still on its way is the normal case, never a failure.
 */
export function powerRequest(
  machine: Pick<Machine, 'powerIntent' | 'powerObserved' | 'powerFailed'>
): PowerRequestKey | undefined {
  if (machine.powerFailed) return 'failed';
  if (machine.powerObserved === 'Unknown') return 'unknown';
  if (machine.powerIntent !== undefined && machine.powerObserved !== undefined && machine.powerIntent !== machine.powerObserved) {
    return 'pending';
  }
  return undefined;
}
