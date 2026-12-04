// A Device's capacity and usage, for the inventory pages: whether the server
// is sellable, its pool, who it is reserved for, which Machine holds it and
// which offerings sell it; or, when it is not capacity yet, what is missing to
// register it. The reads are the Capacity and Offerings tabs' own (same
// fetchers and query keys), so the pages share one cache.

import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Device } from '../../../shared/fleet-api';
import type { BadgeType } from '../components/status-badge';
import { capacityState, type ConditionSummary, type MachineCapacity, type MachineOffering } from '../types';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, fetchMachineCapacities, fetchMachineOfferings } from './api';
import { ineligibleReason } from './capacity-registration';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { useInventoryRead } from './inventory-read';
import { allocationRecords, withBinding } from './reservation';

const REFETCH_INTERVAL_MS = 10_000;

export type UsageKey = 'available' | 'in-use' | 'reserved' | 'unhealthy' | 'disabled' | 'unavailable' | 'unknown' | 'not-capacity';

export interface Usage {
  key: UsageKey;
  label: string;
  tone: BadgeType;
  /** The tooltip: the conditions behind the word. */
  reason?: string;
}

const condition = (type: string, summary: ConditionSummary) => `${type} ${summary.state}${summary.reason ? ` (${summary.reason})` : ''}`;

/**
 * The one place a capacity's conditions become a word on the inventory pages.
 * Stream C's shared capacityState() wording replaces this body at merge.
 */
export function capacityUsage(capacity: MachineCapacity): Usage {
  const state = capacityState(capacity);
  const reason = [condition('Prepared', capacity.prepared), condition('Healthy', capacity.healthy), condition('Available', capacity.available)].join(' · ');
  if (state === 'Unhealthy') return { key: 'unhealthy', label: 'Unhealthy', tone: 'danger', reason };
  if (state === 'Allocated' || capacity.machine) return { key: 'in-use', label: 'In use', tone: 'muted', reason };
  if (state === 'Available' && capacity.reservedFor) return { key: 'reserved', label: 'Reserved', tone: 'muted', reason };
  if (state === 'Available') return { key: 'available', label: 'Available', tone: 'success', reason };
  if (state === 'Disabled') return { key: 'disabled', label: 'Disabled', tone: 'muted', reason };
  if (state === 'Unavailable') return { key: 'unavailable', label: 'Unavailable', tone: 'warning', reason };
  return { key: 'unknown', label: 'Unknown', tone: 'warning', reason };
}

export const NOT_CAPACITY: Usage = { key: 'not-capacity', label: 'Not capacity', tone: 'muted', reason: 'No MachineCapacity names this Device' };

/** Usage the list filter asks for. "attention" is any state that needs checking. */
export type UsageFilter = 'servers' | 'available' | 'in-use' | 'reserved' | 'disabled' | 'attention' | 'not-capacity';

export const USAGE_FILTERS: { value: UsageFilter; label: string }[] = [
  { value: 'servers', label: 'All servers' },
  { value: 'available', label: 'Available' },
  { value: 'in-use', label: 'In use' },
  { value: 'reserved', label: 'Reserved' },
  { value: 'disabled', label: 'Disabled' },
  { value: 'attention', label: 'Needs attention' },
  { value: 'not-capacity', label: 'Not capacity' },
];

const ATTENTION: UsageKey[] = ['unhealthy', 'unavailable', 'unknown'];

export function matchesUsage(usage: Usage | undefined, filter: string): boolean {
  if (!filter) return true;
  if (!usage) return false;
  if (filter === 'servers') return true;
  if (filter === 'attention') return ATTENTION.includes(usage.key);
  return usage.key === filter;
}

/**
 * A server, for capacity: a Device that records a BMC endpoint, which Fleet
 * needs to discover, commission and power it, or one that capacity already
 * names. Switches, PDUs and patch panels record neither.
 */
export function isServer(device: Device, capacity?: MachineCapacity): boolean {
  return !!capacity || !!device.spec.bmc?.endpoint;
}

export interface RegistrationStep {
  /** What to do, in a few words. */
  todo: string;
  /** The registration check's own reason: the tooltip. */
  reason: string;
}

const UNSET = 'example-unset';

/**
 * What stops the Device from being registered, as things to do, from the
 * registration form's own check (ineligibleReason). Each reason found is
 * assumed fixed and the check runs again, so every missing step is listed,
 * not just the first. Empty when the Device can be registered.
 */
export function registrationSteps(device: Device, listed: Device[] = []): RegistrationStep[] {
  const steps: RegistrationStep[] = [];
  let current = device;
  for (let guard = 0; guard < 6; guard++) {
    const reason = ineligibleReason(current, listed);
    if (!reason) break;
    const identity = current.spec.identity;
    if (reason.startsWith('Device incarnation')) { steps.push({ todo: 'Reload inventory', reason }); break; }
    if (reason.startsWith('Device is ')) {
      steps.push({ todo: 'Set lifecycle to Active', reason });
      current = { ...current, spec: { ...current.spec, lifecycle: 'Active' } };
    } else if (reason.startsWith('Both serial')) {
      if (!identity.serial?.trim()) steps.push({ todo: 'Record the serial number', reason });
      if (!identity.systemUUID) steps.push({ todo: 'Record the system UUID', reason });
      if (identity.unidentified && identity.serial?.trim() && identity.systemUUID) steps.push({ todo: 'Clear "no hardware identity"', reason });
      current = { ...current, spec: { ...current.spec, identity: { ...identity, unidentified: false, serial: identity.serial?.trim() || `${UNSET}-serial`, systemUUID: identity.systemUUID || `${UNSET}-uuid` } } };
    } else if (reason.startsWith('Placeholder')) {
      steps.push({ todo: 'Replace the placeholder serial or system UUID', reason });
      current = { ...current, spec: { ...current.spec, identity: { ...identity, serial: `${UNSET}-serial`, systemUUID: `${UNSET}-uuid` } } };
    } else {
      steps.push({ todo: reason.startsWith('Conflicting') ? 'Resolve the duplicate hardware identity' : reason, reason });
      break;
    }
  }
  return steps;
}

