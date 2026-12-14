// Servers › Overview (proposal §3a, slice P2; Kevin's 2026-12-14 review).
// The page is a dense grid of site cards: each says how many servers a site
// has at each stage, how many are for sale, their health, models, offerings,
// racks and running work. Above it, the fleet totals are one line. Every
// number is a link to All servers filtered to exactly those rows: each count
// is worked out by the same facet filter the link opens (applyServerQuery),
// so the two cannot disagree. Fields Fleet cannot supply yet are named once,
// in one quiet line, never shown as 0.

import { Card } from '@datum-cloud/datum-ui/card';
import { InputGroup, InputGroupAddon, InputGroupInput } from '@datum-cloud/datum-ui/input-group';
import { Separator } from '@datum-cloud/datum-ui/separator';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Text } from '@datum-cloud/datum-ui/typography';
import { ChevronRight, Search } from 'lucide-react';
import { Fragment, useMemo, type ReactNode } from 'react';
import { Link, useLocation } from 'react-router';
import { pluginBase } from './device-usage';
import { FieldSelect } from './field-select';
import { CAPACITY_ORDER, CAPACITY_WORDS, FACET_NONE_WORDS, FLEET_OVERVIEW_WORDS as W, HEALTH_WORDS, OPERATION_WORDS, SERVER_LIST_WORDS, STAGES, type CapacityKey, type OperationKey } from '../../../shared/wording';
import { applyServerQuery, NO_SALE_RECORD, NONE_KEY, type Faceted, type ServerQuery } from '../lib/server-facets';
import type { FacilitySummary, ServerPlacement } from '../lib/server-placement';
import { useSearchDraft } from '../lib/use-search-draft';
import { CountChipGroup, Panel, Pill, stageKeyTone, type Count, type Tone } from './fleet-ui';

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
export type OverviewSort = keyof typeof W.sortBy;
export type OverviewStatus = keyof typeof W.statusIs;
export const OVERVIEW_SORTS = Object.keys(W.sortBy) as OverviewSort[];
export const OVERVIEW_STATUSES = Object.keys(W.statusIs) as OverviewStatus[];

/** What the overview's controls choose; the page keeps it in the address. */
export interface OverviewChoice {
  view: OverviewView;
  rows: OverviewRows;
  sort: OverviewSort;
  status: OverviewStatus;
  /** Text that a card's code or name must contain. */
  site: string;
}

const CAPACITY_TONE: Record<CapacityKey, Tone> = { free: 'ok', reserved: 'info', 'in-use': 'inUse', 'not-ready': 'unknown', retired: 'unknown' };
const HEALTH_TONE = { ok: 'ok', 'needs-action': 'attention', unknown: 'unknown' } as const;
const HEALTH_KEYS = ['ok', 'needs-action', 'unknown'] as const;

const fmt = (value: number) => value.toLocaleString('en-US');
const kva = (va: number) => `${fmt(Math.round(va / 1000))} kVA`;

/** The count a facet filter returns, and its link: one function, so they agree. */
function useLinker(items: OverviewItem[], listHref: (facets: Facets, group?: ServerQuery['group']) => string): Linker {
  return useMemo(() => {
    // Each card asks for the same counts several times (status, sort, rows), and again on every keystroke of the
    // site search: count each filter once per item list.
    const counts = new Map<string, number>();
    return (facets: Facets, group?: ServerQuery['group']): Linked => {
      const key = JSON.stringify(facets);
      let count = counts.get(key);
      if (count === undefined) counts.set(key, (count = applyServerQuery(items, { view: 'all', facets, group: 'none' }).length));
      return { count, to: listHref(facets, group) };
    };
  }, [items, listHref]);
}

const operationsOf = (items: OverviewItem[]) => [...new Set(items.flatMap((item) => (item.values.operation ? [item.values.operation.key] : [])))] as OperationKey[];

/**
 * The fleet totals as one line at the top of the page, above the tabs, as
 * the reference's totals line beside its breadcrumb.
 */
