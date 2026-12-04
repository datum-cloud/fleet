// One vocabulary for a server's state, shared by every view that shows
// capacity. It reads the Prepared, Healthy and Available conditions Fleet's
// capacity projector writes (internal/custody/capacity.go), plus the Machine
// bound to the server when the caller knows it. Keep this file free of
// imports so any view can use it.

export type CapacityStateKey = 'available' | 'reserved' | 'in-use' | 'busy' | 'disabled' | 'retired' | 'not-ready' | 'unhealthy' | 'unknown';

/** Drives colour. A server in use by a customer is neutral, never a warning. */
export type CapacityTone = 'positive' | 'neutral' | 'attention' | 'fault';

export interface CapacityConditionInput {
  state: 'True' | 'False' | 'Unknown';
  reason?: string;
  message?: string;
}

/** What capacityState reads. The provider's MachineCapacity view model satisfies it. */
export interface CapacityStateInput {
  allocationPolicy?: string;
  /** The project the server is reserved for, by resource name. */
  reservedFor?: string;
  /** The Machine an allocation binds to the server, and the Machine's project. */
  machine?: string;
  machineProject?: string;
  /** Allocations could not be read, or more than one names this server. */
  bindingUnknown?: boolean;
  prepared?: CapacityConditionInput;
  healthy?: CapacityConditionInput;
  available?: CapacityConditionInput;
}

export interface CapacityStateContext {
  /** A project's display label ("Organization / Project") by resource name. */
  projectLabel?: (project: string) => string;
}

export interface CapacityStateView {
  key: CapacityStateKey;
  /** Short badge text. */
  label: string;
  tone: CapacityTone;
  /** One plain sentence: why the server is in this state. */
  reason: string;
  /** What staff can do about it, when there is something to do. */
  next?: string;
  /** The conditions as Fleet wrote them, for people who need them. */
  raw: string;
}

/** The badge text of each state, as filters and summaries name them. */
export const CAPACITY_STATE_LABEL: Record<CapacityStateKey, string> = {
  available: 'Available',
  reserved: 'Reserved',
  'in-use': 'In use',
  busy: 'Busy',
  disabled: 'Disabled',
  retired: 'Retired',
  'not-ready': 'Not ready',
  unhealthy: 'Unhealthy',
  unknown: 'Unknown',
};

/** States in the order a person scans for them: problems first, then what can be sold. */
export const CAPACITY_STATE_ORDER: CapacityStateKey[] = ['unhealthy', 'not-ready', 'unknown', 'available', 'reserved', 'in-use', 'busy', 'disabled', 'retired'];

const TONE: Record<CapacityStateKey, CapacityTone> = {
  available: 'positive',
  reserved: 'neutral',
  'in-use': 'neutral',
  busy: 'neutral',
  disabled: 'neutral',
  retired: 'neutral',
  'not-ready': 'attention',
  unhealthy: 'fault',
  unknown: 'attention',
};

type Finding = Omit<CapacityStateView, 'raw' | 'tone' | 'label'> & { tone?: CapacityTone; label?: string };

// Prepared=False reasons (internal/custody/capacity.go, ProjectCapacity).
const PREPARED: Record<string, Finding> = {
  DeviceUnidentified: { key: 'not-ready', reason: 'The server has no serial number or system UUID on record.', next: 'Record its serial number and system UUID' },
  DeviceReplaced: { key: 'not-ready', tone: 'fault', reason: 'Its Device was replaced after the server was registered.', next: 'Register the new Device' },
  NotCommissioned: { key: 'not-ready', reason: 'The server has not passed commissioning.', next: 'Commission the server' },
  CommissioningFailed: { key: 'unhealthy', reason: 'The last commissioning failed.', next: 'Check the commissioning result, then commission again' },
  NoCurrentPlan: { key: 'not-ready', reason: 'No approved commissioning plan applies to the server.', next: 'Approve a commissioning plan for it' },
  PlanAmbiguous: { key: 'not-ready', reason: 'More than one commissioning plan applies to the server.', next: 'Leave one plan that applies' },
  PlanChanged: { key: 'not-ready', reason: 'Its commissioning plan changed since it was last commissioned.', next: 'Commission the server again' },
};

// Healthy=False reasons. NotPrepared repeats Prepared, which explains it.
const HEALTHY: Record<string, Finding> = {
  DiscoveryNotCurrent: { key: 'unhealthy', reason: 'The last inventory read from its management controller is missing or out of date.', next: 'Retry discovery' },
  IdentityChanged: { key: 'unhealthy', reason: 'Its serial number, system UUID or management key no longer matches what commissioning recorded.', next: 'Check the hardware, then commission again' },
};

// Available=False and Unknown reasons other than Held and NotHealthy.
const AVAILABLE: Record<string, Finding> = {
  CustodyMissing: { key: 'not-ready', reason: 'Fleet holds no custody record for the server yet.' },
  AllocationDisabled: { key: 'disabled', reason: 'Allocation is turned off for this server.', next: 'Enable allocation' },
  DeviceNotActive: { key: 'retired', label: 'Not active', reason: 'Its Device is being decommissioned or is retired.' },
  IdentityConflict: { key: 'not-ready', label: 'Duplicate', tone: 'fault', reason: 'Another Device shares its serial number, system UUID or host reference.', next: 'Resolve the duplicate Device' },
  CleaningPolicyUnresolved: { key: 'not-ready', reason: 'Its cleaning policy does not exist.', next: 'Set a cleaning policy that exists' },
  CleaningPolicyUnknown: { key: 'unknown', reason: 'Its cleaning policy could not be checked.' },
};

