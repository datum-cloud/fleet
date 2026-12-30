// Staff wipe of a free server: why the Server page's Wipe is unavailable, the
// DeviceWipeRequest it creates, and how a request reads. The release
// controller decides the request from live reads (internal/allocation/
// wiperequest.go) and refuses one for a server that is not free; the page
// repeats only what custody and the Device show, and leaves allocations,
// adoption and the drive proofs to it. See "Server page: Wipe" in
// docs/development/staff-inventory-ui.md.
import { useQuery } from '@tanstack/react-query';
import { LABEL_DEVICE_UID, type Device, type DeviceCustody, type DeviceWipeRequest, type List } from '../../../shared/fleet-api';
import { WIPE_WORDS as W } from '../../../shared/wording';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, proxyFetch } from './api';
import type { Tone } from './device-discovery';
import type { Caller } from './device-power';
import { runsExternalWorkload } from './external-workload';
import { InventoryValidationError } from './inventory-hardware';
import { PERMISSION_QUERY_KEY, selfSubjectAllowed } from './inventory-management';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import type { InventoryOperation } from './inventory-operation';
import { useInventoryRead } from './inventory-read';
import type { ServerStateView } from './server-status';

const fixtures = import.meta.env.VITE_FLEET_FIXTURES === 'true';
export const WIPE_REQUESTS = `/apis/fleet.datumapis.com/v1alpha1/namespaces/${INVENTORY_NAMESPACE}/devicewiperequests`;
/** The reason's limit in the CRD, in characters. */
const REASON_MAX = 512;

const ENDED = ['Succeeded', 'Failed', 'Cancelled'];
export const wipeRunning = (request: DeviceWipeRequest) => !ENDED.includes(request.status?.phase ?? 'Pending');

export interface WipeContext {
  custody?: DeviceCustody | null;
  /** Set when custody could not be read; null custody means none exists. */
  custodyError?: ApiError | null;
  requests?: DeviceWipeRequest[];
}

/**
 * Why staff cannot wipe this server now, or undefined when Wipe is
 * available. The first reason wins, in the order the release controller
 * checks: the Device, then custody, then this page's own requests.
 */
export function wipeBlock(device: Device, { custody, custodyError, requests = [] }: WipeContext): string | undefined {
  const lifecycle = device.spec.lifecycle;
  if (lifecycle && lifecycle !== 'Active') return W.blocked.notActive(lifecycle);
  if (runsExternalWorkload(device)) return W.blocked.externalWorkload;
  if (!device.spec.identity.systemUUID) return W.blocked.noUUID;
  if (custodyError) return custodyError.status === 403 ? W.blocked.custodyDenied : W.blocked.custodyFailed;
  if (custody === undefined) return W.blocked.checkingCustody;
  if (custody === null) return W.blocked.noCustody;
  const { holder, activeOperation } = custody.spec;
  const held = holderBlock(holder.type === 'Release' ? 'releasing' : holder.type === 'Allocation' ? 'allocated' : holder.type === 'Retired' ? 'retired' : holder.type === 'None' ? 'free' : 'held', !!activeOperation, activeOperation?.kind);
  if (held) return held;
  const pending = requests.find(wipeRunning);
  if (pending) return W.blocked.requested(pending.metadata.name);
  return undefined;
}

type Holder = 'free' | 'allocated' | 'releasing' | 'retired' | 'held';

/** Who holds the server and what runs on it, as both the Server page (custody) and the Servers row (its summary) know it. */
function holderBlock(holder: Holder, running: boolean, kind?: string): string | undefined {
  if (holder === 'releasing') return W.blocked.releasing;
  if (holder === 'allocated') return W.blocked.allocated;
  if (holder === 'retired') return W.blocked.retired;
  if (running) return W.blocked.running(kind);
  if (holder === 'held') return W.blocked.held;
  return undefined;
}

/**
 * Why a Servers row's Wipe is disabled, from what the row already read: the
 * server's summary and whether a Machine is bound. The dialog then checks
 * the Device, custody and wipe requests as the Server page does
 * (wipeBlock), so a reason the row cannot see still blocks the send.
 */
