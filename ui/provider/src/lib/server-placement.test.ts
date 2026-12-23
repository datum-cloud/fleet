import { describe, expect, it } from 'vitest';
import type { Device, DeviceClaim, PhysicalRecord } from '../../../shared/fleet-api';
import { placementIndex } from './server-placement';

const record = (kind: PhysicalRecord['kind'], name: string, spec: Record<string, unknown> = {}) => ({ kind, metadata: { name, namespace: 'default' }, spec } as unknown as PhysicalRecord);
const RECORDS = [
  record('Facility', 'example-exc1', { code: 'EXC1' }),
  record('Facility', 'example-exb3', { code: 'EXB3' }),
  record('Facility', 'example-exb4', { code: 'EXB4' }),
  record('Site', 'site-exc', { code: 'EXC', facilityRefs: [{ name: 'example-exc1' }] }),
  record('Site', 'site-exb', { code: 'EXB', facilityRefs: [{ name: 'example-exb3' }, { name: 'example-exb4' }] }),
  record('Rack', 'rack-a01', { facilityRef: { name: 'example-exb3' } }),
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
    expect(facility(device('srv-1', { reportedPlacement: { rackRef: { name: 'rack-a01' } } } as never), { location: 'exc1' })).toEqual(['example-exb3', 'reported']);
  });

  it('then the installation plan, then the sale record’s Location, then its pool, then the Device’s name and labels', () => {
    expect(facility(device('srv-2', { claimRef: { name: 'plan-a' } } as never), { location: 'exc1' })).toEqual(['example-exb3', 'plan']);
    expect(facility(device('srv-3'), { location: 'exc1', pool: 'gpu-exb4' })).toEqual(['example-exc1', 'location']);
    expect(facility(device('srv-4'), { location: 'us-east-1', pool: 'gpu-x1-exb4' })).toEqual(['example-exb4', 'pool']);
    expect(facility(device('x1-a.rack1.exc1'))).toEqual(['example-exc1', 'device']);
    expect(facility(device('srv-5', {}, { 'example.com/site': 'EXB3' }))).toEqual(['example-exb3', 'device']);
  });

  it('reads a site code only when the site has one facility, and leaves an ambiguous or unknown name unplaced', () => {
    expect(facility(device('srv-6'), { pool: 'compute-exc' })).toEqual(['example-exc1', 'pool']);
    expect(facility(device('srv-7'), { pool: 'compute-exb' })).toEqual([undefined, undefined]);
    expect(facility(device('srv-dock-0001'), { location: 'us-east-1' })).toEqual([undefined, undefined]);
  });
});

describe('Which rack and unit a server is in', () => {
  const placementOf = placementIndex(RECORDS, CLAIMS);

  it('takes the installation plan\'s rack and unit when the Device reports none, as the elevation does, and keeps the facility marked as inferred', () => {
    const placed = placementOf(device('srv-8', { claimRef: { name: 'plan-b' } } as never));
    expect([placed.rack?.name, placed.position, placed.facility?.name, placed.via]).toEqual(['rack-a01', 9, 'example-exb3', 'plan']);
  });

  it('prefers the reported rack and unit over the plan\'s', () => {
    const placed = placementOf(device('srv-9', { claimRef: { name: 'plan-b' }, reportedPlacement: { rackRef: { name: 'rack-a01' }, position: 20 } } as never));
    expect([placed.rack?.name, placed.position, placed.via]).toEqual(['rack-a01', 20, 'reported']);
  });
});

describe('Where a planned server is, before it has a Device', () => {
  const placementOf = placementIndex(RECORDS, CLAIMS);
  const slot = (placement: object) => ({ metadata: { name: 'plan-x', namespace: 'default' }, spec: { deviceTypeRef: { name: 'type-x' }, placement } } as unknown as DeviceClaim);

  it('takes its slot’s facility, or its rack’s when the slot names only a rack, with the unit and model', () => {
    expect(placementOf(undefined, { planned: { slot: slot({ scope: 'RackUnits', rackRef: { name: 'rack-a01' }, position: 9, height: 2, face: 'front' }) }, location: 'exc1' })).toEqual({
      site: { name: 'site-exb', label: 'EXB' }, facility: { name: 'example-exb3', label: 'EXB3' }, via: 'plan',
      rack: { name: 'rack-a01', label: 'rack-a01' }, position: 9, height: 2, face: 'front', model: { name: 'type-x', label: 'type-x' },
    });
    expect(placementOf(undefined, { planned: { slot: slot({ facilityRef: { name: 'example-exb4' } }) } })).toMatchObject({ facility: { name: 'example-exb4' }, via: 'plan' });
  });

  it('with its slot unknown takes the sale record’s Location or pool, and never a rack', () => {
    expect(placementOf(undefined, { planned: {}, location: 'exc1' })).toEqual({ site: { name: 'site-exc', label: 'EXC' }, facility: { name: 'example-exc1', label: 'EXC1' }, via: 'location' });
    expect(placementOf(undefined, { planned: {}, location: 'us-east-1' })).toEqual({});
    // A sale record whose Device is not listed is not a planned one: nothing places it.
    expect(placementOf(undefined, { location: 'exc1' })).toEqual({});
  });
});
