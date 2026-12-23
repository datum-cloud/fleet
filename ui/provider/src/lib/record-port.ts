// Add to record: copies one network port the BMC reports, its name and MAC
// address, onto the Device's spec.interfaces, so install settings can name it.
// It changes the record only, never the server. The name is the BMC's: the
// allocator looks the port up by whatever name install settings hold. Only a
// plan without a burn-in method needs the name "primary".
//
// The API server refuses a MAC address or name twice on one Device, and knows
// nothing of other Devices, so that check is here. The NetBox importer applies
// the same list without force, and it merges by name, so it leaves this entry.
import { LABEL_IMPORT_SOURCE } from './commissioning-plan';
import type { Device } from '../../../shared/fleet-api';
import { INSTALL_SETTINGS_WORDS as I } from '../../../shared/wording';
import { ApiError, PROVIDER_PROJECT, USE_FIXTURES, proxyFetch } from './api';
import { DISCOVERY_MAX_AGE_MS, comparedSystem, staleReason } from './device-discovery';
import { canCorrectPlacement } from './device-placement-edit';
import { labelWithModel } from './display-names';
import { fleetRefusal, readFailure } from './failure';
import { fetchInstallDevice } from './install-settings';
import { canonicalMac, unusableMac } from './mac-address';
import { INVENTORY_FIELD_MANAGER, inventoryPermission } from './inventory-management';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import type { InventoryOperation } from './inventory-operation';
import { readInventoryReference } from './inventory-read-access';
import { capacityDevices } from './reservation';

const A = I.addPort;
/** The CRD's limits on spec.interfaces. */
const MAX_PORTS = 32;
const MAX_NAME = 63;

/** A port only the BMC reports. */
export interface UnrecordedPort {
  name: string;
  /** In the record's form: lower case with colons. */
  mac: string;
  /** Why it cannot be added; absent when it can. */
  problem?: string;
}

/** Another Device has the port's MAC address, or that could not be checked; the message says which. */
export class PortCheckError extends Error {}

/**
 * Why no port of this Device can be added, or undefined. The ports are the
 * BMC's, so the BMC must be this server's. A match from an earlier generation
 * counts: identity cannot change, a new BMC address makes the read stale, and
 * adding one port must not block the next until discovery runs again.
 */
function recordProblem(device: Device): string | undefined {
  if (!canCorrectPlacement(device)) return A.notEditable;
  const inventory = device.status?.discovery?.inventory;
  const matched = device.status?.conditions?.find((condition) => condition.type === 'IdentityMatched');
  if (!inventory || !comparedSystem(device) || staleReason(inventory, device) || matched?.status !== 'True') return A.identity;
  // By Fleet's own rule for a current read; NaN, for no time, is not current.
  if (!(Date.now() - Date.parse(inventory.observedAt) <= DISCOVERY_MAX_AGE_MS)) return A.old;
  if ((device.spec.interfaces ?? []).length >= MAX_PORTS) return A.full;
  return undefined;
}

/** The ports the BMC reports on the Device's own system whose MAC address its record does not have. */
export function unrecordedPorts(device: Device): UnrecordedPort[] {
  const nics = comparedSystem(device)?.networkInterfaces ?? [];
  const ports = device.spec.interfaces ?? [];
  const recorded = ports.map((port) => port.macAddress && canonicalMac(port.macAddress));
  const blocked = recordProblem(device);
  const macs = nics.map((nic) => nic.macAddress && canonicalMac(nic.macAddress));
  return nics.flatMap((nic, index) => {
    const mac = macs[index];
    if (!mac || recorded.includes(mac)) return [];
    const problem = blocked
      ?? (unusableMac(mac) ? A.badMac
        : macs.filter((other) => other === mac).length > 1 ? A.sharedMac
          : device.spec.unmappedMACAddresses?.some((other) => canonicalMac(other) === mac) ? A.unmapped
            : !nic.id || [...nic.id].length > MAX_NAME ? I.portIssue.longName
              : ports.some((port) => port.name === nic.id) || nics.filter((other) => other.id === nic.id).length > 1 ? A.nameTaken : undefined);
    return [{ name: nic.id, mac, ...(problem && { problem }) }];
  });
}

const canAdd = (device: Device, port: UnrecordedPort) => unrecordedPorts(device).some((item) => !item.problem && item.name === port.name && item.mac === port.mac);

/** Whether the NetBox importer writes this Device, so it may later record the port itself. */
export const imported = (device: Device) => !!device.metadata.labels?.[LABEL_IMPORT_SOURCE];

/**
 * The other Devices that have the MAC address, on their record or by their
 * BMC. A Retired one counts: its release wipe may still network boot it by
 * that address, and its record keeps a new one of the same server off sale.
 */
