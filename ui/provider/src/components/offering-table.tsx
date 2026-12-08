import { Button } from '@datum-cloud/datum-ui/button';
import { ScrollFrame } from './scroll-fade';
import { DeleteButton } from './delete-dialog';
import { SEARCH_MIN_ROWS } from './fleet-page';
import { StatePopover } from './state-popover';
import { collidingLabels, distinctLabel } from '../lib/display-names';
import { projectHref } from '../lib/links';
import { accessLabel, freeLabel, offeringFit, offeringPoolCounts, offeringProfilesLabel, reservationHolders } from '../lib/offerings';
import { useProjectLabels } from '../lib/reservation';
import { selectsBeyondPool, type MachineCapacity, type MachineOffering, type MachineProfile } from '../types';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { createContext, useContext, useMemo } from 'react';
import { Link, useParams } from 'react-router';
import './capacity.css';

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

// The label, with the resource name as the tooltip when they differ. A
// reserved-only offering carries a Reservation marker whose popover says what
// that means and lists the projects that hold it through reservations.
// Project labels arrive after the table renders; a context keeps the cells, and an open popover, in place when they do.
const ProjectLabels = createContext<(name: string) => string>((name) => name);

function NameCell({ offering, capacities }: { offering: ShownOffering; capacities: OfferingCapacities }) {
  const projectLabel = useContext(ProjectLabels);
  return (
    <span className="fleet-offering-name">
      <Tooltip message={offering.name} hidden={offering.label === offering.name}>
        <span><Text weight="medium">{offering.shown}</Text></span>
      </Tooltip>
      {offering.reservedOnly && <ReservedOnlyMark offering={offering} capacities={capacities} projectLabel={projectLabel} />}
    </span>
  );
}

/**
 * The "Reservation" marker of a reserved-only offering, which the Reserve
 * dialog creates for a pool: what it is, who holds it now, each linked to its
 * project view, and, while anyone does, that it cannot be deleted here.
 */
export function ReservedOnlyMark({ offering, capacities, projectLabel }: { offering: MachineOffering; capacities: OfferingCapacities; projectLabel: (name: string) => string }) {
  const { slug } = useParams();
  const holders = Array.isArray(capacities) ? reservationHolders(offering, capacities) : undefined;
  const sold = `Sold only with a reservation: a project with a server in ${offering.capacityPool ?? 'its pool'} reserved for it creates Machines from ${offering.name}.`;
  const reason = holders?.length ? `${sold} Reservations depend on it, so it cannot be deleted here.` : sold;
  return (
    <StatePopover
      label="Reservation"
      reason={reason}
      extra={
        <div data-testid="fleet-plugin-offering-holders">
          {!holders ? (
            <Text as="p" textColor="muted">{capacities === 'unknown' ? 'Capacity could not be read.' : 'Reading capacity…'}</Text>
          ) : holders.length === 0 ? (
            <Text as="p" textColor="muted">No server is reserved yet.</Text>
          ) : (
            <ul className="fleet-offering-holders" aria-label="Held by">
              {holders.map(({ project, servers }) => (
                <li key={project}>
                  <Link className="fleet-link" to={projectHref(`/plugins/${slug}`, project)}>{projectLabel(project)}</Link>
                  <Text textColor="muted"> · {servers} {servers === 1 ? 'server' : 'servers'}</Text>
                </li>
              ))}
            </ul>
          )}
        </div>
      }
      testId="fleet-plugin-offering-reserved-only"
    />
  );
}

/**
 * Whether Delete is offered: always for an ordinary offering; for a
 * reserved-only one only once capacity is read and no server is reserved
 * through it.
 */
export function offeringDeletable(offering: MachineOffering, capacities: OfferingCapacities): boolean {
  if (!offering.reservedOnly) return true;
  return Array.isArray(capacities) && reservationHolders(offering, capacities).length === 0;
}

/** Profile specs by name, which a server must fit to count as free for an offering. */
export type ProfileSpecs = Map<string, MachineProfile['spec']> | undefined;

