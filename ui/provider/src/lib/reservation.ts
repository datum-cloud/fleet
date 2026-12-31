import { HEALTH_REASON_WORDS, RESERVE_WORDS } from '../../../shared/wording';
import type { Device, DeviceClaim, ObjectMeta, PhysicalRecord } from '../../../shared/fleet-api';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, fetchInventoryCollection, fleetScale, listAllProvider, platformFetch, proxyFetch } from './api';
import { displayLabel, type Named } from './display-names';
import { namedType } from './hardware-catalog';
import { projectRef, sameConsumer, type BindingPhase, type MachineReclaim, type PlannedStateView } from './capacity-state';
import { releaseStopped, serverBadgeLabel, type ServerStateView } from './server-status';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { PERMISSION_QUERY_KEY, selfSubjectAllowed } from './inventory-management';
import { ensureReservedOffering, type EnsuredOffering, type ReservedOfferingStep } from './reserved-offering';
import { toMachineCapacity, type MachineCapacity, type RawMachineCapacity } from '../types';
import { useMemo } from 'react';
import { useMutation, useQueries, useQuery, useQueryClient, type UseMutationResult } from '@tanstack/react-query';

const CATALOG_API = '/apis/services.miloapis.com/v1alpha1';
const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
const PROJECT_GROUP = 'resourcemanager.miloapis.com';
const DEVICE_UID_LABEL = 'fleet.datumapis.com/device-uid';
const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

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
  return USE_FIXTURES ? [...(await import('./machine-fixtures')).FIXTURE_CONSUMER_PROJECTS] : activeCustomers(await listAllProvider<ServiceConsumer>(`${CATALOG_API}/serviceconsumers`));
}

interface ProjectRecord { metadata: ObjectMeta; spec?: { ownerRef?: { kind?: string; name?: string } } }

/** A project as staff read it: its organization, then its own display name. */
export function projectLabel(project: ProjectRecord, organization?: Named): string {
  const reference = project.spec?.ownerRef;
  const owner = organization ? displayLabel(organization) : !reference?.kind || reference.kind === 'Organization' ? reference?.name : undefined;
  // Projects carry their name in annotations only.
  const own = displayLabel({ metadata: project.metadata });
  return owner ? `${owner} / ${own}` : own;
}

const RESOURCE_MANAGER_API = `/apis/${PROJECT_GROUP}/v1alpha1`;

async function fetchProjectLabel(name: string): Promise<string> {
  if (USE_FIXTURES) return (await import('./fleet-scale-fixture')).FLEET_SCALE_PROJECT_LABELS[name] ?? (await import('./machine-fixtures')).fixtureProjectLabel(name);
  const project = await platformFetch<ProjectRecord>(`${RESOURCE_MANAGER_API}/projects/${encodeURIComponent(name)}`);
  const owner = project.spec?.ownerRef;
  if (!owner?.name || (owner.kind && owner.kind !== 'Organization')) return projectLabel(project);
  // An organization that cannot be read keeps its resource name.
  const organization = await platformFetch<Named>(`${RESOURCE_MANAGER_API}/organizations/${encodeURIComponent(owner.name)}`).catch(() => undefined);
  return projectLabel(project, organization);
}

/**
 * Labels for the projects, by resource name: one cached read per project (and
 * its organization), never polled. A project that cannot be read, or has not
 * answered yet, keeps its resource name. The returned function changes only
 * when a label does, so callers can memoize on it. `pending` is true while any
 * label has not answered, so a picker can wait rather than show resource
 * names that change a moment later.
 */
export function useProjectLabelState(names: (string | undefined)[]): { label: (name: string) => string; pending: boolean } {
  const unique = [...new Set(names.filter((name): name is string => !!name))].sort();
  const results = useQueries({
    queries: unique.map((name) => ({ queryKey: [PLUGIN_ID, 'project-label', name], queryFn: () => fetchProjectLabel(name), staleTime: 5 * 60_000, retry: false })),
  });
  const entries = JSON.stringify(unique.map((name, index) => [name, results[index]?.data ?? name]));
  const label = useMemo(() => {
    const labels = new Map<string, string>(JSON.parse(entries));
    return (name: string) => labels.get(name) ?? name;
  }, [entries]);
  return { label, pending: results.some((result) => result.isPending) };
}

