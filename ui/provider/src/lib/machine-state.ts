// One staff-readable state per consumer Machine. The Machine's own
// conditions come first: they say whether it is bound and ready, and why not.
// The provider's offerings, assignments, profiles, capacities and allocations
// only explain a reason the Machine gives in general terms (access not
// granted, offering or profile not published yet, no conditions at all),
// using the same grant rule as Fleet's publisher (internal/offering/grant.go,
// internal/staging/publisher.go). They never replace a reason the Machine
// states itself, and nothing is guessed while those reads are still loading.

import { findCondition, type Condition } from '../../../shared/conditions';
import type { Machine as RawMachine } from '../../../shared/fleet-api';
import { type MachineCapacity, type MachineOffering, type MachineProfile, type OfferingAssignment } from '../types';
import { projectRef, sameConsumer } from './capacity-state';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { freeLabel, holdsByReservation, offeringPoolCounts, type PoolCounts } from './offerings';
import { fitsAny } from './profile-fit';
import { bindingPhase, type AllocationRecord } from './reservation';

export type MachineStateKind =
  | 'Running'
  | 'Bound'
  | 'Preparing'
  | 'Releasing'
  | 'ReleaseUnproven'
  | 'Reclaimed'
  | 'Waiting'
  | 'OfferingNotFound'
  | 'NoGrant'
  | 'Suspended'
  | 'ProfileMissing'
  | 'ProfileNotOffered'
  | 'Rejected'
  | 'Blocked'
  | 'Checking'
  | 'Pending';

/** Filter labels: one per kind, without the server or counts a row adds. */
export const STATE_KIND_LABEL: Record<MachineStateKind, string> = {
  Running: 'Running',
  Bound: 'In use',
  Preparing: 'Preparing',
  Releasing: 'Releasing',
  ReleaseUnproven: 'Release not confirmed',
  Reclaimed: 'Taken back',
  Waiting: 'Waiting for a server',
  OfferingNotFound: 'Offering not found',
  NoGrant: 'No access grant',
  Suspended: 'Offering suspended',
  ProfileMissing: 'Hardware profile not found',
  ProfileNotOffered: 'Hardware profile not in offering',
  Rejected: 'Rejected',
  Blocked: 'Blocked',
  Checking: 'Checking',
  Pending: 'Pending',
};

/** Red is a fault staff must fix, amber is waiting or needs a look; ordinary states carry no colour. */
export type StateAttention = 'conflict' | 'unavailable' | undefined;

/** What staff can do about it, and where. */
export type NextStep =
  | { text: string; to: 'offerings'; offering?: string }
  | { text: string; to: 'profiles' }
  | { text: string; to: 'capacity'; pool?: string }
  /** The Devices list narrowed to servers not registered as capacity. */
  | { text: string; to: 'register' }
  /** A server's Device page, in the inventory namespace. */
  | { text: string; to: 'device'; name: string };

export interface MachineState {
  kind: MachineStateKind;
  /** The state in words: "Running on srv-01", "Waiting for a server · 0 free of 1". */
  label: string;
  /** The same without the server, for views that show the server beside it: "Running". */
  short: string;
  attention: StateAttention;
  /** One plain sentence: why the Machine is in this state. */
  reason: string;
  /** The raw conditions, one line each, as secondary detail. */
  conditions: string[];
  next?: NextStep;
  /** The allocation binding this Machine, and the capacity it names. */
  allocation?: AllocationRecord;
  capacity?: MachineCapacity;
  offering?: MachineOffering;
  /** Free and total capacity in the offering's pool, as this project may use it. */
  pool?: PoolCounts;
}

