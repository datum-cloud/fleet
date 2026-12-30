// What the cards share: the page's words, card anchors, the stage and place
// readers, the facts list, the card table and the collapsible card.
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@datum-cloud/datum-ui/collapsible';
import { Card } from '@datum-cloud/datum-ui/card';
import { ChevronRight } from 'lucide-react';
import { useId, useMemo, useState, type ReactNode } from 'react';
import { HEALTH_WORDS, SERVER_PAGE } from '../../../../shared/wording';
import type { RawDevice } from '../../inventory';
import { zeroUInRack } from '../../lib/device-depth';
import { devicePlacement, placementFacility, zeroUText } from '../../lib/device-placement';
import { ageWords, ladder } from '../../lib/server-page';
import type { ServerHealth } from '../../lib/server-status';
import { FactRows, type FactRow } from '../fleet-ui';
import type { DetailHelpers } from '../inventory-record-detail';
import { useServerSummary } from '../server-page';

export const W = SERVER_PAGE.cards;

/** Which page a shared card is on: its anchor and test id carry it. */
export type CardScope = 'server' | 'device';
/** A card's anchor, for an issue's Review link. */
export const cardId = (scope: CardScope, key: string) => `fleet-${scope}-${key}`;
export const serverCardId = (key: string) => cardId('server', key);
export const HEALTH_KEY: Record<ServerHealth, keyof typeof HEALTH_WORDS> = { OK: 'ok', NeedsAction: 'needs-action', Unknown: 'unknown' };
export const NONE = <Text size="sm" textColor="muted">{W.notRecorded}</Text>;
export const or = (value: ReactNode) => value === undefined || value === null || value === '' ? NONE : value;
export const age = (now: number, at?: string) => { const time = at ? Date.parse(at) : NaN; return Number.isFinite(time) ? ageWords(Math.max(0, now - time)) : undefined; };

/** The server's stage, as the summary says or, without a current one, as the records imply. */
export function useStage(device: RawDevice) {
  const { state, records } = useServerSummary(device);
  const stage = state.current ? state.stage : records.stage;
  const label = state.current ? state.stageLabel : ladder(stage).find(step => step.state === 'current')?.staff;
  return { stage, label, health: state.health };
}

/** Where the Device is: its facility, rack and units, reported or planned. */
export function usePlace(device: RawDevice, helpers: DetailHelpers) {
  return useMemo(() => {
    const projected = devicePlacement(device, helpers.inventory);
    const placement = projected?.placement;
    const namespace = device.metadata.namespace;
    const facility = placement ? placementFacility(placement, namespace, helpers.inventory) : undefined;
    const zeroU = !!projected && zeroUInRack(projected, helpers.inventory);
    const units = zeroU ? zeroUText(placement) : placement?.position === undefined ? undefined : `U${placement.position}${(placement.height ?? 1) > 1 ? `–U${placement.position + (placement.height ?? 1) - 1}` : ''}`;
    const sites = facility ? helpers.inventory.physical.filter(record => record.kind === 'Site' && record.metadata.namespace === namespace && record.spec.facilityRefs?.some(ref => ref.name === facility)) : [];
    return { projected, placement, facility, units, sites, zeroU };
  }, [device, helpers.inventory]);
}

export function Facts({ rows }: { rows: FactRow[] }) {
  return <div className="px-4 py-3"><FactRows rows={rows} /></div>;
}

/** What is not reported, as one muted line instead of a row each. */
export function Missing({ text }: { text?: string }) {
  return text ? <Text as="p" size="xs" textColor="muted" className="px-4 pb-3" data-testid="fleet-plugin-server-missing">{text}</Text> : null;
}

/** "6 × A, 3 × B": equal values counted, in first-seen order. */
export function tally(values: string[]): string {
  const counts = new Map<string, number>();
  for (const value of values) counts.set(value, (counts.get(value) ?? 0) + 1);
  return [...counts].map(([value, count]) => count > 1 ? `${count} × ${value}` : value).join(', ');
}

export interface Column<T> { head: string; cell: (row: T) => ReactNode; empty?: (row: T) => boolean }

/** A card's table: a column whose every cell is empty is left out, so a table never shows a column of Not reported. */
export function CardTable<T>({ label, columns, rows, rowKey }: { label: string; columns: Column<T>[]; rows: T[]; rowKey: (row: T, index: number) => string }) {
  const shown = columns.filter(column => !column.empty || rows.some(row => !column.empty!(row)));
  return <div className="min-w-0 overflow-x-auto"><Table aria-label={label} className="inventory-dense-table">
    <TableHeader><TableRow>{shown.map(column => <TableHead key={column.head}>{column.head}</TableHead>)}</TableRow></TableHeader>
    <TableBody>{rows.map((row, index) => <TableRow key={rowKey(row, index)}>{shown.map(column => <TableCell key={column.head}>{column.cell(row)}</TableCell>)}</TableRow>)}</TableBody>
  </Table></div>;
}

/** A card that opens on demand, with the same frame and heading as every other card. Its body mounts only when open. */
export function CollapsibleCard({ id, title, testId, children }: { id: string; title: string; testId: string; children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const headingId = useId();
  return <Card id={id} role="region" aria-labelledby={headingId} className="min-w-0 scroll-mt-4 gap-0 overflow-hidden rounded-lg py-0 shadow-none" data-testid={testId}>
    <Collapsible open={open} onOpenChange={setOpen}>
      <Text as="h2" id={headingId} size="lg" weight="semibold" className={open ? 'border-b' : undefined}>
        <CollapsibleTrigger className="fleet-collapsible-trigger flex w-full items-center gap-2 px-4 py-3 text-left">
          <ChevronRight size={16} aria-hidden="true" />{title}
        </CollapsibleTrigger>
      </Text>
      <CollapsibleContent>{open && children}</CollapsibleContent>
    </Collapsible>
  </Card>;
}

const UNKNOWN_WORDS = new Set<string>([SERVER_PAGE.hardware.notRecorded, SERVER_PAGE.hardware.notReported, '—', '']);
export const blank = (value?: string) => value === undefined || UNKNOWN_WORDS.has(value);
export const muted = (value?: string) => blank(value) ? <Text size="sm" textColor="muted">{value || W.notRecorded}</Text> : value;