export function wipeRowBlock(state: Pick<ServerStateView, 'stage' | 'heldBy' | 'operation' | 'operationKind'>, { machine }: { machine?: boolean } = {}): string | undefined {
  const { heldBy, operation } = state;
  const holder: Holder = heldBy === 'Release' || state.stage === 'Releasing' ? 'releasing'
    : heldBy === 'Customer' || state.stage === 'InUse' || machine ? 'allocated'
    : heldBy === 'Retired' || state.stage === 'Retired' ? 'retired'
    : heldBy === 'Service' ? 'held' : 'free';
  return holderBlock(holder, !!operation, state.operationKind);
}

/**
 * The DeviceWipeRequest: a generated name, the Device's UID as the
 * device-uid label, the caller as creator, the Device by name, the reason as
 * the service request, and the recorded system UUID in lowercase. Only the
 * reason is typed by hand.
 */
export function wipeRequest(device: Device, reason: string, caller: Caller) {
  const trimmed = reason.trim();
  const length = [...trimmed].length;
  if (!length || length > REASON_MAX) throw new InventoryValidationError(422, 'A reason is required (at most 512 characters).');
  const uuid = device.spec.identity.systemUUID;
  // The release controller refuses a request whose device-uid label is not the Device's UID.
  if (!device.metadata.uid || !uuid) throw new ApiError(409, 'The Device has no UID to label the request with, or no system UUID on record.');
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'DeviceWipeRequest',
    metadata: { generateName: `${device.metadata.name.slice(0, 50).replace(/[.-]+$/, '')}-wipe-`, namespace: INVENTORY_NAMESPACE, labels: { [LABEL_DEVICE_UID]: device.metadata.uid } },
    spec: {
      // The creator webhook compares the uid too, and wants none when the caller has none.
      creator: { username: caller.username, ...(caller.uid && { uid: caller.uid }) },
      deviceRef: { name: device.metadata.name },
      authority: { serviceRequest: { reason: trimmed } },
      expectedSystemUUID: uuid.toLowerCase(),
    },
  };
}

// ---- How a request reads ----

export interface WipeOutcome {
  label: string;
  tone: Tone | 'progress';
  /** The reason and message, then each wipe: the tooltip and accessible text. */
  reason?: string;
}

/**
 * The phase as a word, with its tone. A Failed request that never recorded an
 * acceptance was refused before anything ran; one that did reads Failed.
 */
export const wipeOutcome = (request: DeviceWipeRequest): WipeOutcome => requestOutcome(request.status, W.phases);

type Phases = Record<'Succeeded' | 'Failed' | 'Refused' | 'Expired' | 'Cancelled', string>;

/** wipeOutcome for either staff request that wipes a server, in its own words. */
export function requestOutcome(status: { phase?: string; reason?: string; message?: string; acceptance?: unknown; wipes?: { step: number; phase?: string; reason?: string }[] } = {}, words: Phases): WipeOutcome {
  const phase = status.phase ?? 'Pending';
  const wipes = (status.wipes ?? []).map(wipe => [W.wipe(wipe.step, wipe.phase ?? 'Pending'), wipe.reason].filter(Boolean).join(': '));
  const reason = [[status.reason, status.message].filter(Boolean).join(' · '), ...wipes].filter(Boolean).join('\n') || undefined;
  switch (phase) {
    case 'Succeeded': return { label: words.Succeeded, tone: undefined, reason };
    case 'Failed': return { label: status.acceptance ? words.Failed : words.Refused, tone: 'danger', reason };
    case 'Cancelled': return { label: status.reason === 'Expired' ? words.Expired : words.Cancelled, tone: 'warning', reason };
    default: return { label: (words as Record<string, string>)[phase] ?? phase, tone: 'progress', reason };
  }
}

type StaffRequest = Pick<DeviceWipeRequest, 'metadata'> & { spec: Pick<DeviceWipeRequest['spec'], 'deviceRef'> };

/** Newest first. */
export const byNewest = (left: StaffRequest, right: StaffRequest) =>
  (right.metadata.creationTimestamp ?? '').localeCompare(left.metadata.creationTimestamp ?? '') || right.metadata.name.localeCompare(left.metadata.name);

/** A request for this Device incarnation: its name, and its device-uid label. */
export const isFor = (device: Device) => (request: StaffRequest) =>
  request.spec.deviceRef.name === device.metadata.name && !!device.metadata.uid && request.metadata.labels?.[LABEL_DEVICE_UID] === device.metadata.uid;

// ---- Reads and the one write ----