/** useProjectLabelState's label function alone. */
export function useProjectLabels(names: (string | undefined)[]): (name: string) => string {
  return useProjectLabelState(names).label;
}

export async function capacityDevices(): Promise<Device[]> {
  return USE_FIXTURES ? (await fleetScale())?.devices ?? (await import('./inventory-fixtures')).inventoryFixture.devices : fetchInventoryCollection<Device>('devices');
}

/**
 * The inventory Devices by record name, to name the capacity they back and
 * to say why discovery of one fails. One list read, cached and not polled.
 * Until it loads, or when it cannot be read, the map is empty, `loaded` is
 * false, and capacity keeps its resource name. `list` is the Devices as read,
 * and `failed` says the read was refused or failed.
 */
export function useCapacityDevices(enabled: boolean): { devices: Map<string, Device>; loaded: boolean; list?: Device[]; failed: boolean } {
  const devices = useQuery({
    queryKey: [PLUGIN_ID, 'capacity-devices', PROVIDER_PROJECT, INVENTORY_NAMESPACE],
    queryFn: capacityDevices,
    enabled,
    staleTime: 5 * 60_000,
    refetchOnWindowFocus: false,
    retry: false,
  });
  const data = devices.data;
  const map = useMemo(() => new Map((data ?? []).map((device) => [device.metadata.name, device])), [data]);
  return { devices: map, loaded: !!data, list: data, failed: devices.isError };
}

/**
 * The records that place a planned slot: its DeviceClaim, its Rack and the
 * Site of its facility. `types`, the hardware models, name the model expected
 * in it; they are read on their own (useHardwareModels).
 */
export interface SlotRecords { claims: DeviceClaim[]; racks: PhysicalRecord[]; sites: PhysicalRecord[]; types?: PhysicalRecord[] }

export async function capacitySlots(): Promise<SlotRecords> {
  if (USE_FIXTURES) {
    const { inventoryFixture } = await import('./inventory-fixtures');
    return { claims: inventoryFixture.claims, racks: inventoryFixture.physical.filter((record) => record.kind === 'Rack'), sites: inventoryFixture.physical.filter((record) => record.kind === 'Site') };
  }
  const [claims, racks, sites] = await Promise.all([
    fetchInventoryCollection<DeviceClaim>('deviceclaims'),
    fetchInventoryCollection<PhysicalRecord>('racks').catch(() => []),
    fetchInventoryCollection<PhysicalRecord>('sites').catch(() => []),
  ]);
  return { claims, racks, sites };
}

/**
 * Planned slots and where they are, read like the Devices (one cached read,
 * not polled). Racks and Sites only name a slot's place; without them it is
 * still listed. Undefined until read, or when the claims cannot be read.
 */
export function useCapacitySlots(enabled: boolean): { records?: SlotRecords; failed: boolean } {
  const slots = useQuery({ queryKey: [PLUGIN_ID, 'capacity-slots', PROVIDER_PROJECT, INVENTORY_NAMESPACE], queryFn: capacitySlots, enabled, staleTime: 60_000, refetchOnWindowFocus: false, retry: false });
  return { records: slots.data, failed: slots.isError };
}

export async function hardwareModels(): Promise<PhysicalRecord[]> {
  if (USE_FIXTURES) return (await import('./inventory-fixtures')).inventoryFixture.physical.filter((record) => record.kind === 'DeviceType');
  return fetchInventoryCollection<PhysicalRecord>('devicetypes');
}

/**
 * The hardware models (DeviceTypes), which say which Devices and planned
 * slots are servers. `types` is undefined until read and when they cannot be
 * read; `failed` tells the two apart.
 */
export function useHardwareModels(enabled: boolean): { types?: PhysicalRecord[]; failed: boolean } {
  const models = useQuery({ queryKey: [PLUGIN_ID, 'hardware-models', PROVIDER_PROJECT, INVENTORY_NAMESPACE], queryFn: hardwareModels, enabled, staleTime: 60_000, refetchOnWindowFocus: false, retry: false });
  return { types: models.data, failed: models.isError };
}

