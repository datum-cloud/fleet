// The Machine a reservation creates. Reserving a server for a project should
// leave the project with the server, not with a class it still has to use,
// so after a reservation the UI creates one Machine in the customer project,
// as the signed-in staff member: the reserved-only offering's class, a
// profile the server fits, and the server's own Location. The allocator
// gives a Machine of a reserved-only class only servers reserved for its
// project, and a new Machine only servers in its Location, so that Machine
// binds to the reserved server. A failure keeps the reservation; the same
// step runs again from "Deliver a machine".
//
// Location: the server's spec.locationRef names it; the Machine names the
// project's Location of the same name. Nobody chooses it. A server without
// one gets no Machine, and neither does a project without that Location
// usable (being deleted, or Ready False): such a Machine could never bind.

import type { Machine as RawMachine } from '../../../shared/fleet-api';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, fetchMachineCapacities, fetchMachineOffering } from './api';
import { isReservedFor, projectRef, sameConsumer } from './capacity-state';
import { readFailure, writeFailure } from './failure';
import { capacityLabel } from './display-names';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { ALLOCATIONS_KEY, CONSUMER_MACHINES_KEY, PROJECT_MACHINES_KEY, RESERVED_MACHINES_KEY, createProjectMachine, fetchProjectLocations, fetchProjectMachines, type ProjectLocation } from './machines';
import { isReclaimed } from './machine-state';
import { inOfferingPool } from './offerings';
import { allocationRecords, bindingPhase, capacityDevices, withBinding, type AllocationRecord } from './reservation';
import { capacityProfiles, nameSafe, reservedOfferingStep, shortHash, type ReservedOfferingStep } from './reserved-offering';
import { toMachineOffering, type MachineCapacity, type MachineOffering, type MachineProfile } from '../types';
import { useMutation, useQueryClient, type UseMutationResult } from '@tanstack/react-query';
import { useEffect, useRef } from 'react';

const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

/** Machines the UI creates go here, where customers create theirs. */
export const MACHINE_NAMESPACE = 'default';
/** A Machine's name is a DNS label: at most this many characters. */
const NAME_LIMIT = 63;

/** What one Deliver a machine step needs. */
export interface MachineTarget {
  project: string;
  capacity: Pick<MachineCapacity, 'name' | 'namespace' | 'pool' | 'labels'>;
  /** The server's display name, for what the page says. The Machine's name comes from the server's records (serverName). */
  label: string;
  /** The reserved-only offering, whose name is the customer's class. */
  offering: string;
  profile: string;
  /** The server's Location when the step was offered; the step names the one the server has when it runs. */
  location: string;
}

/** How many tagged names a new Machine tries after the plain one: deterministic, and bounded. */
export const NAME_CANDIDATES = 5;

/** A Machine name from the server's display name: lowercase, digits and hyphens, at most 63 characters. */
export function machineName(label: string): string {
  return nameSafe(label).slice(0, NAME_LIMIT).replace(/-+$/, '') || 'machine';
}

/**
 * The name with a short tag from the server's resource name, for when another
 * Machine has the plain name; the nth candidate after the first adds a small
 * counter, as each reclaimed Machine keeps the name it had.
 */
export function suffixedName(base: string, capacity: Pick<MachineCapacity, 'name' | 'namespace'>, n = 1): string {
  const hash = shortHash(`${capacity.namespace ?? ''}/${capacity.name}`).slice(0, 5);
  const tag = n > 1 ? `${hash}-${n}` : hash;
  return `${base.slice(0, NAME_LIMIT - tag.length - 1).replace(/-+$/, '')}-${tag}`;
}

/** The profile a Machine on the server names once the offering step is written: the first the offering allows that the server fits. */
export function stepProfile(step: ReservedOfferingStep, profiles: Pick<MachineProfile, 'name' | 'spec'>[] | undefined, capacity: Pick<MachineCapacity, 'hardware' | 'planned' | 'expectedProfile'> | undefined): string | undefined {
  const allowed =
    step.kind === 'ready' ? step.offering.allowedProfiles
      : step.kind === 'add-profiles' ? [...step.offering.allowedProfiles, ...step.profiles]
        : step.kind === 'create' ? step.profiles
          : [];
  return capacityProfiles(capacity ?? {}, profiles ?? []).find((name) => allowed.includes(name));
}

/** A Machine already there for a reservation. */
export interface ExistingMachine {
  name: string;
  namespace: string;
  /** Bound to this server, rather than waiting in the project for one. */
  bound: boolean;
}

