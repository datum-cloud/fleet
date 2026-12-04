import { Button } from '@datum-cloud/datum-ui/button';
import { DeleteButton } from './delete-dialog';
import { SEARCH_MIN_ROWS } from './fleet-page';
import { inventoryHref } from './inventory-location';
import { collidingLabels, distinctLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { machineHref, projectHref } from '../lib/links';
import { capacityState, type CapacityRow, type CapacityState, type ConditionSummary, type MachineCapacity } from '../types';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { useMemo } from 'react';
import { Link, useParams } from 'react-router';

// A row as the table shows it. When another row shares its label, the row's
// resource name follows the label in the Name cell and in the row's action
// names, so rows that read alike stay distinct without hovering.
interface ShownRow extends CapacityRow {
  /** The label, or "label · resource name" when the label repeats. */
  shown: string;
}

type CapacityColumn = ColumnDef<DataTableFeatures, ShownRow, unknown>;

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

const STATE_LABEL: Record<CapacityState, string> = {
  Available: 'Available', Allocated: 'Allocated', Disabled: 'Disabled', Unhealthy: 'Unhealthy', Unavailable: 'Unavailable', Unknown: '?',
};

// Red is a fault, amber is "check this"; ordinary states carry no colour.
const STATE_ATTENTION: Partial<Record<CapacityState, 'conflict' | 'unavailable'>> = {
  Unhealthy: 'conflict', Unavailable: 'unavailable', Unknown: 'unavailable',
};

const condition = (type: string, summary: ConditionSummary) => `${type} ${summary.state}${summary.reason ? ` (${summary.reason})` : ''}`;

export function CapacityStateCell({ capacity }: { capacity: MachineCapacity }) {
  const state = capacityState(capacity);
  const reasons = [condition('Prepared', capacity.prepared), condition('Healthy', capacity.healthy), condition('Available', capacity.available)].join(' · ');
  const label = STATE_LABEL[state];
  return (
    <Tooltip message={reasons}>
      <span className="fleet-state" data-attention={STATE_ATTENTION[state]} aria-label={`${state === 'Unknown' ? 'Unknown' : label}: ${reasons}`}>{label}</span>
    </Tooltip>
  );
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

// Search matches what the row shows as well as the resource names behind it.
function matchesSearch(capacity: ShownRow, search: string): boolean {
  const needle = search.trim().toLowerCase();
  if (!needle) return true;
  return [
    capacity.label, capacity.name, capacity.device, capacity.pool, capacity.reservedForLabel, capacity.reservedFor,
    capacity.machine, capacity.machineProjectLabel, capacity.machineProject, capacity.allocationPolicy, STATE_LABEL[capacityState(capacity)],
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
  { id: 'state', header: 'State', cell: ({ row }) => <CapacityStateCell capacity={row.original} /> },
  { id: 'reservedFor', header: 'Reserved for', cell: ({ row }) => <ProjectCell project={row.original.reservedFor} label={row.original.reservedForLabel} /> },
  { id: 'machine', header: 'Machine', cell: ({ row }) => <MachineCell capacity={row.original} /> },
  { id: 'pool', header: 'Pool', cell: ({ row }) => <Muted>{row.original.pool ?? '—'}</Muted> },
  {
    id: 'allocationPolicy',
    header: 'Allocation',
    cell: ({ row }) => <Muted>{row.original.allocationPolicy}</Muted>,
  },
  { id: 'cpu', header: 'CPU', cell: ({ row }) => <Muted>{row.original.cpu ?? '—'}</Muted> },
  { id: 'memory', header: 'Memory', cell: ({ row }) => <Muted>{row.original.memory ?? '—'}</Muted> },
];

export function CapacityTable({
  capacities,
  onDelete,
  onReserve,
}: {
  capacities: CapacityRow[];
  onDelete: (capacity: CapacityRow) => void;
  onReserve?: (capacity: CapacityRow) => void;
}) {
  const rows = useMemo<ShownRow[]>(() => {
    const colliding = collidingLabels(capacities.map((capacity) => capacity.label));
    return capacities.map((capacity) => ({ ...capacity, shown: distinctLabel(capacity.label, capacity.name, colliding) }));
  }, [capacities]);
  const withActions = useMemo<CapacityColumn[]>(
    () => [
      ...columns,
      {
        id: 'actions',
        header: '',
        cell: ({ row }) => (
          <div className="flex items-center justify-end gap-3">
            {onReserve && (
              <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" aria-label={`Reserve ${row.original.shown} for a project`} onClick={() => onReserve(row.original)}>
                Reserve
              </Button>
            )}
            {row.original.registrationProtected ? <Muted>Retained registration</Muted> : <DeleteButton name={row.original.shown} onClick={() => onDelete(row.original)} />}
          </div>
        ),
      },
    ],
    [onDelete, onReserve]
  );

  return (
    <DataTable.Client
      data={rows}
      columns={withActions}
      getRowId={(capacity) => `${capacity.namespace ?? ''}/${capacity.name}`}
      defaultSort={[{ id: 'name', desc: false }]}
      searchFn={matchesSearch}
      className="space-y-6">
      {capacities.length >= SEARCH_MIN_ROWS && <DataTable.Search placeholder="Search machine capacity" className="w-full sm:max-w-xs" />}
      <div className="fleet-table overflow-hidden rounded-lg border" data-testid="fleet-plugin-capacity-table">
        <DataTable.Content
          emptyMessage={
            <Text as="p" textColor="muted" className="py-8 text-center">
              Nothing matches your search.
            </Text>
          }
        />
      </div>
    </DataTable.Client>
  );
}
