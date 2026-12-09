import { afterEach, describe, expect, it, vi } from 'vitest';
import { portTraffic, readTraffic, reportedInterfaces, trafficHistory, trafficQuery, type TrafficSeries } from './network-traffic';

const rate = (iface: string, direction: 'rx' | 'tx', points: [number, number][]): TrafficSeries => ({ interface: iface, direction, points });
const port = (iface: string, rx: number[], tx: number[], times = [60, 120]) => [rate(iface, 'rx', times.map((time, index) => [time, rx[index]])), rate(iface, 'tx', times.map((time, index) => [time, tx[index]]))];

function respond(body: unknown, status = 200) {
  const fetch = vi.fn(async () => Response.json(body, { status }));
  vi.stubGlobal('fetch', fetch);
  return fetch;
}
const envelope = (series: unknown[]) => ({ requestId: 'synthetic', code: 200, path: '/api/metrics', data: { series, timeRange: {} } });
const NOW = 1_800_000_000;
const read = () => readTraffic('default', 'leaf-01', new AbortController().signal, 30, NOW + 0.5);

describe('reading traffic rates', () => {
  afterEach(() => { vi.unstubAllGlobals(); });
  it('asks the store for both directions as one range query', async () => {
    const fetch = respond(envelope([]));
    await read();
    expect(fetch).toHaveBeenCalledTimes(1);
    const [url, init] = fetch.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('/api/metrics');
    expect(init).toMatchObject({ method: 'POST', credentials: 'same-origin' });
    expect(JSON.parse(init.body as string)).toEqual({ type: 'chart', query: trafficQuery('default', 'leaf-01'), timeRange: { start: NOW - 1800, end: NOW }, step: '60s' });
    expect(trafficQuery('default', 'leaf-01')).toBe(
      'label_replace(rate(fleet_network_receive_bytes_total{resource_namespace="default",resource_name="leaf-01"}[3m]) * 8, "direction", "rx", "", "")'
      + ' or label_replace(rate(fleet_network_transmit_bytes_total{resource_namespace="default",resource_name="leaf-01"}[3m]) * 8, "direction", "tx", "", "")');
  });
  it('reads seconds or milliseconds, drops non-numeric rates and ignores series without interface or direction', async () => {
    respond(envelope([
      { name: 'a', labels: { interface: 'Ethernet1/1', direction: 'rx' }, data: [{ timestamp: (NOW - 60) * 1000, value: '5', formattedTime: '' }, { timestamp: (NOW - 120) * 1000, value: 'NaN' }] },
      { name: 'b', labels: { interface: 'Ethernet1/1', direction: 'tx' }, data: [{ timestamp: NOW - 60, value: 7 }] },
      { name: 'c', labels: { direction: 'rx' }, data: [{ timestamp: 9960, value: 1 }] },
      { name: 'd', labels: { interface: 'Ethernet1/2' }, data: [{ timestamp: 9960, value: 1 }] },
    ]));
    expect(await read()).toEqual([rate('Ethernet1/1', 'rx', [[NOW - 60, 5]]), rate('Ethernet1/1', 'tx', [[NOW - 60, 7]])]);
  });
  it.each([
    ['a denied read', () => respond({}, 403), 'Not available to you'],
    ['a failed read', () => respond({}, 500), 'Metrics unavailable'],
    ['a missing series list', () => respond({ data: {} }), 'Metrics unavailable'],
    ['a malformed point', () => respond(envelope([{ labels: {}, data: [{ timestamp: '1', value: '1' }] }])), 'Metrics unavailable'],
  ])('rejects %s', async (_case, setup, message) => {
    setup();
    await expect(read()).rejects.toThrow(message);
  });
});

