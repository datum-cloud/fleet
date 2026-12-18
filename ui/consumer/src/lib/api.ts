import { FIXTURE_CLASSES, FIXTURE_PROFILES, fixtureMachines } from './fixtures';
import type { List, PowerState } from '../../../shared/fleet-api';
import { PAGE_LIMIT, readAllPages } from '../../../shared/paging';
import {
  isSettling,
  toCatalog,
  toMachineDetail,
  toMachine,
  type MachineDetail,
  type CatalogOffering,
  type Machine,
  type RawMachine,
  type RawMachineClass,
  type RawMachineProfile,
} from '../types';
import {
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
  type UseMutationResult,
  type UseQueryResult,
} from '@tanstack/react-query';

export const PLUGIN_ID = 'metal.datumapis.com';

const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';
const REFETCH_INTERVAL_MS = 10_000;
// Faster while a Machine is still changing, so Ready or a finished release
// shows up without a reload.
const SETTLING_INTERVAL_MS = 3_000;

// Only the word speeds up polling. A requested power that differs from the
// reported one is not polled faster: Fleet never retries a failed power
// operation for the same generation, so that gap can last, and the normal
// poll still picks up the observed power.
const settling = (machines: Pick<Machine, 'word'>[] = []) => machines.some((m) => isSettling(m.word));

// cloud-portal's QueryClient turns refetchOnWindowFocus off for every query,
// and polling pauses in a background tab, so without this a Machine that
// changed while the tab was hidden stays stale until a reload.
const MACHINE_QUERY = { refetchOnWindowFocus: 'always' as const, retry: false };

// A read takes one request a page, so a longer list is polled less often and
// the request rate stays level, up to the longest wait. One page keeps the
// base interval.
const MAX_INTERVAL_MS = 60_000;
export const pollInterval = (base: number, pages: number) => Math.min(base * Math.max(pages, 1), MAX_INTERVAL_MS);
const pagesOf = (items: unknown[] = []) => Math.ceil(items.length / PAGE_LIMIT);

// Reads the machines again without making the caller wait: a long list takes
// many requests, and a dialog closes as soon as its own write is done.
function refreshMachines(queryClient: QueryClient, projectId: string | undefined): void {
  void queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machines', projectId] });
}

const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
const MACHINE_NAMESPACE = 'default';
const MACHINES_PATH = `${METAL_API}/namespaces/${MACHINE_NAMESPACE}/machines`;

/** The only location offered for now. */
export const DEFAULT_LOCATION = 'us-central-1';

/**
 * Where a project can deploy. Neither a MachineClass nor a MachineOffering
 * publishes its locations yet, so every class offers the one default.
 */
export const DEPLOY_LOCATIONS: readonly string[] = [DEFAULT_LOCATION];

export class ApiError extends Error {
  status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

function getProjectScopedBase(projectId: string): string {
  return `/api/proxy/apis/resourcemanager.miloapis.com/v1alpha1/projects/${encodeURIComponent(projectId)}/control-plane`;
}

// The portal proxy returns the upstream body unwrapped; a Kubernetes failure
// is a Status object whose `message` says what went wrong. The pages show
// their own words, not this message.
async function proxyFetch<T>(
  projectId: string,
  path: string,
  init: { method?: string; body?: unknown; contentType?: string; signal?: AbortSignal } = {}
): Promise<T> {
  const res = await fetch(`${getProjectScopedBase(projectId)}${path}`, {
    method: init.method ?? 'GET',
    headers: {
      Accept: 'application/json',
      ...(init.body !== undefined && { 'Content-Type': init.contentType ?? 'application/json' }),
    },
    body: init.body !== undefined ? JSON.stringify(init.body) : undefined,
    signal: init.signal,
  });
  if (!res.ok) {
    const status = (await res.json().catch(() => ({}))) as { message?: string };
    throw new ApiError(res.status, status.message || `Request failed (${res.status})`);
  }
  return res.json() as Promise<T>;
}

/**
 * Every item of a list in the project's control plane: the whole list, or a
 * failed read. Aborting the signal stops it between pages too.
 */
async function listAll<T>(projectId: string, path: string, signal?: AbortSignal): Promise<T[]> {
  return readAllPages<T>(
    path,
    (page) => proxyFetch<List<T>>(projectId, page, { signal }),
    (message) => new ApiError(502, message)
  );
}

export async function fetchMachines(projectId: string, signal?: AbortSignal): Promise<Machine[]> {
  if (USE_FIXTURES) return fixtureMachines.list().map(toMachine);
  return (await listAll<RawMachine>(projectId, MACHINES_PATH, signal)).map(toMachine);
}

export function useMachines(
  projectId: string | undefined
): UseQueryResult<Machine[], ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'machines', projectId],
    enabled: !!projectId,
    queryFn: ({ signal }) => fetchMachines(projectId as string, signal),
    refetchInterval: ({ state: { data } }) =>
      pollInterval(settling(data) ? SETTLING_INTERVAL_MS : REFETCH_INTERVAL_MS, pagesOf(data)),
    ...MACHINE_QUERY,
  });
}

// MachineClasses and MachineProfiles are cluster-scoped in the project's
// control plane: the project's own definitions or ones published into it.
export async function fetchCatalog(
  projectId: string,
  signal?: AbortSignal
): Promise<{ offerings: CatalogOffering[]; pages: number }> {
  if (USE_FIXTURES) return { offerings: toCatalog(FIXTURE_CLASSES, FIXTURE_PROFILES), pages: 1 };
  const [classes, profiles] = await Promise.all([
    listAll<RawMachineClass>(projectId, `${METAL_API}/machineclasses`, signal),
    listAll<RawMachineProfile>(projectId, `${METAL_API}/machineprofiles`, signal),
  ]);
  return { offerings: toCatalog(classes, profiles), pages: Math.max(pagesOf(classes), pagesOf(profiles)) };
}

