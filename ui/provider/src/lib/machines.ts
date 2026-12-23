// Machines live in each consumer project's own control plane. Staff read
// them through the same staff-portal proxy as every other read here
// (proxyFetch, /api/internal/.../projects/<project>/control-plane), one list
// per consumer project, with the staff member's own token: each read needs
// metal.datumapis.com/machines.list in that project. A project whose read
// fails is kept as unreadable with its status, and never fails the others.

import type { Condition } from '../../../shared/conditions';
import type { Device, Machine as RawMachine, ObjectMeta } from '../../../shared/fleet-api';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, listAllPages, proxyFetch, useMachineCapacities, useMachineOfferings, useMachineProfiles, useOfferingAssignments } from './api';
import { serverRowLabel } from './display-names';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { machineState, type MachineState } from './machine-state';
import { allocationRecords, customerProjects, useCapacityDevices, useProjectLabels, withBinding, type AllocationRecord } from './reservation';
import { readFailure } from './failure';
import { plannedState } from './capacity-state';
import { indexServerStatuses, missingFrom, plannedRowState, releaseStopped, serverState, summaryForCapacity, useServerStatuses, useSummaryClock, withContestedSlot, type ServerStateView } from './server-status';
import type { MachineCapacity, MachineOffering, MachineProfile, OfferingAssignment } from '../types';
import { skipToken, useQuery, type UseQueryResult } from '@tanstack/react-query';
import { useMemo } from 'react';

const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';
const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
// One read per consumer project, so this refreshes less often than the
// provider's own lists.
const MACHINES_REFETCH_MS = 30_000;
const ALLOCATIONS_REFETCH_MS = 10_000;

export const CONSUMER_MACHINES_KEY = [PLUGIN_ID, 'consumer-machines'] as const;
export const PROJECT_MACHINES_KEY = [PLUGIN_ID, 'project-machines'] as const;
export const RESERVED_MACHINES_KEY = [PLUGIN_ID, 'reserved-project-machines'] as const;
export const ALLOCATIONS_KEY = [PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT] as const;

export interface ProjectMachines {
  project: string;
  machines?: RawMachine[];
  /** Set when the project's Machines could not be read: the status only, never the server's text. */
  error?: { status: number };
}

/** Every Machine in one consumer project, in every namespace, page by page. */
export async function fetchProjectMachines(project: string): Promise<RawMachine[]> {
  if (USE_FIXTURES) return (await import('./machine-fixtures')).fixtureProjectMachines(project);
  return listAllPages<RawMachine>(project, `${METAL_API}/machines`);
}

/**
 * Creates a Machine in a consumer project's control plane, as the signed-in
 * staff member: it needs metal.datumapis.com/machines.create there.
 */
export async function createProjectMachine(project: string, machine: Pick<RawMachine, 'metadata' | 'spec'>): Promise<RawMachine> {
  if (USE_FIXTURES) return (await import('./machine-fixtures')).fixtureCreateMachine(project, machine);
  const namespace = encodeURIComponent(machine.metadata.namespace ?? 'default');
  return proxyFetch<RawMachine>(project, `${METAL_API}/namespaces/${namespace}/machines`, {
    method: 'POST',
    body: { apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'Machine', ...machine },
  });
}

/** A project's Location, as a Machine's locationRef names it. Cluster-scoped in the project's control plane. */
export interface ProjectLocation {
  metadata: ObjectMeta;
  status?: { conditions?: Condition[] };
}

const LOCATIONS_API = '/apis/locations.miloapis.com/v1alpha1';

/** Every Location in a consumer project's control plane. */
export async function fetchProjectLocations(project: string): Promise<ProjectLocation[]> {
  if (USE_FIXTURES) return (await import('./machine-fixtures')).fixtureProjectLocations(project);
  return listAllPages<ProjectLocation>(project, `${LOCATIONS_API}/locations`);
}

/** One project's Locations, read once per dialog; nothing when `project` is undefined. */
export function useProjectLocations(project: string | undefined): UseQueryResult<ProjectLocation[], ApiError> {
  return useQuery({ queryKey: [PLUGIN_ID, 'project-locations', project ?? ''], queryFn: project ? () => fetchProjectLocations(project) : skipToken, staleTime: 0, retry: false });
}

export async function consumerProjects(): Promise<string[]> {
  return customerProjects();
}

