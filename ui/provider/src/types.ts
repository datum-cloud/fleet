// View model for the capacity list. The wire shape is the shared
// metal.datumapis.com/v1alpha1 MachineCapacity in ui/shared/fleet-api.ts.

import { findCondition, type Condition } from '../../shared/conditions';
import { formatConstraint, summarizeProfile, type ProfileSummary } from '../../shared/profile-summary';
import { displayLabel } from './lib/display-names';
import type {
  AssignmentState,
  LabelSelector,
  List,
  MachineCapacity as RawMachineCapacity,
  MachineOffering as RawMachineOffering,
  MachineOfferingAssignment as RawMachineOfferingAssignment,
  MachineProfile as RawMachineProfile,
} from '../../shared/fleet-api';

export type { AssignmentState, Condition, RawMachineCapacity, RawMachineOffering, RawMachineOfferingAssignment, RawMachineProfile };
export type RawMachineOfferingList = List<RawMachineOffering>;
export type RawMachineOfferingAssignmentList = List<RawMachineOfferingAssignment>;
export type RawMachineCapacityList = List<RawMachineCapacity>;
export type RawMachineProfileList = List<RawMachineProfile>;

export const CAPACITY_POOL_LABEL = 'fleet.datumapis.com/capacity-pool';

export type ConditionState = 'True' | 'False' | 'Unknown';

export interface ConditionSummary {
  state: ConditionState;
  reason?: string;
}

export interface MachineCapacity {
  name: string;
  registrationProtected?: boolean;
  namespace?: string;
  /** The backing Device's record name, in the capacity's namespace. */
  device?: string;
  pool?: string;
  allocationPolicy: string;
  /** The Device incarnation the capacity was registered for. */
  deviceUID?: string;
  /** The project the capacity is reserved for. */
  reservedFor?: string;
  /** The bound Machine's name and namespace, and its project. */
  machine?: string;
  machineNamespace?: string;
  machineProject?: string;
  /** Allocations could not be read, or more than one names this server. */
  bindingUnknown?: boolean;
  cpu?: string;
  memory?: string;
  prepared: ConditionSummary;
  healthy: ConditionSummary;
  available: ConditionSummary;
}

/** A capacity as the table shows it. Labels are for reading; every write, link and key uses the resource names. */
export interface CapacityRow extends MachineCapacity {
  /** From capacityLabel(): the backing Device's display name when it has one. */
  label: string;
  reservedForLabel?: string;
  machineProjectLabel?: string;
}

// An absent condition means Unknown under the status contract.
function summarize(conditions: Condition[], type: string): ConditionSummary {
  const c = findCondition(conditions, type);
  return { state: c?.status ?? 'Unknown', reason: c?.reason };
}

function cpuSummary(cpu: NonNullable<NonNullable<RawMachineCapacity['status']>['hardware']>['cpu']) {
  if (cpu?.cores === undefined) return undefined;
  const threads = cpu.threads !== undefined ? ` / ${cpu.threads} threads` : '';
  const arch = cpu.architecture ? ` · ${cpu.architecture}` : '';
  return `${cpu.cores} cores${threads}${arch}`;
}

export type CapacityState = 'Available' | 'Allocated' | 'Disabled' | 'Unhealthy' | 'Unavailable' | 'Unknown';

/**
 * One word for what an operator scans for. Healthy=False is a problem even on
 * Disabled capacity; Disabled capacity is otherwise expected to be idle.
 * Enabled capacity reads Available only when Fleet reports all three
 * conditions True; anything unreported reads Unknown, never free.
 */
export function capacityState(capacity: Pick<MachineCapacity, 'allocationPolicy' | 'prepared' | 'healthy' | 'available'>): CapacityState {
  const { prepared, healthy, available } = capacity;
  if (healthy.state === 'False') return 'Unhealthy';
  if (capacity.allocationPolicy === 'Disabled') return 'Disabled';
  if (available.state === 'False') return available.reason === 'Allocated' ? 'Allocated' : 'Unavailable';
  if (available.state === 'True' && prepared.state === 'True' && healthy.state === 'True') return 'Available';
  return 'Unknown';
}

export function toMachineCapacity(raw: RawMachineCapacity): MachineCapacity {
  const conditions = raw.status?.conditions ?? [];
  const hw = raw.status?.hardware;
  return {
    name: raw.metadata.name,
    ...(raw.metadata.annotations?.['fleet.datumapis.com/registration-operation'] && { registrationProtected: true }),
    namespace: raw.metadata.namespace,
    device: raw.spec.deviceRef?.name || undefined,
    pool: raw.metadata.labels?.[CAPACITY_POOL_LABEL],
    allocationPolicy: raw.spec.allocationPolicy ?? 'Disabled',
    deviceUID: raw.metadata.annotations?.['fleet.datumapis.com/registration-device-uid'],
    reservedFor: raw.spec.reservedFor?.name,
    cpu: cpuSummary(hw?.cpu),
    memory: hw?.memory?.capacity,
    prepared: summarize(conditions, 'Prepared'),
    healthy: summarize(conditions, 'Healthy'),
    available: summarize(conditions, 'Available'),
  };
}

