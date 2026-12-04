// One staff-readable state per consumer Machine. A Machine's own conditions
// say whether it is bound and ready; for a Machine that is not bound, the
// provider's offerings, assignments, capacities and allocations say why,
// using the same grant rules as Fleet's acquisition check
// (internal/offering/grant.go). Where neither explains it, the Machine's own
// condition reason is shown as it is, never a guess.

import { findCondition, type Condition } from '../../../shared/conditions';
import type { Machine as RawMachine } from '../../../shared/fleet-api';
import { selectsBeyondPool, type MachineCapacity, type MachineOffering, type OfferingAssignment } from '../types';
import { capacityState } from './capacity-state';
import type { AllocationRecord } from './reservation';

export type MachineStateKind =
  | 'Running'
  | 'Bound'
  | 'Preparing'
  | 'Releasing'
  | 'Waiting'
  | 'OfferingNotFound'
  | 'NoGrant'
  | 'Suspended'
  | 'ProfileNotOffered'
  | 'Rejected'
  | 'Blocked'
  | 'Pending';

/** Filter labels: one per kind, without the server or counts a row adds. */
export const STATE_KIND_LABEL: Record<MachineStateKind, string> = {
  Running: 'Running',
  Bound: 'Bound',
  Preparing: 'Preparing',
  Releasing: 'Releasing',
  Waiting: 'Waiting for capacity',
  OfferingNotFound: 'Offering not found',
  NoGrant: 'No offering assigned',
  Suspended: 'Offering suspended',
  ProfileNotOffered: 'Profile not in offering',
  Rejected: 'Rejected',
  Blocked: 'Blocked',
  Pending: 'Pending',
};

/** Red is a fault staff must fix, amber is waiting or needs a look; ordinary states carry no colour. */
export type StateAttention = 'conflict' | 'unavailable' | undefined;

/** What staff can do about it, and where. */
export type NextStep =
  | { text: string; to: 'offerings' }
  | { text: string; to: 'capacity'; pool?: string };

export interface MachineState {
  kind: MachineStateKind;
  /** The state in words: "Running on srv-01", "Waiting for capacity · 0 of 1 free". */
  label: string;
  /** The same without the server, for views that show the server beside it: "Running". */
  short: string;
  attention: StateAttention;
  /** The raw conditions, one line each, for the tooltip. */
  conditions: string[];
  next?: NextStep;
  /** The allocation binding this Machine, and the capacity it names. */
  allocation?: AllocationRecord;
  capacity?: MachineCapacity;
  offering?: MachineOffering;
  /** Free and total capacity in the offering's pool, as this project may use it. */
  pool?: { free: number; total: number };
}

export interface MachineStateInput {
  machine: RawMachine;
  /** The consumer project the Machine lives in. */
  project: string;
  /** Undefined when the list could not be read: that cause is then not checked. */
  assignments?: OfferingAssignment[];
  offerings?: MachineOffering[];
  capacities?: MachineCapacity[];
  allocations?: AllocationRecord[];
  /** How a bound server is named; the capacity's name by default. */
  serverLabel?: (capacity: MachineCapacity | undefined, allocation: AllocationRecord) => string;
}

const MACHINE_UID_LABEL = 'fleet.datumapis.com/machine-uid';

/** "MachineClassPending" → "Machine class pending"; acronyms stay: "BMCUnavailable" → "BMC unavailable". */
export function reasonWords(reason: string): string {
  const words = reason.replace(/([a-z0-9])([A-Z])/g, '$1 $2').replace(/([A-Z]+)([A-Z][a-z])/g, '$1 $2').split(' ');
  return words.map((word, i) => (/^[A-Z0-9]{2,}$/.test(word) ? word : i === 0 ? word : word.toLowerCase())).join(' ');
}

export function conditionLine(c: Condition): string {
  return `${c.type} ${c.status}${c.reason ? ` · ${c.reason}` : ''}${c.message ? `: ${c.message}` : ''}`;
}

/**
 * The one current allocation binding this Machine: not Released, for this
 * project and this Machine by name, and for this incarnation when both carry
 * a UID. More than one is not a binding anyone can name.
 */
export function machineAllocation(machine: RawMachine, project: string, allocations: AllocationRecord[] | undefined): AllocationRecord | undefined {
  const namespace = machine.metadata.namespace ?? 'default';
  const uid = machine.metadata.uid;
  const matches = (allocations ?? []).filter(({ spec, metadata, status }) => {
    const pinned = metadata.labels?.[MACHINE_UID_LABEL];
    return (
      status?.phase !== 'Released' && spec.consumerRef.name === project && spec.machineRef.name === machine.metadata.name &&
      spec.machineRef.namespace === namespace && (!uid || !pinned || pinned === uid)
    );
  });
  return matches.length === 1 ? matches[0] : undefined;
}

/** The assignments of an offering that apply to a project: its own, and every one for all consumer projects. */
export function applicableAssignments(assignments: OfferingAssignment[], offering: string, project: string): OfferingAssignment[] {
  return assignments.filter((a) => a.offering === offering && (a.audience.kind === 'all' || a.audience.project === project));
}

/**
 * What a project may acquire through an offering, as Fleet evaluates it:
 * Active assignments only; Selected grants the listed profiles the offering
 * still allows; AllSupported grants the offering's profiles and its custom
 * profiles when it permits them.
 */
export function grantFor(offering: MachineOffering, assignments: OfferingAssignment[], project: string): { profiles: Set<string>; custom: boolean } {
  const profiles = new Set<string>();
  let custom = false;
  for (const assignment of applicableAssignments(assignments, offering.name, project)) {
    if (assignment.state !== 'Active') continue;
    if (assignment.profiles.mode === 'Selected') {
      for (const name of assignment.profiles.profiles) if (offering.allowedProfiles.includes(name)) profiles.add(name);
    } else {
      for (const name of offering.allowedProfiles) profiles.add(name);
      custom ||= offering.customProfiles;
    }
  }
  return { profiles, custom };
}

