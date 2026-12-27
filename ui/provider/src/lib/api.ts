import { toInventory, inventoryResources, type InventoryKind, type Inventory, type RawDeviceClaimList, type RawDeviceList } from '../inventory';
import { useInventoryRead } from './inventory-read';
import { INVENTORY_NAMESPACE, inInventoryNamespace } from './inventory-namespace';
import { PROVIDER_METAL_API_GROUP, type List, type PhysicalRecord } from '../../../shared/fleet-api';
import { readAllPages } from '../../../shared/paging';
import {
  toMachineCapacity,
  toMachineOffering,
  toMachineProfile,
  toOfferingAssignment,
  type MachineCapacity,
  type MachineOffering,
  type MachineProfile,
  type OfferingAssignment,
  type RawMachineCapacity,
  type RawMachineOffering,
  type RawMachineOfferingAssignment,
  type RawMachineProfile,
} from '../types';
import {
  useMutation,
  useQuery,
  useQueryClient,
  type UseMutationResult,
  type UseQueryResult,
} from '@tanstack/react-query';

export const PLUGIN_ID = 'metal.staff-portal.datumapis.com';

// The single provider project. Its MachineCapacities can live in any namespace: each
// offering names the namespace and capacity pool it draws from.
export const PROVIDER_PROJECT = 'datum-cloud';

export const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

/**
 * The 2,000-server preview dataset when the preview asks for it
 * (`?fixture=fleet-scale`), else undefined. Imported lazily, like the other
 * fixtures, so production bundles drop it.
 */
export async function fleetScale() {
  if (!USE_FIXTURES) return undefined;
  const fixture = await import('./fleet-scale-fixture');
  return fixture.fleetScaleSelected() ? fixture.fleetScaleFixture() : undefined;
}
const REFETCH_INTERVAL_MS = 10_000;

export const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
const PROVIDER_API = `/apis/${PROVIDER_METAL_API_GROUP}/v1alpha1`;
const INVENTORY_API = '/apis/fleet.datumapis.com/v1alpha1';

export class ApiError extends Error {
  status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

function getProjectScopedBase(projectName: string): string {
  return `/apis/resourcemanager.miloapis.com/v1alpha1/projects/${encodeURIComponent(projectName)}/control-plane`;
}

// staff-portal's /api/internal proxy wraps every response as
// { requestId, code, data, path }; the upstream object is at `.data`, and a
// failure carries the upstream message in `.error`. The proxy forwards the
// staff member's own token, so writes need their own Fleet role.
interface ProxyEnvelope<T> {
  data?: T;
  error?: string;
}

export async function proxyFetch<T>(
  projectName: string,
  path: string,
  init: { method?: string; body?: unknown; contentType?: string } = {}
): Promise<T> {
  return platformFetch<T>(`${getProjectScopedBase(projectName)}${path}`, init);
}

/** Reads the platform API itself, outside any project's control plane. */
export async function platformFetch<T>(path: string, init: { method?: string; body?: unknown; contentType?: string } = {}): Promise<T> {
  const url = `/api/internal${path}`;
  const res = await fetch(url, {
    method: init.method ?? 'GET',
    headers: {
      Accept: 'application/json',
      ...(init.body !== undefined && { 'Content-Type': init.contentType ?? 'application/json' }),
    },
    body: init.body !== undefined ? JSON.stringify(init.body) : undefined,
  });
  const envelope = (await res.json().catch(() => ({}))) as ProxyEnvelope<T>;
  if (!res.ok) {
    throw new ApiError(res.status, envelope.error || `Request failed (${res.status}): ${path}`);
  }
  return envelope.data as T;
}

/** Every item of a list in a project's control plane, page by page: the whole list, or a failed read. */
export async function listAllPages<T>(project: string, path: string): Promise<T[]> {
  return readAllPages<T>(path, (page) => proxyFetch<List<T>>(project, page), (message) => new ApiError(502, message));
}

/** Every item of a list in the provider project. */
export const listAllProvider = <T,>(path: string): Promise<T[]> => listAllPages<T>(PROVIDER_PROJECT, path);

// MachineCapacities are namespaced; the list spans every namespace in the project.
export async function fetchMachineCapacities(): Promise<MachineCapacity[]> {
  if (USE_FIXTURES) return (await fleetScale())?.capacities.map(toMachineCapacity) ?? (await import('./fixtures')).fixtureCapacities.list().map(toMachineCapacity);
  return (await listAllProvider<RawMachineCapacity>(`${METAL_API}/machinecapacities`)).map(toMachineCapacity);
}

export function useMachineCapacities(): UseQueryResult<MachineCapacity[], ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT],
    queryFn: fetchMachineCapacities,
    refetchInterval: REFETCH_INTERVAL_MS,
    retry: false,
  });
}

