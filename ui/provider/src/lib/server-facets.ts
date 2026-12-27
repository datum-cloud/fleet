// The Servers list at fleet scale (asset-clarity §3 "Servers list at fleet
// scale", slice P1): each server's stage and health, the facet values it
// carries, the built-in views, grouping, and the address that holds them all.
// Pure functions only, so the counts the filter row shows and the rows the table
// lists come from one place and are tested together.

import {
  FACET_NONE_WORDS,
  HEALTH_REASON_WORDS,
  HEALTH_WORDS,
  HELD_BY_ORDER,
  HELD_BY_WORDS,
  SERVER_GROUP_WORDS,
  CAPACITY_ORDER,
  CAPACITY_WORDS,
  OPERATION_WORDS,
  type CapacityKey,
  SERVER_LIST_WORDS,
  STAGES,
  type HealthKey,
  type HeldByKey,
  type OperationKey,
  type ServerFacetKey,
  type ServerGroupKey,
  type ServerViewKey,
  type StageKey,
} from '../../../shared/wording';
import type { PlannedStateKey } from './capacity-state';
import type { ServerPlacement } from './server-placement';
import { STOPPED_RELEASE_REASONS, type ServerHealth, type ServerHolderType, type ServerStage, type ServerStateView } from './server-status';

// ---- Stage and health ----

/** A server's stage, health and the rest the list shows about it. */
export interface ServerVerdict {
  /** Absent when Fleet has written no summary for the server. */
  stage?: StageKey;
  health: HealthKey;
  /** The reason code behind the health (HEALTH_REASON_WORDS). */
  reason?: string;
  /** What staff do next, when there is something to do. */
  next?: string;
  heldBy: HeldByKey;
  /** A running operation, when one holds the server. */
  operation?: OperationKey;
  /** The stage and holder come from the records, because no current summary exists. */
  fromRecords?: boolean;
  /** The delivery state of a planned slot or planned capacity: no server is attached, so it has no summary, stage or health of its own. */
  planned?: PlannedStateKey;
}

/** What serverVerdict reads from a Servers row: Fleet's summary as the page shows it (serverState). */
export interface VerdictInput {
  state: Pick<ServerStateView, 'stage' | 'health' | 'next' | 'heldBy' | 'allocationPhase' | 'operationKind' | 'reasonCode' | 'reclaiming'> & { current?: boolean };
  /** What the records imply (recordView in server-page.ts), used while the summary is not current. */
  records?: { stage: ServerStage; holder?: ServerHolderType };
}

const STAGE_KEY: Record<ServerStage, StageKey> = {
  Planned: 'planned', Received: 'received', Racked: 'racked', Reachable: 'reachable', Qualified: 'qualified',
  Offered: 'offered', InUse: 'in-use', Releasing: 'releasing', Retired: 'retired',
};
const HEALTH_KEY: Record<ServerHealth, HealthKey> = { OK: 'ok', NeedsAction: 'needs-action', Unknown: 'unknown' };
const HOLDER_KEY: Record<ServerHolderType, HeldByKey> = { None: 'none', Customer: 'customer', Release: 'release', Service: 'service', Retired: 'retired' };

function operationOf(state: VerdictInput['state']): OperationKey | undefined {
  // A release that has stopped does nothing on the server; only an operation custody records runs there.
  if (state.heldBy === 'Release' && STOPPED_RELEASE_REASONS.has(state.reasonCode ?? '')) {
    if (state.operationKind === 'DeviceWipe') return 'wiping';
    return state.operationKind === 'DevicePowerOperation' ? 'power' : state.operationKind ? 'running' : undefined;
  }
  if (state.reclaiming || state.reasonCode === 'Reclaiming') return 'reclaiming';
  if (state.allocationPhase === 'Pending') return 'allocating';
  if (state.heldBy === 'Release') return 'wiping';
  if (state.operationKind === 'DevicePowerOperation') return 'power';
  if (state.heldBy === 'Service') return 'service';
  return state.operationKind ? 'running' : undefined;
}

