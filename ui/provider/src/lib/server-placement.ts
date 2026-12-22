// Where each server is (Site › Facility › Rack › U) and what model it is, for
// the Servers list's facets, groups and Server cell. The Sites, Facilities,
// Racks and Device types are read once, cached and not polled. A collection
// that cannot be read leaves its part of the placement to the references the
// Device carries, so a denied read never hides a server.

import { useQuery } from '@tanstack/react-query';
import { useCallback, useMemo } from 'react';
import type { Device, DeviceClaim, PhysicalRecord } from '../../../shared/fleet-api';
import { PLUGIN_ID, PROVIDER_PROJECT, fetchInventoryCollection, fleetScale } from './api';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { feedCapacity } from './power-capacity';

const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

const PLURALS = { Site: 'sites', Facility: 'facilities', Rack: 'racks', DeviceType: 'devicetypes', PowerFeed: 'powerfeeds' } as const;

/** A collection the placement read lists: a physical record kind, or the installation plans. */
export type PlacementCollection = keyof typeof PLURALS | 'DeviceClaim';

export async function placementRecords(): Promise<{ records: PhysicalRecord[]; claims: DeviceClaim[]; failed: boolean; unread: PlacementCollection[] }> {
  if (USE_FIXTURES) {
    const fixture = (await fleetScale())?.physical ? undefined : (await import('./inventory-fixtures')).inventoryFixture;
    const records = (await fleetScale())?.physical ?? fixture!.physical;
    return { records, claims: fixture?.claims ?? [], failed: false, unread: [] };
  }
  const [claims, ...results] = await Promise.allSettled([
    fetchInventoryCollection<DeviceClaim>('deviceclaims'),
    ...Object.entries(PLURALS).map(async ([kind, plural]) =>
      (await fetchInventoryCollection<PhysicalRecord>(plural)).map((record) => ({ ...record, kind: kind as PhysicalRecord['kind'] }))),
  ]);
  return {
    records: results.flatMap((result) => (result.status === 'fulfilled' ? result.value : [])),
    claims: claims.status === 'fulfilled' ? claims.value : [],
    failed: [claims, ...results].some((result) => result.status === 'rejected'),
    unread: [['DeviceClaim', claims] as const, ...Object.keys(PLURALS).map((kind, i) => [kind as PlacementCollection, results[i]] as const)]
      .flatMap(([kind, result]) => (result.status === 'rejected' ? [kind] : [])),
  };
}

export interface NamedPart {
  /** The record name: the facet and group key. */
  name: string;
  /** What staff read. */
  label: string;
  /** A facility's display name, beside its code. */
  title?: string;
}

/** One facility as the Fleet overview's card reads it: its site, racks and recorded power feeds. */
export interface FacilitySummary {
  name: string;
  code: string;
  title?: string;
  site?: NamedPart;
  racks: string[];
  feeds: number;
  /** Feeds whose supply rating is incomplete: they add nothing to the rated total. */
  unrated: number;
  /** The sum of the rated feeds at the 80% continuous limit, in VA. */
  continuousVA: number;
}

export function facilitySummaries(records: PhysicalRecord[] = []): Map<string, FacilitySummary> {
  const out = new Map<string, FacilitySummary>();
  const site = new Map<string, NamedPart>();
  for (const record of records.filter((r) => r.kind === 'Site')) for (const ref of record.spec.facilityRefs ?? []) site.set(ref.name, { name: record.metadata.name, label: codeOf(record) });
  for (const record of records.filter((r) => r.kind === 'Facility')) {
    const name = record.metadata.name;
    out.set(name, { name, code: codeOf(record), ...(record.spec.displayName && { title: record.spec.displayName }), ...(site.get(name) && { site: site.get(name) }), racks: [], feeds: 0, unrated: 0, continuousVA: 0 });
  }
  for (const record of records) {
    const facility = record.spec.facilityRef?.name;
    const entry = facility ? out.get(facility) : undefined;
    if (!entry) continue;
    if (record.kind === 'Rack') entry.racks.push(record.metadata.name);
    if (record.kind === 'PowerFeed') {
      entry.feeds++;
      const capacity = feedCapacity(record.spec.supply);
      if (capacity.continuousVA === undefined) entry.unrated++;
      else entry.continuousVA += capacity.continuousVA;
    }
  }
  return out;
}

