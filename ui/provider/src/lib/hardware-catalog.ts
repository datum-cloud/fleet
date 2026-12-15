import type { Device, DeviceClaim, DeviceFunction, PhysicalRecord } from '../../../shared/fleet-api';
import { modelLabel, type Inventory } from '../inventory';
import { catalogLabel } from './manufacturer-inventory';

type Catalog = { model: PhysicalRecord; manufacturer: PhysicalRecord };

/** The readable DeviceType a record names in its namespace, with its Manufacturer. */
function catalogEntry(namespace: string | undefined, name: string | undefined, inventory: Inventory): Catalog | undefined {
  if (!namespace || !name || inventory.issues?.DeviceType || inventory.issues?.Manufacturer) return;
  const model = inventory.physical.find(record => record.kind === 'DeviceType' && record.metadata.namespace === namespace && record.metadata.name === name && !record.metadata.deletionTimestamp);
  const manufacturer = model && inventory.physical.find(record => record.kind === 'Manufacturer' && record.metadata.namespace === namespace && record.metadata.name === model.spec.manufacturerRef?.name && !record.metadata.deletionTimestamp);
  if (model && manufacturer) return { model, manufacturer };
}

export function deviceCatalog(device: Device, inventory: Inventory): Catalog | undefined {
  return catalogEntry(device.metadata.namespace, device.spec.deviceTypeRef?.name, inventory);
}

/** The hardware model a planned slot names, when it is readable. */
export function claimCatalog(claim: DeviceClaim, inventory: Inventory): Catalog | undefined {
  return catalogEntry(claim.metadata.namespace, claim.spec.deviceTypeRef?.name, inventory);
}

function catalogModelLabel(catalog: Catalog, namespace: string | undefined, inventory: Inventory): string {
  const peers = inventory.physical.filter(record => record.metadata.namespace === namespace && !record.metadata.deletionTimestamp);
  return `${catalogLabel(catalog.manufacturer, peers.filter(record => record.kind === 'Manufacturer'))} ${catalogLabel(catalog.model, peers.filter(record => record.kind === 'DeviceType' && record.spec.manufacturerRef?.name === catalog.manufacturer.metadata.name))}`;
}

export function deviceModelLabel(device: Device, inventory: Inventory): string {
  const catalog = deviceCatalog(device, inventory);
  return catalog ? catalogModelLabel(catalog, device.metadata.namespace, inventory) : modelLabel(device.spec.identity);
}

/** A planned slot's model: the catalog's label, or the DeviceType name when the catalog cannot be read. */
export function claimModelLabel(claim: DeviceClaim, inventory: Inventory): string {
  const catalog = claimCatalog(claim, inventory);
  return catalog ? catalogModelLabel(catalog, claim.metadata.namespace, inventory) : claim.spec.deviceTypeRef?.name ?? '';
}

export const FUNCTION_LABEL: Record<DeviceFunction, string> = { server: 'Server', network: 'Network', power: 'Power', passive: 'Passive' };

/** The listed hardware models, or undefined when DeviceTypes could not be read. */
export function listedTypes(inventory: Inventory): PhysicalRecord[] | undefined {
  return inventory.issues?.DeviceType ? undefined : inventory.physical;
}

/** The listed DeviceType a record names in its namespace, not being deleted. */
export function namedType(namespace: string | undefined, name: string | undefined, types: PhysicalRecord[]): PhysicalRecord | undefined {
  return name ? types.find(type => type.kind === 'DeviceType' && type.metadata.namespace === namespace && type.metadata.name === name && !type.metadata.deletionTimestamp) : undefined;
}

/**
 * What a Device is deployed as: its own function, else its DeviceType's class.
 * Undefined when neither says; null when it sets none and the hardware models
 * could not be read (`types` undefined).
 */
export function effectiveFunction(device: Device, types: PhysicalRecord[] | undefined): DeviceFunction | undefined | null {
  if (device.spec.function) return device.spec.function;
  if (!types) return null;
  return namedType(device.metadata.namespace, device.spec.deviceTypeRef?.name, types)?.spec.class;
}

/** What a planned slot is for: its DeviceType's class. Undefined when the type is not listed or has none; null when the models could not be read. */
export function slotClass(claim: DeviceClaim, types: PhysicalRecord[] | undefined): DeviceFunction | undefined | null {
  if (!types) return null;
  return namedType(claim.metadata.namespace, claim.spec.deviceTypeRef?.name, types)?.spec.class;
}
