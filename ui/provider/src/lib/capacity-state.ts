// One vocabulary for a server's state, shared by every view that shows
// capacity. It reads the Prepared, Healthy and Available conditions Fleet's
// capacity projector writes (internal/custody/capacity.go), plus the
// MachineAllocation that names the server when the caller has read them.
// Whether a server is free is decided once, here (capacityRefusal), so the
// Capacity, Offerings and Machines tabs count the same servers. Keep this
// file free of imports so any view can use it.

export type CapacityStateKey = 'available' | 'no-location' | 'reserved' | 'in-use' | 'releasing' | 'busy' | 'disabled' | 'retired' | 'not-ready' | 'unhealthy' | 'unknown' | 'awaiting-delivery' | 'arrived' | 'mismatch';

/** The states of a planned capacity, from its Delivered condition: no server is attached. */
export const PLANNED_STATE_KEYS: readonly CapacityStateKey[] = ['awaiting-delivery', 'arrived', 'mismatch'];

/** The consumer a reservation or an allocation names: a Project, or a Namespace. */
export interface ConsumerRef {
  apiGroup?: string;
  kind: string;
  name: string;
}

export const PROJECT_GROUP = 'resourcemanager.miloapis.com';

/** The reference a consumer project is written as. */
export const projectRef = (name: string): ConsumerRef => ({ apiGroup: PROJECT_GROUP, kind: 'Project', name });

/** Whether two references name the same consumer: group, kind and name, as the allocator compares them. */
export const sameConsumer = (a: ConsumerRef, b: ConsumerRef) => (a.apiGroup ?? '') === (b.apiGroup ?? '') && a.kind === b.kind && a.name === b.name;

/** A MachineAllocation's phase. The allocator creates one with no phase: that reads as Pending. */
export type BindingPhase = 'Pending' | 'Active' | 'Releasing';

/**
 * The allocation's Reclaimed condition, written when its reservation was
 * removed under the Reclaim policy: True while Fleet takes the server back,
 * False with ReleaseUnproven when that release was refused.
 */
export type MachineReclaim = 'releasing' | 'refused';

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
  /** The Location the server is in (`spec.locationRef.name`). Without one, Fleet gives the server to no new Machine. */
  location?: string;
  /** The project the server is reserved for, by resource name, when the reservation names a Project. */
  reservedFor?: string;
  /** The reservation as written; it may name a Namespace. */
  reservedForRef?: ConsumerRef;
  /** The Machine an allocation names on the server, the Machine's project and the allocation's phase. */
  machine?: string;
  machineProject?: string;
  machinePhase?: BindingPhase;
  /** Fleet is taking the server back from that Machine, or was refused. */
  machineReclaim?: MachineReclaim;
  /** The capacity record is being deleted. */
  deleting?: boolean;
  /** Allocations could not be read, or more than one names this server. */
  bindingUnknown?: boolean;
  prepared?: CapacityConditionInput;
  healthy?: CapacityConditionInput;
  available?: CapacityConditionInput;
  /** No Device is attached: the capacity stands for a planned server. */
  planned?: boolean;
  /** The Delivered condition: whether a server is recorded at the slot, and whether it matches the plan. */
  delivered?: CapacityConditionInput;
}

/** What the server's Device says about its discovery, from discoveryCause() in device-discovery.ts. */
export interface DiscoveryCause {
  label: string;
  reason: string;
  next?: string;
}

export interface CapacityStateContext {
  /** A project's display label ("Organization / Project") by resource name. */
  projectLabel?: (project: string) => string;
  /** Why discovery of the server's Device fails, when its Device record was read. */
  discovery?: DiscoveryCause;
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
  /** A held server whose evidence has a problem: the badge keeps its state and carries a warning mark. */
  warning?: boolean;
  /** The conditions as Fleet wrote them, for people who need them. */
  raw: string;
}