/**
 * A server's stage, health, holder, operation and next step: the one place
 * the Servers list reads a server's verdict, from Fleet's ServerStatus as
 * the page already shows it (serverState in lib/server-status.ts). Nothing
 * here derives a verdict; it only names the summary's values by the shared
 * wording keys.
 */
export function serverVerdict({ state, records }: VerdictInput): ServerVerdict {
  const operation = operationOf(state);
  // Without a current summary the stage and holder come from the records, as on the Server page; health stays the summary's (Unknown).
  if (state.current === false && records) {
    return {
      stage: STAGE_KEY[records.stage],
      health: HEALTH_KEY[state.health] ?? 'unknown',
      ...(state.reasonCode && { reason: state.reasonCode }),
      heldBy: HOLDER_KEY[records.holder ?? 'None'],
      fromRecords: true,
    };
  }
  return {
    ...(state.stage && { stage: STAGE_KEY[state.stage] }),
    health: HEALTH_KEY[state.health] ?? 'unknown',
    ...(state.reasonCode && { reason: state.reasonCode }),
    ...(state.next && { next: state.next }),
    heldBy: HOLDER_KEY[state.heldBy ?? 'None'] ?? 'none',
    ...(operation && { operation }),
  };
}

/** A planned server nobody has to act on yet: with no server to be well or unwell, it has no health to count. */
const notDelivered = (verdict: Pick<ServerVerdict, 'planned'>) => verdict.planned === 'planned' || verdict.planned === 'awaiting-delivery';

// ---- Facet values ----

export interface FacetValue {
  key: string;
  label: string;
}

/** What one server carries for each facet. An absent value is listed under the facet's "none" word. */
export type FacetValues = Record<ServerFacetKey, FacetValue | undefined>;

export const STAGE_LABEL = Object.fromEntries(STAGES.map((s) => [s.key, s.staff])) as Record<StageKey, string>;
const STAGE_INDEX = Object.fromEntries(STAGES.map((s, i) => [s.key, i])) as Record<StageKey, number>;
export const HEALTH_ORDER: HealthKey[] = ['needs-action', 'unknown', 'ok'];

export const reasonLabel = (code: string) => HEALTH_REASON_WORDS[code] ?? code;

/** Everything else the facets need about a server. */
export interface FacetContext {
  placement: ServerPlacement;
  offering?: FacetValue;
  /** The customer project's label, "Organization / Project". */
  customerProject?: string;
  /** False for a server Device with no sale record: its Stage facet value is NO_SALE_RECORD, as the Devices list names it. */
  saleRecord?: false;
  /** Reserved for a project: an offered server then counts as Reserved, not Free. */
  reserved?: boolean;
  /** What the server's hardware groups and filters under (hardwareSummary). */
  hardware?: FacetValue;
}

/** What a server adds to capacity (CAPACITY_WORDS). */
export function capacityOf(verdict: Pick<ServerVerdict, 'stage'>, reserved = false): CapacityKey | undefined {
  switch (verdict.stage) {
    case 'offered': return reserved ? 'reserved' : 'free';
    case 'in-use': return 'in-use';
    case 'retired': return 'retired';
    case undefined: return undefined;
    default: return 'not-ready';
  }
}

/** The Stage facet's value for a server with no sale record. */
export const NO_SALE_RECORD = 'not-capacity';

/** The organization half of a project label. */
export const organizationOf = (projectLabel: string) => projectLabel.split(' / ')[0];