/** Where a planned slot is: the code of the Site of its facility, its Rack's name and position, and the model expected in it. */
export function slotPlace(claim: DeviceClaim, records: Pick<SlotRecords, 'racks' | 'sites' | 'types'> | undefined): { site?: string; rack?: string; position?: number; model: string } {
  const placement = claim.spec.placement;
  const rack = placement.rackRef ? records?.racks.find((record) => record.metadata.name === placement.rackRef!.name) : undefined;
  const facility = placement.facilityRef?.name ?? rack?.spec.facilityRef?.name;
  const type = namedType(claim.metadata.namespace, claim.spec.deviceTypeRef?.name, records?.types ?? []);
  const site = facility ? records?.sites.find((record) => !record.metadata.deletionTimestamp && record.spec.facilityRefs?.some((reference) => reference.name === facility)) : undefined;
  return {
    ...(site && { site: site.spec.code || displayLabel(site) }),
    ...(placement.rackRef && { rack: rack ? displayLabel(rack) : placement.rackRef.name }),
    ...(placement.position !== undefined && { position: placement.position }),
    model: type ? displayLabel(type) : claim.spec.deviceTypeRef?.name ?? '',
  };
}

export interface AllocationRecord {
  metadata: ObjectMeta;
  spec: {
    consumerRef: { apiGroup?: string; kind: string; name: string };
    machineCapacityRef: { namespace: string; name: string };
    deviceRef: { name: string };
    machineRef: { namespace: string; name: string };
    /** Made through a reserved-only offering: the capacity's release policy applies to it. */
    reservedOnly?: boolean;
    /** What Fleet accepted: the offering the allocation was made through. */
    accepted?: { machineOfferingRef?: { name: string } };
    /** Made by adopting a server that already ran its project's workload. */
    adoption?: unknown;
    /** Made for an allocation-only server: never shared. */
    allocationOnly?: boolean;
  };
  status?: { phase?: string; conditions?: { type: string; status: string; reason?: string; message?: string }[] };
}

export async function allocationRecords(): Promise<AllocationRecord[]> {
  return USE_FIXTURES ? structuredClone((await fleetScale())?.allocations ?? (await import('./machine-fixtures')).FIXTURE_ALLOCATIONS) : listAllProvider<AllocationRecord>(`${METAL_API}/machineallocations`);
}

/** An allocation's phase as the UI reads it: none written yet is Pending; Released is history; anything else is not known. */
export function bindingPhase(record: Pick<AllocationRecord, 'status'>): BindingPhase | 'Released' | undefined {
  const phase = record.status?.phase ?? '';
  if (phase === '' || phase === 'Pending') return 'Pending';
  if (phase === 'Active' || phase === 'Releasing' || phase === 'Released') return phase;
  return undefined;
}

/**
 * Whether Fleet takes the server back, or was refused. The Reclaimed condition
 * is True while it does, and False with ReleaseUnproven when it was refused; the
 * Cleaning condition of an Active allocation says the same of a deleted
 * Machine. bindingOf in internal/serverstatus/verdict.go has the same rule, and
 * server-status-fixtures/reclaim-parity.json holds both to it.
 */
export function allocationReclaim(record: Pick<AllocationRecord, 'status'>): MachineReclaim | undefined {
  const cleaning = record.status?.conditions?.find((c) => c.type === 'Cleaning');
  if (bindingPhase(record) === 'Active' && cleaning?.status === 'False' && cleaning.reason === 'ReleaseUnproven') return 'refused';
  const reclaimed = record.status?.conditions?.find((c) => c.type === 'Reclaimed');
  if (reclaimed?.status === 'True') return 'releasing';
  if (reclaimed?.status === 'False' && reclaimed.reason === 'ReleaseUnproven') return 'refused';
  return undefined;
}

/**
 * Joins the Machine an allocation names to its capacity, with the
 * allocation's phase and whether Fleet is taking the server back. Released allocations are history, and an allocation for
 * an earlier Device under the same name does not name this one. Without
 * records the binding is unknown, never idle.
 */