/** The badge text of each state, as filters and summaries name them. */
export const CAPACITY_STATE_LABEL: Record<CapacityStateKey, string> = {
  available: 'Available',
  'no-location': 'Needs location',
  reserved: 'Reserved',
  'in-use': 'In use',
  releasing: 'Releasing',
  busy: 'Busy',
  disabled: 'Not for sale',
  retired: 'Retired',
  'not-ready': 'Not ready',
  unhealthy: 'Unhealthy',
  unknown: 'Unknown',
  'awaiting-delivery': 'Awaiting delivery',
  arrived: 'Arrived',
  mismatch: 'Mismatch',
};

/** States in the order a person scans for them: problems first, then what can be sold. */
export const CAPACITY_STATE_ORDER: CapacityStateKey[] = ['unhealthy', 'mismatch', 'not-ready', 'no-location', 'unknown', 'arrived', 'available', 'reserved', 'in-use', 'releasing', 'busy', 'awaiting-delivery', 'disabled', 'retired'];

const TONE: Record<CapacityStateKey, CapacityTone> = {
  available: 'positive',
  'no-location': 'attention',
  reserved: 'neutral',
  'in-use': 'neutral',
  releasing: 'neutral',
  busy: 'neutral',
  disabled: 'neutral',
  retired: 'neutral',
  'not-ready': 'attention',
  unhealthy: 'fault',
  unknown: 'attention',
  'awaiting-delivery': 'neutral',
  arrived: 'attention',
  mismatch: 'fault',
};

type Finding = Omit<CapacityStateView, 'raw' | 'tone' | 'label'> & { tone?: CapacityTone; label?: string };

// Prepared=False reasons (internal/custody/capacity.go, ProjectCapacity).
const PREPARED: Record<string, Finding> = {
  NoDevice: { key: 'not-ready', reason: 'No server is attached; it is planned.' },
  DeviceUnidentified: { key: 'not-ready', reason: 'The server has no serial number or system UUID on record.', next: 'Record its serial number and system UUID' },
  DeviceReplaced: { key: 'not-ready', tone: 'fault', reason: 'Its Device was replaced after the server was registered.', next: 'Register the new Device' },
  NotCommissioned: { key: 'not-ready', reason: 'The server has not been qualified.', next: 'Qualify the server' },
  CommissioningFailed: { key: 'unhealthy', reason: 'The last qualification failed.', next: 'Check the qualification result, then qualify again' },
  NoCurrentPlan: { key: 'not-ready', reason: 'No approved qualification plan applies to the server.', next: 'Approve a qualification plan for it' },
  PlanAmbiguous: { key: 'not-ready', reason: 'More than one qualification plan applies to the server.', next: 'Leave one plan that applies' },
  PlanChanged: { key: 'not-ready', reason: 'Its qualification plan changed since it was last qualified.', next: 'Qualify the server again' },
  Adopted: { key: 'reserved', label: 'Adopted', reason: 'Already in use; qualify it before it is sold.' },
  AllocationsUnreadable: { key: 'unknown', reason: 'Fleet cannot check whether the server was adopted, so it stays out of the pool.' },
};

// Healthy=False reasons. NotPrepared repeats Prepared, which explains it.
const HEALTHY: Record<string, Finding> = {
  DiscoveryNotCurrent: { key: 'unhealthy', reason: 'Fleet has no current hardware read from its management controller.', next: 'Retry discovery' },
  IdentityChanged: { key: 'unhealthy', reason: 'Its serial number, system UUID or management key no longer matches what qualification recorded.', next: 'Check the hardware, then qualify again' },
};