export interface MachineStateInput {
  machine: RawMachine;
  /** The consumer project the Machine lives in. */
  project: string;
  /** Undefined when the list could not be read: that cause is then not checked. */
  assignments?: OfferingAssignment[];
  offerings?: MachineOffering[];
  /** The provider's MachineProfiles. */
  profiles?: MachineProfile[];
  /** Joined to their allocations with withBinding(), as the Servers page shows them. */
  capacities?: MachineCapacity[];
  allocations?: AllocationRecord[];
  /** Why the allocations could not be read, when they could not: free servers are then not counted. */
  bindingError?: string;
  /** A provider read has not answered yet: nothing is guessed from the provider side. */
  loading?: boolean;
  /** How a bound server is named; the capacity's name by default. */
  serverLabel?: (capacity: MachineCapacity | undefined, allocation: AllocationRecord) => string;
}

const MACHINE_UID_LABEL = 'fleet.datumapis.com/machine-uid';

/** "MachineClassPending" → "Machine class pending"; acronyms stay: "BMCUnavailable" → "BMC unavailable". */
export function reasonWords(reason: string): string {
  const words = reason.replace(/([a-z0-9])([A-Z])/g, '$1 $2').replace(/([A-Z]+)([A-Z][a-z])/g, '$1 $2').split(' ');
  return words.map((word, i) => (/^[A-Z0-9]{2,}$/.test(word) ? word : i === 0 ? word : word.toLowerCase())).join(' ');
}

/** Plain names for the Machine's condition types; any other type is split into words. */
export const CONDITION_LABEL: Record<string, string> = {
  Accepted: 'Accepted',
  RequestResolved: 'Request resolved',
  Bound: 'Bound to a server',
  Ready: 'Ready',
};

export const conditionLabel = (type: string) => CONDITION_LABEL[type] ?? reasonWords(type);

/** One condition, plain name first, then its status, reason and message as Fleet wrote them. */
export function conditionLine(c: Condition): string {
  return `${conditionLabel(c.type)}: ${c.status}${c.reason ? ` · ${c.reason}` : ''}${c.message ? ` · ${c.message}` : ''}`;
}

/**
 * Plain words for the reasons Fleet writes on a Machine
 * (internal/staging/handler.go, internal/requestedhardware, internal/allocation/network.go):
 * a short label and one sentence. A reason without words is shown as words split from it.
 */
export const MACHINE_REASON: Record<string, { label: string; reason: string }> = {
  AccessNotGranted: { label: 'Not granted', reason: 'No active access grant gives this project the offering or hardware profile.' },
  MachineClassPending: { label: 'Offering not published yet', reason: "The offering is not published to the project's machine classes yet." },
  MachineProfilePending: { label: 'Hardware profile not published yet', reason: "The hardware profile is not published to the project yet." },
  SourceMachineProfilePending: { label: 'Hardware profile not published yet', reason: "The provider's hardware profile behind it is not published yet." },
  PublicationPending: { label: 'Publishing', reason: "The offering is being published to the project." },
  PublicationDrift: { label: 'Machine class out of date', reason: "The project's copy of the offering differs from the provider's." },
  UnresolvedPublication: { label: 'Machine class unreadable', reason: "Fleet could not match the project's offering to the provider's." },
  RequestedHardwareConflict: { label: 'Hardware request changed', reason: 'The hardware the Machine asks for changed after it was accepted.' },
  InsufficientCapacity: { label: 'Waiting for a server', reason: 'No free server fits the request.' },
  CustodyLost: { label: 'Server custody lost', reason: 'Fleet no longer holds the server this Machine was given.' },
  NetworkAttachmentUnsupported: { label: 'Network not supported', reason: "The server's site cannot attach the requested network." },
  NetworkUseNotAuthorized: { label: 'Network not permitted', reason: 'The project may not use the requested network.' },
  NetworkNotReady: { label: 'Network not ready', reason: 'The requested network is not ready.' },
  NetworkPending: { label: 'Network pending', reason: 'The network attachment is being programmed.' },
  AttachmentPointUnknown: { label: 'Network port unknown', reason: "Fleet does not know which switch port the server's interface uses." },
  NetworkConfigurationChanged: { label: 'Network changed', reason: 'The network configuration changed and is being applied again.' },
  ProfileDeleting: { label: 'Hardware profile being deleted', reason: 'The hardware profile the Machine asks for is being deleted.' },
  ProfileInvalid: { label: 'Hardware profile invalid', reason: 'The hardware profile the Machine asks for does not name exact hardware.' },
  ReclaimedByProvider: { label: 'Taken back', reason: "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again." },
};

