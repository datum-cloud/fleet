import { ApiError } from './api-error';
import { installsChanging, samePredecessor, toImage, toInstall, type Install, type OsImage } from '../installs';
import type { List, PowerState } from '../../../shared/fleet-api';
import {
  SSH_KEYS_BOOTSTRAP,
  type ExpectedPredecessor,
  type Installation,
  type MachineImage,
  type NewInstallation,
} from '../../../shared/installation-api';
import { PAGE_LIMIT, readAllPages } from '../../../shared/paging';
import { INSTALL_WORDS } from '../../../shared/wording';
import {
  isSettling,
  toCatalog,
  toMachineDetail,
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
import { useState } from 'react';

export { ApiError };

export const PLUGIN_ID = 'metal.datumapis.com';

// Fixtures are imported only behind this flag, which vite.config.ts compiles to
// false outside `--mode fixtures`, so production bundles drop them.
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

const machineKey = (projectId: string | undefined, name: string | undefined) => [PLUGIN_ID, 'machines', projectId, name];
const installsKey = (projectId: string | undefined) => [PLUGIN_ID, 'installs', projectId];

const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
const MACHINE_NAMESPACE = 'default';
const MACHINES_PATH = `${METAL_API}/namespaces/${MACHINE_NAMESPACE}/machines`;
const INSTALLATIONS_PATH = `${METAL_API}/namespaces/${MACHINE_NAMESPACE}/installations`;
const IMAGES_PATH = `${METAL_API}/namespaces/${MACHINE_NAMESPACE}/machineimages`;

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

/**
 * The failure a page should show. React Query drops the error of a read that
 * has no data as soon as it tries again, so a page that polls would go back to
 * its loading state each time. This keeps the error until a read succeeds.
 */
export function useStandingError<T>({ data, error, isFetched }: UseQueryResult<T, ApiError>): ApiError | null {
  const [last, setLast] = useState<ApiError | null>(null);
  const standing = error ?? (data === undefined && isFetched ? last : null);
  if (standing !== last) setLast(standing);
  return standing;
}

// The list shows the same status as each Machine's page, which reads its conditions.
export async function fetchMachines(projectId: string, signal?: AbortSignal): Promise<MachineDetail[]> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureProjectMachines(projectId).map(toMachineDetail);
  return (await listAll<RawMachine>(projectId, MACHINES_PATH, signal)).map(toMachineDetail);
}

export function useMachines(
  projectId: string | undefined
): UseQueryResult<MachineDetail[], ApiError> {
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
  if (USE_FIXTURES) {
    const { FIXTURE_PROFILES, fixtureProjectClasses } = await import('./fixtures');
    return { offerings: toCatalog(fixtureProjectClasses(projectId), FIXTURE_PROFILES), pages: 1 };
  }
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
    const machine = (await import('./fixtures')).fixtureMachines.list().find((c) => c.metadata.name === name);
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
  const queryClient = useQueryClient();
  return useQuery({
    queryKey: machineKey(projectId, name),
    enabled: !!projectId && !!name,
    queryFn: () => fetchMachine(projectId as string, name as string),
    // An install changes the Machine too: it names the finished one.
    refetchInterval: ({ state: { data: machine } }) => {
      const installs = queryClient.getQueryData<Install[]>(installsKey(projectId)) ?? [];
      const changing = machine && (settling([machine]) || installsChanging(machine, installs));
      return changing ? SETTLING_INTERVAL_MS : REFETCH_INTERVAL_MS;
    },
    ...MACHINE_QUERY,
  });
}

/** Reads a machine from the API now, never from the cache, and shows the page what it found. */
export function useReadMachine(projectId: string | undefined): (name: string) => Promise<MachineDetail> {
  const queryClient = useQueryClient();
  return async (name) => {
    const machine = await fetchMachine(projectId as string, name);
    queryClient.setQueryData(machineKey(projectId, name), machine);
    return machine;
  };
}

export interface CreateMachineInput {
  name: string;
  machineClass: string;
  machineProfile: string;
  location: string;
}

// Deploying allocates a machine and leaves its power unmanaged, so Fleet never
// forces a freshly installed server off; installing an OS is a separate
// Installation, asked for on the machine's page.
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
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureMachines.create(machine);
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
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureMachines.release(name);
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
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureMachines.setPower(name, state);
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
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureMachines.restart(name, request);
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

// ---- Installing an operating system ----