// Available=False and Unknown reasons other than Held and NotHealthy.
const AVAILABLE: Record<string, Finding> = {
  CustodyMissing: { key: 'not-ready', reason: 'Fleet holds no custody record for the server yet.' },
  AllocationDisabled: { key: 'disabled', reason: 'The server is not for sale.', next: 'Put up for sale' },
  DeviceNotActive: { key: 'retired', label: 'Not active', reason: 'Its Device is being decommissioned or is retired.' },
  IdentityConflict: { key: 'not-ready', label: 'Duplicate', tone: 'fault', reason: 'Another Device shares its serial number, system UUID or host reference.', next: 'Resolve the duplicate Device' },
  CleaningPolicyUnresolved: { key: 'not-ready', reason: 'Its cleaning policy does not exist.', next: 'Set a cleaning policy that exists' },
  CleaningPolicyUnknown: { key: 'unknown', reason: 'Its cleaning policy could not be checked.' },
};

// What holds a server whose Available reason is Held. The projector writes
// "the holder is <type>"; None means an operation is running without a holder.
const HOLDER: Record<string, Finding> = {
  Release: { key: 'releasing', reason: 'Being wiped after its Machine was released.' },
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
  if (capacity.planned) return one('Delivered', capacity.delivered);
  return [one('Prepared', capacity.prepared), one('Healthy', capacity.healthy), one('Available', capacity.available)].join(' · ');
}

/**
 * What holds the server, from the Available message the projector writes
 * ("the holder is <type>", pinned by TestCapacityHeldMessageNamesHolder in
 * internal/custody). Used only when no allocation record says it.
 */
function holderOf(available?: CapacityConditionInput): string | undefined {
  return available?.message?.match(/^the holder is (\w+)$/)?.[1];
}

/**
 * A planned capacity's state, from its Delivered condition alone: no server
 * is attached, so Prepared, Healthy and Available say nothing about it, and
 * it is never for sale. Unknown never reads as arrived.
 */
function plannedState(capacity: CapacityStateInput, view: (finding: Finding) => CapacityStateView): CapacityStateView {
  if (capacity.deleting) return view({ key: 'retired', label: 'Deleting', reason: "The planned server's record is being deleted." });
  const delivered = capacity.delivered;
  if (delivered?.state === 'False' && delivered.reason === 'AwaitingDelivery') return view({ key: 'awaiting-delivery', reason: 'No server is recorded at its slot yet.' });
  if (delivered?.state === 'False' && delivered.reason === 'Arrived') return view({ key: 'arrived', reason: 'A server of the planned model is recorded at its slot.', next: 'Attach server' });
  if (delivered?.state === 'False' && delivered.reason === 'Mismatch') return view({ key: 'mismatch', reason: delivered.message || 'The server at its slot is not what was planned.' });
  // Its slot record is gone: it can never be attached, only deleted.
  if (delivered?.state === 'Unknown' && delivered.reason === 'DeviceClaimMissing') return view({ key: 'unknown', label: 'Slot missing', tone: 'fault', reason: delivered.message || 'Its slot record does not exist.' });
  return view({ key: 'unknown', reason: delivered?.message || 'Fleet has not reported whether its server arrived.' });
}

/** Why a server cannot be given to a request, or undefined when it can. */
export type CapacityRefusal = 'bound' | 'deleting' | 'disabled' | 'location' | 'not-available' | 'reserved' | 'profile' | 'binding-unknown';

export interface CapacityRequest {
  /** The consumer project asking. Without one, any reservation refuses. */
  project?: string;
  /** The Location the request names; a server in another one is refused. */
  location?: string;
  /** Whether the server's hardware fits what is asked for; undefined when that cannot be told. */
  fits?: boolean;
}

/** Whether the capacity is reserved for the project, comparing group, kind and name. */
export function isReservedFor(capacity: Pick<CapacityStateInput, 'reservedFor' | 'reservedForRef'>, project: string): boolean {
  const ref = capacity.reservedForRef ?? (capacity.reservedFor ? projectRef(capacity.reservedFor) : undefined);
  return !!ref && sameConsumer(ref, projectRef(project));
}

