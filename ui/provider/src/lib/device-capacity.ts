// A Device's capacity and usage, for the inventory pages: whether the server
// is sellable, its pool, who it is reserved for, which Machine holds it and
// which offerings sell it; or, when it is not capacity yet, what is missing to
// register it. The reads are the Capacity and Offerings tabs' own (same
// fetchers and query keys), so the pages share one cache.

import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { CAPACITY_TONE_BADGE, type BadgeType } from '../components/status-badge';
import type { MachineCapacity, MachineOffering } from '../types';
import { type ApiError, PLUGIN_ID, PROVIDER_PROJECT, fetchMachineCapacities, fetchMachineOfferings } from './api';
import { HEALTH_LABEL, STAGE_LABEL, STAGE_ORDER, indexServerStatuses, missingFrom, serverState, summaryForDevice, fetchServerStatuses, useSummaryClock, SERVER_STATUS_QUERY_KEY, type MissingSummary, type ServerHealth, type ServerStage, type ServerStateView, type ServerStatusIndex } from './server-status';
import { ineligibleReason, isServer } from './capacity-registration';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { useInventoryRead } from './inventory-read';
import { allocationRecords, withBinding } from './reservation';
import { inOfferingPool } from './offerings';
import { readFailure } from './failure';

export { isServer, readFailure };

const REFETCH_INTERVAL_MS = 10_000;

/** A server's stage from Fleet's summary on the Servers page, Unknown without one, or a server no MachineCapacity names. */
export type UsageKey = ServerStage | 'unknown' | 'not-capacity';

export interface Usage {
  key: UsageKey;
  label: string;
  tone: BadgeType;
  /** Why, in one plain sentence. */
  reason?: string;
  /** What staff do about it. */
  next?: string;
  /** Fleet's health for the server, when it is capacity. */
  health?: ServerHealth;
  /** Fleet's summary, when the server is capacity: the Servers page's own badge. */
  state?: ServerStateView;
}

/** A capacity's usage on the inventory pages: Fleet's summary, as the Servers page shows it. */
export function capacityUsage(state: ServerStateView): Usage {
  return { key: state.stage ?? 'unknown', label: state.stage ? state.stageLabel : state.label, tone: CAPACITY_TONE_BADGE[state.tone], reason: state.reason, next: state.next, health: state.health, state };
}

/** The badge is short, as it repeats down the Devices list; its popover says it in full, with why. */
export const NOT_CAPACITY: Usage = { key: 'not-capacity', label: 'No sale record', tone: 'muted', reason: 'No sale record, so it cannot be sold.' };

/** A server that is not capacity, with what stands between it and registration. */
export function notCapacity(steps: RegistrationStep[]): Usage {
  return steps.length
    ? { ...NOT_CAPACITY, reason: `No sale record, so it cannot be sold. Before it can be registered: ${steps.map(step => step.todo.toLowerCase()).join('; ')}.`, next: steps[0].todo }
    : { ...NOT_CAPACITY, next: 'Register server' };
}

/** Usage the list filter asks for: every server, a health, a stage, or not capacity. */
export type UsageFilter = 'servers' | 'needs-action' | 'health-unknown' | UsageKey;

export const USAGE_FILTERS: { value: UsageFilter; label: string }[] = [
  { value: 'servers', label: 'All servers' },
  { value: 'needs-action', label: HEALTH_LABEL.NeedsAction },
  { value: 'health-unknown', label: `${HEALTH_LABEL.Unknown} health` },
  ...STAGE_ORDER.map(key => ({ value: key, label: STAGE_LABEL[key] })),
  { value: 'not-capacity', label: 'No sale record' },
];