/** In fixture builds, requests created on the page stay in memory; nothing is sent. */
const fixtureCreated: DeviceWipeRequest[] = [];

export async function fetchWipeRequests(device: Device): Promise<DeviceWipeRequest[]> {
  if (fixtures) {
    const { fixtureWipeRequests } = await import('./wipe-fixtures');
    return [...fixtureCreated, ...fixtureWipeRequests].filter(isFor(device)).sort(byNewest);
  }
  return listFor<DeviceWipeRequest>(WIPE_REQUESTS, device, 'Wipe request');
}

/** Every request of one kind for this Device incarnation, newest first. */
export async function listFor<T extends StaffRequest>(path: string, device: Device, what: string): Promise<T[]> {
  // The device-uid label selects this Device incarnation's requests; the name is checked here.
  const selector = `labelSelector=${encodeURIComponent(`${LABEL_DEVICE_UID}=${device.metadata.uid ?? ''}`)}`;
  const items: T[] = [];
  const seen = new Set<string>();
  let continuation = '';
  do {
    const page = await proxyFetch<List<T> & { metadata?: { continue?: string } }>(PROVIDER_PROJECT, `${path}?${selector}&limit=500${continuation ? `&continue=${encodeURIComponent(continuation)}` : ''}`);
    items.push(...(page.items ?? []));
    continuation = page.metadata?.continue ?? '';
    if (continuation && seen.has(continuation)) throw new ApiError(502, `${what} pagination repeated`);
    seen.add(continuation);
  } while (continuation);
  return items.filter(isFor(device)).sort(byNewest);
}

/** Whether the caller may create DeviceWipeRequests: the staff wipe request operator role. */
export async function wipePermission(): Promise<boolean> {
  if (fixtures) return true;
  return selfSubjectAllowed({ group: 'fleet.datumapis.com', version: 'v1alpha1', resource: 'devicewiperequests', namespace: INVENTORY_NAMESPACE, verb: 'create' });
}

/**
 * Creates the request once. The name is generated, so a retried POST would
 * be a second request: a caller that cannot confirm the outcome must not
 * send it again.
 */
export async function createWipeRequest(device: Device, reason: string, caller: Caller, operation: InventoryOperation): Promise<DeviceWipeRequest> {
  operation.assertCurrent();
  const body = wipeRequest(device, reason, caller);
  if (!await wipePermission()) throw new ApiError(403, 'Wipe request permission is not available.');
  await operation.settle();
  operation.dispatch();
  if (fixtures) {
    const created: DeviceWipeRequest = { ...body, metadata: { ...body.metadata, name: `${body.metadata.generateName}${Math.random().toString(36).slice(2, 7)}`, uid: crypto.randomUUID(), creationTimestamp: new Date().toISOString() }, status: { phase: 'Pending' } };
    fixtureCreated.unshift(created);
    return created;
  }
  const created = await proxyFetch<DeviceWipeRequest>(PROVIDER_PROJECT, WIPE_REQUESTS, { method: 'POST', body }).catch(error => { operation.assertCurrent(); throw error; });
  operation.assertCurrent();
  if (!created?.metadata?.uid) throw new Error('The create outcome could not be confirmed.');
  return created;
}

// ---- Queries ----

export const WIPE_QUERY_KEY = [PLUGIN_ID, 'device-wipe', PROVIDER_PROJECT, INVENTORY_NAMESPACE] as const;
const IDLE_MS = 10_000;
const RUNNING_MS = 5_000;

export function useWipeRequests(device: Device | undefined, enabled = true) {
  const read = useInventoryRead(() => fetchWipeRequests(device!));
  return useQuery<DeviceWipeRequest[], ApiError>({
    queryKey: [...WIPE_QUERY_KEY, 'requests', device?.metadata.name, device?.metadata.uid],
    queryFn: read, enabled: enabled && !!device, retry: false,
    refetchInterval: query => query.state.data?.some(wipeRunning) ? RUNNING_MS : IDLE_MS,
  });
}

/** Checked once and reused like the inventory permissions, so Refresh inventory checks again. */
export function useWipePermission(enabled: boolean) {
  const read = useInventoryRead(wipePermission);
  return useQuery({ queryKey: [...PERMISSION_QUERY_KEY, 'DeviceWipeRequest', INVENTORY_NAMESPACE, 'create'], queryFn: read, enabled, retry: false, gcTime: 600_000, staleTime: 600_000 });
}