export function FleetTotals({ items, listHref, updated }: { items: OverviewItem[]; listHref: (facets: Facets, group?: ServerQuery['group']) => string; updated?: string }) {
  const linked = useLinker(items, listHref);
  const operations = useMemo(() => operationsOf(items), [items]);
  const totals = [
    { key: 'servers', label: W.servers, ...linked({}) },
    { key: 'in-use', label: W.inUse, ...linked({ capacity: ['in-use'] }) },
    { key: 'free', label: W.free, ...linked({ capacity: ['free'] }) },
    { key: 'needs-action', label: W.needsAction, ...linked({ health: ['needs-action'] }) },
    { key: 'unknown', label: W.unknown, ...linked({ health: ['unknown'] }) },
    // With nothing running there is no filter that opens exactly those servers, so the 0 does not link.
    { key: 'running', label: W.running, ...(operations.length ? linked({ operation: operations }) : { count: 0, to: undefined }) },
    { key: 'retired', label: W.retired, ...linked({ stage: ['retired'] }) },
  ];
  return (
    // Bold numbers between hairlines; at the page's top edge, so it sits just under the host's breadcrumb.
    <div role="group" aria-label={W.totals} className="-mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 lg:justify-end" data-testid="fleet-plugin-overview-totals">
      {updated && <Text size="xs" textColor="muted" className="lg:mr-auto">{updated}</Text>}
      {totals.map((t, index) => (
        <Fragment key={t.key}>
          {index > 0 && <Separator orientation="vertical" className="h-4" />}
          <Text size="sm" textColor="muted" data-key={t.key}>
            {t.label}: {t.to
              ? <Link to={t.to} className="font-semibold text-foreground" data-testid="fleet-plugin-overview-number" data-count={t.count}>{fmt(t.count)}</Link>
              : <span className="font-semibold text-foreground" data-count={t.count}>{fmt(t.count)}</span>}
          </Text>
        </Fragment>
      ))}
    </div>
  );
}