// The pool the offering selects, with "n free · r reserved of m" from live
// capacity, counted by the allocator's rule for the offering's profiles,
// linked to the Servers page filtered to that pool. Amber when nothing in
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
  if (offering.reservedOnly) return <ReservedPoolCell offering={offering} pool={pool} namespace={namespace} capacities={capacities} />;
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

// A reserved-only offering sells no server freely: its pool with how many
// servers are reserved and for how many projects.
function ReservedPoolCell({ offering, pool, namespace, capacities }: { offering: MachineOffering; pool: string; namespace: string; capacities: OfferingCapacities }) {
  const { slug } = useParams();
  const holders = Array.isArray(capacities) ? reservationHolders(offering, capacities) : undefined;
  const servers = holders?.reduce((sum, holder) => sum + holder.servers, 0);
  const text = capacities === 'unknown' ? '?' : holders ? `${servers} reserved` : undefined;
  const title = capacities === 'unknown'
    ? `Capacity in ${namespace} could not be read`
    : holders ? `${servers} of the servers in ${pool} (${namespace}) reserved for ${holders.length} ${holders.length === 1 ? 'project' : 'projects'}` : undefined;
  return (
    <Tooltip message={title} hidden={!title}>
      <Link className="fleet-link" to={`/plugins/${slug}?${new URLSearchParams({ namespace, pool })}`} aria-label={title ? `${pool}: ${title}` : pool}>
        {pool}{text && <> · <span className="fleet-state" data-attention={capacities === 'unknown' ? 'unavailable' : undefined}>{text}</span></>}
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
  { id: 'name', accessorKey: 'shown', header: 'Name', cell: ({ row }) => <NameCell offering={row.original} capacities={capacities} /> },
  { id: 'capacity', header: 'Capacity', cell: ({ row }) => <PoolCell offering={row.original} capacities={capacities} profiles={profiles} bindingError={bindingError} /> },
  { id: 'profiles', header: 'Hardware profiles', cell: ({ row }) => <Muted>{offeringProfilesLabel(row.original)}</Muted> },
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
  // Labels for the projects that hold reserved-only offerings, read once each.
  const projectLabel = useProjectLabels(
    offerings.some((o) => o.reservedOnly) && Array.isArray(capacities) ? offerings.flatMap((o) => reservationHolders(o, capacities).map((h) => h.project)) : []
  );
  const columns = useMemo<OfferingColumn[]>(
    () => [
      ...columnsFor(capacities, profiles, bindingError),
      {
        id: 'actions',
        header: '',
        cell: ({ row }) => (
          <div className="fleet-offering-actions">
            <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" aria-label={`Grant access to ${row.original.shown}`} onClick={() => onAssign(row.original)}>
              Grant access
            </Button>
            <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" aria-label={`Edit ${row.original.shown}`} onClick={() => onEdit(row.original)}>
              Edit
            </Button>
            {/* While reservations depend on a reserved-only offering it is not deleted; its marker says so. */}
            {offeringDeletable(row.original, capacities) && <DeleteButton name={row.original.shown} onClick={() => onDelete(row.original)} />}
          </div>
        ),
      },
    ],
    [capacities, profiles, bindingError, onAssign, onEdit, onDelete]
  );

  return (
    <ProjectLabels.Provider value={projectLabel}>
    <DataTable.Client
      data={offerings}
      columns={columns}
      getRowId={(offering) => offering.name}
      defaultSort={[{ id: 'name', desc: false }]}
      searchFn={matchesSearch}
      className="space-y-6">
      {offerings.length >= SEARCH_MIN_ROWS && <DataTable.Search placeholder="Search offerings" className="w-full sm:max-w-xs" />}
      <ScrollFrame className="fleet-table overflow-hidden rounded-lg border" data-testid="fleet-plugin-offering-table">
        <DataTable.Content
          emptyMessage={
            <Text as="p" textColor="muted" className="py-8 text-center">
              No offerings match your search.
            </Text>
          }
        />
      </ScrollFrame>
    </DataTable.Client>
    </ProjectLabels.Provider>
  );
}
