import { describe, expect, it } from 'vitest';
import type { Device, DeviceClaim, DeviceFunction, PhysicalRecord } from '../../../shared/fleet-api';
import { joinServers, plannedServerSlot } from './server-list';

// Synthetic records only.
const device = (name: string, spec: Partial<Device['spec']> = {}, namespace = 'default'): Device =>
  ({ metadata: { name, namespace, uid: `uid-${name}` }, spec: { claimRef: { name: `${name}-plan` }, deviceTypeRef: { name: 'example-1u' }, identity: { model: 'example-1u' }, ...spec } }) as Device;
const capacity = (name: string, deviceName?: string, namespace = 'default') => ({ name, namespace, device: deviceName });

const withBmc = device('server-a', { bmc: { endpoint: 'https://192.0.2.10' } } as Partial<Device['spec']>);
const unsold = device('server-b', { bmc: { endpoint: 'https://192.0.2.11' } } as Partial<Device['spec']>);
const noBmc = device('server-c');
const switchDevice = device('switch-a', { deviceTypeRef: { name: 'example-switch' }, identity: { model: 'example-switch' }, bmc: { endpoint: 'https://192.0.2.13' } } as Partial<Device['spec']>);
const model = (name: string, kind?: DeviceFunction, namespace = 'default'): PhysicalRecord => ({ kind: 'DeviceType', metadata: { name, namespace }, spec: { displayName: name, manufacturerRef: { name: 'example-vendor' }, model: name, ...(kind && { class: kind }) } });
const types = [model('example-1u', 'server'), model('example-switch', 'network'), model('example-cable-manager', 'passive'), model('example-pdu', 'power'), model('example-unclassified')];

