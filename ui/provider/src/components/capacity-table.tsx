import { FieldSelect } from './field-select';
import { inventoryHref } from './inventory-location';
import { CapacityStateBadge } from './status-badge';
import { CAPACITY_STATE_LABEL, CAPACITY_STATE_ORDER, type CapacityStateKey, type CapacityStateView } from '../lib/capacity-state';
import { collidingLabels, distinctLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { machineHref, projectHref } from '../lib/links';
import type { ReservationActions } from '../lib/reservation';
import type { CapacityRow } from '../types';
import { Button } from '@datum-cloud/datum-ui/button';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { MoreActions, type ActionItem } from '@datum-cloud/datum-ui/more-actions';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { Search } from 'lucide-react';
import { useMemo } from 'react';
import { Link, useParams } from 'react-router';
import './capacity.css';

/** A capacity row with its state and the reservation actions it allows. */
export interface CapacityTableRow extends CapacityRow {
  state: CapacityStateView;
  reservation: ReservationActions;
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
function NameCell({ capacity }: { capacity: ShownRow }) {
  const { slug } = useParams();
  const identifiers = [capacity.name, capacity.device && capacity.device !== capacity.label && `Device ${capacity.device}`].filter(Boolean).join(' · ');
  const text = capacity.shown === capacity.label ? capacity.label : <>{capacity.label}<Muted> · {capacity.name}</Muted></>;
  const name = capacity.device && capacity.namespace === INVENTORY_NAMESPACE
    ? <Link className="fleet-link" to={`/plugins/${slug}/inventory${inventoryHref('Device', INVENTORY_NAMESPACE, capacity.device)}`}>{text}</Link>
    : <Text weight="medium">{text}</Text>;
  return (
    <Tooltip message={identifiers} hidden={identifiers === capacity.label}>
      <span data-testid="fleet-plugin-capacity-name">{name}</span>
    </Tooltip>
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

// The project's label (organization / project); its resource name is the tooltip.
function ProjectCell({ project, label }: { project?: string; label?: string }) {
  const { slug } = useParams();
  if (!project) return <Muted>—</Muted>;
  return (
    <Tooltip message={project} hidden={(label ?? project) === project}>
      <Link className="fleet-link" to={projectHref(`/plugins/${slug}`, project)}>{label ?? project}</Link>
    </Tooltip>
  );
}

// Name and State lead so they stay in view when a phone scrolls the table.
const columns: CapacityColumn[] = [
  {
    id: 'name',
    accessorKey: 'label',
    header: 'Name',
    cell: ({ row }) => <NameCell capacity={row.original} />,
  },
  { id: 'state', header: 'State', cell: ({ row }) => <CapacityStateBadge state={row.original.state} /> },
  { id: 'reservedFor', header: 'Reserved for', cell: ({ row }) => <ProjectCell project={row.original.reservedFor} label={row.original.reservedForLabel} /> },
  { id: 'machine', header: 'Machine', cell: ({ row }) => <MachineCell capacity={row.original} /> },
  { id: 'pool', header: 'Pool', cell: ({ row }) => <Muted>{row.original.pool ?? '—'}</Muted> },
  { id: 'cpu', header: 'CPU', cell: ({ row }) => <Muted>{row.original.cpu ?? '—'}</Muted> },
  { id: 'memory', header: 'Memory', cell: ({ row }) => <Muted>{row.original.memory ?? '—'}</Muted> },
];

/**
 * The row menu. Read paths stay in the row; reservation changes and deletion
 * live here, and an action that makes no sense for the server is not listed.
 * Capacity registered from inventory is kept, so it offers no deletion.
 */
function rowActions(onReserve: ((row: ShownRow, mode: ReservationMode) => void) | undefined, onDelete: (row: ShownRow) => void): ActionItem<ShownRow>[] {
  return [
    { key: 'reserve', label: 'Reserve…', hidden: (row) => !onReserve || !row.reservation.reserve, onClick: (row) => onReserve?.(row, 'reserve') },
    { key: 'change', label: 'Change reservation…', hidden: (row) => !onReserve || !row.reservation.change, onClick: (row) => onReserve?.(row, 'change') },
    { key: 'release', label: 'Release reservation…', hidden: (row) => !onReserve || !row.reservation.release, onClick: (row) => onReserve?.(row, 'release') },
    { key: 'delete', label: 'Delete…', variant: 'destructive', hidden: (row) => !!row.registrationProtected, onClick: onDelete },
  ];
}

export function CapacityTable({
  capacities,
  onDelete,
  onReserve,
}: {
  capacities: CapacityTableRow[];
  onDelete: (capacity: CapacityTableRow) => void;
  onReserve?: (capacity: CapacityTableRow, mode: ReservationMode) => void;
}) {
  const rows = useMemo<ShownRow[]>(() => {
    const colliding = collidingLabels(capacities.map((capacity) => capacity.label));
    return capacities.map((capacity) => ({ ...capacity, shown: distinctLabel(capacity.label, capacity.name, colliding) }));
  }, [capacities]);
  const withActions = useMemo<CapacityColumn[]>(
    () => {
      const actions = rowActions(onReserve, onDelete);
      return [
        ...columns,
        {
          id: 'actions',
          header: '',
          cell: ({ row }) => (
            <div className="flex items-center justify-end">
              <MoreActions row={row.original} actions={actions} sheetTitle={`Actions for ${row.original.shown}`} />
            </div>
          ),
        },
      ];
    },
    [onDelete, onReserve]
  );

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
            <Text as="p" textColor="muted" className="py-8 text-center">
              Nothing matches these filters.
            </Text>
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

const SUMMARY_STATES: { key: CapacityStateKey; word: string; always?: boolean }[] = [
  { key: 'available', word: 'available', always: true },
  { key: 'in-use', word: 'in use' },
  { key: 'reserved', word: 'reserved' },
  { key: 'unhealthy', word: 'unhealthy' },
];

/**
 * One line per pool: servers registered, available, in use, reserved and
 * unhealthy. Each count narrows the table to that pool and state. Capacity
 * and Devices carry no site, so the summary is per pool.
 */
export function CapacitySummary({ rows, onPick }: { rows: CapacityTableRow[]; onPick: (next: Partial<CapacityFilters>) => void }) {
  const summaries = summarizePools(rows);
  return (
    <ul className="fleet-capacity-summary" aria-label="Servers by pool" data-testid="fleet-plugin-capacity-summary">
      {summaries.map(({ pool, total, counts }) => (
        <li key={pool || '-'} aria-label={pool || 'No pool'}>
          <Button type="quaternary" theme="borderless" size="link" htmlType="button" className="fleet-capacity-summary-pool" onClick={() => onPick({ pool, state: '' })}>{pool || 'No pool'}</Button>
          <Button type="quaternary" theme="borderless" size="link" htmlType="button" className="fleet-capacity-summary-count" onClick={() => onPick({ pool, state: '' })}>
            {total} {total === 1 ? 'server' : 'servers'}
          </Button>
          {SUMMARY_STATES.filter(({ key, always }) => always || counts[key]).map(({ key, word }) => (
            <Button key={key} type="quaternary" theme="borderless" size="link" htmlType="button" className="fleet-capacity-summary-count" data-state={key} data-zero={!counts[key] || undefined} onClick={() => onPick({ pool, state: key })}>
              {counts[key] ?? 0} {word}
            </Button>
          ))}
        </li>
      ))}
    </ul>
  );
}
