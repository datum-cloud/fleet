// What one site is on the Sites page. Fleet records a Site with the
// facilities it groups (Site.spec.facilityRefs), and each Rack, planned slot
// and reported placement names a facility, never a Site. So a site page is
// keyed by a Site's record name and covers every facility it groups; a
// facility that no Site groups has a page of its own, keyed by the
// facility's record name.

import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { effectiveFunction } from './hardware-catalog';
import { codeOf, type FacilitySummary, type ServerPlacement } from './server-placement';

export interface SiteRack { name: string; label: string; facility: string; units?: number }

export interface SiteScope {
  /** The address key: a Site's record name, or a facility's when no Site groups it. */
  key: string;
  /** The page's title: the Site's code, else the facility's. */
  title: string;
  /** The Site's display name, when it has one apart from its code. */
  subtitle?: string;
  facilities: FacilitySummary[];
  racks: SiteRack[];
  /** The Location each facility names (Facility.spec.locationRef), by record name. */
  locations: string[];
}

/** The site page's address for a facility card: its Site, else the facility itself. */
export const siteKeyOf = (facility: FacilitySummary) => facility.site?.name ?? facility.name;

/** The site a page key names, or undefined when it names no Site and no facility. */
export function siteScope(key: string, facilities: Map<string, FacilitySummary>, records: PhysicalRecord[] = []): SiteScope | undefined {
  const site = records.find((record) => record.kind === 'Site' && record.metadata.name === key);
  const members = site
    ? (site.spec.facilityRefs ?? []).flatMap((ref) => facilities.get(ref.name) ?? [])
    : facilities.has(key) ? [facilities.get(key)!] : [];
  if (!site && !members.length) return undefined;
  const memberNames = new Set(members.map((facility) => facility.name));
  const racks = records
    .filter((record) => record.kind === 'Rack' && memberNames.has(record.spec.facilityRef?.name ?? ''))
    .map((rack) => ({ name: rack.metadata.name, label: (rack.spec.displayName ?? rack.metadata.name).replace(/^Rack /, ''), facility: rack.spec.facilityRef!.name, ...(rack.spec.heightUnits && { units: rack.spec.heightUnits }) }))
    .sort((a, b) => a.label.localeCompare(b.label, undefined, { numeric: true }));
  const locations = [...new Set(records.filter((record) => record.kind === 'Facility' && memberNames.has(record.metadata.name)).flatMap((record) => (record.spec.locationRef ? [record.spec.locationRef.name] : [])))];
  const title = site ? codeOf(site) : members[0].code;
  const named = site?.spec.displayName ?? members[0]?.title;
  return { key, title, ...(named && named !== title && { subtitle: named }), facilities: members, racks, locations };
}

export type EquipmentFunction = 'network' | 'power' | 'passive' | 'unclassified';
export const EQUIPMENT_FUNCTIONS: EquipmentFunction[] = ['network', 'power', 'passive', 'unclassified'];

export interface SiteDevice { device: Device; fn: EquipmentFunction; placement: ServerPlacement }

/**
 * The Devices at the site that are not servers, by effective function (the
 * Device's own, else its hardware model's class). A Device is at the site
 * only by a reported placement or its planned slot: the name guesses the
 * Servers list uses for a server's facility are left out here. `isServer` is
 * the Servers list's own test, so a Device is never in both sections.
 */
export function siteEquipment(devices: Device[], scope: SiteScope, types: PhysicalRecord[] | undefined, placementOf: (device: Device) => ServerPlacement, isServer: (device: Device) => boolean): SiteDevice[] {
  const members = new Set(scope.facilities.map((facility) => facility.name));
  return devices.flatMap((device): SiteDevice[] => {
    const placement = placementOf(device);
    if (!placement.facility || !members.has(placement.facility.name) || (placement.via !== 'reported' && placement.via !== 'plan')) return [];
    if (isServer(device)) return [];
    const fn = effectiveFunction(device, types);
    return [{ device, fn: fn === 'network' || fn === 'power' || fn === 'passive' ? fn : 'unclassified', placement }];
  }).sort((a, b) => (a.placement.rack?.label ?? '￿').localeCompare(b.placement.rack?.label ?? '￿', undefined, { numeric: true }) || (b.placement.position ?? -1) - (a.placement.position ?? -1));
}
