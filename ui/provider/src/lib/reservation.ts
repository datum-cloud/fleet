import type { Device, List, ObjectMeta } from '../../../shared/fleet-api';
import { PLUGIN_ID, PROVIDER_PROJECT, fetchInventoryCollection, platformFetch, proxyFetch, type ApiError } from './api';
import { displayLabel, type Named } from './display-names';
import type { CapacityStateView } from './capacity-state';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import type { MachineCapacity } from '../types';
import { useMemo } from 'react';
import { useMutation, useQueries, useQuery, useQueryClient, type UseMutationResult } from '@tanstack/react-query';

const CATALOG_API = '/apis/services.miloapis.com/v1alpha1';
const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
const PROJECT_GROUP = 'resourcemanager.miloapis.com';
const DEVICE_UID_LABEL = 'fleet.datumapis.com/device-uid';
const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

async function listAll<T>(path: string): Promise<T[]> {
  const items: T[] = [];
  let token = '';
  do {
    const page: List<T> = await proxyFetch(PROVIDER_PROJECT, `${path}?limit=100${token ? `&continue=${encodeURIComponent(token)}` : ''}`);
    items.push(...(page.items ?? []));
    token = page.metadata?.continue ?? '';
  } while (token);
  return items;
}

interface StatusCondition { type: string; status: string; observedGeneration?: number }
export interface ServiceConsumer {
  metadata: ObjectMeta;
  spec: { serviceRef: { name: string }; consumerProjectRef: { name: string } };
  status?: { phase?: string; observedGeneration?: number; conditions?: StatusCondition[] };
}

/** The projects that consume Metal now: approved, current and not suspended. */
export function activeCustomers(consumers: ServiceConsumer[]): string[] {
  const names = consumers
    .filter((record) => {
      const current = (type: string, status: string) =>
        record.status?.conditions?.some((c) => c.type === type && c.status === status && c.observedGeneration === record.metadata.generation);
      return (
        !record.metadata.deletionTimestamp && !!record.metadata.generation && record.spec.serviceRef.name === 'metal' &&
        record.status?.phase === 'Active' && record.status.observedGeneration === record.metadata.generation &&
        current('Ready', 'True') && current('Suspended', 'False')
      );
    })
    .map((record) => record.spec.consumerProjectRef.name)
    .filter((name) => name && name !== PROVIDER_PROJECT);
  return [...new Set(names)].sort();
}

export async function customerProjects(): Promise<string[]> {
  return USE_FIXTURES ? [...(await import('./machine-fixtures')).FIXTURE_CONSUMER_PROJECTS] : activeCustomers(await listAll<ServiceConsumer>(`${CATALOG_API}/serviceconsumers`));
}

interface ProjectRecord { metadata: ObjectMeta; spec?: { ownerRef?: { kind?: string; name?: string } } }

/** A project as staff read it: its organization, then its own display name. */
export function projectLabel(project: ProjectRecord, organization?: Named): string {
  const reference = project.spec?.ownerRef;
  const owner = organization ? displayLabel(organization) : !reference?.kind || reference.kind === 'Organization' ? reference?.name : undefined;
  // Projects carry their name in annotations only.
  const own = displayLabel({ metadata: project.metadata });
  return owner ? `${owner} / ${own}` : own;
}

const RESOURCE_MANAGER_API = `/apis/${PROJECT_GROUP}/v1alpha1`;

async function fetchProjectLabel(name: string): Promise<string> {
  if (USE_FIXTURES) return (await import('./machine-fixtures')).fixtureProjectLabel(name);
  const project = await platformFetch<ProjectRecord>(`${RESOURCE_MANAGER_API}/projects/${encodeURIComponent(name)}`);
  const owner = project.spec?.ownerRef;
  if (!owner?.name || (owner.kind && owner.kind !== 'Organization')) return projectLabel(project);
  // An organization that cannot be read keeps its resource name.
  const organization = await platformFetch<Named>(`${RESOURCE_MANAGER_API}/organizations/${encodeURIComponent(owner.name)}`).catch(() => undefined);
  return projectLabel(project, organization);
}

/**
 * Labels for the projects, by resource name: one cached read per project (and
 * its organization), never polled. A project that cannot be read, or has not
 * answered yet, keeps its resource name. The returned function changes only
 * when a label does, so callers can memoize on it. `pending` is true while any
 * label has not answered, so a picker can wait rather than show resource
 * names that change a moment later.
 */
export function useProjectLabelState(names: (string | undefined)[]): { label: (name: string) => string; pending: boolean } {
  const unique = [...new Set(names.filter((name): name is string => !!name))].sort();
  const results = useQueries({
    queries: unique.map((name) => ({ queryKey: [PLUGIN_ID, 'project-label', name], queryFn: () => fetchProjectLabel(name), staleTime: 5 * 60_000, retry: false })),
  });
  const entries = JSON.stringify(unique.map((name, index) => [name, results[index]?.data ?? name]));
  const label = useMemo(() => {
    const labels = new Map<string, string>(JSON.parse(entries));
    return (name: string) => labels.get(name) ?? name;
  }, [entries]);
  return { label, pending: results.some((result) => result.isPending) };
}

