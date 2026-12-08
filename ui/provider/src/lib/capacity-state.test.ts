import { describe, expect, it } from 'vitest';
import { capacityRefusal } from './capacity-state';

// A server's stage and health are Fleet's summary (server-status.test.ts);
// what stays here is the allocator's own free check for one request.
const free = { allocationPolicy: 'Enabled', location: 'example-location', available: { state: 'True' as const } };

describe('capacityRefusal', () => {
  it('refuses a server with no Location, or in another one, as Fleet does', () => {
    expect(capacityRefusal({ ...free, location: undefined })).toBe('location');
    expect(capacityRefusal(free, { location: 'example-location-2' })).toBe('location');
    expect(capacityRefusal(free, { location: 'example-location' })).toBeUndefined();
  });

  it('refuses a server switched off for sale before its Location', () => {
    expect(capacityRefusal({ ...free, allocationPolicy: 'Disabled', location: undefined })).toBe('disabled');
  });

  it('never reads a server free while its allocations are unknown', () => {
    expect(capacityRefusal(free)).toBeUndefined();
    expect(capacityRefusal({ ...free, bindingUnknown: true })).toBe('binding-unknown');
    expect(capacityRefusal({ ...free, bindingUnknown: true }, { project: 'example-project' })).toBe('binding-unknown');
  });

  it('gives a known refusal before the unknown binding', () => {
    expect(capacityRefusal({ ...free, bindingUnknown: true, reservedFor: 'example-project' })).toBe('reserved');
    expect(capacityRefusal({ ...free, bindingUnknown: true }, { fits: false })).toBe('profile');
    expect(capacityRefusal({ ...free, available: { state: 'False' }, bindingUnknown: true })).toBe('not-available');
  });

  it('gives a reserved server to its own project only', () => {
    expect(capacityRefusal({ ...free, reservedFor: 'example-project' }, { project: 'example-project' })).toBeUndefined();
    expect(capacityRefusal({ ...free, reservedFor: 'example-project' }, { project: 'other' })).toBe('reserved');
  });
});