/**
 * The options that delete exactly the object a person saw. When it changed or
 * was recreated under the same name since then, the API answers 409 and
 * deletes nothing. A missing value would drop out of the request and leave
 * the delete unconditional, so it is refused here instead.
 */
function deleteOnlyAsSeen({ uid, resourceVersion }: { uid?: string; resourceVersion?: string }) {
  if (!uid || !resourceVersion) throw new Error('The record was read without its identity or version, so nothing was deleted.');
  return { apiVersion: 'v1', kind: 'DeleteOptions', preconditions: { uid, resourceVersion } };
}

/** The capacity as the page read it: the delete applies to exactly that version. */
export type DeleteCapacityInput = Pick<MachineCapacity, 'namespace' | 'name' | 'uid' | 'resourceVersion'>;

export async function deleteMachineCapacity(capacity: DeleteCapacityInput): Promise<void> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureCapacities.delete(capacity.namespace ?? '', capacity.name);
  const namespace = encodeURIComponent(capacity.namespace ?? '');
  await proxyFetch<unknown>(
    PROVIDER_PROJECT,
    `${METAL_API}/namespaces/${namespace}/machinecapacities/${encodeURIComponent(capacity.name)}`,
    { method: 'DELETE', body: deleteOnlyAsSeen(capacity) }
  );
}

export function useDeleteMachineCapacity(): UseMutationResult<
  void,
  ApiError,
  DeleteCapacityInput
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: deleteMachineCapacity,
    // Also after a failure, so a refused delete shows the record as it is now.
    // Not awaited: the dialog would stay on "Deleting..." until the whole list is read.
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT] });
    },
  });
}

/**
 * Sets the server's Location (`spec.locationRef`), guarded by the version
 * read: when someone else changed the capacity first, the API answers 409
 * and nothing is written. A server an allocation already holds keeps it.
 */
export async function setCapacityLocation({ capacity, location }: { capacity: Pick<MachineCapacity, 'name' | 'namespace' | 'resourceVersion'>; location: string }): Promise<void> {
  const patch = { metadata: { resourceVersion: capacity.resourceVersion }, spec: { locationRef: { name: location } } };
  if (USE_FIXTURES) {
    (await import('./fixtures')).fixtureCapacities.patch(capacity.namespace ?? '', capacity.name, patch);
    return;
  }
  const namespace = encodeURIComponent(capacity.namespace ?? '');
  await proxyFetch<unknown>(PROVIDER_PROJECT, `${METAL_API}/namespaces/${namespace}/machinecapacities/${encodeURIComponent(capacity.name)}`, {
    method: 'PATCH',
    contentType: 'application/merge-patch+json',
    body: patch,
  });
}

/** Writes a server's Location; the capacity list and the capacity a dialog read refresh after it, also after a failure. */
export function useSetCapacityLocation(): UseMutationResult<void, ApiError, Parameters<typeof setCapacityLocation>[0]> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: setCapacityLocation,
    onSettled: () =>
      Promise.all([
        queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT] }),
        queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacity'] }),
      ]),
  });
}

// MachineProfiles are cluster-scoped in the provider project's control plane.

export async function fetchMachineProfiles(): Promise<MachineProfile[]> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureProfiles.list().map(toMachineProfile);
  return (await listAllProvider<RawMachineProfile>(`${METAL_API}/machineprofiles`)).map(toMachineProfile);
}

export function useMachineProfiles(): UseQueryResult<MachineProfile[], ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'machineprofiles', PROVIDER_PROJECT],
    queryFn: fetchMachineProfiles,
    refetchInterval: REFETCH_INTERVAL_MS,
    retry: false,
  });
}

export async function createMachineProfile(profile: RawMachineProfile): Promise<RawMachineProfile> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureProfiles.create(profile);
  return proxyFetch<RawMachineProfile>(PROVIDER_PROJECT, `${METAL_API}/machineprofiles`, {
    method: 'POST',
    body: { apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'MachineProfile', ...profile },
  });
}

export function useCreateMachineProfile(): UseMutationResult<
  RawMachineProfile,
  ApiError,
  RawMachineProfile
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: createMachineProfile,
    onSuccess: () =>
      queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machineprofiles', PROVIDER_PROJECT] }),
  });
}

/** The profile as the page read it: the delete applies to exactly that version. */
export type DeleteProfileInput = Pick<MachineProfile, 'name' | 'uid' | 'resourceVersion'>;

