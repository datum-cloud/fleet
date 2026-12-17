// What the Offerings tab reads and writes. Labels are for reading only:
// every write, key and link uses resource names.

import type { BadgeType } from '../components/status-badge';
import { capacityRefusal, isReservedFor } from './capacity-state';
import { fitsAny } from './profile-fit';
import {
  CAPACITY_POOL_LABEL,
  DISPLAY_NAME_ANNOTATION,
  selectorMatches,
  selectsBeyondPool,
  type Audience,
  type AssignmentState,
  type MachineCapacity,
  type MachineOffering,
  type MachineProfile,
  type OfferingAssignment,
  type ProfileRestriction,
  type RawMachineOffering,
  type RawMachineOfferingAssignment,
} from '../types';

export const ALL_CONSUMERS_LABEL = 'All consumer projects';
/** The audience picker's value for every engaged consumer. Project names never contain it. */
export const ALL_CONSUMERS = '*';

export function audienceLabel(audience: Audience, projectLabel: (name: string) => string): string {
  return audience.kind === 'all' ? ALL_CONSUMERS_LABEL : projectLabel(audience.project);
}

/** The picker value an audience is written as. */
export function audienceValue(audience: Audience): string {
  return audience.kind === 'all' ? ALL_CONSUMERS : audience.project;
}

export function profileRestrictionLabel(profiles: ProfileRestriction): string {
  return profiles.mode === 'AllSupported' ? 'All' : profiles.profiles.join(', ');
}

export function offeringProfilesLabel(offering: Pick<MachineOffering, 'allowedProfiles' | 'customProfiles'>): string {
  const names = offering.allowedProfiles.join(', ') || 'None';
  return offering.customProfiles ? `${names} + custom` : names;
}

/** What consumers may do with a Machine of the offering, or nothing when they may do neither. */
export function accessLabel(offering: Pick<MachineOffering, 'powerControl' | 'consoleModes'>): string {
  const parts = [offering.powerControl && 'Power on/off', ...offering.consoleModes.map((mode) => `${mode} console`)].filter(Boolean);
  return parts.join(' · ');
}

export interface AssignmentStatus {
  type: BadgeType;
  label: string;
  /** The tooltip: the condition's message, else its reason. */
  reason?: string;
  /** The deciding condition as Fleet wrote it, last in the tooltip. */
  raw?: string;
  /** Profiles the assignment names that the offering does not support: they grant nothing, the rest still publish. */
  unsupported?: string[];
}

/**
 * The profiles of an Accepted=False ProfileNotOffered message, as the status
 * reconciler writes it: "The offering does not support: a, b. Those profiles
 * grant nothing." (internal/staging/assignments.go, pinned by
 * TestAssignmentProfileNotOfferedMessageListsProfiles). Empty when it does not parse.
 */
export function unsupportedProfiles(message: string | undefined): string[] {
  const match = message?.match(/^The offering does not support: (.+)\. Those profiles grant nothing\.$/);
  return match ? match[1].split(', ').filter(Boolean) : [];
}

const projectCount = (count: number) => `${count} project${count === 1 ? '' : 's'}`;

// Why an assignment publishes nothing, by the reason the assignment status
// reconciler wrote (internal/staging/assignments.go).
const NOT_PUBLISHED: Record<string, string> = {
  OfferingNotFound: 'offering missing',
  InvalidMode: 'invalid profile choice',
  ProfileNotOffered: 'profiles not offered',
  NoPermittedProfiles: 'no offered profiles',
  NoEligibleProjects: 'no consumer projects',
  PublicationConflict: 'name conflict',
  Revoked: 'revoked',
};

/**
 * One badge for an assignment's evaluation and delivery, from the conditions
 * its status reconciler writes, in plain words. Unreported or stale status is
 * never read as delivered.
 */