export function facetValues(verdict: ServerVerdict, context: FacetContext): FacetValues {
  const { placement } = context;
  const organization = context.customerProject && organizationOf(context.customerProject);
  return {
    stage: context.saleRecord === false ? { key: NO_SALE_RECORD, label: SERVER_LIST_WORDS.noSaleRecord }
      // A planned capacity reads Planned, as its row does. That is not a stage it can be sold from: capacityOf reads no stage for it.
      : verdict.planned ? { key: 'planned', label: STAGE_LABEL.planned }
        : verdict.stage ? { key: verdict.stage, label: STAGE_LABEL[verdict.stage] } : undefined,
    health: notDelivered(verdict) ? undefined : { key: verdict.health, label: HEALTH_WORDS[verdict.health].staff },
    reason: verdict.reason && verdict.health !== 'ok' ? { key: verdict.reason, label: reasonLabel(verdict.reason) } : undefined,
    facility: placement.facility ? { key: placement.facility.name, label: placement.site ? `${placement.site.label} › ${placement.facility.label}` : placement.facility.label } : undefined,
    // A rack reads with its site or facility code, as two facilities may each have an "A01".
    rack: placement.rack ? { key: placement.rack.name, label: [placement.facility && placement.facility.label === placement.facility.title && placement.site ? placement.site.label : placement.facility?.label, placement.rack.label].filter(Boolean).join(' › ') } : undefined,
    hardware: context.hardware,
    model: placement.model ? { key: placement.model.name, label: placement.model.label } : undefined,
    offering: context.offering,
    held: { key: verdict.heldBy, label: HELD_BY_WORDS[verdict.heldBy].staff },
    customer: organization ? { key: organization, label: organization } : undefined,
    capacity: (() => { const key = context.saleRecord === false ? undefined : capacityOf(verdict, context.reserved); return key ? { key, label: CAPACITY_WORDS[key] } : undefined; })(),
    operation: verdict.operation ? { key: verdict.operation, label: OPERATION_WORDS[verdict.operation] } : undefined,
  };
}

// ---- The address: view, facets, grouping ----

export const FACET_KEYS: ServerFacetKey[] = ['stage', 'health', 'reason', 'capacity', 'facility', 'rack', 'hardware', 'model', 'offering', 'held', 'customer', 'operation'];
export const VIEW_KEYS: ServerViewKey[] = ['all', 'needs-attention', 'for-sale', 'in-use', 'retiring'];
export const GROUP_KEYS: ServerGroupKey[] = ['none', 'facility', 'rack', 'hardware', 'stage', 'offering', 'customer'];

/** The value a facet filter uses for servers with no value. */
export const NONE_KEY = '-';

export interface ServerQuery {
  view: ServerViewKey;
  facets: Partial<Record<ServerFacetKey, string[]>>;
  group: ServerGroupKey;
}

/** The view, facets and grouping the address names. Unknown values read as the default. */
export function readServerQuery(params: URLSearchParams): ServerQuery {
  const view = params.get('view') as ServerViewKey | null;
  const group = params.get('group') as ServerGroupKey | null;
  const facets: ServerQuery['facets'] = {};
  for (const key of FACET_KEYS) {
    const values = params.getAll(key).filter(Boolean);
    if (values.length) facets[key] = [...new Set(values)];
  }
  return { view: view && VIEW_KEYS.includes(view) ? view : 'all', facets, group: group && GROUP_KEYS.includes(group) ? group : 'none' };
}

/** The address with the query written into it; other parameters are kept. Defaults are left out, so a plain list has a plain address. */
export function writeServerQuery(params: URLSearchParams, query: ServerQuery): URLSearchParams {
  const result = new URLSearchParams(params);
  for (const key of [...FACET_KEYS, 'view', 'group']) result.delete(key);
  if (query.view !== 'all') result.set('view', query.view);
  for (const key of FACET_KEYS) for (const value of query.facets[key] ?? []) result.append(key, value);
  if (query.group !== 'none') result.set('group', query.group);
  return result;
}

/** The reasons that mean Fleet wrote no current summary: health reads Unknown, which is not a fault. */
export const NO_SUMMARY_REASONS: readonly string[] = ['SummaryMissing', 'SummaryStale'];

/**
 * Whether staff need to look at a server: its health is not OK for a reason
 * other than a missing or stale summary. A planned server still to be
 * delivered needs nothing; one that arrived or does not match does. The Overview's Needs attention panel
 * and the All servers tab use this one test.
 */
