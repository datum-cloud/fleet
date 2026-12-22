import type { MachineReading, Range } from '../lib/readings';
import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { ChartContainer, ChartTooltip, type ChartConfig } from '@datum-cloud/datum-ui/chart';
import { Area, AreaChart, CartesianGrid, XAxis, YAxis } from 'recharts';

const WORDS = MACHINE_PAGE_WORDS.readings;
// The fan's is the theme's blue, greyed to sit beside the power's.
const COLOR = { power: 'var(--btn-primary)', fan: 'color-mix(in srgb, var(--info) 35%, var(--muted-foreground))' };
const number = (value: number) => value.toLocaleString('en-US');

/** Three round lines around the values, never below zero. */
export function scaleOf(values: number[]): [number, number, number] {
  const low = Math.min(...values);
  const high = Math.max(...values);
  const need = Math.max(high - low, high * 0.1, 1) * 1.2;
  const base = 10 ** Math.floor(Math.log10(need / 2));
  for (const factor of [1, 2, 2.5, 5, 10, 20, 25, 50]) {
    const step = factor * base;
    const start = Math.max(0, Math.floor((low - (need - (high - low)) / 2) / step) * step);
    if (start + 2 * step >= high) return [start, start + step, start + 2 * step];
  }
  return [0, high / 2, high];
}

const timeText = (time: number, range: Range) =>
  new Date(time).toLocaleString('en-GB', range === '7d' ? { day: 'numeric', month: 'short' } : { hour: '2-digit', minute: '2-digit' });

function Reading({ active, payload, unit }: { active?: boolean; payload?: readonly { payload?: { time: number; value: number } }[]; unit: string }) {
  const point = payload?.[0]?.payload;
  if (!active || !point) return null;
  const time = new Date(point.time).toLocaleString('en-GB', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
  return (
    <div className="border-border bg-card text-card-foreground rounded-md border px-3 py-2 text-xs">
      <span className="font-medium">{`${number(point.value)} ${unit}`}</span>
      <br />
      <span className="text-muted-foreground">{time}</span>
    </div>
  );
}

/** Loaded on demand: recharts is larger than the rest of the page. */
export default function ReadingChart({ reading, range, label }: { reading: MachineReading; range: Range; label: string }) {
  const points = reading.points.map(({ time, value }) => ({ time, value }));
  const [start, end] = [points[0].time, points[points.length - 1].time];
  const lines = scaleOf(points.map(({ value }) => value));
  const times = [0, 1, 2, 3, 4].map((i) => start + ((end - start) * i) / 4);
  const config = { value: { label: WORDS.names[reading.key], color: COLOR[reading.key] } } satisfies ChartConfig;
  return (
    <ChartContainer config={config} className="fleet-chart" role="img" aria-label={label}>
      <AreaChart data={points} accessibilityLayer={false} margin={{ top: 8, right: 0, bottom: 0, left: 0 }}>
        <XAxis
          dataKey="time"
          type="number"
          scale="linear"
          domain={[start, end]}
          ticks={times}
          interval={0}
          height={24}
          tickLine={false}
          axisLine={false}
          tick={({ x, y, index, payload }) => (
            <text
              x={x}
              y={y}
              dy={10}
              fontSize={11}
              fill="var(--muted-foreground)"
              textAnchor={index === 0 ? 'start' : index === 4 ? 'end' : 'middle'}>
              {index === 4 ? WORDS.now : timeText(payload.value, range)}
            </text>
          )}
        />
        <YAxis
          orientation="right"
          type="number"
          domain={[lines[0], lines[2]]}
          ticks={lines}
          interval={0}
          width={48}
          tickLine={false}
          axisLine={false}
          tick={({ x, y, payload }) => (
            <text x={x} y={y} dy={4} fontSize={11} fill="var(--muted-foreground)">
              {number(payload.value)}
            </text>
          )}
        />
        {/* The grid is drawn first. Reference lines would be drawn over the area. */}
        <CartesianGrid vertical={false} stroke="var(--border)" />
        <ChartTooltip isAnimationActive={false} content={<Reading unit={reading.unit} />} />
        <Area
          dataKey="value"
          type="monotone"
          dot={false}
          stroke="var(--color-value)"
          strokeWidth={2}
          fill="var(--color-value)"
          fillOpacity={0.15}
          isAnimationActive={false}
        />
      </AreaChart>
    </ChartContainer>
  );
}
