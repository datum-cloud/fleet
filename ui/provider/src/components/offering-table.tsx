import { Button } from '@datum-cloud/datum-ui/button';
import { DeleteButton } from './delete-dialog';
import { SEARCH_MIN_ROWS } from './fleet-page';
import { collidingLabels, distinctLabel } from '../lib/display-names';
import { accessLabel, freeLabel, offeringFit, offeringPoolCounts, offeringProfilesLabel } from '../lib/offerings';
import { selectsBeyondPool, type MachineCapacity, type MachineOffering, type MachineProfile } from '../types';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { useMemo } from 'react';
import { Link, useParams } from 'react-router';

/** An offering as the table shows it: its label, with the resource name after it when another offering reads the same. */
export interface ShownOffering extends MachineOffering {
  shown: string;
}

type OfferingColumn = ColumnDef<DataTableFeatures, ShownOffering, unknown>;

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

/** The capacity list, or "unknown" when it could not be read. */
export type OfferingCapacities = MachineCapacity[] | 'unknown' | undefined;

export function shownOfferings(offerings: MachineOffering[]): ShownOffering[] {
  const colliding = collidingLabels(offerings.map((o) => o.label));
  return offerings.map((o) => ({ ...o, shown: distinctLabel(o.label, o.name, colliding) }));
}

// The label, with the resource name as the tooltip when they differ.
function NameCell({ offering }: { offering: ShownOffering }) {
  return (
    <Tooltip message={offering.name} hidden={offering.label === offering.name}>
      <span><Text weight="medium">{offering.shown}</Text></span>
    </Tooltip>
  );
}

/** Profile specs by name, which a server must fit to count as free for an offering. */
export type ProfileSpecs = Map<string, MachineProfile['spec']> | undefined;

// The pool the offering selects, with "n free · r reserved of m" from live
// capacity, counted by the allocator's rule for the offering's profiles,
// linked to the Capacity tab filtered to that pool. Amber when nothing in
// the pool is free, "?" when capacity cannot be read.
function PoolCell({ offering, capacities, profiles, bindingError }: { offering: MachineOffering; capacities: OfferingCapacities; profiles: ProfileSpecs; bindingError?: string }) {
  const { slug } = useParams();
  const { capacityNamespace: namespace, capacityPool: pool } = offering;
  if (!pool || !namespace) {
    return selectsBeyondPool(offering) ? (
      <Tooltip message={JSON.stringify(offering.selector)}>
        <span><Muted>Selector</Muted></span>
      </Tooltip>
    ) : (
      <Muted>—</Muted>
    );
  }
  // The offering's whole selector picks the servers, as the Machines tab counts them.
  const counts = Array.isArray(capacities) ? offeringPoolCounts(offering, capacities, { fits: offeringFit(offering, profiles) }) : undefined;
  const text = capacities === 'unknown' ? '?' : counts ? freeLabel(counts) : undefined;
  const narrowed = selectsBeyondPool(offering) ? ' that its selector selects' : '';
  const title = capacities === 'unknown'
    ? `Capacity in ${namespace} could not be read`
    : counts?.unknown && !counts.free
      ? `Free servers cannot be counted: allocations could not be read (${bindingError ?? 'more than one names a server'}). ${counts.total} in ${pool}${narrowed}.`
      : counts ? `${counts.free} free, ${counts.reserved} reserved for one project, of ${counts.total} in ${pool}${narrowed} (${namespace})` : undefined;
  const attention = capacities === 'unknown' || (counts && (counts.free === 0 || counts.unknown > 0)) ? 'unavailable' : undefined;
  return (
    <Tooltip message={title} hidden={!title}>
      <Link className="fleet-link" to={`/plugins/${slug}?${new URLSearchParams({ namespace, pool })}`} aria-label={title ? `${pool}: ${title}` : pool}>
        {pool}{text && <> · <span className="fleet-state" data-attention={attention}>{text}</span></>}
      </Link>
    </Tooltip>
  );
}

function matchesSearch(offering: ShownOffering, search: string): boolean {
  const needle = search.trim().toLowerCase();
  if (!needle) return true;
  return [offering.shown, offering.name, offering.capacityPool, ...offering.allowedProfiles]
    .filter(Boolean)
    .join(' ')
    .toLowerCase()
    .includes(needle);
}

const columnsFor = (capacities: OfferingCapacities, profiles: ProfileSpecs, bindingError?: string): OfferingColumn[] => [
  { id: 'name', accessorKey: 'shown', header: 'Name', cell: ({ row }) => <NameCell offering={row.original} /> },
  { id: 'capacity', header: 'Capacity', cell: ({ row }) => <PoolCell offering={row.original} capacities={capacities} profiles={profiles} bindingError={bindingError} /> },
  { id: 'profiles', header: 'Profiles', cell: ({ row }) => <Muted>{offeringProfilesLabel(row.original)}</Muted> },
  { id: 'access', header: 'Access', cell: ({ row }) => <Muted>{accessLabel(row.original)}</Muted> },
];

export function OfferingTable({
  offerings,
  capacities,
  profiles,
  bindingError,
  onAssign,
  onEdit,
  onDelete,
}: {
  offerings: ShownOffering[];
  capacities: OfferingCapacities;
  profiles?: ProfileSpecs;
  /** Why allocations could not be read, when they could not. */
  bindingError?: string;
  onAssign: (offering: ShownOffering) => void;
  onEdit: (offering: ShownOffering) => void;
  onDelete: (offering: ShownOffering) => void;
}) {
  const columns = useMemo<OfferingColumn[]>(
    () => [
      ...columnsFor(capacities, profiles, bindingError),
      {
        id: 'actions',
        header: '',
        cell: ({ row }) => (
          <div className="flex items-center justify-end gap-3">
            <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" aria-label={`Assign ${row.original.shown}`} onClick={() => onAssign(row.original)}>
              Assign
            </Button>
            <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" aria-label={`Edit ${row.original.shown}`} onClick={() => onEdit(row.original)}>
              Edit
            </Button>
            <DeleteButton name={row.original.shown} onClick={() => onDelete(row.original)} />
          </div>
        ),
      },
    ],
    [capacities, profiles, bindingError, onAssign, onEdit, onDelete]
  );

  return (
    <DataTable.Client
      data={offerings}
      columns={columns}
      getRowId={(offering) => offering.name}
      defaultSort={[{ id: 'name', desc: false }]}
      searchFn={matchesSearch}
      className="space-y-6">
      {offerings.length >= SEARCH_MIN_ROWS && <DataTable.Search placeholder="Search offerings" className="w-full sm:max-w-xs" />}
      <div className="fleet-table overflow-hidden rounded-lg border" data-testid="fleet-plugin-offering-table">
        <DataTable.Content
          emptyMessage={
            <Text as="p" textColor="muted" className="py-8 text-center">
              No offerings match your search.
            </Text>
          }
        />
      </div>
    </DataTable.Client>
  );
}