export async function fetchInstalls(projectId: string, signal?: AbortSignal): Promise<Install[]> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureInstalls.list().map(toInstall);
  return (await listAll<Installation>(projectId, INSTALLATIONS_PATH, signal)).map(toInstall);
}

/**
 * Every Installation in the project. They carry no label for their Machine, so
 * the page picks out its own. Read faster while one of `machineName`'s changes.
 */
export function useInstalls(
  projectId: string | undefined,
  machineName: string | undefined
): UseQueryResult<Install[], ApiError> {
  const queryClient = useQueryClient();
  return useQuery({
    queryKey: installsKey(projectId),
    enabled: !!projectId && !!machineName,
    queryFn: ({ signal }) => fetchInstalls(projectId as string, signal),
    refetchInterval: ({ state: { data } }) => {
      const machine = queryClient.getQueryData<MachineDetail>(machineKey(projectId, machineName));
      const changing = !!machine && !!data && installsChanging(machine, data);
      return pollInterval(changing ? SETTLING_INTERVAL_MS : REFETCH_INTERVAL_MS, pagesOf(data));
    },
    ...MACHINE_QUERY,
  });
}

/** The list's installs keep the base interval, by page; a 403 stops them. */
export const projectInstallsInterval = (data: Install[] | undefined, error: unknown): number | false =>
  error instanceof ApiError && error.status === 403 ? false : pollInterval(REFETCH_INTERVAL_MS, pagesOf(data));

/**
 * Every Installation in the project, for the Machines list. Its own key, so it
 * keeps its own interval beside a Machine page's read; an install's change
 * invalidates both. A 403 is an answer, so the list stops asking.
 */
export function useProjectInstalls(projectId: string | undefined): UseQueryResult<Install[], ApiError> {
  return useQuery({
    queryKey: [...installsKey(projectId), 'list'],
    enabled: !!projectId,
    queryFn: ({ signal }) => fetchInstalls(projectId as string, signal),
    refetchInterval: ({ state: { data, error } }) => projectInstallsInterval(data, error),
    ...MACHINE_QUERY,
  });
}

export async function fetchImages(projectId: string, signal?: AbortSignal): Promise<OsImage[]> {
  if (USE_FIXTURES) return (await import('./install-fixtures')).fixtureImages(projectId).map(toImage);
  return (await listAll<MachineImage>(projectId, IMAGES_PATH, signal)).map(toImage);
}

export function useImages(projectId: string | undefined): UseQueryResult<OsImage[], ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'images', projectId],
    enabled: !!projectId,
    queryFn: ({ signal }) => fetchImages(projectId as string, signal),
    refetchInterval: ({ state: { data } }) => pollInterval(REFETCH_INTERVAL_MS, pagesOf(data)),
    retry: false,
  });
}

export interface CreateInstallInput {
  /** Chosen when the dialog opens, so a second click or a retry after a lost answer finds the first request. */
  name: string;
  machineName: string;
  image: string;
  keys: string[];
  /** As the page showed it when the dialog opened, never read again at submit. */
  predecessor: ExpectedPredecessor;
}

// The letters Kubernetes uses for generateName, which spell no words.
const NAME_LETTERS = 'bcdfghjklmnpqrstvwxz2456789';

/** A new Installation name: the Machine's, cut to fit, and five random letters. */
export function newInstallName(machineName: string): string {
  const random = [...crypto.getRandomValues(new Uint8Array(5))].map((n) => NAME_LETTERS[n % NAME_LETTERS.length]).join('');
  return `${machineName.slice(0, 63 - 6).replace(/[-.]+$/, '')}-${random}`;
}

export function toRawInstallation(input: CreateInstallInput): NewInstallation {
  return {
    apiVersion: 'metal.datumapis.com/v1alpha1',
    kind: 'Installation',
    metadata: { name: input.name, namespace: MACHINE_NAMESPACE },
    spec: {
      machineRef: { name: input.machineName },
      imageRef: { name: input.image },
      // The CRD refuses either one without the other.
      ...(input.keys.length > 0 && { bootstrapConfigRef: { name: SSH_KEYS_BOOTSTRAP }, sshAuthorizedKeys: input.keys }),
      expectedPredecessor: input.predecessor,
    },
  };
}

/** Whether an Installation found under the request's name is that request. */
export function sameRequest(found: Installation, input: CreateInstallInput): boolean {
  const { spec } = found;
  const keys = spec.sshAuthorizedKeys ?? [];
  return (
    spec.machineRef.name === input.machineName &&
    spec.imageRef.name === input.image &&
    samePredecessor(spec.expectedPredecessor, input.predecessor) &&
    keys.length === input.keys.length &&
    keys.every((key, index) => key === input.keys[index])
  );
}

