// The reserved-only offering behind a reservation. Reserving a server for a
// project should leave the project able to use it, so the Reserve dialog
// makes sure a reserved-only MachineOffering selects the server before it
// writes the reservation: one that exists already, one it adds the server's
// profiles to, or a new one for the server's pool. A reserved-only offering
// grants nothing by itself; each project a server it selects is reserved for
// holds it, with every profile it supports, and no assignment. The class the
// customer names is the offering's name.

import { ApiError, createMachineOffering, fetchMachineOffering, patchMachineOffering } from './api';
import { isReservedFor } from './capacity-state';
import { inOfferingPool, toRawMachineOffering } from './offerings';
import { fitsProfile } from './profile-fit';
import { toMachineOffering, type MachineCapacity, type MachineOffering, type MachineProfile, type OfferingAssignment, type RawMachineOffering } from '../types';

/** Kubernetes names an offering, and so a customer's class, with at most this many characters. */
const NAME_LIMIT = 63;
const SUFFIX = '-reserved';

/** FNV-1a over the text, as eight hex digits: a short stable tag for a name. */
export function shortHash(text: string): string {
  let hash = 0x811c9dc5;
  for (let i = 0; i < text.length; i++) {
    hash ^= text.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  return (hash >>> 0).toString(16).padStart(8, '0');
}

/** Lowercase letters, digits and single hyphens, never at either end. */
export function nameSafe(text: string | undefined): string {
  return (text ?? '').toLowerCase().replace(/[^a-z0-9-]+/g, '-').replace(/-+/g, '-').replace(/^-|-$/g, '');
}

/**
 * The reserved-only offering's name for a pool: "<pool>-reserved". A pool
 * label that is not a valid name is made one; one too long for a name, a
 * name some other offering already has (`taken`), or a pool label that is
 * absent, gets a tag hashed from the namespace and pool, so the name is the
 * same every time for the same pool.
 */
export function reservedOfferingName(pool: string | undefined, namespace: string | undefined, taken: (name: string) => boolean = () => false): string {
  const safe = nameSafe(pool);
  const tag = shortHash(`${namespace ?? ''}/${pool ?? ''}`);
  if (!safe) return `reserved-${tag}`;
  const plain = `${safe}${SUFFIX}`;
  if (plain.length <= NAME_LIMIT && !taken(plain)) return plain;
  const room = NAME_LIMIT - SUFFIX.length - tag.length - 1;
  return `${safe.slice(0, room).replace(/-+$/, '')}-${tag}${SUFFIX}`;
}

/** The provider profiles the hardware fits, by name, sorted. */
export function fittingProfiles(profiles: Pick<MachineProfile, 'name' | 'spec'>[], hardware: MachineCapacity['hardware']): string[] {
  return profiles.filter((profile) => profile.spec && fitsProfile(profile.spec, hardware)).map((profile) => profile.name).sort();
}

/**
 * The profiles a server can be sold as: the ones its observed hardware fits,
 * or, for a planned server with none observed, the machine type staff expect
 * it to provide, when that profile exists.
 */
export function capacityProfiles(capacity: Pick<MachineCapacity, 'hardware' | 'planned' | 'expectedProfile'>, profiles: Pick<MachineProfile, 'name' | 'spec'>[]): string[] {
  if (capacity.planned) return capacity.expectedProfile && profiles.some((profile) => profile.name === capacity.expectedProfile) ? [capacity.expectedProfile] : [];
  return fittingProfiles(profiles, capacity.hardware);
}

/**
 * A new reserved-only offering for one pool. Everything else is what the
 * Create offering dialog starts with: power control on, no console, no
 * custom profiles, no display name, so staff and customers read the same
 * name.
 */
export function toReservedOffering(name: string, namespace: string, pool: string, profiles: string[]): RawMachineOffering {
  return toRawMachineOffering({ name, capacity: `${namespace}/${pool}`, allowedProfiles: profiles, powerControl: true, reservedOnly: true });
}

/** A merge patch adding profiles to an offering, guarded by the version read. The list is written whole, as a merge patch replaces lists. */
export function addProfilesPatch(offering: Pick<MachineOffering, 'allowedProfiles' | 'resourceVersion'>, profiles: string[]) {
  const names = [...new Set([...offering.allowedProfiles, ...profiles])];
  return { metadata: { resourceVersion: offering.resourceVersion }, spec: { profilePolicy: { allowedProfiles: names.map((name) => ({ name })) } } };
}

/** What has to happen so that a project a server is reserved for can use it. */
export type ReservedOfferingStep =
  /** A reserved-only offering selects the server and supports a profile it fits. */
  | { kind: 'ready'; offering: MachineOffering }
  /** None selects it: create one for its pool, with the profiles it fits. */
  | { kind: 'create'; name: string; profiles: string[]; raw: RawMachineOffering }
  /** One selects it but supports no profile it fits: add those. */
  | { kind: 'add-profiles'; offering: MachineOffering; profiles: string[] }
  /** Nothing the UI can write makes it usable; `profiles` when a new profile would. */
  | { kind: 'blocked'; reason: string; profiles?: boolean }
  /** Offerings or profiles are unread. */
  | { kind: 'unknown' };

/**
 * Decides the offering step for a server from the offerings and the
 * provider's profiles. Offerings are mutable, so a reserved-only offering
 * that lacks the server's profiles gets them rather than a second offering.
 * An offering that takes custom profiles may serve any hardware, so it is
 * ready as it is.
 */
export function reservedOfferingStep(
  capacity: Pick<MachineCapacity, 'namespace' | 'pool' | 'labels' | 'hardware' | 'planned' | 'expectedProfile'>,
  offerings: MachineOffering[] | undefined,
  profiles: Pick<MachineProfile, 'name' | 'spec'>[] | undefined
): ReservedOfferingStep {
  if (!offerings || !profiles) return { kind: 'unknown' };
  if (!capacity.pool || !capacity.namespace) return { kind: 'blocked', reason: 'The server has no pool, so no offering can sell it.' };
  const covering = offerings.filter((o) => o.reservedOnly && inOfferingPool(capacity, o)).sort((a, b) => a.name.localeCompare(b.name));
  const fitting = capacityProfiles(capacity, profiles);
  const ready = covering.find((o) => o.customProfiles || o.allowedProfiles.some((name) => fitting.includes(name)));
  if (ready) return { kind: 'ready', offering: ready };
  if (capacity.planned && !fitting.length) return { kind: 'blocked', reason: 'Its expected machine type is not a provider profile.', profiles: true };
  if (!capacity.planned && !capacity.hardware) return { kind: 'blocked', reason: "Fleet has not read this server's hardware, so no profile can be matched to it." };
  if (!fitting.length) return { kind: 'blocked', reason: 'The server fits no profile, so no Machine could use it.', profiles: true };
  if (covering.length) return { kind: 'add-profiles', offering: covering[0], profiles: fitting };
  const name = reservedOfferingName(capacity.pool, capacity.namespace, (candidate) => offerings.some((o) => o.name === candidate));
  return { kind: 'create', name, profiles: fitting, raw: toReservedOffering(name, capacity.namespace, capacity.pool, fitting) };
}

/** The name of the offering a step leaves the server sold through, when there is one. */
export function stepOffering(step: ReservedOfferingStep): string | undefined {
  if (step.kind === 'ready' || step.kind === 'add-profiles') return step.offering.name;
  return step.kind === 'create' ? step.name : undefined;
}

/**
 * What a server reserved for a project lacks for the project to use it, or
 * undefined when nothing does or it cannot be told: an Active assignment of
 * an ordinary offering that sells it to the project, or a reserved-only
 * offering with a profile it fits, is enough.
 */
export function reservationFix(
  capacity: Pick<MachineCapacity, 'namespace' | 'pool' | 'labels' | 'hardware' | 'planned' | 'expectedProfile' | 'reservedFor' | 'reservedForRef'>,
  project: string,
  offerings: MachineOffering[] | undefined,
  assignments: OfferingAssignment[] | undefined,
  profiles: Pick<MachineProfile, 'name' | 'spec'>[] | undefined
): Exclude<ReservedOfferingStep, { kind: 'ready' } | { kind: 'unknown' }> | undefined {
  if (!isReservedFor(capacity, project) || !offerings || !assignments) return undefined;
  const assigned = offerings.some(
    (o) => !o.reservedOnly && inOfferingPool(capacity, o) && assignments.some((a) => a.offering === o.name && a.state === 'Active' && !a.grantsNothing && (a.audience.kind === 'all' || a.audience.project === project))
  );
  if (assigned) return undefined;
  const step = reservedOfferingStep(capacity, offerings, profiles);
  return step.kind === 'ready' || step.kind === 'unknown' ? undefined : step;
}

/** What making sure of the offering did. */
export interface EnsuredOffering {
  name: string;
  created?: boolean;
  /** Profiles added to an existing offering. */
  added?: string[];
}

/**
 * Writes the step: creates the offering, or adds the profiles. An offering
 * of the same name that already exists counts as created when it is a
 * reserved-only offering that selects the server, as it is after a retry;
 * any other refuses the step.
 */
export async function ensureReservedOffering(step: ReservedOfferingStep, capacity: Pick<MachineCapacity, 'namespace' | 'pool' | 'labels'>): Promise<EnsuredOffering | undefined> {
  if (step.kind === 'ready') return { name: step.offering.name };
  if (step.kind === 'add-profiles') {
    await patchMachineOffering({ name: step.offering.name, patch: addProfilesPatch(step.offering, step.profiles) });
    return { name: step.offering.name, added: step.profiles.filter((name) => !step.offering.allowedProfiles.includes(name)) };
  }
  if (step.kind !== 'create') return undefined;
  try {
    await createMachineOffering(step.raw);
    return { name: step.name, created: true };
  } catch (error) {
    if (!(error instanceof ApiError && error.status === 409)) throw error;
    const existing = toMachineOffering(await fetchMachineOffering(step.name));
    if (existing.reservedOnly && inOfferingPool(capacity, existing)) return { name: step.name, created: true };
    throw new ApiError(409, `An offering named ${step.name} already exists and does not sell this server to reserved projects only.`);
  }
}

/** What a step will write, in a few words: "Adds offering edge-metal-reserved." */
export function stepWrites(step: ReservedOfferingStep): string | undefined {
  if (step.kind === 'create') return `Adds offering ${step.name} with ${step.profiles.join(', ')}.`;
  if (step.kind === 'add-profiles') return `Adds ${step.profiles.filter((name) => !step.offering.allowedProfiles.includes(name)).join(', ')} to ${step.offering.name}.`;
  return undefined;
}