/** useProjectLabelState's label function alone. */
export function useProjectLabels(names: (string | undefined)[]): (name: string) => string {
  return useProjectLabelState(names).label;
}

async function capacityDevices(): Promise<Device[]> {
  return USE_FIXTURES ? (await import('./inventory-fixtures')).inventoryFixture.devices : fetchInventoryCollection<Device>('devices');
}

/**
 * The inventory Devices by record name, to name the capacity they back. One
 * list read, cached and not polled: display names rarely change. Until it
 * loads, or when it cannot be read, the map is empty and capacity keeps its
 * resource name.
 */
export function useCapacityDevices(enabled: boolean): Map<string, Device> {
  const devices = useQuery({
    queryKey: [PLUGIN_ID, 'capacity-devices', PROVIDER_PROJECT, INVENTORY_NAMESPACE],
    queryFn: capacityDevices,
    enabled,
    staleTime: 5 * 60_000,
    refetchOnWindowFocus: false,
    retry: false,
  });
  const data = devices.data;
  return useMemo(() => new Map((data ?? []).map((device) => [device.metadata.name, device])), [data]);
}

export interface AllocationRecord {
  metadata: ObjectMeta;
  spec: {
    consumerRef: { apiGroup?: string; kind: string; name: string };
    machineCapacityRef: { namespace: string; name: string };
    deviceRef: { name: string };
    machineRef: { namespace: string; name: string };
  };
  status?: { phase?: string };
}

export async function allocationRecords(): Promise<AllocationRecord[]> {
  return USE_FIXTURES ? structuredClone((await import('./machine-fixtures')).FIXTURE_ALLOCATIONS) : listAll<AllocationRecord>(`${METAL_API}/machineallocations`);
}

/**
 * Joins the Machine an allocation binds to its capacity. Released allocations
 * are history, and an allocation for an earlier Device under the same name
 * does not bind this one. Without records the binding is unknown, never idle.
 */
export function withBinding(capacity: MachineCapacity, records?: AllocationRecord[]): MachineCapacity {
  if (!records) return { ...capacity, bindingUnknown: true };
  const bound = records.filter(
    ({ spec, metadata, status }) =>
      status?.phase !== 'Released' && spec.machineCapacityRef.name === capacity.name && spec.machineCapacityRef.namespace === capacity.namespace &&
      spec.deviceRef.name === capacity.device && (!capacity.deviceUID || metadata.labels?.[DEVICE_UID_LABEL] === capacity.deviceUID)
  );
  if (bound.length !== 1) return bound.length ? { ...capacity, bindingUnknown: true } : capacity;
  const { consumerRef, machineRef } = bound[0].spec;
  return { ...capacity, machine: machineRef.name, machineNamespace: machineRef.namespace, machineProject: consumerRef.name };
}

/**
 * What the row menu offers for a server's reservation. A server that is
 * unhealthy, not ready, retired or of unknown state cannot be reserved, nor
 * one whose Machine cannot be named. A server in use can be reserved only for
 * the project whose Machine uses it, and a reservation cannot move to another
 * project while a Machine uses the server. Releasing a reservation is always
 * offered: it narrows nothing.
 */
export interface ReservationActions {
  reserve: boolean;
  change: boolean;
  release: boolean;
  /** The only project the server can be reserved for, when a Machine uses it. */
  only?: string;
  /** Why reserving or changing is not offered. */
  blocked?: string;
}

const NOT_RESERVABLE = new Set(['unhealthy', 'not-ready', 'retired', 'unknown']);

export function reservationActions(capacity: Pick<MachineCapacity, 'reservedFor' | 'machine' | 'machineProject'>, state: Pick<CapacityStateView, 'key' | 'label' | 'reason'>): ReservationActions {
  const inUse = state.key === 'in-use';
  const blocked = NOT_RESERVABLE.has(state.key)
    ? `${state.label}: ${state.reason}`
    : inUse && !capacity.machineProject ? 'In use by a Machine that could not be read.' : undefined;
  if (capacity.reservedFor) {
    return { reserve: false, change: !blocked && !inUse, release: true, ...(blocked ? { blocked } : inUse && { blocked: `In use by ${capacity.machine}.` }) };
  }
  return { reserve: !blocked, change: false, release: false, ...(inUse && capacity.machineProject && { only: capacity.machineProject }), ...(blocked && { blocked }) };
}

/** Reserves the capacity for one project, or clears the reservation. */
export async function reserveCapacity({ capacity, project }: { capacity: Pick<MachineCapacity, 'name' | 'namespace'>; project?: string }): Promise<void> {
  if (USE_FIXTURES) throw new Error('Fixture capacity cannot be reserved.');
  await proxyFetch<unknown>(
    PROVIDER_PROJECT,
    `${METAL_API}/namespaces/${encodeURIComponent(capacity.namespace ?? '')}/machinecapacities/${encodeURIComponent(capacity.name)}`,
    {
      method: 'PATCH',
      contentType: 'application/merge-patch+json',
      body: { spec: { reservedFor: project ? { apiGroup: PROJECT_GROUP, kind: 'Project', name: project } : null } },
    }
  );
}

export function useReserveCapacity(): UseMutationResult<void, ApiError, Parameters<typeof reserveCapacity>[0]> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: reserveCapacity,
    onSuccess: () => queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT] }),
  });
}