export function FleetOverview({
  items,
  facilities,
  listHref,
  choice,
  onChoose,
  fromRecords,
}: {
  items: OverviewItem[];
  facilities: Map<string, FacilitySummary>;
  /** All servers with these facets. */
  listHref: (facets: Facets, group?: ServerQuery['group']) => string;
  choice: OverviewChoice;
  /** Writes a control's choice to the address. */
  onChoose: (change: Partial<OverviewChoice>) => void;
  /** Some stages come from records because the summaries are not current. */
  fromRecords: boolean;
}) {
  const linked = useLinker(items, listHref);
  const operations = useMemo(() => operationsOf(items), [items]);
  return (
    <div className="flex flex-col gap-3" data-testid="fleet-plugin-overview">
      <Capacity items={items} facilities={facilities} linked={linked} choice={choice} onChoose={onChoose} />
      {operations.length > 0 && <RunningNow operations={operations} linked={linked} />}
      {fromRecords && <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-overview-from-records">{W.fromRecords}</Text>}
    </div>
  );
}

/** A count as a link, its number bold, with the test hook every overview number carries. */
function Num({ value }: { value: Linked }) {
  return <Link to={value.to} className="font-semibold text-foreground" data-testid="fleet-plugin-overview-number" data-count={value.count}>{fmt(value.count)}</Link>;
}

const chip = (key: string, word: string, tone: Tone, value: Linked): Count => ({ key, word, tone, count: value.count, to: value.to });

// ---- Capacity by site, model or offering ----

/** A labelled select in the control row: "View  Cards". */
function Choice<K extends string>({ label, value, options, onChange }: { label: string; value: K; options: { value: K; label: string }[]; onChange: (value: K) => void }) {
  return (
    <label className="inline-flex items-center gap-1.5">
      <Text size="sm" textColor="muted">{label}</Text>
      <FieldSelect aria-label={label} value={value} onValueChange={(next) => onChange(next as K)} options={options} />
    </label>
  );
}

function SiteSearch({ site, onSearch }: { site: string; onSearch: (value: string) => void }) {
  const { draft, change, flush } = useSearchDraft(site, onSearch);
  return (
    // datum-ui's InputGroup puts the search icon inside the box.
    <InputGroup className="w-full sm:ml-auto sm:w-64">
      <InputGroupAddon align="inline-start"><Search size={16} aria-hidden="true" /></InputGroupAddon>
      <InputGroupInput type="search" aria-label={W.searchSites} placeholder={`${W.searchSites}…`} value={draft} onChange={(event) => change(event.target.value)} onKeyDown={(event) => { if (event.key === 'Enter') flush(); }} data-testid="fleet-plugin-overview-search" />
    </InputGroup>
  );
}

function Capacity({ items, facilities, linked, choice, onChoose }: { items: OverviewItem[]; facilities: Map<string, FacilitySummary>; linked: Linker; choice: OverviewChoice; onChoose: (change: Partial<OverviewChoice>) => void }) {
  const cards = choice.view === 'cards';
  return (
    <section className="flex flex-col gap-3" aria-labelledby="fleet-plugin-overview-capacity-heading" data-testid="fleet-plugin-overview-capacity">
      {/* Between the page's h1 and the cards' h3s; the cards need no visible title over them. */}
      <h2 id="fleet-plugin-overview-capacity-heading" className="sr-only">{W.capacity}</h2>
      {/* View, Sort, Status and a search, as the reference's control row. Sort, Status and search choose cards; the table picks its rows. */}
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2" data-testid="fleet-plugin-overview-controls">
        <Choice label={W.view} value={choice.view} options={[{ value: 'cards', label: W.cards }, { value: 'table', label: W.table }]} onChange={(view) => onChoose({ view })} />
        {cards ? <>
          <Choice label={W.sort} value={choice.sort} options={OVERVIEW_SORTS.map((key) => ({ value: key, label: W.sortBy[key] }))} onChange={(sort) => onChoose({ sort })} />
          <Choice label={W.status} value={choice.status} options={OVERVIEW_STATUSES.map((key) => ({ value: key, label: W.statusIs[key] }))} onChange={(status) => onChoose({ status })} />
          <SiteSearch site={choice.site} onSearch={(site) => onChoose({ site })} />
        </> : (
          <Choice label={W.by} value={choice.rows} options={[{ value: 'facility', label: W.bySite }, { value: 'model', label: W.byModel }, { value: 'offering', label: W.byOffering }]} onChange={(rows) => onChoose({ rows })} />
        )}
      </div>
      {cards
        ? <FacilityCards items={items} facilities={facilities} linked={linked} choice={choice} />
        : <Card className="min-w-0 gap-0 overflow-hidden rounded-md py-0 shadow-none"><CapacityTable items={items} facilities={facilities} linked={linked} rows={choice.rows} /></Card>}
    </section>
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

/**
 * The health of the servers counted: none, no status; any needing action,
 * Needs action; every one OK, OK; otherwise Unknown. Never OK by default.
 */
function siteStatus(linked: Linker, scope: Facets): Exclude<OverviewStatus, 'all'> | undefined {
  const all = linked(scope).count;
  if (!all) return undefined;
  if (linked({ ...scope, health: ['needs-action'] }).count > 0) return 'needs-action';
  return linked({ ...scope, health: ['ok'] }).count === all ? 'ok' : 'unknown';
}

function StatusPill({ linked, scope }: { linked: Linker; scope: Facets }) {
  const status = siteStatus(linked, scope);
  if (status === 'needs-action') return <Pill tone="attention" testId="fleet-plugin-facility-health">{W.card.healthPill(linked({ ...scope, health: ['needs-action'] }).count)}</Pill>;
  if (status === 'ok') return <Pill tone="ok" testId="fleet-plugin-facility-health">{W.card.ok}</Pill>;
  if (status === 'unknown') return <Pill tone="unknown" testId="fleet-plugin-facility-health">{W.card.unknown}</Pill>;
  return null;
}

/** A card in the grid: its facility, or the unplaced servers (key NONE_KEY). */
interface SiteCard {
  key: string;
  facility?: FacilitySummary;
  /** What the search matches: code, name and site. */
  text: string;
}

function FacilityCards({ items, facilities, linked, choice }: { items: OverviewItem[]; facilities: Map<string, FacilitySummary>; linked: Linker; choice: OverviewChoice }) {
  // A card for each facility that has servers, then one for servers nothing places.
  // Facilities without servers are one line, never a card that reads 0.
  const counted = new Map<string, number>();
  for (const item of items) {
    const key = item.values.facility?.key ?? NONE_KEY;
    counted.set(key, (counted.get(key) ?? 0) + 1);
  }
  const all: SiteCard[] = [...counted.keys()].filter((name) => name !== NONE_KEY)
    .map((name) => facilities.get(name) ?? { name, code: name, racks: [], feeds: 0, unrated: 0, continuousVA: 0 })
    .map((facility) => ({ key: facility.name, facility, text: [facility.code, facility.title, facility.site?.label, facility.name].filter(Boolean).join(' ') }));
  if (counted.has(NONE_KEY)) all.push({ key: NONE_KEY, text: W.card.unplaced });
  const scopeOf = (card: SiteCard): Facets => ({ facility: [card.key] });
  const needle = choice.site.trim().toLowerCase();
  const by: Record<OverviewSort, (card: SiteCard) => number> = {
    code: () => 0,
    servers: (card) => -linked(scopeOf(card)).count,
    'needs-action': (card) => -linked({ ...scopeOf(card), health: ['needs-action'] }).count,
    free: (card) => -linked({ ...scopeOf(card), capacity: ['free'] }).count,
  };
  const shown = all
    .filter((card) => !needle || card.text.toLowerCase().includes(needle))
    .filter((card) => choice.status === 'all' || siteStatus(linked, scopeOf(card)) === choice.status)
    // Unplaced last whatever the sort; ties by site code.
    .sort((a, b) => Number(a.key === NONE_KEY) - Number(b.key === NONE_KEY) || by[choice.sort](a) - by[choice.sort](b) || (a.facility?.code ?? '').localeCompare(b.facility?.code ?? ''));
  const empty = [...facilities.values()].filter((facility) => !counted.has(facility.name)).map((facility) => facility.code).sort();
  return (
    <div className="flex flex-col gap-2">
      {shown.length
        ? (
          <div className="grid grid-cols-1 gap-3 md:grid-cols-2 lg:grid-cols-3" data-testid="fleet-plugin-facility-cards">
            {shown.map((card) => (card.facility ? <FacilityCard key={card.key} facility={card.facility} items={items} linked={linked} /> : <UnplacedCard key={card.key} items={items} linked={linked} />))}
          </div>
        )
        : <Text as="p" size="sm" textColor="muted" data-testid="fleet-plugin-facility-none">{W.noSiteMatches}</Text>}
      {empty.length > 0 && <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-facility-empty">{W.emptyFacilities(empty.join(', '))}</Text>}
      <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-not-tracked">{W.notTracked}</Text>
    </div>
  );
}

/** One fact on a card: "Label: N", its chips, and a chevron to the list. */
function CardRow({ label, value, children, to, site }: { label: string; value?: ReactNode; children?: ReactNode; to?: string; site: string }) {
  return (
    <div className="flex min-h-6 items-center gap-2 border-b py-0.5 text-sm last:border-b-0" data-row={label}>
      <span className="w-28 shrink-0 truncate text-muted-foreground">{label}{value !== undefined && <>: {value}</>}</span>
      <span className="min-w-0 flex-1">{children}</span>
      {to ? <Link to={to} aria-label={`${label}, ${site}`} className="shrink-0 text-muted-foreground"><ChevronRight size={14} aria-hidden="true" /></Link> : <span className="w-3.5 shrink-0" />}
    </div>
  );
}

/** A card shows this many models or offerings before "+N more". */
const TOP = 3;

/** Chips for each value of a facet among these servers, the most servers first. */
function facetChips(items: OverviewItem[], facet: 'model' | 'offering', scope: Facets, linked: Linker): { chips: Count[]; more: number; distinct: number } {
  const seen = new Map<string, string>();
  for (const item of items) {
    const value = item.values[facet];
    seen.set(value?.key ?? NONE_KEY, value?.label ?? FACET_NONE_WORDS[facet] ?? '—');
  }
  const chips = [...seen.entries()].map(([key, word]) => chip(key, word, 'unknown', linked({ ...scope, [facet]: [key] })))
    .sort((a, b) => Number(a.key === NONE_KEY) - Number(b.key === NONE_KEY) || b.count - a.count || a.word.localeCompare(b.word));
  // How many real values: servers with none are a chip, not a model.
  return { chips: chips.slice(0, TOP), more: Math.max(chips.length - TOP, 0), distinct: chips.filter((c) => c.key !== NONE_KEY).length };
}

/** The rows every card has: servers by stage, sale state, health, models, offerings and running work. */
function ServerRows({ items, scope, linked, site }: { items: OverviewItem[]; scope: Facets; linked: Linker; site: string }) {
  const all = linked(scope);
  const stages = [...STAGES.map((s) => ({ key: s.key as string, label: s.staff })), { key: NO_SALE_RECORD, label: SERVER_LIST_WORDS.noSaleRecord }]
    .map((stage) => chip(stage.key, stage.label, stageKeyTone(stage.key), linked({ ...scope, stage: [stage.key] })));
  // A server with no sale record or no stage has no sale state: it counts under the facet's own "No sale stage", so the row never reads empty.
  const sale = [...CAPACITY_ORDER.filter((key) => key !== 'retired').map((key) => chip(key, CAPACITY_WORDS[key], CAPACITY_TONE[key], linked({ ...scope, capacity: [key] }))),
    chip(NONE_KEY, FACET_NONE_WORDS.capacity ?? '—', 'unknown', linked({ ...scope, capacity: [NONE_KEY] }))];
  const models = facetChips(items, 'model', scope, linked);
  const offerings = facetChips(items, 'offering', scope, linked);
  const operations = operationsOf(items);
  const moreWord = (more: number) => more > 0 && <Text size="xs" textColor="muted" className="ml-1">{W.card.more(more)}</Text>;
  return <>
    <CardRow site={site} label={W.card.servers} value={<Num value={all} />} to={all.to}><CountChipGroup items={stages} /></CardRow>
    <CardRow site={site} label={W.card.sale} to={linked(scope, 'stage').to}><CountChipGroup items={sale} /></CardRow>
    <CardRow site={site} label={W.card.health} to={all.to}><CountChipGroup items={HEALTH_KEYS.map((key) => chip(key, HEALTH_WORDS[key].staff, HEALTH_TONE[key], linked({ ...scope, health: [key] })))} keepZero={['needs-action']} /></CardRow>
    <CardRow site={site} label={W.card.models} value={fmt(models.distinct)} to={all.to}><CountChipGroup items={models.chips} />{moreWord(models.more)}</CardRow>
    {/* Offerings only where a server has one: a row of "No offering" alone says nothing the Sale row does not. */}
    {offerings.chips.some((c) => c.key !== NONE_KEY) && (
      <CardRow site={site} label={W.card.offerings} to={linked(scope, 'offering').to}><CountChipGroup items={offerings.chips} />{moreWord(offerings.more)}</CardRow>
    )}
    {operations.length > 0 && (
      <CardRow site={site} label={W.card.running} to={linked({ ...scope, operation: operations }).to}>
        <CountChipGroup items={operations.map((key) => chip(key, OPERATION_WORDS[key], 'info', linked({ ...scope, operation: [key] })))} />
      </CardRow>
    )}
  </>;
}

/** How the card's servers were placed at it: reported, or inferred, by what. No filter selects these, so the chips do not link. */
function PlacedByRow({ items, site }: { items: OverviewItem[]; site: string }) {
  const by = new Map<string, number>();
  for (const item of items) if (item.placement?.via) by.set(item.placement.via, (by.get(item.placement.via) ?? 0) + 1);
  // Shown only when some were inferred: all reported is the normal case.
  if (![...by.keys()].some((via) => via !== 'reported')) return null;
  const chips: Count[] = [...by.entries()].sort((a, b) => b[1] - a[1]).map(([via, count]) => ({ key: via, word: W.card.via[via] ?? via, tone: via === 'reported' ? 'ok' : 'unknown', count }));
  return <CardRow site={site} label={W.card.placedBy}><CountChipGroup items={chips} /></CardRow>;
}

function CardHead({ title, tooltip, scope, linked, children }: { title: string; tooltip?: string; scope: Facets; linked: Linker; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-0.5 border-b px-3 py-1.5">
      <div className="flex items-center gap-2">
        <Text as="h3" weight="semibold" className="min-w-0 truncate" title={tooltip}>{title}</Text>
        <span className="ml-auto inline-flex shrink-0 items-center gap-1.5">
          <Text size="xs" textColor="muted">{W.card.status}:</Text>
          <StatusPill linked={linked} scope={scope} />
        </span>
      </div>
      {children}
    </div>
  );
}

function FacilityCard({ facility, items, linked }: { facility: FacilitySummary; items: OverviewItem[]; linked: Linker }) {
  const base = pluginBase(useLocation().pathname);
  const scope: Facets = { facility: [facility.name] };
  const all = linked(scope);
  const placed = items.filter((item) => item.values.facility?.key === facility.name);
  const racksWithServers = new Set(placed.flatMap((item) => (item.placement?.rack ? [item.placement.rack.name] : []))).size;
  const racks = Math.max(facility.racks.length, racksWithServers);
  const rackChips: Count[] = [
    // Rack counts, not server counts: no chip links, so every linked number on the page still counts servers. The chevron opens the servers by rack.
    { key: 'with-servers', word: W.card.withServers, tone: 'inUse', count: racksWithServers },
    { key: 'no-servers', word: W.card.noServers, tone: 'unknown', count: racks - racksWithServers },
  ];
  return (
    <Card className="min-w-0 gap-0 rounded-md py-0 shadow-none" data-testid="fleet-plugin-facility-card" data-facility={facility.name}>
      {/* "YUL3 · Example YUL": a facility recorded with no code reads by its site's code; one line, the rest in the tooltip. */}
      <CardHead title={cardTitle(facility)} tooltip={[facility.site?.label, facility.code, facility.title].filter(Boolean).join(' · ')} scope={scope} linked={linked}>
        <div className="flex flex-wrap items-center gap-x-2 text-sm">
          <Text size="sm" textColor="muted">{W.card.power}:</Text>
          <PowerWords facility={facility} />
          {facility.feeds > 0 && <Text size="sm" textColor="muted">· {W.card.feeds(facility.feeds)}</Text>}
        </div>
      </CardHead>
      <div className="flex flex-col px-3">
        <ServerRows items={placed} scope={scope} linked={linked} site={facility.code} />
        <CardRow site={facility.code} label={W.card.racks} value={fmt(racks)} to={racks ? linked(scope, 'rack').to : undefined}>
          {racks ? <CountChipGroup items={rackChips} /> : <Text size="sm" textColor="muted">{W.card.noRacks}</Text>}
        </CardRow>
        <PlacedByRow items={placed} site={facility.code} />
      </div>
      <div className="mt-auto flex flex-wrap items-center gap-x-4 gap-y-1 border-t px-3 py-1 text-sm">
        <Link to={all.to} className="fleet-link">{W.card.allServers}</Link>
        <Link to={`${base}/inventory?kind=Rack`} className="fleet-link">{W.card.elevations}</Link>
        <Link to={`${base}/inventory?kind=PowerFeed`} className="fleet-link">{W.card.feedsLink}</Link>
      </div>
    </Card>
  );
}

/** The servers nothing places: no rack, facility, Location, pool or name points at a facility. */
function UnplacedCard({ items, linked }: { items: OverviewItem[]; linked: Linker }) {
  const scope: Facets = { facility: [NONE_KEY] };
  const all = linked(scope);
  return (
    <Card className="min-w-0 gap-0 rounded-md border-dashed py-0 shadow-none" data-testid="fleet-plugin-facility-card" data-facility={NONE_KEY}>
      <CardHead title={W.card.unplaced} scope={scope} linked={linked}>
        <Text size="xs" textColor="muted">{W.card.unplacedHint}</Text>
      </CardHead>
      <div className="flex flex-col px-3"><ServerRows items={items.filter((item) => !item.values.facility)} scope={scope} linked={linked} site={W.card.unplaced} /></div>
      <div className="mt-auto flex flex-wrap items-center gap-x-4 gap-y-1 border-t px-3 py-1 text-sm">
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
