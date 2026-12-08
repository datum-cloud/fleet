import { FieldSelect } from './field-select';
import { MakeUsable, type ReservationFix } from './make-usable';
import { RowMenu, type RowAction } from './row-menu';
import { ServerStateBadge, StatePopover } from './state-popover';
import { PLANNED_STATE_LABEL, PLANNED_STATE_ORDER, type PlannedStateKey, type PlannedStateView } from '../lib/capacity-state';
import { HEALTH_LABEL, HEALTH_ORDER, STAGE_LABEL, STAGE_ORDER, type ServerStateView } from '../lib/server-status';
import { collidingLabels, distinctLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { capacityServerKey, deviceHardwareHref, deviceHref, deviceServerKey, machineHref, projectHref, slotServerKey } from '../lib/links';
import type { CapacityActions } from '../lib/reservation';
import type { MachineTarget } from '../lib/reserved-machine';
import { useSearchDraft } from '../lib/use-search-draft';
import type { CapacityRow } from '../types';
import type { Device, DeviceClaim } from '../../../shared/fleet-api';
import { Button } from '@datum-cloud/datum-ui/button';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { Search, Undo2 } from 'lucide-react';
import { useMemo } from 'react';
import { Link, useParams } from 'react-router';
import { ScrollFrame } from './scroll-fade';
import './capacity.css';

/** The badge of a server no sale record names; its label is the Devices list's own. */
export const NOT_CAPACITY_LABEL = 'No sale record';

/** The Stage filter's value for a server with no sale record. */
export const NOT_CAPACITY = 'not-capacity';

/** Where a planned slot is and what is expected in it: the row shows it beside its name. */
export interface SlotPlace {
  claim: DeviceClaim;
  site?: string;
  rack?: string;
  position?: number;
  model: string;
}

/**
 * One server on the Servers page, with Fleet's summary of it and the actions
 * it allows. Most rows stand for a sale record (MachineCapacity) and its
 * Device; a row with `saleRecord: false` is a server Device nobody has
 * registered, named by its Device and offering no action until it is
 * registered.
 */
export interface CapacityTableRow extends CapacityRow {
  state: ServerStateView;
  /** False for a Device that is a server with no sale record, or a planned slot with none: `name` is then the Device's or the DeviceClaim's. */
  saleRecord?: false;
  /** The planned slot's own state, for a row that stands for a planned slot or planned capacity. */
  plannedView?: PlannedStateView & { key: PlannedStateKey };
  /** The rack slot of a planned slot or a planned capacity. */
  slot?: SlotPlace;
  /** The Devices recorded at a planned capacity's slot: Attach server attaches the one. */
  arrived?: Device[];
  actions: CapacityActions;
  /** Reserved for a project that cannot use it: what would let it, or why nothing the UI writes would. */
  fix?: ReservationFix;
  /** The Device page the name links to, or why there is none ("No device record"). */
  deviceLink?: { linked: true } | { linked: false; reason: string };
  /** Reserved, usable, and with no Machine bound or waiting: the Machine Deliver a machine makes. */
  machineTarget?: MachineTarget;
  /** The Machine to create once Open to project has written the offering. */
  usableTarget?: MachineTarget;
}

// A row as the table shows it. When another row shares its label, the row's
// resource name follows the label in the Name cell and in the row's action
// names, so rows that read alike stay distinct without hovering.
interface ShownRow extends CapacityTableRow {
  /** The label, or "label · resource name" when the label repeats. */
  shown: string;
}

type CapacityColumn = ColumnDef<DataTableFeatures, ShownRow, unknown>;

/** What the reservation dialog writes: a reservation, a change of it, its release, or the release choice alone to take back a server left unreserved. */
export type ReservationMode = 'reserve' | 'change' | 'release' | 'take-back';

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

// A row is named by the server it stands for (capacityLabel). The name links
// to the Device's inventory record, which lives only in the inventory
// namespace; elsewhere it is plain text. The capacity's resource name, and the
// Device's when it differs, are the tooltip. A repeated label is followed by
// the resource name.
/** Why a capacity's name does not link to a Device page, or undefined when it does. */
export function noDeviceLinkReason(capacity: Pick<CapacityRow, 'device' | 'namespace' | 'planned'>, deviceKnown: boolean | undefined): string | undefined {
  // A planned server has no Device yet: nothing is missing.
  if (capacity.planned) return undefined;
  if (!capacity.device) return 'Its sale record names no Device.';
  if (capacity.namespace !== INVENTORY_NAMESPACE) return 'Not in the site inventory.';
  if (deviceKnown === false) return `No Device named ${capacity.device} is in the inventory.`;
  return undefined;
}

/** Site · rack U position · expected model, for a planned row. */
export function slotText(slot: SlotPlace): string {
  const rack = slot.rack && `${slot.rack}${slot.position !== undefined ? ` U${slot.position}` : ''}`;
  return [slot.site, rack, slot.model].filter(Boolean).join(' · ');
}

function NameCell({ capacity, actions }: { capacity: ShownRow; actions: RowAction[] }) {
  const { slug } = useParams();
  const identifiers = capacity.slot
    ? [capacity.name !== capacity.label && capacity.name, capacity.expectedProfile && `Expected ${capacity.expectedProfile}`, capacity.expectedDelivery && `Due ${capacity.expectedDelivery}`].filter(Boolean).join(' · ')
    : capacity.saleRecord === false
    ? [capacity.name !== capacity.label && `Device ${capacity.name}`, 'No sale record'].filter(Boolean).join(' · ')
    : [capacity.name, capacity.device && capacity.device !== capacity.label && `Device ${capacity.device}`].filter(Boolean).join(' · ');
  const text = capacity.shown === capacity.label ? capacity.label : <>{capacity.label}<Muted> · {capacity.name}</Muted></>;
  const noLink = capacity.deviceLink ? (capacity.deviceLink.linked ? undefined : capacity.deviceLink.reason) : noDeviceLinkReason(capacity, undefined);
  const name = !noLink && capacity.device
    ? <Link className="fleet-link" to={deviceHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, capacity.device)}>{text}</Link>
    : <Text weight="medium">{text}</Text>;
  return (
    <div className="fleet-name-cell">
      <span>
        <Tooltip message={identifiers} hidden={!identifiers || identifiers === capacity.label}>
          <span data-testid="fleet-plugin-capacity-name">{name}</span>
        </Tooltip>
        {capacity.slot && <Muted><span data-testid="fleet-plugin-capacity-slot"> · {slotText(capacity.slot)}</span></Muted>}
        {noLink && (
          <StatePopover
            label="No device record"
            badge="muted"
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
    capacity.label, capacity.name, capacity.device, capacity.pool, capacity.location, capacity.reservedForLabel, capacity.reservedFor,
    capacity.machine, capacity.machineProjectLabel, capacity.machineProject, capacity.state.stageLabel, capacity.state.label, capacity.state.reason,
    capacity.slot && slotText(capacity.slot), capacity.expectedProfile,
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

// The health Fleet's summary gives, with its reason and next step; every
// next step is an action on the server, done from its Device page's Hardware
// & management tab, so it links there whenever the server has a Device page.
// A server with no sale record is registered from its Device page.
function HealthCell({ row }: { row: ShownRow }) {
  const { slug } = useParams();
  const onDevice = row.state.next && row.device && !(row.deviceLink && !row.deviceLink.linked) && row.namespace === INVENTORY_NAMESPACE;
  const to = !onDevice ? undefined : row.saleRecord === false ? deviceHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!) : deviceHardwareHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!);
  return <ServerStateBadge show="health" state={row.state} nextTo={to} />;
}

// The stage as a word, then its health: one column, so the phone layout keeps Server, Stage and Project together.
function StageCell({ row }: { row: ShownRow }) {
  return (
    <span className="fleet-stage-cell">
      <span data-testid="fleet-plugin-capacity-stage">{row.state.stageLabel}</span>
      <HealthCell row={row} />
    </span>
  );
}

/** Why a reserved row carries the take-back mark: its release choice is not the default. */
export const RECLAIM_MARK = 'When this reservation is released or moved, the server is taken back from the Machine using it.';

// A reserved server whose reservation takes the server back when it ends; keeping the Machine running is the default and unmarked.
function ReclaimMark({ row }: { row: CapacityTableRow }) {
  if (!row.reclaimOnRelease) return null;
  return <StatePopover label={<Undo2 size={13} aria-hidden="true" />} labelText="Taken back when the reservation ends" reason={RECLAIM_MARK} testId="fleet-plugin-capacity-reclaim" data={{ mark: 'reclaim' }} />;
}

// On a phone, where the Machine column starts off screen, an unreserved server names the project of the Machine using it.
function MachineProject({ row }: { row: CapacityTableRow }) {
  const { slug } = useParams();
  const project = row.machineProject;
  const label = row.machineProjectLabel ?? project;
  if (!project || !label) return <Muted>—</Muted>;
  return (
    <>
      <span className="fleet-wide-only"><Muted>—</Muted></span>
      <span className="fleet-phone-only">
        <Tooltip message={row.machine ? `${row.machine} · ${project}` : project}>
          <Link className="fleet-link" to={projectHref(`/plugins/${slug}`, project)} data-testid="fleet-plugin-capacity-machine-project">{label}</Link>
        </Tooltip>
      </span>
    </>
  );
}

// The project's label (organization / project); its resource name is the tooltip.
function ProjectCell({ row, onResult, onCreateMachine }: { row: CapacityTableRow; onResult?: (result: string) => void; onCreateMachine?: CreateMachine }) {
  const { slug } = useParams();
  const project = row.reservedFor;
  const label = row.reservedForLabel;
  if (!project) return row.reservedForRef ? <span><Muted>{`${row.reservedForRef.kind} ${row.reservedForRef.name}`}</Muted><ReclaimMark row={row} /></span> : <MachineProject row={row} />;
  return (
    <span>
      <Tooltip message={project} hidden={(label ?? project) === project}>
        <Link className="fleet-link" to={projectHref(`/plugins/${slug}`, project)}>{label ?? project}</Link>
      </Tooltip>
      <ReclaimMark row={row} />
      {row.fix && <MakeUsable fix={row.fix} project={label ?? project} capacity={row} onDone={onResult} onUsable={row.usableTarget && onCreateMachine && (() => onCreateMachine(row.usableTarget!, true))} />}
    </span>
  );
}

// Server, Stage and Project lead: on a phone (fleet-phone-columns) they fill the frame and the rest scroll sideways; the row menu sits in the name cell.
/** Opens Deliver a machine for a target; `auto` runs it at once when nothing needs choosing. */
export type CreateMachine = (target: MachineTarget, auto?: boolean) => void;

/** Opens Set Location for a server. */
export type SetLocation = (row: CapacityTableRow) => void;

/** Whether the listed servers are in more than one Location, a server without one counting as its own: only then is Location a column. */
export function spansLocations(rows: Pick<CapacityTableRow, 'location'>[]): boolean {
  return new Set(rows.map((row) => row.location ?? '')).size > 1;
}

const LOCATION_COLUMN: CapacityColumn = { id: 'location', header: 'Location', cell: ({ row }) => <Muted>{row.original.location ?? '—'}</Muted> };

const columnsFor = (actionsOf: (row: ShownRow) => RowAction[], onResult?: (result: string) => void, onCreateMachine?: CreateMachine, location = false): CapacityColumn[] => [
  {
    id: 'name',
    accessorKey: 'label',
    header: 'Server',
    cell: ({ row }) => <NameCell capacity={row.original} actions={actionsOf(row.original)} />,
  },
  { id: 'state', header: 'Stage', cell: ({ row }) => <StageCell row={row.original} /> },
  { id: 'reservedFor', header: () => <><span className="fleet-wide-only">Reserved for</span><span className="fleet-phone-only">Project</span></>, cell: ({ row }) => <ProjectCell row={row.original} onResult={onResult} onCreateMachine={onCreateMachine} /> },
  { id: 'machine', header: 'Machine', cell: ({ row }) => <MachineCell capacity={row.original} /> },
  { id: 'pool', header: 'Pool', cell: ({ row }) => <Muted>{row.original.pool ?? '—'}</Muted> },
  ...(location ? [LOCATION_COLUMN] : []),
  { id: 'cpu', header: 'CPU', cell: ({ row }) => <Muted>{row.original.cpu ?? '—'}</Muted> },
  { id: 'memory', header: 'Memory', cell: ({ row }) => <Muted>{row.original.memory ?? '—'}</Muted> },
];

/** Opens Mark as capacity for a planned slot, or Attach server for a planned capacity. */
export type RowDialog = (row: CapacityTableRow) => void;

/** The row menu's entries, from the actions the row allows. */
export function capacityMenu(row: CapacityTableRow, onReserve: ((row: CapacityTableRow, mode: ReservationMode) => void) | undefined, onDelete: ((row: CapacityTableRow) => void) | undefined, onCreateMachine?: CreateMachine, onSetLocation?: SetLocation, onMark?: RowDialog, onAttach?: RowDialog): RowAction[] {
  const { actions, machineTarget } = row;
  const entries: RowAction[] = [];
  if (onMark && actions.mark) entries.push({ key: 'mark', label: 'Mark as capacity…', disabledReason: actions.mark.reason, onSelect: () => onMark(row) });
  if (onAttach && actions.attach) entries.push({ key: 'attach', label: 'Attach server…', disabledReason: actions.attach.reason, onSelect: () => onAttach(row) });
  if (onSetLocation && actions.setLocation) entries.push({ key: 'set-location', label: 'Set Location…', onSelect: () => onSetLocation(row) });
  if (onCreateMachine && machineTarget) entries.push({ key: 'create-machine', label: 'Deliver a machine…', onSelect: () => onCreateMachine(machineTarget) });
  if (onReserve && actions.reserve) entries.push({ key: 'reserve', label: 'Reserve…', disabledReason: actions.reserve.reason, onSelect: () => onReserve(row, 'reserve') });
  if (onReserve && actions.change) entries.push({ key: 'change', label: 'Edit reservation…', disabledReason: actions.change.reason, onSelect: () => onReserve(row, 'change') });
  if (onReserve && actions.release) entries.push({ key: 'release', label: 'Release reservation…', disabledReason: actions.release.reason, onSelect: () => onReserve(row, 'release') });
  if (onReserve && actions.takeBack) entries.push({ key: 'take-back', label: 'Take server back…', destructive: true, onSelect: () => onReserve(row, 'take-back') });
  if (onDelete && actions.delete) entries.push({ key: 'delete', label: 'Delete…', destructive: true, disabledReason: actions.delete.reason, onSelect: () => onDelete(row) });
  return entries;
}

export function CapacityTable({
  capacities,
  onDelete,
  onReserve,
  onClear,
  onResult,
  onCreateMachine,
  onSetLocation,
  onMark,
  onAttach,
}: {
  capacities: CapacityTableRow[];
  /** Opens Mark as capacity for a planned slot. */
  onMark?: RowDialog;
  /** Opens Attach server for a planned capacity whose server arrived. */
  onAttach?: RowDialog;
  onDelete: (capacity: CapacityTableRow) => void;
  onReserve?: (capacity: CapacityTableRow, mode: ReservationMode) => void;
  /** Says what a row's own action (Open to project) did. */
  onResult?: (result: string) => void;
  /** Opens Deliver a machine for a reserved server with none. */
  onCreateMachine?: CreateMachine;
  /** Opens Set Location for a server without one. */
  onSetLocation?: SetLocation;
  /** Clears the filters; offered when they leave nothing to show. */
  onClear?: () => void;
}) {
  const rows = useMemo<ShownRow[]>(() => {
    const colliding = collidingLabels(capacities.map((capacity) => capacity.label));
    return capacities.map((capacity) => ({ ...capacity, shown: distinctLabel(capacity.label, capacity.name, colliding) }));
  }, [capacities]);
  const location = spansLocations(capacities);
  const withActions = useMemo<CapacityColumn[]>(
    () => columnsFor((row) => capacityMenu(row, onReserve, onDelete, onCreateMachine, onSetLocation, onMark, onAttach), onResult, onCreateMachine, location),
    [onDelete, onReserve, onResult, onCreateMachine, onSetLocation, onMark, onAttach, location]
  );
  return (
    <DataTable.Client
      data={rows}
      columns={withActions}
      getRowId={(capacity) => `${capacity.saleRecord === false ? (capacity.slot ? 'slot:' : 'device:') : ''}${capacity.namespace ?? ''}/${capacity.name}`}
      defaultSort={[{ id: 'name', desc: false }]}
      className="space-y-6">
      {/* Its own component, so the scroll fade follows the frame DataTable mounts, not one before it. */}
      <ScrollFrame className="fleet-table fleet-phone-columns overflow-hidden rounded-lg border" data-testid="fleet-plugin-capacity-table">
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
      </ScrollFrame>
    </DataTable.Client>
  );
}

// ---- Filters and summary ----

export interface CapacityFilters {
  search: string;
  project: string;
  pool: string;
  /** A stage, as the API names it, or NOT_CAPACITY for a server with no sale record. */
  stage: string;
  /** A health, as the API names it. */
  health: string;
  /** A planned slot's state: shows only planned slots in it. */
  planned?: string;
  /** One server, by its typed key (serverKey): the Devices list links here with its Device's. */
  server?: string;
}

/**
 * The key a server is found by in the address. A row backed by a Device in
 * the inventory is `device:<namespace>/<name>`; a sale record with no Device
 * is `capacity:<namespace>/<name>`. A sale record's own name never stands in
 * for a Device's, so a link to Device default/node-a cannot open an unrelated
 * sale record that happens to be called node-a.
 */
export function serverKey(row: Pick<CapacityTableRow, 'device' | 'name' | 'namespace' | 'saleRecord' | 'deviceLink' | 'slot'>): string {
  if (row.saleRecord === false && row.slot) return slotServerKey(row.namespace ?? INVENTORY_NAMESPACE, row.name);
  if (row.saleRecord === false) return deviceServerKey(row.namespace ?? INVENTORY_NAMESPACE, row.name);
  const unlinked = row.deviceLink ? !row.deviceLink.linked : !!noDeviceLinkReason(row, undefined);
  if (row.device && !unlinked) return deviceServerKey(row.namespace ?? INVENTORY_NAMESPACE, row.device);
  return capacityServerKey(row.namespace ?? '', row.name);
}

/** Rows that pass every filter. A project matches its reservation or the project its Machine belongs to. */
export function filterCapacities(rows: CapacityTableRow[], filters: CapacityFilters): CapacityTableRow[] {
  return rows.filter(
    (row) =>
      (!filters.project || row.reservedFor === filters.project || row.machineProject === filters.project) &&
      (!filters.pool || row.pool === filters.pool) &&
      (!filters.planned || row.plannedView?.key === filters.planned) &&
      (!filters.stage || (!row.plannedView && (filters.stage === NOT_CAPACITY ? row.saleRecord === false : row.saleRecord !== false && row.state.stage === filters.stage))) &&
      (!filters.health || (!row.plannedView && row.state.health === filters.health)) &&
      (!filters.server || serverKey(row) === filters.server) &&
      matchesCapacitySearch(row, filters.search)
  );
}

/** The search box: it keeps its own text and applies it after a typing pause, or at once on Enter. */
function ServerSearch({ search, onSearch }: { search: string; onSearch: (value: string) => void }) {
  const { draft, change, flush } = useSearchDraft(search, onSearch);
  return (
    <Label className="inventory-search fleet-capacity-search">
      <Search size={18} aria-hidden="true" />
      <Input type="search" aria-label="Search servers" placeholder="Search servers…" value={draft} onChange={(event) => change(event.target.value)} onKeyDown={(event) => { if (event.key === 'Enter') flush(); }} />
    </Label>
  );
}

/**
 * Search and the project, pool, stage and health filters in one row. Choices list
 * only what the rows hold; projects read by their labels.
 */
export function CapacityToolbar({
  rows,
  filters,
  projectLabel,
  onChange,
  onClear,
  searchKey,
}: {
  rows: CapacityTableRow[];
  filters: CapacityFilters;
  projectLabel: (project: string) => string;
  onChange: (next: Partial<CapacityFilters>) => void;
  /** Clears every filter; shown only while one applies. */
  onClear?: () => void;
  /** Changing it remounts the search box, dropping text not yet applied (Clear filters). */
  searchKey?: number;
}) {
  const projects = [...new Set(rows.flatMap((row) => [row.reservedFor, row.machineProject]).filter((p): p is string => !!p))]
    .map((value) => ({ value, label: projectLabel(value), hint: projectLabel(value) === value ? undefined : value }))
    .sort((a, b) => a.label.localeCompare(b.label));
  const pools = [...new Set(rows.map((row) => row.pool).filter((p): p is string => !!p))].sort().map((value) => ({ value, label: value }));
  const stagesPresent = new Set<string>(rows.flatMap((row) => (row.state.stage && row.saleRecord !== false && !row.plannedView ? [row.state.stage] : [])));
  const stages: { value: string; label: string }[] = STAGE_ORDER.filter((key) => stagesPresent.has(key) || key === filters.stage).map((value) => ({ value, label: STAGE_LABEL[value] }));
  const healthPresent = new Set<string>(rows.filter((row) => !row.plannedView).map((row) => row.state.health));
  const health = HEALTH_ORDER.filter((key) => healthPresent.has(key) || key === filters.health).map((value) => ({ value, label: HEALTH_LABEL[value] }));
  const unregistered = rows.some((row) => row.saleRecord === false && !row.plannedView);
  const plannedPresent = new Set<string>(rows.flatMap((row) => (row.plannedView ? [row.plannedView.key] : [])));
  const plannedOptions = [...PLANNED_STATE_ORDER, 'unknown' as const, 'retired' as const].filter((key) => plannedPresent.has(key) || key === filters.planned).map((value) => ({ value, label: PLANNED_STATE_LABEL[value] }));
  if (unregistered || filters.stage === NOT_CAPACITY) stages.push({ value: NOT_CAPACITY, label: NOT_CAPACITY_LABEL });
  return (
    <div className="inventory-toolbar fleet-capacity-toolbar" data-testid="fleet-plugin-capacity-filter">
      <ServerSearch key={searchKey} search={filters.search} onSearch={(search) => onChange({ search })} />
      <FieldSelect aria-label="Filter by project" value={filters.project} onValueChange={(project) => onChange({ project })} none="All projects" options={projects} />
      <FieldSelect aria-label="Filter by pool" value={filters.pool} onValueChange={(pool) => onChange({ pool })} none="All pools" options={pools} />
      <FieldSelect aria-label="Filter by stage" value={filters.stage} onValueChange={(stage) => onChange({ stage })} none="All stages" options={stages} />
      <FieldSelect aria-label="Filter by health" value={filters.health} onValueChange={(health) => onChange({ health })} none="Any health" options={health} />
      {plannedOptions.length > 0 && <FieldSelect aria-label="Filter by planned slot" value={filters.planned ?? ""} onValueChange={(planned) => onChange({ planned })} none="All planned slots" options={plannedOptions} />}
      <PlannedCounts rows={rows} state={filters.planned ?? ""} onState={(planned) => onChange({ planned })} />
      {onClear && (
        <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link fleet-filter" onClick={onClear}>
          Clear filters
        </Button>
      )}
    </div>
  );
}

/** How many planned servers are outstanding, arrived or mismatched, in the order staff act on them; each count filters the table to its state. */
export function plannedCounts(rows: Pick<CapacityTableRow, 'plannedView'>[]): { key: PlannedStateKey; label: string; count: number }[] {
  return PLANNED_STATE_ORDER.map((key) => ({ key, label: PLANNED_STATE_LABEL[key], count: rows.filter((row) => row.plannedView?.key === key).length })).filter((entry) => entry.count > 0);
}

function PlannedCounts({ rows, state, onState }: { rows: CapacityTableRow[]; state: string; onState: (state: string) => void }) {
  const counts = plannedCounts(rows);
  if (!counts.length) return null;
  return (
    <span className="fleet-planned-counts" data-testid="fleet-plugin-planned-counts">
      {counts.map(({ key, label, count }) => (
        <Button key={key} type="secondary" theme={state === key ? 'solid' : 'outline'} size="small" htmlType="button" aria-pressed={state === key} data-state-key={key} onClick={() => onState(state === key ? '' : key)}>
          {label} {count}
        </Button>
      ))}
    </span>
  );
}
