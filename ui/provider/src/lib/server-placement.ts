// Where each server is (Site › Facility › Rack › U) and what model it is, for
// the Servers list's facets, groups and Server cell. The Sites, Facilities,
// Racks and Device types are read once, cached and not polled. A collection
// that cannot be read leaves its part of the placement to the references the
// Device carries, so a denied read never hides a server.

import { useQuery } from '@tanstack/react-query';
import { useMemo } from 'react';
import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { PLUGIN_ID, PROVIDER_PROJECT, fetchInventoryCollection, fleetScale } from './api';
import { INVENTORY_NAMESPACE } from './inventory-namespace';

const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

const PLURALS = { Site: 'sites', Facility: 'facilities', Rack: 'racks', DeviceType: 'devicetypes' } as const;

export async function placementRecords(): Promise<{ records: PhysicalRecord[]; failed: boolean }> {
  if (USE_FIXTURES) {
    const records = (await fleetScale())?.physical ?? (await import('./inventory-fixtures')).inventoryFixture.physical;
    return { records, failed: false };
  }
  const results = await Promise.allSettled(Object.entries(PLURALS).map(async ([kind, plural]) =>
    (await fetchInventoryCollection<PhysicalRecord>(plural)).map((record) => ({ ...record, kind: kind as PhysicalRecord['kind'] }))));
  return { records: results.flatMap((result) => (result.status === 'fulfilled' ? result.value : [])), failed: results.some((result) => result.status === 'rejected') };
}

export interface NamedPart {
  /** The record name: the facet and group key. */
  name: string;
  /** What staff read. */
  label: string;
}

export interface ServerPlacement {
  site?: NamedPart;
  facility?: NamedPart;
  rack?: NamedPart;
  position?: number;
  model?: NamedPart;
}

const codeOf = (record: PhysicalRecord) =>
  record.spec.code || record.spec.identifiers?.find((id) => id.type === 'PremisesCode')?.value || record.spec.displayName || record.metadata.name;

/** A function from a Device to its placement, built from the records read. */
export function placementIndex(records: PhysicalRecord[] = []): (device?: Device) => ServerPlacement {
  const byKind = (kind: PhysicalRecord['kind']) => new Map(records.filter((r) => r.kind === kind).map((r) => [r.metadata.name, r]));
  const facilities = byKind('Facility');
  const racks = byKind('Rack');
  const types = byKind('DeviceType');
  const siteOfFacility = new Map<string, PhysicalRecord>();
  for (const site of records.filter((r) => r.kind === 'Site')) for (const ref of site.spec.facilityRefs ?? []) siteOfFacility.set(ref.name, site);
  return (device) => {
    if (!device || device.metadata.namespace !== INVENTORY_NAMESPACE) return {};
    const placed = device.spec.reportedPlacement;
    const rackRecord = placed?.rackRef ? racks.get(placed.rackRef.name) : undefined;
    const facilityName = placed?.facilityRef?.name ?? rackRecord?.spec.facilityRef?.name;
    const facilityRecord = facilityName ? facilities.get(facilityName) : undefined;
    const siteRecord = facilityName ? siteOfFacility.get(facilityName) : undefined;
    const typeName = device.spec.deviceTypeRef?.name;
    const typeRecord = typeName ? types.get(typeName) : undefined;
    const modelName = typeName ?? device.spec.identity.model;
    return {
      ...(siteRecord && { site: { name: siteRecord.metadata.name, label: codeOf(siteRecord) } }),
      ...(facilityName && { facility: { name: facilityName, label: facilityRecord ? codeOf(facilityRecord) : facilityName } }),
      ...(placed?.rackRef && { rack: { name: placed.rackRef.name, label: (rackRecord?.spec.displayName ?? placed.rackRef.name).replace(/^Rack /, '') } }),
      ...(placed?.position !== undefined && { position: placed.position }),
      ...(modelName && { model: { name: modelName, label: typeRecord?.spec.displayName ?? device.spec.identity.model ?? modelName } }),
    };
  };
}

/** The placement records, read once; `failed` says some could not be read. */
export function useServerPlacement(enabled: boolean): { placementOf: (device?: Device) => ServerPlacement; failed: boolean } {
  const read = useQuery({
    queryKey: [PLUGIN_ID, 'server-placement', PROVIDER_PROJECT, INVENTORY_NAMESPACE],
    queryFn: placementRecords,
    enabled,
    staleTime: 5 * 60_000,
    refetchOnWindowFocus: false,
    retry: false,
  });
  const placementOf = useMemo(() => placementIndex(read.data?.records), [read.data]);
  return { placementOf, failed: read.isError || !!read.data?.failed };
}