/** Whether the Machine bound to the server belongs to another consumer than the project, as after a move. */
export function heldElsewhere(capacity: Pick<MachineCapacity, 'machine' | 'machineConsumer'>, project: string): boolean {
  return !!capacity.machine && !!capacity.machineConsumer && !sameConsumer(capacity.machineConsumer, projectRef(project));
}

/**
 * The Machine a reserved server already has: the one of the project an
 * allocation binds to it, or one in the project that waits on the
 * reserved-only class. Waiting Machines of the class take the project's free
 * reserved servers it selects in turn, so this server has one only while
 * they are at least as many as those servers. A Machine the provider took
 * a server back from never binds again, so it waits for nothing.
 * `capacities` are joined to their allocations.
 */
export function existingMachine({
  capacity,
  project,
  offering,
  machines,
  capacities,
  allocations,
}: {
  capacity: Pick<MachineCapacity, 'name' | 'namespace' | 'machine' | 'machineNamespace' | 'machineConsumer'>;
  project: string;
  offering: Pick<MachineOffering, 'name' | 'capacityNamespace' | 'capacityPool' | 'selector'>;
  machines: RawMachine[];
  capacities: MachineCapacity[];
  allocations: AllocationRecord[];
}): ExistingMachine | undefined {
  if (capacity.machine && !heldElsewhere(capacity, project)) return { name: capacity.machine, namespace: capacity.machineNamespace ?? MACHINE_NAMESPACE, bound: true };
  const allocated = new Set(
    allocations
      .filter((record) => bindingPhase(record) !== 'Released' && sameConsumer(record.spec.consumerRef, projectRef(project)))
      .map((record) => `${record.spec.machineRef.namespace}/${record.spec.machineRef.name}`)
  );
  const waiting = machines
    .filter((m) => !m.metadata.deletionTimestamp && !isReclaimed(m) && m.spec.machineClassRef.name === offering.name && !allocated.has(`${m.metadata.namespace ?? MACHINE_NAMESPACE}/${m.metadata.name}`))
    .sort((a, b) => (a.metadata.creationTimestamp ?? '').localeCompare(b.metadata.creationTimestamp ?? '') || a.metadata.name.localeCompare(b.metadata.name));
  if (!waiting.length) return undefined;
  const free = capacities.filter((c) => isReservedFor(c, project) && !c.machine && !c.bindingUnknown && !c.deleting && inOfferingPool(c, offering));
  if (waiting.length < free.length) return undefined;
  return { name: waiting[0].metadata.name, namespace: waiting[0].metadata.namespace ?? MACHINE_NAMESPACE, bound: false };
}

/**
 * What Deliver a machine targets on a reserved server, or undefined when it
 * does not apply: not reserved for a project, already bound, its binding
 * unknown, no Location (Set Location comes first), or no reserved-only
 * offering with a profile it fits sells it (Open to project comes first).
 */
export function machineTarget(
  capacity: MachineCapacity & { label: string },
  offerings: MachineOffering[] | undefined,
  profiles: Pick<MachineProfile, 'name' | 'spec'>[] | undefined
): MachineTarget | undefined {
  if (!capacity.reservedFor || !capacity.location || capacity.machine || capacity.bindingUnknown || capacity.deleting) return undefined;
  const step = reservedOfferingStep(capacity, offerings, profiles);
  if (step.kind !== 'ready') return undefined;
  const profile = stepProfile(step, profiles, capacity);
  if (!profile) return undefined;
  return { project: capacity.reservedFor, capacity, label: capacity.label, offering: step.offering.name, profile, location: capacity.location };
}

/** The Locations a Machine may name: not being deleted, and not reporting Ready False. Sorted by name. */
export function usableLocations(locations: ProjectLocation[]): ProjectLocation[] {
  return locations
    .filter((l) => !l.metadata.deletionTimestamp && l.status?.conditions?.find((c) => c.type === 'Ready')?.status !== 'False')
    .sort((a, b) => a.metadata.name.localeCompare(b.metadata.name));
}

/** A step that stopped before the Machine was created, with its reason in a few words. */
export class MachineStepError extends Error {
  reason: string;
  cause: unknown;

  constructor(reason: string, cause?: unknown) {
    super(reason);
    this.name = 'MachineStepError';
    this.reason = reason;
    this.cause = cause;
  }
}

/** Why the step failed, in the words the page shows. */
export function machineFailure(error: unknown): string {
  return error instanceof MachineStepError ? error.reason : writeFailure(error).reason;
}

/** How long the step waits for the class to reach the project and for the server to be free, together, and how often it looks. */
export const PUBLICATION_WAIT = { timeoutMs: 30_000, intervalMs: 2_000 };

