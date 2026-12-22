import type { Device, DeviceClaim, PhysicalRecord } from '../../../shared/fleet-api';
import type { RawMachineCapacity as MachineCapacity } from '../types';
import { fleetRefusal, writeFailure } from './failure';
import { ApiError, PROVIDER_PROJECT, fetchInventoryCollection, listAllProvider, proxyFetch } from './api';
import { displayLabel } from './display-names';
import { effectiveFunction } from './hardware-catalog';
import type { InventoryOperation } from './inventory-operation';
import { fetchProjectLocations, type ProjectLocation } from './machines';
import { usableLocations } from './reserved-machine';

export const REGISTRATION_DEVICE_UID = 'fleet.datumapis.com/registration-device-uid';
export const REGISTRATION_DEVICE_VERSION = 'fleet.datumapis.com/registration-device-version';
export const REGISTRATION_OPERATION = 'fleet.datumapis.com/registration-operation';
export const CAPACITY_POOL_LABEL = 'fleet.datumapis.com/capacity-pool';
const devicesPath = '/apis/fleet.datumapis.com/v1alpha1/namespaces/default/devices';
const capacitiesPath = '/apis/metal.datumapis.com/v1alpha1/namespaces/default/machinecapacities';

// A capacity is named after its slot, the DeviceClaim, as admission requires:
// a slot has at most one capacity, and a Device, which belongs to one claim,
// backs at most one.
export function capacityNameFor(device: Pick<Device, 'spec'>): string {
  return device.spec.claimRef?.name ?? '';
}

// aliases mirrors the server's normalization of serial, system UUID and
// provider host reference.
function aliases(device: Device): string[] {
  const normalize = (value?: string) => (value ?? '').trim().toLowerCase();
  const result: string[] = [];
  if (normalize(device.spec.identity.serial)) result.push(`serial:${normalize(device.spec.identity.serial)}`);
  if (normalize(device.spec.identity.systemUUID)) result.push(`uuid:${normalize(device.spec.identity.systemUUID)}`);
  const host = device.spec.providerHostRef;
  if (host) result.push(`provider:${JSON.stringify([normalize(host.system), normalize(host.type), normalize(host.id)])}`);
  return result;
}

// The Devices that carry each hardware alias, built once per listed array, so
// checking every Device of a list against the others is linear, not quadratic.
const aliasIndexes = new WeakMap<Device[], Map<string, Set<string | undefined>>>();
function aliasIndex(listed: Device[]): Map<string, Set<string | undefined>> {
  let index = aliasIndexes.get(listed);
  if (!index) {
    index = new Map();
    for (const other of listed) for (const alias of aliases(other)) index.set(alias, (index.get(alias) ?? new Set()).add(other.metadata.uid));
    aliasIndexes.set(listed, index);
  }
  return index;
}

// ineligibleReason explains why a Device cannot be registered. Only an Active
// Device can be. Passing the listed Devices also marks every Device that
// shares a hardware alias with another one, including a Retired one, as
// conflicting until a person resolves the duplicate.
export function ineligibleReason(device: Device, listed: Device[] = []): string | undefined {
  if (device.metadata.namespace !== 'default' || !device.metadata.uid || !device.metadata.resourceVersion || device.metadata.deletionTimestamp) return 'Device incarnation is unavailable or deleting';
  const lifecycle = device.spec.lifecycle ?? 'Active';
  if (lifecycle !== 'Active') return `Device is ${lifecycle}; only an Active Device can be registered`;
  if (device.spec.identity.unidentified || !device.spec.identity.serial?.trim() || !device.spec.identity.systemUUID) return 'Both serial and system UUID are required; partial identity is ambiguous';
  if (['unknown', 'none', 'n/a', 'default string', 'to be filled by o.e.m.'].includes(device.spec.identity.serial.trim().toLowerCase()) || ['00000000-0000-0000-0000-000000000000', 'ffffffff-ffff-ffff-ffff-ffffffffffff'].includes(device.spec.identity.systemUUID)) return 'Placeholder identity is ineligible';
  const index = aliasIndex(listed);
  if (aliases(device).some(alias => [...(index.get(alias) ?? [])].some(uid => uid !== device.metadata.uid))) return 'Conflicting: another Device shares this hardware identity; resolve the duplicate first';
  return undefined;
}