describe('port and device traffic', () => {
  it('shows each direction\'s latest rate, and nothing without one', () => {
    expect(portTraffic(port('Ethernet1/1', [1000, 2500], [0, 8]), ['Ethernet1/1'], 120)).toBe('RX 2.5 kb/s · TX 8 b/s');
    expect(portTraffic(port('Ethernet1/1', [1000, 2500], [0, 8]), ['Ethernet1/1'], 421)).toBeUndefined();
    expect(portTraffic(port('Ethernet1/1', [1, 2], [3, 4]), ['Ethernet1/2'], 120)).toBeUndefined();
    expect(portTraffic([rate('Ethernet1/1', 'rx', [[60, 1]])], ['Ethernet1/1'], 120)).toBeUndefined();
    expect(portTraffic(port('Ethernet1/1', [1, 2], [3, 4]), [], 120)).toBeUndefined();
  });
  it('matches by interface name exactly', () => {
    expect(portTraffic(port('ethernet1/1', [1, 2], [3, 4]), ['Ethernet1/1'], 120)).toBeUndefined();
  });
  it('sums the current rate of each interface a port carries, leaving out one with no recent rate', () => {
    const rows = [...port('Ethernet1/1', [1000, 2000], [10, 20]), ...port('Ethernet1/2', [500, 500], [5, 5]), ...port('Ethernet1/3', [9e9], [9e9], [60])];
    expect(portTraffic(rows, ['Ethernet1/1', 'Ethernet1/2', 'Ethernet1/3', 'Ethernet1/4'], 400)).toBe('RX 2.5 kb/s · TX 25 b/s');
    expect(portTraffic(rows, ['Ethernet1/2', 'Ethernet1/2'], 400)).toBe('RX 500 b/s · TX 5 b/s');
  });
  it('takes the series with the most recent point when several carry one interface and direction', () => {
    const rows = [rate('Ethernet1/1', 'rx', [[60, 1], [180, 9]]), rate('Ethernet1/1', 'rx', [[60, 5], [120, 6]]), rate('Ethernet1/1', 'tx', [[120, 2], [180, 3]])];
    expect(portTraffic(rows, ['Ethernet1/1'], 180)).toBe('RX 9 b/s · TX 3 b/s');
    expect(trafficHistory(rows, ['Ethernet1/1']).samples).toEqual([{ start: 120, end: 180, rx: 9, tx: 3 }]);
  });
  it('plots one-minute steps and leaves a gap where a direction is missing', () => {
    const rows = [rate('Ethernet1/1', 'rx', [[60, 1], [120, 2], [180, 3]]), rate('Ethernet1/1', 'tx', [[60, 4], [180, 0]])];
    expect(trafficHistory(rows, ['Ethernet1/1']).samples).toEqual([{ start: 0, end: 60, rx: 1, tx: 4 }, { start: 120, end: 180, rx: 3, tx: 0 }]);
    expect(trafficHistory(rows, ['Ethernet1/2']).samples).toEqual([]);
  });
  it('sums the named interfaces per time and counts a name given twice once', () => {
    const names = Array.from({ length: 48 }, (_, index) => `Ethernet${index + 1}/1`);
    const unnamed = ['Vlan100', 'Port-Channel1', 'Loopback0'].flatMap(name => port(name, [1e9, 1e9], [1e9, 1e9]));
    const rows = [...names.flatMap(name => port(name, [10, 20], [1, 2])), ...unnamed];
    expect(trafficHistory(rows, [...names, names[0]])).toEqual({ reporting: true, samples: [{ start: 0, end: 60, rx: 480, tx: 48 }, { start: 60, end: 120, rx: 960, tx: 96 }] });
  });
  it('adds an interface only at the times it reports', () => {
    const rows = [...port('Ethernet1/1', [10, 20], [1, 2]), ...port('Ethernet1/2', [5], [5], [120])];
    expect(trafficHistory(rows, ['Ethernet1/1', 'Ethernet1/2']).samples).toEqual([{ start: 0, end: 60, rx: 10, tx: 1 }, { start: 60, end: 120, rx: 25, tx: 7 }]);
  });
  it('takes RX and TX at each time from the same interfaces when lanes report at offset times', () => {
    // Lane 1 has RX at 60 and TX at 120; lane 2 has TX at 60 and RX at 120. Neither has both at one time.
    const offset = [rate('Ethernet1/1', 'rx', [[60, 100], [180, 1]]), rate('Ethernet1/1', 'tx', [[120, 200], [180, 2]]),
      rate('Ethernet1/2', 'rx', [[120, 300], [180, 3]]), rate('Ethernet1/2', 'tx', [[60, 400], [180, 4]])];
    expect(trafficHistory(offset, ['Ethernet1/1', 'Ethernet1/2'])).toEqual({ reporting: true, samples: [{ start: 120, end: 180, rx: 4, tx: 6 }] });
    expect(trafficHistory(offset.slice(0, 2), ['Ethernet1/1']).samples).toEqual([{ start: 120, end: 180, rx: 1, tx: 2 }]);
  });
  it('reports nothing when no named interface has a point', () => {
    expect(trafficHistory(port('Vlan100', [1], [1], [60]), ['Ethernet1/1'])).toEqual({ reporting: false, samples: [] });
    expect(trafficHistory([rate('Ethernet1/1', 'rx', [])], ['Ethernet1/1'])).toEqual({ reporting: false, samples: [] });
  });
  it('lists each reported interface once, leaving out a series with no point', () => {
    expect(reportedInterfaces([...port('Ethernet2/1', [1], [1], [60]), ...port('Vlan100', [1], [1], [60]), rate('Ethernet3/1', 'rx', [])])).toEqual(['Ethernet2/1', 'Vlan100']);
  });
});
