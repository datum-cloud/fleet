const receive = 'fleet_network_receive_bytes_total';
const transmit = 'fleet_network_transmit_bytes_total';
const identity = 'fleet_network_device_info';

type Series = { metric: Record<string, string>; values: [number, string][] };

export async function readTraffic(namespace: string, name: string, signal: AbortSignal): Promise<Series[]> {
  const query = `{__name__=~"${receive}|${transmit}|${identity}",resource_namespace=${JSON.stringify(namespace)},resource_name=${JSON.stringify(name)}}[10m]`;
  const response = await fetch('/api/metrics', { method: 'POST', credentials: 'same-origin', signal,
    headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ type: 'instant', query }) });
  if (!response.ok) throw new Error(response.status === 403 ? 'Not available to you' : 'Metrics unavailable');
  const payload = (await response.json()).data;
  if (payload?.status !== 'success' || payload.data?.resultType !== 'matrix' || !Array.isArray(payload.data.result)
    || !payload.data.result.every((entry: Series) => entry?.metric && Array.isArray(entry.values) && entry.values.every(point => Array.isArray(point) && Number.isFinite(point[0]) && typeof point[1] === 'string'))) throw new Error('Metrics unavailable');
  return payload.data.result;
}

function formatRate(bits: number) {
  const units = ['b/s', 'kb/s', 'Mb/s', 'Gb/s', 'Tb/s'];
  const scale = Math.min(units.length - 1, Math.floor(Math.log10(Math.max(1, bits)) / 3));
  return `${Number((bits / 1000 ** scale).toFixed(1))} ${units[scale]}`;
}

export function portTraffic(series: Series[], uid: string, port: string, now: number): string {
  const counters = series.filter(entry => entry.metric.component_id === port && [receive, transmit].includes(entry.metric.__name__));
  if (!counters.length) return 'Not reported';
  const sources = series.filter(entry => entry.metric.__name__ === identity);
  if (sources.length !== 1 || sources[0].metric.device_uid !== uid) return 'Device identity unconfirmed';
  const info = sources[0];
  const verified = new Set(info.values.filter(([, value]) => value === '1').map(([time]) => time));
  const rates: string[] = [];
  let oldest = now;
  for (const family of [receive, transmit]) {
    const matches = counters.filter(entry => entry.metric.__name__ === family);
    if (matches.length > 1) return 'Multiple sources';
    if (!matches.length) return 'Incomplete reading';
    const entry = matches[0];
    if (!entry.metric.cluster || !entry.metric.site || ['cluster', 'site', 'device'].some(key => entry.metric[key] !== info.metric[key])) return 'Device identity unconfirmed';
    const points = entry.values;
    const last = points.at(-1)?.[0];
    if (last == null || last > now || !verified.has(last)) return 'Device identity unconfirmed';
    if (now - last > 300) return 'Stale reading';
    const window = points.filter(([time]) => time >= last - 300);
    if (window.length < 2) return 'Waiting for samples';
    let bytes = 0;
    let previous: number | undefined;
    let previousTime = -Infinity;
    for (const [time, raw] of window) {
      const value = Number(raw);
      if (!verified.has(time) || time < previousTime || !raw.trim() || !Number.isFinite(value) || value < 0) return 'Incomplete reading';
      if (time === previousTime) {
        if (value !== previous) return 'Incomplete reading';
        continue;
      }
      if (previous !== undefined) bytes += value < previous ? value : value - previous;
      previous = value;
      previousTime = time;
    }
    if (last === window[0][0]) return 'Waiting for samples';
    rates.push(formatRate(8 * bytes / (last - window[0][0])));
    oldest = Math.min(oldest, last);
  }
  return `RX ${rates[0]} · TX ${rates[1]} · ${Math.floor(now - oldest)}s ago`;
}