/** The reason Fleet writes on Bound and Ready once the provider takes a Machine's server back. */
export const RECLAIMED_REASON = 'ReclaimedByProvider';

/**
 * The Machine's Bound or Ready condition that says its server was taken back,
 * if one does: any status but True. A Machine bound again (Bound True) is not
 * taken back, whatever a stale Ready still says.
 */
function reclaimedCondition(machine: Pick<RawMachine, 'status'>): Condition | undefined {
  const conditions = machine.status?.conditions ?? [];
  if (findCondition(conditions, 'Bound')?.status === 'True') return undefined;
  return ['Bound', 'Ready'].map((type) => findCondition(conditions, type)).find((c) => c && c.status !== 'True' && c.reason === RECLAIMED_REASON);
}

/** Whether the provider took this Machine's server back. Such a Machine is never bound again, so it waits for no server. */
export const isReclaimed = (machine: Pick<RawMachine, 'status'>): boolean => !!reclaimedCondition(machine);

const plain = (reason: string) => MACHINE_REASON[reason] ?? { label: reasonWords(reason), reason: `Fleet reports ${reasonWords(reason).toLowerCase()}.` };

/**
 * The one current allocation binding this Machine: not Released, for this
 * project and this Machine by name, and for this incarnation when both carry
 * a UID. More than one is not a binding anyone can name.
 */