/**
 * The offering's pool as one project sees it: capacity in the namespace and
 * pool the offering selects, and free when capacityState() reads it
 * Available, or Reserved for this project. Undefined when the offering selects more
 * than the pool label, which the capacity list cannot evaluate.
 */
export function poolFor(offering: MachineOffering, capacities: MachineCapacity[], project: string): { free: number; total: number } | undefined {
  if (!offering.capacityPool || selectsBeyondPool(offering)) return undefined;
  const inPool = capacities.filter((c) => c.namespace === offering.capacityNamespace && c.pool === offering.capacityPool);
  // Free in the Capacity tab's words: Available, or Reserved for this project.
  const free = inPool.filter((c) => {
    const { key } = capacityState(c);
    return key === 'available' || (key === 'reserved' && c.reservedFor === project);
  }).length;
  return { free, total: inPool.length };
}

const WAITING_REASONS = new Set(['InsufficientCapacity']);

export function machineState(input: MachineStateInput): MachineState {
  const { machine, project, assignments, offerings, capacities, allocations } = input;
  const conditions = machine.status?.conditions ?? [];
  const lines = conditions.map(conditionLine);
  const condition = (type: string) => findCondition(conditions, type);
  const allocation = machineAllocation(machine, project, allocations);
  const capacity = allocation && capacities?.find((c) => c.name === allocation.spec.machineCapacityRef.name && c.namespace === allocation.spec.machineCapacityRef.namespace);
  const server = allocation && (input.serverLabel?.(capacity, allocation) ?? allocation.spec.machineCapacityRef.name);
  const className = machine.spec.machineClassRef.name;
  const profile = machine.spec.machineProfileRef.name;
  const offering = offerings?.find((o) => o.name === className);
  const base = { conditions: lines, allocation, capacity, offering };
  const on = (word: string) => (server ? `${word} ${server}` : undefined);
  const result = (state: Omit<MachineState, keyof typeof base | 'short'> & { short?: string }): MachineState => ({ ...base, short: state.label, ...state });

  if (machine.metadata.deletionTimestamp) {
    return result({ kind: 'Releasing', label: on('Releasing') ?? 'Releasing', short: 'Releasing', attention: undefined });
  }
  const ready = condition('Ready');
  const bound = condition('Bound');
  if (ready?.status === 'True') return result({ kind: 'Running', label: on('Running on') ?? 'Running', short: 'Running', attention: undefined });
  if (bound?.status === 'True') {
    // An allocation-only binding is complete without Ready: Fleet does not install it.
    if (ready?.reason === 'AllocationOnly') return result({ kind: 'Bound', label: on('Bound to') ?? 'Bound', short: 'Bound', attention: undefined });
    return result({ kind: 'Preparing', label: on('Preparing on') ?? 'Preparing', short: 'Preparing', attention: 'unavailable' });
  }
  if (allocation) return result({ kind: 'Preparing', label: on('Binding to') ?? 'Binding', short: 'Binding', attention: 'unavailable' });

  // Not bound: the provider side explains it when it can be read.
  if (offerings && !offering) {
    return result({ kind: 'OfferingNotFound', label: 'Offering not found', attention: 'conflict', next: { text: `No offering named ${className}`, to: 'offerings' } });
  }
  if (offering && assignments) {
    const applicable = applicableAssignments(assignments, offering.name, project);
    if (applicable.length === 0) {
      return result({ kind: 'NoGrant', label: 'No offering assigned to this project', attention: 'conflict', next: { text: `Assign ${offering.label}`, to: 'offerings' } });
    }
    if (applicable.every((a) => a.state === 'Suspended')) {
      return result({ kind: 'Suspended', label: 'Offering suspended', attention: 'conflict', next: { text: `Resume ${offering.label}`, to: 'offerings' } });
    }
    const grant = grantFor(offering, assignments, project);
    // A profile the offering does not name may be the customer's own; only a grant without custom profiles rules it out.
    if (!grant.profiles.has(profile) && !grant.custom) {
      return result({ kind: 'ProfileNotOffered', label: 'Profile not in the offering', attention: 'conflict', next: { text: `Offer ${profile} in ${offering.label}`, to: 'offerings' } });
    }
  }

  const accepted = condition('Accepted');
  const waiting = (bound?.status === 'False' && !!bound.reason && WAITING_REASONS.has(bound.reason)) || (accepted?.status === 'True' && !bound?.reason);
  if (waiting) {
    const pool = offering && capacities ? poolFor(offering, capacities, project) : undefined;
    const counts = pool ? (pool.total === 0 ? ' · no servers in pool' : ` · ${pool.free} of ${pool.total} free`) : '';
    const next: NextStep | undefined = pool && pool.free === 0 ? { text: `Add capacity to ${offering!.capacityPool}`, to: 'capacity', pool: offering!.capacityPool } : undefined;
    return result({ kind: 'Waiting', label: `Waiting for capacity${counts}`, attention: 'unavailable', pool, next });
  }
  if (accepted?.status === 'False') {
    return result({ kind: 'Rejected', label: accepted.reason ? reasonWords(accepted.reason) : 'Rejected', attention: 'conflict' });
  }
  const reason = bound?.reason ?? accepted?.reason;
  if (reason) return result({ kind: 'Blocked', label: reasonWords(reason), attention: 'unavailable' });
  return result({ kind: 'Pending', label: 'Pending', attention: undefined });
}
