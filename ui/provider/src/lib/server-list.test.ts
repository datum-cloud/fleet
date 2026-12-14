import { describe, expect, it } from 'vitest';
import type { Device, DeviceClaim } from '../../../shared/fleet-api';
import { joinServers, plannedServerSlot } from './server-list';

// Synthetic records only.
const device = (name: string, spec: Partial<Device['spec']> = {}, namespace = 'default'): Device =>
  ({ metadata: { name, namespace, uid: `uid-${name}` }, spec: { claimRef: { name: `${name}-plan` }, identity: { model: 'example-1u' }, ...spec } }) as Device;
const capacity = (name: string, deviceName?: string, namespace = 'default') => ({ name, namespace, device: deviceName });

const withBmc = device('server-a', { bmc: { endpoint: 'https://192.0.2.10' } } as Partial<Device['spec']>);
const unsold = device('server-b', { bmc: { endpoint: 'https://192.0.2.11' } } as Partial<Device['spec']>);
const noBmcSameModel = device('server-c');
const switchDevice = device('switch-a', { identity: { model: 'example-switch' } } as Partial<Device['spec']>);

describe('joinServers', () => {
  it('lists every server once: a Device with its sale record, a Device with none, and a sale record with no Device', () => {
    const sold = capacity('sale-a', 'server-a');
    const orphan = capacity('sale-orphan');
    const rows = joinServers([sold, orphan], [withBmc, unsold, switchDevice]);
    expect(rows).toEqual([{ device: withBmc, capacity: sold }, { device: unsold }, { capacity: orphan }]);
  });

  it('takes a Device a sale record names as a server, with or without a BMC', () => {
    const named = device('server-d', { identity: { model: 'example-other' } } as Partial<Device['spec']>);
    const sale = capacity('sale-d', 'server-d');
    expect(joinServers([sale], [named])).toEqual([{ device: named, capacity: sale }]);
  });

  it('takes a Device of a server model with no BMC recorded as a server, and leaves other Devices out', () => {
    expect(joinServers([], [withBmc, noBmcSameModel, switchDevice]).map((row) => row.device?.metadata.name)).toEqual(['server-a', 'server-c']);
  });

  it('keeps a sale record outside the inventory, or naming a Device that is not listed, as its own row', () => {
    const elsewhere = capacity('sale-elsewhere', 'server-a', 'other');
    const missing = capacity('sale-missing', 'server-gone');
    expect(joinServers([elsewhere, missing], [withBmc])).toEqual([{ device: withBmc }, { capacity: elsewhere }, { capacity: missing }]);
  });

  it('puts a second sale record for one Device on the same row, never a second row', () => {
    const first = capacity('sale-1', 'server-a');
    const second = capacity('sale-2', 'server-a');
    expect(joinServers([first, second], [withBmc])).toEqual([{ device: withBmc, capacity: first, extra: [second] }]);
  });

  it('lists sale records alone while the Devices are unread', () => {
    const sold = capacity('sale-a', 'server-a');
    expect(joinServers([sold], undefined)).toEqual([{ capacity: sold }]);
  });

  describe('planned slots', () => {
    const slot = (name: string, model = 'example-1u'): DeviceClaim => ({ metadata: { name, namespace: 'default' }, spec: { lifecycle: 'Installation', expectedIdentity: { model }, placement: { scope: 'Facility', facilityRef: { name: 'example-facility' } } } });
    const planned = (claim: string) => ({ name: claim, namespace: 'default', deviceClaim: claim, planned: true });

    it('joins a capacity to a Device only by spec.deviceRef, and a planned one to its slot with the Devices recorded there', () => {
      const arrived = device('server-e', { claimRef: { name: 'slot-e' }, bmc: { endpoint: 'https://192.0.2.12' } } as Partial<Device['spec']>);
      const awaiting = planned('slot-f');
      const atSlot = planned('slot-e');
      const sold = { ...capacity('server-a-plan', 'server-a'), deviceClaim: 'server-a-plan' };
      const rows = joinServers([sold, atSlot, awaiting], [withBmc, arrived], [slot('slot-e'), slot('slot-f'), slot('server-a-plan')]);
      // The arrived Device sits on its slot's row, never its own; the attached one joins by its Device.
      expect(rows).toEqual([
        { device: withBmc, capacity: sold },
        { capacity: atSlot, slot: slot('slot-e'), arrived: [arrived] },
        { capacity: awaiting, slot: slot('slot-f') },
      ]);
    });

    it('lists a planned slot with no Device and no capacity, but not one a Device or capacity already stands for', () => {
      const rows = joinServers([planned('slot-g')], [withBmc, switchDevice], [slot('slot-g'), slot('slot-h'), slot('server-a-plan'), slot('slot-switch', 'example-switch')]);
      expect(rows.map((row) => [row.capacity?.name, row.slot?.metadata.name, row.device?.metadata.name])).toEqual([
        [undefined, undefined, 'server-a'],
        ['slot-g', 'slot-g', undefined],
        [undefined, 'slot-h', undefined],
      ]);
    });

    it('takes a slot for a server unless only non-server Devices have its model', () => {
      expect(plannedServerSlot(slot('a', 'example-new-model'), [withBmc, switchDevice])).toBe(true);
      expect(plannedServerSlot(slot('b', 'example-1u'), [withBmc, switchDevice])).toBe(true);
      expect(plannedServerSlot(slot('c', 'example-switch'), [withBmc, switchDevice])).toBe(false);
      expect(plannedServerSlot(slot('d', 'example-switch'), [withBmc, { ...switchDevice, spec: { ...switchDevice.spec, role: 'server' } }])).toBe(true);
    });

    it('keeps a planned capacity on its slot while the Devices are unread', () => {
      expect(joinServers([planned('slot-g')], undefined, [slot('slot-g')])).toEqual([{ capacity: planned('slot-g'), slot: slot('slot-g') }]);
    });
  });
});