export async function deleteMachineProfile(profile: DeleteProfileInput): Promise<void> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureProfiles.delete(profile.name);
  await proxyFetch<unknown>(
    PROVIDER_PROJECT,
    `${METAL_API}/machineprofiles/${encodeURIComponent(profile.name)}`,
    { method: 'DELETE', body: deleteOnlyAsSeen(profile) }
  );
}

export function useDeleteMachineProfile(): UseMutationResult<void, ApiError, DeleteProfileInput> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: deleteMachineProfile,
    // As for a capacity: also after a failure, and not awaited.
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machineprofiles', PROVIDER_PROJECT] });
    },
  });
}

// MachineOfferings and their assignments are cluster-scoped in the provider
// project's control plane, in provider.metal.datumapis.com. Consumer
// MachineClasses are the publisher's views of offerings; staff never write them.

const OFFERINGS_KEY = [PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT];
const ASSIGNMENTS_KEY = [PLUGIN_ID, 'machineofferingassignments', PROVIDER_PROJECT];

export async function fetchMachineOfferings(): Promise<MachineOffering[]> {
  if (USE_FIXTURES) return (await fleetScale())?.offerings.map(toMachineOffering) ?? (await import('./fixtures')).fixtureOfferings.list().map(toMachineOffering);
  return (await listAllProvider<RawMachineOffering>(`${PROVIDER_API}/machineofferings`)).map(toMachineOffering);
}

export function useMachineOfferings(): UseQueryResult<MachineOffering[], ApiError> {
  return useQuery({ queryKey: OFFERINGS_KEY, queryFn: fetchMachineOfferings, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
}

/** One offering as written now. */
export async function fetchMachineOffering(name: string): Promise<RawMachineOffering> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureOfferings.get(name);
  return proxyFetch<RawMachineOffering>(PROVIDER_PROJECT, `${PROVIDER_API}/machineofferings/${encodeURIComponent(name)}`);
}

export async function createMachineOffering(offering: RawMachineOffering): Promise<RawMachineOffering> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureOfferings.create(offering);
  return proxyFetch<RawMachineOffering>(PROVIDER_PROJECT, `${PROVIDER_API}/machineofferings`, {
    method: 'POST',
    body: { apiVersion: `${PROVIDER_METAL_API_GROUP}/v1alpha1`, kind: 'MachineOffering', ...offering },
  });
}

export async function patchMachineOffering({ name, patch }: { name: string; patch: object }): Promise<RawMachineOffering> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureOfferings.patch(name, patch);
  return proxyFetch<RawMachineOffering>(PROVIDER_PROJECT, `${PROVIDER_API}/machineofferings/${encodeURIComponent(name)}`, {
    method: 'PATCH',
    contentType: 'application/merge-patch+json',
    body: patch,
  });
}

/**
 * Deletes the offering's assignments, then the offering, so recreating an
 * offering under the same name never re-grants an old audience. The
 * assignments are listed fresh at delete time. The first failed assignment
 * delete stops it and the offering stays; one already gone counts as deleted.
 */
export async function deleteMachineOffering(name: string): Promise<void> {
  const assignments = (await fetchOfferingAssignments()).filter((a) => a.offering === name);
  for (const assignment of assignments) {
    try {
      await deleteOfferingAssignment(assignment.name);
    } catch (error) {
      if (!(error instanceof ApiError && error.status === 404)) throw error;
    }
  }
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureOfferings.delete(name);
  await proxyFetch<unknown>(PROVIDER_PROJECT, `${PROVIDER_API}/machineofferings/${encodeURIComponent(name)}`, { method: 'DELETE' });
}

export async function fetchOfferingAssignments(): Promise<OfferingAssignment[]> {
  if (USE_FIXTURES) return (await fleetScale()) ? [] : (await import('./fixtures')).fixtureAssignments.list().map(toOfferingAssignment);
  return (await listAllProvider<RawMachineOfferingAssignment>(`${PROVIDER_API}/machineofferingassignments`)).map(toOfferingAssignment);
}

export function useOfferingAssignments(): UseQueryResult<OfferingAssignment[], ApiError> {
  return useQuery({ queryKey: ASSIGNMENTS_KEY, queryFn: fetchOfferingAssignments, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
}

export async function createOfferingAssignment(assignment: RawMachineOfferingAssignment): Promise<RawMachineOfferingAssignment> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureAssignments.create(assignment);
  return proxyFetch<RawMachineOfferingAssignment>(PROVIDER_PROJECT, `${PROVIDER_API}/machineofferingassignments`, {
    method: 'POST',
    body: { apiVersion: `${PROVIDER_METAL_API_GROUP}/v1alpha1`, kind: 'MachineOfferingAssignment', ...assignment },
  });
}

export async function patchOfferingAssignment({ name, patch }: { name: string; patch: object }): Promise<RawMachineOfferingAssignment> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureAssignments.patch(name, patch);
  return proxyFetch<RawMachineOfferingAssignment>(PROVIDER_PROJECT, `${PROVIDER_API}/machineofferingassignments/${encodeURIComponent(name)}`, {
    method: 'PATCH',
    contentType: 'application/merge-patch+json',
    body: patch,
  });
}

