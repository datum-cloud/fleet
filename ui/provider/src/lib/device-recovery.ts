// Staff recovery of a server whose release stopped: why the Server page's
// Recover is unavailable, and the DeviceReleaseRecovery it creates. Fleet's
// summary says when a recovery is the next step (recoveryIsNext), and the
// release controller decides the recovery from live reads
// (internal/allocation/recovery.go). This page only names the custody and the
// allocation that staff saw, so Fleet refuses it when either changed since.
// See "Server page: Recover" in docs/development/staff-inventory-ui.md.
import { useQuery } from '@tanstack/react-query';
import { LABEL_ALLOCATION_UID, LABEL_DEVICE_UID, type CustodyHolderType, type Device, type DeviceCustody, type DeviceReleaseRecovery } from '../../../shared/fleet-api';
import { RECOVER_WORDS as W } from '../../../shared/wording';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, proxyFetch } from './api';
import type { Caller } from './device-power';
import { byNewest, isFor, listFor, requestOutcome } from './device-wipe';
import { runsExternalWorkload } from './external-workload';
import { InventoryValidationError } from './inventory-hardware';
import { PERMISSION_QUERY_KEY, selfSubjectAllowed } from './inventory-management';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import type { InventoryOperation } from './inventory-operation';
import { useInventoryRead } from './inventory-read';
import { allocationRecords, bindingPhase, type AllocationRecord } from './reservation';

const fixtures = import.meta.env.VITE_FLEET_FIXTURES === 'true';
export const RECOVERIES = `/apis/fleet.datumapis.com/v1alpha1/namespaces/${INVENTORY_NAMESPACE}/devicereleaserecoveries`;
/** The reason's limit in the CRD, in characters. */
const REASON_MAX = 512;

const ENDED = ['Succeeded', 'Failed', 'Cancelled'];
export const recoveryRunning = (recovery: DeviceReleaseRecovery) => !ENDED.includes(recovery.status?.phase ?? 'Pending');
export const recoveryOutcome = (recovery: DeviceReleaseRecovery) => requestOutcome(recovery.status, W.phases);

/** The custody and allocation a recovery names, as this page read them. */
export interface RecoveryTarget {
  allocation: string;
  /** Unset when the allocation is gone or could not be read: the holder and fence then pin it alone. */
  allocationUID?: string;
  holder: CustodyHolderType;
  fence: number;
}

export interface RecoveryContext {
  custody?: DeviceCustody | null;
  /** Set when custody could not be read; null custody means none exists. */
  custodyError?: ApiError | null;
  allocations?: AllocationRecord[];
  allocationsError?: unknown;
  recoveries?: DeviceReleaseRecovery[];
}

/**
 * What a recovery of this server names, or why staff cannot ask for one now.
 * Custody names the allocation; when custody lost it, the one Active
 * allocation of this Device incarnation is meant.
 */
export function recoveryTarget(device: Device, { custody, custodyError, allocations, allocationsError, recoveries = [] }: RecoveryContext): { target?: RecoveryTarget; block?: string } {
  if (runsExternalWorkload(device)) return { block: W.blocked.externalWorkload };
  if (!device.spec.identity.systemUUID) return { block: W.blocked.noUUID };
  if (custodyError) return { block: custodyError.status === 403 ? W.blocked.custodyDenied : W.blocked.custodyFailed };
  if (custody === undefined) return { block: W.blocked.checkingCustody };
  if (custody === null) return { block: W.blocked.noCustody };
  const { holder, activeOperation, fence } = custody.spec;
  if (holder.type === 'Retired') return { block: W.blocked.retired };
  const pending = recoveries.find(recoveryRunning);
  if (pending) return { block: W.blocked.requested(pending.metadata.name) };
  if (activeOperation) return { block: W.blocked.running(`${activeOperation.kind} ${activeOperation.name}`) };
  if (!allocations && !allocationsError) return { block: W.blocked.checkingAllocation };
  // A list that failed is not used, even when an earlier read is still at hand.
  const listed = allocationsError ? [] : (allocations ?? []).filter(record => record.metadata.namespace === INVENTORY_NAMESPACE);
  let name = holder.allocationRef?.name;
  if (holder.type === 'None' || holder.type === 'Service') {
    if (allocationsError) return { block: W.blocked.allocationsUnreadable };
    const active = listed.filter(record => bindingPhase(record) === 'Active' && record.spec.deviceRef.name === device.metadata.name && !!device.metadata.uid && record.metadata.labels?.[LABEL_DEVICE_UID] === device.metadata.uid);
    name = active.length === 1 ? active[0].metadata.name : undefined;
  }
  if (!name) return { block: W.blocked.noAllocation };
  const allocationUID = listed.find(record => record.metadata.name === name)?.metadata.uid;
  return { target: { allocation: name, ...(allocationUID && { allocationUID }), holder: holder.type, fence } };
}

/**
 * The DeviceReleaseRecovery: a generated name, the Device's and allocation's
 * UIDs as labels, the caller as creator, the reason as the service request,
 * and the system UUID, allocation, holder and fence that staff saw. Only the
 * reason is typed by hand.
 */