export async function registrationPermission(): Promise<boolean> {
  if (import.meta.env.VITE_FLEET_FIXTURES === 'true') return false;
  const result = await proxyFetch<{ status?: { allowed?: boolean; denied?: boolean; evaluationError?: string } }>(PROVIDER_PROJECT, '/apis/authorization.k8s.io/v1/selfsubjectaccessreviews', {
    method: 'POST', body: { apiVersion: 'authorization.k8s.io/v1', kind: 'SelfSubjectAccessReview', spec: { resourceAttributes: { group: 'metal.datumapis.com', version: 'v1alpha1', resource: 'machinecapacities', namespace: 'default', verb: 'create' } } },
  });
  return result.status?.allowed === true && result.status.denied !== true && !result.status.evaluationError;
}

export async function registrationDevices(): Promise<Device[]> {
  if (import.meta.env.VITE_FLEET_FIXTURES === 'true') return [];
  return listAllProvider<Device>(devicesPath);
}

const FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

/** The capacity already registered in the inventory namespace, every page of it. */
export async function registrationCapacities(): Promise<MachineCapacity[]> {
  if (FIXTURES) return [];
  return listAllProvider<MachineCapacity>(capacitiesPath);
}

/** The provider project's Locations a server can be registered in: not being deleted, and not reporting Ready False. */
export async function registrationLocations(): Promise<ProjectLocation[]> {
  return usableLocations(await fetchProjectLocations(PROVIDER_PROJECT));
}

/** The records that place a Device at a site: Sites, Racks and installation plans. */
export interface SiteRecords { sites: PhysicalRecord[]; racks: PhysicalRecord[]; claims: DeviceClaim[] }

export async function registrationSiteRecords(): Promise<SiteRecords> {
  if (FIXTURES) return { sites: [], racks: [], claims: [] };
  const [sites, racks, claims] = await Promise.all([
    fetchInventoryCollection<PhysicalRecord>('sites'),
    fetchInventoryCollection<PhysicalRecord>('racks'),
    fetchInventoryCollection<DeviceClaim>('deviceclaims'),
  ]);
  return { sites, racks, claims };
}

/**
 * The site a Device is at: the facility of its reported placement, else of
 * its installation plan, either directly or through its rack, and the Site
 * that names that facility. Undefined when any link is missing.
 */
export function deviceSite(device: Device, records: SiteRecords | undefined): PhysicalRecord | undefined {
  if (!records) return undefined;
  const rackFacility = (rack?: string) => rack ? records.racks.find(record => record.metadata.name === rack)?.spec.facilityRef?.name : undefined;
  const claim = records.claims.find(record => record.metadata.name === device.spec.claimRef?.name);
  const reported = device.spec.reportedPlacement;
  const facility = reported
    ? reported.facilityRef?.name ?? rackFacility(reported.rackRef?.name)
    : claim?.spec.placement.facilityRef?.name ?? rackFacility(claim?.spec.placement.rackRef?.name);
  if (!facility) return undefined;
  return records.sites.find(site => !site.metadata.deletionTimestamp && site.spec.facilityRefs?.some(reference => reference.name === facility));
}

/**
 * A server is a Device with a management controller endpoint: Fleet reads a
 * server's inventory, commissions it and checks its health through that
 * controller, so a Device without one (a PDU, a switch, a patch panel) can
 * never become available capacity. A Device that capacity already names is a
 * server too, whatever its record says. The Register picker, the Device
 * page's capacity strip and the Devices list all use this one test.
 */
export function isServer(device: Device, namedByCapacity = false): boolean {
  return namedByCapacity || !!device.spec.bmc?.endpoint?.trim();
}

/**
 * Whether the Register picker offers a Device: it has a BMC endpoint, and its
 * effective function (its own, else its model's class) is server or unset.
 * Unset stays eligible so an unclassified server can still be registered.
 * `types` undefined means the models could not be read: nothing is then
 * excluded on its model's class.
 */
export function offeredServer(device: Device, types: PhysicalRecord[] | undefined): boolean {
  if (!isServer(device)) return false;
  const effective = effectiveFunction(device, types);
  return !effective || effective === 'server';
}

/** The hardware models, which can exclude a Device from the picker. */
export async function registrationModels(): Promise<PhysicalRecord[]> {
  if (FIXTURES) return [];
  return fetchInventoryCollection<PhysicalRecord>('devicetypes');
}