export function needsAttention(verdict: Pick<ServerVerdict, 'health' | 'reason' | 'planned'>): boolean {
  return !notDelivered(verdict) && verdict.health !== 'ok' && !(verdict.reason && NO_SUMMARY_REASONS.includes(verdict.reason));
}

/** Whether a server belongs to a built-in view. */
export function inView(view: ServerViewKey, verdict: ServerVerdict): boolean {
  switch (view) {
    case 'needs-attention': return needsAttention(verdict);
    case 'for-sale': return verdict.stage === 'offered';
    case 'in-use': return verdict.stage === 'in-use';
    case 'retiring': return verdict.stage === 'releasing' || verdict.stage === 'retired';
    default: return true;
  }
}

const valueKey = (value: FacetValue | undefined) => value?.key ?? NONE_KEY;

/** Whether a server passes every facet filter, leaving out `except` (a facet counts against every other filter). */
export function inFacets(values: FacetValues, facets: ServerQuery['facets'], except?: ServerFacetKey): boolean {
  for (const key of FACET_KEYS) {
    if (key === except) continue;
    const wanted = facets[key];
    if (wanted?.length && !wanted.includes(valueKey(values[key]))) return false;
  }
  return true;
}

/** A server as the list filters, counts and groups it. */
export interface Faceted {
  verdict: ServerVerdict;
  values: FacetValues;
}

export interface FacetOption {
  key: string;
  label: string;
  count: number;
  selected: boolean;
}

/**
 * The options a facet offers, each with the number of servers it would show
 * given every other active filter (the view and the other facets). Selected
 * options are kept even at zero, so a filter can always be cleared where it
 * was set. Stage, health and held by list in their own order; the rest by
 * count, then name, with "none" last.
 */
export function facetOptions(items: Faceted[], query: ServerQuery, facet: ServerFacetKey): FacetOption[] {
  const counts = new Map<string, { label: string; count: number }>();
  const selected = new Set(query.facets[facet] ?? []);
  for (const item of items) {
    if (!inView(query.view, item.verdict) || !inFacets(item.values, query.facets, facet)) continue;
    const value = item.values[facet];
    // A healthy server has no reason, and an idle one no operation: neither is a "none" choice.
    if (!value && (facet === 'reason' || facet === 'operation')) continue;
    const key = valueKey(value);
    const entry = counts.get(key) ?? { label: value?.label ?? FACET_NONE_WORDS[facet] ?? '—', count: 0 };
    entry.count++;
    counts.set(key, entry);
  }
  const fixed = facet === 'stage' ? STAGES.map((s) => s.key) : facet === 'health' ? HEALTH_ORDER : facet === 'held' ? [...HELD_BY_ORDER] : facet === 'capacity' ? [...CAPACITY_ORDER] : undefined;
  if (fixed) {
    const labels: Record<string, string> = facet === 'stage' ? STAGE_LABEL : facet === 'health' ? Object.fromEntries(HEALTH_ORDER.map((h) => [h, HEALTH_WORDS[h].staff])) : facet === 'capacity' ? CAPACITY_WORDS : Object.fromEntries(HELD_BY_ORDER.map((h) => [h, HELD_BY_WORDS[h].staff]));
    const extra = (key: string, label: string) => (facet === 'stage' && (counts.has(key) || selected.has(key)) ? [{ key, label, count: counts.get(key)?.count ?? 0, selected: selected.has(key) }] : []);
    const none = [...extra(NO_SALE_RECORD, SERVER_LIST_WORDS.noSaleRecord), ...extra(NONE_KEY, FACET_NONE_WORDS.stage ?? '—')];
    return [
      ...fixed.filter((key) => counts.has(key) || selected.has(key)).map((key) => ({ key, label: labels[key], count: counts.get(key)?.count ?? 0, selected: selected.has(key) })),
      ...none,
    ];
  }
  for (const key of selected) if (!counts.has(key)) counts.set(key, { label: key === NONE_KEY ? FACET_NONE_WORDS[facet] ?? '—' : facet === 'reason' ? reasonLabel(key) : key, count: 0 });
  return [...counts.entries()]
    .map(([key, { label, count }]) => ({ key, label, count, selected: selected.has(key) }))
    .sort((a, b) => Number(a.key === NONE_KEY) - Number(b.key === NONE_KEY) || b.count - a.count || a.label.localeCompare(b.label));
}

