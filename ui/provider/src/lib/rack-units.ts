// A rack's units by what the records say occupies them (proposal slice N3):
// a server, another device, a planned slot with no device yet, or nothing
// recorded. Blank units are never called free: a unit no record names is
// "not recorded", because the records cannot tell an empty unit from an
// unrecorded one. Pure functions, so the elevation, the rack's counts and
// the facility's totals read one classification.

import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { equipmentGeometry, type EquipmentPlacement } from './device-placement';

export type UnitKind = 'server' | 'other' | 'planned' | 'unrecorded';

/** When two records name one unit, the stronger kind wins: a recorded device over a plan. */
const RANK: Record<Exclude<UnitKind, 'unrecorded'>, number> = { server: 3, other: 2, planned: 1 };

export interface RackUnitCounts {
  height: number;
  server: number;
  other: number;
  planned: number;
  unrecorded: number;
  /** Servers plus other devices. */
  used: number;
}

/** What a placement occupies its units with: a planned slot with no device, else a server or another device. */
export function placementKind(slot: EquipmentPlacement, isServer: (device: Device) => boolean): Exclude<UnitKind, 'unrecorded'> {
  if (!slot.devices.length) return 'planned';
  return slot.devices.some(isServer) ? 'server' : 'other';
}

/**
 * Each unit's kind, by unit number, across both faces: a unit is used when
 * any record places equipment in it, on either face. Undefined when the rack
 * height is not recorded, so nothing is counted against an invented height.
 */
export function rackUnitKinds(rack: PhysicalRecord, slots: EquipmentPlacement[], isServer: (device: Device) => boolean): Map<number, UnitKind> | undefined {
  const height = rack.spec.heightUnits;
  if (!height) return undefined;
  const kinds = new Map<number, UnitKind>();
  for (let unit = 1; unit <= height; unit++) kinds.set(unit, 'unrecorded');
  for (const slot of slots) {
    const geometry = equipmentGeometry(slot, rack);
    if (!geometry) continue;
    const kind = placementKind(slot, isServer);
    for (let unit = geometry.position; unit < geometry.position + geometry.height; unit++) {
      const seen = kinds.get(unit)!;
      if (seen === 'unrecorded' || RANK[kind] > RANK[seen]) kinds.set(unit, kind);
    }
  }
  return kinds;
}

/** The rack's unit counts; undefined without a recorded height. */
export function rackUnitCounts(rack: PhysicalRecord, slots: EquipmentPlacement[], isServer: (device: Device) => boolean): RackUnitCounts | undefined {
  const kinds = rackUnitKinds(rack, slots, isServer);
  if (!kinds) return undefined;
  const counts: RackUnitCounts = { height: kinds.size, server: 0, other: 0, planned: 0, unrecorded: 0, used: 0 };
  for (const kind of kinds.values()) counts[kind]++;
  counts.used = counts.server + counts.other;
  return counts;
}

/** Totals over racks; racks without a recorded height are counted apart, never as zero units. */
export function sumUnitCounts(counts: (RackUnitCounts | undefined)[]): RackUnitCounts & { unmeasured: number } {
  const total = { height: 0, server: 0, other: 0, planned: 0, unrecorded: 0, used: 0, unmeasured: 0 };
  for (const count of counts) {
    if (!count) { total.unmeasured++; continue; }
    for (const key of ['height', 'server', 'other', 'planned', 'unrecorded', 'used'] as const) total[key] += count[key];
  }
  return total;
}
