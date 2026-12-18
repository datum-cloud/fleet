// Small building blocks for the Datum look on Fleet's staff pages (proposal
// "Design system notes"): the compact status pill, count chips, the panel
// with its head strip, the "Label: value" stat strip and the dashed
// placeholder for a field Fleet cannot supply yet. Each is composed from
// datum-ui (Badge, Card, Separator, Text) and from utility classes the host
// or datum-ui already ship, so they render the same inside staff-portal.
// The ones datum-ui lacks (compact pill size, CountChipGroup, panel head,
// stat strip, FuturePlaceholder) are candidates for datum-ui.

import { Badge } from '@datum-cloud/datum-ui/badge';
import { Card } from '@datum-cloud/datum-ui/card';
import { Separator } from '@datum-cloud/datum-ui/separator';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Fragment, useId, type ReactNode } from 'react';
import { Link } from 'react-router';
import { StatusBadge } from './status-badge';
import './fleet-ui.css';
import type { ServerHealth, ServerStage } from '../lib/server-status';

/**
 * What a state means, which fixes its colour everywhere: OK and Free are lime,
 * Needs action amber, Failed and Down red, Reserved and running info blue, In
 * use navy on grey, Unknown grey (never red, never counted as failed).
 */
export type Tone = 'ok' | 'attention' | 'fault' | 'info' | 'inUse' | 'unknown';

// The compact uppercase size staff-portal's own status badges use (status-badge.tsx).
const PILL = 'h-4 px-[5px] text-4xs leading-4 font-medium tracking-[0.3px] uppercase whitespace-nowrap';
const CHIP = 'h-5 rounded-sm px-1.5 py-0 text-xs font-medium whitespace-nowrap';

// Tones the shared StatusBadge carries in staff-portal's own colours.
const STATUS_TONE = { ok: 'success', attention: 'warning', fault: 'danger', unknown: 'muted' } as const;
// Info and in use use datum-ui's colour tokens.
const TONE_CLASS: Record<'info' | 'inUse', string> = { info: '', inUse: 'border-transparent bg-muted text-foreground' };

/** One state word, uppercase and compact: a stage, a health, a component's state, a result. */
export function Pill({ tone, children, testId }: { tone: Tone; children: ReactNode; testId?: string }) {
  // Info is datum-ui's own light info badge; in use is navy on grey.
  if (tone === 'info' || tone === 'inUse') return <Badge type={tone === 'info' ? 'info' : undefined} theme="light" data-tone={tone} data-testid={testId} className={`inline-flex w-fit items-center ${PILL} ${TONE_CLASS[tone]}`}>{children}</Badge>;
  return <span data-testid={testId}><StatusBadge type={STATUS_TONE[tone]}>{children}</StatusBadge></span>;
}

export interface Count {
  key: string;
  /** The number, as staff read it: "72 Free". */
  count: number;
  word: string;
  tone: Tone;
  /** Opens the list filtered to exactly these rows. */
  to?: string;
  /** A caveat on hover, also read to screen readers. Without one, the tooltip is the chip's full text, for a chip cut short. */
  hint?: string;
}

const CHIP_TYPE: Record<Tone, { type: 'tertiary' | 'warning' | 'danger' | 'info' | 'muted'; theme: 'solid' | 'light'; className?: string }> = {
  ok: { type: 'tertiary', theme: 'light', className: 'fleet-lime' },
  attention: { type: 'warning', theme: 'light', className: 'border-amber-200 bg-amber-100 text-amber-800' },
  fault: { type: 'danger', theme: 'light' },
  info: { type: 'info', theme: 'light' },
  inUse: { type: 'muted', theme: 'light', className: 'bg-muted text-foreground' },
  unknown: { type: 'muted', theme: 'light' },
};

/** A number with its word, tinted by what it means. */
export function CountChip({ item }: { item: Count }) {
  const style = CHIP_TYPE[item.tone];
  const chip = (
    <Badge type={style.type} theme={style.theme} data-tone={item.tone} data-testid="fleet-plugin-count-chip" data-key={item.key} data-count={item.count} title={item.hint ?? `${item.count.toLocaleString('en-US')} ${item.word}`} className={`${CHIP} ${style.className ?? ''}`}>
      {item.count.toLocaleString('en-US')} {item.word}
      {item.hint && <span className="sr-only">: {item.hint}</span>}
    </Badge>
  );
  return item.to ? <Link to={item.to} className="no-underline">{chip}</Link> : chip;
}

/** A row of count chips. Zero counts are left out unless `keepZero` names them. */
export function CountChipGroup({ items, keepZero = [], nowrap = false }: { items: Count[]; keepZero?: string[]; nowrap?: boolean }) {
  const shown = items.filter((item) => item.count > 0 || keepZero.includes(item.key));
  return <span className={`inline-flex items-center gap-1 ${nowrap ? '' : 'flex-wrap'}`}>{shown.map((item) => <CountChip key={item.key} item={item} />)}</span>;
}