/** How many servers each built-in view shows under the current facets. */
export function viewCounts(items: Faceted[], facets: ServerQuery['facets']): Record<ServerViewKey, number> {
  const counts = Object.fromEntries(VIEW_KEYS.map((key) => [key, 0])) as Record<ServerViewKey, number>;
  for (const item of items) {
    if (!inFacets(item.values, facets)) continue;
    for (const view of VIEW_KEYS) if (inView(view, item.verdict)) counts[view]++;
  }
  return counts;
}

/** The servers the view and facets leave. */
export function applyServerQuery<T extends Faceted>(items: T[], query: ServerQuery): T[] {
  return items.filter((item) => inView(query.view, item.verdict) && inFacets(item.values, query.facets));
}

// ---- Groups ----

export interface ServerGroup<T> {
  id: string;
  title: string;
  rows: T[];
  /** Servers per stage in the group, most first. */
  stages: { stage: StageKey; label: string; count: number }[];
}

/** What a server groups under: a key, a title, and an order. */
function groupOf(item: Faceted & { placement?: ServerPlacement }, group: ServerGroupKey): { id: string; title: string; order: string } {
  const none = (word: string) => ({ id: NONE_KEY, title: word, order: '￿' });
  switch (group) {
    case 'stage':
      if (item.values.stage?.key === NO_SALE_RECORD) return { id: NO_SALE_RECORD, title: SERVER_LIST_WORDS.noSaleRecord, order: '99' };
      return item.verdict.stage ? { id: item.verdict.stage, title: STAGE_LABEL[item.verdict.stage], order: String(STAGE_INDEX[item.verdict.stage]).padStart(2, '0') } : none(FACET_NONE_WORDS.stage ?? '—');
    case 'rack': {
      const { rack, facility } = item.placement ?? {};
      if (!rack) return none(FACET_NONE_WORDS.facility ?? '—');
      const title = `${facility?.label ? `${facility.label} › ` : ''}${SERVER_GROUP_WORDS.rack} ${rack.label}`;
      return { id: rack.name, title, order: title };
    }
    case 'facility':
    case 'hardware':
    case 'offering':
    case 'customer': {
      const value = item.values[group];
      return value ? { id: value.key, title: value.label, order: value.label } : none(FACET_NONE_WORDS[group] ?? '—');
    }
    default:
      return { id: 'all', title: '', order: '' };
  }
}

/** The servers in groups, in order, each with its stage counts. */
export function groupServers<T extends Faceted & { placement?: ServerPlacement }>(items: T[], group: ServerGroupKey): ServerGroup<T>[] {
  const groups = new Map<string, ServerGroup<T> & { order: string }>();
  for (const item of items) {
    const { id, title, order } = groupOf(item, group);
    let entry = groups.get(id);
    if (!entry) groups.set(id, (entry = { id, title, order, rows: [], stages: [] }));
    entry.rows.push(item);
  }
  return [...groups.values()]
    .sort((a, b) => a.order.localeCompare(b.order, undefined, { numeric: true }))
    .map(({ order: _order, ...entry }) => {
      const stages = new Map<StageKey, number>();
      for (const row of entry.rows) if (row.verdict.stage) stages.set(row.verdict.stage, (stages.get(row.verdict.stage) ?? 0) + 1);
      return {
        ...entry,
        stages: [...stages.entries()].map(([stage, count]) => ({ stage, label: STAGE_LABEL[stage], count })).sort((a, b) => b.count - a.count || STAGE_INDEX[a.stage] - STAGE_INDEX[b.stage]),
      };
    });
}