// What holds a server whose Available reason is Held. The projector writes
// "the holder is <type>"; None means an operation is running without a holder.
const HOLDER: Record<string, Finding> = {
  Release: { key: 'busy', label: 'Releasing', reason: 'Being cleaned after its Machine was released.' },
  Service: { key: 'busy', label: 'In service', reason: 'Held for staff work.' },
  Retired: { key: 'retired', reason: 'The server is retired.' },
  None: { key: 'busy', reason: 'An operation is running on it.' },
};

/** The reasons each condition can carry, so tests can prove every one has wording. */
export const KNOWN_CAPACITY_REASONS = {
  Prepared: [...Object.keys(PREPARED), 'Commissioned'],
  Healthy: [...Object.keys(HEALTHY), 'NotPrepared', 'EvidenceCurrent'],
  Available: [...Object.keys(AVAILABLE), 'NotHealthy', 'Held', 'Available'],
};

function rawConditions(capacity: CapacityStateInput): string {
  const one = (type: string, c?: CapacityConditionInput) => `${type} ${c?.state ?? 'Unknown'}${c?.reason ? ` (${c.reason})` : ''}`;
  return [one('Prepared', capacity.prepared), one('Healthy', capacity.healthy), one('Available', capacity.available)].join(' · ');
}

function holderOf(available?: CapacityConditionInput): string | undefined {
  return available?.message?.match(/holder is (\w+)/)?.[1];
}

const lowerFirst = (text: string) => text.charAt(0).toLowerCase() + text.slice(1);

// A problem the server's evidence shows, from Prepared and then Healthy.
function evidenceProblem(capacity: CapacityStateInput): Finding | undefined {
  const { prepared, healthy } = capacity;
  if (prepared?.state === 'False') {
    return PREPARED[prepared.reason ?? ''] ?? { key: 'not-ready', reason: `Fleet reports the server is not prepared${prepared.reason ? ` (${prepared.reason})` : ''}.` };
  }
  if (healthy?.state === 'False') {
    return HEALTHY[healthy.reason ?? ''] ?? { key: 'unhealthy', reason: `Fleet reports the server is unhealthy${healthy.reason && healthy.reason !== 'NotPrepared' ? ` (${healthy.reason})` : ''}.` };
  }
  return undefined;
}

/**
 * The server's state in plain words. A Machine bound to the server, or a
 * Held condition naming an allocation, reads In use even when its evidence
 * has gone stale; the stale evidence is the reason's second half and the
 * next step. Otherwise the conditions are read in the order Fleet derives
 * them, so the first unmet one explains the state. Nothing unreported reads
 * as available.
 */
export function capacityState(capacity: CapacityStateInput, context: CapacityStateContext = {}): CapacityStateView {
  const raw = rawConditions(capacity);
  const project = (name: string) => context.projectLabel?.(name) ?? name;
  const view = (finding: Finding): CapacityStateView => ({
    key: finding.key,
    label: finding.label ?? CAPACITY_STATE_LABEL[finding.key],
    tone: finding.tone ?? TONE[finding.key],
    reason: finding.reason,
    ...(finding.next && { next: finding.next }),
    raw,
  });
  const { prepared, healthy, available } = capacity;
  const holder = available?.state === 'False' && available.reason === 'Held' ? holderOf(available) : undefined;
  const problem = evidenceProblem(capacity);

  if (capacity.machine || holder === 'Allocation') {
    const who = capacity.machine
      ? `Held by ${capacity.machine}${capacity.machineProject ? ` in ${project(capacity.machineProject)}` : ''}`
      : capacity.bindingUnknown ? 'Allocated to a Machine; allocations could not be read' : 'Allocated to a Machine';
    return view({ key: 'in-use', reason: problem ? `${who}; ${lowerFirst(problem.reason)}` : `${who}.`, next: problem?.next });
  }

  const reported = [prepared, healthy, available].some((c) => c && (c.state !== 'Unknown' || c.reason));
  if (!reported) return view({ key: 'unknown', reason: 'Fleet has not checked this server yet.' });
  if (problem) return view(problem);
  if (prepared?.state !== 'True' || healthy?.state !== 'True') return view({ key: 'unknown', reason: 'Fleet has not finished checking this server.' });

  if (available?.state === 'True') {
    if (capacity.allocationPolicy !== undefined && capacity.allocationPolicy !== 'Enabled') return view(AVAILABLE.AllocationDisabled);
    if (capacity.reservedFor) return view({ key: 'reserved', reason: `Only ${project(capacity.reservedFor)} can allocate this server.` });
    return view({ key: 'available', reason: 'Ready to allocate.' });
  }
  const reason = available?.reason ?? '';
  if (reason === 'Held') return view(HOLDER[holder ?? ''] ?? { key: 'busy', reason: 'Held by another operation.' });
  if (reason === 'NotHealthy') return view({ key: 'unhealthy', reason: 'Fleet reports the server is unhealthy.' });
  if (AVAILABLE[reason]) return view(AVAILABLE[reason]);
  if (available?.state === 'False') return view({ key: 'unknown', reason: `Fleet reports the server cannot be allocated (${reason || 'no reason given'}).` });
  return view({ key: 'unknown', reason: 'Fleet has not reported whether the server can be allocated.' });
}
