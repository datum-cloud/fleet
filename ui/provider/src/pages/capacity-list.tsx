import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { CreateCapacityDialog } from '../components/create-capacity-dialog';
import { DeleteDialog } from '../components/delete-dialog';
import { FleetPage } from '../components/fleet-page';
import { CapacityTable, CapacityToolbar, filterCapacities, NOT_CAPACITY_LABEL, noDeviceLinkReason, type CapacityFilters, type CapacityTableRow, type SlotPlace } from '../components/capacity-table';
import { AttachServerDialog, MarkCapacityDialog } from '../components/planned-capacity-dialogs';
import { ResultNote, useResult } from '../components/result-note';
import { useServerActions } from '../components/server-actions';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import { PROVIDER_PROJECT, useDeleteMachineCapacity, useMachineCapacities, useMachineOfferings, useMachineProfiles, useOfferingAssignments } from '../lib/api';
import { PLANNED_STATE_LABEL, plannedState } from '../lib/capacity-state';
import { notCapacity, registrationSteps } from '../lib/device-capacity';
import { capacityLabel, displayLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { useMachineAllocations, useProjectsMachines } from '../lib/machines';
import { existingMachine, machineTarget, stepProfile, type MachineTarget } from '../lib/reserved-machine';
import { reservationFix, stepOffering } from '../lib/reserved-offering';
import { capacityActions, slotPlace, useCapacityDevices, useCapacitySlots, useHardwareModels, useProjectLabels, withBinding, type SlotRecords } from '../lib/reservation';
import { joinServers } from '../lib/server-list';
import type { Device, DeviceClaim } from '../../../shared/fleet-api';
import { indexServerStatuses, missingFrom, plannedRowState, serverState, summaryForCapacity, summaryForDevice, useServerStatuses, useSummaryClock, type MissingSummary, type RawServerStatus } from '../lib/server-status';
import { useCallback, useMemo, useState } from 'react';
import { useSearchParams } from 'react-router';

const FILTER_KEYS = ['q', 'project', 'pool', 'stage', 'health', 'planned', 'server'] as const;

export default function CapacityList() {
  const { data: all, isLoading, error, refetch } = useMachineCapacities();
  // Filters live in the address, so a filtered view can be shared. Offerings
  // link here with the namespace and pool their selector names.
  const [params, setParams] = useSearchParams();
  const namespace = params.get('namespace') ?? undefined;
  const filters: CapacityFilters = { search: params.get('q') ?? '', project: params.get('project') ?? '', pool: params.get('pool') ?? '', stage: params.get('stage') ?? '', health: params.get('health') ?? '', planned: params.get('planned') ?? '', server: params.get('server') ?? '' };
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
  // Planned slots, listed beside installed servers; a pool or namespace view lists sale records alone.
  const slotsRead = useCapacitySlots(!!capacities && !namespace);
  const modelsRead = useHardwareModels(!!capacities && !namespace);
  const slotRecords = useMemo(() => (namespace || !slotsRead.records ? undefined : { ...slotsRead.records, types: modelsRead.types }), [namespace, slotsRead.records, modelsRead.types]);
  const projectLabel = useProjectLabels(bound?.flatMap((capacity) => [capacity.reservedFor, capacity.machineProject]) ?? []);
  // A reserved server with no Machine bound offers Deliver a machine unless its
  // project already has one waiting on the class: those projects' Machines are read.
  const unbound = useMemo(() => [...new Set((bound ?? []).filter((c) => c.reservedFor && !c.machine && !c.bindingUnknown).map((c) => c.reservedFor!))], [bound]);
  const projectMachines = useProjectsMachines(allocations.data ? unbound : []);
  const rows = useMemo(
    () =>
      bound && joinServers(bound, serverDevices, slotRecords?.claims, namespace ? undefined : modelsRead.types).map(({ device: listed, capacity, slot, arrived }): CapacityTableRow => {
        if (!capacity && slot) return plannedSlotRow(slot, slotRecords);
        // A Device's summary is named after it; Fleet reports more than one sale record for it there too.
        const summary = (listed && summaryForDevice(summaryIndex, listed)) || (capacity && summaryForCapacity(summaryIndex, capacity));
        if (!capacity) return unregisteredRow(listed!, serverDevices ?? [], summary, missing, projectLabel, now);
        const device = listed ?? (capacity.namespace === INVENTORY_NAMESPACE && capacity.device ? devices.get(capacity.device) : undefined);
        const place: SlotPlace | undefined = slot && { claim: slot, ...slotPlace(slot, slotRecords) };
        // A planned capacity has no Device, so no summary: its Delivered condition is its state. An attached one is its Device's summary.
        const plannedView = capacity.planned ? plannedState(capacity) : undefined;
        const served = serverState(summary, { missing, projectLabel, now });
        // A second server recorded at an attached server's slot: the state stands, with Fleet's message.
        const contested = !capacity.planned && capacity.delivered?.reason === 'SlotContested' && capacity.delivered.message;
        const state = plannedView ? plannedRowState(plannedView) : contested ? { ...served, reason: `${served.reason} ${contested}` } : served;
        // A planned server has no Device yet: nothing to link, and nothing missing.
        const noLink = capacity.planned ? undefined : noDeviceLinkReason(capacity, devicesRead.loaded ? !!device : undefined);
        const label = place ? displayLabel(place.claim) : capacityLabel(capacity, device);
        const actions = capacityActions(capacity, state, plannedView);
        if (actions.attach && !actions.attach.reason && arrived?.length !== 1) actions.attach = { reason: !devicesRead.loaded ? 'Devices could not be read.' : arrived?.length ? 'More than one server is recorded at this slot.' : 'The arrived server is not listed yet.' };
        const fix = capacity.reservedFor ? reservationFix(capacity, capacity.reservedFor, offerings.data, assignments.data, profiles.data) : undefined;
        const fixOffering = fix && stepOffering(fix);
        const fixProfile = fix && stepProfile(fix, profiles.data, capacity);
        return {
          ...capacity,
          label,
          reservedForLabel: capacity.reservedFor && projectLabel(capacity.reservedFor),
          machineProjectLabel: capacity.machineProject && projectLabel(capacity.machineProject),
          state,
          actions,
          ...(plannedView && { plannedView }),
          ...(place && { slot: place }),
          ...(arrived && { arrived }),
          fix,
          deviceLink: noLink ? { linked: false, reason: noLink } : { linked: true },
          machineTarget: allocations.data ? withoutMachine(machineTarget({ ...capacity, label }, offerings.data, profiles.data), projectMachines, bound, allocations.data, offerings.data) : undefined,
          usableTarget: capacity.reservedFor && capacity.location && fixOffering && fixProfile ? { project: capacity.reservedFor, capacity, label, offering: fixOffering, profile: fixProfile, location: capacity.location } : undefined,
        };
      }),
    [bound, serverDevices, slotRecords, modelsRead.types, namespace, devices, devicesRead.loaded, projectLabel, offerings.data, assignments.data, profiles.data, projectMachines, allocations.data, summaryIndex, missing, now]
  );
  const shown = useMemo(() => rows && filterCapacities(rows, filters), [rows, filters.search, filters.project, filters.pool, filters.stage, filters.health, filters.planned, filters.server]);
  // Hardware models say which Devices and planned slots are servers; until they are read, none of those is known not to be.
  const modelsUnread = !namespace && modelsRead.failed;
  const isEmpty = !isLoading && !error && !!rows && rows.length === 0 && (!!namespace || ((devicesRead.loaded || devicesRead.failed) && (!!slotsRead.records || slotsRead.failed) && !!modelsRead.types));
  const deletion = useDeleteMachineCapacity();
  const [marking, setMarking] = useState<CapacityTableRow>();
  const [attaching, setAttaching] = useState<CapacityTableRow>();
  const startMark = useCallback((row: CapacityTableRow) => { clearResult(); setMarking(row); }, [clearResult]);
  const startAttach = useCallback((row: CapacityTableRow) => { clearResult(); setAttaching(row); }, [clearResult]);
  const pools = useMemo(() => [...new Set((capacities ?? []).filter((c) => c.namespace === INVENTORY_NAMESPACE && c.pool).map((c) => c.pool!))].sort(), [capacities]);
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
  const clear = () => { setClears((count) => count + 1); setFilters({ search: '', project: '', pool: '', stage: '', health: '', planned: '', server: '', ...(namespace && { namespace: '' }) } as Partial<CapacityFilters>); };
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

      {!isLoading && !error && modelsUnread && (
        <Alert variant="warning" data-testid="fleet-plugin-capacity-models-unread">
          <AlertDescription>Hardware models could not be read, so planned slots and Devices without a sale record or a function are not listed.</AlertDescription>
        </Alert>
      )}

      {isEmpty && (
        // One line; Register server, beside the heading above, is the action.
        <p className="fleet-empty-line" data-testid="fleet-plugin-capacity-empty">{namespace ? 'No servers in this pool' : 'No servers registered yet'}</p>
      )}

      {!isLoading && !error && rows && rows.length > 0 && shown && (
        <>
          <CapacityToolbar searchKey={clears} rows={rows} filters={filters} projectLabel={projectLabel} onChange={setFilters} onClear={filtered ? clear : undefined} />
          <CapacityTable capacities={shown} onDelete={startDelete} onReserve={server.startReserve} onClear={filtered ? clear : undefined} onResult={show} onCreateMachine={server.startCreate} onSetLocation={server.startSetLocation} onMark={startMark} onAttach={startAttach} />
        </>
      )}

      {server.dialogs}
      <MarkCapacityDialog row={marking} pools={pools} onClose={() => setMarking(undefined)} onDone={show} />
      <AttachServerDialog row={attaching} onClose={() => setAttaching(undefined)} onDone={show} />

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
 * A planned slot with no Device and no capacity: its place and expected
 * model, in the Planned state, offering Mark as capacity.
 */
function plannedSlotRow(claim: DeviceClaim, records: SlotRecords | undefined): CapacityTableRow {
  const unknown = { state: 'Unknown' as const };
  const place = slotPlace(claim, records);
  const plannedView: CapacityTableRow['plannedView'] = { key: 'planned', label: PLANNED_STATE_LABEL.planned, tone: 'neutral', reason: 'A planned slot with no server recorded.', next: 'Mark as capacity', raw: '' };
  return {
    name: claim.metadata.name,
    namespace: claim.metadata.namespace,
    deviceClaim: claim.metadata.name,
    allocationPolicy: 'Disabled',
    labels: {},
    prepared: unknown,
    healthy: unknown,
    available: unknown,
    label: displayLabel(claim),
    saleRecord: false,
    slot: { claim, ...place },
    plannedView,
    state: plannedRowState(plannedView),
    actions: claim.metadata.deletionTimestamp ? {} : { mark: {} },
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