export async function deleteOfferingAssignment(name: string): Promise<void> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureAssignments.delete(name);
  await proxyFetch<unknown>(PROVIDER_PROJECT, `${PROVIDER_API}/machineofferingassignments/${encodeURIComponent(name)}`, { method: 'DELETE' });
}

// Every offering write can change assignment status, so both lists refresh,
// also after a failure: an offering delete may have removed some assignments.
function useOfferingMutation<TData, TVariables>(mutationFn: (variables: TVariables) => Promise<TData>): UseMutationResult<TData, ApiError, TVariables> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn,
    onSettled: () =>
      Promise.all([queryClient.invalidateQueries({ queryKey: OFFERINGS_KEY }), queryClient.invalidateQueries({ queryKey: ASSIGNMENTS_KEY })]),
  });
}

export const useCreateMachineOffering = () => useOfferingMutation(createMachineOffering);
export const usePatchMachineOffering = () => useOfferingMutation(patchMachineOffering);
export const useDeleteMachineOffering = () => useOfferingMutation(deleteMachineOffering);
export const useCreateOfferingAssignment = () => useOfferingMutation(createOfferingAssignment);
export const usePatchOfferingAssignment = () => useOfferingMutation(patchOfferingAssignment);
export const useDeleteOfferingAssignment = () => useOfferingMutation(deleteOfferingAssignment);

// DeviceClaims and Devices are namespaced provider inventory. Staff need a role with
// fleet.datumapis.com/deviceclaims.list and devices.list there, such as
// fleet.datumapis.com-inventory-viewer.

export async function fetchInventory(): Promise<Inventory> {
  // The preview dataset; `?fixture=<scenario>` selects a read-denial scenario.
  // Imported lazily so production bundles, where USE_FIXTURES is false, drop it.
  if (USE_FIXTURES) return (await import('./inventory-fixtures')).fixtureInventory(new URLSearchParams(globalThis.location?.search).get('fixture'));
  const issues: Inventory['issues'] = {};
  const results = await Promise.all(Object.entries(inventoryResources).map(async ([kind, plural]) => {
    try { return { kind, records: await fetchInventoryCollection<PhysicalRecord>(plural) }; }
    catch (error) {
      if (error instanceof ApiError && error.status === 401) throw error;
      issues[kind as InventoryKind] = { status: error instanceof ApiError ? error.status : 0 };
      return { kind, records: [] };
    }
  }));
  const claims = results.find(result => result.kind === 'DeviceClaim')!.records as unknown as NonNullable<RawDeviceClaimList['items']>;
  const devices = results.find(result => result.kind === 'Device')!.records as unknown as NonNullable<RawDeviceList['items']>;
  return { ...toInventory(claims, devices, results.filter(result => result.kind !== 'Device' && result.kind !== 'DeviceClaim').flatMap(result => result.records)), issues };
}

export async function fetchInventoryCollection<T extends { metadata?: { namespace?: string } }>(plural: string): Promise<T[]> {
  if (!Object.values(inventoryResources).includes(plural)) throw new ApiError(422, 'Unknown inventory collection.');
  const items: T[] = [];
  const seen = new Set<string>();
  let continuation = '';
  do {
    const page = await proxyFetch<List<T> & { metadata?: { continue?: string } }>(PROVIDER_PROJECT, `${INVENTORY_API}/namespaces/${INVENTORY_NAMESPACE}/${plural}?limit=500${continuation ? `&continue=${encodeURIComponent(continuation)}` : ''}`);
    items.push(...(page.items ?? []).filter(inInventoryNamespace));
    continuation = page.metadata?.continue ?? '';
    if (continuation && seen.has(continuation)) throw new ApiError(502, 'Inventory pagination repeated; completeness Unknown');
    seen.add(continuation);
  } while (continuation);
  return items;
}

export function useInventory(): UseQueryResult<Inventory, ApiError> {
  const read = useInventoryRead(fetchInventory);
  return useQuery({
    queryKey: [PLUGIN_ID, 'inventory', PROVIDER_PROJECT, INVENTORY_NAMESPACE],
    queryFn: read,
    refetchInterval: false,
    refetchOnWindowFocus: false,
    gcTime: 300_000,
    staleTime: Infinity,
    retry: false,
  });
}
