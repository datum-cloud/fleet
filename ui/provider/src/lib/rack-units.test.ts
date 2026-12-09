import { describe, expect, it } from 'vitest';
import type { Device, DeviceClaim, PhysicalRecord } from '../../../shared/fleet-api';
import type { EquipmentPlacement } from './device-placement';
import { rackUnitCounts, rackUnitKinds, sumUnitCounts } from './rack-units';

// Synthetic records only.
const rack = (heightUnits?: number) => ({ kind: 'Rack', metadata: { name: 'example-rack', namespace: 'default' }, spec: { displayName: 'Example rack', heightUnits } } as unknown as PhysicalRecord);
const device = (name: string, server = false) => ({ metadata: { name, namespace: 'default' }, spec: { identity: { model: server ? 'example-server' : 'example-switch' } } } as unknown as Device);
const slot = (key: string, position: number, height: number, devices: Device[], kind: 'Device' | 'DeviceClaim' = devices.length ? 'Device' : 'DeviceClaim'): EquipmentPlacement => ({
  key, kind, record: (devices[0] ?? { metadata: { name: key, namespace: 'default' }, spec: {} }) as Device | DeviceClaim,
  placement: { scope: 'RackUnits', rackRef: { name: 'example-rack' }, position, height, face: 'front' }, basis: kind === 'Device' ? 'Reported placement' : 'Planned-slot fallback', devices,
});
const isServer = (d: Device) => d.spec.identity.model === 'example-server';

describe('a rack\'s units', () => {
  const slots = [slot('a', 1, 2, [device('srv-a', true)]), slot('b', 10, 1, [device('leaf-a')]), slot('c', 20, 2, [])];

  it('names each unit a server, another device, a planned slot or not recorded, and the counts add up to the height', () => {
    const counts = rackUnitCounts(rack(42), slots, isServer)!;
    expect(counts).toEqual({ height: 42, server: 2, other: 1, planned: 2, unrecorded: 37, used: 3 });
    expect(counts.used + counts.planned + counts.unrecorded).toBe(counts.height);
  });

  it('lets a recorded device win a unit a plan also names, and never calls a blank unit free', () => {
    const kinds = rackUnitKinds(rack(42), [...slots, slot('d', 2, 1, [])], isServer)!;
    expect(kinds.get(2)).toBe('server');
    expect(new Set(kinds.values())).toEqual(new Set(['server', 'other', 'planned', 'unrecorded']));
  });

  it('counts nothing without a recorded height, and totals name those racks apart', () => {
    expect(rackUnitCounts(rack(undefined), slots, isServer)).toBeUndefined();
    const total = sumUnitCounts([rackUnitCounts(rack(42), slots, isServer), undefined]);
    expect(total).toMatchObject({ height: 42, used: 3, unmeasured: 1 });
  });
});
