import { FieldSelect } from './field-select';
import { RowMenu, type RowAction } from './row-menu';
import { CapacityStateBadge, StatePopover } from './state-popover';
import { CAPACITY_STATE_LABEL, CAPACITY_STATE_ORDER, type CapacityStateKey, type CapacityStateView } from '../lib/capacity-state';
import { collidingLabels, distinctLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { deviceHref, machineHref, offeringHref, offeringsForPoolHref, projectHref } from '../lib/links';
import type { CapacityActions } from '../lib/reservation';
import type { CapacityRow } from '../types';
import { Button } from '@datum-cloud/datum-ui/button';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { Info, Search, TriangleAlert } from 'lucide-react';
import { useMemo } from 'react';
import { Link, useParams } from 'react-router';
import './capacity.css';

/** A capacity row with its state and the actions it allows. */
export interface CapacityTableRow extends CapacityRow {
  state: CapacityStateView;
  actions: CapacityActions;
  /** Reserved for a project with no Active offering for the server's pool: no Machine can use it. */
  stranded?: boolean;
  /** The Device page the name links to, or why there is none. */
  deviceLink?: { linked: true } | { linked: false; reason: string };
}

// A row as the table shows it. When another row shares its label, the row's
// resource name follows the label in the Name cell and in the row's action
// names, so rows that read alike stay distinct without hovering.
interface ShownRow extends CapacityTableRow {
  /** The label, or "label · resource name" when the label repeats. */
  shown: string;
}

type CapacityColumn = ColumnDef<DataTableFeatures, ShownRow, unknown>;

export type ReservationMode = 'reserve' | 'change' | 'release';

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

// A row is named by the server it stands for (capacityLabel). The name links
// to the Device's inventory record, which lives only in the inventory
// namespace; elsewhere it is plain text. The capacity's resource name, and the
// Device's when it differs, are the tooltip. A repeated label is followed by
// the resource name.
/** Why a capacity's name does not link to a Device page, or undefined when it does. */
export function noDeviceLinkReason(capacity: Pick<CapacityRow, 'device' | 'namespace'>, deviceKnown: boolean | undefined): string | undefined {
  if (!capacity.device) return 'The capacity names no Device.';
  if (capacity.namespace !== INVENTORY_NAMESPACE) return `Its Device record would be in namespace ${capacity.namespace ?? '?'}, outside the inventory.`;
  if (deviceKnown === false) return `No Device named ${capacity.device} is in the inventory.`;
  return undefined;
}

function NameCell({ capacity, actions }: { capacity: ShownRow; actions: RowAction[] }) {
  const { slug } = useParams();
  const identifiers = [capacity.name, capacity.device && capacity.device !== capacity.label && `Device ${capacity.device}`].filter(Boolean).join(' · ');
  const text = capacity.shown === capacity.label ? capacity.label : <>{capacity.label}<Muted> · {capacity.name}</Muted></>;
  const noLink = capacity.deviceLink && !capacity.deviceLink.linked ? capacity.deviceLink.reason : noDeviceLinkReason(capacity, undefined);
  const name = !noLink && capacity.device
    ? <Link className="fleet-link" to={deviceHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, capacity.device)}>{text}</Link>
    : <Text weight="medium">{text}</Text>;
  return (
    <div className="fleet-name-cell">
      <span>
        <Tooltip message={identifiers} hidden={identifiers === capacity.label}>
          <span data-testid="fleet-plugin-capacity-name">{name}</span>
        </Tooltip>
        {noLink && (
          <StatePopover
            label={<Info size={13} aria-hidden="true" />}
            labelText="No Device page"
            reason={noLink}
            testId="fleet-plugin-capacity-no-device"
          />
        )}
      </span>
      <RowMenu label={`Actions for ${capacity.shown}`} actions={actions} />
    </div>
  );
}

/** Search matches what the row shows as well as the resource names behind it. */
export function matchesCapacitySearch(capacity: CapacityTableRow, search: string): boolean {
  const needle = search.trim().toLowerCase();
  if (!needle) return true;
  return [
    capacity.label, capacity.name, capacity.device, capacity.pool, capacity.reservedForLabel, capacity.reservedFor,
    capacity.machine, capacity.machineProjectLabel, capacity.machineProject, capacity.state.label, capacity.state.reason,
  ]
    .filter(Boolean)
    .join(' ')
    .toLowerCase()
    .includes(needle);
}