/**
 * How a server's facility was found: its reported placement, its
 * installation plan, the sale record's Location or pool, or the Device's
 * name or labels. Anything but `reported` is an inference staff should see.
 */
export type PlacementSource = 'reported' | 'plan' | 'location' | 'pool' | 'device';

/** What else names where a server is, when its Device reports no placement. */
export interface PlacementHints {
  /** The sale record's Location name. */
  location?: string;
  /** The sale record's pool. */
  pool?: string;
  /** The row has no Device yet: a planned slot, or a planned capacity. Its slot, else its Location or pool, places it. */
  planned?: { slot?: DeviceClaim };
}

export interface ServerPlacement {
  site?: NamedPart;
  facility?: NamedPart;
  /** How the facility was found; absent when it was not. */
  via?: PlacementSource;
  rack?: NamedPart;
  position?: number;
  /** Units it spans from `position` up, from the same placement as the rack. */
  height?: number;
  /** The rack face it is mounted on, front or rear, from the same placement as the rack. */
  face?: string;
  model?: NamedPart;
}

export const codeOf = (record: PhysicalRecord) =>
  record.spec.code || record.spec.identifiers?.find((id) => id.type === 'PremisesCode')?.value || record.spec.displayName || record.metadata.name;

/**
 * The facility a name points at: a facility's code or record name, or the
 * code of a Site with exactly one facility, as a whole word of the name
 * ("gpu-x1-exc1" names EXC1). A word that points at two facilities
 * points at none.
 */
function facilityMatcher(records: PhysicalRecord[]): (text?: string) => string | undefined {
  const byWord = new Map<string, Set<string>>();
  const add = (word: string | undefined, facility: string) => {
    const key = word?.trim().toLowerCase();
    if (key) byWord.set(key, (byWord.get(key) ?? new Set()).add(facility));
  };
  for (const record of records.filter((r) => r.kind === 'Facility')) {
    add(record.metadata.name, record.metadata.name);
    add(codeOf(record), record.metadata.name);
  }
  for (const site of records.filter((r) => r.kind === 'Site')) {
    const members = site.spec.facilityRefs ?? [];
    if (members.length === 1) {
      add(codeOf(site), members[0].name);
      add(site.metadata.name, members[0].name);
    }
  }
  return (text) => {
    if (!text) return undefined;
    const lower = text.toLowerCase();
    for (const word of [lower, ...lower.split(/[^a-z0-9]+/)]) {
      const found = byWord.get(word);
      if (found?.size === 1) return [...found][0];
    }
    return undefined;
  };
}

/**
 * A function from a Device to its placement, built from the records read.
 * The facility comes from the first of: the reported rack or facility, the
 * installation plan's rack or facility, the sale record's Location, its
 * pool, then the Device's name, display name and labels. A planned server has
 * no Device: its slot is its installation plan, and places it the same way.
 */
