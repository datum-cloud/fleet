// A site's racks, facility by facility (Site > Facility > Rack > Device):
// each rack's units from the same classification the Rack page draws
// (rack-units.ts), the Devices placed in it by function, and the Devices a
// placement puts at a facility but in no rack.

import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import type { EquipmentPlacement } from './device-placement';
import { rackUnitCounts, type RackUnitCounts } from './rack-units';
import type { FacilitySummary, ServerPlacement } from './server-placement';
import type { EquipmentFunction, SiteScope } from './site-scope';

export type RackFunction = 'server' | EquipmentFunction;
export const RACK_FUNCTIONS: RackFunction[] = ['server', 'network', 'power', 'passive', 'unclassified'];

export interface RackDevice { device: Device; fn: RackFunction; placement: ServerPlacement }

export interface SiteRack {
  name: string;
  label: string;
  /** Recorded height in units; absent when the rack records none. */
  height?: number;
  /** Units by what occupies them; undefined without a height, or while placements are unreadable. */
  units?: RackUnitCounts;
  byFunction: Record<RackFunction, number>;
  /** Top of the rack first; Devices with no recorded unit last. */
  devices: RackDevice[];
}

export interface FacilityRacks { facility: FacilitySummary; racks: SiteRack[]; unracked: RackDevice[] }

const tally = (devices: RackDevice[]) => Object.fromEntries(RACK_FUNCTIONS.map((fn) => [fn, devices.filter((item) => item.fn === fn).length])) as Record<RackFunction, number>;
const top = (item: RackDevice) => (item.placement.position === undefined ? -1 : item.placement.position + (item.placement.height ?? 1) - 1);

/**
 * The site's facilities, each with its racks (by label) and its unracked
 * Devices. A Device is at a facility only by its reported placement or its
 * planned slot, as on the rest of the site page. `slots` are Inventory's
 * equipment placements; undefined leaves every rack's units unknown.
 */
export function siteRacks(scope: SiteScope, records: PhysicalRecord[], devices: Device[], slots: EquipmentPlacement[] | undefined, placementOf: (device: Device) => ServerPlacement, fnOf: (device: Device) => RackFunction, isServer: (device: Device) => boolean): FacilityRacks[] {
  const rackRecords = new Map(records.filter((record) => record.kind === 'Rack').map((record) => [record.metadata.name, record]));
  const placed = devices.flatMap((device): (RackDevice & { facility: string })[] => {
    const placement = placementOf(device);
    if (!placement.facility || (placement.via !== 'reported' && placement.via !== 'plan')) return [];
    return [{ device, fn: fnOf(device), placement, facility: placement.facility.name }];
  });
  return scope.facilities.map((facility) => {
    const here = placed.filter((item) => item.facility === facility.name);
    const racks = scope.racks.filter((rack) => rack.facility === facility.name).map((rack): SiteRack => {
      const inRack = here.filter((item) => item.placement.rack?.name === rack.name).sort((a, b) => top(b) - top(a) || (a.placement.face ?? '').localeCompare(b.placement.face ?? ''));
      const record = rackRecords.get(rack.name);
      const units = record && slots ? rackUnitCounts(record, slots.filter((slot) => slot.placement.rackRef?.name === rack.name), isServer) : undefined;
      return { name: rack.name, label: rack.label, ...(rack.units && { height: rack.units }), ...(units && { units }), byFunction: tally(inRack), devices: inRack };
    });
    const known = new Set(racks.map((rack) => rack.name));
    // A rack Fleet does not list (unreadable, or another facility's) leaves its Devices here rather than dropping them.
    const unracked = here.filter((item) => !item.placement.rack || !known.has(item.placement.rack.name));
    return { facility, racks, unracked };
  });
}

export const rackTally = tally;
