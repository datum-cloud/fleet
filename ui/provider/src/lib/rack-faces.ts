// Rack faces, depth and face-aware occupancy, derived from records only.
//
// A placement's `face` is the mounted rack face: the rack face the chassis
// front points toward. A half-depth device sits on that face's rails and
// occupies only that face. A full-depth device occupies its units on both
// faces. A component template's `face` is relative to the chassis, so its
// rack face is the mounted face for Front and the opposite face for Rear.
//
// Placement is reported, never verified. Overlaps are shown as records that
// disagree, never blocked, and unknown depth is never shown as clearance.

import type { ChassisFace, Device, PhysicalRecord, RackFace, RackSide } from '../../../shared/fleet-api';
import type { Inventory } from '../inventory';
import { deviceCatalog } from './hardware-catalog';
import { equipmentDepth, zeroUInRack, type Depth } from './device-depth';
import { devicePlacement, equipmentGeometry, type EquipmentPlacement } from './device-placement';

export const RACK_FACES: readonly RackFace[] = ['front', 'rear'];
/** Rack sides, left and right as seen from the face being drawn. */
export const RACK_SIDES: readonly RackSide[] = ['left', 'right'];

export function oppositeFace(face: RackFace): RackFace {
  return face === 'front' ? 'rear' : 'front';
}

/**
 * The rack face a component lands on. Unknown when either the mounted face
 * or the component's chassis face is unknown.
 */
export function componentRackFace(mounted: RackFace | undefined, chassis: ChassisFace | undefined): RackFace | undefined {
  if (!mounted || !chassis) return undefined;
  return chassis === 'Front' ? mounted : oppositeFace(mounted);
}

export interface RackOccupant {
  entry: EquipmentPlacement;
  position: number;
  height: number;
  mounted: RackFace;
  depth: Depth;
  faces: RackFace[];
}

/** Occupants with whole, in-range geometry. Everything else is not drawn. */
export function rackOccupants(entries: EquipmentPlacement[], rack: PhysicalRecord, inventory: Inventory): RackOccupant[] {
  const occupants: RackOccupant[] = [];
  for (const entry of entries) {
    const geometry = equipmentGeometry(entry, rack);
    if (!geometry) continue;
    const mounted = geometry.face as RackFace;
    const depth = equipmentDepth(entry, inventory);
    occupants.push({ entry, position: geometry.position, height: geometry.height, mounted, depth, faces: depth.full ? [...RACK_FACES] : [mounted] });
  }
  return occupants;
}

export interface FaceOccupant extends RackOccupant {
  side: RackFace;
  /** True on the face opposite the mounted face: the chassis rear. */
  far: boolean;
  /** Keys of other occupants whose units overlap on this face. */
  conflicts: string[];
}

const overlaps = (a: RackOccupant, b: RackOccupant) => a.position < b.position + b.height && b.position < a.position + a.height;

/** What one rack face shows, with same-face overlaps as records disagree. */
export function faceOccupancy(occupants: RackOccupant[], side: RackFace): FaceOccupant[] {
  const here = occupants.filter(occupant => occupant.faces.includes(side));
  return here.map(occupant => ({
    ...occupant,
    side,
    far: occupant.mounted !== side,
    conflicts: here.filter(other => other.entry.key !== occupant.entry.key && overlaps(occupant, other)).map(other => other.entry.key),
  }));
}

/** Zero-U equipment on one side strip of one rack face. */
export interface ZeroUStrip {
  entry: EquipmentPlacement;
  face: RackFace;
  side: RackSide;
  /** Keys of other zero-U equipment recorded on the same strip. */
  conflicts: string[];
}

/**
 * Zero-U equipment in a rack, split by what the records say. Equipment with a
 * recorded face and side sits on that strip; two on one strip disagree.
 * Equipment without both goes to `unsided`: no side is ever invented.
 */
export function zeroUPlacements(entries: EquipmentPlacement[], inventory: Inventory): { strips: ZeroUStrip[]; unsided: EquipmentPlacement[] } {
  const strips: ZeroUStrip[] = [];
  const unsided: EquipmentPlacement[] = [];
  for (const entry of entries) {
    if (!zeroUInRack(entry, inventory)) continue;
    const { face, side } = entry.placement;
    if ((face === 'front' || face === 'rear') && (side === 'left' || side === 'right')) strips.push({ entry, face, side, conflicts: [] });
    else unsided.push(entry);
  }
  for (const strip of strips) strip.conflicts = strips.filter(other => other !== strip && other.face === strip.face && other.side === strip.side).map(other => other.entry.key);
  return { strips, unsided };
}

/**
 * The mounted rack face of a Device, from the same placement the elevation
 * draws. A zero-U face names the side channel that holds the equipment, not
 * the way its chassis points, so it maps no component to a rack face.
 */
export function deviceMountedFace(device: Device, inventory: Inventory): RackFace | undefined {
  const placement = devicePlacement(device, inventory)?.placement;
  if (placement?.scope === 'ZeroU') return undefined;
  const face = placement?.face;
  return face === 'front' || face === 'rear' ? face : undefined;
}

/**
 * The chassis face of a Device component, inherited from the DeviceType
 * template with the same id. Unknown without a readable catalog.
 */
export function componentChassisFace(device: Device, inventory: Inventory, componentID: string): ChassisFace | undefined {
  return deviceCatalog(device, inventory)?.model.spec.componentTemplates?.find(template => template.id === componentID)?.face;
}
