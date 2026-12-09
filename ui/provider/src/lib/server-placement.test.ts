import { describe, expect, it } from 'vitest';
import type { Device, DeviceClaim, PhysicalRecord } from '../../../shared/fleet-api';
import { placementIndex } from './server-placement';

const record = (kind: PhysicalRecord['kind'], name: string, spec: Record<string, unknown> = {}) => ({ kind, metadata: { name, namespace: 'default' }, spec } as unknown as PhysicalRecord);
const RECORDS = [
  record('Facility', 'example-yul3', { code: 'YUL3' }),
  record('Facility', 'example-dfw1', { code: 'DFW1' }),
  record('Facility', 'example-dfw2', { code: 'DFW2' }),
  record('Site', 'site-yul', { code: 'YUL', facilityRefs: [{ name: 'example-yul3' }] }),
  record('Site', 'site-dfw', { code: 'DFW', facilityRefs: [{ name: 'example-dfw1' }, { name: 'example-dfw2' }] }),
  record('Rack', 'rack-a01', { facilityRef: { name: 'example-dfw1' } }),
];
const CLAIMS = [
  { metadata: { name: 'plan-a' }, spec: { placement: { scope: 'RackMembership', rackRef: { name: 'rack-a01' } } } },
  { metadata: { name: 'plan-b' }, spec: { placement: { scope: 'RackUnits', rackRef: { name: 'rack-a01' }, position: 9, height: 2 } } },
] as unknown as DeviceClaim[];
const device = (name: string, spec: Partial<Device['spec']> = {}, labels?: Record<string, string>) => ({ metadata: { name, namespace: 'default', ...(labels && { labels }) }, spec: { identity: { model: 'X' }, ...spec } } as unknown as Device);

describe('Where a server is, when it reports no placement', () => {
  const placementOf = placementIndex(RECORDS, CLAIMS);
  const facility = (d: Device, hints = {}) => { const p = placementOf(d, hints); return [p.facility?.name, p.via]; };

  it('takes the reported placement first', () => {
    expect(facility(device('srv-1', { reportedPlacement: { rackRef: { name: 'rack-a01' } } } as never), { location: 'yul3' })).toEqual(['example-dfw1', 'reported']);
  });

  it('then the installation plan, then the sale record’s Location, then its pool, then the Device’s name and labels', () => {
    expect(facility(device('srv-2', { claimRef: { name: 'plan-a' } } as never), { location: 'yul3' })).toEqual(['example-dfw1', 'plan']);
    expect(facility(device('srv-3'), { location: 'yul3', pool: 'gpu-dfw2' })).toEqual(['example-yul3', 'location']);
    expect(facility(device('srv-4'), { location: 'us-east-1', pool: 'gpu-b300-dfw2' })).toEqual(['example-dfw2', 'pool']);
    expect(facility(device('b300-a.rk101.yul3'))).toEqual(['example-yul3', 'device']);
    expect(facility(device('srv-5', {}, { 'example.com/site': 'DFW1' }))).toEqual(['example-dfw1', 'device']);
  });

  it('reads a site code only when the site has one facility, and leaves an ambiguous or unknown name unplaced', () => {
    expect(facility(device('srv-6'), { pool: 'compute-yul' })).toEqual(['example-yul3', 'pool']);
    expect(facility(device('srv-7'), { pool: 'compute-dfw' })).toEqual([undefined, undefined]);
    expect(facility(device('srv-dock-0001'), { location: 'us-east-1' })).toEqual([undefined, undefined]);
  });
});

describe('Which rack and unit a server is in', () => {
  const placementOf = placementIndex(RECORDS, CLAIMS);

  it('takes the installation plan\'s rack and unit when the Device reports none, as the elevation does, and keeps the facility marked as inferred', () => {
    const placed = placementOf(device('srv-8', { claimRef: { name: 'plan-b' } } as never));
    expect([placed.rack?.name, placed.position, placed.facility?.name, placed.via]).toEqual(['rack-a01', 9, 'example-dfw1', 'plan']);
  });

  it('prefers the reported rack and unit over the plan\'s', () => {
    const placed = placementOf(device('srv-9', { claimRef: { name: 'plan-b' }, reportedPlacement: { rackRef: { name: 'rack-a01' }, position: 20 } } as never));
    expect([placed.rack?.name, placed.position, placed.via]).toEqual(['rack-a01', 20, 'reported']);
  });
});