export function recoveryRequest(device: Device, target: RecoveryTarget, reason: string, caller: Caller) {
  const trimmed = reason.trim();
  const length = [...trimmed].length;
  if (!length || length > REASON_MAX) throw new InventoryValidationError(422, 'A reason is required (at most 512 characters).');
  const uuid = device.spec.identity.systemUUID;
  // The release controller refuses a recovery whose device-uid label is not the Device's UID.
  if (!device.metadata.uid || !uuid) throw new ApiError(409, 'The Device has no UID to label the request with, or no system UUID on record.');
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'DeviceReleaseRecovery',
    metadata: {
      generateName: `${device.metadata.name.slice(0, 46).replace(/[.-]+$/, '')}-recovery-`,
      namespace: INVENTORY_NAMESPACE,
      labels: { [LABEL_DEVICE_UID]: device.metadata.uid, ...(target.allocationUID && { [LABEL_ALLOCATION_UID]: target.allocationUID }) },
    },
    spec: {
      // The creator webhook compares the uid too, and wants none when the caller has none.
      creator: { username: caller.username, ...(caller.uid && { uid: caller.uid }) },
      deviceRef: { name: device.metadata.name },
      authority: { serviceRequest: { reason: trimmed } },
      expectedSystemUUID: uuid.toLowerCase(),
      allocationRef: { name: target.allocation },
      expectedHolder: target.holder,
      expectedFence: target.fence,
    },
  };
}

// ---- Reads and the one write ----

/** In fixture builds, recoveries created on the page stay in memory; nothing is sent. */
const fixtureCreated: DeviceReleaseRecovery[] = [];

export async function fetchRecoveries(device: Device): Promise<DeviceReleaseRecovery[]> {
  if (fixtures) return fixtureCreated.filter(isFor(device)).sort(byNewest);
  return listFor<DeviceReleaseRecovery>(RECOVERIES, device, 'Recovery');
}

/** Whether the caller may create DeviceReleaseRecoveries: the staff release recovery operator role. */
export async function recoveryPermission(): Promise<boolean> {
  if (fixtures) return true;
  return selfSubjectAllowed({ group: 'fleet.datumapis.com', version: 'v1alpha1', resource: 'devicereleaserecoveries', namespace: INVENTORY_NAMESPACE, verb: 'create' });
}

/**
 * Creates the recovery once. The name is generated, so a retried POST would
 * be a second recovery: a caller that cannot confirm the outcome must not
 * send it again.
 */
export async function createRecovery(device: Device, target: RecoveryTarget, reason: string, caller: Caller, operation: InventoryOperation): Promise<DeviceReleaseRecovery> {
  operation.assertCurrent();
  const body = recoveryRequest(device, target, reason, caller);
  if (!await recoveryPermission()) throw new ApiError(403, 'Release recovery permission is not available.');
  await operation.settle();
  operation.dispatch();
  if (fixtures) {
    const created: DeviceReleaseRecovery = { ...body, metadata: { ...body.metadata, name: `${body.metadata.generateName}${Math.random().toString(36).slice(2, 7)}`, uid: crypto.randomUUID(), creationTimestamp: new Date().toISOString() }, status: { phase: 'Pending' } };
    fixtureCreated.unshift(created);
    return created;
  }
  const created = await proxyFetch<DeviceReleaseRecovery>(PROVIDER_PROJECT, RECOVERIES, { method: 'POST', body }).catch(error => { operation.assertCurrent(); throw error; });
  operation.assertCurrent();
  if (!created?.metadata?.uid) throw new Error('The create outcome could not be confirmed.');
  return created;
}

// ---- Queries ----

export const RECOVERY_QUERY_KEY = [PLUGIN_ID, 'device-recovery', PROVIDER_PROJECT, INVENTORY_NAMESPACE] as const;
const IDLE_MS = 10_000;
const RUNNING_MS = 5_000;

export function useRecoveries(device: Device, enabled: boolean) {
  const read = useInventoryRead(() => fetchRecoveries(device));
  return useQuery<DeviceReleaseRecovery[], ApiError>({
    queryKey: [...RECOVERY_QUERY_KEY, 'recoveries', device.metadata.name, device.metadata.uid],
    queryFn: read, enabled, retry: false,
    refetchInterval: query => query.state.data?.some(recoveryRunning) ? RUNNING_MS : IDLE_MS,
  });
}

/** The provider's allocations, in the cache the Servers and Device pages share (useDeviceCapacity). */
export function useRecoveryAllocations(enabled: boolean) {
  const read = useInventoryRead(allocationRecords);
  return useQuery<AllocationRecord[]>({ queryKey: [PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], queryFn: read, enabled, retry: false, refetchInterval: IDLE_MS });
}

/** Checked once and reused like the inventory permissions, so Refresh inventory checks again. */
export function useRecoveryPermission(enabled: boolean) {
  const read = useInventoryRead(recoveryPermission);
  return useQuery({ queryKey: [...PERMISSION_QUERY_KEY, 'DeviceReleaseRecovery', INVENTORY_NAMESPACE, 'create'], queryFn: read, enabled, retry: false, gcTime: 600_000, staleTime: 600_000 });
}
