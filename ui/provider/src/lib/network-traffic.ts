// Network port traffic for the staff Device page. The metrics store computes
// the rates; the page groups them by interface and shows them as reported.
const receive = 'fleet_network_receive_bytes_total';
const transmit = 'fleet_network_transmit_bytes_total';
const STEP = 60;

export const trafficMinutes = [10, 30, 60, 120] as const;
export type TrafficMinutes = typeof trafficMinutes[number];

type Direction = 'rx' | 'tx';
/** One rate series in bits per second; times are unix seconds. */
export type TrafficSeries = { interface: string; direction: Direction; points: [time: number, rate: number][] };
/** One step of rates, drawn over [start, end]. */
export type TrafficSample = { start: number; end: number; rx: number; tx: number };

export function trafficQuery(namespace: string, name: string) {
  const selector = `{resource_namespace=${JSON.stringify(namespace)},resource_name=${JSON.stringify(name)}}`;
  return `label_replace(rate(${receive}${selector}[3m]) * 8, "direction", "rx", "", "") or label_replace(rate(${transmit}${selector}[3m]) * 8, "direction", "tx", "", "")`;
}

// The store's point time is not documented as seconds or milliseconds; a
// value past the year 5138 in seconds is read as milliseconds.
const seconds = (time: number) => time > 1e11 ? time / 1000 : time;
const isRecord = (value: unknown): value is Record<string, unknown> => typeof value === 'object' && value !== null && !Array.isArray(value);

export async function readTraffic(namespace: string, name: string, signal: AbortSignal, minutes: TrafficMinutes, now = Date.now() / 1000): Promise<TrafficSeries[]> {
  const end = Math.floor(now);
  const response = await fetch('/api/metrics', { method: 'POST', credentials: 'same-origin', signal,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ type: 'chart', query: trafficQuery(namespace, name), timeRange: { start: end - minutes * 60, end }, step: `${STEP}s` }) });
  if (!response.ok) throw new Error(response.status === 403 ? 'Not available to you' : 'Metrics unavailable');
  const payload: unknown = (await response.json().catch(() => undefined))?.data;
  if (!isRecord(payload) || !Array.isArray(payload.series)) throw new Error('Metrics unavailable');
  return payload.series.flatMap((entry: unknown): TrafficSeries[] => {
    if (!isRecord(entry) || !isRecord(entry.labels) || !Array.isArray(entry.data)) throw new Error('Metrics unavailable');
    const points = entry.data.map((point: unknown): [number, number] => {
      if (!isRecord(point) || typeof point.timestamp !== 'number' || !Number.isFinite(point.timestamp)
        || (typeof point.value !== 'number' && typeof point.value !== 'string')) throw new Error('Metrics unavailable');
      return [seconds(point.timestamp), typeof point.value === 'string' && !point.value.trim() ? NaN : Number(point.value)];
    }).filter(([, rate]) => Number.isFinite(rate)).sort((left, right) => left[0] - right[0]);
    const { interface: iface, direction } = entry.labels;
    return typeof iface === 'string' && (direction === 'rx' || direction === 'tx') ? [{ interface: iface, direction, points }] : [];
  });
}

export function formatRate(bits: number) {
  const units = ['b/s', 'kb/s', 'Mb/s', 'Gb/s', 'Tb/s'];
  const scale = Math.min(units.length - 1, Math.floor(Math.log10(Math.max(1, bits)) / 3));
  return `${Number((bits / 1000 ** scale).toFixed(1))} ${units[scale]}`;
}

/**
 * The interface name each NetworkPort component's series carry: the
 * collector labels a series `interface="<name the device reports>"`, which is
 * the component's name, not its id. A name two ports share maps to neither.
 */
export function portInterfaces(components: { id: string; name: string; type: string }[]) {
  const ports = components.filter(component => component.type === 'NetworkPort' && component.name);
  const uses = new Map<string, number>();
  for (const port of ports) uses.set(port.name, (uses.get(port.name) ?? 0) + 1);
  return new Map(ports.filter(port => uses.get(port.name) === 1).map(port => [port.id, port.name]));
}

// When several series carry one interface and direction, the one with the
// most recent point is the port's.
function pick(series: TrafficSeries[], iface: string, direction: Direction) {
  let chosen: TrafficSeries['points'] | undefined;
  for (const entry of series) {
    if (entry.interface !== iface || entry.direction !== direction || !entry.points.length) continue;
    if (!chosen || entry.points.at(-1)![0] > chosen.at(-1)![0]) chosen = entry.points;
  }
  return chosen;
}

/** RX and TX from each direction's latest point, or nothing when either is missing or older than five minutes. */
export function portTraffic(series: TrafficSeries[], iface: string, now: number): string | undefined {
  const rx = pick(series, iface, 'rx')?.at(-1);
  const tx = pick(series, iface, 'tx')?.at(-1);
  return rx && tx && Math.min(rx[0], tx[0]) >= now - 300 ? `RX ${formatRate(rx[1])} · TX ${formatRate(tx[1])}` : undefined;
}

function samples(rx: Map<number, number>, tx: Map<number, number>): TrafficSample[] {
  return [...rx.keys()].filter(time => tx.has(time)).sort((left, right) => left - right)
    .map(end => ({ start: end - STEP, end, rx: rx.get(end)!, tx: tx.get(end)! }));
}

/** One sample per time both directions report; a time only one reports is left out. */
export function portHistory(series: TrafficSeries[], iface: string): TrafficSample[] {
  return samples(new Map(pick(series, iface, 'rx')), new Map(pick(series, iface, 'tx')));
}

/**
 * Per time, the sum of each direction over the ports that report it. Series for
 * interfaces no port names (VLAN, port-channel, management, loopback) are not
 * added, and a name listed twice belongs to no single port.
 */
export function deviceHistory(series: TrafficSeries[], interfaces: string[]) {
  const ports = interfaces.filter(iface => interfaces.indexOf(iface) === interfaces.lastIndexOf(iface));
  const totals = { rx: new Map<number, number>(), tx: new Map<number, number>() };
  let reporting = false;
  for (const iface of ports) {
    for (const direction of ['rx', 'tx'] as const) {
      for (const [time, rate] of pick(series, iface, direction) ?? []) {
        reporting = true;
        totals[direction].set(time, (totals[direction].get(time) ?? 0) + rate);
      }
    }
  }
  return { samples: samples(totals.rx, totals.tx), reporting };
}
