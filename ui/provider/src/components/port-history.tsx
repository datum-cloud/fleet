import { ChartContainer, ChartTooltip, type ChartConfig } from '@datum-cloud/datum-ui/chart';
import { useState } from 'react';
import { CartesianGrid, Line, LineChart, XAxis, YAxis, useXAxisInverseScale } from 'recharts';
import { formatRate, type portHistory, type TrafficMinutes } from '../lib/network-traffic';

type Samples = ReturnType<typeof portHistory>;
type Direction = 'rx' | 'tx';
const config = {
  rx: { label: 'Receive', color: 'var(--chart-1)' },
  tx: { label: 'Transmit', color: 'var(--chart-2)' },
} satisfies ChartConfig;
const utc = (time: number) => new Date(time * 1000).toISOString().slice(11, 19);

export function trafficPoints(samples: Samples) {
  const points: { time: number; rx: number | null; tx: number | null }[] = [];
  samples.forEach((sample, index) => {
    const next = samples[index + 1];
    points.push({ time: sample.start, rx: sample.rx, tx: sample.tx });
    if (next?.start !== sample.end) {
      points.push({ time: sample.end, rx: sample.rx, tx: sample.tx });
      if (next) points.push({ time: (sample.end + next.start) / 2, rx: null, tx: null });
    }
  });
  return points;
}

export function trafficIntervalAt(samples: Samples, time: unknown) {
  return typeof time === 'number' ? samples.find(interval => interval.start <= time && time < interval.end) : undefined;
}

function IntervalTooltip({ samples, direction, pointerX }: { samples: Samples; direction: Direction; pointerX: number | null }) {
  const inverse = useXAxisInverseScale();
  const time = pointerX === null ? undefined : inverse?.(pointerX);
  const sample = trafficIntervalAt(samples, time);
  if (!sample) return null;
  return <div className="inventory-traffic-tooltip">{utc(sample.start)}–{utc(sample.end)} UTC<br />
    {direction.toUpperCase()} {formatRate(sample[direction])}</div>;
}

function TrafficSeries({ direction, samples, points, now, minutes, label, limit, peak }: {
  direction: Direction; samples: Samples; points: ReturnType<typeof trafficPoints>; now: number;
  minutes: TrafficMinutes; label: string; limit: number; peak: number;
}) {
  const [pointerX, setPointerX] = useState<number | null>(null);
  const start = now - minutes * 60;
  const middle = (start + now) / 2;
  return <div className="inventory-traffic-series">
    <div className="inventory-traffic-key"><strong>{config[direction].label}</strong>
      <span>{direction.toUpperCase()} · peak {formatRate(peak)}</span></div>
    <ChartContainer config={config} className="inventory-traffic-chart" role="img"
      aria-label={`${direction.toUpperCase()} interval rates, last ${minutes} minutes. Scale: zero to ${formatRate(limit)}.`}
      onPointerMove={event => setPointerX(event.clientX - event.currentTarget.getBoundingClientRect().left)}
      onPointerLeave={() => setPointerX(null)}>
      <LineChart data={points} accessibilityLayer={false} margin={{ top: 10, right: 14, bottom: 0, left: 0 }}>
        <CartesianGrid vertical={false} stroke="var(--border)" />
        <XAxis dataKey="time" type="number" scale="linear" domain={[start, now]} ticks={[start, middle, now]}
          interval="preserveStartEnd" tickFormatter={time => time === start ? `${label} ago` : time === now ? 'Now' : `${minutes / 2} min ago`}
          tick={{ fill: 'var(--muted-foreground)', fontSize: 11 }} tickLine={false} axisLine={false} />
        <YAxis type="number" domain={[0, limit]} ticks={[0, limit / 2, limit]} width={70} tickFormatter={formatRate}
          tick={{ fill: 'var(--muted-foreground)', fontSize: 11 }} tickLine={false} axisLine={false} />
        <ChartTooltip cursor={false} isAnimationActive={false} filterNull={false}
          content={<IntervalTooltip samples={samples} direction={direction} pointerX={pointerX} />} />
        <Line dataKey={direction} type="stepAfter" connectNulls={false} dot={false} activeDot={false}
          stroke={`var(--color-${direction})`} strokeWidth={2} isAnimationActive={false} />
      </LineChart>
    </ChartContainer>
  </div>;
}

export function PortHistory({ samples, now, minutes = 10 }: { samples: ReturnType<typeof portHistory>; now: number; minutes?: TrafficMinutes }) {
  const label = minutes >= 60 ? `${minutes / 60} h` : `${minutes} min`;
  if (!samples.length) return <p>Traffic history · No verified intervals in the last {label}</p>;
  const peaks = { rx: 0, tx: 0 };
  for (const sample of samples) {
    peaks.rx = Math.max(peaks.rx, sample.rx);
    peaks.tx = Math.max(peaks.tx, sample.tx);
  }
  const limit = Math.max(1, peaks.rx, peaks.tx);
  const points = trafficPoints(samples);
  return <figure className="inventory-traffic-history">
    <figcaption><strong>Traffic history</strong> · Last {label}</figcaption>
    {(['rx', 'tx'] as const).map(direction => <TrafficSeries key={direction} direction={direction} samples={samples}
      points={points} now={now} minutes={minutes} label={label} limit={limit} peak={peaks[direction]} />)}
    <details><summary>Verified intervals</summary>
      <p>Times are UTC. Unlisted periods have no verified rate.</p>
      <ul>{samples.map(sample => <li key={sample.end}>
        {utc(sample.start)}–{utc(sample.end)}: RX {formatRate(sample.rx)}, TX {formatRate(sample.tx)}
      </li>)}</ul>
    </details>
  </figure>;
}
