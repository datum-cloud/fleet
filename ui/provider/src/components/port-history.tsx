import { ChartContainer, ChartTooltip, type ChartConfig } from '@datum-cloud/datum-ui/chart';
import { useState } from 'react';
import { Area, AreaChart, ReferenceLine, XAxis, YAxis, useXAxisInverseScale } from 'recharts';
import { formatRate, type TrafficMinutes, type TrafficSample } from '../lib/network-traffic';

type Samples = TrafficSample[];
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

/** The scale's edge: a round rate at least a third above the peak, so the corner labels never cover data. */
export function trafficScale(peak: number) {
  const floor = Math.max(1, peak) * 1.35;
  const base = 10 ** Math.floor(Math.log10(floor));
  return [1, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10].find(step => step * base >= floor)! * base;
}

// Receive is drawn above zero and transmit below it, mirrored on one scale.
// The corner labels name each direction and its scale, inside the plot so the
// chart keeps the full card width on a phone.
export function PortHistory({ samples, now, minutes = 10 }: { samples: Samples; now: number; minutes?: TrafficMinutes }) {
  const [pointerX, setPointerX] = useState<number | null>(null);
  const label = minutes >= 60 ? `${minutes / 60} h` : `${minutes} min`;
  if (!samples.length) return <p>Traffic history · No traffic in the last {label}</p>;
  const limit = trafficScale(Math.max(...samples.flatMap(sample => [sample.rx, sample.tx])));
  const points = trafficPoints(samples);
  const start = now - minutes * 60;
  const middle = (start + now) / 2;
  return <figure className="inventory-traffic-history">
    <ChartContainer config={config} className="inventory-traffic-chart" role="img"
      aria-label={`Traffic interval rates, last ${minutes} minutes. RX above zero, TX below. Scale: ${formatRate(limit)} each way.`}
      onPointerMove={event => setPointerX(event.clientX - event.currentTarget.getBoundingClientRect().left)}
      onPointerLeave={() => setPointerX(null)}>
      <AreaChart data={points} accessibilityLayer={false} margin={{ top: 4, right: 0, bottom: 0, left: 0 }}>
        <XAxis dataKey="time" type="number" scale="linear" domain={[start, now]} ticks={[start, middle, now]} interval={0} height={30}
          tickLine={false} axisLine={false} tick={({ x, y, index, payload }) =>
            <text x={x} y={y} dy={12} fontSize={11} fill="var(--muted-foreground)" textAnchor={(['start', 'middle', 'end'] as const)[index]}>
              {payload.value === start ? `${label} ago` : payload.value === now ? 'Now' : `${minutes / 2} min ago`}
            </text>} />
        <YAxis hide type="number" domain={[-limit, limit]} ticks={[-limit, 0, limit]} />
        {[-limit, 0, limit].map(rate => <ReferenceLine key={rate} y={rate} stroke="var(--border)" />)}
        <ChartTooltip cursor={false} isAnimationActive={false} filterNull={false}
          content={<IntervalTooltip samples={samples} pointerX={pointerX} />} />
        <Area dataKey="rx" type="stepAfter" connectNulls={false} dot={false} activeDot={false}
          stroke="var(--color-rx)" strokeWidth={2} fill="var(--color-rx)" fillOpacity={0.2} isAnimationActive={false} />
        <Area dataKey={point => point.tx === null ? null : -point.tx} name="tx" type="stepAfter" connectNulls={false} dot={false} activeDot={false}
          stroke="var(--color-tx)" strokeWidth={2} fill="var(--color-tx)" fillOpacity={0.2} isAnimationActive={false} />
      </AreaChart>
    </ChartContainer>
    <span aria-hidden="true" className="inventory-traffic-scale">RX {formatRate(limit)}</span>
    <span aria-hidden="true" className="inventory-traffic-scale">TX {formatRate(limit)}</span>
  </figure>;
}