describe('joinServers', () => {
  it('lists every server once: a Device with its sale record, a Device with none, and a sale record with no Device', () => {
    const sold = capacity('sale-a', 'server-a');
    const orphan = capacity('sale-orphan');
    const rows = joinServers([sold, orphan], [withBmc, unsold, switchDevice], [], types);
    expect(rows).toEqual([{ device: withBmc, capacity: sold }, { device: unsold }, { capacity: orphan }]);
  });

  it('takes a Device of an unclassified model that a sale record names as a server, without a BMC, but not one of a model classed otherwise', () => {
    const named = device('server-d', { deviceTypeRef: { name: 'example-unclassified' }, identity: { model: 'example-other' } } as Partial<Device['spec']>);
    const sale = capacity('sale-d', 'server-d');
    expect(joinServers([sale], [named], [], types)).toEqual([{ device: named, capacity: sale }]);
    const aSwitch = device('switch-d', { deviceTypeRef: { name: 'example-switch' }, identity: { model: 'example-other' } } as Partial<Device['spec']>);
    expect(joinServers([capacity('sale-e', 'switch-d')], [aSwitch], [], types).map((row) => row.device?.metadata.name)).not.toContain('switch-d');
  });

  it('takes a Device of a server model with no BMC recorded as a server, and leaves other Devices out', () => {
    expect(joinServers([], [withBmc, noBmc, switchDevice], [], types).map((row) => row.device?.metadata.name)).toEqual(['server-a', 'server-c']);
  });

  // The BMC fallback for unclassified models goes once every model is classified.
  it('lets a Device function, or else its model class, decide; a BMC makes a server only for an unclassified model', () => {
    const typed = (name: string, type: string, spec: Partial<Device['spec']> = {}) => device(name, { deviceTypeRef: { name: type }, ...spec } as Partial<Device['spec']>);
    const servers = joinServers([], [
      typed('model-server', 'example-1u'),
      typed('model-passive', 'example-cable-manager'),
      typed('override-server', 'example-cable-manager', { function: 'server' }),
      typed('override-network', 'example-1u', { function: 'network' }),
      typed('switch-with-bmc', 'example-switch', { bmc: { endpoint: 'https://192.0.2.20' } }),
      typed('unclassified-with-bmc', 'example-unclassified', { bmc: { endpoint: 'https://192.0.2.21' } }),
      typed('not-in-catalog', 'example-not-in-catalog', { bmc: { endpoint: 'https://192.0.2.22' } }),
    ], [], types).map((row) => row.device?.metadata.name);
    expect(servers).toEqual(['model-server', 'override-server', 'unclassified-with-bmc', 'not-in-catalog']);
  });

  it('lists only Devices that set their function while the hardware models are unread', () => {
    const typed = (name: string, spec: Partial<Device['spec']> = {}) => device(name, spec);
    const rows = joinServers([capacity('sale-a', 'server-a')], [withBmc, typed('own-server', { function: 'server' }), typed('own-network', { function: 'network' }), unsold], [], undefined);
    expect(rows.map((row) => row.device?.metadata.name)).toEqual(['server-a', 'own-server']);
  });

  it('keeps a sale record outside the inventory, or naming a Device that is not listed, as its own row', () => {
    const elsewhere = capacity('sale-elsewhere', 'server-a', 'other');
    const missing = capacity('sale-missing', 'server-gone');
    expect(joinServers([elsewhere, missing], [withBmc], [], types)).toEqual([{ device: withBmc }, { capacity: elsewhere }, { capacity: missing }]);
  });

  it('puts a second sale record for one Device on the same row, never a second row', () => {
    const first = capacity('sale-1', 'server-a');
    const second = capacity('sale-2', 'server-a');
    expect(joinServers([first, second], [withBmc], [], types)).toEqual([{ device: withBmc, capacity: first, extra: [second] }]);
  });

  it('lists sale records alone while the Devices are unread', () => {
    const sold = capacity('sale-a', 'server-a');
    expect(joinServers([sold], undefined)).toEqual([{ capacity: sold }]);
  });

  describe('planned slots', () => {
    const slot = (name: string, type = 'example-1u'): DeviceClaim => ({ metadata: { name, namespace: 'default' }, spec: { lifecycle: 'Installation', deviceTypeRef: { name: type }, placement: { scope: 'Facility', facilityRef: { name: 'example-facility' } } } });
    const planned = (claim: string) => ({ name: claim, namespace: 'default', deviceClaim: claim, planned: true });

    it('joins a capacity to a Device only by spec.deviceRef, and a planned one to its slot with the Devices recorded there', () => {
      const arrived = device('server-e', { claimRef: { name: 'slot-e' }, bmc: { endpoint: 'https://192.0.2.12' } } as Partial<Device['spec']>);
      const awaiting = planned('slot-f');
      const atSlot = planned('slot-e');
      const sold = { ...capacity('server-a-plan', 'server-a'), deviceClaim: 'server-a-plan' };
      const rows = joinServers([sold, atSlot, awaiting], [withBmc, arrived], [slot('slot-e'), slot('slot-f'), slot('server-a-plan')], types);
      // The arrived Device sits on its slot's row, never its own; the attached one joins by its Device.
      expect(rows).toEqual([
        { device: withBmc, capacity: sold },
        { capacity: atSlot, slot: slot('slot-e'), arrived: [arrived] },
        { capacity: awaiting, slot: slot('slot-f') },
      ]);
    });

    it('lists a planned slot with no Device and no capacity, but not one a Device or capacity already stands for', () => {
      const rows = joinServers([planned('slot-g')], [withBmc, switchDevice], [slot('slot-g'), slot('slot-h'), slot('server-a-plan'), slot('slot-switch', 'example-switch')], types);
      expect(rows.map((row) => [row.capacity?.name, row.slot?.metadata.name, row.device?.metadata.name])).toEqual([
        [undefined, undefined, 'server-a'],
        ['slot-g', 'slot-g', undefined],
        [undefined, 'slot-h', undefined],
      ]);
    });

    it('lists a server-model slot before any unit of the model is delivered, and never a passive, network or power one', () => {
      // No Device of any of these models is recorded anywhere.
      const rows = joinServers([], [], [slot('slot-server'), slot('slot-cable-manager', 'example-cable-manager'), slot('slot-switch', 'example-switch'), slot('slot-pdu', 'example-pdu')], types);
      expect(rows.map((row) => row.slot?.metadata.name)).toEqual(['slot-server']);
    });

    it('takes a slot for a server only when its model says so; nothing is inferred from other Devices', () => {
      expect(plannedServerSlot(slot('a', 'example-1u'), types)).toBe(true);
      expect(plannedServerSlot(slot('b', 'example-cable-manager'), types)).toBe(false);
      expect(plannedServerSlot(slot('c', 'example-switch'), types)).toBe(false);
      expect(plannedServerSlot(slot('d', 'example-pdu'), types)).toBe(false);
      // A model with no class, one that is not listed, or one in another namespace says nothing.
      expect(plannedServerSlot(slot('e', 'example-unclassified'), types)).toBe(false);
      expect(plannedServerSlot(slot('f', 'example-not-in-catalog'), types)).toBe(false);
      expect(plannedServerSlot(slot('g', 'example-elsewhere'), [model('example-elsewhere', 'server', 'other')])).toBe(false);
      // A server Device of the same model does not make an unclassified slot a server.
      const sameModel = device('server-u', { deviceTypeRef: { name: 'example-unclassified' }, function: 'server' } as Partial<Device['spec']>);
      expect(joinServers([], [sameModel], [slot('h', 'example-unclassified')], types).map((row) => row.slot?.metadata.name)).toEqual([undefined]);
      expect(plannedServerSlot(slot('i', 'example-1u'), undefined)).toBe(false);
    });

    it('lists no planned slot on its own while the hardware models are unread', () => {
      expect(joinServers([], [], [slot('slot-server')])).toEqual([]);
    });

    it('keeps a planned capacity on its slot while the Devices are unread', () => {
      expect(joinServers([planned('slot-g')], undefined, [slot('slot-g')])).toEqual([{ capacity: planned('slot-g'), slot: slot('slot-g') }]);
    });
  });
});