/**
 * The Machines of every consumer project. Only a failure to list the
 * consumer projects, or an expired session, fails the whole read.
 */
export async function fetchConsumerMachines(): Promise<ProjectMachines[]> {
  const projects = await consumerProjects();
  return mapLimited(projects, CONSUMER_READS, readProject);
}

/**
 * One project's Machines, for its own Bare Metal page: none when it is not a
 * consumer project, so a customer project page never fans out a read per
 * consumer project.
 */
export async function fetchConsumerProjectMachines(project: string): Promise<ProjectMachines[]> {
  const projects = await consumerProjects();
  return projects.includes(project) ? [await readProject(project)] : [];
}

/** A project's Machines, or its read's status; only an expired session fails the caller. */
async function readProject(project: string): Promise<ProjectMachines> {
  try {
    return { project, machines: await fetchProjectMachines(project) };
  } catch (error) {
    if (error instanceof ApiError && error.status === 401) throw error;
    return { project, error: { status: error instanceof ApiError ? error.status : 0 } };
  }
}

/** At most this many consumer projects are read at once. */
export const CONSUMER_READS = 6;

/**
 * Maps in order with at most `limit` calls in flight. The first rejection
 * rejects the whole and stops the workers: no item after it is started.
 */
export async function mapLimited<T, R>(items: T[], limit: number, map: (item: T) => Promise<R>): Promise<R[]> {
  const results = new Array<R>(items.length);
  let next = 0;
  let failed = false;
  const worker = async () => {
    while (!failed && next < items.length) {
      const index = next++;
      try {
        results[index] = await map(items[index]);
      } catch (error) {
        failed = true;
        throw error;
      }
    }
  };
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, worker));
  return results;
}

/**
 * When the bound Device's BMC read saw the power state the Machine shows: the
 * projector's discovery source (internal/manager/power.go). Undefined when the
 * read saw another state or none, as when a power operation proved it later.
 */
export function powerObservedAt(device: Device | undefined, state: string | undefined): string | undefined {
  const inventory = device?.status?.discovery?.inventory;
  const uuid = device?.spec.identity.systemUUID?.toLowerCase();
  if (!inventory || !state || !uuid) return undefined;
  const system = inventory.systems?.find((item) => item.uuid?.toLowerCase() === uuid);
  return system?.powerState === state ? inventory.observedAt : undefined;
}

/**
 * Every consumer project's Machines. Only the Machines tab reads them
 * (`read`); elsewhere this answers from the cache alone, so other pages never
 * fan out one read per consumer project. The last read is kept for the
 * session (CONSUMER_MACHINES_GC), so returning to the Machines tab shows it at once.
 */
export function useConsumerMachines(read = true): UseQueryResult<ProjectMachines[], ApiError> {
  return useQuery({ queryKey: CONSUMER_MACHINES_KEY, queryFn: read ? fetchConsumerMachines : skipToken, refetchInterval: read ? MACHINES_REFETCH_MS : false, retry: false, gcTime: CONSUMER_MACHINES_GC });
}

/** One project's Machines, for its own Bare Metal page; nothing when `project` is undefined. */
export function useConsumerProjectMachines(project: string | undefined): UseQueryResult<ProjectMachines[], ApiError> {
  return useQuery({
    queryKey: [...PROJECT_MACHINES_KEY, project ?? ''],
    queryFn: project === undefined ? skipToken : () => fetchConsumerProjectMachines(project),
    refetchInterval: project === undefined ? false : MACHINES_REFETCH_MS,
    retry: false,
  });
}

/**
 * The Machines of the projects that hold a reserved server with none bound,
 * for the Servers page's Deliver a machine: one consumer list and at most
 * CONSUMER_READS project reads at once, every 30 seconds. A project that
 * is not an active consumer, or whose read fails, carries an error, so its
 * servers keep the action and its dialog says why it cannot run.
 */
export function useProjectsMachines(projects: string[]): Map<string, ProjectMachines> {
  const unique = [...new Set(projects)].sort();
  const read = useQuery({
    queryKey: [...RESERVED_MACHINES_KEY, ...unique],
    queryFn: unique.length ? () => fetchReservedProjectsMachines(unique) : skipToken,
    refetchInterval: unique.length ? MACHINES_REFETCH_MS : false,
    retry: false,
  });
  return useMemo(() => new Map((read.data ?? []).map((p) => [p.project, p])), [read.data]);
}