export function withBinding(capacity: MachineCapacity, records?: AllocationRecord[]): MachineCapacity {
  if (!records) return { ...capacity, bindingUnknown: true };
  const bound = records.filter(
    (record) =>
      bindingPhase(record) !== 'Released' && record.spec.machineCapacityRef.name === capacity.name && record.spec.machineCapacityRef.namespace === capacity.namespace &&
      record.spec.deviceRef.name === capacity.device && (!capacity.deviceUID || record.metadata.labels?.[DEVICE_UID_LABEL] === capacity.deviceUID)
  );
  if (bound.length !== 1) return bound.length ? { ...capacity, bindingUnknown: true } : capacity;
  const { consumerRef, machineRef } = bound[0].spec;
  const phase = bindingPhase(bound[0]);
  const reclaim = allocationReclaim(bound[0]);
  return {
    ...capacity,
    machine: machineRef.name,
    machineNamespace: machineRef.namespace,
    // Only a Project consumer has a project view; a Namespace consumer is named by its reference.
    machineProject: sameConsumer(consumerRef, projectRef(consumerRef.name)) ? consumerRef.name : undefined,
    machineConsumer: consumerRef,
    ...(phase && phase !== 'Released' && { machinePhase: phase }),
    ...(bound[0].spec.reservedOnly && { machineReservedOnly: true }),
    ...(bound[0].spec.accepted?.machineOfferingRef?.name && { machineOffering: bound[0].spec.accepted.machineOfferingRef.name }),
    ...(bound[0].spec.allocationOnly && { machineAllocationOnly: true }),
    ...(reclaim && { machineReclaim: reclaim }),
  };
}

/** One row action: absent when it never applies; with a reason when it does not apply now. */
export interface ActionState {
  /** Why it cannot be done now: the menu lists it disabled, with this under it. */
  reason?: string;
}

/**
 * What the Capacity row menu offers. Reserve only a server Fleet's summary
 * reads Offered and OK; Edit and Release any reserved one, whatever runs on
 * it: the dialog says what happens to a bound Machine. Deleting a server a
 * Machine uses, or one Fleet is still allocating, wiping or working on, is
 * refused with the reason. Capacity registered from inventory is kept, so it
 * offers no deletion.
 */
export interface CapacityActions {
  reserve?: ActionState;
  change?: ActionState;
  release?: ActionState;
  /** An unreserved server still running a Machine a reservation bound, left by a release that kept it running. */
  takeBack?: ActionState;
  /** A server without a Location, which no new Machine is given. */
  setLocation?: ActionState;
  delete?: ActionState;
  /** A planned slot with no capacity: mark it as capacity, with its expected machine type. */
  mark?: ActionState;
  /** A planned capacity whose slot reports a server arrived: attach it. Listed with the reason when the server does not match. */
  attach?: ActionState;
}

/**
 * Why a busy server cannot be deleted, in a clause the menu shows under the
 * disabled item; undefined when it is not busy. The allocations the page read
 * come first, so a server a Machine holds is never offered Delete when Fleet's
 * summary is missing; without a current summary nothing shows the server idle,
 * so Delete waits for one. With one, the summary decides even when the page
 * could not read allocations, as the projector read them.
 */
function busyForDelete(
  capacity: Pick<MachineCapacity, 'machine' | 'machinePhase' | 'bindingUnknown'>,
  state: Pick<ServerStateView, 'stage' | 'heldBy' | 'allocationPhase' | 'operation' | 'current' | 'reasonCode'>
): string | undefined {
  const releasing = releaseStopped(state) ? 'Its release has stopped' : state.current && state.reasonCode === 'HolderEnded' ? 'An ended allocation holds it' : 'Being wiped';
  if (capacity.machine || capacity.machinePhase) return capacity.machinePhase === 'Pending' ? 'Being allocated' : capacity.machinePhase === 'Releasing' ? releasing : 'A Machine uses it';
  if (!state.current) return capacity.bindingUnknown ? 'Allocations could not be read' : 'Its state is not known';
  if (state.stage === 'InUse') return state.allocationPhase === 'Pending' ? 'Being allocated' : 'A Machine uses it';
  if (state.stage === 'Releasing') return releasing;
  if (state.heldBy === 'Service' || state.operation) return 'Fleet is working on it';
  return undefined;
}