export function devicesWithMac(devices: Device[], device: Device, mac: string): Device[] {
  return devices.filter((other) => {
    if (other.metadata.name === device.metadata.name) return false;
    const { systems = [], managers = [] } = other.status?.discovery?.inventory ?? {};
    return [
      ...(other.spec.interfaces ?? []).map((port) => port.macAddress),
      ...(other.spec.unmappedMACAddresses ?? []),
      ...[...systems, ...managers].flatMap((part) => part.networkInterfaces ?? []).map((nic) => nic.macAddress),
    ].some((value) => !!value && canonicalMac(value) === mac);
  });
}

/** Reads every Device now and throws when another one has the MAC address, or when they cannot be read. */
export async function checkMacFree(device: Device, mac: string): Promise<true> {
  const devices = await capacityDevices().catch((error) => {
    if (error instanceof ApiError && error.status === 401) throw error;
    throw new PortCheckError(A.unchecked(readFailure(error).reason));
  });
  const taken = devicesWithMac(devices, device, mac);
  const active = taken.filter((other) => other.spec.lifecycle !== 'Retired');
  if (active.length) throw new PortCheckError(A.taken(active.map(labelWithModel).join(', ')));
  if (taken.length) throw new PortCheckError(A.takenRetired(taken.map(labelWithModel).join(', ')));
  return true;
}

/**
 * What the confirm step opens with: the record as it is now, after every
 * check. Discovery writes the Device's status soon after a port is added,
 * which changes its version, so the read the list was made from is too old
 * to guard the next port's write with.
 */
export async function openRecordPort(device: Device, port: UnrecordedPort): Promise<Device> {
  const { name, namespace, uid } = device.metadata;
  const current = await fetchInstallDevice({ namespace, device: name });
  if (current.metadata.uid !== uid || !canAdd(current, port)) throw new PortCheckError(A.outcome.changed);
  await checkMacFree(current, port.mac);
  return current;
}

/** Whether this staff user may change Device records. */
export const recordPortPermission = async (name?: string) => USE_FIXTURES || inventoryPermission('Device', INVENTORY_NAMESPACE, 'patch', name);

/** The JSON patch: one entry added, against the exact record read. */
export function portPatch(device: Device, { name, mac }: UnrecordedPort) {
  const entry = { name, macAddress: mac };
  return [
    { op: 'test', path: '/metadata/uid', value: device.metadata.uid },
    { op: 'test', path: '/metadata/resourceVersion', value: device.metadata.resourceVersion },
    device.spec.interfaces ? { op: 'add', path: '/spec/interfaces/-', value: entry } : { op: 'add', path: '/spec/interfaces', value: [entry] },
  ];
}

/** Adds the port to the record `original` was read as, and returns the record saved. Every check runs again first. */
export async function recordPort(original: Device, port: UnrecordedPort, operation: InventoryOperation): Promise<Device> {
  const changed = () => new ApiError(409, A.outcome.changed);
  operation.assertCurrent();
  const { name, namespace = '' } = original.metadata;
  if (!await recordPortPermission(name)) throw new ApiError(403, A.denied);
  operation.assertCurrent();
  const current = USE_FIXTURES ? original : await readInventoryReference<Device>('Device', namespace, name, operation);
  if (current.metadata.uid !== original.metadata.uid || current.metadata.resourceVersion !== original.metadata.resourceVersion) throw changed();
  if (!canAdd(current, port)) throw changed();
  await checkMacFree(current, port.mac);
  await operation.settle();
  operation.dispatch();
  if (USE_FIXTURES) return (await import('./inventory-fixtures')).addFixturePort(name, { name: port.name, macAddress: port.mac });
  const saved = await proxyFetch<Device>(PROVIDER_PROJECT, `/apis/fleet.datumapis.com/v1alpha1/namespaces/${encodeURIComponent(namespace)}/devices/${encodeURIComponent(name)}?fieldManager=${INVENTORY_FIELD_MANAGER}&fieldValidation=Strict`, {
    method: 'PATCH', contentType: 'application/json-patch+json', body: portPatch(current, port),
  }).catch((error) => {
    operation.assertCurrent();
    // A failed `test` in a JSON patch answers 422, as a refused value does.
    if (error instanceof ApiError && error.status === 422 && !fleetRefusal(error)) throw changed();
    throw error;
  });
  operation.assertCurrent();
  if (saved?.metadata?.uid !== original.metadata.uid || !saved.spec?.interfaces?.some((item) => item.name === port.name && item.macAddress === port.mac)) throw new Error('The save outcome could not be confirmed.');
  return saved;
}
