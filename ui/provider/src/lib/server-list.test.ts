import { describe, expect, it } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { joinServers } from './server-list';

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
});
