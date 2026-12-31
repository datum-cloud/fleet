// What the staff pages share about a server's sale record and the consumers
// it names. A server's verdict (stage, health, reasons, next step) is not
// computed here: Fleet's server status projector writes it (ServerStatus,
// internal/serverstatus) and the pages read it through server-status.ts.
// What stays is capacityRefusal, the allocator's own check that the
// Offerings and Machines tabs count free servers with for one request (a
// project, a Location, a profile), which a per-server summary cannot answer.
// A planned slot has no Device, so no ServerStatus: plannedState reads its
// Delivered condition here, as the Servers page always has.
// Keep this file free of imports so any view can use it.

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
 * False with ReleaseUnproven when that release was refused. The refused
 * release of a deleted Machine reads the same, from the Cleaning condition.
 */
export type MachineReclaim = 'releasing' | 'refused';

/** Drives colour. A server in use by a customer is neutral, never a warning. */
export type CapacityTone = 'positive' | 'neutral' | 'attention' | 'fault';

/** A condition as the capacity projector wrote it. */
export interface CapacityConditionInput {
  state: 'True' | 'False' | 'Unknown';
  reason?: string;
  message?: string;
}

/** What capacityRefusal reads. The provider's MachineCapacity view model satisfies it. */
export interface CapacityStateInput {
  allocationPolicy?: string;
  /** The Location the server is in (`spec.locationRef.name`). Without one, Fleet gives the server to no new Machine. */
  location?: string;
  /** The project the server is reserved for, by resource name, when the reservation names a Project. */
  reservedFor?: string;
  /** The reservation as written; it may name a Namespace. */
  reservedForRef?: ConsumerRef;
  /** The Machine an allocation names on the server and the allocation's phase. */
  machine?: string;
  machinePhase?: BindingPhase;
  /** The capacity record is being deleted. */
  deleting?: boolean;
  /** Allocations could not be read, or more than one names this server. */
  bindingUnknown?: boolean;
  /** The Available condition the capacity projector writes. */
  available?: CapacityConditionInput;
  /** No Device is attached: the capacity stands for a planned server. */
  planned?: boolean;
  /** The Delivered condition: whether a server is recorded at the slot, and whether it matches the plan. */
  delivered?: CapacityConditionInput;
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

/**
 * The state of a planned slot: a planned capacity's Delivered condition, or
 * 'planned' for a slot no capacity names. No server is attached, so there is
 * no stage or health to read.
 */
export type PlannedStateKey = 'planned' | 'awaiting-delivery' | 'arrived' | 'identity-incomplete' | 'mismatch' | 'unknown' | 'retired';

export interface PlannedStateView {
  key: PlannedStateKey;
  /** Short badge text. */
  label: string;
  tone: CapacityTone;
  reason: string;
  /** What staff can do about it, when there is something to do. */
  next?: string;
  /** The Delivered condition as Fleet wrote it. */
  raw: string;
}

/** The badge text of each planned state, as filters and counts name them. */
export const PLANNED_STATE_LABEL: Record<PlannedStateKey, string> = {
  planned: 'Planned',
  'awaiting-delivery': 'Awaiting delivery',
  arrived: 'Arrived',
  'identity-incomplete': 'Identity incomplete',
  mismatch: 'Mismatch',
  unknown: 'Unknown',
  retired: 'Retired',
};

/** The planned states staff filter on, in the order they act on them. */
export const PLANNED_STATE_ORDER: PlannedStateKey[] = ['mismatch', 'identity-incomplete', 'arrived', 'awaiting-delivery', 'planned'];

const PLANNED_TONE: Record<PlannedStateKey, CapacityTone> = { planned: 'neutral', 'awaiting-delivery': 'neutral', arrived: 'attention', 'identity-incomplete': 'attention', mismatch: 'fault', unknown: 'attention', retired: 'neutral' };

/**
 * A planned capacity's state, from its Delivered condition alone: no server
 * is attached, so Prepared, Healthy and Available say nothing about it, and
 * it is never for sale. Unknown never reads as arrived.
 */
export function plannedState(capacity: Pick<CapacityStateInput, 'deleting' | 'delivered'>): PlannedStateView {
  const delivered = capacity.delivered;
  const raw = `Delivered ${delivered?.state ?? 'Unknown'}${delivered?.reason ? ` (${delivered.reason})` : ''}`;
  const view = (key: PlannedStateKey, reason: string, extra: { label?: string; tone?: CapacityTone; next?: string } = {}): PlannedStateView => ({
    key,
    label: extra.label ?? PLANNED_STATE_LABEL[key],
    tone: extra.tone ?? PLANNED_TONE[key],
    reason,
    ...(extra.next && { next: extra.next }),
    raw,
  });
  if (capacity.deleting) return view('retired', "The planned server's record is being deleted.", { label: 'Deleting' });
  if (delivered?.state === 'False' && delivered.reason === 'AwaitingDelivery') return view('awaiting-delivery', 'No server is recorded at its slot yet.');
  if (delivered?.state === 'False' && delivered.reason === 'Arrived') return view('arrived', 'A server of the planned model is recorded at its slot.', { next: 'Attach server' });
  if (delivered?.state === 'False' && delivered.reason === 'IdentityIncomplete') return view('identity-incomplete', delivered.message || 'The server at its slot is missing identity that attaching it requires.');
  if (delivered?.state === 'False' && delivered.reason === 'Mismatch') return view('mismatch', delivered.message || 'The server at its slot is not what was planned.');
  // Its slot record is gone: it can never be attached, only deleted.
  if (delivered?.state === 'Unknown' && delivered.reason === 'DeviceClaimMissing') return view('unknown', delivered.message || 'Its slot record does not exist.', { label: 'Slot missing', tone: 'fault' });
  return view('unknown', delivered?.message || 'Fleet has not reported whether its server arrived.');
}
