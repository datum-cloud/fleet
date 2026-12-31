// View model for the capacity list. The wire shape is the shared
// metal.datumapis.com/v1alpha1 MachineCapacity in ui/shared/fleet-api.ts.

import { findCondition, type Condition } from '../../shared/conditions';
import { formatConstraint, summarizeProfile, type ProfileSummary } from '../../shared/profile-summary';
import { displayLabel } from './lib/display-names';
import { projectRef, sameConsumer, type BindingPhase, type ConsumerRef, type MachineReclaim } from './lib/capacity-state';
import type {
  AssignmentState,
  Hardware,
  HTTPSInstallTarget,
  LabelSelector,
  List,
  LocalReference,
  MachineCapacity as SharedMachineCapacity,
  MachineOffering as SharedMachineOffering,
  MachineOfferingAssignment as RawMachineOfferingAssignment,
  MachineProfile as RawMachineProfile,
} from '../../shared/fleet-api';

/**
 * A MachineOffering as written, with `spec.capacity.reservedOnly`: when true,
 * a Machine of the offering takes only servers reserved for its own project,
 * and every project with a server reserved for it among the offering's
 * capacity holds the offering without an assignment.
 */
export type RawMachineOffering = Omit<SharedMachineOffering, 'spec'> & {
  spec: Omit<SharedMachineOffering['spec'], 'capacity'> & {
    capacity: SharedMachineOffering['spec']['capacity'] & { reservedOnly?: boolean };
  };
  /** Written by Fleet: each project a reserved-only offering is granted to, and whether its class is published there. */
  status?: { observedGeneration?: number; reservations?: { project: string; published: ConditionState; reason?: string }[] };
};

/**
 * A MachineCapacity as written, with `spec.locationRef`: the Location the
 * server is in, by the name a Machine puts in its own spec.locationRef. A new
 * Machine is given only a server in its Location; a server without one is
 * given to none.
 */
export type RawMachineCapacity = Omit<SharedMachineCapacity, 'spec'> & {
  spec: SharedMachineCapacity['spec'] & { locationRef?: LocalReference };
};

export type { AssignmentState, Condition, RawMachineOfferingAssignment, RawMachineProfile };
export type RawMachineOfferingList = List<RawMachineOffering>;
export type RawMachineOfferingAssignmentList = List<RawMachineOfferingAssignment>;
export type RawMachineCapacityList = List<RawMachineCapacity>;
export type RawMachineProfileList = List<RawMachineProfile>;

export const CAPACITY_POOL_LABEL = 'fleet.datumapis.com/capacity-pool';

export type ConditionState = 'True' | 'False' | 'Unknown';

export interface ConditionSummary {
  state: ConditionState;
  reason?: string;
  message?: string;
}

