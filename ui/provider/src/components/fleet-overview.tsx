// Servers › Overview (proposal §3a, slice P2; Pencil frames "Proposal — Fleet
// overview" and "· Facility cards"). It answers, in order: what needs me,
// where is the fleet in its lifecycle, how much can we sell where, and what
// is running now. Every number is a link to All servers filtered to exactly
// those rows: each count is worked out by the same facet filter the link
// opens (applyServerQuery), so the two cannot disagree. Fields Fleet cannot
// supply yet are named once, in one quiet line, never shown as 0.

import { Card } from '@datum-cloud/datum-ui/card';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Tabs, TabsLinkTrigger, TabsList } from '@datum-cloud/datum-ui/tabs';
import { Text } from '@datum-cloud/datum-ui/typography';
import { ChevronRight } from 'lucide-react';
import { useMemo, type ReactNode } from 'react';
import { Link, useLocation } from 'react-router';
import { pluginBase } from './device-usage';
import { CAPACITY_ORDER, CAPACITY_WORDS, FLEET_OVERVIEW_WORDS as W, HEALTH_WORDS, OPERATION_WORDS, SERVER_LIST_WORDS, STAGES, type CapacityKey, type OperationKey } from '../../../shared/wording';
import { applyServerQuery, NO_SALE_RECORD, NO_SUMMARY_REASONS, needsAttention, type Faceted, type ServerQuery } from '../lib/server-facets';
import type { FacilitySummary, ServerPlacement } from '../lib/server-placement';
import { CountChipGroup, Panel, Pill, stageKeyTone, type Count, type Tone } from './fleet-ui';
import { Separator } from '@datum-cloud/datum-ui/separator';
import { Fragment } from 'react';

type Facets = ServerQuery['facets'];
/** The count a facet filter returns and the list it opens. */
type Linker = (facets: Facets, group?: ServerQuery['group']) => Linked;

export interface OverviewItem extends Faceted {
  placement?: ServerPlacement;
}

/** A number and the list it opens. */
interface Linked {
  count: number;
  to: string;
}

export type OverviewView = 'cards' | 'table';
export type OverviewRows = 'facility' | 'model' | 'offering';

const CAPACITY_TONE: Record<CapacityKey, Tone> = { free: 'ok', reserved: 'info', 'in-use': 'inUse', 'not-ready': 'unknown', retired: 'unknown' };
const HEALTH_TONE = { ok: 'ok', 'needs-action': 'attention', unknown: 'unknown' } as const;

const fmt = (value: number) => value.toLocaleString('en-US');

/** Reasons that say Fleet has no current summary: our missing data, not a staff action, so the queue leaves them out. */
const NO_SUMMARY = new Set(NO_SUMMARY_REASONS);
const kva = (va: number) => `${fmt(Math.round(va / 1000))} kVA`;