export function assignmentStatus(assignment: OfferingAssignment): AssignmentStatus {
  const { accepted, revoked, published, delivery, generation, observedGeneration } = assignment;
  const why = (c: { message?: string; reason?: string }) => c.message || c.reason;
  const raw = (type: string, c: { state: string; reason?: string }) => `${type} ${c.state}${c.reason ? ` (${c.reason})` : ''}`;
  const not = (c: { reason?: string }) => `Not published: ${NOT_PUBLISHED[c.reason ?? ''] ?? (c.reason || 'unknown reason')}`;
  if (observedGeneration === undefined && accepted.state === 'Unknown' && published.state === 'Unknown') {
    return { type: 'muted', label: 'Not checked yet', reason: "Fleet hasn't checked this access grant yet." };
  }
  if (generation !== undefined && observedGeneration !== undefined && observedGeneration < generation) {
    return { type: 'muted', label: 'Updating', reason: "Fleet hasn't checked the latest change yet." };
  }
  // Some named profiles are not offered: they grant nothing, but the others still
  // publish, so the delivery below decides the badge and the gap is a warning.
  const partial = accepted.state === 'False' && accepted.reason === 'ProfileNotOffered';
  if (accepted.state === 'False' && !partial) return { type: 'danger', label: not(accepted), reason: why(accepted), raw: raw('Accepted', accepted) };
  const status = delivered(assignment, why, raw, not);
  if (!partial) return status;
  const unsupported = unsupportedProfiles(accepted.message);
  return {
    ...status,
    type: status.type === 'success' ? 'warning' : status.type,
    unsupported,
    reason: [status.reason, unsupported.length ? `Not offered, so they grant nothing: ${unsupported.join(', ')}.` : why(accepted)].filter(Boolean).join(' '),
    raw: [status.raw, raw('Accepted', accepted)].filter(Boolean).join('\n'),
  };
}

function delivered(
  assignment: OfferingAssignment,
  why: (c: { message?: string; reason?: string }) => string | undefined,
  raw: (type: string, c: { state: string; reason?: string }) => string,
  not: (c: { reason?: string }) => string
): AssignmentStatus {
  const { revoked, published, delivery } = assignment;
  if (revoked.state === 'True') {
    // Plain words for what a suspension does; the condition as Fleet wrote it is the raw line.
    if (revoked.reason === 'Suspended') return { type: 'muted', label: 'Suspended', reason: 'No new Machines; running ones keep going.', raw: raw('Revoked', revoked) };
    return { type: 'warning', label: not(revoked), reason: why(revoked), raw: raw('Revoked', revoked) };
  }
  if (published.state === 'True') {
    const label = !delivery ? 'Published' : delivery.published === delivery.eligible ? `Published to ${projectCount(delivery.eligible)}` : `Published to ${delivery.published} of ${projectCount(delivery.eligible)}`;
    return { type: 'success', label, reason: delivery ? `Live in ${projectCount(delivery.published)}.` : why(published), raw: raw('Published', published) };
  }
  if (published.state === 'False') {
    const detail = { reason: why(published), raw: raw('Published', published) };
    switch (published.reason) {
      case 'NoEligibleProjects':
      case 'Revoked':
        return { type: 'muted', label: not(published), ...detail };
      case 'PublicationConflict':
        return { type: 'danger', label: not(published), ...detail };
      case 'PublicationPending':
        return { type: 'warning', label: delivery ? `Publishing: ${delivery.published} of ${projectCount(delivery.eligible)}` : 'Publishing', ...detail };
      default:
        return { type: 'warning', label: not(published), ...detail };
    }
  }
  return { type: 'muted', label: 'Unknown', reason: why(published) ?? 'Delivery is unknown.', raw: raw('Published', published) };
}

/** Assignment names are derived from the offering and the audience, so the same grant can't be made twice by mistake. */
export function assignmentName(offering: string, audience: Audience): string {
  return audience.kind === 'all' ? `${offering}.all-consumers` : `${offering}.project.${audience.project}`;
}

export function audienceFromValue(value: string): Audience {
  return value === ALL_CONSUMERS ? { kind: 'all' } : { kind: 'project', project: value };
}

export function restriction(mode: ProfileRestriction['mode'], profiles: string[] = []): ProfileRestriction {
  return mode === 'Selected' ? { mode, profiles: [...new Set(profiles)] } : { mode: 'AllSupported' };
}

export function toRawAssignment(offering: string, audience: Audience, profiles: ProfileRestriction): RawMachineOfferingAssignment {
  return {
    metadata: { name: assignmentName(offering, audience) },
    spec: {
      machineOfferingRef: { name: offering },
      // Omitted means AllSupported.
      ...(profiles.mode === 'Selected' && { profiles: { mode: 'Selected', allowedProfiles: profiles.profiles.map((name) => ({ name })) } }),
      audience: audience.kind === 'all' ? { entitledProjects: { enabled: true } } : { projectRef: { name: audience.project } },
      state: 'Active',
    },
  };
}

