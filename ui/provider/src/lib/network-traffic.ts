const receive = 'fleet_network_receive_bytes_total';
const transmit = 'fleet_network_transmit_bytes_total';
const identity = 'fleet_network_device_info';

type Series = { metric: Record<string, string>; values: [number, string][] };

export const trafficMinutes = [10, 30, 60, 120] as const;
export type TrafficMinutes = typeof trafficMinutes[number];

export function recentPortSeries(series: Series[], now: number) {
  return series.map(row => ({ ...row, values: row.values.filter(([time]) => time >= now - 600) })).filter(row => row.values.length);
}

export function trafficWindow(series: Series[], now: number, minutes: TrafficMinutes) {
  return series.map(row => ({ ...row, values: row.values.filter(([time]) => time >= now - minutes * 60 && time <= now) })).filter(row => row.values.length);
}

export async function readTraffic(namespace: string, name: string, signal: AbortSignal, minutes: TrafficMinutes = 10): Promise<Series[]> {
  const query = `{__name__=~"${receive}|${transmit}|${identity}",resource_namespace=${JSON.stringify(namespace)},resource_name=${JSON.stringify(name)}}[${minutes}m]`;
  const response = await fetch('/api/metrics', { method: 'POST', credentials: 'same-origin', signal,
    headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ type: 'instant', query }) });
  if (!response.ok) throw new Error(response.status === 403 ? 'Not available to you' : 'Metrics unavailable');
  const payload = (await response.json()).data;
  if (payload?.status !== 'success' || payload.data?.resultType !== 'matrix' || !Array.isArray(payload.data.result)
    || !payload.data.result.every((entry: Series) => entry?.metric && Array.isArray(entry.values) && entry.values.every(point => Array.isArray(point) && Number.isFinite(point[0]) && typeof point[1] === 'string'))) throw new Error('Metrics unavailable');
  return payload.data.result;
}

export function formatRate(bits: number) {
  const units = ['b/s', 'kb/s', 'Mb/s', 'Gb/s', 'Tb/s'];
  const scale = Math.min(units.length - 1, Math.floor(Math.log10(Math.max(1, bits)) / 3));
  return `${Number((bits / 1000 ** scale).toFixed(1))} ${units[scale]}`;
}

/**
 * The interface name each NetworkPort component's counters carry: the
 * collector labels a series `interface="<name the device reports>"`, which is
 * the component's name, not its id. A name two ports share maps to neither.
 */
export function portInterfaces(components: { id: string; name: string; type: string }[]) {
  const ports = components.filter(component => component.type === 'NetworkPort' && component.name);
  const uses = new Map<string, number>();
  for (const port of ports) uses.set(port.name, (uses.get(port.name) ?? 0) + 1);
  return new Map(ports.filter(port => uses.get(port.name) === 1).map(port => [port.id, port.name]));
}

function reading(series: Series[], uid: string, iface: string, now: number) {
  const counters = series.filter(entry => entry.metric.interface === iface && [receive, transmit].includes(entry.metric.__name__));
  if (!counters.length) return 'Not reported';
  const sources = series.filter(entry => entry.metric.__name__ === identity);
  if (sources.length !== 1 || sources[0].metric.device_uid !== uid) return 'Device identity unconfirmed';
  const info = sources[0];
  const verified = new Map<number, boolean>();
  for (const [time, value] of info.values) verified.set(time, value === '1' && verified.get(time) !== false);
  const rates: number[] = [];
  let oldest = now;
  for (const family of [receive, transmit]) {
    const matches = counters.filter(entry => entry.metric.__name__ === family);
    if (matches.length > 1) return 'Multiple sources';
    if (!matches.length) return 'Incomplete reading';
    const entry = matches[0];
    if (['cluster', 'site', 'device'].some(key => !entry.metric[key] || entry.metric[key] !== info.metric[key])) return 'Device identity unconfirmed';
    const points = entry.values;
    const last = points.at(-1)?.[0];
    if (last == null || last > now || !verified.get(last)) return 'Device identity unconfirmed';
    if (now - last > 300) return 'Stale reading';
    const window = points.filter(([time]) => time >= last - 300);
    if (window.length < 2) return 'Waiting for samples';
    let bytes = 0;
    let previous: number | undefined;
    let previousTime = -Infinity;
    for (const [time, raw] of window) {
      const value = Number(raw);
      if (!verified.get(time) || time < previousTime || !raw.trim() || !Number.isFinite(value) || value < 0) return 'Incomplete reading';
      if (time === previousTime) {
        if (value !== previous) return 'Incomplete reading';
        continue;
      }
      if (previous !== undefined) bytes += value < previous ? value : value - previous;
      previous = value;
      previousTime = time;
    }
    if (last === window[0][0]) return 'Waiting for samples';
    const rate = 8 * bytes / (last - window[0][0]);
    if (!Number.isFinite(rate)) return 'Incomplete reading';
    rates.push(rate);
    oldest = Math.min(oldest, last);
  }
  return { rx: rates[0], tx: rates[1], oldest };
}

