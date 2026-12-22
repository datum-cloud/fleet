// Equipment depth, derived from records only. Nothing here is measured.

import type { Device, DeviceClaim } from '../../../shared/fleet-api';
import type { Inventory } from '../inventory';
import type { EquipmentPlacement } from './device-placement';
import { claimCatalog, deviceCatalog } from './hardware-catalog';

export type DepthSource = 'reported' | 'device' | 'catalog' | 'unknown';

/**
 * `full` is what conflict checks use. Unknown depth is treated as full depth
 * so it can never open space on the far face.
 */
export interface Depth { full: boolean; source: DepthSource }

const UNKNOWN: Depth = { full: true, source: 'unknown' };

/**
 * Depth precedence: a Device value overrides its DeviceType. The Device's
 * placement report comes first, then the Device's recorded model shape, then
 * the DeviceType's model shape. Otherwise depth is unknown, including when
 * the DeviceType is missing or unreadable. Unset is never defaulted.
 */
export function deviceDepth(device: Device, inventory: Inventory): Depth {
  const reported = device.spec.reportedPlacement?.fullDepth;
  if (reported !== undefined) return { full: reported, source: 'reported' };
  const recorded = device.spec.modelShape?.fullDepth;
  if (recorded !== undefined) return { full: recorded, source: 'device' };
  const catalog = deviceCatalog(device, inventory);
  const nominal = catalog?.model.spec.modelShape?.fullDepth;
  if (nominal !== undefined) return { full: nominal, source: 'catalog' };
  return UNKNOWN;
}

/**
 * A claim-derived fallback borrows depth from its registered Devices only
 * when they all agree. Otherwise, or with no registration, it is unknown.
 */
export function equipmentDepth(entry: EquipmentPlacement, inventory: Inventory): Depth {
  if (entry.kind === 'Device') return deviceDepth(entry.record as Device, inventory);
  const depths = entry.devices.map(device => deviceDepth(device, inventory));
  if (!depths.length || depths.some(depth => depth.source === 'unknown' || depth.full !== depths[0].full)) return UNKNOWN;
  return depths[0];
}

export function depthLabel(depth: Depth): string {
  if (depth.source === 'unknown') return 'Depth unknown';
  const word = depth.full ? 'Full depth' : 'Half depth';
  return depth.source === 'reported' ? `${word} (reported)` : depth.source === 'device' ? `${word} (recorded on Device)` : `${word} (device type)`;
}

const deviceHeight = (device: Device, inventory: Inventory) => device.spec.modelShape?.heightUnits ?? deviceCatalog(device, inventory)?.model.spec.modelShape?.heightUnits;

/**
 * A rack-only plan for zero-U equipment: RackMembership, a zero-U DeviceType,
 * and no registered device of a known non-zero or unknown height. One
 * registered device that is not zero-U makes the position genuinely missing.
 */
export function zeroUPlan(claim: DeviceClaim, devices: Device[], inventory: Inventory): boolean {
  const { placement } = claim.spec;
  if (placement.scope !== 'RackMembership' || !placement.rackRef) return false;
  if (claimCatalog(claim, inventory)?.model.spec.modelShape?.heightUnits !== 0) return false;
  return devices.every(device => deviceHeight(device, inventory) === 0);
}

/**
 * Zero-U equipment, such as a vertical PDU, that the records place in a rack
 * with no unit position. It takes no rack units, so no position is missing.
 * A placement report qualifies only when it names the rack and nothing else:
 * a reported height or face that contradicts the zero-U model stays visible.
 */
export function zeroUInRack(entry: EquipmentPlacement, inventory: Inventory): boolean {
  const { placement } = entry;
  if (entry.kind === 'DeviceClaim') return zeroUPlan(entry.record as DeviceClaim, entry.devices, inventory);
  if (!placement.rackRef || placement.position !== undefined || placement.mount || placement.face || (placement.height !== undefined && placement.height !== 0)) return false;
  return deviceHeight(entry.record as Device, inventory) === 0;
}