// The Machine an allocation binds to the server, by its name. Its project
// follows when the row does not already name it as the reservation; the
// Machine's namespace/name and the project's resource name are the tooltip.
function MachineCell({ capacity }: { capacity: CapacityRow }) {
  const { slug } = useParams();
  if (capacity.bindingUnknown) {
    return (
      <Tooltip message="Allocations could not be read">
        <span className="fleet-state" data-attention="unavailable" aria-label="Unknown: allocations could not be read">?</span>
      </Tooltip>
    );
  }
  if (!capacity.machine) return <Muted>—</Muted>;
  const project = capacity.machineProjectLabel ?? capacity.machineProject;
  const showProject = project && capacity.machineProject !== capacity.reservedFor;
  const identifiers = [`${capacity.machineNamespace ? `${capacity.machineNamespace}/` : ''}${capacity.machine}`, capacity.machineProject && `project ${capacity.machineProject}`].filter(Boolean).join(' · ');
  return (
    <Tooltip message={identifiers}>
      <span aria-label={project ? `${capacity.machine} in ${project}` : capacity.machine}>
        {capacity.machineProject && capacity.machineNamespace
          ? <Link className="fleet-link" to={machineHref(`/plugins/${slug}`, capacity.machineProject, capacity.machineNamespace, capacity.machine)}>{capacity.machine}</Link>
          : capacity.machine}
        {showProject && <Muted> · {project}</Muted>}
      </span>
    </Tooltip>
  );
}

// The state; a next step about the server's own evidence is done on its Device page, so it links there.
function StateCell({ row }: { row: ShownRow }) {
  const { slug } = useParams();
  const onDevice = row.state.next && row.device && !(row.deviceLink && !row.deviceLink.linked) && row.namespace === INVENTORY_NAMESPACE && ['unhealthy', 'not-ready'].includes(row.state.key);
  return <CapacityStateBadge state={row.state} nextTo={onDevice ? deviceHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!) : undefined} />;
}

/** The warning a reserved server carries when its project cannot use it: no Active offering sells its pool to the project. */
export function StrandedMark({ project, pool }: { project: string; pool?: string }) {
  const { slug } = useParams();
  return (
    <span className="fleet-pool-warning">
      <StatePopover
        label={<TriangleAlert size={14} aria-hidden="true" />}
        labelText="No offering"
        attention="unavailable"
        reason={`${project} has no active offering for ${pool ?? 'this pool'}, so no Machine can use this server.`}
        next={{ text: 'Open Offerings', to: pool ? offeringsForPoolHref(`/plugins/${slug}`, pool) : offeringHref(`/plugins/${slug}`) }}
        testId="fleet-plugin-stranded"
      />
    </span>
  );
}

// The project's label (organization / project); its resource name is the tooltip.
function ProjectCell({ row }: { row: CapacityTableRow }) {
  const { slug } = useParams();
  const project = row.reservedFor;
  const label = row.reservedForLabel;
  if (!project) return row.reservedForRef ? <Muted>{`${row.reservedForRef.kind} ${row.reservedForRef.name}`}</Muted> : <Muted>—</Muted>;
  return (
    <span>
      <Tooltip message={project} hidden={(label ?? project) === project}>
        <Link className="fleet-link" to={projectHref(`/plugins/${slug}`, project)}>{label ?? project}</Link>
      </Tooltip>
      {row.stranded && <StrandedMark project={label ?? project} pool={row.pool} />}
    </span>
  );
}

// Name, State and Project lead so they stay in view on a phone; the row menu sits in the name cell.
const columnsFor = (actionsOf: (row: ShownRow) => RowAction[]): CapacityColumn[] => [
  {
    id: 'name',
    accessorKey: 'label',
    header: 'Name',
    cell: ({ row }) => <NameCell capacity={row.original} actions={actionsOf(row.original)} />,
  },
  { id: 'state', header: 'State', cell: ({ row }) => <StateCell row={row.original} /> },
  { id: 'reservedFor', header: 'Reserved for', cell: ({ row }) => <ProjectCell row={row.original} /> },
  { id: 'machine', header: 'Machine', cell: ({ row }) => <MachineCell capacity={row.original} /> },
  { id: 'pool', header: 'Pool', cell: ({ row }) => <Muted>{row.original.pool ?? '—'}</Muted> },
  { id: 'cpu', header: 'CPU', cell: ({ row }) => <Muted>{row.original.cpu ?? '—'}</Muted> },
  { id: 'memory', header: 'Memory', cell: ({ row }) => <Muted>{row.original.memory ?? '—'}</Muted> },
];

