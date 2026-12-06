import { describe, expect, it } from 'vitest';
import { deviceHistory, portHistory, portTraffic, recentPortSeries } from './network-traffic';

function series(name: string, labels: Record<string, string>, first: string, last: string) {
  return { metric: { __name__: name, site: 'example', cluster: 'example', device: 'switch', ...labels }, values: [[100, first], [160, last]] as [number, string][] };
}
const port = { component_id: 'port-a' };
const rx = series('fleet_network_receive_bytes_total', port, '1000', '2200');
const tx = series('fleet_network_transmit_bytes_total', port, '500', '0');
const info = series('fleet_network_device_info', { device_uid: 'example-uid' }, '1', '1');
const read = (rows: Parameters<typeof portTraffic>[0], time = 165) => portTraffic(rows, 'example-uid', 'port-a', time);

describe('switch port traffic', () => {
  it('retains future observations so recent port summaries fail closed', () => {
    const rows = [rx, tx, info].map(row => ({ ...row, values: [...row.values, [220, row.values[1][1]]] as typeof rx.values }));
    expect(read(recentPortSeries(rows, 165))).toBe('Device identity unconfirmed');
  });
  it('sums only aligned verified rates from recorded ports, exposing partial coverage', () => {
    const other = [rx, tx].map(row => ({ ...row, metric: { ...row.metric, component_id: 'port-b' } }));
    const rows = [rx, tx, info, ...other];
    const ports = ['port-a', 'port-b', 'port-c'];
    expect(deviceHistory(rows, 'example-uid', ports, 165)).toMatchObject({ reporting: 2, recorded: 3, samples: [{ rx: 320, tx: 0 }] });
    expect(deviceHistory(rows, 'example-uid', ['port-a'], 165).samples[0].rx).toBe(160);
    expect(deviceHistory(rows.slice(0, -1), 'example-uid', ports, 165).samples).toEqual([]);
    expect(deviceHistory(rows, 'other-uid', ports, 165)).toMatchObject({ verified: 0, samples: [] });
  });
  it('ignores expired ports and sums only shared interval endpoints', () => {
    const timed = (row: typeof rx, portID: string, values: typeof rx.values) => ({ metric: { ...row.metric, component_id: portID }, values });
    const rows = [timed(rx, 'port-a', [[840, '0'], [900, '60'], [960, '180']]), timed(tx, 'port-a', [[840, '0'], [900, '60'], [960, '90']]),
      { ...info, values: [[840, '1'], [900, '1'], [960, '1']] as typeof rx.values }];
    const ports = ['port-a', 'port-b'];
    expect(deviceHistory([...rows, timed(rx, 'port-b', [[395, '0']])], 'example-uid', ports, 1000)).toMatchObject({ reporting: 1, verified: 1, samples: [{ start: 840 }, { start: 900 }] });
    expect(deviceHistory([...rows, timed(rx, 'port-b', [[900, '0'], [960, '60']]), timed(tx, 'port-b', [[900, '0'], [960, '180']])], 'example-uid', ports, 1000)).toMatchObject({ verified: 2, samples: [{ start: 900, end: 960, rx: 24, tx: 28 }] });
  });
  it('plots verified interval rates, counting repeated observations once and handling resets', () => {
    const history = (rows: Parameters<typeof portHistory>[0]) => portHistory(rows, 'example-uid', 'port-a', 165);
    expect(history([{ ...rx, values: rx.values.flatMap(point => [point, point]) }, tx, info])).toEqual([{ start: 100, end: 160, rx: 160, tx: 0 }]);
    expect(history([rx, tx, { ...info, metric: { ...info.metric, device_uid: 'old' } }])).toEqual([]);
    expect(history([rx, { ...tx, values: [tx.values[1]] }, info])).toEqual([]);
    expect(history([{ ...rx, values: [...rx.values, [160, '0']] }, tx, info])).toEqual([]);
  });
  it('leaves extended collection gaps blank', () => {
    const rows = [rx, tx, info].map(row => ({ ...row, values: [...row.values, [400, row.values[1][1]]] as typeof row.values }));
    expect(portHistory(rows, 'example-uid', 'port-a', 410)).toHaveLength(1);
  });
  it('breaks both adjacent intervals when only identity was observed', () => {
    const rows = [rx, tx, info].map(row => ({ ...row, values: [[100, row.values[0][1]], ...(row === info ? [[160, '1']] : []), [220, row.values[1][1]]] as typeof row.values }));
    expect(portHistory(rows, 'example-uid', 'port-a', 225)).toEqual([]);
  });
  it.each([['1', '0'], ['0', '1']])('rejects conflicting identity values %s then %s', (first, second) => {
    const rows = [rx, tx, info].map(row => ({ ...row, values: [row.values[0], ...(row === info ? [[160, first], [160, second]] : [row.values[1]]), [220, row.values[1][1]]] as typeof row.values }));
    expect(portHistory(rows, 'example-uid', 'port-a', 225)).toEqual([]);
  });
  it('requires the device source label even when all series omit it', () => {
    const rows = [rx, tx, info].map(row => {
      const { device: _device, ...metric } = row.metric;
      return { ...row, metric };
    });
    expect(portHistory(rows, 'example-uid', 'port-a', 165)).toEqual([]);
  });
  it('counts identical repeated observations once, never conflicting or single-time samples', () => {
    const repeated = { ...rx, values: rx.values.flatMap(point => [point, point]) };
    expect(read([repeated, tx, info])).toBe(read([rx, tx, info]));
    expect(read([{ ...rx, values: [...rx.values, [160, '2201']] }, tx, info])).toBe('Incomplete reading');
    expect(read([{ ...rx, values: [rx.values[1], rx.values[1]] }, tx, info])).toBe('Waiting for samples');
  });
  it('shows observed bits per second, including reset to zero, and observation age', () => {
    expect(read([rx, tx, info])).toBe('RX 160 b/s · TX 0 b/s · 5s ago');
  });
  it('does not confuse missing, stale, partial or duplicate observations with zero', () => {
    expect(read([])).toBe('Not reported');
    expect(read([rx, tx, info], 500)).toBe('Stale reading');
    expect(read([rx, info])).toBe('Incomplete reading');
    expect(read([rx, rx, tx, info])).toBe('Multiple sources');
  });
  it('requires the current UID from the same source at the sample times', () => {
    expect(read([rx, tx])).toBe('Device identity unconfirmed');
    expect(read([rx, tx, series('fleet_network_device_info', { device_uid: 'retired' }, '1', '1')])).toBe('Device identity unconfirmed');
    expect(read([rx, tx, { ...info, metric: { ...info.metric, cluster: 'other' } }])).toBe('Device identity unconfirmed');
    expect(read([rx, tx, { ...info, values: [[160, '1']] }])).toBe('Incomplete reading');
  });
});