// ---- MachineProfile ----

export { formatConstraint };

export interface MachineProfile extends ProfileSummary {
  name: string;
  createdAt?: string;
}

export function toMachineProfile(raw: RawMachineProfile): MachineProfile {
  return {
    name: raw.metadata.name,
    ...summarizeProfile(raw.spec),
    createdAt: raw.metadata.creationTimestamp,
  };
}

// ---- MachineOffering ----

export const DISPLAY_NAME_ANNOTATION = 'kubernetes.io/display-name';

export interface MachineOffering {
  name: string;
  /** How people read it: its recorded display name, or its resource name. */
  label: string;
  /** The display-name annotation as written, which the form edits. */
  displayName?: string;
  resourceVersion?: string;
  allowedProfiles: string[];
  customProfiles: boolean;
  consoleModes: string[];
  powerControl: boolean;
  /** The MachineCapacities namespace and the capacity pool label value the offering selects. */
  capacityNamespace?: string;
  capacityPool?: string;
  /** The selector as written, which may say more than the pool label. */
  selector?: LabelSelector;
  createdAt?: string;
}

export function toMachineOffering(raw: RawMachineOffering): MachineOffering {
  const capacities = raw.spec?.capacity?.machineCapacities;
  return {
    name: raw.metadata.name,
    label: displayLabel({ metadata: raw.metadata }),
    displayName: raw.metadata.annotations?.[DISPLAY_NAME_ANNOTATION]?.trim() || undefined,
    resourceVersion: raw.metadata.resourceVersion,
    allowedProfiles: (raw.spec?.profilePolicy?.allowedProfiles ?? []).map((p) => p.name),
    customProfiles: !!raw.spec?.profilePolicy?.customProfiles?.enabled,
    consoleModes: raw.spec?.access?.consoleModes ?? [],
    powerControl: !!raw.spec?.access?.powerControl,
    capacityNamespace: capacities?.namespace,
    capacityPool: capacities?.selector?.matchLabels?.[CAPACITY_POOL_LABEL],
    selector: capacities?.selector,
    createdAt: raw.metadata.creationTimestamp,
  };
}

/** True when the selector constrains anything besides the pool label, which the form cannot show. */
export function selectsBeyondPool(offering: Pick<MachineOffering, 'selector'>): boolean {
  const { matchLabels = {}, matchExpressions = [] } = offering.selector ?? {};
  return matchExpressions.length > 0 || Object.keys(matchLabels).some((key) => key !== CAPACITY_POOL_LABEL);
}

// ---- MachineOfferingAssignment ----

export type Audience = { kind: 'all' } | { kind: 'project'; project: string };
export type ProfileRestriction = { mode: 'AllSupported' } | { mode: 'Selected'; profiles: string[] };

export interface AssignmentCondition extends ConditionSummary {
  message?: string;
}

export interface OfferingAssignment {
  name: string;
  offering: string;
  audience: Audience;
  profiles: ProfileRestriction;
  state: AssignmentState;
  generation?: number;
  observedGeneration?: number;
  delivery?: { eligible: number; published: number };
  accepted: AssignmentCondition;
  revoked: AssignmentCondition;
  published: AssignmentCondition;
  createdAt?: string;
}

function condition(conditions: Condition[], type: string): AssignmentCondition {
  const c = findCondition(conditions, type);
  return { state: c?.status ?? 'Unknown', reason: c?.reason, message: c?.message };
}

export function toOfferingAssignment(raw: RawMachineOfferingAssignment): OfferingAssignment {
  const { spec, status, metadata } = raw;
  const conditions = status?.conditions ?? [];
  const project = spec.audience?.projectRef?.name;
  return {
    name: metadata.name,
    offering: spec.machineOfferingRef.name,
    audience: project ? { kind: 'project', project } : { kind: 'all' },
    profiles:
      spec.profiles?.mode === 'Selected'
        ? { mode: 'Selected', profiles: (spec.profiles.allowedProfiles ?? []).map((p) => p.name) }
        : { mode: 'AllSupported' },
    state: spec.state === 'Suspended' ? 'Suspended' : 'Active',
    generation: metadata.generation,
    observedGeneration: status?.observedGeneration,
    delivery: status?.delivery && { eligible: status.delivery.eligibleProjects, published: status.delivery.publishedProjects },
    accepted: condition(conditions, 'Accepted'),
    revoked: condition(conditions, 'Revoked'),
    published: condition(conditions, 'Published'),
    createdAt: metadata.creationTimestamp,
  };
}