/** Each project's Machines, or a read error; a project that is not an active consumer reads as status 0. */
export async function fetchReservedProjectsMachines(projects: string[]): Promise<ProjectMachines[]> {
  const consumers = new Set(await consumerProjects());
  return mapLimited(projects, CONSUMER_READS, (project) => (consumers.has(project) ? readProject(project) : Promise.resolve({ project, error: { status: 0 } })));
}

/** The consumer Machines stay cached while the page is open, never collected between tabs. */
export const CONSUMER_MACHINES_GC = Infinity;

/** The provider's MachineAllocations, shared with the Servers page's query. */
export function useMachineAllocations(enabled = true): UseQueryResult<AllocationRecord[], ApiError> {
  return useQuery({ queryKey: ALLOCATIONS_KEY, queryFn: allocationRecords, enabled, refetchInterval: ALLOCATIONS_REFETCH_MS, retry: false });
}

export interface ServerRef {
  label: string;
  capacity?: MachineCapacity;
  /** The Device record's name when it lives in the inventory namespace and can be linked. */
  device?: string;
}

export interface MachineRow {
  /** project/namespace/name, or project alone for an unreadable project. */
  key: string;
  project: string;
  projectLabel: string;
  namespace?: string;
  name?: string;
  machine?: RawMachine;
  state?: MachineState;
  server?: ServerRef;
  offering?: string;
  offeringLabel?: string;
  profile?: string;
  createdAt?: string;
  /** The project's Machines could not be read. */
  unreadable?: { status: number };
  /** When the BMC read saw the Machine's power state, if it is the source. */
  powerObservedAt?: string;
}

export interface MachinesView {
  isLoading: boolean;
  /** The consumer projects themselves could not be listed, and there is nothing older to show. */
  error: ApiError | null;
  /** The last refresh failed; the rows are the last good read, from this time. */
  stale?: { error: ApiError; since: number };
  refetch: () => void;
  rows: MachineRow[];
  projects: ProjectMachines[];
  projectLabel: (name: string) => string;
  offerings?: MachineOffering[];
  assignments?: OfferingAssignment[];
  /** The provider's MachineProfiles, which a reserved server must fit. */
  profiles?: MachineProfile[];
  /** Joined to their allocations (withBinding); undefined until both are read. */
  capacities?: MachineCapacity[];
  allocations?: AllocationRecord[];
  /** The allocations could not be read. */
  allocationsError?: ApiError | null;
  refetchAllocations: () => void;
  /** A server by its capacity, or by the allocation naming it when the capacity is not listed. */
  serverFor: (capacity: MachineCapacity | undefined, allocation?: AllocationRecord) => ServerRef;
  /** Fleet's summary of a server, by its capacity: its stage, health, reason and next step. */
  serverState: (capacity: Pick<MachineCapacity, 'namespace' | 'name'> & Partial<Pick<MachineCapacity, 'planned' | 'deleting' | 'delivered'>>) => ServerStateView;
}

/**
 * Everything the Machines tab, a Machine and a project view read, joined into
 * rows. With `project`, only that project's Machines are read (the
 * project-scoped pages); `projects` is then empty when it is not a consumer.
 */