/** A panel: a card with a 32 px head strip (title, count, then a hint or actions on the right). */
export function Panel({ title, count, aside, children, testId, flush = false }: { title: ReactNode; count?: ReactNode; aside?: ReactNode; children: ReactNode; testId?: string; flush?: boolean }) {
  const id = useId();
  return (
    <Card role="region" aria-labelledby={id} className="min-w-0 gap-0 overflow-hidden rounded-md py-0 shadow-none" data-testid={testId}>
      <div className="fleet-card-band flex min-h-8 flex-wrap items-center gap-2 border-b px-3 py-1">
        <Text as="h2" id={id} size="sm" weight="semibold">{title}</Text>
        {count}
        {aside && <span className="ml-auto flex flex-wrap items-center gap-2">{aside}</span>}
      </div>
      {/* A wide table scrolls inside the panel, never the page. */}
      <div className={flush ? 'min-w-0' : 'min-w-0 overflow-x-auto p-3'}>{children}</div>
    </Card>
  );
}

export interface Stat {
  key: string;
  label: string;
  value: ReactNode;
  to?: string;
  /** The number behind the value, as data-count on it. */
  count?: number;
}

/**
 * "Label: value" totals divided by rules, as the breadcrumb row and the overview strip show them.
 * At the page's top edge (`top`) it sits just under the host's breadcrumb, right-aligned on a wide
 * screen with `lead` at its left end: the Servers overview's totals and All servers' stage totals.
 */
export function StatStrip({ items, label, testId, top, lead, valueTestId }: { items: Stat[]; label: string; testId?: string; top?: boolean; lead?: ReactNode; valueTestId?: string }) {
  return (
    <div role="group" aria-label={label} className={top ? '-mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 lg:justify-end' : 'flex flex-wrap items-center gap-x-4 gap-y-1'} data-testid={testId}>
      {lead && <Text size="xs" textColor="muted" className="lg:mr-auto">{lead}</Text>}
      {items.map((item, index) => (
        <Fragment key={item.key}>
          {index > 0 && <Separator orientation="vertical" className="h-4" />}
          <Text size="sm" textColor="muted" data-key={item.key}>
            {item.label}:{' '}
            {item.to
              ? <Link to={item.to} className="font-semibold text-foreground" data-testid={valueTestId} data-count={item.count}>{item.value}</Link>
              : <span className="font-semibold text-foreground" data-count={item.count}>{item.value}</span>}
          </Text>
        </Fragment>
      ))}
    </div>
  );
}

/** A field Fleet cannot supply yet, naming the slice that brings it. Never a 0, a fake number or a green state. */
export function Future({ children }: { children: ReactNode }) {
  return <span className="inline-flex w-fit items-center rounded-sm border border-dashed px-1.5 py-0.5 text-xs italic text-muted-foreground" data-testid="fleet-plugin-future">{children}</span>;
}

/** A stage's pill colour: Offered is lime, In use navy on grey, Releasing info blue, the rest grey. */
export const stageTone = (stage?: ServerStage): Tone => (stage === 'Offered' ? 'ok' : stage === 'InUse' ? 'inUse' : stage === 'Releasing' ? 'info' : 'unknown');

/** The same colours by the shared wording's stage keys. */
export const stageKeyTone = (stage?: string): Tone => (stage === 'offered' ? 'ok' : stage === 'in-use' ? 'inUse' : stage === 'releasing' ? 'info' : 'unknown');

/** A health's pill colour. Unknown is grey, never red. */
export const healthTone = (health: ServerHealth): Tone => (health === 'OK' ? 'ok' : health === 'NeedsAction' ? 'attention' : 'unknown');

/** "40 s", "3 min", "2 h": how long ago, for "Updated … ago". */
export function shortAge(ms: number): string {
  const seconds = Math.max(0, Math.round(ms / 1000));
  if (seconds < 90) return `${seconds} s`;
  const minutes = Math.round(seconds / 60);
  return minutes < 90 ? `${minutes} min` : `${Math.round(minutes / 60)} h`;
}

export interface FactRow {
  label: string;
  value: ReactNode;
  /** A short grey note after the value, such as "from records". */
  hint?: string;
}

/** Dense "label  value" rows for a panel: 13 px values, small grey labels, a hairline between rows. */
export function FactRows({ rows, testId }: { rows: FactRow[]; testId?: string }) {
  return (
    <dl className="divide-y text-sm" data-testid={testId}>
      {rows.map((row) => (
        <div key={row.label} className="flex gap-3 py-1">
          <dt className="w-28 shrink-0 text-xs text-muted-foreground">{row.label}</dt>
          <dd className="min-w-0 flex-1">
            {row.value}
            {row.hint && <Text size="xs" textColor="muted"> · {row.hint}</Text>}
          </dd>
        </div>
      ))}
    </dl>
  );
}
