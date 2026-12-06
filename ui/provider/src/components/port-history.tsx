import { ChartContainer, ChartTooltip, type ChartConfig } from '@datum-cloud/datum-ui/chart';
import { useState } from 'react';
import { CartesianGrid, Line, LineChart, XAxis, YAxis, useXAxisInverseScale } from 'recharts';
import { formatRate, type portHistory, type TrafficMinutes } from '../lib/network-traffic';

type Samples = ReturnType<typeof portHistory>;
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

function IntervalTooltip({ samples, pointerX }: { samples: Samples; pointerX: number | null }) {
  const inverse = useXAxisInverseScale();
  const time = pointerX === null ? undefined : inverse?.(pointerX);
  const sample = trafficIntervalAt(samples, time);
  if (!sample) return null;
  return <div className="inventory-traffic-tooltip">{utc(sample.start)}–{utc(sample.end)} UTC<br />
    RX {formatRate(sample.rx)} · TX {formatRate(sample.tx)}</div>;
}

// Receive is drawn above zero and transmit below it, mirrored on one scale.
export function PortHistory({ samples, now, minutes = 10 }: { samples: ReturnType<typeof portHistory>; now: number; minutes?: TrafficMinutes }) {
  const [pointerX, setPointerX] = useState<number | null>(null);
  const label = minutes >= 60 ? `${minutes / 60} h` : `${minutes} min`;
  if (!samples.length) return <p>Traffic history · No verified intervals in the last {label}</p>;
  const peaks = { rx: 0, tx: 0 };
  for (const sample of samples) {
    peaks.rx = Math.max(peaks.rx, sample.rx);
    peaks.tx = Math.max(peaks.tx, sample.tx);
  }
  const limit = Math.max(1, peaks.rx, peaks.tx);
  const points = trafficPoints(samples);
  const start = now - minutes * 60;
  const middle = (start + now) / 2;
  return <figure className="inventory-traffic-history">
    <figcaption><strong>Traffic history</strong> · Last {label}</figcaption>
    <div className="inventory-traffic-key">{(['rx', 'tx'] as const).map(direction =>
      <span key={direction} data-direction={direction}>{direction.toUpperCase()} · peak {formatRate(peaks[direction])}</span>)}</div>
    <ChartContainer config={config} className="inventory-traffic-chart" role="img"
      aria-label={`Traffic interval rates, last ${minutes} minutes. RX above zero, TX below. Scale: ${formatRate(limit)} each way.`}
      onPointerMove={event => setPointerX(event.clientX - event.currentTarget.getBoundingClientRect().left)}
      onPointerLeave={() => setPointerX(null)}>
      <LineChart data={points} accessibilityLayer={false} margin={{ top: 10, right: 14, bottom: 0, left: 0 }}>
        <CartesianGrid vertical={false} stroke="var(--border)" />
        <XAxis dataKey="time" type="number" scale="linear" domain={[start, now]} ticks={[start, middle, now]}
          interval="preserveStartEnd" tickFormatter={time => time === start ? `${label} ago` : time === now ? 'Now' : `${minutes / 2} min ago`}
          tick={{ fill: 'var(--muted-foreground)', fontSize: 11 }} tickLine={false} axisLine={false} />
        <YAxis type="number" domain={[-limit, limit]} ticks={[-limit, 0, limit]} width={70} tickFormatter={rate => formatRate(Math.abs(rate))}
          tick={{ fill: 'var(--muted-foreground)', fontSize: 11 }} tickLine={false} axisLine={false} />
        <ChartTooltip cursor={false} isAnimationActive={false} filterNull={false}
          content={<IntervalTooltip samples={samples} pointerX={pointerX} />} />
        <Line dataKey="rx" type="stepAfter" connectNulls={false} dot={false} activeDot={false}
          stroke="var(--color-rx)" strokeWidth={2} isAnimationActive={false} />
        <Line dataKey={point => point.tx === null ? null : -point.tx} name="tx" type="stepAfter" connectNulls={false} dot={false} activeDot={false}
          stroke="var(--color-tx)" strokeWidth={2} isAnimationActive={false} />
      </LineChart>
    </ChartContainer>
  </figure>;
}