/** Raised when the step was stopped, as when its page went away: nothing was written after it. */
export class MachineStepAborted extends MachineStepError {
  constructor() {
    super('stopped');
    this.name = 'MachineStepAborted';
  }
}

function stopIfAborted(signal?: AbortSignal) {
  if (signal?.aborted) throw new MachineStepAborted();
}

/** Resolves after `ms`, or rejects at once when `signal` aborts. */
function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(new MachineStepAborted());
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', stop);
      resolve();
    }, ms);
    function stop() {
      clearTimeout(timer);
      reject(new MachineStepAborted());
    }
    signal?.addEventListener('abort', stop, { once: true });
  });
}

/**
 * Waits until the offering's status says its class is published in the
 * project, reading the offering at most timeout / interval + 1 times, and
 * stops as soon as `signal` aborts.
 */
export async function waitForPublication(offering: string, project: string, wait = PUBLICATION_WAIT, signal?: AbortSignal): Promise<void> {
  // Fixture offerings carry no status; the preview takes publication as done.
  if (USE_FIXTURES) return;
  const deadline = Date.now() + wait.timeoutMs;
  for (;;) {
    stopIfAborted(signal);
    const raw = await read('The offering', () => fetchMachineOffering(offering));
    if (raw.status?.reservations?.some((grant) => grant.project === project && grant.published === 'True')) return;
    if (Date.now() + wait.intervalMs > deadline) throw new MachineStepError(`class ${offering} was not published to the project in time`);
    await sleep(wait.intervalMs, signal);
  }
}

async function read<T>(what: string, fetcher: () => Promise<T>): Promise<T> {
  try {
    return await fetcher();
  } catch (error) {
    throw new MachineStepError(`${what} could not be read: ${readFailure(error).reason}`, error);
  }
}

/**
 * Why a Machine in the server's Location could never bind in the project,
 * in a clause, or undefined when the project's Location of that name is
 * usable. `project` is how the clause names the project.
 */
export function locationProblem(location: string | undefined, locations: ProjectLocation[], project = 'the project'): string | undefined {
  if (!location) return 'the server has no Location';
  if (usableLocations(locations).some((l) => l.metadata.name === location)) return undefined;
  return locations.some((l) => l.metadata.name === location && !l.metadata.deletionTimestamp) ? `Location ${location} of ${project} is not ready` : `${project} has no Location ${location}`;
}

/** The server's Location as just read, once the project's Locations show it usable there. */
async function projectLocation(project: string, server: Pick<MachineCapacity, 'location'>): Promise<string> {
  const problem = locationProblem(server.location, server.location ? await read("The project's Locations", () => fetchProjectLocations(project)) : []);
  if (problem || !server.location) throw new MachineStepError(problem ?? 'the server has no Location');
  return server.location;
}

/** What the step did: created the Machine, or found one already there. */
export interface MachineOutcome {
  name: string;
  created: boolean;
}

/**
 * The name the server's Machine takes, from the server's records alone, so
 * that two flows for the same server always choose the same one and the
 * API's 409 keeps the second from creating another: the Device's display
 * name (read for a server in the inventory), else the capacity's name, as
 * capacityLabel reads them.
 */
async function serverName(server: MachineCapacity): Promise<string> {
  if (server.namespace !== INVENTORY_NAMESPACE || !server.device) return machineName(capacityLabel(server));
  const devices = await read('Devices', capacityDevices);
  return machineName(capacityLabel(server, devices.find((d) => d.metadata.name === server.device)));
}

/** The project's Machines, allocations and servers as they are now, and this server among them. */
async function readState(target: MachineTarget) {
  const { project } = target;
  const [machines, allocations, capacities] = await Promise.all([
    read("The project's Machines", () => fetchProjectMachines(project)),
    read('Allocations', allocationRecords),
    read('Servers', fetchMachineCapacities),
  ]);
  const bound = capacities.map((c) => withBinding(c, allocations));
  const server = bound.find((c) => c.name === target.capacity.name && c.namespace === target.capacity.namespace);
  if (!server || !isReservedFor(server, project)) throw new MachineStepError('the server is no longer reserved for the project');
  if (server.bindingUnknown) throw new MachineStepError('allocations name the server more than once');
  return { machines, allocations, capacities: bound, server };
}

/**
 * Creates the reservation's Machine, unless one is already there: bound to
 * the server, or waiting in the project for it (existingMachine). The state
 * is read first; then the server's Location in the project and the wait for the class; then the
 * state is read again, until a Machine of another project no longer holds
 * the server, within the same bounded wait, and checked once more right
 * before the create. A
 * Machine with the chosen name is never taken for this server's: the name
 * moves to its suffixed form. A 409 reads the state again, so a Machine a
 * concurrent flow just created for this server counts as already there.
 * `signal` stops the step before any write.
 */