export interface MachineCapacity {
  name: string;
  registrationProtected?: boolean;
  namespace?: string;
  /** The attached Device's record name, in the capacity's namespace. Absent while the capacity is planned. */
  device?: string;
  /** `spec.deviceClaimRef.name`: the rack slot the capacity belongs to, whose name it carries. */
  deviceClaim?: string;
  /** No Device is attached: the server is planned, never supply, and cannot be put on sale. */
  planned?: boolean;
  /** `spec.expectedMachineProfileRef.name`: the MachineProfile a planned server is expected to satisfy. */
  expectedProfile?: string;
  /** `spec.expectedDelivery`, YYYY-MM-DD: staff only. */
  expectedDelivery?: string;
  pool?: string;
  /** The capacity's labels, which an offering's selector is matched against. */
  labels?: Record<string, string>;
  /** `spec.locationRef.name`: the Location the server is in. Unset, no new Machine is given it. */
  location?: string;
  allocationPolicy: string;
  /** `spec.cleaningPolicyRef.name`: how Fleet wipes the server between customers. Empty until set. */
  cleaningPolicy?: string;
  /** The Device incarnation the capacity was registered for. */
  deviceUID?: string;
  /** The project the capacity is reserved for, when the reservation names a Project. */
  reservedFor?: string;
  /** The reservation as written: a Project or a Namespace. */
  reservedForRef?: ConsumerRef;
  /** `spec.reservationReleasePolicy` is Reclaim: removing or moving the reservation takes the server back from the Machine bound through it. Absent reads as Retain. */
  reclaimOnRelease?: boolean;
  /** The object read, so a delete never removes another one recreated under the same name. */
  uid?: string;
  /** The version read, so a write can be refused when someone else changed it first. */
  resourceVersion?: string;
  deleting?: boolean;
  /** The bound Machine's name and namespace, its project, the consumer the allocation names, and the allocation's phase. */
  machine?: string;
  machineNamespace?: string;
  machineProject?: string;
  machineConsumer?: ConsumerRef;
  machinePhase?: BindingPhase;
  /** The allocation was made through a reserved-only offering, so the release policy applies to it. */
  machineReservedOnly?: boolean;
  /** The offering the bound Machine's allocation was made through. */
  machineOffering?: string;
  /** The bound allocation is allocation-only: like reserved-only, it needs the server reserved for its project until it holds it. */
  machineAllocationOnly?: boolean;
  /** The allocation's Reclaimed condition: True while Fleet takes the server back, False when the release was refused. */
  machineReclaim?: MachineReclaim;
  /** Allocations could not be read, or more than one names this server. */
  bindingUnknown?: boolean;
  cpu?: string;
  memory?: string;
  /** The observed hardware, which a profile must fit; for an adopted server without any, the declared hardware. */
  hardware?: Hardware;
  /** `spec.httpsInstall`: the port and disk a customer's install uses. Unset, no operating system can be installed on the server. */
  installTarget?: HTTPSInstallTarget;
  /** `spec.adoption` is set: the server already runs its project's workload. */
  adopted?: boolean;
  prepared: ConditionSummary;
  healthy: ConditionSummary;
  available: ConditionSummary;
  /** Whether a server is recorded and attached at the slot: AwaitingDelivery, Arrived, IdentityIncomplete, Mismatch, Attached or SlotContested. */
  delivered?: ConditionSummary;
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
  return { state: c?.status ?? 'Unknown', reason: c?.reason, message: c?.message };
}

function cpuSummary(cpu: NonNullable<NonNullable<RawMachineCapacity['status']>['hardware']>['cpu']) {
  if (cpu?.cores === undefined) return undefined;
  const threads = cpu.threads !== undefined ? ` / ${cpu.threads} threads` : '';
  const arch = cpu.architecture ? ` · ${cpu.architecture}` : '';
  return `${cpu.cores} cores${threads}${arch}`;
}

export function toMachineCapacity(raw: RawMachineCapacity): MachineCapacity {
  const conditions = raw.status?.conditions ?? [];
  // The allocator matches an adopted server only by the hardware staff declared, so show that, not what discovery reports.
  const hw = raw.spec.adoption ? raw.spec.adoption.hardware : raw.status?.hardware;
  return {
    name: raw.metadata.name,
    ...(raw.metadata.annotations?.['fleet.datumapis.com/registration-operation'] && { registrationProtected: true }),
    namespace: raw.metadata.namespace,
    device: raw.spec.deviceRef?.name || undefined,
    ...(raw.spec.deviceClaimRef?.name && { deviceClaim: raw.spec.deviceClaimRef.name }),
    ...(!raw.spec.deviceRef?.name && { planned: true }),
    ...(raw.spec.expectedMachineProfileRef?.name && { expectedProfile: raw.spec.expectedMachineProfileRef.name }),
    ...(raw.spec.expectedDelivery && { expectedDelivery: raw.spec.expectedDelivery }),
    pool: raw.metadata.labels?.[CAPACITY_POOL_LABEL],
    labels: raw.metadata.labels ?? {},
    ...(raw.spec.locationRef?.name && { location: raw.spec.locationRef.name }),
    allocationPolicy: raw.spec.allocationPolicy ?? 'Disabled',
    ...(raw.spec.cleaningPolicyRef?.name && { cleaningPolicy: raw.spec.cleaningPolicyRef.name }),
    deviceUID: raw.metadata.annotations?.['fleet.datumapis.com/registration-device-uid'],
    ...(raw.spec.reservedFor && {
      reservedForRef: raw.spec.reservedFor,
      ...(sameConsumer(raw.spec.reservedFor, projectRef(raw.spec.reservedFor.name)) && { reservedFor: raw.spec.reservedFor.name }),
    }),
    ...(raw.spec.reservationReleasePolicy === 'Reclaim' && { reclaimOnRelease: true }),
    ...(raw.spec.httpsInstall && { installTarget: raw.spec.httpsInstall }),
    ...(raw.spec.adoption && { adopted: true }),
    uid: raw.metadata.uid,
    resourceVersion: raw.metadata.resourceVersion,
    ...(raw.metadata.deletionTimestamp && { deleting: true }),
    cpu: cpuSummary(hw?.cpu),
    memory: hw?.memory?.capacity,
    hardware: hw,
    prepared: summarize(conditions, 'Prepared'),
    healthy: summarize(conditions, 'Healthy'),
    available: summarize(conditions, 'Available'),
    delivered: summarize(conditions, 'Delivered'),
  };
}