export function useCatalog(projectId: string | undefined): UseQueryResult<CatalogOffering[], ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'catalog', projectId],
    enabled: !!projectId,
    queryFn: ({ signal }) => fetchCatalog(projectId as string, signal),
    select: (catalog) => catalog.offerings,
    refetchInterval: ({ state: { data } }) => pollInterval(REFETCH_INTERVAL_MS, data?.pages ?? 1),
    retry: false,
  });
}

export async function fetchMachine(projectId: string, name: string): Promise<MachineDetail> {
  if (USE_FIXTURES) {
    const machine = fixtureMachines.list().find((c) => c.metadata.name === name);
    if (!machine) throw new ApiError(404, `machines "${name}" not found`);
    return toMachineDetail(machine);
  }
  const machine = await proxyFetch<RawMachine>(
    projectId,
    `${MACHINES_PATH}/${encodeURIComponent(name)}`
  );
  return toMachineDetail(machine);
}

export function useMachine(
  projectId: string | undefined,
  name: string | undefined
): UseQueryResult<MachineDetail, ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'machines', projectId, name],
    enabled: !!projectId && !!name,
    queryFn: () => fetchMachine(projectId as string, name as string),
    refetchInterval: (query) => {
      const machine = query.state.data;
      return machine && settling([machine]) ? SETTLING_INTERVAL_MS : REFETCH_INTERVAL_MS;
    },
    ...MACHINE_QUERY,
  });
}

export interface CreateMachineInput {
  name: string;
  machineClass: string;
  machineProfile: string;
  location: string;
}

// Deploying allocates a machine and leaves its power unmanaged, so Fleet never
// forces a freshly installed server off; installing an OS is a separate
// Installation, which this plugin does not offer yet.
export function toRawMachine(input: CreateMachineInput): RawMachine {
  return {
    metadata: { name: input.name, namespace: MACHINE_NAMESPACE },
    spec: {
      machineClassRef: { name: input.machineClass },
      machineProfileRef: { name: input.machineProfile },
      locationRef: { name: input.location },
    },
  };
}

export async function createMachine(
  projectId: string,
  input: CreateMachineInput
): Promise<RawMachine> {
  const machine = toRawMachine(input);
  if (USE_FIXTURES) return fixtureMachines.create(machine);
  return proxyFetch<RawMachine>(projectId, MACHINES_PATH, {
    method: 'POST',
    body: { apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'Machine', ...machine },
  });
}

export function useCreateMachine(
  projectId: string | undefined
): UseMutationResult<RawMachine, ApiError, CreateMachineInput> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input) => createMachine(projectId as string, input),
    onSuccess: () => refreshMachines(queryClient, projectId),
  });
}

// Releasing deletes the machine. Fleet's finalizer keeps it, listed as
// Releasing, until its capacity is freed; the Machine then disappears.
export async function releaseMachine(projectId: string, name: string): Promise<void> {
  if (USE_FIXTURES) return fixtureMachines.release(name);
  await proxyFetch<unknown>(projectId, `${MACHINES_PATH}/${encodeURIComponent(name)}`, {
    method: 'DELETE',
  });
}

export function useReleaseMachine(
  projectId: string | undefined
): UseMutationResult<void, ApiError, string> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (name) => releaseMachine(projectId as string, name),
    onSuccess: () => refreshMachines(queryClient, projectId),
  });
}

// Power sets the Machine's persistent spec.powerState intent, as
// `datumctl metal machines power` does. Fleet acts on it and reports the
// observed state in status.power; the page shows both until they match.
// Repeating the same intent changes nothing.
export async function setMachinePower(projectId: string, name: string, state: PowerState): Promise<void> {
  if (USE_FIXTURES) return fixtureMachines.setPower(name, state);
  await proxyFetch<unknown>(projectId, `${MACHINES_PATH}/${encodeURIComponent(name)}`, {
    method: 'PATCH',
    body: { spec: { powerState: state } },
    contentType: 'application/merge-patch+json',
  });
}

// A restart sets spec.restartRequest to a new value. Fleet restarts the
// server once for each value, so each click asks for one restart.
export function restartRequest(now: number = Date.now()): string {
  return `restart-${now.toString(36)}`;
}

export async function restartMachine(projectId: string, name: string): Promise<void> {
  const request = restartRequest();
  if (USE_FIXTURES) return fixtureMachines.restart(name, request);
  await proxyFetch<unknown>(projectId, `${MACHINES_PATH}/${encodeURIComponent(name)}`, {
    method: 'PATCH',
    body: { spec: { restartRequest: request } },
    contentType: 'application/merge-patch+json',
  });
}

export function useRestartMachine(projectId: string | undefined): UseMutationResult<void, ApiError, string> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (name) => restartMachine(projectId as string, name),
    onSuccess: () => refreshMachines(queryClient, projectId),
  });
}

export function useSetMachinePower(
  projectId: string | undefined
): UseMutationResult<void, ApiError, { name: string; state: PowerState }> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ name, state }) => setMachinePower(projectId as string, name, state),
    onSuccess: () => refreshMachines(queryClient, projectId),
  });
}
