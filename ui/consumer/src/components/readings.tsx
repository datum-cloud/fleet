import { RANGES, useMachineReadings, type MachineReading, type Range } from '../lib/readings';
import type { MachineDetail } from '../types';
import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { Badge } from '@datum-cloud/datum-ui/badge';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { Skeleton } from '@datum-cloud/datum-ui/skeleton';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@datum-cloud/datum-ui/tabs';
import { Component, lazy, Suspense, useState, type ReactNode } from 'react';

const WORDS = MACHINE_PAGE_WORDS.readings;
const ReadingChart = lazy(() => import('./reading-chart'));

// The chart's code is a separate file. If it can't be fetched, the figures stay.
class ChartBoundary extends Component<{ children: ReactNode }, { failed: boolean }> {
  state = { failed: false };
  static getDerivedStateFromError() {
    return { failed: true };
  }
  render() {
    return this.state.failed ? <p className="text-muted-foreground text-sm">{WORDS.chartFailed}</p> : this.props.children;
  }
}

function ReadingCard({ reading, range }: { reading: MachineReading; range: Range }) {
  const values = reading.points.map(({ value }) => value);
  if (values.length === 0) return null;
  const text = (value: number) => Math.round(value).toLocaleString('en-US');
  const now = text(values[values.length - 1]);
  const average = text(values.reduce((sum, value) => sum + value, 0) / values.length);
  const peak = text(Math.max(...values));
  const name = WORDS.names[reading.key];
  const label = WORDS.chart(name, WORDS.ranges[range], reading.sample, `${now} ${reading.unit}`, average, peak);
  return (
    <Card size="sm" className="min-w-0" data-testid={`fleet-plugin-reading-${reading.key}`}>
      <CardContent className="flex min-w-0 flex-col gap-3">
        <div className="flex flex-wrap items-end justify-between gap-x-6 gap-y-1">
          <div className="flex flex-col gap-1">
            <span className="text-muted-foreground text-xs">{name}</span>
            <span className="flex items-baseline gap-1.5">
              <span className="text-2xl font-semibold">{now}</span>
              <span className="text-muted-foreground text-sm">{reading.unit}</span>
            </span>
          </div>
          <span className="text-muted-foreground flex gap-4 text-xs">
            <span>
              {WORDS.average} <span className="text-foreground">{average}</span>
            </span>
            <span>
              {WORDS.peak} <span className="text-foreground">{peak}</span>
            </span>
          </span>
        </div>
        <ChartBoundary>
          <Suspense fallback={<Skeleton className="fleet-chart rounded" aria-label={WORDS.chartLoading} />}>
            <ReadingChart reading={reading} range={range} label={label} />
          </Suspense>
        </ChartBoundary>
      </CardContent>
    </Card>
  );
}

/** Power draw and fan speed over one shared range. */
export function Readings({ machine }: { machine: MachineDetail }) {
  const [range, setRange] = useState<Range>('24h');
  const readings = useMachineReadings(machine, range);
  return (
    <section aria-labelledby="fleet-readings-title" data-testid="fleet-plugin-readings">
      <Tabs value={range} onValueChange={(next) => setRange(next as Range)} className="gap-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-3">
            <h2 id="fleet-readings-title" className="text-base font-semibold">{WORDS.title}</h2>
            {readings.some(({ sample }) => sample) && (
              <Badge type="muted" theme="light" className="fleet-chip font-normal" data-tone="quiet" data-testid="fleet-plugin-sample-data">{WORDS.sample}</Badge>
            )}
          </div>
          <TabsList aria-label={WORDS.range}>
            {RANGES.map((key) => (
              <TabsTrigger key={key} value={key}>{WORDS.ranges[key]}</TabsTrigger>
            ))}
          </TabsList>
        </div>
        <TabsContent value={range} tabIndex={-1}>
          <div className="grid gap-4 lg:grid-cols-2">
            {readings.map((reading) => (
              <ReadingCard key={reading.key} reading={reading} range={range} />
            ))}
          </div>
        </TabsContent>
      </Tabs>
    </section>
  );
}