// What the API's refusals of an Installation's keys mean. The one for a bad
// key also speaks of a private key, so the private key comes first.
const INSTALL_REFUSALS: [RegExp, string][] = [
  [/holds a private key/i, INSTALL_WORDS.errors.privateKey],
  [/sshAuthorizedKeys(: Too many| has \d+ entries)/i, INSTALL_WORDS.errors.tooManyKeys],
  [/sshAuthorizedKeys(\[\d+\]: Too long| has \d+ characters)/i, INSTALL_WORDS.errors.keyTooLong],
  [/Give one SSH public key|Entry \d+ of spec\.sshAuthorizedKeys/i, INSTALL_WORDS.errors.invalidKey],
];

/**
 * A failed create, in our words only. The API's text can repeat a key that was
 * sent, and the host portal's query client keeps the error and may log it.
 */
function installError(error: unknown): ApiError {
  const errors = INSTALL_WORDS.errors;
  // Without an answer from the API the request may have been carried out.
  if (!(error instanceof ApiError) || error.status >= 500) {
    return new ApiError(error instanceof ApiError ? error.status : 0, errors.unconfirmed);
  }
  const { status, message } = error;
  // Fleet's admission webhook refuses a key with a 403 too.
  const known = [400, 403, 422].includes(status) ? INSTALL_REFUSALS.find(([text]) => text.test(message)) : undefined;
  return new ApiError(status, known?.[1] ?? (status === 403 ? errors.forbidden : errors.refused));
}

/** The Installation of this name, or undefined when there is none. */
async function getInstallation(projectId: string, name: string): Promise<Installation | undefined> {
  if (USE_FIXTURES) return (await import('./fixtures')).fixtureInstalls.get(name);
  try {
    return await proxyFetch<Installation>(projectId, `${INSTALLATIONS_PATH}/${encodeURIComponent(name)}`);
  } catch (error) {
    if (error instanceof ApiError && error.status === 404) return undefined;
    throw error;
  }
}

/**
 * The request's name is taken: by this same request, sent before, whose
 * answer was lost or which a second click sent again, or by another.
 */
async function alreadyCreated(projectId: string, input: CreateInstallInput): Promise<void> {
  const found = await getInstallation(projectId, input.name).catch(() => {
    throw new ApiError(0, INSTALL_WORDS.errors.unconfirmed);
  });
  if (found && sameRequest(found, input)) return;
  throw new ApiError(409, found ? INSTALL_WORDS.errors.nameTaken : INSTALL_WORDS.errors.unconfirmed);
}

// Strict, so an API that does not know a key field refuses the request. By
// default it would drop the keys, and Fleet would erase the disk and install a
// system no one can sign in to. With keys the request is tried first as a dry
// run, as the command line does, so the admission webhook checks them before
// anything is stored.
export async function createInstall(projectId: string, input: CreateInstallInput): Promise<void> {
  const installation = toRawInstallation(input);
  if (USE_FIXTURES) {
    const store = (await import('./fixtures')).fixtureInstalls;
    if (store.get(input.name)) return alreadyCreated(projectId, input);
    return store.create(installation);
  }
  const post = (query: string) => proxyFetch<unknown>(projectId, `${INSTALLATIONS_PATH}?${query}`, { method: 'POST', body: installation });
  try {
    if (input.keys.length > 0) await post('dryRun=All&fieldValidation=Strict');
    await post('fieldValidation=Strict');
  } catch (error) {
    if (error instanceof ApiError && error.status === 409) return alreadyCreated(projectId, input);
    throw installError(error);
  }
}

function refreshInstalls(queryClient: QueryClient, projectId: string | undefined): void {
  void queryClient.invalidateQueries({ queryKey: installsKey(projectId) });
  refreshMachines(queryClient, projectId);
}

/** Reads the project's installs from the API now, never from the cache, and shows the page what it found. */
export function useReadInstalls(projectId: string | undefined): () => Promise<Install[]> {
  const queryClient = useQueryClient();
  return async () => {
    const installs = await fetchInstalls(projectId as string);
    queryClient.setQueryData(installsKey(projectId), installs);
    return installs;
  };
}

// The write reads again whatever the answer was: a request that failed on the
// way back may have been carried out.
export function useCreateInstall(projectId: string | undefined): UseMutationResult<void, ApiError, CreateInstallInput> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input) => createInstall(projectId as string, input),
    onSettled: () => refreshInstalls(queryClient, projectId),
  });
}
