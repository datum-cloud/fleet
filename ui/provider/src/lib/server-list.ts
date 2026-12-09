// One row per physical server on the Servers page. A server is a Device that
// is a server, joined to the MachineCapacity that names it (its sale
// settings), or a MachineCapacity that no listed Device backs. Each Device
// and each MachineCapacity lands in exactly one row, so one box never shows
// twice under two names.
//
// Which Devices are servers is a heuristic until Devices carry a role
// (proposal slice N9): a Device with a BMC endpoint, a Device a
// MachineCapacity names, or a Device of the same model as one of those. The
// Devices list's "All servers" filter uses the same test (deviceUsage), so
// both pages count the same servers.

import type { Device } from '../../../shared/fleet-api';
import type { MachineCapacity } from '../types';
import { isServer } from './capacity-registration';
import { sameModelAsServer } from './device-capacity';
import { INVENTORY_NAMESPACE } from './inventory-namespace';

export interface ServerJoin<C extends Pick<MachineCapacity, 'name' | 'namespace' | 'device'> = MachineCapacity> {
  /** The server's Device, when the inventory records one. */
  device?: Device;
  /** Its sale record. Absent for a server nobody has registered yet. */
  capacity?: C;
  /**
   * Further sale records that name the same Device. Admission allows one per
   * Device, so more than one is a record problem; the row shows the first and
   * says so, rather than listing the server twice.
   */
  extra?: C[];
}

/**
 * Joins capacities to Devices. `devices` undefined means the Device list has
 * not been read (or could not be): every capacity is then its own row, and
 * nothing is said about a Device it may or may not have.
 */
export function joinServers<C extends Pick<MachineCapacity, 'name' | 'namespace' | 'device'>>(capacities: C[], devices: Device[] | undefined): ServerJoin<C>[] {
  if (!devices) return capacities.map((capacity) => ({ capacity }));
  const byDevice = new Map<string, C[]>();
  for (const capacity of capacities) {
    if (capacity.namespace !== INVENTORY_NAMESPACE || !capacity.device) continue;
    byDevice.set(capacity.device, [...(byDevice.get(capacity.device) ?? []), capacity]);
  }
  const joined = new Set<C>();
  const rows: ServerJoin<C>[] = [];
  for (const device of devices) {
    if (device.metadata.namespace !== INVENTORY_NAMESPACE) continue;
    const named = byDevice.get(device.metadata.name) ?? [];
    if (!isServer(device, named.length > 0) && !sameModelAsServer(device, devices)) continue;
    const [capacity, ...extra] = named;
    for (const item of named) joined.add(item);
    rows.push({ device, ...(capacity && { capacity }), ...(extra.length && { extra }) });
  }
  for (const capacity of capacities) if (!joined.has(capacity)) rows.push({ capacity });
  return rows;
}