/** A merge patch that changes only the profile restriction. AllSupported removes the field, which means the same. */
export function profilesPatch(profiles: ProfileRestriction) {
  return {
    spec: {
      profiles: profiles.mode === 'Selected' ? { mode: 'Selected', allowedProfiles: profiles.profiles.map((name) => ({ name })) } : null,
    },
  };
}

export function statePatch(state: AssignmentState) {
  return { spec: { state } };
}

export interface OfferingFormValues {
  name?: string;
  displayName?: string;
  allowedProfiles: string[];
  /** "<namespace>/<pool>", chosen from the pools that MachineCapacities carry. */
  capacity: string;
  powerControl?: boolean;
  /** Sold only to the projects a server in the pool is reserved for. */
  reservedOnly?: boolean;
}

function capacitySelector(capacity: string) {
  const [namespace, pool] = capacity.split('/');
  return { namespace, pool };
}

/** A new offering. Custom profiles and console access stay off. */
export function toRawMachineOffering(values: OfferingFormValues & { name: string }): RawMachineOffering {
  const { namespace, pool } = capacitySelector(values.capacity);
  const displayName = values.displayName?.trim();
  return {
    metadata: { name: values.name, ...(displayName && { annotations: { [DISPLAY_NAME_ANNOTATION]: displayName } }) },
    spec: {
      profilePolicy: {
        allowedProfiles: values.allowedProfiles.map((name) => ({ name })),
        customProfiles: { enabled: false },
      },
      access: { consoleModes: [], powerControl: !!values.powerControl },
      capacity: {
        machineCapacities: { namespace, selector: { matchLabels: { [CAPACITY_POOL_LABEL]: pool } } },
        ...(values.reservedOnly && { reservedOnly: true }),
      },
    },
  };
}

/** The pool an offering's form starts with, or undefined when it selects no pool. */
export function currentCapacity(offering: Pick<MachineOffering, 'capacityNamespace' | 'capacityPool'>): string | undefined {
  return offering.capacityNamespace && offering.capacityPool ? `${offering.capacityNamespace}/${offering.capacityPool}` : undefined;
}

/**
 * A merge patch for the fields the form edits, guarded by the version that
 * was read. Custom profiles and console modes are left as they are. The
 * selector is rewritten only when the pool changes, and then to exactly the
 * pool label.
 */
export function offeringPatch(offering: MachineOffering, values: OfferingFormValues) {
  const displayName = values.displayName?.trim() || undefined;
  const spec: Record<string, unknown> = {
    profilePolicy: { allowedProfiles: values.allowedProfiles.map((name) => ({ name })) },
    access: { powerControl: !!values.powerControl },
  };
  const capacity: Record<string, unknown> = {};
  if (values.capacity !== currentCapacity(offering)) {
    const { namespace, pool } = capacitySelector(values.capacity);
    const cleared = Object.fromEntries(Object.keys(offering.selector?.matchLabels ?? {}).map((key) => [key, null]));
    capacity.machineCapacities = {
      namespace,
      selector: { matchLabels: { ...cleared, [CAPACITY_POOL_LABEL]: pool }, matchExpressions: null },
    };
  }
  // Absent means false, so turning it off removes the field.
  if (!!values.reservedOnly !== !!offering.reservedOnly) capacity.reservedOnly = values.reservedOnly ? true : null;
  if (Object.keys(capacity).length) spec.capacity = capacity;
  return {
    metadata: {
      resourceVersion: offering.resourceVersion,
      ...(displayName !== offering.displayName && { annotations: { [DISPLAY_NAME_ANNOTATION]: displayName ?? null } }),
    },
    spec,
  };
}

/** Assignments in reading order: by offering label, then all consumers before named projects, then by project label. */
export function sortAssignments(
  assignments: OfferingAssignment[],
  offeringLabel: (name: string) => string,
  projectLabel: (name: string) => string
): OfferingAssignment[] {
  const key = (a: OfferingAssignment) => (a.audience.kind === 'all' ? '' : projectLabel(a.audience.project));
  return [...assignments].sort(
    (a, b) => offeringLabel(a.offering).localeCompare(offeringLabel(b.offering)) || key(a).localeCompare(key(b)) || a.name.localeCompare(b.name)
  );
}