export function capacityActions(
  capacity: Pick<MachineCapacity, 'location' | 'deleting' | 'reservedFor' | 'reservedForRef' | 'machine' | 'bindingUnknown' | 'registrationProtected' | 'machinePhase' | 'machineReservedOnly' | 'reclaimOnRelease' | 'planned'>,
  state: Pick<ServerStateView, 'stage' | 'stageLabel' | 'health' | 'label' | 'heldBy' | 'allocationPhase' | 'operation' | 'current' | 'reasonCode'>,
  /** The planned slot's own state, for a row that stands for one: it has no stage to read. */
  planned?: Pick<PlannedStateView, 'key' | 'reason'>
): CapacityActions {
  // Only the clause that blocks the action: the summary's own reason is in its popover.
  const why = serverBadgeLabel(state);
  // A server for sale can still have a problem, such as a BMC an install would fail on: name it.
  const problem = state.stage === 'Offered' && state.health === 'NeedsAction' && state.reasonCode ? HEALTH_REASON_WORDS[state.reasonCode] : undefined;
  const reserved = !!(capacity.reservedFor || capacity.reservedForRef);
  const actions: CapacityActions = reserved
    ? { change: {}, release: {} }
    // A planned server is reserved before it is delivered, whatever its delivery says.
    : { reserve: (state.stage === 'Offered' && state.health === 'OK') || (capacity.planned && !capacity.deleting) ? {} : { reason: problem ? `${why}: ${problem}` : why } };
  if (capacity.planned && !capacity.deleting) {
    if (planned?.key === 'arrived') actions.attach = {};
    else if (planned?.key === 'mismatch' || planned?.key === 'identity-incomplete') actions.attach = { reason: planned.reason };
  }
  // Setting take-back on an unreserved server makes Fleet take it back from such a Machine at once.
  if (!reserved && !capacity.bindingUnknown && capacity.machine && capacity.machinePhase === 'Active' && capacity.machineReservedOnly && !capacity.reclaimOnRelease) actions.takeBack = {};
  if (!capacity.location && !capacity.deleting) actions.setLocation = {};
  if (!capacity.registrationProtected) {
    // Busy servers block deletion here; Fleet's own lifecycle fences still guard a delete the list could not see coming.
    const busy = busyForDelete(capacity, state);
    actions.delete = busy ? { reason: busy } : {};
  }
  return actions;
}

/** A capacity as written now: its reservation and the version to guard a write with. */
export async function fetchCapacity(capacity: { namespace?: string; name: string }): Promise<MachineCapacity> {
  if (USE_FIXTURES) {
    const found = (await import('./fixtures')).fixtureCapacities.get(capacity.namespace ?? '', capacity.name);
    return toMachineCapacity(found);
  }
  return toMachineCapacity(await proxyFetch<RawMachineCapacity>(PROVIDER_PROJECT, capacityPath(capacity)));
}

const capacityPath = (capacity: { namespace?: string; name: string }) =>
  `${METAL_API}/namespaces/${encodeURIComponent(capacity.namespace ?? '')}/machinecapacities/${encodeURIComponent(capacity.name)}`;

/** Whether this staff user may decide who a server is reserved for, by a SelfSubjectAccessReview for the verb Fleet's admission reviews. Fixtures may. */
export async function reservePermission(): Promise<boolean> {
  if (USE_FIXTURES) return true;
  return selfSubjectAllowed({ group: 'metal.datumapis.com', version: 'v1alpha1', resource: 'machinecapacities', namespace: INVENTORY_NAMESPACE, verb: 'reserve' });
}

/**
 * Why this staff user cannot change reservations, for a menu entry, or
 * undefined when they can. While it is being checked, and when it cannot be
 * checked, the reservation actions stay disabled.
 */
export function useReserveDenied(): string | undefined {
  const permission = useQuery({ queryKey: [...PERMISSION_QUERY_KEY, 'MachineCapacity', INVENTORY_NAMESPACE, 'reserve'], queryFn: reservePermission, retry: false, gcTime: 600_000, staleTime: 600_000 });
  if (permission.isError) return RESERVE_WORDS.permission.unknown;
  if (permission.data === undefined) return RESERVE_WORDS.permission.checking;
  return permission.data ? undefined : RESERVE_WORDS.permission.denied;
}

/** What one reservation write sets. */
export interface ReservationWrite {
  /** The project to reserve for; none releases. */
  project?: string;
  /** Take the server back from the Machine bound through the reservation once it is removed or moved; false keeps it running. */
  reclaim: boolean;
  /** Writes the release choice alone and leaves the reservation as it is. */
  policyOnly?: boolean;
}