/** The row menu's entries, from the actions the row allows. */
export function capacityMenu(row: CapacityTableRow, onReserve: ((row: CapacityTableRow, mode: ReservationMode) => void) | undefined, onDelete: (row: CapacityTableRow) => void): RowAction[] {
  const { actions } = row;
  const entries: RowAction[] = [];
  if (onReserve && actions.reserve) entries.push({ key: 'reserve', label: 'Reserve…', disabledReason: actions.reserve.reason, onSelect: () => onReserve(row, 'reserve') });
  if (onReserve && actions.change) entries.push({ key: 'change', label: 'Change reservation…', disabledReason: actions.change.reason, onSelect: () => onReserve(row, 'change') });
  if (onReserve && actions.release) entries.push({ key: 'release', label: 'Release reservation…', disabledReason: actions.release.reason, onSelect: () => onReserve(row, 'release') });
  if (actions.delete) entries.push({ key: 'delete', label: 'Delete…', destructive: true, disabledReason: actions.delete.reason, onSelect: () => onDelete(row) });
  return entries;
}

export function CapacityTable({
  capacities,
  onDelete,
  onReserve,
  onClear,
}: {
  capacities: CapacityTableRow[];
  onDelete: (capacity: CapacityTableRow) => void;
  onReserve?: (capacity: CapacityTableRow, mode: ReservationMode) => void;
  /** Clears the filters; offered when they leave nothing to show. */
  onClear?: () => void;
}) {
  const rows = useMemo<ShownRow[]>(() => {
    const colliding = collidingLabels(capacities.map((capacity) => capacity.label));
    return capacities.map((capacity) => ({ ...capacity, shown: distinctLabel(capacity.label, capacity.name, colliding) }));
  }, [capacities]);
  const withActions = useMemo<CapacityColumn[]>(() => columnsFor((row) => capacityMenu(row, onReserve, onDelete)), [onDelete, onReserve]);

  return (
    <DataTable.Client
      data={rows}
      columns={withActions}
      getRowId={(capacity) => `${capacity.namespace ?? ''}/${capacity.name}`}
      defaultSort={[{ id: 'name', desc: false }]}
      className="space-y-6">
      <div className="fleet-table overflow-hidden rounded-lg border" data-testid="fleet-plugin-capacity-table">
        <DataTable.Content
          emptyMessage={
            <span className="flex flex-col items-center gap-2 py-8" data-testid="fleet-plugin-capacity-no-match">
              <Text textColor="muted">Nothing matches these filters.</Text>
              {onClear && (
                <Button type="secondary" theme="outline" size="small" htmlType="button" onClick={onClear}>
                  Clear filters
                </Button>
              )}
            </span>
          }
        />
      </div>
    </DataTable.Client>
  );
}

// ---- Filters and summary ----

export interface CapacityFilters {
  search: string;
  project: string;
  pool: string;
  state: string;
}

/** Rows that pass every filter. A project matches its reservation or the project its Machine belongs to. */
export function filterCapacities(rows: CapacityTableRow[], filters: CapacityFilters): CapacityTableRow[] {
  return rows.filter(
    (row) =>
      (!filters.project || row.reservedFor === filters.project || row.machineProject === filters.project) &&
      (!filters.pool || row.pool === filters.pool) &&
      (!filters.state || row.state.key === filters.state) &&
      matchesCapacitySearch(row, filters.search)
  );
}

/**
 * Search and the project, pool and state filters in one row. Choices list
 * only what the rows hold; projects read by their labels.
 */