export function useMachinesView(project?: string): MachinesView {
  const every = useConsumerMachines(project === undefined);
  const one = useConsumerProjectMachines(project);
  const machines = project === undefined ? every : one;
  const allocations = useMachineAllocations();
  const capacities = useMachineCapacities();
  const offerings = useMachineOfferings();
  const assignments = useOfferingAssignments();
  const profiles = useMachineProfiles();
  const { devices } = useCapacityDevices(!!capacities.data?.some((c) => c.device && c.namespace === INVENTORY_NAMESPACE));
  const projects = machines.data;
  const projectLabel = useProjectLabels(projects?.map((p) => p.project) ?? []);
  // Joined to their allocations as the Capacity and Offerings tabs join them,
  // so a server being allocated is not free here either. Not before the
  // allocations answer: until then nothing is counted.
  const bound = useMemo(
    () => (allocations.isPending ? undefined : capacities.data?.map((capacity) => withBinding(capacity, allocations.data))),
    [capacities.data, allocations.data, allocations.isPending]
  );
  const bindingError = allocations.error ? readFailure(allocations.error).reason : undefined;
  const summaries = useServerStatuses(!!capacities.data?.length);
  const summaryIndex = useMemo(() => indexServerStatuses(summaries.data), [summaries.data]);
  const missing = missingFrom(summaries);
  const now = useSummaryClock();
  const serverStateOf = useMemo(
    // A planned capacity has no Device and no summary: its Delivered condition is its state.
    () => (capacity: Pick<MachineCapacity, 'namespace' | 'name'> & Partial<Pick<MachineCapacity, 'planned' | 'deleting' | 'delivered'>>) => capacity.planned ? plannedRowState(plannedState(capacity)) : withContestedSlot(serverState(summaryForCapacity(summaryIndex, capacity), { missing, projectLabel, now }), capacity.delivered),
    [summaryIndex, missing, projectLabel, now]
  );

  const serverFor = useMemo(
    () =>
      (capacity: MachineCapacity | undefined, allocation?: AllocationRecord): ServerRef => {
        const linkable = (capacity?.namespace ?? allocation?.spec.machineCapacityRef.namespace) === INVENTORY_NAMESPACE;
        const device = capacity?.device ?? allocation?.spec.deviceRef.name;
        const label = capacity
          ? serverRowLabel(capacity, linkable && capacity.device ? devices.get(capacity.device) : undefined).label
          : (allocation?.spec.machineCapacityRef.name ?? '');
        return { label, capacity, device: linkable ? device : undefined };
      },
    [devices]
  );

  const rows = useMemo(() => {
    if (!projects) return [];
    return projects.flatMap((p): MachineRow[] => {
      const label = projectLabel(p.project);
      if (p.error) return [{ key: p.project, project: p.project, projectLabel: label, unreadable: p.error }];
      return (p.machines ?? []).map((machine) => {
        const state = machineState({
          machine,
          project: p.project,
          assignments: assignments.data,
          offerings: offerings.data,
          profiles: profiles.data,
          capacities: bound,
          allocations: allocations.data,
          bindingError,
          loading: offerings.isPending || assignments.isPending || profiles.isPending || capacities.isPending || allocations.isPending,
          serverLabel: (capacity, allocation) => serverFor(capacity, allocation).label,
          releaseStopped: (capacity) => releaseStopped(serverStateOf(capacity)),
        });
        const namespace = machine.metadata.namespace ?? 'default';
        const offering = machine.spec.machineClassRef.name;
        return {
          key: `${p.project}/${namespace}/${machine.metadata.name}`,
          project: p.project,
          projectLabel: label,
          namespace,
          name: machine.metadata.name,
          machine,
          state,
          server: state.allocation && serverFor(state.capacity, state.allocation),
          offering,
          offeringLabel: state.offering?.label ?? offering,
          profile: machine.spec.machineProfileRef.name,
          createdAt: machine.metadata.creationTimestamp,
          powerObservedAt: powerObservedAt(state.capacity?.device && state.capacity.namespace === INVENTORY_NAMESPACE ? devices.get(state.capacity.device) : undefined, machine.status?.power?.state),
        };
      });
    });
  }, [projects, projectLabel, assignments.data, offerings.data, profiles.data, bound, bindingError, allocations.data, offerings.isPending, assignments.isPending, profiles.isPending, capacities.isPending, allocations.isPending, devices, serverFor]);

  return {
    isLoading: machines.isLoading,
    // TanStack keeps the last good data when a refetch fails: show it, marked stale.
    error: projects ? null : machines.error,
    stale: projects && machines.error ? { error: machines.error, since: machines.dataUpdatedAt } : undefined,
    refetch: () => void machines.refetch(),
    rows,
    projects: projects ?? [],
    projectLabel,
    offerings: offerings.data,
    assignments: assignments.data,
    profiles: profiles.data,
    capacities: bound,
    allocations: allocations.data,
    allocationsError: allocations.error,
    refetchAllocations: () => void allocations.refetch(),
    serverFor,
    serverState: serverStateOf,
  };
}

/** "45s", "12m", "5h", "3d": a row's age. */
export function shortAge(iso: string | undefined, now = Date.now()): string {
  if (!iso) return '—';
  const seconds = Math.max(0, (now - Date.parse(iso)) / 1000);
  if (!Number.isFinite(seconds)) return '—';
  if (seconds < 60) return `${Math.round(seconds)}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h`;
  return `${Math.floor(seconds / 86400)}d`;
}
