import { CreateCapacityDialog } from '../components/create-capacity-dialog';
import { DeleteDialog } from '../components/delete-dialog';
import { FleetPage } from '../components/fleet-page';
import { CapacityTable, CapacityToolbar, filterCapacities, noDeviceLinkReason, type CapacityFilters, type CapacityTableRow } from '../components/capacity-table';
import { ResultNote, useResult } from '../components/result-note';
import { useServerActions } from '../components/server-actions';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import { PROVIDER_PROJECT, useDeleteMachineCapacity, useMachineCapacities, useMachineOfferings, useMachineProfiles, useOfferingAssignments } from '../lib/api';
import { capacityState } from '../lib/capacity-state';
import { discoveryCause } from '../lib/device-discovery';
import { capacityLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { useMachineAllocations, useProjectsMachines } from '../lib/machines';
import { existingMachine, machineTarget, stepProfile, type MachineTarget } from '../lib/reserved-machine';
import { reservationFix, stepOffering } from '../lib/reserved-offering';
import { capacityActions, useCapacityDevices, useProjectLabels, withBinding } from '../lib/reservation';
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
  const { result, show, clear: clearResult } = useResult();
  // Reserve, Edit, Release, Take back and Deliver a machine: the same menu and dialogs as a project's Machines and a Machine's page.
  const server = useServerActions({ show, clear: clearResult });
  // The Machine bound to each server comes from the provider's allocations.
  const allocations = useMachineAllocations(!!capacities?.length);
  const offerings = useMachineOfferings();
  const assignments = useOfferingAssignments();
  const profiles = useMachineProfiles();
  const bound = useMemo(() => capacities?.map((capacity) => withBinding(capacity, allocations.data)), [capacities, allocations.data]);
  // Rows are named by their Device and projects by their organization; until
  // those reads answer, or when they fail, rows keep resource names.
  const devicesRead = useCapacityDevices(!!capacities?.some((capacity) => capacity.device && capacity.namespace === INVENTORY_NAMESPACE));
  const devices = devicesRead.devices;
  const projectLabel = useProjectLabels(bound?.flatMap((capacity) => [capacity.reservedFor, capacity.machineProject]) ?? []);
  // A reserved server with no Machine bound offers Deliver a machine unless its
  // project already has one waiting on the class: those projects' Machines are read.
  const unbound = useMemo(() => [...new Set((bound ?? []).filter((c) => c.reservedFor && !c.machine && !c.bindingUnknown).map((c) => c.reservedFor!))], [bound]);
  const projectMachines = useProjectsMachines(allocations.data ? unbound : []);
  const rows = useMemo(
    () =>
      bound?.map((capacity): CapacityTableRow => {
        const device = capacity.namespace === INVENTORY_NAMESPACE && capacity.device ? devices.get(capacity.device) : undefined;
        const state = capacityState(capacity, { projectLabel, discovery: device && discoveryCause(device) });
        const noLink = noDeviceLinkReason(capacity, devicesRead.loaded ? !!device : undefined);
        const label = capacityLabel(capacity, device);
        const fix = capacity.reservedFor ? reservationFix(capacity, capacity.reservedFor, offerings.data, assignments.data, profiles.data) : undefined;
        const fixOffering = fix && stepOffering(fix);
        const fixProfile = fix && stepProfile(fix, profiles.data, capacity.hardware);
        return {
          ...capacity,
          label,
          reservedForLabel: capacity.reservedFor && projectLabel(capacity.reservedFor),
          machineProjectLabel: capacity.machineProject && projectLabel(capacity.machineProject),
          state,
          actions: capacityActions(capacity, state),
          fix,
          deviceLink: noLink ? { linked: false, reason: noLink } : { linked: true },
          machineTarget: allocations.data ? withoutMachine(machineTarget({ ...capacity, label }, offerings.data, profiles.data), projectMachines, bound, allocations.data, offerings.data) : undefined,
          usableTarget: capacity.reservedFor && capacity.location && fixOffering && fixProfile ? { project: capacity.reservedFor, capacity, label, offering: fixOffering, profile: fixProfile, location: capacity.location } : undefined,
        };
      }),
    [bound, devices, devicesRead.loaded, projectLabel, offerings.data, assignments.data, profiles.data, projectMachines, allocations.data]
  );
  const shown = useMemo(() => rows && filterCapacities(rows, filters), [rows, filters.search, filters.project, filters.pool, filters.state]);
  const isEmpty = !isLoading && !error && (capacities?.length ?? 0) === 0;
  const deletion = useDeleteMachineCapacity();
  const startDelete = useCallback(
    (capacity: CapacityTableRow) => {
      deletion.reset();
      clearResult();
      setDeleting(capacity);
    },
    [deletion.reset, clearResult]
  );
  // Clear remounts the search box, so it drops any text not yet applied.
  const [clears, setClears] = useState(0);
  const clear = () => { setClears((count) => count + 1); setFilters({ search: '', project: '', pool: '', state: '', ...(namespace && { namespace: '' }) } as Partial<CapacityFilters>); };
  const filtered = FILTER_KEYS.some((key) => params.get(key)) || !!namespace;

  return (
    <FleetPage title="Servers" testId="fleet-plugin-capacity-list" actions={<CreateCapacityDialog onRegistered={() => { show('Registered. The server is not for sale until it is put up for sale.'); void refetch(); }} />}>
      {isLoading && <LoadingState />}

      {!isLoading && error && (
        <ErrorOrRestrictedState
          error={error}
          restrictedMessage={`You don't have permission to view servers in ${PROVIDER_PROJECT}.`}
          onRetry={() => void refetch()}
        />
      )}

      <ResultNote result={result} onDismiss={clearResult} />

      {isEmpty && (
        // One line; Register server, beside the heading above, is the action.
        <p className="fleet-empty-line" data-testid="fleet-plugin-capacity-empty">{namespace ? 'No servers in this pool' : 'No servers registered yet'}</p>
      )}

      {!isLoading && !error && rows && rows.length > 0 && shown && (
        <>
          <CapacityToolbar searchKey={clears} rows={rows} filters={filters} projectLabel={projectLabel} onChange={setFilters} onClear={filtered ? clear : undefined} />
          <CapacityTable capacities={shown} onDelete={startDelete} onReserve={server.startReserve} onClear={filtered ? clear : undefined} onResult={show} onCreateMachine={server.startCreate} onSetLocation={server.startSetLocation} />
        </>
      )}

      {server.dialogs}

      <DeleteDialog
        name={deleting?.name}
        label={deleting?.label}
        resource="server registration"
        warning="The server stops being sellable; its Device stays in inventory."
        pending={deletion.isPending}
        error={deletion.error}
        onConfirm={() =>
          deleting && deletion.mutate(deleting, { onSuccess: () => { show(`Deleted the registration for ${deleting.label}.`); setDeleting(undefined); } })
        }
        onOpenChange={(open) => !open && setDeleting(undefined)}
      />
    </FleetPage>
  );
}

/**
 * The target, unless the project's Machines show one already waiting on the
 * class for it. Until they are read nothing is offered; when they cannot be
 * read the action stays, and its dialog says why it cannot run.
 */
function withoutMachine(
  target: MachineTarget | undefined,
  machines: ReturnType<typeof useProjectsMachines>,
  capacities: Parameters<typeof existingMachine>[0]['capacities'],
  allocations: Parameters<typeof existingMachine>[0]['allocations'],
  offerings: Parameters<typeof machineTarget>[1]
): MachineTarget | undefined {
  if (!target) return undefined;
  const read = machines.get(target.project);
  if (!read) return undefined;
  if (read.error) return target;
  const offering = offerings?.find((o) => o.name === target.offering);
  if (!offering) return undefined;
  const capacity = capacities.find((c) => c.name === target.capacity.name && c.namespace === target.capacity.namespace);
  if (!capacity) return undefined;
  return existingMachine({ capacity, project: target.project, offering, machines: read.machines ?? [], capacities, allocations }) ? undefined : target;
}