export function machineAllocation(machine: RawMachine, project: string, allocations: AllocationRecord[] | undefined): AllocationRecord | undefined {
  const namespace = machine.metadata.namespace ?? 'default';
  const uid = machine.metadata.uid;
  const matches = (allocations ?? []).filter((record) => {
    const { spec, metadata } = record;
    const pinned = metadata.labels?.[MACHINE_UID_LABEL];
    return (
      bindingPhase(record) !== 'Released' && sameConsumer(spec.consumerRef, projectRef(project)) && spec.machineRef.name === machine.metadata.name &&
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
 * What a project may acquire through an offering, as Fleet's publisher
 * grants it. Grants add up: every applicable Active assignment contributes,
 * a Suspended one contributes nothing and takes nothing away. Selected
 * grants the listed profiles the offering still allows; AllSupported grants
 * the offering's profiles and its custom profiles when it permits them; an
 * assignment Fleet reads as granting nothing contributes nothing. A
 * reserved-only offering is held, as AllSupported, by every project a server
 * its selector selects is reserved for (`reservations`, the capacity list):
 * `reserved` says so, and is undefined when capacity is unread. When the
 * provider's profiles are known, one that does not exist is not published.
 */
export function grantFor(
  offering: MachineOffering,
  assignments: OfferingAssignment[],
  project: string,
  existing?: Set<string>,
  reservations?: MachineCapacity[]
): { profiles: Set<string>; custom: boolean; by: OfferingAssignment[]; reserved?: boolean } {
  const profiles = new Set<string>();
  const by: OfferingAssignment[] = [];
  let custom = false;
  const reserved = holdsByReservation(offering, project, reservations);
  if (reserved) {
    for (const name of offering.allowedProfiles) profiles.add(name);
    custom = offering.customProfiles;
  }
  for (const assignment of applicableAssignments(assignments, offering.name, project)) {
    if (assignment.state !== 'Active' || assignment.grantsNothing) continue;
    const granted = assignment.profiles.mode === 'Selected' ? assignment.profiles.profiles.filter((name) => offering.allowedProfiles.includes(name)) : offering.allowedProfiles;
    const withCustom = assignment.profiles.mode === 'AllSupported' && offering.customProfiles;
    for (const name of granted) profiles.add(name);
    custom ||= withCustom;
    if (granted.length || withCustom) by.push(assignment);
  }
  if (existing) for (const name of [...profiles]) if (!existing.has(name)) profiles.delete(name);
  return { profiles, custom, by, ...(offering.reservedOnly && { reserved }) };
}

/**
 * The offering's servers as one project's request sees them, counted with
 * capacityRefusal() over the offering's whole selector, as the Offerings tab
 * counts them: a server reserved for the project is free for it, and one that
 * does not fit the Machine's profile is not. Pass capacities joined to their
 * allocations (withBinding), or a server being allocated counts as free.
 */
export function poolFor(offering: MachineOffering, capacities: MachineCapacity[], project: string, fits?: (capacity: MachineCapacity) => boolean | undefined, location?: string): PoolCounts | undefined {
  return offeringPoolCounts(offering, capacities, { project, fits, location });
}

const WAITING_REASONS = new Set(['InsufficientCapacity']);
/** Reasons that say only that something is not published or granted: the provider side may say why. */
const GENERAL_REASONS = new Set(['AccessNotGranted', 'MachineClassPending', 'MachineProfilePending', 'PublicationPending']);

type Explained = Omit<MachineState, 'conditions' | 'allocation' | 'capacity' | 'offering' | 'short'> & { short?: string };

/**
 * Why the provider side keeps the Machine from its offering or profile, or
 * undefined when every check passes or a read it needs is missing.
 */
function providerCause(input: MachineStateInput, offering: MachineOffering | undefined): Explained | undefined {
  const { machine, project, assignments, offerings, profiles } = input;
  const className = machine.spec.machineClassRef.name;
  const profile = machine.spec.machineProfileRef.name;
  if (offerings && !offering) {
    return { kind: 'OfferingNotFound', label: 'Offering not found', attention: 'conflict', reason: `No offering is named ${className}.`, next: { text: 'Open Offerings', to: 'offerings' } };
  }
  if (!offering || !assignments) return undefined;
  // A reserved-only offering needs no assignment: a server reserved for the project grants it.
  const reserved = holdsByReservation(offering, project, input.capacities);
  if (reserved === undefined && offering.reservedOnly) return undefined;
  // An assignment Fleet reads as granting nothing (a bad mode or audience) counts as none.
  const applicable = applicableAssignments(assignments, offering.name, project).filter((a) => !a.grantsNothing);
  if (applicable.length === 0 && !reserved) {
    if (offering.reservedOnly) {
      return { kind: 'NoGrant', label: 'No server reserved for this project', attention: 'conflict', reason: `${offering.label} is sold only with a reservation, and no server in ${offering.capacityPool ?? 'its pool'} is reserved for this project.`, next: { text: `Reserve a server in ${offering.capacityPool ?? 'its pool'}`, to: 'capacity', pool: offering.capacityPool } };
    }
    return { kind: 'NoGrant', label: 'No access grant for this project', attention: 'conflict', reason: `No access grant opens ${offering.label} to this project or to all consumer projects.`, next: { text: `Grant ${offering.label}`, to: 'offerings', offering: offering.name } };
  }
  if (!reserved && applicable.every((a) => a.state === 'Suspended')) {
    return { kind: 'Suspended', label: 'Offering suspended', attention: 'conflict', reason: `Every access grant of ${offering.label} that applies to this project is suspended.`, next: { text: `Resume ${offering.label}`, to: 'offerings', offering: offering.name } };
  }
  const existing = profiles && new Set(profiles.map((p) => p.name));
  const grant = grantFor(offering, assignments, project, undefined, input.capacities);
  // A profile the offering does not name may be the customer's own; only a grant without custom profiles rules it out.
  if (!grant.profiles.has(profile) && !grant.custom) {
    if (existing && !existing.has(profile)) {
      return { kind: 'ProfileMissing', label: 'Hardware profile not found', attention: 'conflict', reason: `No MachineProfile is named ${profile}.`, next: { text: 'Open Hardware profiles', to: 'profiles' } };
    }
    return { kind: 'ProfileNotOffered', label: 'Hardware profile not in the offering', attention: 'conflict', reason: grant.reserved ? `${offering.label} does not offer ${profile}.` : `The access grants of ${offering.label} for this project do not include ${profile}.`, next: { text: `Offer ${profile} in ${offering.label}`, to: 'offerings', offering: offering.name } };
  }
  if (grant.profiles.has(profile) && existing && !existing.has(profile)) {
    return { kind: 'ProfileMissing', label: 'Hardware profile not found', attention: 'conflict', reason: `${offering.label} offers ${profile}, but no MachineProfile is named ${profile}, so it is not published.`, next: { text: 'Open Hardware profiles', to: 'profiles' } };
  }
  return undefined;
}

/**
 * Where staff look at the server a Machine holds: its Device page when its
 * capacity is in the inventory namespace, else its pool on the Servers page.
 */
function serverStep(allocation: AllocationRecord | undefined, capacity: MachineCapacity | undefined, server: string | undefined): NextStep | undefined {
  if (!allocation) return undefined;
  const text = `Open ${server ?? 'the server'}`;
  if (allocation.spec.machineCapacityRef.namespace === INVENTORY_NAMESPACE && allocation.spec.deviceRef.name) return { text, to: 'device', name: allocation.spec.deviceRef.name };
  return { text, to: 'capacity', pool: capacity?.pool };
}

export function machineState(input: MachineStateInput): MachineState {
  const { machine, project, offerings, capacities, allocations, profiles } = input;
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
  const result = (state: Explained): MachineState => ({ ...base, short: state.label, ...state });
  const ready = condition('Ready');
  const bound = condition('Bound');
  const accepted = condition('Accepted');
  const resolved = condition('RequestResolved');

  if (machine.metadata.deletionTimestamp) {
    if (ready?.reason === 'ReleaseUnproven') {
      return result({
        kind: 'ReleaseUnproven', label: on('Release not confirmed on') ?? 'Release not confirmed', short: 'Release not confirmed', attention: 'conflict',
        reason: 'Fleet cannot show that nothing ran on the server while it was bound, so the server stays allocated until staff resolve it.',
        next: serverStep(allocation, capacity, server),
      });
    }
    return result({ kind: 'Releasing', label: on('Releasing') ?? 'Releasing', short: 'Releasing', attention: undefined, reason: 'Deleted; Fleet is releasing and wiping its server.' });
  }
  // Final: the Machine is never bound again, so it waits for no server and no step offers to bind it.
  const reclaimed = reclaimedCondition(machine);
  if (reclaimed) return result({ kind: 'Reclaimed', label: 'Taken back', attention: undefined, reason: reclaimed.message || MACHINE_REASON[RECLAIMED_REASON].reason });
  if (ready?.status === 'True') return result({ kind: 'Running', label: on('Running on') ?? 'Running', short: 'Running', attention: undefined, reason: 'Bound to its server and handed over.' });
  if (bound?.status === 'True') {
    // An allocation-only binding is complete without Ready: Fleet does not install it.
    if (ready?.reason === 'AllocationOnly') return result({ kind: 'Bound', label: on('In use on') ?? 'In use', short: 'In use', attention: undefined, reason: 'The server is in use. Fleet does not power it, install it or attach its network.' });
    const why = ready?.reason ? plain(ready.reason).reason : 'Fleet is preparing the server.';
    return result({ kind: 'Preparing', label: on('Preparing on') ?? 'Preparing', short: 'Preparing', attention: 'unavailable', reason: why });
  }
  if (allocation) return result({ kind: 'Preparing', label: on('Binding to') ?? 'Binding', short: 'Binding', attention: 'unavailable', reason: 'A server is chosen and Fleet is taking custody of it.' });

  // The Machine's own reason first. The request names a profile that cannot be resolved:
  if (resolved?.status === 'False' && resolved.reason) {
    if (resolved.reason === 'ProfileNotFound') {
      const cause = providerCause(input, offering);
      if (cause?.kind === 'ProfileMissing' || cause?.kind === 'ProfileNotOffered') return result(cause);
      const known = profiles?.some((p) => p.name === profile);
      if (profiles && !known) return result({ kind: 'ProfileMissing', label: 'Hardware profile not found', attention: 'conflict', reason: `No MachineProfile is named ${profile}.`, next: { text: 'Open Hardware profiles', to: 'profiles' } });
      return result({ kind: 'Blocked', label: 'Hardware profile not published yet', attention: 'unavailable', reason: `${profile} is not published to the project yet.` });
    }
    const words = plain(resolved.reason);
    return result({ kind: 'Rejected', label: words.label, attention: 'conflict', reason: words.reason, next: { text: 'Open Hardware profiles', to: 'profiles' } });
  }

  const reason = accepted?.status === 'False' ? accepted.reason : bound?.status === 'False' ? bound.reason : undefined;
  const waiting = (!!reason && WAITING_REASONS.has(reason)) || (accepted?.status === 'True' && !bound?.reason);
  if (waiting) {
    const fits = (c: MachineCapacity) => fitsAny([profile], profiles && new Map(profiles.map((p) => [p.name, p.spec])), c.hardware);
    // Only servers in the Machine's Location can be given it.
    const pool = offering && capacities ? poolFor(offering, capacities, project, fits, machine.spec.locationRef?.name) : undefined;
    // Fleet's own sentence, which names the Location, when none of the counts below says more.
    const said = reason ? (accepted?.status === 'False' ? accepted : bound)?.message : undefined;
    const counts = pool ? (pool.total === 0 ? (offering?.reservedOnly ? ' · none reserved' : ' · no servers in pool') : ` · ${freeLabel(pool)}`) : '';
    let next: NextStep | undefined;
    if (pool && pool.free === 0 && !pool.unknown) {
      if (pool.total > 0 || offering!.reservedOnly) next = { text: `See servers in ${offering!.capacityPool}`, to: 'capacity', pool: offering!.capacityPool };
      // Registration writes capacity in the inventory namespace only; elsewhere the unregistered servers are still where to look.
      else next = { text: offering!.capacityNamespace === INVENTORY_NAMESPACE ? 'Register a server' : 'Unregistered servers', to: 'register' };
    }
    const why = pool?.total === 0 && offering?.reservedOnly ? `No server in ${offering.capacityPool} is reserved for this project.`
      : pool?.total === 0 ? `No server is registered in ${offering!.capacityPool}.`
      : pool && pool.unknown && !pool.free ? `Free servers in ${offering!.capacityPool} cannot be counted: allocations could not be read (${input.bindingError ?? 'more than one names a server'}).`
        : pool && pool.reserved && !pool.free ? `Every otherwise free server in ${offering!.capacityPool} is reserved for another project.` : said || 'No free server fits the request.';
    return result({ kind: 'Waiting', label: `Waiting for a server${counts}`, attention: 'unavailable', reason: why, pool, next });
  }

  // A general reason, or none at all: the provider side may say why, once its reads have answered.
  if (!reason || GENERAL_REASONS.has(reason)) {
    if (input.loading && !reason) return result({ kind: 'Checking', label: 'Checking', attention: undefined, reason: 'Reading offerings and access grants.' });
    const cause = input.loading ? undefined : providerCause(input, offering);
    if (cause) return result(cause);
  }
  if (accepted?.status === 'False') {
    const words = accepted.reason ? plain(accepted.reason) : { label: 'Rejected', reason: 'Fleet rejected the request.' };
    return result({ kind: 'Rejected', label: words.label, attention: 'conflict', reason: words.reason });
  }
  if (reason) {
    const words = plain(reason);
    return result({ kind: 'Blocked', label: words.label, attention: 'unavailable', reason: words.reason });
  }
  return result({ kind: 'Pending', label: 'Pending', attention: undefined, reason: 'Fleet has not reported on this Machine yet.' });
}