export interface DeviceCapacityRead {
  /** Capacities in the inventory namespace, by Device name, with their bound Machine. Undefined until read. */
  byDevice?: Map<string, MachineCapacity[]>;
  offerings?: MachineOffering[];
  error?: ApiError | null;
  offeringsError?: ApiError | null;
  pending: boolean;
  refetch: () => void;
}

/** Joins capacity in the inventory namespace to its Device by spec.deviceRef, and each to its bound Machine. */
export function capacitiesByDevice(capacities: MachineCapacity[], allocations?: Parameters<typeof withBinding>[1]): Map<string, MachineCapacity[]> {
  const index = new Map<string, MachineCapacity[]>();
  for (const capacity of capacities) {
    if (capacity.namespace !== INVENTORY_NAMESPACE || !capacity.device) continue;
    index.set(capacity.device, [...(index.get(capacity.device) ?? []), withBinding(capacity, allocations)]);
  }
  return index;
}

/** The offerings whose capacity selector names this capacity's namespace and pool. */
export function offeringsFor(capacity: Pick<MachineCapacity, 'namespace' | 'pool'>, offerings: MachineOffering[]): MachineOffering[] {
  if (!capacity.pool) return [];
  return offerings.filter(offering => offering.capacityNamespace === capacity.namespace && offering.capacityPool === capacity.pool);
}

/**
 * Capacity, allocations and offerings for the inventory pages. A denied or
 * failed capacity read is reported, never thrown: the inventory page renders
 * without it.
 */
export function useDeviceCapacity(enabled: boolean): DeviceCapacityRead {
  const readCapacities = useInventoryRead(fetchMachineCapacities);
  const readAllocations = useInventoryRead(allocationRecords);
  const readOfferings = useInventoryRead(fetchMachineOfferings);
  const capacities = useQuery<MachineCapacity[], ApiError>({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], queryFn: readCapacities, enabled, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
  const backed = enabled && !!capacities.data?.some(capacity => capacity.namespace === INVENTORY_NAMESPACE);
  const allocations = useQuery({ queryKey: [PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], queryFn: readAllocations, enabled: backed, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
  const offerings = useQuery<MachineOffering[], ApiError>({ queryKey: [PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], queryFn: readOfferings, enabled: backed, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
  const data = capacities.data;
  const bindings = allocations.data;
  const byDevice = useMemo(() => data && capacitiesByDevice(data, bindings), [data, bindings]);
  return {
    byDevice,
    offerings: offerings.data,
    error: capacities.error,
    offeringsError: offerings.error,
    pending: enabled && capacities.isPending,
    refetch: () => void capacities.refetch(),
  };
}

/**
 * Why a read failed, in a few words: permission versus failure, with the
 * status. The server's message is never shown: it can carry internal detail.
 */
export function readFailure(error: unknown): { denied: boolean; reason: string } {
  const status = error instanceof ApiError ? error.status : 0;
  if (status === 401 || status === 403) return { denied: true, reason: `Permission denied (${status})` };
  return { denied: false, reason: status ? `Read failed (${status})` : 'Read failed' };
}

/** What the inventory pages show for one Device's capacity. Undefined for a non-server. */
export type DeviceUsage =
  | { kind: 'pending' }
  | { kind: 'unreadable'; denied: boolean; reason: string }
  | { kind: 'capacity'; capacity: MachineCapacity; usage: Usage }
  | { kind: 'none'; usage: Usage; steps: RegistrationStep[] };

export function deviceUsage(device: Device, read: Pick<DeviceCapacityRead, 'byDevice' | 'error' | 'pending'>, listed: Device[] = []): DeviceUsage | undefined {
  const capacities = device.metadata.namespace === INVENTORY_NAMESPACE ? read.byDevice?.get(device.metadata.name) ?? [] : [];
  if (!isServer(device, capacities[0])) return undefined;
  if (read.error) return { kind: 'unreadable', ...readFailure(read.error) };
  if (!read.byDevice) return { kind: 'pending' };
  if (!capacities.length) return { kind: 'none', usage: NOT_CAPACITY, steps: registrationSteps(device, listed) };
  const [capacity] = capacities;
  // Admission allows one capacity per Device; more than one is a record problem, not a state.
  if (capacities.length > 1) return { kind: 'capacity', capacity, usage: { key: 'unknown', label: 'Unknown', tone: 'warning', reason: `${capacities.length} MachineCapacities name this Device: ${capacities.map(item => item.name).join(', ')}` } };
  return { kind: 'capacity', capacity, usage: capacityUsage(capacity) };
}

/** The usage the list's badge and filter use: undefined for a non-server, or while unread. */
export function usageOf(entry: DeviceUsage | undefined): Usage | undefined {
  return entry?.kind === 'capacity' || entry?.kind === 'none' ? entry.usage : undefined;
}