/** Servers in one pool for one request: how many there are, how many the allocator could give it, and how many only a reservation keeps from it. */
export interface PoolCounts {
  total: number;
  /** The allocator could give these to the request now. */
  free: number;
  /** Otherwise free, but reserved for another consumer. */
  reserved: number;
  /** Otherwise free, but allocations could not be read: a Pending one may name them. */
  unknown: number;
}

/**
 * Whether the capacity is one an offering's selector selects: its namespace,
 * and every label requirement of the selector, not only the pool label. A
 * capacity without its labels read is matched on its pool label alone.
 */
export function inOfferingPool(
  capacity: Pick<MachineCapacity, 'namespace' | 'pool' | 'labels'>,
  offering: Pick<MachineOffering, 'capacityNamespace' | 'capacityPool' | 'selector'>
): boolean {
  if (!offering.capacityPool || capacity.namespace !== offering.capacityNamespace) return false;
  const labels = capacity.labels ?? (capacity.pool ? { [CAPACITY_POOL_LABEL]: capacity.pool } : {});
  return selectorMatches(offering.selector ?? { matchLabels: { [CAPACITY_POOL_LABEL]: offering.capacityPool } }, labels);
}

/** What a count is for: one project's request, the profiles it must fit, and whether only reserved servers serve it. */
export interface PoolRequest {
  project?: string;
  /** The Location a Machine names: only servers in it can be free for it. */
  location?: string;
  fits?: (capacity: MachineCapacity) => boolean | undefined;
  /**
   * A reserved-only offering: a server serves a project only when it is
   * reserved for that project. With a project, only its reserved servers are
   * counted; without one, only reserved servers, none of them free.
   */
  reservedOnly?: boolean;
}

/**
 * Counts one pool with capacityRefusal(), the one rule every tab uses. With
 * a project, a server reserved for it is free; without one, every reserved
 * server counts as reserved. `fits` says whether a server fits the profiles
 * asked for, or undefined when that cannot be told.
 */
export function poolCounts(capacities: MachineCapacity[], namespace: string, pool: string, request: PoolRequest = {}): PoolCounts {
  const counts = { total: 0, free: 0, reserved: 0, unknown: 0 };
  for (const capacity of capacities) {
    if (capacity.namespace !== namespace || capacity.pool !== pool) continue;
    if (request.reservedOnly && !(request.project ? isReservedFor(capacity, request.project) : capacity.reservedFor || capacity.reservedForRef)) continue;
    counts.total += 1;
    const fits = request.fits?.(capacity);
    const refusal = capacityRefusal(capacity, { project: request.project, location: request.location, fits });
    if (!refusal) counts.free += 1;
    else if (refusal === 'reserved' && fits !== false) counts.reserved += 1;
    else if (refusal === 'binding-unknown') counts.unknown += 1;
  }
  return counts;
}

/**
 * The servers an offering sells, counted for one request: the capacity its
 * whole selector selects, so the Offerings and Machines tabs count the same
 * servers. Undefined when the offering names no pool.
 */
export function offeringPoolCounts(
  offering: Pick<MachineOffering, 'capacityNamespace' | 'capacityPool' | 'selector' | 'reservedOnly'>,
  capacities: MachineCapacity[],
  request: Omit<PoolRequest, 'reservedOnly'> = {}
): PoolCounts | undefined {
  if (!offering.capacityPool || !offering.capacityNamespace) return undefined;
  return poolCounts(capacities.filter((c) => inOfferingPool(c, offering)), offering.capacityNamespace, offering.capacityPool, { ...request, reservedOnly: offering.reservedOnly });
}

/**
 * The projects that hold a reserved-only offering through reservations: each
 * project a server its selector selects is reserved for, sorted, with how
 * many of its servers are reserved for it. Empty for an ordinary offering.
 */
export function reservationHolders(
  offering: Pick<MachineOffering, 'capacityNamespace' | 'capacityPool' | 'selector' | 'reservedOnly'>,
  capacities: MachineCapacity[]
): { project: string; servers: number }[] {
  if (!offering.reservedOnly) return [];
  const servers = new Map<string, number>();
  for (const capacity of capacities) {
    if (capacity.reservedFor && inOfferingPool(capacity, offering)) servers.set(capacity.reservedFor, (servers.get(capacity.reservedFor) ?? 0) + 1);
  }
  return [...servers].map(([project, count]) => ({ project, servers: count })).sort((a, b) => a.project.localeCompare(b.project));
}

