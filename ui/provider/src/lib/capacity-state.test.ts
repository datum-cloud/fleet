import { describe, expect, it } from 'vitest';
import { capacityRefusal, plannedState, type CapacityConditionInput } from './capacity-state';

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

describe('a planned capacity', () => {
  const T = (reason: string): CapacityConditionInput => ({ state: 'True', reason });
  const F = (reason: string, message?: string): CapacityConditionInput => ({ state: 'False', reason, message });
  const PLANNED = { planned: true, allocationPolicy: 'Disabled', location: 'example-location' };

  it('reads its Delivered condition, and is never for sale', () => {
    expect(plannedState({ delivered: F('AwaitingDelivery') })).toMatchObject({ key: 'awaiting-delivery', label: 'Awaiting delivery', tone: 'neutral', raw: 'Delivered False (AwaitingDelivery)' });
    expect(plannedState({ delivered: F('Arrived') })).toMatchObject({ key: 'arrived', label: 'Arrived', tone: 'attention', next: 'Attach server' });
    expect(plannedState({ delivered: F('IdentityIncomplete', 'the Device records no system UUID') })).toMatchObject({ key: 'identity-incomplete', label: 'Identity incomplete', tone: 'attention', reason: 'the Device records no system UUID' });
    expect(plannedState({ delivered: F('Mismatch', 'two candidate Devices are recorded at the slot') })).toMatchObject({ key: 'mismatch', label: 'Mismatch', tone: 'fault', reason: 'two candidate Devices are recorded at the slot' });
    // Unknown, or a Delivered True that has not caught up with the spec, never reads as arrived.
    expect(plannedState({})).toMatchObject({ key: 'unknown', reason: 'Fleet has not reported whether its server arrived.' });
    expect(plannedState({ delivered: T('Attached') }).key).toBe('unknown');
    // A missing slot is its own unknown, with the condition's message.
    expect(plannedState({ delivered: { state: 'Unknown', reason: 'DeviceClaimMissing', message: 'DeviceClaim slot-example does not exist.' } })).toMatchObject({ key: 'unknown', label: 'Slot missing', tone: 'fault', reason: 'DeviceClaim slot-example does not exist.' });
    expect(plannedState({ delivered: { state: 'Unknown', reason: 'InventoryUnreadable', message: 'The Devices recorded at the slot could not be read.' } })).toMatchObject({ key: 'unknown', label: 'Unknown' });
    expect(plannedState({ deleting: true, delivered: F('Arrived') })).toMatchObject({ key: 'retired', label: 'Deleting' });
    // Even with every other condition claiming it is ready, it is not supply.
    expect(capacityRefusal({ ...PLANNED, allocationPolicy: 'Enabled', available: T('Available') })).toBe('disabled');
    for (const reason of ['AwaitingDelivery', 'Arrived', 'IdentityIncomplete', 'Mismatch']) expect(plannedState({ delivered: F(reason) }).next).not.toBe('Put up for sale');
  });
});
