// Machines live in each consumer project's own control plane. Staff read
// them through the same staff-portal proxy as every other read here
// (proxyFetch, /api/internal/.../projects/<project>/control-plane), one list
// per consumer project, with the staff member's own token: each read needs
// metal.datumapis.com/machines.list in that project. A project whose read
// fails is kept as unreadable with its status, and never fails the others.

import type { List, Machine as RawMachine } from '../../../shared/fleet-api';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, proxyFetch, useMachineCapacities, useMachineOfferings, useOfferingAssignments } from './api';
import { capacityLabel } from './display-names';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { machineState, type MachineState } from './machine-state';
import { allocationRecords, customerProjects, useCapacityDevices, useProjectLabels, type AllocationRecord } from './reservation';
import type { MachineCapacity, MachineOffering, OfferingAssignment } from '../types';
import { useQuery, type UseQueryResult } from '@tanstack/react-query';
import { useMemo } from 'react';

const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';
const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
// One read per consumer project, so this refreshes less often than the
// provider's own lists.
const MACHINES_REFETCH_MS = 30_000;
const ALLOCATIONS_REFETCH_MS = 10_000;

export const CONSUMER_MACHINES_KEY = [PLUGIN_ID, 'consumer-machines'] as const;
export const ALLOCATIONS_KEY = [PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT] as const;

export interface ProjectMachines {
  project: string;
  machines?: RawMachine[];
  /** Set when the project's Machines could not be read. */
  error?: { status: number; message: string };
}

/** Every Machine in one consumer project, in every namespace, page by page. */
export async function fetchProjectMachines(project: string): Promise<RawMachine[]> {
  if (USE_FIXTURES) return (await import('./machine-fixtures')).fixtureProjectMachines(project);
  const items: RawMachine[] = [];
  const seen = new Set<string>();
  let token = '';
  do {
    const page = await proxyFetch<List<RawMachine>>(project, `${METAL_API}/machines?limit=100${token ? `&continue=${encodeURIComponent(token)}` : ''}`);
    items.push(...(page.items ?? []));
    token = page.metadata?.continue ?? '';
    if (token && seen.has(token)) throw new ApiError(502, `Pagination repeated: ${project} machines`);
    seen.add(token);
  } while (token);
  return items;
}

export async function consumerProjects(): Promise<string[]> {
  return USE_FIXTURES ? (await import('./machine-fixtures')).FIXTURE_CONSUMER_PROJECTS : customerProjects();
}

/**
 * The Machines of every consumer project. Only a failure to list the
 * consumer projects, or an expired session, fails the whole read.
 */
export async function fetchConsumerMachines(): Promise<ProjectMachines[]> {
  const projects = await consumerProjects();
  return Promise.all(
    projects.map(async (project): Promise<ProjectMachines> => {
      try {
        return { project, machines: await fetchProjectMachines(project) };
      } catch (error) {
        if (error instanceof ApiError && error.status === 401) throw error;
        return { project, error: { status: error instanceof ApiError ? error.status : 0, message: error instanceof Error ? error.message : 'Read failed' } };
      }
    })
  );
}

export function useConsumerMachines(): UseQueryResult<ProjectMachines[], ApiError> {
  return useQuery({ queryKey: CONSUMER_MACHINES_KEY, queryFn: fetchConsumerMachines, refetchInterval: MACHINES_REFETCH_MS, retry: false });
}

/** The provider's MachineAllocations, shared with the Capacity tab's query. */
export function useMachineAllocations(enabled = true): UseQueryResult<AllocationRecord[], ApiError> {
  return useQuery({ queryKey: ALLOCATIONS_KEY, queryFn: allocationRecords, enabled, refetchInterval: ALLOCATIONS_REFETCH_MS, retry: false });
}

/** The Machines tab's count: readable Machines, with "+" when a project could not be read. */
export function machinesCount(query: Pick<UseQueryResult<ProjectMachines[] | undefined>, 'data' | 'error'>): string | undefined {
  if (query.error) return '?';
  if (!query.data) return undefined;
  const count = query.data.reduce((sum, p) => sum + (p.machines?.length ?? 0), 0);
  return query.data.some((p) => p.error) ? `${count}+` : String(count);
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
  unreadable?: { status: number; message: string };
}

export interface MachinesView {
  isLoading: boolean;
  /** The consumer projects themselves could not be listed. */
  error: ApiError | null;
  refetch: () => void;
  rows: MachineRow[];
  projects: ProjectMachines[];
  projectLabel: (name: string) => string;
  offerings?: MachineOffering[];
  assignments?: OfferingAssignment[];
  capacities?: MachineCapacity[];
  allocations?: AllocationRecord[];
  /** A server by its capacity, or by the allocation naming it when the capacity is not listed. */
  serverFor: (capacity: MachineCapacity | undefined, allocation?: AllocationRecord) => ServerRef;
}

/** Everything the Machines tab, a Machine and a project view read, joined into rows. */
export function useMachinesView(): MachinesView {
  const machines = useConsumerMachines();
  const allocations = useMachineAllocations();
  const capacities = useMachineCapacities();
  const offerings = useMachineOfferings();
  const assignments = useOfferingAssignments();
  const devices = useCapacityDevices(!!capacities.data?.some((c) => c.device && c.namespace === INVENTORY_NAMESPACE));
  const projects = machines.data;
  const projectLabel = useProjectLabels(projects?.map((p) => p.project) ?? []);

  const serverFor = useMemo(
    () =>
      (capacity: MachineCapacity | undefined, allocation?: AllocationRecord): ServerRef => {
        const linkable = (capacity?.namespace ?? allocation?.spec.machineCapacityRef.namespace) === INVENTORY_NAMESPACE;
        const device = capacity?.device ?? allocation?.spec.deviceRef.name;
        const label = capacity
          ? capacityLabel(capacity, linkable && capacity.device ? devices.get(capacity.device) : undefined)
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
          capacities: capacities.data,
          allocations: allocations.data,
          serverLabel: (capacity, allocation) => serverFor(capacity, allocation).label,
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
        };
      });
    });
  }, [projects, projectLabel, assignments.data, offerings.data, capacities.data, allocations.data, serverFor]);

  return {
    isLoading: machines.isLoading,
    error: machines.error,
    refetch: () => void machines.refetch(),
    rows,
    projects: projects ?? [],
    projectLabel,
    offerings: offerings.data,
    assignments: assignments.data,
    capacities: capacities.data,
    allocations: allocations.data,
    serverFor,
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