export function portTraffic(series: Series[], uid: string, iface: string, now: number): string {
  const result = reading(series, uid, iface, now);
  return typeof result === 'string' ? result : `RX ${formatRate(result.rx)} · TX ${formatRate(result.tx)} · ${Math.floor(now - result.oldest)}s ago`;
}

export function portHistory(series: Series[], uid: string, iface: string, now: number, minutes: TrafficMinutes = 10) {
  const rows = series.filter(row => row.metric.__name__ === identity || row.metric.interface === iface);
  if (rows.some(row => row.values.some(([time], index) => index > 0 && time < row.values[index - 1][0]))) return [];
  const boundaries = new Set<number>();
  const indexed = rows.map(row => {
    const byTime = new Map<number, Series['values']>();
    for (const point of row.values) {
      const time = point[0];
      if (time < now - minutes * 60 || time > now) continue;
      boundaries.add(time);
      const bucket = byTime.get(time);
      if (bucket) bucket.push(point); else byTime.set(time, [point]);
    }
    return { metric: row.metric, byTime };
  });
  const times = [...boundaries].sort((left, right) => left - right);
  return times.flatMap((end, index) => {
    const start = times[index - 1];
    if (start === undefined || end - start > 120) return [];
    const interval = indexed.map(({ metric, byTime }) => ({ metric, values: [...(byTime.get(start) ?? []), ...(byTime.get(end) ?? [])] }));
    const result = reading(interval, uid, iface, end);
    return typeof result === 'string' ? [] : [{ start, end, rx: result.rx, tx: result.tx }];
  });
}

// Sums the ports' interfaces only: series for interfaces no port names (VLAN,
// port-channel, management, loopback) are not part of the total. A name listed
// twice belongs to no single port, so it is left out.
export function deviceHistory(series: Series[], uid: string, interfaces: string[], now: number, minutes: TrafficMinutes = 10) {
  const recorded = new Set(interfaces.filter(iface => interfaces.indexOf(iface) === interfaces.lastIndexOf(iface)));
  const windowed = trafficWindow(series, now, minutes);
  const reporting = new Set(windowed.filter(row => recorded.has(row.metric.interface) && [receive, transmit].includes(row.metric.__name__)).map(row => row.metric.interface));
  const identities = windowed.filter(row => row.metric.__name__ === identity);
  const identityUnconfirmed = (identities.length > 0 || reporting.size > 0) && (identities.length !== 1 || identities[0].metric.device_uid !== uid);
  let verified = 0;
  const totals = new Map<string, { start: number; end: number; rx: number; tx: number; count: number }>();
  for (const iface of reporting) {
    const intervals = portHistory(windowed, uid, iface, now, minutes);
    if (intervals.length) verified++;
    for (const interval of intervals) {
      const key = `${interval.start}/${interval.end}`;
      const sum = totals.get(key) ?? { start: interval.start, end: interval.end, rx: 0, tx: 0, count: 0 };
      sum.rx += interval.rx;
      sum.tx += interval.tx;
      sum.count++;
      totals.set(key, sum);
    }
  }
  const samples = [...totals.values()].filter(sum => sum.count === reporting.size && Number.isFinite(sum.rx) && Number.isFinite(sum.tx)).sort((left, right) => left.start - right.start);
  return { samples, verified, reporting: reporting.size, recorded: recorded.size, identityUnconfirmed };
}