/**
 * Whether Fleet's allocator could give this server to the request, in its
 * order (internal/allocation/allocator.go, candidate): not named by a live
 * allocation, not being deleted, allocation Enabled, in a Location (the
 * request's, when it names one), Available True (which
 * the projector sets only when the server is commissioned, healthy, unheld,
 * its Device Active, and its cleaning policy resolved), reserved for nobody
 * else, and, when the caller can tell, hardware that fits the profile. Pool
 * and offering selection are the caller's: it passes only capacity in the
 * pool. A drive the cleaning policy does not cover is not visible here.
 * A server that passes every check while its allocations could not be read
 * is refused as 'binding-unknown': a Pending allocation may name it, so it
 * is never counted free.
 */
export function capacityRefusal(capacity: CapacityStateInput, request: CapacityRequest = {}): CapacityRefusal | undefined {
  if (capacity.machine || capacity.machinePhase) return 'bound';
  if (capacity.deleting) return 'deleting';
  // A planned server is never supply, whatever its policy says.
  if (capacity.planned) return 'disabled';
  if (capacity.allocationPolicy !== 'Enabled') return 'disabled';
  if (!capacity.location || (request.location !== undefined && capacity.location !== request.location)) return 'location';
  if (capacity.available?.state !== 'True') return 'not-available';
  if ((capacity.reservedForRef || capacity.reservedFor) && !(request.project && isReservedFor(capacity, request.project))) return 'reserved';
  if (request.fits === false) return 'profile';
  if (capacity.bindingUnknown) return 'binding-unknown';
  return undefined;
}

/** What a capacity's state adds when Fleet was refused taking the server back. */
export const RECLAIM_REFUSED = 'Taking it back was refused: Fleet cannot show that nothing ran on it.';

// "The server…" → "the server…"; an acronym ("BMC…") and a name ("Fleet…") keep their case.
const lowerFirst = (text: string) => (/^[A-Z][a-z]/.test(text) && !/^Fleet\b/.test(text) ? text.charAt(0).toLowerCase() + text.slice(1) : text);

// A problem the server's evidence shows, from Prepared and then Healthy. Stale
// discovery names its cause from the Device when it was read, as its Device
// page does (discoveryCause): a failed condition, an old read, or a Device
// already current that Fleet's check has not caught up with.
function evidenceProblem(capacity: CapacityStateInput, discovery?: DiscoveryCause): Finding | undefined {
  const { prepared, healthy } = capacity;
  if (prepared?.state !== 'False' && healthy?.state === 'False' && healthy.reason === 'DiscoveryNotCurrent' && discovery) {
    return { key: 'unhealthy', reason: discovery.reason, ...(discovery.next && { next: discovery.next }) };
  }
  if (prepared?.state === 'False') {
    return PREPARED[prepared.reason ?? ''] ?? { key: 'not-ready', reason: `Fleet reports the server is not prepared${prepared.reason ? ` (${prepared.reason})` : ''}.` };
  }
  if (healthy?.state === 'False') {
    return HEALTHY[healthy.reason ?? ''] ?? { key: 'unhealthy', reason: `Fleet reports the server is unhealthy${healthy.reason && healthy.reason !== 'NotPrepared' ? ` (${healthy.reason})` : ''}.` };
  }
  return undefined;
}

/**
 * The server's state in plain words. A server an allocation names reads by
 * the allocation's phase (Active: In use; Releasing: Releasing; Pending:
 * Allocating), even when its evidence has gone stale; the stale evidence is
 * the reason's second half and the next step. Without allocation records the
 * Held condition's holder says it. Otherwise the conditions are read in the
 * order Fleet derives them, so the first unmet one explains the state.
 * Nothing unreported reads as available.
 */
export function capacityState(capacity: CapacityStateInput, context: CapacityStateContext = {}): CapacityStateView {
  const state = stateOf(capacity, context);
  // A second server recorded at an attached server's slot: the state stands, with a warning mark and Fleet's message.
  if (!capacity.planned && capacity.delivered?.reason === 'SlotContested') {
    return { ...state, reason: [state.reason, capacity.delivered.message].filter(Boolean).join(' '), warning: true };
  }
  return state;
}

