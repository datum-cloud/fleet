import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { CreateCapacityDialog } from '../components/create-capacity-dialog';
import { DeleteDialog } from '../components/delete-dialog';
import { FleetPage } from '../components/fleet-page';
import { CapacityTable, CapacityToolbar, filterCapacities, NOT_CAPACITY_LABEL, noDeviceLinkReason, type CapacityFilters, type CapacityTableRow } from '../components/capacity-table';
import { ResultNote, useResult } from '../components/result-note';
import { useServerActions } from '../components/server-actions';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import { PROVIDER_PROJECT, useDeleteMachineCapacity, useMachineCapacities, useMachineOfferings, useMachineProfiles, useOfferingAssignments } from '../lib/api';
import { notCapacity, registrationSteps } from '../lib/device-capacity';
import { capacityLabel, displayLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { useMachineAllocations, useProjectsMachines } from '../lib/machines';
import { existingMachine, machineTarget, stepProfile, type MachineTarget } from '../lib/reserved-machine';
import { reservationFix, stepOffering } from '../lib/reserved-offering';
import { capacityActions, useCapacityDevices, useProjectLabels, withBinding } from '../lib/reservation';
import { joinServers } from '../lib/server-list';
import { indexServerStatuses, missingFrom, serverState, summaryForCapacity, summaryForDevice, useServerStatuses, useSummaryClock, type MissingSummary, type RawServerStatus } from '../lib/server-status';
import type { Device } from '../../../shared/fleet-api';
import { useCallback, useMemo, useState } from 'react';
import { useSearchParams } from 'react-router';

const FILTER_KEYS = ['q', 'project', 'pool', 'stage', 'health', 'server'] as const;

export default function CapacityList() {
  const { data: all, isLoading, error, refetch } = useMachineCapacities();
  // Filters live in the address, so a filtered view can be shared. Offerings
  // link here with the namespace and pool their selector names.
  const [params, setParams] = useSearchParams();
  const namespace = params.get('namespace') ?? undefined;
  const filters: CapacityFilters = { search: params.get('q') ?? '', project: params.get('project') ?? '', pool: params.get('pool') ?? '', stage: params.get('stage') ?? '', health: params.get('health') ?? '', server: params.get('server') ?? '' };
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
  // Each server's stage, health, reason and next step are Fleet's summary, read as written.
  const summaries = useServerStatuses(!!capacities);
  const summaryIndex = useMemo(() => indexServerStatuses(summaries.data), [summaries.data]);
  const missing = missingFrom(summaries);
  const now = useSummaryClock();
  // One row per physical server: the Devices that are servers, each joined to
  // its sale record, then sale records no listed Device backs. Rows are named
  // by their Device and projects by their organization; until those reads
  // answer, or when they fail, rows keep resource names and only sale records
  // are listed. A pool or namespace view lists sale records alone.
  const devicesRead = useCapacityDevices(!!capacities);
  const devices = devicesRead.devices;
  const serverDevices = namespace ? undefined : devicesRead.list;
  const projectLabel = useProjectLabels(bound?.flatMap((capacity) => [capacity.reservedFor, capacity.machineProject]) ?? []);
  // A reserved server with no Machine bound offers Deliver a machine unless its
  // project already has one waiting on the class: those projects' Machines are read.
  const unbound = useMemo(() => [...new Set((bound ?? []).filter((c) => c.reservedFor && !c.machine && !c.bindingUnknown).map((c) => c.reservedFor!))], [bound]);
  const projectMachines = useProjectsMachines(allocations.data ? unbound : []);
  const rows = useMemo(
    () =>
      bound && joinServers(bound, serverDevices).map(({ device: listed, capacity }): CapacityTableRow => {
        // A Device's summary is named after it; Fleet reports more than one sale record for it there too.
        const summary = (listed && summaryForDevice(summaryIndex, listed)) || (capacity && summaryForCapacity(summaryIndex, capacity));
        if (!capacity) return unregisteredRow(listed!, serverDevices ?? [], summary, missing, projectLabel, now);
        const device = listed ?? (capacity.namespace === INVENTORY_NAMESPACE && capacity.device ? devices.get(capacity.device) : undefined);
        const state = serverState(summary, { missing, projectLabel, now });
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
    [bound, serverDevices, devices, devicesRead.loaded, projectLabel, offerings.data, assignments.data, profiles.data, projectMachines, allocations.data, summaryIndex, missing, now]
  );
  const shown = useMemo(() => rows && filterCapacities(rows, filters), [rows, filters.search, filters.project, filters.pool, filters.stage, filters.health, filters.server]);
  const isEmpty = !isLoading && !error && !!rows && rows.length === 0 && (!!namespace || devicesRead.loaded || devicesRead.failed);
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
  const clear = () => { setClears((count) => count + 1); setFilters({ search: '', project: '', pool: '', stage: '', health: '', server: '', ...(namespace && { namespace: '' }) } as Partial<CapacityFilters>); };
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

      {!isLoading && !error && !namespace && devicesRead.failed && (
        <Alert variant="warning" data-testid="fleet-plugin-capacity-devices-unread">
          <AlertDescription>Devices could not be read, so servers without a sale record are not listed.</AlertDescription>
        </Alert>
      )}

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
 * A server Device with no sale record: named by its Device, with the Devices
 * list's own badge ("No sale record") and what stands between it and
 * registration, its stage from Fleet's summary when one was written, and no
 * row action until it is registered.
 */
function unregisteredRow(device: Device, listed: Device[], summary: RawServerStatus | undefined, missing: MissingSummary, projectLabel: (project: string) => string, now: number): CapacityTableRow {
  const usage = notCapacity(registrationSteps(device, listed));
  const unknown = { state: 'Unknown' as const };
  const state = serverState(summary, { missing, projectLabel, now });
  return {
    name: device.metadata.name,
    namespace: device.metadata.namespace,
    device: device.metadata.name,
    allocationPolicy: 'Disabled',
    labels: {},
    prepared: unknown,
    healthy: unknown,
    available: unknown,
    label: displayLabel(device),
    saleRecord: false,
    state: { ...state, label: NOT_CAPACITY_LABEL, tone: 'neutral', reason: usage.reason ?? usage.label, next: usage.next, raw: [] },
    actions: {},
    deviceLink: { linked: true },
  };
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