export function placementIndex(records: PhysicalRecord[] = [], claims: DeviceClaim[] = []): (device?: Device, hints?: PlacementHints) => ServerPlacement {
  const byKind = (kind: PhysicalRecord['kind']) => new Map(records.filter((r) => r.kind === kind).map((r) => [r.metadata.name, r]));
  const facilities = byKind('Facility');
  const racks = byKind('Rack');
  const types = byKind('DeviceType');
  const plans = new Map(claims.map((claim) => [claim.metadata.name, claim]));
  const siteOfFacility = new Map<string, PhysicalRecord>();
  for (const site of records.filter((r) => r.kind === 'Site')) for (const ref of site.spec.facilityRefs ?? []) siteOfFacility.set(ref.name, site);
  const match = facilityMatcher(records);
  const inferred = (device: Device | undefined, plan: DeviceClaim['spec']['placement'] | undefined, hints: PlacementHints): { facility: string; via: PlacementSource } | undefined => {
    const planned = plan?.facilityRef?.name ?? (plan?.rackRef ? racks.get(plan.rackRef.name)?.spec.facilityRef?.name : undefined);
    if (planned) return { facility: planned, via: 'plan' };
    const byLocation = match(hints.location);
    if (byLocation) return { facility: byLocation, via: 'location' };
    const byPool = match(hints.pool);
    if (byPool) return { facility: byPool, via: 'pool' };
    for (const text of device ? [device.metadata.name, device.spec.displayName, ...Object.values(device.metadata.labels ?? {})] : []) {
      const found = match(text);
      if (found) return { facility: found, via: 'device' };
    }
    return undefined;
  };
  return (device, hints = {}) => {
    if (device ? device.metadata.namespace !== INVENTORY_NAMESPACE : !hints.planned) return {};
    const claim = device ? (device.spec.claimRef && plans.get(device.spec.claimRef.name)) : hints.planned?.slot;
    const plan = claim?.spec.placement;
    // The rack and unit are the reported ones, else the installation plan's (the elevation's planned-slot fallback).
    const reportedPlace = device?.spec.reportedPlacement;
    const planPlace = reportedPlace?.rackRef ? undefined : plan;
    const placed = reportedPlace;
    const rackRef = reportedPlace?.rackRef ?? planPlace?.rackRef;
    const unit = reportedPlace?.rackRef ? reportedPlace.position : planPlace?.position;
    const rackRecord = rackRef ? racks.get(rackRef.name) : undefined;
    const reported = placed?.facilityRef?.name ?? (placed?.rackRef ? racks.get(placed.rackRef.name)?.spec.facilityRef?.name : undefined);
    const guess = reported ? undefined : inferred(device, plan, hints);
    const facilityName = reported ?? guess?.facility;
    const facilityRecord = facilityName ? facilities.get(facilityName) : undefined;
    const siteRecord = facilityName ? siteOfFacility.get(facilityName) : undefined;
    const typeName = (device ?? claim)?.spec.deviceTypeRef?.name;
    const typeRecord = typeName ? types.get(typeName) : undefined;
    const modelName = typeName ?? device?.spec.identity.model;
    return {
      ...(siteRecord && { site: { name: siteRecord.metadata.name, label: codeOf(siteRecord) } }),
      ...(facilityName && { facility: { name: facilityName, label: facilityRecord ? codeOf(facilityRecord) : facilityName, ...(facilityRecord?.spec.displayName && { title: facilityRecord.spec.displayName }) }, via: reported ? 'reported' as const : guess!.via }),
      ...(rackRef && { rack: { name: rackRef.name, label: (rackRecord?.spec.displayName ?? rackRef.name).replace(/^Rack /, '') } }),
      ...(rackRef && unit !== undefined && { position: unit }),
      ...(rackRef && unit !== undefined && (reportedPlace?.rackRef ? reportedPlace.height : planPlace?.height) && { height: reportedPlace?.rackRef ? reportedPlace.height : planPlace?.height }),
      ...(rackRef && (reportedPlace?.rackRef ? reportedPlace.face : planPlace?.face) && { face: reportedPlace?.rackRef ? reportedPlace.face : planPlace?.face }),
      ...(modelName && { model: { name: modelName, label: typeRecord?.spec.displayName ?? device?.spec.identity.model ?? modelName } }),
    };
  };
}

/**
 * The placement records, read once; `failed` says some could not be read.
 * `read(...kinds)` is true once the read answered and every named collection
 * in it was read, so a count over those collections is a real count.
 */
export function useServerPlacement(enabled: boolean): { placementOf: (device?: Device, hints?: PlacementHints) => ServerPlacement; facilities: Map<string, FacilitySummary>; records?: PhysicalRecord[]; loaded: boolean; failed: boolean; read: (...kinds: PlacementCollection[]) => boolean } {
  const read = useQuery({
    queryKey: [PLUGIN_ID, 'server-placement', PROVIDER_PROJECT, INVENTORY_NAMESPACE],
    queryFn: placementRecords,
    enabled,
    staleTime: 5 * 60_000,
    refetchOnWindowFocus: false,
    retry: false,
  });
  const placementOf = useMemo(() => placementIndex(read.data?.records, read.data?.claims), [read.data]);
  const facilities = useMemo(() => facilitySummaries(read.data?.records), [read.data]);
  const data = read.data;
  const readAll = useCallback((...kinds: PlacementCollection[]) => !!data && kinds.every((kind) => !data.unread.includes(kind)), [data]);
  return { placementOf, facilities, records: data?.records, loaded: !!data, failed: read.isError || !!data?.failed, read: readAll };
}