export function FleetOverview({
  items,
  facilities,
  listHref,
  overviewHref,
  view,
  rows,
  updated,
  fromRecords,
}: {
  items: OverviewItem[];
  facilities: Map<string, FacilitySummary>;
  /** All servers with these facets. */
  listHref: (facets: Facets, group?: ServerQuery['group']) => string;
  /** The overview with its own view and rows choice. */
  overviewHref: (next: { view?: OverviewView; rows?: OverviewRows }) => string;
  view: OverviewView;
  rows: OverviewRows;
  updated?: string;
  /** Some stages come from records because the summaries are not current. */
  fromRecords: boolean;
}) {
  // The count a facet filter returns, and its link: one function, so they agree.
  const linked = useMemo(() => (facets: Facets, group?: ServerQuery['group']): Linked => ({
    count: applyServerQuery(items, { view: 'all', facets, group: 'none' }).length,
    to: listHref(facets, group),
  }), [items, listHref]);
  const operations = useMemo(() => [...new Set(items.flatMap((item) => (item.values.operation ? [item.values.operation.key] : [])))] as OperationKey[], [items]);

  const totals = [
    { key: 'servers', label: W.servers, ...linked({}) },
    { key: 'in-use', label: W.inUse, ...linked({ capacity: ['in-use'] }) },
    { key: 'free', label: W.free, ...linked({ capacity: ['free'] }) },
    { key: 'needs-action', label: W.needsAction, ...linked({ health: ['needs-action'] }) },
    { key: 'unknown', label: W.unknown, ...linked({ health: ['unknown'] }) },
    { key: 'running', label: W.running, ...(operations.length ? linked({ operation: operations }) : { count: 0, to: listHref({}) }) },
    { key: 'retired', label: W.retired, ...linked({ stage: ['retired'] }) },
  ];

  return (
    <div className="flex flex-col gap-4" data-testid="fleet-plugin-overview">
      {/* The stat bar: bold numbers between hairlines, as the target's summary line. */}
      <div role="group" aria-label={W.totals} className="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-md border bg-muted/40 px-3 py-2" data-testid="fleet-plugin-overview-totals">
        {totals.map((t, index) => (
          <Fragment key={t.key}>
            {index > 0 && <Separator orientation="vertical" className="h-4" />}
            <Text size="sm" textColor="muted" data-key={t.key}>
              {t.label}: <Link to={t.to} className="font-semibold text-foreground" data-testid="fleet-plugin-overview-number" data-count={t.count}>{fmt(t.count)}</Link>
            </Text>
          </Fragment>
        ))}
        {updated && <Text size="xs" textColor="muted" className="ml-auto">{updated}</Text>}
      </div>
      {fromRecords && <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-overview-from-records">{W.fromRecords}</Text>}
      <div className="flex flex-col gap-4 lg:flex-row lg:items-start">
        <div className="min-w-0 flex-1"><NeedsAttention items={items} linked={linked} /></div>
        <div className="min-w-0 flex-1"><Lifecycle linked={linked} items={items} /></div>
      </div>
      <Capacity items={items} facilities={facilities} linked={linked} view={view} rows={rows} overviewHref={overviewHref} />
      {operations.length > 0 && <RunningNow operations={operations} linked={linked} />}
    </div>
  );
}

/** A count as a link, its number bold, with the test hook every overview number carries. */
function Num({ value }: { value: Linked }) {
  return <Link to={value.to} className="font-semibold text-foreground" data-testid="fleet-plugin-overview-number" data-count={value.count}>{fmt(value.count)}</Link>;
}

const chip = (key: string, word: string, tone: Tone, value: Linked): Count => ({ key, word, tone, count: value.count, to: value.to });

// ---- Needs attention ----

function NeedsAttention({ items, linked }: { items: OverviewItem[]; linked: Linker }) {
  const reasons = useMemo(() => {
    const byReason = new Map<string, { label: string; health: string; next: Map<string, number>; sites: Map<string, { label: string; count: number }> }>();
    for (const item of items) {
      const reason = item.values.reason;
      if (!reason || !needsAttention(item.verdict)) continue;
      const entry = byReason.get(reason.key) ?? { label: reason.label, health: item.verdict.health, next: new Map(), sites: new Map() };
      if (item.verdict.next) entry.next.set(item.verdict.next, (entry.next.get(item.verdict.next) ?? 0) + 1);
      const facility = item.values.facility;
      const key = facility?.key ?? '-';
      const site = entry.sites.get(key) ?? { label: item.placement?.facility?.label ?? W.noPlacement, count: 0 };
      site.count++;
      entry.sites.set(key, site);
      byReason.set(reason.key, entry);
    }
    return [...byReason.entries()]
      .map(([key, entry]) => ({ key, ...entry, total: linked({ reason: [key] }) }))
      // Needs action before Unknown, then the most servers first.
      .sort((a, b) => Number(a.health !== 'needs-action') - Number(b.health !== 'needs-action') || b.total.count - a.total.count);
  }, [items, linked]);
  const total = linked({ reason: reasons.map((reason) => reason.key) });
  const noSummary = linked({ reason: [...NO_SUMMARY] });
  const note = noSummary.count > 0 && <Text as="p" size="xs" textColor="muted" className="px-3 py-2" data-testid="fleet-plugin-overview-no-summary"><Link to={noSummary.to} className="fleet-link">{W.noSummaryNote(noSummary.count)}</Link></Text>;
  if (!reasons.length) {
    // One message: the lime pill only when every server is accounted for; with some unsummarised, one line says both.
    return (
      <Panel title={W.attention} aside={noSummary.count === 0 && <Pill tone="ok">{W.nothingNeeds}</Pill>} flush testId="fleet-plugin-overview-attention">
        {noSummary.count > 0
          ? <Text as="p" size="sm" textColor="muted" className="px-3 py-2" data-testid="fleet-plugin-overview-no-summary">{W.nothingNeedsButUnknown.lead} <Link to={noSummary.to} className="fleet-link">{W.noSummaryNote(noSummary.count)}</Link></Text>
          : <Text as="p" size="sm" textColor="muted" className="px-3 py-2">{W.nothingNeeds}</Text>}
      </Panel>
    );
  }
  return (
    <Panel title={W.attention} count={<Pill tone="attention">{SERVER_LIST_WORDS.servers(total.count)}</Pill>} aside={<Text size="xs" textColor="muted">{W.attentionHint}</Text>} flush testId="fleet-plugin-overview-attention">
      {(
        <div className="min-w-0 overflow-x-auto">
          <Table>
            <TableHeader><TableRow><TableHead>{W.reason}</TableHead><TableHead className="text-right">{W.servers}</TableHead><TableHead>{W.sites}</TableHead><TableHead>{W.nextStep}</TableHead></TableRow></TableHeader>
            <TableBody>
              {reasons.map((reason) => (
                <TableRow key={reason.key} data-reason={reason.key}>
                  <TableCell><Link to={reason.total.to} className="fleet-link">{reason.label}</Link></TableCell>
                  <TableCell className="text-right"><Num value={reason.total} /></TableCell>
                  <TableCell>
                    <CountChipGroup nowrap items={[...reason.sites.entries()].sort((a, b) => b[1].count - a[1].count).slice(0, 3).map(([key, site]) => ({ key, word: site.label, tone: 'unknown' as const, ...linked(key === '-' ? { reason: [reason.key], facility: ['-'] } : { reason: [reason.key], facility: [key] }) }))} />
                  </TableCell>
                  <TableCell><Text size="sm" textColor="muted">{[...reason.next.entries()].sort((a, b) => b[1] - a[1])[0]?.[0] ?? '—'}</Text></TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
          {note}
        </div>
      )}
    </Panel>
  );
}

// ---- Lifecycle ----

// The stage bar's fill: the stage pill's tone.
const BAR: Record<Tone, string> = { ok: 'fleet-lime', inUse: 'bg-foreground', info: 'bg-info-500', attention: 'bg-amber-100', fault: 'bg-destructive', unknown: 'bg-muted-foreground' };

function Lifecycle({ items, linked }: { items: OverviewItem[]; linked: Linker }) {
  const stages = [...STAGES.map((s) => ({ key: s.key as string, label: s.staff })), { key: NO_SALE_RECORD, label: SERVER_LIST_WORDS.noSaleRecord }]
    .map((stage) => ({ ...stage, value: linked({ stage: [stage.key] }) }))
    .filter((stage) => stage.value.count > 0);
  const total = stages.reduce((sum, stage) => sum + stage.value.count, 0);
  const health = (['ok', 'needs-action', 'unknown'] as const).map((key) => chip(key, HEALTH_WORDS[key].staff, HEALTH_TONE[key], linked({ health: [key] })));
  return (
    <Panel title={W.lifecycle} aside={<Text size="xs" textColor="muted">{W.lifecycleHint(SERVER_LIST_WORDS.servers(items.length))}</Text>} testId="fleet-plugin-overview-lifecycle">
      <div className="flex flex-col gap-3">
        {/* A proportional bar, then the counts it stands for: each opens the list at that stage. */}
        <div className="flex h-2 w-full overflow-hidden rounded-full bg-muted" aria-hidden="true">
          {stages.map((stage) => <span key={stage.key} className={BAR[stageKeyTone(stage.key)]} style={{ width: `${(stage.value.count / Math.max(total, 1)) * 100}%` }} />)}
        </div>
        <div className="flex flex-wrap gap-x-4 gap-y-1">
          {stages.map((stage) => <Text key={stage.key} size="sm" textColor="muted" data-stage={stage.key}>{stage.label} <Num value={stage.value} /></Text>)}
        </div>
        <div className="flex flex-wrap items-center gap-2 border-t pt-3">
          <Text size="sm" weight="semibold">{W.health}</Text>
          <CountChipGroup items={health} keepZero={['needs-action']} />
          <Text size="xs" textColor="muted" className="ml-auto">{W.unknownNote}</Text>
        </div>
      </div>
    </Panel>
  );
}

// ---- Capacity by site, model or offering ----

function capacityChips(linked: Linker, scope: Facets): Count[] {
  return CAPACITY_ORDER.filter((key) => key !== 'retired').map((key) => chip(key, CAPACITY_WORDS[key], CAPACITY_TONE[key], linked({ ...scope, capacity: [key] })));
}

function Capacity({ items, facilities, linked, view, rows, overviewHref }: { items: OverviewItem[]; facilities: Map<string, FacilitySummary>; linked: Linker; view: OverviewView; rows: OverviewRows; overviewHref: (next: { view?: OverviewView; rows?: OverviewRows }) => string }) {
  const toggle = (
    <span className="inline-flex flex-wrap items-center gap-2">
      {view === 'table' && (
        <Tabs value={rows} activationMode="manual">
          <TabsList aria-label={W.by}>
            {(['facility', 'model', 'offering'] as const).map((key) => <TabsLinkTrigger key={key} value={key} href={overviewHref({ rows: key })} linkComponent={Link} aria-controls={undefined}>{key === 'facility' ? W.bySite : key === 'model' ? W.byModel : W.byOffering}</TabsLinkTrigger>)}
          </TabsList>
        </Tabs>
      )}
      <Tabs value={view} activationMode="manual">
        <TabsList aria-label={W.view}>
          <TabsLinkTrigger value="cards" href={overviewHref({ view: 'cards' })} linkComponent={Link} aria-controls={undefined}>{W.cards}</TabsLinkTrigger>
          <TabsLinkTrigger value="table" href={overviewHref({ view: 'table' })} linkComponent={Link} aria-controls={undefined}>{W.table}</TabsLinkTrigger>
        </TabsList>
      </Tabs>
    </span>
  );
  return (
    <Panel title={W.capacity} aside={toggle} flush={view === 'table'} testId="fleet-plugin-overview-capacity">
      {view === 'cards' ? <FacilityCards items={items} facilities={facilities} linked={linked} /> : <CapacityTable items={items} facilities={facilities} linked={linked} rows={rows} />}
    </Panel>
  );
}

/** The groups the table lists, by the facet that opens each. */
function groupsOf(items: OverviewItem[], facet: OverviewRows): { key: string; label: string }[] {
  const seen = new Map<string, string>();
  for (const item of items) {
    const value = item.values[facet];
    seen.set(value?.key ?? '-', value?.label ?? W.noPlacement);
  }
  return [...seen.entries()].map(([key, label]) => ({ key, label })).sort((a, b) => Number(a.key === '-') - Number(b.key === '-') || a.label.localeCompare(b.label));
}

function CapacityTable({ items, facilities, linked, rows }: { items: OverviewItem[]; facilities: Map<string, FacilitySummary>; linked: Linker; rows: OverviewRows }) {
  const groups = groupsOf(items, rows);
  const line = (key: string, label: ReactNode, scope: Facets, power?: ReactNode) => {
    const counts = CAPACITY_ORDER.filter((c) => c !== 'retired').map((c) => linked({ ...scope, capacity: [c] }));
    const total = linked(scope);
    const sold = counts[0].count + counts[1].count + counts[2].count ? (counts[1].count + counts[2].count) / (counts[0].count + counts[1].count + counts[2].count) : 0;
    return (
      <TableRow key={key} data-group={key}>
        <TableCell>{label}</TableCell>
        {counts.map((count, index) => <TableCell key={index} className="text-right"><Num value={count} /></TableCell>)}
        <TableCell className="text-right"><Num value={total} /></TableCell>
        <TableCell className="text-right"><Text size="sm" textColor="muted">{Math.round(sold * 100)}%</Text></TableCell>
        {rows === 'facility' && <TableCell>{power}</TableCell>}
      </TableRow>
    );
  };
  return (
    <div className="min-w-0 overflow-x-auto">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{rows === 'facility' ? W.bySite : rows === 'model' ? W.byModel : W.byOffering}</TableHead>
            {CAPACITY_ORDER.filter((c) => c !== 'retired').map((c) => <TableHead key={c} className="text-right">{CAPACITY_WORDS[c]}</TableHead>)}
            <TableHead className="text-right">{W.total}</TableHead>
            <TableHead className="text-right">{W.sold}</TableHead>
            {rows === 'facility' && <TableHead>{W.rated}</TableHead>}
          </TableRow>
        </TableHeader>
        <TableBody>
          {groups.map((group) => line(group.key, group.label, { [rows]: [group.key] } as Facets, rows === 'facility' && <PowerWords facility={facilities.get(group.key)} />))}
          {line('all', <Text weight="semibold">{SERVER_LIST_WORDS.servers(items.length)}</Text>, {}, rows === 'facility' && <PowerWords facility={sumFacilities(facilities)} />)}
        </TableBody>
      </Table>
      <Text as="p" size="xs" textColor="muted" className="p-3">{W.capacityNote}</Text>
    </div>
  );
}

function sumFacilities(facilities: Map<string, FacilitySummary>): FacilitySummary {
  const all = [...facilities.values()];
  return { name: 'all', code: '', racks: all.flatMap((f) => f.racks), feeds: all.reduce((s, f) => s + f.feeds, 0), unrated: all.reduce((s, f) => s + f.unrated, 0), continuousVA: all.reduce((s, f) => s + f.continuousVA, 0) };
}

/** Rated power from the recorded feeds; a facility with unrated feeds says so rather than adding them as 0. */
function PowerWords({ facility }: { facility?: FacilitySummary }) {
  if (!facility || !facility.feeds) return <Text size="sm" textColor="muted">{W.card.noFeeds}</Text>;
  if (facility.unrated === facility.feeds) return <Pill tone="attention">{W.card.ratingMissing}</Pill>;
  return <Text size="sm">{W.card.rated(kva(facility.continuousVA))}{facility.unrated > 0 && <Text size="xs" textColor="muted"> · {facility.unrated} {W.card.ratingMissing.toLowerCase()}</Text>}</Text>;
}

// ---- Facility cards ----

/** A card's head: the site code and the facility's name, or its code when that is all it has. */
function cardTitle(facility: FacilitySummary): string {
  const coded = facility.code !== facility.title;
  const code = coded ? facility.code : facility.site?.label;
  const name = facility.title && facility.title !== code ? facility.title : undefined;
  return [code, name].filter(Boolean).join(' · ') || facility.name;
}

function FacilityCards({ items, facilities, linked }: { items: OverviewItem[]; facilities: Map<string, FacilitySummary>; linked: Linker }) {
  // A card for each facility that has servers, then one for servers nothing places.
  // Facilities without servers are one line, never a card that reads 0.
  const counted = new Map<string, number>();
  for (const item of items) {
    const key = item.values.facility?.key ?? '-';
    counted.set(key, (counted.get(key) ?? 0) + 1);
  }
  const cards = [...counted.keys()].filter((name) => name !== '-')
    .map((name) => facilities.get(name) ?? { name, code: name, racks: [], feeds: 0, unrated: 0, continuousVA: 0 })
    .sort((a, b) => a.code.localeCompare(b.code));
  const empty = [...facilities.values()].filter((facility) => !counted.has(facility.name)).map((facility) => facility.code).sort();
  return (
    <div className="flex flex-col gap-2">
      <div className="grid grid-cols-1 gap-3 md:grid-cols-2 lg:grid-cols-3" data-testid="fleet-plugin-facility-cards">
        {cards.map((facility) => <FacilityCard key={facility.name} facility={facility} items={items} linked={linked} />)}
        {counted.has('-') && <UnplacedCard linked={linked} />}
      </div>
      {empty.length > 0 && <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-facility-empty">{W.emptyFacilities(empty.join(', '))}</Text>}
      <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-not-tracked">{W.notTracked}</Text>
    </div>
  );
}

function CardRow({ label, value, children, to }: { label: string; value?: ReactNode; children?: ReactNode; to?: string }) {
  return (
    <div className="flex min-h-7 items-center gap-2 border-b py-0.5 text-sm last:border-b-0" data-row={label}>
      <span className="w-24 shrink-0 text-muted-foreground">{label}{value !== undefined && <>: {value}</>}</span>
      <span className="min-w-0 flex-1">{children}</span>
      {to && <Link to={to} aria-label={label} className="text-muted-foreground"><ChevronRight size={14} aria-hidden="true" /></Link>}
    </div>
  );
}

/**
 * The health of the servers counted: none, no pill; any needing action,
 * amber; every one OK, lime; otherwise Unknown, grey. Never OK by default.
 */
function healthPill(linked: Linker, scope: Facets): ReactNode {
  const all = linked(scope).count;
  if (!all) return undefined;
  const needs = linked({ ...scope, health: ['needs-action'] }).count;
  if (needs > 0) return <Pill tone="attention" testId="fleet-plugin-facility-health">{W.card.healthPill(needs)}</Pill>;
  if (linked({ ...scope, health: ['ok'] }).count === all) return <Pill tone="ok" testId="fleet-plugin-facility-health">{W.card.ok}</Pill>;
  return <Pill tone="unknown" testId="fleet-plugin-facility-health">{W.card.unknown}</Pill>;
}

/** Servers, their sale state and their health: the rows every card starts with. */
function ServerRows({ scope, linked }: { scope: Facets; linked: Linker }) {
  const all = linked(scope);
  return <>
    <CardRow label={W.card.servers} value={<Num value={all} />} to={all.to}><CountChipGroup items={capacityChips(linked, scope)} /></CardRow>
    <CardRow label={W.card.health} to={all.to}>
      <CountChipGroup items={(['ok', 'needs-action', 'unknown'] as const).map((key) => chip(key, HEALTH_WORDS[key].staff, HEALTH_TONE[key], linked({ ...scope, health: [key] })))} keepZero={['needs-action']} />
    </CardRow>
  </>;
}

function FacilityCard({ facility, items, linked }: { facility: FacilitySummary; items: OverviewItem[]; linked: Linker }) {
  const base = pluginBase(useLocation().pathname);
  const scope: Facets = { facility: [facility.name] };
  const all = linked(scope);
  const placed = items.filter((item) => item.values.facility?.key === facility.name);
  const racksWithServers = new Set(placed.flatMap((item) => (item.placement?.rack ? [item.placement.rack.name] : []))).size;
  const racks = Math.max(facility.racks.length, racksWithServers);
  const operations = [...new Set(placed.flatMap((item) => (item.values.operation ? [item.values.operation.key] : [])))] as OperationKey[];
  // Servers whose facility was inferred, by the first way most of them were found.
  const inferred = placed.filter((item) => item.placement?.via && item.placement.via !== 'reported');
  const by = inferred.length ? Object.entries(Object.groupBy(inferred, (item) => item.placement!.via!)).sort((a, b) => (b[1]?.length ?? 0) - (a[1]?.length ?? 0))[0][0] : undefined;
  return (
    <Card className="min-w-0 gap-0 rounded-md py-0 shadow-none" data-testid="fleet-plugin-facility-card" data-facility={facility.name}>
      <div className="flex flex-col gap-0.5 border-b px-3 py-2">
        <div className="flex items-center gap-2">
          {/* "YUL3 · Example YUL": a facility recorded with no code reads by its site's code, the site beside it otherwise; one line, the rest in the tooltip. */}
          <Text as="h3" weight="semibold" className="min-w-0 truncate" title={[facility.site?.label, facility.code, facility.title].filter(Boolean).join(' · ')}>{cardTitle(facility)}</Text>
          <span className="ml-auto shrink-0">{healthPill(linked, scope)}</span>
        </div>
        <div className="flex flex-wrap items-center gap-x-2 text-sm">
          <Text size="sm" textColor="muted">{W.card.power}:</Text>
          <PowerWords facility={facility} />
          {facility.feeds > 0 && <Text size="sm" textColor="muted">· {W.card.feeds(facility.feeds)}</Text>}
        </div>
      </div>
      <div className="flex flex-col px-3">
        <ServerRows scope={scope} linked={linked} />
        <CardRow label={W.card.racks} to={racks ? linked(scope, 'rack').to : undefined}>
          <Text size="sm">{racks ? W.card.racksPlaced(racks, racksWithServers) : <Text size="sm" textColor="muted">{W.card.noRacks}</Text>}</Text>
        </CardRow>
        {operations.length > 0 && (
          <CardRow label={W.card.running}>
            <CountChipGroup items={operations.map((key) => chip(key, OPERATION_WORDS[key], 'info', linked({ ...scope, operation: [key] })))} />
          </CardRow>
        )}
      </div>
      {by && <Text as="p" size="xs" textColor="muted" className="border-t px-3 py-1" data-testid="fleet-plugin-facility-inferred">{W.card.inferred(inferred.length, W.card.via[by] ?? by)}</Text>}
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t px-3 py-1.5 text-sm">
        <Link to={all.to} className="fleet-link">{W.card.allServers}</Link>
        <Link to={`${base}/inventory?kind=Rack`} className="fleet-link">{W.card.elevations}</Link>
        <Link to={`${base}/inventory?kind=PowerFeed`} className="fleet-link">{W.card.feedsLink}</Link>
      </div>
    </Card>
  );
}

/** The servers nothing places: no rack, facility, Location, pool or name points at a facility. */
function UnplacedCard({ linked }: { linked: Linker }) {
  const scope: Facets = { facility: ['-'] };
  const all = linked(scope);
  return (
    <Card className="min-w-0 gap-0 rounded-md border-dashed py-0 shadow-none" data-testid="fleet-plugin-facility-card" data-facility="-">
      <div className="flex flex-col gap-0.5 border-b px-3 py-2">
        <div className="flex items-center gap-2">
          <Text as="h3" weight="semibold">{W.card.unplaced}</Text>
          <span className="ml-auto">{healthPill(linked, scope)}</span>
        </div>
        <Text size="xs" textColor="muted">{W.card.unplacedHint}</Text>
      </div>
      <div className="flex flex-col px-3"><ServerRows scope={scope} linked={linked} /></div>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t px-3 py-1.5 text-sm">
        <Link to={all.to} className="fleet-link">{W.card.allServers}</Link>
      </div>
    </Card>
  );
}

// ---- Running now ----

function RunningNow({ operations, linked }: { operations: OperationKey[]; linked: Linker }) {
  return (
    <Panel title={W.runningNow} aside={<Text size="xs" textColor="muted">{W.runningHint}</Text>} testId="fleet-plugin-overview-running">
      <CountChipGroup items={operations.map((key) => chip(key, OPERATION_WORDS[key], 'info', linked({ operation: [key] })))} />
    </Panel>
  );
}
