import type { List, ObjectMeta } from '../../../shared/fleet-api';
import { PLUGIN_ID, PROVIDER_PROJECT, platformFetch, proxyFetch, type ApiError } from './api';
import type { MachineCapacity } from '../types';
import { useMutation, useQueries, useQueryClient, type UseMutationResult } from '@tanstack/react-query';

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
  return USE_FIXTURES ? [] : activeCustomers(await listAll<ServiceConsumer>(`${CATALOG_API}/serviceconsumers`));
}

interface Named { metadata: ObjectMeta }
interface ProjectRecord extends Named { spec?: { ownerRef?: { kind?: string; name?: string } } }

/** A record's display name, or its resource name when it records none. */
export function displayName(record: Named): string {
  const annotations = record.metadata.annotations;
  return annotations?.['kubernetes.io/display-name']?.trim() || annotations?.['kubernetes.io/description']?.trim() || record.metadata.name;
}

/** A project as staff read it: its organization, then its own display name. */
export function projectLabel(project: ProjectRecord, organization?: Named): string {
  const reference = project.spec?.ownerRef;
  const owner = organization ? displayName(organization) : !reference?.kind || reference.kind === 'Organization' ? reference?.name : undefined;
  return owner ? `${owner} / ${displayName(project)}` : displayName(project);
}

const RESOURCE_MANAGER_API = `/apis/${PROJECT_GROUP}/v1alpha1`;

async function fetchProjectLabel(name: string): Promise<string> {
  if (USE_FIXTURES) return name;
  const project = await platformFetch<ProjectRecord>(`${RESOURCE_MANAGER_API}/projects/${encodeURIComponent(name)}`);
  const owner = project.spec?.ownerRef;
  if (!owner?.name || (owner.kind && owner.kind !== 'Organization')) return projectLabel(project);
  // An organization that cannot be read keeps its resource name.
  const organization = await platformFetch<Named>(`${RESOURCE_MANAGER_API}/organizations/${encodeURIComponent(owner.name)}`).catch(() => undefined);
  return projectLabel(project, organization);
}

/** Labels for the projects, by resource name. A project that cannot be read keeps its resource name. */
export function useProjectLabels(names: (string | undefined)[]): (name: string) => string {
  const unique = [...new Set(names.filter((name): name is string => !!name))].sort();
  const results = useQueries({
    queries: unique.map((name) => ({ queryKey: [PLUGIN_ID, 'project-label', name], queryFn: () => fetchProjectLabel(name), staleTime: 5 * 60_000, retry: false })),
  });
  const labels = new Map(unique.map((name, index) => [name, results[index]?.data]));
  return (name) => labels.get(name) ?? name;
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
  return USE_FIXTURES ? [] : listAll<AllocationRecord>(`${METAL_API}/machineallocations`);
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
  return { ...capacity, machine: `${machineRef.namespace}/${machineRef.name}`, machineProject: consumerRef.name };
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