// ---- MachineProfile ----

export { formatConstraint };

export interface MachineProfile extends ProfileSummary {
  name: string;
  /** The object and version read, which a delete applies to. */
  uid?: string;
  resourceVersion?: string;
  /** The profile as written, which capacity hardware must fit. */
  spec: RawMachineProfile['spec'];
  createdAt?: string;
}

export function toMachineProfile(raw: RawMachineProfile): MachineProfile {
  return {
    name: raw.metadata.name,
    uid: raw.metadata.uid,
    resourceVersion: raw.metadata.resourceVersion,
    ...summarizeProfile(raw.spec),
    spec: raw.spec,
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
  /** Sold only to the projects a server it selects is reserved for, with no assignment needed. */
  reservedOnly?: boolean;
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
    ...(raw.spec?.capacity?.reservedOnly === true && { reservedOnly: true }),
    createdAt: raw.metadata.creationTimestamp,
  };
}

/** True when the selector constrains anything besides the pool label, which the form cannot show. */
export function selectsBeyondPool(offering: Pick<MachineOffering, 'selector'>): boolean {
  const { matchLabels = {}, matchExpressions = [] } = offering.selector ?? {};
  return matchExpressions.length > 0 || Object.keys(matchLabels).some((key) => key !== CAPACITY_POOL_LABEL);
}

/**
 * Whether labels satisfy a Kubernetes label selector: every matchLabels pair
 * and every matchExpressions requirement (In, NotIn, Exists, DoesNotExist).
 * An operator this does not know matches nothing, as the API server would
 * refuse it.
 */
export function selectorMatches(selector: LabelSelector | undefined, labels: Record<string, string>): boolean {
  const { matchLabels = {}, matchExpressions = [] } = selector ?? {};
  if (Object.entries(matchLabels).some(([key, value]) => labels[key] !== value)) return false;
  return matchExpressions.every(({ key, operator, values = [] }) => {
    const has = Object.prototype.hasOwnProperty.call(labels, key);
    switch (operator) {
      case 'In': return has && values.includes(labels[key]);
      case 'NotIn': return !has || !values.includes(labels[key]);
      case 'Exists': return has;
      case 'DoesNotExist': return !has;
      default: return false;
    }
  });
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
  /**
   * Fleet's grant rule finds nothing to grant whatever the offering says
   * (internal/offering/grant.go): an unknown state or profile mode, an
   * AllSupported restriction that also lists profiles, or an audience that
   * names nobody.
   */
  grantsNothing?: boolean;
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
  const mode = spec.profiles?.mode || 'AllSupported';
  const audienceValid = project ? !spec.audience.entitledProjects : !!spec.audience?.entitledProjects?.enabled;
  const grantsNothing =
    (spec.state !== 'Active' && spec.state !== 'Suspended') ||
    (mode !== 'AllSupported' && mode !== 'Selected') ||
    (mode === 'AllSupported' && (spec.profiles?.allowedProfiles?.length ?? 0) > 0) ||
    !audienceValid;
  return {
    name: metadata.name,
    offering: spec.machineOfferingRef.name,
    audience: project ? { kind: 'project', project } : { kind: 'all' },
    profiles:
      spec.profiles?.mode === 'Selected'
        ? { mode: 'Selected', profiles: (spec.profiles.allowedProfiles ?? []).map((p) => p.name) }
        : { mode: 'AllSupported' },
    state: spec.state === 'Suspended' ? 'Suspended' : 'Active',
    ...(grantsNothing && { grantsNothing: true }),
    generation: metadata.generation,
    observedGeneration: status?.observedGeneration,
    delivery: status?.delivery && { eligible: status.delivery.eligibleProjects, published: status.delivery.publishedProjects },
    accepted: condition(conditions, 'Accepted'),
    revoked: condition(conditions, 'Revoked'),
    published: condition(conditions, 'Published'),
    createdAt: metadata.creationTimestamp,
  };
}
