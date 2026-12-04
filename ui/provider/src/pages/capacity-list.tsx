import { CreateCapacityDialog } from '../components/create-capacity-dialog';
import { DeleteDialog } from '../components/delete-dialog';
import { FleetPage } from '../components/fleet-page';
import { CapacitySummary, CapacityTable, CapacityToolbar, filterCapacities, type CapacityFilters, type CapacityTableRow, type ReservationMode } from '../components/capacity-table';
import { ReserveCapacityDialog } from '../components/reserve-capacity-dialog';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import { PLUGIN_ID, PROVIDER_PROJECT, useDeleteMachineCapacity, useMachineCapacities } from '../lib/api';
import { capacityState } from '../lib/capacity-state';
import { capacityLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { allocationRecords, reservationActions, useCapacityDevices, useProjectLabels, withBinding } from '../lib/reservation';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { useQuery } from '@tanstack/react-query';
import { useCallback, useMemo, useState } from 'react';
import { useSearchParams } from 'react-router';

const FILTER_KEYS = ['q', 'project', 'pool', 'state'] as const;

export default function CapacityList() {
  const { data: all, isLoading, error, refetch } = useMachineCapacities();
  // Filters live in the address, so a filtered view can be shared. Offerings
  // link here with the namespace and pool their selector names.
  const [params, setParams] = useSearchParams();
  const namespace = params.get('namespace') ?? undefined;
  const filters: CapacityFilters = { search: params.get('q') ?? '', project: params.get('project') ?? '', pool: params.get('pool') ?? '', state: params.get('state') ?? '' };
  const setFilters = useCallback(
    (next: Partial<CapacityFilters>) =>
      setParams(
        (previous) => {
          const result = new URLSearchParams(previous);
          for (const [key, value] of Object.entries(next)) {
            const param = key === 'search' ? 'q' : key;
            if (value) result.set(param, value);
            else result.delete(param);
          }
          return result;
        },
        { replace: true }
      ),
    [setParams]
  );
  const capacities = namespace ? all?.filter((c) => c.namespace === namespace) : all;
  const [deleting, setDeleting] = useState<CapacityTableRow>();
  const [reserving, setReserving] = useState<{ capacity: CapacityTableRow; mode: ReservationMode }>();
  // The Machine bound to each server comes from the provider's allocations.
  const allocations = useQuery({ queryKey: [PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], queryFn: allocationRecords, enabled: !!capacities?.length, refetchInterval: 10_000, retry: false });
  const bound = useMemo(() => capacities?.map((capacity) => withBinding(capacity, allocations.data)), [capacities, allocations.data]);
  // Rows are named by their Device and projects by their organization; until
  // those reads answer, or when they fail, rows keep resource names.
  const devices = useCapacityDevices(!!capacities?.some((capacity) => capacity.device && capacity.namespace === INVENTORY_NAMESPACE));
  const projectLabel = useProjectLabels(bound?.flatMap((capacity) => [capacity.reservedFor, capacity.machineProject]) ?? []);
  const rows = useMemo(
    () =>
      bound?.map((capacity): CapacityTableRow => {
        const state = capacityState(capacity, { projectLabel });
        return {
          ...capacity,
          label: capacityLabel(capacity, capacity.namespace === INVENTORY_NAMESPACE && capacity.device ? devices.get(capacity.device) : undefined),
          reservedForLabel: capacity.reservedFor && projectLabel(capacity.reservedFor),
          machineProjectLabel: capacity.machineProject && projectLabel(capacity.machineProject),
          state,
          reservation: reservationActions(capacity, state),
        };
      }),
    [bound, devices, projectLabel]
  );
  const shown = useMemo(() => rows && filterCapacities(rows, filters), [rows, filters.search, filters.project, filters.pool, filters.state]);
  const isEmpty = !isLoading && !error && (capacities?.length ?? 0) === 0;
  const deletion = useDeleteMachineCapacity();
  const startDelete = useCallback(
    (capacity: CapacityTableRow) => {
      deletion.reset();
      setDeleting(capacity);
    },
    [deletion.reset]
  );
  const startReserve = useCallback((capacity: CapacityTableRow, mode: ReservationMode) => setReserving({ capacity, mode }), []);
  const clear = () => setFilters({ search: '', project: '', pool: '', state: '', ...(namespace && { namespace: '' }) } as Partial<CapacityFilters>);
  const filtered = FILTER_KEYS.some((key) => params.get(key)) || !!namespace;

  return (
    <FleetPage live testId="fleet-plugin-capacity-list" actions={<CreateCapacityDialog onRegistered={() => void refetch()} />}>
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
            title={namespace ? 'No machine capacity in this pool' : 'No machine capacity yet'}
            subtitle={namespace ? undefined : 'Register a server for an offering to draw from.'}
            className="w-full"
          />
        </div>
      )}

      {!isLoading && !error && rows && rows.length > 0 && shown && (
        <>
          <CapacitySummary rows={rows} onPick={setFilters} />
          <CapacityToolbar rows={rows} filters={filters} projectLabel={projectLabel} onChange={setFilters} onClear={filtered ? clear : undefined} />
          <CapacityTable capacities={shown} onDelete={startDelete} onReserve={startReserve} />
        </>
      )}

      <ReserveCapacityDialog capacity={reserving?.capacity} mode={reserving?.mode} onClose={() => setReserving(undefined)} />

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