export function matchesUsage(usage: Usage | undefined, filter: string): boolean {
  if (!filter) return true;
  if (!usage) return false;
  if (filter === 'servers') return true;
  if (filter === 'needs-action') return usage.health === 'NeedsAction';
  if (filter === 'health-unknown') return usage.health === 'Unknown';
  return usage.key === filter;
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
  /** Fleet's summaries by Device, and why one is missing when it is. */
  summaries?: ServerStatusIndex;
  summariesMissing?: MissingSummary;
  /** The time summaries are judged against (useSummaryClock). */
  summariesNow?: number;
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

/**
 * The offerings that sell this capacity: their capacity selector selects it
 * (its namespace and every label requirement), and a reserved-only one only
 * while the server is reserved, as it sells the server to that project alone.
 */
export function offeringsFor(capacity: Pick<MachineCapacity, 'namespace' | 'pool' | 'labels' | 'reservedFor' | 'reservedForRef'>, offerings: MachineOffering[]): MachineOffering[] {
  if (!capacity.pool) return [];
  const reserved = !!(capacity.reservedFor || capacity.reservedForRef);
  return offerings.filter(offering => inOfferingPool(capacity, offering) && (!offering.reservedOnly || reserved));
}

export function useInventoryCapacities(enabled: boolean) {
  const readCapacities = useInventoryRead(fetchMachineCapacities);
  return useQuery<MachineCapacity[], ApiError>({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], queryFn: readCapacities, enabled, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
}

/**
 * Capacity, allocations and offerings for the inventory pages. A denied or
 * failed capacity read is reported, never thrown: the inventory page renders
 * without it.
 */
export function useDeviceCapacity(enabled: boolean): DeviceCapacityRead {
  const capacities = useInventoryCapacities(enabled);
  const readAllocations = useInventoryRead(allocationRecords);
  const readOfferings = useInventoryRead(fetchMachineOfferings);
  const readSummaries = useInventoryRead(fetchServerStatuses);
  const backed = enabled && !!capacities.data?.some(capacity => capacity.namespace === INVENTORY_NAMESPACE);
  const allocations = useQuery({ queryKey: [PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], queryFn: readAllocations, enabled: backed, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
  const offerings = useQuery<MachineOffering[], ApiError>({ queryKey: [PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], queryFn: readOfferings, enabled: backed, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
  const summaries = useQuery({ queryKey: SERVER_STATUS_QUERY_KEY, queryFn: readSummaries, enabled: backed, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
  const summaryIndex = useMemo(() => indexServerStatuses(summaries.data), [summaries.data]);
  const now = useSummaryClock();
  const data = capacities.data;
  const bindings = allocations.data;
  const byDevice = useMemo(() => data && capacitiesByDevice(data, bindings), [data, bindings]);
  return {
    byDevice,
    offerings: offerings.data,
    error: capacities.error,
    offeringsError: offerings.error,
    summaries: summaryIndex,
    summariesMissing: missingFrom(summaries),
    summariesNow: now,
    pending: enabled && capacities.isPending,
    refetch: () => void capacities.refetch(),
  };
}

/** What the inventory pages show for one Device's capacity. Undefined for a non-server. */
export type DeviceUsage =
  | { kind: 'pending' }
  | { kind: 'unreadable'; denied: boolean; reason: string }
  | { kind: 'capacity'; capacity: MachineCapacity; usage: Usage }
  | { kind: 'none'; usage: Usage; steps: RegistrationStep[] };

/** The models of the listed Devices that have a management controller: a Device of one of them is a server too. */
const serverModels = new WeakMap<Device[], Set<string>>();
const modelKey = (device: Device) => device.spec.deviceTypeRef?.name ? `type:${device.spec.deviceTypeRef.name}` : `model:${device.spec.identity.manufacturer ?? ''}/${device.spec.identity.model ?? ''}`;

/** A port or faceplate bank named for a server's management controller. Switch and router management ports (mgmt, fxp0) are not. */
const BMC_PORT = /^(ipmi|bmc|idrac|ilo|xcc|imm)/i;

/**
 * Whether a hardware model carries a server management controller: a
 * component or faceplate bank named IPMI, BMC, iDRAC, iLO or XCC. Imported
 * models (NetBox) record the IPMI port long before anyone records the BMC
 * address, so this is what marks a Device of that model as a server.
 */
export function modelHasBmcPort(model: Pick<PhysicalRecord, 'spec'> | undefined): boolean {
  if (!model) return false;
  return !!model.spec.componentTemplates?.some(template => BMC_PORT.test(template.name ?? '') || BMC_PORT.test(template.layout?.bank ?? ''))
    || !!model.spec.faceplate?.banks?.some(bank => BMC_PORT.test(bank.id));
}

/**
 * Whether the Device is a server whose BMC is not recorded yet: its model
 * has a server management port (modelHasBmcPort, when `types` holds the
 * hardware models read), or another listed Device of its model has a
 * management controller recorded.
 */
export function sameModelAsServer(device: Device, listed: Device[], types?: readonly PhysicalRecord[]): boolean {
  const typeName = device.spec.deviceTypeRef?.name;
  if (typeName && types && modelHasBmcPort(types.find(type => type.kind === 'DeviceType' && type.metadata.name === typeName && type.metadata.namespace === device.metadata.namespace))) return true;
  let models = serverModels.get(listed);
  if (!models) {
    models = new Set(listed.filter(other => isServer(other)).map(modelKey));
    serverModels.set(listed, models);
  }
  return !!(device.spec.deviceTypeRef?.name || device.spec.identity.model) && models.has(modelKey(device));
}

const NO_BMC: RegistrationStep = { todo: 'Record its BMC endpoint', reason: 'Fleet qualifies a server and checks its health through its management controller.' };

/** What stands between a server Device and registration: its BMC address first, when none is recorded, then the registration check's steps. */
export function serverRegistrationSteps(device: Device, listed: Device[] = []): RegistrationStep[] {
  return isServer(device) ? registrationSteps(device, listed) : [NO_BMC, ...registrationSteps(device, listed)];
}

export function deviceUsage(device: Device, read: Pick<DeviceCapacityRead, 'byDevice' | 'error' | 'pending' | 'summaries' | 'summariesMissing' | 'summariesNow'>, listed: Device[] = [], context: { projectLabel?: (project: string) => string; types?: readonly PhysicalRecord[] } = {}): DeviceUsage | undefined {
  const capacities = device.metadata.namespace === INVENTORY_NAMESPACE ? read.byDevice?.get(device.metadata.name) ?? [] : [];
  // A Device of a server's model without a management controller recorded is a server that cannot be registered yet.
  const noBmc = !isServer(device, capacities.length > 0) && sameModelAsServer(device, listed, context.types);
  if (!isServer(device, capacities.length > 0) && !noBmc) return undefined;
  if (read.error) return { kind: 'unreadable', ...readFailure(read.error) };
  if (!read.byDevice) return { kind: 'pending' };
  if (!capacities.length) {
    const steps = serverRegistrationSteps(device, listed);
    return { kind: 'none', usage: notCapacity(steps), steps };
  }
  // Admission allows one capacity per Device; Fleet's summary says when more than one names it.
  const [capacity] = capacities;
  const summary = read.summaries && summaryForDevice(read.summaries, device);
  return { kind: 'capacity', capacity, usage: capacityUsage(serverState(summary, { missing: read.summariesMissing ?? 'pending', projectLabel: context.projectLabel, now: read.summariesNow })) };
}

/** The usage the list's badge and filter use: undefined for a non-server, or while unread. */
export function usageOf(entry: DeviceUsage | undefined): Usage | undefined {
  return entry?.kind === 'capacity' || entry?.kind === 'none' ? entry.usage : undefined;
}
