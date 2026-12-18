// One row per physical server on the Servers page. A server is a Device that
// is a server, joined to the MachineCapacity that names it (its sale
// settings), or a MachineCapacity that no listed Device backs. Each Device
// and each MachineCapacity lands in exactly one row, so one box never shows
// twice under two names.
//
// A capacity belongs to a rack slot (its DeviceClaim) and names a Device only
// once one is attached. A planned capacity, with no Device, is its slot's
// row; the Devices recorded at that slot sit on that row, as candidates to
// attach, and never on a row of their own. A planned slot with no Device and
// no capacity is a row too, so it can be marked as capacity, but only when
// its hardware model's class is server.
//
// A Device is a server when a MachineCapacity names it, or when its effective
// function, its own or else its hardware model's class, is server. A BMC
// endpoint alone does not make one. The Devices list's "All servers" filter
// uses the same test (deviceUsage), so both pages count the same servers.

import type { Device, DeviceClaim, PhysicalRecord } from '../../../shared/fleet-api';
import type { MachineCapacity } from '../types';
import { serverDevice } from './device-capacity';
import { slotClass } from './hardware-catalog';
import { INVENTORY_NAMESPACE } from './inventory-namespace';

type Joinable = Pick<MachineCapacity, 'name' | 'namespace' | 'device' | 'deviceClaim' | 'planned'>;

export interface ServerJoin<C extends Joinable = MachineCapacity> {
  /** The server's Device, when the inventory records one attached (or the capacity is absent). */
  device?: Device;
  /** Its sale record. Absent for a server nobody has registered yet, and for a planned slot not marked as capacity. */
  capacity?: C;
  /**
   * Further sale records that name the same Device. Admission allows one per
   * Device, so more than one is a record problem; the row shows the first and
   * says so, rather than listing the server twice.
   */
  extra?: C[];
  /** The rack slot: a planned capacity's DeviceClaim, or a planned slot with no Device and no capacity. */
  slot?: DeviceClaim;
  /** Devices recorded at a planned capacity's slot, not Retired: what Attach server can attach. */
  arrived?: Device[];
}

/**
 * Whether a planned slot with no Device is for a server: its hardware model's
 * class is server. A model with another class, or none, or one that is not
 * listed, is not; nothing is inferred from other Devices. False too when the
 * models could not be read: the Servers page says so instead.
 */
export function plannedServerSlot(claim: DeviceClaim, types: PhysicalRecord[] | undefined): boolean {
  return slotClass(claim, types) === 'server';
}

/**
 * Joins capacities to Devices and planned slots. `devices` undefined means
 * the Device list has not been read (or could not be): every capacity is then
 * its own row, and nothing is said about a Device it may or may not have.
 * `claims` undefined lists no planned slot without a capacity. `types` are
 * the listed hardware models, which say what Devices and slots are for;
 * undefined, until read or when they cannot be read, lists neither a Device
 * that sets no function nor a planned slot without a capacity.
 */
export function joinServers<C extends Joinable>(capacities: C[], devices: Device[] | undefined, claims?: DeviceClaim[], types?: PhysicalRecord[]): ServerJoin<C>[] {
  const slots = new Map((claims ?? []).filter((claim) => claim.metadata.namespace === INVENTORY_NAMESPACE).map((claim) => [claim.metadata.name, claim]));
  const local = (capacity: C) => capacity.namespace === INVENTORY_NAMESPACE;
  if (!devices) return capacities.map((capacity) => ({ capacity, ...(local(capacity) && capacity.planned && capacity.deviceClaim && slots.has(capacity.deviceClaim) && { slot: slots.get(capacity.deviceClaim) }) }));
  const byDevice = new Map<string, C[]>();
  const plannedBySlot = new Map<string, C>();
  for (const capacity of capacities) {
    if (!local(capacity)) continue;
    if (capacity.device) byDevice.set(capacity.device, [...(byDevice.get(capacity.device) ?? []), capacity]);
    else if (capacity.planned && capacity.deviceClaim && !plannedBySlot.has(capacity.deviceClaim)) plannedBySlot.set(capacity.deviceClaim, capacity);
  }
  const joined = new Set<C>();
  const rows: ServerJoin<C>[] = [];
  const arrived = new Map<string, Device[]>();
  const occupied = new Set<string>();
  for (const device of devices) {
    if (device.metadata.namespace !== INVENTORY_NAMESPACE) continue;
    occupied.add(device.spec.claimRef?.name ?? '');
    const named = byDevice.get(device.metadata.name) ?? [];
    // A Device at a planned capacity's slot is a candidate on that row, not a row of its own.
    const planned = !named.length ? plannedBySlot.get(device.spec.claimRef?.name ?? '') : undefined;
    if (planned) {
      if ((device.spec.lifecycle ?? 'Active') !== 'Retired') arrived.set(planned.deviceClaim!, [...(arrived.get(planned.deviceClaim!) ?? []), device]);
      continue;
    }
    if (!serverDevice(device, types, named.length > 0)) continue;
    const [capacity, ...extra] = named;
    for (const item of named) joined.add(item);
    rows.push({ device, ...(capacity && { capacity }), ...(extra.length && { extra }) });
  }
  const named = new Set(capacities.filter(local).flatMap((capacity) => [capacity.deviceClaim, capacity.name]));
  for (const capacity of capacities) {
    if (joined.has(capacity)) continue;
    const slot = local(capacity) && capacity.planned && capacity.deviceClaim ? slots.get(capacity.deviceClaim) : undefined;
    const candidates = local(capacity) && capacity.planned && capacity.deviceClaim ? arrived.get(capacity.deviceClaim) : undefined;
    rows.push({ capacity, ...(slot && { slot }), ...(candidates && { arrived: candidates }) });
  }
  for (const slot of slots.values()) {
    if (occupied.has(slot.metadata.name) || named.has(slot.metadata.name) || slot.metadata.deletionTimestamp || !plannedServerSlot(slot, types)) continue;
    rows.push({ slot });
  }
  return rows;
}