export function CapacityToolbar({
  rows,
  filters,
  projectLabel,
  onChange,
  onClear,
}: {
  rows: CapacityTableRow[];
  filters: CapacityFilters;
  projectLabel: (project: string) => string;
  onChange: (next: Partial<CapacityFilters>) => void;
  /** Clears every filter; shown only while one applies. */
  onClear?: () => void;
}) {
  const projects = [...new Set(rows.flatMap((row) => [row.reservedFor, row.machineProject]).filter((p): p is string => !!p))]
    .map((value) => ({ value, label: projectLabel(value), hint: projectLabel(value) === value ? undefined : value }))
    .sort((a, b) => a.label.localeCompare(b.label));
  const pools = [...new Set(rows.map((row) => row.pool).filter((p): p is string => !!p))].sort().map((value) => ({ value, label: value }));
  const present = new Set(rows.map((row) => row.state.key));
  const states = CAPACITY_STATE_ORDER.filter((key) => present.has(key) || key === filters.state).map((value) => ({ value, label: CAPACITY_STATE_LABEL[value] }));
  return (
    <div className="inventory-toolbar fleet-capacity-toolbar" data-testid="fleet-plugin-capacity-filter">
      <Label className="inventory-search fleet-capacity-search">
        <Search size={18} aria-hidden="true" />
        <Input type="search" aria-label="Search servers" placeholder="Search servers…" value={filters.search} onChange={(event) => onChange({ search: event.target.value })} />
      </Label>
      <FieldSelect aria-label="Filter by project" value={filters.project} onValueChange={(project) => onChange({ project })} none="All projects" options={projects} />
      <FieldSelect aria-label="Filter by pool" value={filters.pool} onValueChange={(pool) => onChange({ pool })} none="All pools" options={pools} />
      <FieldSelect aria-label="Filter by state" value={filters.state} onValueChange={(state) => onChange({ state })} none="All states" options={states} />
      {onClear && (
        <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link fleet-filter" onClick={onClear}>
          Clear filters
        </Button>
      )}
    </div>
  );
}

export interface PoolSummary {
  pool: string;
  total: number;
  counts: Partial<Record<CapacityStateKey, number>>;
}

/** Servers per pool, counted by state. Capacity without a pool is summarised as "No pool". */
export function summarizePools(rows: CapacityTableRow[]): PoolSummary[] {
  const pools = new Map<string, PoolSummary>();
  for (const row of rows) {
    const pool = row.pool ?? '';
    const summary = pools.get(pool) ?? { pool, total: 0, counts: {} };
    summary.total += 1;
    summary.counts[row.state.key] = (summary.counts[row.state.key] ?? 0) + 1;
    pools.set(pool, summary);
  }
  return [...pools.values()].sort((a, b) => (a.pool || '~').localeCompare(b.pool || '~'));
}

/** The words a pool line counts each state with, in the order a person scans for them. */
const SUMMARY_WORD: Record<CapacityStateKey, string> = {
  available: 'available', reserved: 'reserved', 'in-use': 'in use', releasing: 'releasing', busy: 'busy', unhealthy: 'unhealthy',
  'not-ready': 'not ready', unknown: 'unknown', disabled: 'disabled', retired: 'retired',
};
const SUMMARY_ORDER: CapacityStateKey[] = ['available', 'reserved', 'in-use', 'releasing', 'busy', 'unhealthy', 'not-ready', 'unknown', 'disabled', 'retired'];

/**
 * One line per pool: its servers, then every state any of them is in, so
 * the counts add up to the total; "no offering" when no offering sells the
 * pool. The pool is the line's one control, which narrows the table to it;
 * the State filter narrows further. Capacity and Devices carry no site, so
 * the summary is per pool.
 */
export function CapacitySummary({ rows, onPick, sold }: { rows: CapacityTableRow[]; onPick: (next: Partial<CapacityFilters>) => void; sold?: (pool: string) => boolean | undefined }) {
  const summaries = summarizePools(rows);
  return (
    <ul className="fleet-capacity-summary" aria-label="Servers by pool" data-testid="fleet-plugin-capacity-summary">
      {summaries.map(({ pool, total, counts }) => {
        const parts = SUMMARY_ORDER.filter((key) => counts[key]).map((key) => `${counts[key]} ${SUMMARY_WORD[key]}`);
        const unsold = pool && sold?.(pool) === false;
        return (
          <li key={pool || '-'}>
            <Button type="quaternary" theme="borderless" size="link" htmlType="button" className="fleet-capacity-summary-pool" onClick={() => onPick({ pool, state: '' })}>
              {pool || 'No pool'}
            </Button>
            <span className="fleet-capacity-summary-count">{total} {total === 1 ? 'server' : 'servers'}</span>
            {parts.map((part, index) => (
              <span key={part} className="fleet-capacity-summary-count" data-state={SUMMARY_ORDER.filter((key) => counts[key])[index]}>{part}</span>
            ))}
            {unsold && <span className="fleet-capacity-summary-count" data-state="unsold">no offering</span>}
          </li>
        );
      })}
    </ul>
  );
}
