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
// no capacity is a row too, so it can be marked as capacity.
//
// Which Devices are servers is a heuristic until Devices carry a role
// (proposal slice N9): a Device with a BMC endpoint, a Device a
// MachineCapacity names, or a Device of the same model as one of those. The
// Devices list's "All servers" filter uses the same test (deviceUsage), so
// both pages count the same servers.

import type { Device, DeviceClaim } from '../../../shared/fleet-api';
import type { MachineCapacity } from '../types';
import { isServer } from './capacity-registration';
import { sameModelAsServer } from './device-capacity';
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

const modelOf = (identity: { manufacturer?: string; model?: string }) => `${(identity.manufacturer ?? '').trim().toLowerCase()}/${(identity.model ?? '').trim().toLowerCase()}`;

/**
 * Whether a planned slot with no Device is for a server: its expected model is
 * one a listed server Device has, or no listed Device has it at all (a model
 * not delivered anywhere yet). A model only switches, PDUs or panels have is
 * not a server.
 */
export function plannedServerSlot(claim: Pick<DeviceClaim, 'spec'>, devices: Device[]): boolean {
  const model = modelOf(claim.spec.expectedIdentity);
  const same = devices.filter((device) => modelOf(device.spec.identity) === model);
  if (!same.length) return true;
  return same.some((device) => device.spec.role === 'server' || isServer(device) || sameModelAsServer(device, devices));
}

/**
 * Joins capacities to Devices and planned slots. `devices` undefined means
 * the Device list has not been read (or could not be): every capacity is then
 * its own row, and nothing is said about a Device it may or may not have.
 * `claims` undefined lists no planned slot without a capacity.
 */
export function joinServers<C extends Joinable>(capacities: C[], devices: Device[] | undefined, claims?: DeviceClaim[]): ServerJoin<C>[] {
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
    if (!isServer(device, named.length > 0) && !sameModelAsServer(device, devices)) continue;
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
    if (occupied.has(slot.metadata.name) || named.has(slot.metadata.name) || slot.metadata.deletionTimestamp || !plannedServerSlot(slot, devices)) continue;
    rows.push({ slot });
  }
  return rows;
}