/** Whether capacity already exists for the Device: one names it, or its slot already has one (a planned server is attached, not registered). */
export function isRegistered(device: Device, capacities: MachineCapacity[]): boolean {
  const slot = capacityNameFor(device);
  return capacities.some(capacity => capacity.spec.deviceRef?.name === device.metadata.name || (!!slot && (capacity.spec.deviceClaimRef?.name === slot || capacity.metadata.name === slot)));
}

/** What staff must do before the Device can be registered, or undefined when it can be. */
export function registrationAction(device: Device, listed: Device[] = []): string | undefined {
  if (device.metadata.deletionTimestamp) return 'Wait: the Device is being deleted';
  if (device.metadata.namespace !== 'default' || !device.metadata.uid || !device.metadata.resourceVersion) return 'Reload inventory: the Device record is incomplete';
  const lifecycle = device.spec.lifecycle ?? 'Active';
  if (lifecycle !== 'Active') return `Set the Device Active (it is ${lifecycle})`;
  const serial = device.spec.identity.serial?.trim();
  const uuid = device.spec.identity.systemUUID;
  if (device.spec.identity.unidentified || (!serial && !uuid)) return 'Record its serial number and system UUID';
  if (!serial) return 'Record its serial number';
  if (!uuid) return 'Record its system UUID';
  const reason = ineligibleReason(device, listed);
  if (reason?.startsWith('Placeholder')) return 'Replace the placeholder serial number or system UUID';
  if (reason?.startsWith('Conflicting')) return 'Resolve the duplicate Device that shares its identity';
  return reason;
}

export interface RegistrationChoice {
  device: Device;
  label: string;
  site?: string;
  model: string;
  /** What to do before it can be registered; undefined when it can be now. */
  action?: string;
}

/**
 * The servers the dialog offers: Devices offeredServer accepts that no
 * capacity names yet. `types` undefined excludes nothing on model class. Registrable servers come first, then the rest, each
 * sorted by name.
 */
export function registrationChoices(devices: Device[], capacities: MachineCapacity[], records?: SiteRecords, types?: PhysicalRecord[]): RegistrationChoice[] {
  return devices
    .filter(device => offeredServer(device, types) && !isRegistered(device, capacities))
    .map(device => {
      const site = deviceSite(device, records);
      return { device, label: displayLabel(device), site: site && (site.spec.code || site.spec.displayName), model: [device.spec.identity.manufacturer, device.spec.identity.model].filter(Boolean).join(' '), action: registrationAction(device, devices) };
    })
    .sort((a, b) => Number(!!a.action) - Number(!!b.action) || a.label.localeCompare(b.label, undefined, { numeric: true }) || a.device.metadata.name.localeCompare(b.device.metadata.name));
}

/** Choices whose name, record name, site or model contain the search. */
export function searchChoices(choices: RegistrationChoice[], search: string): RegistrationChoice[] {
  const needle = search.trim().toLowerCase();
  if (!needle) return choices;
  return choices.filter(choice => [choice.label, choice.device.metadata.name, choice.site, choice.model].filter(Boolean).join(' ').toLowerCase().includes(needle));
}

/** A pool name is a Kubernetes label value. */
export const POOL_PATTERN = /^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$/;
export const POOL_MESSAGE = 'Letters, numbers, hyphens, dots and underscores, starting and ending with a letter or number; at most 63 characters.';

/** The pools registered capacity in the inventory namespace carries. */
export function registrationPools(capacities: MachineCapacity[]): string[] {
  return [...new Set(capacities.map(capacity => capacity.metadata.labels?.[CAPACITY_POOL_LABEL]).filter((pool): pool is string => !!pool))].sort();
}

export class RegistrationUnknown extends Error {
  constructor(name: string, readonly operationID: string, detail: string) {
    super(`Registration of ${name} is not confirmed. ${detail} Check whether capacity ${name} exists before registering again; its name is its slot's, so a repeat cannot create a second record. Do not delete capacity to roll back. Client operation ${operationID}.`);
  }
}

/** Where the server is registered: its pool, and the Location it is in, which a Machine must name to be given it. */
export interface RegistrationPlace {
  pool?: string;
  location: string;
}

