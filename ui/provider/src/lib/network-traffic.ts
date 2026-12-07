// Network interface traffic for the staff Device page. The metrics store
// computes the rates per reported interface; the page sums them per physical
// port (network-interfaces.ts says which port carries which interface).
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

/** The interfaces the reading reports: every name with at least one point, in the order first seen. */
export function reportedInterfaces(series: TrafficSeries[]) {
  return [...new Set(series.filter(entry => entry.points.length).map(entry => entry.interface))];
}

// When several series carry one interface and direction, the one with the
// most recent point is the interface's.
function pick(series: TrafficSeries[], iface: string, direction: Direction) {
  let chosen: TrafficSeries['points'] | undefined;
  for (const entry of series) {
    if (entry.interface !== iface || entry.direction !== direction || !entry.points.length) continue;
    if (!chosen || entry.points.at(-1)![0] > chosen.at(-1)![0]) chosen = entry.points;
  }
  return chosen;
}

/**
 * RX and TX now, summed over the named interfaces. An interface counts when
 * both directions have a point no older than five minutes; with none, there
 * is no rate.
 */
export function portTraffic(series: TrafficSeries[], interfaces: string[], now: number): string | undefined {
  let total: { rx: number; tx: number } | undefined;
  for (const iface of new Set(interfaces)) {
    const rx = pick(series, iface, 'rx')?.at(-1);
    const tx = pick(series, iface, 'tx')?.at(-1);
    if (!rx || !tx || Math.min(rx[0], tx[0]) < now - 300) continue;
    total = { rx: (total?.rx ?? 0) + rx[1], tx: (total?.tx ?? 0) + tx[1] };
  }
  return total && `RX ${formatRate(total.rx)} · TX ${formatRate(total.tx)}`;
}

/**
 * Per time, both directions summed over the named interfaces that report
 * both at that time, so every sample's RX and TX come from the same
 * interfaces. An interface with one direction at a time adds nothing there.
 * A port passes the interfaces it carries. The Device passes every physical
 * port's, never a port channel's or a VLAN interface's, which repeat their
 * members' traffic.
 */
export function trafficHistory(series: TrafficSeries[], interfaces: string[]) {
  const totals = new Map<number, { rx: number; tx: number }>();
  let reporting = false;
  for (const iface of new Set(interfaces)) {
    const rx = pick(series, iface, 'rx') ?? [];
    const tx = new Map(pick(series, iface, 'tx'));
    if (rx.length || tx.size) reporting = true;
    for (const [time, rate] of rx) {
      if (!tx.has(time)) continue;
      const total = totals.get(time) ?? { rx: 0, tx: 0 };
      totals.set(time, { rx: total.rx + rate, tx: total.tx + tx.get(time)! });
    }
  }
  const samples = [...totals].sort(([left], [right]) => left - right)
    .map(([end, total]): TrafficSample => ({ start: end - STEP, end, ...total }));
  return { samples, reporting };
}