function stateOf(capacity: CapacityStateInput, context: CapacityStateContext): CapacityStateView {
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
  if (capacity.planned) return plannedState(capacity, view);
  const { prepared, healthy, available } = capacity;
  const holder = available?.state === 'False' && available.reason === 'Held' ? holderOf(available) : undefined;
  const problem = evidenceProblem(capacity, context.discovery);
  // A held server keeps its state; its evidence problem is a warning mark, the reason's second half and the next step.
  const withProblem = (finding: Finding): CapacityStateView =>
    problem ? { ...view({ ...finding, reason: `${finding.reason.replace(/\.$/, '')}; ${lowerFirst(problem.reason)}`, next: problem.next }), warning: true } : view(finding);
  const by = capacity.machine ? `${capacity.machine}${capacity.machineProject ? ` in ${project(capacity.machineProject)}` : ''}` : undefined;

  // A reclaim under way reads as releasing; a refused one keeps the phase's state with a warning mark and says so.
  if (by && capacity.machineReclaim === 'releasing') return withProblem({ key: 'releasing', reason: `Being taken back from ${by} because its reservation was removed.` });
  const refused = (state: CapacityStateView): CapacityStateView =>
    capacity.machineReclaim === 'refused' ? { ...state, reason: `${state.reason} ${RECLAIM_REFUSED}`, warning: true } : state;
  if (by && capacity.machinePhase === 'Releasing') return refused(withProblem({ key: 'releasing', reason: `Being wiped after ${by} was deleted.` }));
  if (by && capacity.machinePhase === 'Pending') return withProblem({ key: 'busy', label: 'Allocating', reason: `Being allocated to ${by}.` });
  if (by && capacity.machinePhase === 'Active') return refused(withProblem({ key: 'in-use', reason: `Used by ${by}.` }));
  if (by) return withProblem({ key: 'unknown', reason: `An allocation for ${by} names this server; its phase is not reported.` });
  if (holder === 'Allocation') {
    return withProblem({ key: 'in-use', reason: capacity.bindingUnknown ? 'Allocated to a Machine; allocations could not be read.' : 'Allocated to a Machine.' });
  }

  const reported = [prepared, healthy, available].some((c) => c && (c.state !== 'Unknown' || c.reason));
  if (!reported) return view({ key: 'unknown', reason: 'Fleet has not checked this server yet.' });
  if (problem) return view(problem);
  if (prepared?.state !== 'True' || healthy?.state !== 'True') return view({ key: 'unknown', reason: 'Fleet has not finished checking this server.' });

  if (available?.state === 'True') {
    const refusal = capacityRefusal(capacity);
    if (refusal === 'disabled') return view(AVAILABLE.AllocationDisabled);
    if (refusal === 'deleting') return view({ key: 'retired', label: 'Deleting', reason: "The server's registration is being deleted." });
    if (refusal === 'location') return view({ key: 'no-location', reason: 'It has no Location, so no Machine can be given it.' });
    if (refusal === 'reserved') {
      const ref = capacity.reservedForRef;
      const who = capacity.reservedFor ? project(capacity.reservedFor) : ref ? `${ref.kind} ${ref.name}` : 'one consumer';
      return view({ key: 'reserved', reason: `Only ${who} can use this server.` });
    }
    return view({ key: 'available', reason: 'Free for any project with an offering for its pool.' });
  }
  const reason = available?.reason ?? '';
  if (reason === 'Held') return view(HOLDER[holder ?? ''] ?? { key: 'busy', reason: 'Held by another operation.' });
  if (reason === 'NotHealthy') return view({ key: 'unhealthy', reason: 'Fleet reports the server is unhealthy.' });
  if (AVAILABLE[reason]) return view(AVAILABLE[reason]);
  if (available?.state === 'False') return view({ key: 'unknown', reason: `Fleet reports the server cannot be allocated (${reason || 'no reason given'}).` });
  return view({ key: 'unknown', reason: 'Fleet has not reported whether the server can be allocated.' });
}
