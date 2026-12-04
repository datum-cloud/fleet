import { CreateCapacityDialog } from '../components/create-capacity-dialog';
import { DeleteDialog } from '../components/delete-dialog';
import { FleetPage } from '../components/fleet-page';
import { CapacityTable } from '../components/capacity-table';
import { ReserveCapacityDialog } from '../components/reserve-capacity-dialog';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import { PLUGIN_ID, PROVIDER_PROJECT, useDeleteMachineCapacity, useMachineCapacities } from '../lib/api';
import { capacityLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { allocationRecords, useCapacityDevices, useProjectLabels, withBinding } from '../lib/reservation';
import type { CapacityRow } from '../types';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { useQuery } from '@tanstack/react-query';
import { useCallback, useMemo, useState } from 'react';
import { Link, useSearchParams } from 'react-router';

export default function CapacityList() {
  const { data: all, isLoading, error, refetch } = useMachineCapacities();
  // Offerings link here with the namespace and pool their selector names.
  const [params] = useSearchParams();
  const pool = params.get('pool') ?? undefined;
  const namespace = params.get('namespace') ?? undefined;
  const capacities = pool || namespace ? all?.filter((c) => (!pool || c.pool === pool) && (!namespace || c.namespace === namespace)) : all;
  const isEmpty = !isLoading && !error && (capacities?.length ?? 0) === 0;
  const [deleting, setDeleting] = useState<CapacityRow>();
  const [reserving, setReserving] = useState<CapacityRow>();
  // The Machine bound to each server comes from the provider's allocations.
  const allocations = useQuery({ queryKey: [PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], queryFn: allocationRecords, enabled: !!capacities?.length, refetchInterval: 10_000, retry: false });
  const bound = useMemo(() => capacities?.map((capacity) => withBinding(capacity, allocations.data)), [capacities, allocations.data]);
  // Rows are named by their Device and projects by their organization; until
  // those reads answer, or when they fail, rows keep resource names.
  const devices = useCapacityDevices(!!capacities?.some((capacity) => capacity.device && capacity.namespace === INVENTORY_NAMESPACE));
  const projectLabel = useProjectLabels(bound?.flatMap((capacity) => [capacity.reservedFor, capacity.machineProject]) ?? []);
  const rows = useMemo(
    () =>
      bound?.map((capacity): CapacityRow => ({
        ...capacity,
        label: capacityLabel(capacity, capacity.namespace === INVENTORY_NAMESPACE && capacity.device ? devices.get(capacity.device) : undefined),
        reservedForLabel: capacity.reservedFor && projectLabel(capacity.reservedFor),
        machineProjectLabel: capacity.machineProject && projectLabel(capacity.machineProject),
      })),
    [bound, devices, projectLabel]
  );
  const deletion = useDeleteMachineCapacity();
  const startDelete = useCallback(
    (capacity: CapacityRow) => {
      deletion.reset();
      setDeleting(capacity);
    },
    [deletion.reset]
  );

  return (
    <FleetPage live testId="fleet-plugin-capacity-list" actions={<CreateCapacityDialog onRegistered={() => void refetch()} />}>
      {(pool || namespace) && (
        <p className="fleet-filter" data-testid="fleet-plugin-capacity-filter">
          <span title={namespace && `MachineCapacities in ${namespace}`}>Pool {pool ?? 'any'}</span>
          <Link className="fleet-link" to="?">Show all</Link>
        </p>
      )}

      {isLoading && <LoadingState />}

      {!isLoading && error && (
        <ErrorOrRestrictedState
          error={error}
          restrictedMessage={`You don't have permission to view machine capacity in ${PROVIDER_PROJECT}.`}
          onRetry={() => void refetch()}
        />
      )}

      {isEmpty && (
        <div data-testid="fleet-plugin-capacity-empty">
          <EmptyContent
            title={pool || namespace ? 'No machine capacity in this pool' : 'No machine capacity yet'}
            subtitle={pool || namespace ? undefined : 'Add machine capacity for an offering to draw from.'}
            className="w-full"
          />
        </div>
      )}

      {!isLoading && !error && rows && rows.length > 0 && (
        <CapacityTable capacities={rows} onDelete={startDelete} onReserve={setReserving} />
      )}

      <ReserveCapacityDialog capacity={reserving} onClose={() => setReserving(undefined)} />

      <DeleteDialog
        name={deleting?.name}
        label={deleting?.label}
        resource="machine capacity"
        warning={`Deletion in ${deleting?.namespace ?? 'its namespace'} is subject to server lifecycle fences. The production registration authority rejects deletion. Never use deletion to roll back an uncertain registration.`}
        pending={deletion.isPending}
        error={deletion.error}
        onConfirm={() =>
          deleting && deletion.mutate(deleting, { onSuccess: () => setDeleting(undefined) })
        }
        onOpenChange={(open) => !open && setDeleting(undefined)}
      />
    </FleetPage>
  );
}