/**
 * Whether a reservation on the server grants its project the reserved-only
 * offering, as Fleet decides it (internal/offering/grant.go,
 * GrantsReservation and HoldsThrough): the server is not being deleted and is
 * for sale, adopted, or planned; or a Machine the project made through this
 * offering holds it. Fleet also checks that the Machine's project was not
 * recreated since; that cannot be read here. Pass capacities joined to their
 * allocations (withBinding), which leaves Released ones out.
 */
export function reservationCounts(capacity: MachineCapacity, offering: string): boolean {
  if (capacity.machineReservedOnly && capacity.machineOffering === offering && capacity.machineProject && isReservedFor(capacity, capacity.machineProject)) return true;
  return !capacity.deleting && (capacity.allocationPolicy === 'Enabled' || !!capacity.adopted || !!capacity.planned || !!capacity.expectedProfile);
}

/**
 * Whether a project holds a reserved-only offering through reservations: a
 * server the offering's selector selects is reserved for it, and that
 * reservation counts. Undefined when capacity is unread; false for an
 * ordinary offering.
 */
export function holdsByReservation(
  offering: Pick<MachineOffering, 'name' | 'capacityNamespace' | 'capacityPool' | 'selector' | 'reservedOnly'>,
  project: string,
  capacities: MachineCapacity[] | undefined
): boolean | undefined {
  if (!offering.reservedOnly) return false;
  if (!capacities) return undefined;
  return capacities.some((capacity) => isReservedFor(capacity, project) && reservationCounts(capacity, offering.name) && inOfferingPool(capacity, offering));
}

/**
 * "1 free of 8", or "1 free · 1 reserved of 8": a reserved server is never
 * counted free. "? free of 8" when a server could be free but allocations
 * could not be read.
 */
export function freeLabel(counts: PoolCounts): string {
  const free = counts.unknown ? '?' : String(counts.free);
  return counts.reserved ? `${free} free · ${counts.reserved} reserved of ${counts.total}` : `${free} free of ${counts.total}`;
}

/** Whether a server fits one of the offering's profiles; undefined when custom profiles or an unread profile make that unknowable. */
export function offeringFit(offering: Pick<MachineOffering, 'allowedProfiles' | 'customProfiles'>, profiles: Map<string, MachineProfile['spec']> | undefined) {
  return (capacity: Pick<MachineCapacity, 'hardware'>) => (offering.customProfiles ? undefined : fitsAny(offering.allowedProfiles, profiles, capacity.hardware));
}

/**
 * Whether a project may take this capacity through an offering that sells
 * it, by the offering's whole selector, as Fleet grants acquisition: an
 * ordinary offering needs an Active assignment that reaches the project; a
 * reserved-only offering needs none, and serves the project only a server
 * reserved for it. Undefined when that cannot be told: offerings or
 * assignments unread, or a capacity without its labels and an offering of
 * its pool whose selector narrows by more than the pool label.
 */
export function projectHasOfferingFor(
  capacity: Pick<MachineCapacity, 'namespace' | 'pool' | 'labels' | 'reservedFor' | 'reservedForRef'>,
  project: string,
  offerings: MachineOffering[] | undefined,
  assignments: OfferingAssignment[] | undefined
): boolean | undefined {
  if (!offerings || !assignments) return undefined;
  if (!capacity.pool) return false;
  const selling = offerings.filter((o) => inOfferingPool(capacity, o));
  const assigned = (o: MachineOffering) => assignments.some((a) => a.offering === o.name && a.state === 'Active' && !a.grantsNothing && (a.audience.kind === 'all' || a.audience.project === project));
  const granted = selling.some((o) => (o.reservedOnly ? isReservedFor(capacity, project) : assigned(o)));
  if (granted) return true;
  // Without its labels, a capacity cannot be matched against a selector that narrows beyond the pool.
  const unmatched = !capacity.labels && offerings.some((o) => o.capacityNamespace === capacity.namespace && o.capacityPool === capacity.pool && selectsBeyondPool(o));
  return unmatched ? undefined : false;
}