export async function registerCapacity(selected: Device, operationID: string, operation: InventoryOperation, { pool, location }: RegistrationPlace): Promise<MachineCapacity> {
  operation.assertCurrent();
  const name = capacityNameFor(selected);
  if (!selected.metadata.uid || !operationID) throw new Error('The selected Device has no incarnation to register.');
  if (!name) throw new Error('The selected Device names no planned slot.');
  if (!location) throw new Error('Choose a Location.');
  if (pool !== undefined && !POOL_PATTERN.test(pool)) throw new Error(`Pool name: ${POOL_MESSAGE}`);
  if (ineligibleReason(selected)) throw new Error(ineligibleReason(selected));
  if (!await registrationPermission()) throw new ApiError(403, 'Capacity registration permission is denied or unavailable.');
  operation.assertCurrent();
  const current = await proxyFetch<Device>(PROVIDER_PROJECT, `${devicesPath}/${encodeURIComponent(selected.metadata.name)}`);
  operation.assertCurrent();
  if (ineligibleReason(current) || current.metadata.uid !== selected.metadata.uid || current.metadata.resourceVersion !== selected.metadata.resourceVersion || current.spec.claimRef?.name !== name) throw new Error('The selected Device changed. Close the form, inspect inventory, and explicitly select it again. No registration was dispatched.');
  const body: MachineCapacity & { apiVersion: string; kind: string } = {
    apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'MachineCapacity',
    metadata: { name, namespace: 'default', ...(pool && { labels: { [CAPACITY_POOL_LABEL]: pool } }), annotations: { [REGISTRATION_DEVICE_UID]: selected.metadata.uid!, [REGISTRATION_DEVICE_VERSION]: selected.metadata.resourceVersion!, [REGISTRATION_OPERATION]: operationID } },
    spec: { deviceClaimRef: { name }, deviceRef: { name: selected.metadata.name }, allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain', locationRef: { name: location } },
  };
  await operation.settle();
  operation.dispatch();
  try {
    const result = await proxyFetch<MachineCapacity>(PROVIDER_PROJECT, `${capacitiesPath}?fieldManager=fleet-capacity-registration&fieldValidation=Strict`, { method: 'POST', body });
    operation.assertCurrent();
    if (!result.metadata.uid || result.metadata.name !== name || result.metadata.namespace !== 'default' || result.metadata.annotations?.[REGISTRATION_OPERATION] !== operationID || result.metadata.annotations?.[REGISTRATION_DEVICE_UID] !== selected.metadata.uid || result.metadata.annotations?.[REGISTRATION_DEVICE_VERSION] !== selected.metadata.resourceVersion || result.spec.deviceClaimRef?.name !== name || result.spec.deviceRef?.name !== selected.metadata.name || result.spec.allocationPolicy !== 'Disabled' || result.spec.reclaimPolicy !== 'Retain' || result.spec.cleaningPolicyRef.name !== '' || result.spec.locationRef?.name !== location || (pool !== undefined && result.metadata.labels?.[CAPACITY_POOL_LABEL] !== pool)) throw new Error('The returned record does not match the exact requested binding.');
    return result;
  } catch (error) {
    // Refused outright, so nothing was created.
    if (fleetRefusal(error)) throw error;
    throw new RegistrationUnknown(name, operationID, error instanceof ApiError ? `The API answered ${writeFailure(error).reason}.` : error instanceof Error ? error.message : 'The API did not return a confirmed result.');
  }
}

/** What a planned slot is marked as capacity with: the machine type it is expected to provide, its pool and Location, and when it is expected. */
export interface PlannedPlace extends RegistrationPlace {
  /** The MachineProfile the slot's machine is expected to satisfy. */
  profile: string;
  /** YYYY-MM-DD; staff only. */
  expectedDelivery?: string;
}

const DATE_PATTERN = /^\d{4}-\d{2}-\d{2}$/;

/**
 * The capacity a planned slot is marked as: named after its DeviceClaim, no
 * Device, Disabled, with the expected machine type. Admission refuses a
 * planned capacity that is not Disabled, so it is never for sale.
 */
export function plannedCapacityBody(claim: Pick<DeviceClaim, 'metadata'>, operationID: string, { pool, location, profile, expectedDelivery }: PlannedPlace): MachineCapacity & { apiVersion: string; kind: string } {
  const name = claim.metadata.name;
  return {
    apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'MachineCapacity',
    metadata: { name, namespace: 'default', ...(pool && { labels: { [CAPACITY_POOL_LABEL]: pool } }), annotations: { [REGISTRATION_OPERATION]: operationID } },
    spec: {
      deviceClaimRef: { name },
      expectedMachineProfileRef: { name: profile },
      ...(expectedDelivery && { expectedDelivery }),
      allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain', locationRef: { name: location },
    },
  };
}

/** Marks a planned slot as capacity. Nothing on any hardware changes. */
export async function registerPlannedCapacity(claim: DeviceClaim, operationID: string, place: PlannedPlace): Promise<MachineCapacity> {
  const name = claim.metadata.name;
  if (!name || claim.metadata.namespace !== 'default' || claim.metadata.deletionTimestamp) throw new Error('The planned slot is unavailable or being deleted.');
  if (!operationID) throw new Error('No client operation to register under.');
  if (!place.profile) throw new Error('Choose the expected machine type.');
  if (!place.location) throw new Error('Choose a Location.');
  if (place.pool !== undefined && !POOL_PATTERN.test(place.pool)) throw new Error(`Pool name: ${POOL_MESSAGE}`);
  if (place.expectedDelivery && !DATE_PATTERN.test(place.expectedDelivery)) throw new Error('Expected delivery is a date, YYYY-MM-DD.');
  const body = plannedCapacityBody(claim, operationID, place);
  if (FIXTURES) return (await import('./fixtures')).fixtureCapacities.create(body);
  try {
    return await proxyFetch<MachineCapacity>(PROVIDER_PROJECT, `${capacitiesPath}?fieldManager=fleet-capacity-registration&fieldValidation=Strict`, { method: 'POST', body });
  } catch (error) {
    if (error instanceof ApiError && error.status >= 400 && error.status < 500) throw error;
    throw new RegistrationUnknown(name, operationID, error instanceof ApiError ? `The API answered ${writeFailure(error).reason}.` : error instanceof Error ? error.message : 'The API did not return a confirmed result.');
  }
}

/**
 * The one write that attaches an arrived server to its slot's planned
 * capacity: spec.deviceRef, with the Device incarnation and version pinned in
 * the same annotations registration sends, guarded by the capacity's version.
 * Nothing else is re-entered: the pool, Location and reservation stay.
 */
export function attachPatch(capacity: { resourceVersion?: string }, device: Pick<Device, 'metadata'>) {
  return {
    metadata: { resourceVersion: capacity.resourceVersion, annotations: { [REGISTRATION_DEVICE_UID]: device.metadata.uid!, [REGISTRATION_DEVICE_VERSION]: device.metadata.resourceVersion! } },
    spec: { deviceRef: { name: device.metadata.name } },
  };
}

/** Why the Device cannot be attached to the capacity, or undefined when it can. */
export function attachRefusal(capacity: { deviceClaim?: string; planned?: boolean; resourceVersion?: string }, device: Device): string | undefined {
  if (!capacity.planned) return 'A server is already attached.';
  if (!capacity.resourceVersion) return 'The capacity was read without a version, so a write cannot be guarded.';
  if (device.spec.claimRef?.name !== capacity.deviceClaim) return 'The server is not recorded at this slot.';
  return ineligibleReason(device);
}

/** Attaches the arrived Device, read again first so a changed Device is never attached silently. */
export async function attachDevice(capacity: { name: string; namespace?: string; deviceClaim?: string; planned?: boolean; resourceVersion?: string }, selected: Device): Promise<void> {
  const refused = attachRefusal(capacity, selected);
  if (refused) throw new Error(refused);
  const path = `/apis/metal.datumapis.com/v1alpha1/namespaces/${encodeURIComponent(capacity.namespace ?? '')}/machinecapacities/${encodeURIComponent(capacity.name)}`;
  if (FIXTURES) {
    (await import('./fixtures')).fixtureCapacities.patch(capacity.namespace ?? '', capacity.name, attachPatch(capacity, selected));
    return;
  }
  const current = await proxyFetch<Device>(PROVIDER_PROJECT, `${devicesPath}/${encodeURIComponent(selected.metadata.name)}`);
  if (current.metadata.uid !== selected.metadata.uid || current.metadata.resourceVersion !== selected.metadata.resourceVersion || attachRefusal(capacity, current)) throw new ApiError(409, 'The server changed. Nothing was attached.');
  await proxyFetch<unknown>(PROVIDER_PROJECT, path, { method: 'PATCH', contentType: 'application/merge-patch+json', body: attachPatch(capacity, current) });
}