/**
 * Reserves the capacity for one project, clears the reservation, or neither,
 * with the release choice in the same merge patch, so Fleet never reads the
 * reservation gone under a stale choice. Guarded by the version read: when
 * someone else changed the capacity first, the API answers 409 and nothing
 * is written.
 */
export async function reserveCapacity({ capacity, project, reclaim, policyOnly }: ReservationWrite & { capacity: Pick<MachineCapacity, 'name' | 'namespace' | 'resourceVersion'> }): Promise<void> {
  const patch = {
    metadata: { resourceVersion: capacity.resourceVersion },
    spec: {
      ...(!policyOnly && { reservedFor: project ? projectRef(project) : null }),
      reservationReleasePolicy: reclaim ? 'Reclaim' : 'Retain',
    },
  };
  if (USE_FIXTURES) {
    (await import('./fixtures')).fixtureCapacities.patch(capacity.namespace ?? '', capacity.name, patch);
    return;
  }
  await proxyFetch<unknown>(PROVIDER_PROJECT, capacityPath(capacity), { method: 'PATCH', contentType: 'application/merge-patch+json', body: patch });
}

/**
 * A reservation write that stopped part way. `stage` says which write
 * failed: the offering's, when nothing was reserved, or the reservation's,
 * after `offering` (when set) was already created or given profiles, which
 * grants nothing by itself, so trying again is safe.
 */
export class ReservationError extends Error {
  stage: 'offering' | 'reservation';
  /** The offering write that succeeded before the reservation failed. */
  offering?: EnsuredOffering;
  /** The API's answer, as the write raised it. */
  cause: unknown;

  constructor(stage: 'offering' | 'reservation', cause: unknown, offering?: EnsuredOffering) {
    super(cause instanceof Error ? cause.message : String(cause));
    this.name = 'ReservationError';
    this.stage = stage;
    this.cause = cause;
    this.offering = offering;
  }

  /** The API refused the reservation because someone else changed the capacity first. */
  get conflict(): boolean {
    return this.stage === 'reservation' && this.cause instanceof ApiError && this.cause.status === 409;
  }
}

export interface ReservationRequest extends ReservationWrite {
  capacity: Pick<MachineCapacity, 'name' | 'namespace' | 'resourceVersion' | 'pool' | 'labels'>;
  /** For a reservation: the offering step that lets the project use the server. */
  step?: ReservedOfferingStep;
}

/**
 * Makes sure of the reserved-only offering, then writes the reservation, in
 * that order: the offering grants nothing until the reservation exists, so a
 * failure between the two leaves a state that is safe to try again. A
 * release writes the reservation alone.
 */
export async function reserveWithOffering({ capacity, project, reclaim, policyOnly, step }: ReservationRequest): Promise<EnsuredOffering | undefined> {
  let offering: EnsuredOffering | undefined;
  if (project && step && !policyOnly) {
    try {
      offering = await ensureReservedOffering(step, capacity);
    } catch (error) {
      throw new ReservationError('offering', error);
    }
  }
  try {
    await reserveCapacity({ capacity, project, reclaim, policyOnly });
  } catch (error) {
    throw new ReservationError('reservation', error, offering?.created || offering?.added?.length ? offering : undefined);
  }
  return offering;
}

const OFFERINGS = [PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT];

/** Every write refreshes the capacity list, the capacity the dialog read and the offerings, also after a failure. */
export function useReserveCapacity(): UseMutationResult<EnsuredOffering | undefined, ReservationError, ReservationRequest> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: reserveWithOffering,
    onSettled: () =>
      Promise.all([
        queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT] }),
        queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacity'] }),
        queryClient.invalidateQueries({ queryKey: OFFERINGS }),
      ]),
  });
}

/** Writes an offering step alone, for a server already reserved; the offerings refresh after it, also after a failure. */
export function useEnsureReservedOffering(): UseMutationResult<EnsuredOffering | undefined, ApiError, { step: ReservedOfferingStep; capacity: Pick<MachineCapacity, 'namespace' | 'pool' | 'labels'> }> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ step, capacity }) => ensureReservedOffering(step, capacity),
    onSettled: () => queryClient.invalidateQueries({ queryKey: OFFERINGS }),
  });
}