export async function createReservedMachine(target: MachineTarget, signal?: AbortSignal): Promise<MachineOutcome> {
  const { project, offering } = target;
  // One bounded wait for both: the class reaching the project, then the server leaving the Machine it was moved from.
  const deadline = Date.now() + PUBLICATION_WAIT.timeoutMs;
  const [first, raw] = await Promise.all([readState(target), read('The offering', () => fetchMachineOffering(offering))]);
  const shape = toMachineOffering(raw);
  const already = (state: Awaited<ReturnType<typeof readState>>) =>
    existingMachine({ capacity: state.server, project, offering: shape, machines: state.machines, capacities: state.capacities, allocations: state.allocations });
  const found = already(first);
  if (found) return { name: found.name, created: false };
  const base = await serverName(first.server);
  const locationRef = await projectLocation(project, first.server);
  await waitForPublication(offering, project, PUBLICATION_WAIT, signal);
  stopIfAborted(signal);
  let state = await readState(target);
  // After a move that takes the server back, its old Machine holds it until Fleet has released it.
  while (heldElsewhere(state.server, project)) {
    if (Date.now() + PUBLICATION_WAIT.intervalMs > deadline) throw new MachineStepError(`the server was not free in time: Machine ${state.server.machine} still holds it`);
    await sleep(PUBLICATION_WAIT.intervalMs, signal);
    state = await readState(target);
  }
  const names = [base, ...Array.from({ length: NAME_CANDIDATES }, (_, i) => suffixedName(base, target.capacity, i + 1))];
  for (const name of names) {
    stopIfAborted(signal);
    const waiting = already(state);
    if (waiting) return { name: waiting.name, created: false };
    if (state.machines.some((m) => m.metadata.name === name && (m.metadata.namespace ?? MACHINE_NAMESPACE) === MACHINE_NAMESPACE)) continue;
    try {
      await createProjectMachine(project, {
        metadata: { name, namespace: MACHINE_NAMESPACE },
        spec: { machineClassRef: { name: offering }, machineProfileRef: { name: target.profile }, locationRef: { name: locationRef } },
      });
      return { name, created: true };
    } catch (error) {
      if (!(error instanceof ApiError && error.status === 409)) throw new MachineStepError(writeFailure(error).reason, error);
      state = await readState(target);
    }
  }
  const waiting = already(state);
  if (waiting) return { name: waiting.name, created: false };
  throw new MachineStepError(`Machines named ${names[0]} through ${names[names.length - 1]} already exist`);
}

/** Runs the step; the Machines, allocations and offerings refresh after it, also after a failure. */
export function useCreateReservedMachine(): UseMutationResult<MachineOutcome, unknown, { target: MachineTarget }> {
  const queryClient = useQueryClient();
  // One controller per mounted component: leaving the page stops a step that is still waiting.
  const controller = useRef<AbortController | null>(null);
  useEffect(() => {
    controller.current = new AbortController();
    return () => controller.current?.abort();
  }, []);
  return useMutation({
    mutationFn: ({ target }) => createReservedMachine(target, controller.current?.signal),
    onSettled: () =>
      Promise.all([
        queryClient.invalidateQueries({ queryKey: PROJECT_MACHINES_KEY }),
        queryClient.invalidateQueries({ queryKey: RESERVED_MACHINES_KEY }),
        queryClient.invalidateQueries({ queryKey: CONSUMER_MACHINES_KEY }),
        queryClient.invalidateQueries({ queryKey: ALLOCATIONS_KEY }),
        queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT] }),
      ]),
  });
}

/** What the page says once the step is done, after "Reserved <server> for <project>" or alone. */
export function machineResult(outcome: MachineOutcome, server: string, project: string, reserved: boolean): string {
  if (reserved) return outcome.created ? `Reserved ${server} for ${project} and created Machine ${outcome.name}.` : `Reserved ${server} for ${project}; Machine ${outcome.name} was already there.`;
  return outcome.created ? `Created Machine ${outcome.name} for ${server} in ${project}.` : `Machine ${outcome.name} was already there for ${server} in ${project}.`;
}

/** What the page says when the reservation was written but the step failed. */
export function machineFailedAfterReserve(server: string, project: string, error: unknown): string {
  return `Reserved ${server} for ${project}, but no Machine was created: ${machineFailure(error)}.`;
}
