import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { DeleteDialog } from '../components/delete-dialog';
import { FleetPage } from '../components/fleet-page';
import { Button } from '@datum-cloud/datum-ui/button';
import { Text } from '@datum-cloud/datum-ui/typography';
import { FieldSelect } from '../components/field-select';
import { FilterField, FilterPanel } from '../components/filter-panel';
import { CapacityTable, filterCapacities, noDeviceLinkReason, ServerSearch, type CapacityFilters, type CapacityTableRow, type SlotPlace } from '../components/capacity-table';
import { AttachServerDialog, MarkCapacityDialog } from '../components/planned-capacity-dialogs';
import { CopyLinkButton, FacetFields, GroupBySelect, ServerViewTabs } from '../components/server-list-controls';
import { Panel, shortAge, StatStrip } from '../components/fleet-ui';
import { ResultNote, useResult } from '../components/result-note';
import { useServerActions } from '../components/server-actions';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import { PLUGIN_ID, PROVIDER_PROJECT, useDeleteMachineCapacity, useMachineCapacities, useMachineOfferings, useMachineProfiles, useOfferingAssignments } from '../lib/api';
import { PLANNED_STATE_LABEL, PLANNED_STATE_ORDER, plannedState } from '../lib/capacity-state';
import { notCapacity, registrationSteps } from '../lib/device-capacity';
import { displayLabel, labelWithModel, serverRowLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { slotKey } from '../inventory';
import { useMachineAllocations, useProjectsMachines } from '../lib/machines';
import { existingMachine, machineTarget, stepProfile, type MachineTarget } from '../lib/reserved-machine';
import { reservationFix, stepOffering } from '../lib/reserved-offering';
import { capacityActions, slotPlace, useCapacityDevices, useCapacitySlots, useHardwareModels, useProjectLabels, withBinding, type SlotRecords } from '../lib/reservation';
import { joinServers } from '../lib/server-list';
import { indexServerStatuses, missingFrom, plannedRowState, serverState, summaryForCapacity, summaryForDevice, useServerStatuses, useSummaryClock, withContestedSlot, type MissingSummary, type RawServerStatus } from '../lib/server-status';
import { applyServerQuery, FACET_KEYS, facetOptions, facetValues, groupServers, readServerQuery, viewCounts, writeServerQuery, type FacetValue, type ServerQuery } from '../lib/server-facets';
import { useServerPlacement } from '../lib/server-placement';
import { siteEquipment, siteKeyOf, siteScope, type SiteScope } from '../lib/site-scope';
import { siteRacks, type RackFunction } from '../lib/site-racks';
import { effectiveFunction } from '../lib/hardware-catalog';
import { equipmentPlacements } from '../lib/device-placement';
import { toInventory } from '../inventory';
import { serverDevice } from '../lib/device-capacity';
import { SiteEquipment, SiteHeader, SiteRacks, SiteSection, siteSectionId } from '../components/site-page';
import { SITE_PAGE_WORDS } from '../../../shared/wording';
import { deviceVerdict, releasedFrom } from '../lib/server-page';
import { LABEL_DEVICE_UID, type Device, type DeviceClaim, type DeviceCustody } from '../../../shared/fleet-api';
import { FLEET_OVERVIEW_WORDS, SERVER_LIST_WORDS, type ServerFacetKey, type ServerViewKey } from '../../../shared/wording';
import type { MachineCapacity, MachineOffering, MachineProfile } from '../types';
import type { PhysicalRecord } from '../../../shared/fleet-api';
import { namedType } from '../lib/hardware-catalog';
import { capacityProfiles } from '../lib/reserved-offering';
import { hasHardware } from '../lib/profile-fit';
import { modelHardware } from '../lib/model-hardware';
import { offeringsFor } from '../lib/device-capacity';
import { hardwareSummary } from '../lib/server-hardware';
import { discoveredHardware, hardwareSpec, powerOf, primaryAddress } from '../lib/server-spec';
import type { ServerPlacement } from '../lib/server-placement';
import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';
import { Link, Navigate, useLocation, useParams, useSearchParams } from 'react-router';
import { ContextTotals, contextTotals, type HostPageProps } from '../components/context-totals';
import { FleetOverview, FleetTotals, OVERVIEW_SORTS, OVERVIEW_STATUSES, type OverviewChoice } from '../components/fleet-overview';
import { BulkBar, BulkDialog, BulkResults, useBulkRun, type BulkGroup } from '../components/bulk-actions';
import { capacityRowKey, OperationsContext } from '../components/capacity-table';
import { OperationsTab, type OperationServer } from '../components/operations';
import { OPERATIONS_QUERY_KEY, useOperations, useRunningOperations } from '../lib/operations';
import { useSalePermissions } from '../components/sale-dialog';
import { failedOrUnknownKeys, failedTargets, type BulkAction, type BulkTarget } from '../lib/bulk';
import { usePowerPermission } from '../lib/device-power';
import { deviceHref } from '../lib/links';
import { BULK_WORDS } from '../../../shared/wording';
import { useQueryClient } from '@tanstack/react-query';

// Filters other pages link here with, and the search box. Facets, the view and grouping are the rest of the address (server-facets.ts).
const FILTER_KEYS = ['q', 'project', 'pool', 'planned', 'server'] as const;
/** What a site's page leaves out of the servers list; stable arrays, so the table's columns are not rebuilt each render. */
const SITE_GROUPS_OMITTED = ['facility'] as const;
/** Grouped by hardware, a site's groups already say what each server is. */
const SITE_HARDWARE_OMITTED = ['hardware'] as const;
const NONE = [] as const;
/** A facility key no server carries (record names cannot hold a NUL). */
const NO_FACILITY = '\u0000no-facility';
/** Every parameter that belongs to All servers: an address with one opens that tab. */
const LIST_KEYS: string[] = [...FILTER_KEYS, 'namespace', 'view', 'group', 'select', ...FACET_KEYS];
/** The tab and the overview's own controls: links to another tab leave them behind. */
const OVERVIEW_KEYS = ['tab', 'overview', 'by', 'sort', 'status', 'site'];

/** The overview's control choices the address names; unknown values read as the default. */
function readOverviewChoice(params: URLSearchParams): OverviewChoice {
  return {
    view: params.get('overview') === 'table' ? 'table' : 'cards',
    rows: (['facility', 'model', 'offering'] as const).find((key) => key === params.get('by')) ?? 'facility',
    sort: OVERVIEW_SORTS.find((key) => key === params.get('sort')) ?? 'code',
    status: OVERVIEW_STATUSES.find((key) => key === params.get('status')) ?? 'all',
    site: params.get('site') ?? '',
  };
}

export default function CapacityList({ contextBarSlot }: HostPageProps = {}) {
  const { data: all, isLoading, error, refetch } = useMachineCapacities();
  // Filters live in the address, so a filtered view can be shared. Offerings
  // link here with the namespace and pool their selector names.
  const [params, setParams] = useSearchParams();
  const namespace = params.get('namespace') ?? undefined;
  const filters: CapacityFilters = { search: params.get('q') ?? '', project: params.get('project') ?? '', pool: params.get('pool') ?? '', planned: params.get('planned') ?? '', server: params.get('server') ?? '' };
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
  // Wipe and Recover open on the Device the list read; the lookup runs on a click, after the Devices below are read.
  const server = useServerActions({ show, clear: clearResult, sale: true, qualify: true, wipe: (device) => devices.get(device) });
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
  const placement = useServerPlacement(!!capacities);
  const projectLabel = useProjectLabels(bound?.flatMap((capacity) => [capacity.reservedFor, capacity.machineProject]) ?? []);
  // A reserved server with no Machine bound offers Deliver a machine unless its
  // project already has one waiting on the class: those projects' Machines are read.
  const unbound = useMemo(() => [...new Set((bound ?? []).filter((c) => c.reservedFor && !c.machine && !c.bindingUnknown).map((c) => c.reservedFor!))], [bound]);
  const projectMachines = useProjectsMachines(allocations.data ? unbound : []);
  // The profiles and hardware models each row's Hardware cell reads: the models listed, else those the placement read.
  const hardwareRecords = useMemo<HardwareRecords>(() => ({
    profiles: profiles.data,
    offerings: offerings.data,
    types: modelsRead.types ?? placement.records?.filter((record) => record.kind === 'DeviceType'),
  }), [profiles.data, modelsRead.types, placement.records, offerings.data]);
  const baseRows = useMemo(
    () =>
      bound && joinServers(bound, serverDevices, slotRecords?.claims, namespace ? undefined : modelsRead.types).map(({ device: listed, capacity, slot, arrived }): CapacityTableRow => {
        if (!capacity && slot) return withFacets(plannedSlotRow(slot, slotRecords), undefined, placement.placementOf, offerings.data, projectLabel, hardwareRecords);
        // A Device's summary is named after it; Fleet reports more than one sale record for it there too.
        const summary = (listed && summaryForDevice(summaryIndex, listed)) || (capacity && summaryForCapacity(summaryIndex, capacity));
        if (!capacity) return withFacets(unregisteredRow(listed!, serverDevices ?? [], summary, missing, projectLabel, now), listed, placement.placementOf, offerings.data, projectLabel, hardwareRecords);
        const device = listed ?? (capacity.namespace === INVENTORY_NAMESPACE && capacity.device ? devices.get(capacity.device) : undefined);
        const place: SlotPlace | undefined = slot && { claim: slot, ...slotPlace(slot, slotRecords) };
        // A planned capacity has no Device, so no summary: its Delivered condition is its state. An attached one is its Device's summary.
        const plannedView = capacity.planned ? plannedState(capacity) : undefined;
        const served = serverState(summary, { missing, projectLabel, now });
        const state = plannedView ? plannedRowState(plannedView) : withContestedSlot(served, capacity.delivered);
        // A planned server has no Device yet: nothing to link, and nothing missing.
        const noLink = capacity.planned ? undefined : noDeviceLinkReason(capacity, devicesRead.loaded ? !!device : undefined);
        const { label, typed } = serverRowLabel(capacity, device, place?.claim);
        const actions = capacityActions(capacity, state, plannedView);
        if (actions.attach && !actions.attach.reason && arrived?.length !== 1) actions.attach = { reason: !devicesRead.loaded ? 'Devices could not be read.' : arrived?.length ? 'More than one server is recorded at this slot.' : 'The arrived server is not listed yet.' };
        const fix = capacity.reservedFor ? reservationFix(capacity, capacity.reservedFor, offerings.data, assignments.data, profiles.data) : undefined;
        const fixOffering = fix && stepOffering(fix);
        const fixProfile = fix && stepProfile(fix, profiles.data, capacity);
        return withFacets({
          ...capacity,
          ...(device?.metadata.uid && { liveDeviceUID: device.metadata.uid }),
          label,
          typedName: typed,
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
        }, device, placement.placementOf, offerings.data, projectLabel, hardwareRecords);
      }),
    [bound, serverDevices, slotRecords, modelsRead.types, namespace, devices, devicesRead.loaded, projectLabel, offerings.data, assignments.data, profiles.data, projectMachines, allocations.data, summaryIndex, missing, now, placement.placementOf, hardwareRecords]
  );
  // Hardware models say which Devices and planned slots are servers; until they are read, none of those is known not to be.
  const modelsUnread = !namespace && modelsRead.failed;
  const isEmpty = !isLoading && !error && !!baseRows && baseRows.length === 0 && (!!namespace || ((devicesRead.loaded || devicesRead.failed) && (!!slotsRead.records || slotsRead.failed) && !!modelsRead.types));
  // Search and links from other pages narrow the list first; the view and the facets count and filter what is left.
  // A site's page (sites/:site) is All servers pinned to the site's facilities: the pin is never written into the address.
  const siteKey = useParams().site;
  const site = useMemo(() => (siteKey ? siteScope(siteKey, placement.facilities, placement.records) : undefined), [siteKey, placement.facilities, placement.records]);
  // An empty facet list filters nothing, so a site with no readable facility pins one no server has: its page lists none, never the fleet.
  const pinned = useMemo(() => {
    if (!siteKey) return undefined;
    const names = site?.facilities.map((facility) => facility.name) ?? [];
    return names.length ? names : [NO_FACILITY];
  }, [siteKey, site]);
  // A site's list gives each Machine's address: the Machines of the projects using the site's servers are read, a few at a time.
  const addressProjects = useMemo(() => (pinned ? [...new Set((baseRows ?? []).flatMap((row) => (row.machine && row.machineProject && pinned.includes(row.facets?.facility?.key ?? '') ? [row.machineProject] : [])))] : []), [baseRows, pinned]);
  const addressMachines = useProjectsMachines(addressProjects);
  const rows = useMemo(() => {
    if (!baseRows || !addressMachines.size) return baseRows;
    return baseRows.map((row) => {
      const machine = row.machine && row.machineProject ? addressMachines.get(row.machineProject)?.machines?.find((m) => m.metadata.name === row.machine && (m.metadata.namespace ?? 'default') === (row.machineNamespace ?? 'default')) : undefined;
      const address = primaryAddress(machine);
      return address ? { ...row, address, searchText: [row.searchText, address].filter(Boolean).join(' ') } : row;
    });
  }, [baseRows, addressMachines]);
  // The site page has no view tabs, so it always lists every view: a view= in the address does not narrow it unseen.
  // Nor does it group by facility: a group=facility in the address lists the servers ungrouped.
  const pin = useCallback((q: ServerQuery): ServerQuery => (pinned ? { ...q, view: 'all', group: q.group === 'facility' ? 'none' : q.group, facets: { ...q.facets, facility: pinned } } : q), [pinned]);
  const unpin = useCallback((q: ServerQuery): ServerQuery => { if (!pinned) return q; const { facility: _pinned, ...facets } = q.facets; return { ...q, facets }; }, [pinned]);
  const query = useMemo(() => pin(readServerQuery(params)), [params, pin]);
  const searched = useMemo(() => rows && filterCapacities(rows, filters), [rows, filters.search, filters.project, filters.pool, filters.planned, filters.server]);
  const faceted = useMemo(() => searched?.filter((row): row is CapacityTableRow & Required<Pick<CapacityTableRow, 'verdict' | 'facets'>> => !!row.verdict && !!row.facets).map((row) => ({ ...row, values: row.facets })), [searched]);
  const shown = useMemo(() => faceted && applyServerQuery(faceted, query), [faceted, query]);
  const facetLists = useMemo(() => faceted && FACET_KEYS.filter((facet) => !pinned || facet !== 'facility').map((facet) => ({ facet, options: facetOptions(faceted, query, facet) })), [faceted, query, pinned]);
  const counts = useMemo(() => faceted && viewCounts(faceted, query.facets), [faceted, query.facets]);
  const groups = useMemo(() => (shown && query.group !== 'none' ? groupServers(shown, query.group) : undefined), [shown, query.group]);
  const setQuery = useCallback((next: Partial<ServerQuery>) => setParams((previous) => writeServerQuery(previous, unpin({ ...readServerQuery(previous), ...next })), { replace: true }), [setParams, unpin]);
  // A facet's multi-select in the Filter panel: its options are the facet's values in the address, repeated.
  const chooseFacet = useCallback((facet: ServerFacetKey, keys: string[]) => setQuery({ facets: { ...query.facets, [facet]: keys } }), [query.facets, setQuery]);
  const plannedPresent = new Set<string>((rows ?? []).flatMap((row) => (row.plannedView ? [row.plannedView.key] : [])));
  const plannedOptions = [...PLANNED_STATE_ORDER, 'unknown' as const, 'retired' as const].filter((key) => plannedPresent.has(key) || key === filters.planned).map((value) => ({ value, label: PLANNED_STATE_LABEL[value] }));
  const hrefFor = useCallback((view: ServerViewKey) => `?${writeServerQuery(params, unpin({ ...query, view }))}`, [params, query, unpin]);
  // Every server by stage, before any filter: each total opens the list at that stage.
  // On a site's page, the site's servers alone.
  const siteRows = useMemo(() => {
    const all = rows?.flatMap((row) => (row.verdict && row.facets ? [{ verdict: row.verdict, values: row.facets }] : [])) ?? [];
    return pinned ? applyServerQuery(all, pin({ view: 'all', facets: {}, group: 'none' })) : all;
  }, [rows, pinned, pin]);
  const stageTotals = useMemo(() => {
    return facetOptions(siteRows, { view: 'all', facets: {}, group: 'none' }, 'stage').map((option) => ({
      key: option.key,
      label: option.label,
      value: option.count.toLocaleString('en-US'),
      to: `?${writeServerQuery(params, { view: 'all', facets: { stage: [option.key] }, group: query.group })}`,
    }));
  }, [siteRows, params, query.group]);
  // One per facet that filters, however many of its options are chosen, as Inventory counts its fields.
  const activeFacets = Object.values(unpin(query).facets).filter((values) => (values?.length ?? 0) > 0).length;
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
  // Until the address loses its search, the remounted box starts empty, not
  // with the old search: in staff-portal the address changes only after the
  // host's loaders finish.
  // Only the search Clear removed is hidden, so a cancelled clear or a newer search shows again.
  const [cleared, setCleared] = useState<string | null>(null);
  useEffect(() => {
    if (cleared !== null && filters.search !== cleared) setCleared(null);
  }, [cleared, filters.search]);
  // Clear filters leaves the view and the grouping as they are.
  const clear = () => {
    setClears((count) => count + 1);
    setCleared(filters.search || null);
    setParams((previous) => {
      const result = writeServerQuery(previous, { ...readServerQuery(previous), facets: {} });
      for (const key of [...FILTER_KEYS, 'namespace']) result.delete(key);
      return result;
    }, { replace: true });
  };
  const filtered = FILTER_KEYS.some((key) => params.get(key)) || !!namespace || activeFacets > 0;
  // The Filter panel's Clear filters clears its own fields: the facets and the planned-slot state. The search and links from other pages stay.
  const clearPanel = () => setParams((previous) => {
    const result = writeServerQuery(previous, { ...readServerQuery(previous), facets: {} });
    result.delete('planned');
    return result;
  }, { replace: true });

  // ---- Bulk actions (slice P3, D15 A): a selection that survives filters and grouping, the bar, the dialog and the results. ----
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  const select = useCallback((keys: string[], on: boolean) => setSelected((previous) => {
    const next = new Set(previous);
    for (const key of keys) if (on) next.add(key); else next.delete(key);
    return next;
  }), []);
  const rowsByKey = useMemo(() => new Map((rows ?? []).map((row) => [capacityRowKey(row), row])), [rows]);
  const targetOf = useCallback((row: CapacityTableRow): BulkTarget => ({
    key: capacityRowKey(row),
    label: row.label,
    ...(row.saleRecord !== false && { capacity: row }),
    ...(row.device && devices.get(row.device) && { device: devices.get(row.device) }),
    ...(row.verdict?.stage && { stage: row.verdict.stage }),
    ...(row.machine && !releasedFrom(row) && { customer: row.machineProjectLabel ?? row.machineProject ?? row.machineNamespace }),
  }), [devices]);
  const selectedRows = useMemo(() => [...selected].flatMap((key) => rowsByKey.get(key) ?? []), [selected, rowsByKey]);
  // "Select rack servers" on a rack page links here with select=shown: once the rack's servers are listed, they are the selection.
  // Applied once: the address drops select=shown in a navigation that lands after this effect may run again.
  const selectApplied = useRef(false);
  useEffect(() => {
    // Wait for the placements and Devices: until they are read, a rack filter lists none of the rack's servers.
    const ready = (placement.loaded || placement.failed) && (devicesRead.loaded || devicesRead.failed || !!namespace);
    // A site's page has no selection to fill.
    if (siteKey || params.get('select') !== 'shown' || !shown || !ready || selectApplied.current) return;
    selectApplied.current = true;
    // Its planned slots are listed too, but hold no server a bulk action could change.
    setSelected(new Set(shown.filter((row) => !row.plannedView).map(capacityRowKey)));
    setParams((previous) => { const next = new URLSearchParams(previous); next.delete('select'); return next; }, { replace: true });
  }, [params, shown, setParams, placement.loaded, placement.failed, devicesRead.loaded, devicesRead.failed, namespace, siteKey]);
  const facilitiesSelected = [...new Set(selectedRows.map((row) => row.placement?.facility?.label).filter(Boolean))];
  const racksSelected = [...new Set(selectedRows.map((row) => row.placement?.rack?.label).filter(Boolean))];
  const scope = facilitiesSelected.length > 1 ? BULK_WORDS.facilities(facilitiesSelected.length) : facilitiesSelected.length === 1 ? [facilitiesSelected[0], racksSelected.length === 1 ? racksSelected[0] : undefined].filter(Boolean).join(' › ') : undefined;
  const queryClient = useQueryClient();
  // After a batch, read again what it changed. Called even when the page was left mid-run, so it reads the client, not the page.
  const settledRef = useCallback(() => { void queryClient.invalidateQueries({ queryKey: [PLUGIN_ID] }); }, [queryClient]);
  // Sale permission in every namespace the selected sale records are in: a batch writes only where it was checked.
  const saleNamespaces = useMemo(() => [...new Set(selectedRows.flatMap((row) => row.saleRecord === false ? [] : [row.namespace ?? '']))].sort(), [selectedRows]);
  const salePermission = useSalePermissions(saleNamespaces.length ? saleNamespaces : [INVENTORY_NAMESPACE], selected.size > 0);
  const powerAllowed = usePowerPermission(selected.size > 0);
  const bulk = useBulkRun(settledRef);
  const blocks = {
    ...(bulk.blocked && { all: bulk.blocked }),
    ...(salePermission && { sale: BULK_WORDS.permission.sale(salePermission) }),
    ...(!powerAllowed.data && { power: powerAllowed.isPending ? BULK_WORDS.permission.checking : BULK_WORDS.permission.power }),
  };
  const [bulkAction, setBulkAction] = useState<BulkAction>();
  const [bulkTargets, setBulkTargets] = useState<BulkTarget[]>([]);
  const [retryOf, setRetryOf] = useState<string>();
  // After a batch, read again what it changed.
  const openBulk = (action: BulkAction, targets: BulkTarget[], retrying?: string) => { setBulkTargets(targets); setRetryOf(retrying); setBulkAction(action); };
  const bulkGroups: BulkGroup[] | undefined = groups?.map((group) => ({ id: group.id, title: group.title, keys: group.rows.map(capacityRowKey) }));
  const pluginRoot = useLocation().pathname.match(/^\/plugins\/[^/]+/)?.[0] ?? '';

  // Sites (the overview) is the plugin's root; All servers and Operations are pages of their own, at `servers`
  // and `operations`, with no rail item: in-page links open them. An old address at the root that names a list filter, a view or a grouping
  // (or `tab=all`) is sent to All servers, and `tab=operations` to Operations, so links made before still open.
  const { pathname } = useLocation();
  const route = pathname.slice(pluginRoot.length).replace(/^\/+|\/+$/g, '');
  const tab: 'overview' | 'all' | 'operations' = siteKey || route === 'servers' ? 'all' : route === 'operations' ? 'operations' : 'overview';
  const movedTo = siteKey || route !== '' ? undefined
    : params.get('tab') === 'operations' ? 'operations'
      : params.get('tab') === 'all' || LIST_KEYS.some((key) => params.has(key)) ? 'servers' : undefined;
  // The overview's controls, in the address so a copied link keeps them. Defaults are left out.
  const overviewChoice = useMemo(() => readOverviewChoice(params), [params]);
  // Other parameters (the preview's fixture choice, for one) ride along on every link.
  const carried = useCallback(() => {
    const next = new URLSearchParams(params);
    for (const key of [...LIST_KEYS, ...OVERVIEW_KEYS]) next.delete(key);
    return next;
  }, [params]);
  const allServersHref = useMemo(() => {
    const query = carried().toString();
    return `${pluginRoot}/servers${query ? `?${query}` : ''}`;
  }, [carried, pluginRoot]);
  // ---- Operations (slice P4): one read of every operation, for its page, the row and its count. ----
  // The rows and the tab's count read custody (one record per Device); the four operation histories only while the tab is open.
  const uidOf = useCallback((device: string) => devices.get(device)?.metadata.uid, [devices]);
  const running = useRunningOperations(!!capacities, uidOf);
  // The custodies useRunningOperations has read, for the rows' power: this watches that read's cache and asks for nothing.
  const watchCache = useCallback((changed: () => void) => queryClient.getQueryCache().subscribe(changed), [queryClient]);
  const custodies = useSyncExternalStore(watchCache, () => queryClient.getQueryData<DeviceCustody[]>([...OPERATIONS_QUERY_KEY, 'custodies']));
  const custodyByDevice = useMemo(() => new Map((custodies ?? []).flatMap((custody) => {
    const device = custody.spec.deviceRef.name;
    const uid = uidOf(device);
    return uid && custody.metadata.labels?.[LABEL_DEVICE_UID] === uid ? [[device, custody] as const] : [];
  })), [custodies, uidOf]);
  const operations = useOperations(tab === 'operations');
  const rowOperations = useMemo(() => ({ runningOn: (device: string) => running.byDevice.get(device), custodyOf: (device: string) => custodyByDevice.get(device), now, unknown: running.failed }), [running.byDevice, custodyByDevice, running.failed, now]);
  const rowsByDevice = useMemo(() => new Map((rows ?? []).flatMap((row) => row.device && row.namespace === INVENTORY_NAMESPACE ? [[row.device, row] as const] : [])), [rows]);
  const serverOf = useCallback((device: string): OperationServer | undefined => {
    const row = rowsByDevice.get(device);
    const listed = devices.get(device);
    const label = row?.label ?? (listed ? labelWithModel(listed) : undefined);
    if (!label) return undefined;
    const facility = row?.placement?.facility;
    return { label, href: deviceHref(pluginRoot, INVENTORY_NAMESPACE, device), ...(facility && { facility: { key: facility.name, label: facility.label } }) };
  }, [rowsByDevice, devices, pluginRoot]);
  const listHref = useCallback((facets: ServerQuery['facets'], group: ServerQuery['group'] = 'none') => {
    return `${pluginRoot}/servers?${writeServerQuery(carried(), { view: 'all', facets, group })}`;
  }, [carried, pluginRoot]);
  const chooseOverview = useCallback((change: Partial<OverviewChoice>) => setParams((previous) => {
    const next = new URLSearchParams(previous);
    // From the address being changed, not this render's copy, so two changes in one tick both land.
    const choice = { ...readOverviewChoice(previous), ...change };
    const write = (key: string, value: string, fallback: string) => { if (value === fallback) next.delete(key); else next.set(key, value); };
    write('overview', choice.view, 'cards');
    write('by', choice.view === 'table' ? choice.rows : 'facility', 'facility');
    write('sort', choice.sort, 'code');
    write('status', choice.status, 'all');
    write('site', choice.site.trim(), '');
    return next;
  }, { replace: true }), [setParams]);
  const overviewItems = useMemo(() => rows?.flatMap((row) => (row.verdict && row.facets ? [{ verdict: row.verdict, values: row.facets, placement: row.placement }] : [])) ?? [], [rows]);
  const updated = summaries.dataUpdatedAt > 0 ? SERVER_LIST_WORDS.updated(shortAge(now - summaries.dataUpdatedAt)) : undefined;
  // ---- A site's page: the rest of its equipment, from the Devices, hardware models and placements already read. ----
  const namedDevices = useMemo(() => new Set((capacities ?? []).flatMap((c) => (c.namespace === INVENTORY_NAMESPACE && c.device ? [c.device] : []))), [capacities]);
  const equipment = useMemo(
    () => (site && devicesRead.list && modelsRead.types && (placement.loaded || placement.failed)
      ? siteEquipment(devicesRead.list.filter((device) => device.metadata.namespace === INVENTORY_NAMESPACE), site, modelsRead.types, placement.placementOf, (device) => !!serverDevice(device, modelsRead.types, namedDevices.has(device.metadata.name)))
      : undefined),
    [site, devicesRead.list, modelsRead.types, placement.loaded, placement.failed, placement.placementOf, namedDevices],
  );
  // ---- The totals in the portal's breadcrumb row: the Sites page's roll up the fleet, a site page's that site. ----
  const fleetScope = useMemo((): SiteScope | undefined => (siteKey || tab !== 'overview' ? undefined : {
    key: '', title: '', locations: [],
    facilities: [...placement.facilities.values()],
    racks: (placement.records ?? []).filter((record) => record.kind === 'Rack').map((rack) => ({ name: rack.metadata.name, label: rack.metadata.name, facility: rack.spec.facilityRef?.name ?? '' })),
  }), [siteKey, tab, placement.facilities, placement.records]);
  // A total is shown only once every collection it counts was read: a read still loading or denied leaves it out, never 0.
  // Servers are the Devices, planned slots and hardware models joined to the sale records; a site's servers also need the placements that pin them to it.
  const serversRead = !isLoading && !error && !!rows && (!!namespace || (devicesRead.loaded && !devicesRead.failed && !!slotsRead.records && !!modelsRead.types));
  const pageTotals = useMemo(() => {
    if (!contextBarSlot) return undefined;
    if (fleetScope) return contextTotals({
      ...(placement.read('Site', 'Facility') && { sites: new Set(fleetScope.facilities.map(siteKeyOf)).size }),
      ...(placement.read('Rack') && { racks: fleetScope.racks.length }),
      ...(serversRead && { servers: overviewItems.length }),
    });
    if (site && pinned) return contextTotals({
      ...(placement.read('Site', 'Facility', 'Rack') && { racks: site.racks.length }),
      ...(serversRead && placement.read('Site', 'Facility', 'Rack', 'DeviceClaim') && { servers: applyServerQuery(overviewItems, { view: 'all', facets: { facility: pinned }, group: 'none' }).length }),
    });
    return undefined;
  }, [contextBarSlot, serversRead, fleetScope, overviewItems, site, pinned, placement.read]);
  // Site > Facility > Rack > Device. Units come from Inventory's placements; without the planned slots or the Devices they stay unknown.
  const racksByFacility = useMemo(() => {
    if (!site || !devicesRead.list || !modelsRead.types || !placement.records) return undefined;
    const isServer = (device: Device) => !!serverDevice(device, modelsRead.types, namedDevices.has(device.metadata.name));
    const fnOf = (device: Device): RackFunction => {
      if (isServer(device)) return 'server';
      const fn = effectiveFunction(device, modelsRead.types);
      return fn === 'network' || fn === 'power' || fn === 'passive' ? fn : 'unclassified';
    };
    const listed = devicesRead.list.filter((device) => device.metadata.namespace === INVENTORY_NAMESPACE);
    // Every Device names its planned slot; one that does not is counted by its reported placement alone rather than breaking the page.
    const bound = listed.map((device) => (device.spec.claimRef ? device : { ...device, spec: { ...device.spec, claimRef: { name: '' } } }));
    const slots = slotsRead.records ? equipmentPlacements(toInventory(slotsRead.records.claims, bound, placement.records)) : undefined;
    return siteRacks(site, placement.records, listed, slots, placement.placementOf, fnOf, isServer);
  }, [site, devicesRead.list, modelsRead.types, placement.records, placement.placementOf, slotsRead.records, namedDevices]);
  const siteInventoryHref = site && (site.facilities.length === 1
    ? `${pluginRoot}/inventory?kind=Device&location=${encodeURIComponent(slotKey(INVENTORY_NAMESPACE, site.facilities[0].name))}`
    : `${pluginRoot}/inventory?kind=Site&record=${encodeURIComponent(site.key)}&namespace=${INVENTORY_NAMESPACE}`);
  // One rack opens its elevation; several open Inventory's racks, where each has its own.
  const siteElevationsHref = site && site.racks.length > 0 && (site.racks.length === 1
    ? `${pluginRoot}/inventory?kind=Rack&record=${encodeURIComponent(site.racks[0].name)}&namespace=${INVENTORY_NAMESPACE}`
    : `${pluginRoot}/inventory?kind=Rack`);
  // A link to a section names its anchor; the router does not scroll to one, so the page does.
  const { hash } = useLocation();
  useEffect(() => { if (siteKey && hash) document.getElementById(decodeURIComponent(hash.slice(1)))?.scrollIntoView?.({ block: 'start' }); }, [siteKey, hash, equipment, shown]);
  const ready = !isLoading && !error && !!rows;
  // Which columns collapse is read from every server the page lists (a site's page: the site's), before search and filters.
  const columnRows = useMemo(() => (pinned ? rows?.filter((row) => pinned.includes(row.facets?.facility?.key ?? '')) : rows), [rows, pinned]);
  // What the servers list offers. A site's page lists its servers without view tabs, bulk actions, Copy link or
  // grouping by facility, in its own columns (CapacityTable layout="site"); All servers keeps them all.
  const listFeatures = { bulk: !siteKey, copyLink: !siteKey, groups: siteKey ? SITE_GROUPS_OMITTED : NONE, columns: siteKey ? (query.group === 'hardware' ? SITE_HARDWARE_OMITTED : NONE) : NONE };

  // The servers list's controls and table, shared by All servers and a site's card. Search, then the one Filter
  // button with every facet and the planned-slot state in its panel, as on Inventory, then Group by.
  const serverSearch = <ServerSearch key={clears} search={cleared !== null && filters.search === cleared ? '' : filters.search} onSearch={(search) => setFilters({ search })} />;
  const serverFilter = (
    <>
      <FilterPanel label="Filter servers" active={activeFacets + (filters.planned ? 1 : 0)} onClear={clearPanel} wide>
        <FacetFields facets={facetLists ?? []} onChoose={chooseFacet} />
        {plannedOptions.length > 0 && <FilterField label="Planned slot"><FieldSelect aria-label="Filter by planned slot" value={filters.planned ?? ''} onValueChange={(planned) => setFilters({ planned })} none="All planned slots" options={plannedOptions} /></FilterField>}
      </FilterPanel>
      {filtered && (
        <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link fleet-filter fleet-filter-clear" onClick={clear}>
          Clear filters
        </Button>
      )}
    </>
  );
  const serverGroupBy = <GroupBySelect value={query.group} onChange={(group) => setQuery({ group })} omit={[...listFeatures.groups]} />;
  const serverToolbar = (
    <div className="inventory-toolbar fleet-capacity-toolbar" data-testid="fleet-plugin-capacity-filter">
      {serverSearch}
      {serverFilter}
      <span className="ml-auto inline-flex flex-wrap items-center gap-2">
        {serverGroupBy}
        {listFeatures.copyLink && <CopyLinkButton onResult={show} />}
      </span>
    </div>
  );
  const serverTable = <OperationsContext.Provider value={rowOperations}><CapacityTable bare columnRows={columnRows} selection={listFeatures.bulk ? { selected, set: select } : undefined} capacities={shown ?? []} groups={groups} omitColumns={listFeatures.columns} layout={siteKey ? 'site' : 'all'} onDelete={startDelete} onReserve={server.startReserve} reserveBlocked={server.reserveBlocked} onClear={filtered ? clear : undefined} onResult={show} onCreateMachine={server.startCreate} onSetLocation={server.startSetLocation} sale={server.startSale && { start: server.startSale, install: server.startInstall, blocked: server.saleBlocked }} qualify={server.startQualify && { start: server.startQualify, blocked: server.qualifyBlocked }} wipe={server.startWipe && { start: server.startWipe }} recover={server.startRecover && { start: server.startRecover }} onMark={startMark} onAttach={startAttach} /></OperationsContext.Provider>;

  if (movedTo) {
    const next = new URLSearchParams(params);
    next.delete('tab');
    const query = next.toString();
    return <Navigate replace to={`${pluginRoot}/${movedTo}${query ? `?${query}` : ''}`} />;
  }

  return (
    <FleetPage testId="fleet-plugin-capacity-list" className={siteKey ? 'fleet-site-surface' : undefined}>
      {/* No visible heading: the host's breadcrumb names the page. Screen readers still get one. */}
      {!siteKey && <h1 className="sr-only">{FLEET_OVERVIEW_WORDS.pages[tab]}</h1>}
      {siteKey && site && <SiteHeader scope={site} backHref={pluginRoot} inventoryHref={siteInventoryHref!} elevationsHref={siteElevationsHref || undefined} />}
      {siteKey && site && ready && racksByFacility && <SiteRacks facilities={racksByFacility} base={pluginRoot} />}
      {siteKey && !site && (placement.loaded || placement.failed) && (
        <p className="fleet-empty-line" data-testid="fleet-plugin-site-not-found">{SITE_PAGE_WORDS.notFound} <Link to={pluginRoot} className="fleet-link">{SITE_PAGE_WORDS.back}</Link></p>
      )}
      {/* The totals first, just under the breadcrumb, as the reference's totals line: the fleet's on Overview, servers by stage on All servers. */}
      {contextBarSlot && pageTotals && <ContextTotals slot={contextBarSlot} totals={pageTotals} />}
      {!isLoading && !error && rows && rows.length > 0 && tab === 'all' && !siteKey && <StatStrip top label={SERVER_LIST_WORDS.stageTotals} items={stageTotals} testId="fleet-plugin-server-stage-totals" />}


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
        // One line. A server is registered from its Device's record in Inventory.
        <p className="fleet-empty-line" data-testid="fleet-plugin-capacity-empty">{namespace ? 'No servers in this pool' : 'No servers registered yet'}</p>
      )}

      {!isLoading && !error && placement.failed && (
        <Alert variant="warning" data-testid="fleet-plugin-server-placement-unread">
          <AlertDescription>{SERVER_LIST_WORDS.placementUnread}</AlertDescription>
        </Alert>
      )}

      {!isLoading && !error && rows && rows.length > 0 && tab === 'operations' && (
        <OperationsTab read={operations.data} serverOf={serverOf} allServersHref={allServersHref} />
      )}

      {!isLoading && !error && rows && rows.length > 0 && tab === 'overview' && (
        <FleetOverview items={overviewItems} facilities={placement.facilities} listHref={listHref} choice={overviewChoice} onChoose={chooseOverview}
          // A host without the breadcrumb slot gets the fleet totals on a card, under the toolbar.
          totals={contextBarSlot ? undefined : <FleetTotals items={overviewItems} listHref={listHref} updated={updated} />} />
      )}

      {(!siteKey || site) && !isLoading && !error && rows && rows.length > 0 && tab === 'all' && shown && facetLists && counts && (siteKey
        // A site's servers on their own card, like its Racks and Other equipment: the heading with compact controls at its right, then the table.
        ? (
          <SiteSection
            id={siteSectionId('servers')}
            title={SITE_PAGE_WORDS.servers}
            testId="fleet-plugin-site-servers"
            count={<><span data-testid="fleet-plugin-server-total">{shown.length.toLocaleString('en-US')}</span>{shown.length !== siteRows.length && ` ${SITE_PAGE_WORDS.of} ${siteRows.length.toLocaleString('en-US')}`}</>}
            aside={<div className="fleet-capacity-toolbar fleet-site-server-controls" data-testid="fleet-plugin-capacity-filter">{serverSearch}{serverFilter}{serverGroupBy}</div>}>
            {serverTable}
          </SiteSection>
        )
        : (
        <div className="flex flex-col gap-4">
          {serverToolbar}
          <div className="flex min-w-0 flex-col gap-2">
            {listFeatures.bulk && bulk.batch && (
              <BulkResults
                batch={bulk.batch}
                checking={bulk.checking}
                serverHref={(target) => { const row = rowsByKey.get(target.key); return row?.device && row.namespace === INVENTORY_NAMESPACE ? deviceHref(pluginRoot, INVENTORY_NAMESPACE, row.device) : undefined; }}
                onRetryFailed={() => openBulk(bulk.batch!.action, failedTargets(bulk.batch!).flatMap((target) => { const row = rowsByKey.get(target.key); return row ? [targetOf(row)] : []; }), bulk.batch!.requestId)}
                onSelectFailed={() => setSelected(new Set(failedOrUnknownKeys(bulk.batch!)))}
                onCheckUnknown={() => void bulk.checkUnknown()}
                onDismiss={bulk.dismiss}
              />
            )}
            {listFeatures.bulk && <BulkBar
              count={selectedRows.length}
              scope={scope}
              onClear={() => setSelected(new Set())}
              onAction={(action) => openBulk(action, selectedRows.map(targetOf))}
              blocks={blocks}
              groups={bulkGroups}
              onSelectGroup={(group) => select(group.keys, true)}
            />}
            <Panel
              flush
              title={<ServerViewTabs view={query.view} counts={counts} hrefFor={hrefFor} />}
              aside={
                <Text size="xs" textColor="muted">
                  <span data-testid="fleet-plugin-server-total">{SERVER_LIST_WORDS.servers(shown.length)}</span>
                  {summaries.dataUpdatedAt > 0 && <> · {SERVER_LIST_WORDS.updated(shortAge(now - summaries.dataUpdatedAt))}</>}
                </Text>
              }>
              {serverTable}
            </Panel>
          </div>
        </div>
      ))}

      {siteKey && site && equipment && <SiteEquipment equipment={equipment} base={pluginRoot} several={site.facilities.length > 1} />}

      {server.dialogs}
      <MarkCapacityDialog row={marking} pools={pools} onClose={() => setMarking(undefined)} onDone={show} />
      <AttachServerDialog row={attaching} onClose={() => setAttaching(undefined)} onDone={show} />

      <BulkDialog action={bulkAction} targets={bulkTargets} retryOf={retryOf} onClose={() => setBulkAction(undefined)} onStart={bulk.start} />

      <DeleteDialog
        name={deleting?.name}
        label={deleting?.label}
        typed={deleting?.typedName}
        resource="server registration"
        warning="The server stops being sellable; its Device stays in inventory."
        onlyAsSeen
        pending={deletion.isPending}
        error={deletion.error}
        onConfirm={() =>
          deleting && deletion.mutateAsync(deleting, { onSuccess: () => { show(`Deleted the registration for ${deleting.label}.`); setDeleting(undefined); } })
        }
        onOpenChange={(open) => !open && setDeleting(undefined)}
      />
    </FleetPage>
  );
}

/**
 * A server Device with no sale record: named by its Device, with the Devices
 * list's own badge ("No sale record") and what stands between it and
 * registration, its stage from Fleet's summary when one was written, and
 * Qualify as its one row action until it is registered.
 */
function unregisteredRow(device: Device, listed: Device[], summary: RawServerStatus | undefined, missing: MissingSummary, projectLabel: (project: string) => string, now: number): CapacityTableRow {
  const usage = notCapacity(registrationSteps(device, listed));
  const unknown = { state: 'Unknown' as const };
  const state = serverState(summary, { missing, projectLabel, now });
  return {
    name: device.metadata.name,
    namespace: device.metadata.namespace,
    device: device.metadata.name,
    liveDeviceUID: device.metadata.uid,
    allocationPolicy: 'Disabled',
    labels: {},
    prepared: unknown,
    healthy: unknown,
    available: unknown,
    label: labelWithModel(device),
    typedName: displayLabel(device),
    saleRecord: false,
    // Health is the summary's (Unknown without one, as for any server); No sale record is a sale fact, shown in the Offering column and the Stage facet.
    state: { ...state, reason: usage.reason ?? usage.label, next: usage.next, raw: [] },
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

/** The offering whose pool selects the server, or its pool when no offering does. */
function offeringOf(capacity: Pick<MachineCapacity, 'namespace' | 'pool'>, offerings: MachineOffering[] | undefined): FacetValue | undefined {
  if (!capacity.pool) return undefined;
  const offering = offerings?.find((o) => o.capacityPool === capacity.pool && (!o.capacityNamespace || o.capacityNamespace === capacity.namespace));
  return offering ? { key: offering.name, label: offering.label } : { key: `pool:${capacity.pool}`, label: capacity.pool };
}

/** What the Hardware cell reads beyond the row: the profiles and the hardware models. */
interface HardwareRecords {
  profiles?: MachineProfile[];
  /** The offerings: a matching profile is named only from those the server's offerings sell. */
  offerings?: MachineOffering[];
  types?: PhysicalRecord[];
}

/** The row's hardware: reported, else its expected profile, else its model's declared summary (hardwareSummary). */
export function rowHardware(row: CapacityTableRow, device: Device | undefined, placement: ServerPlacement, records: HardwareRecords) {
  const typeName = device?.spec.deviceTypeRef?.name ?? row.slot?.claim.spec.deviceTypeRef?.name;
  const type = namedType(device?.metadata.namespace ?? row.slot?.claim.metadata.namespace ?? row.namespace, typeName, records.types ?? []);
  const expectedName = row.expectedProfile;
  const expected = expectedName ? { name: expectedName, spec: records.profiles?.find((profile) => profile.name === expectedName)?.spec } : undefined;
  // With no profile expected, the one profile the hardware fits among those its offerings sell; with no offering, none is guessed.
  // The reported hardware when commissioning gave any, else what the BMC's discovery reads.
  const sold = new Set(row.saleRecord === false || expected ? [] : offeringsFor(row, records.offerings ?? []).flatMap((offering) => offering.allowedProfiles));
  // Not for a model that declares GPUs: the BMC reads no GPUs, so a CPU-only profile could match until commissioning reports them.
  const reported = hasHardware(row.hardware);
  const observed = reported ? row.hardware : modelHardware(type)?.gpus ? undefined : discoveredHardware(device);
  const fitting = sold.size && observed ? capacityProfiles({ ...row, hardware: observed }, records.profiles ?? []).filter((name) => sold.has(name)) : [];
  const model = placement.model ?? (typeName ? { name: typeName, label: (type && displayLabel(type)) || row.slot?.model || typeName } : undefined);
  return hardwareSummary({
    reported: row.hardware,
    adopted: row.adopted,
    device,
    expected,
    ...(fitting.length === 1 && { matched: fitting[0], ...(!reported && { matchedByBmc: true }) }),
    type,
    model,
    height: placement.height ?? row.slot?.claim.spec.placement.height,
  });
}

/** The row with its verdict, placement, hardware and facet values. */
function withFacets(
  row: CapacityTableRow,
  device: Device | undefined,
  placementOf: ReturnType<typeof useServerPlacement>['placementOf'],
  offerings: MachineOffering[] | undefined,
  projectLabel: (project: string) => string,
  records: HardwareRecords
): CapacityTableRow {
  // While the summary is not current, the records the Server page falls back to give the stage and holder.
  const verdict = deviceVerdict(row.state, device ?? { metadata: { name: row.name }, spec: { claimRef: { name: '' }, identity: { model: '' } } } as Device, row.saleRecord === false ? undefined : row);
  if (row.plannedView) verdict.planned = row.plannedView.key;
  // No Device to place a planned row by: its slot does, when the inventory lists it.
  const planned = row.plannedView && row.namespace === INVENTORY_NAMESPACE ? { slot: row.slot?.claim } : undefined;
  const placement = placementOf(device, { location: row.location, pool: row.pool, ...(planned && { planned }) });
  const hardware = rowHardware(row, device, placement, records);
  // The project a server is released from no longer holds it, so the server is not counted or grouped under it.
  const customer = (releasedFrom(row) ? undefined : row.machineProject) ?? row.reservedFor;
  const spec = hardwareSpec(row.hardware, device);
  const power = { state: powerOf(device), observedAt: device?.status?.discovery?.inventory?.observedAt };
  const searchText = [device?.spec.identity.serial, device?.spec.assetTag, device?.spec.bmc?.endpoint, placement.site?.label, placement.facility?.label, placement.rack?.label, placement.model?.label, hardware.search, spec.search].filter(Boolean).join(' ');
  const serial = device?.spec.identity.serial?.trim();
  return { ...row, ...(serial && { serial }), ...(power.state && { power }), verdict, placement, hardwareView: hardware, spec, searchText, facets: facetValues(verdict, { placement, offering: offeringOf(row, offerings), customerProject: customer && projectLabel(customer), reserved: !!(row.reservedFor || row.reservedForRef), ...(row.saleRecord === false && { saleRecord: false as const }), ...(hardware.group && { hardware: hardware.group }) }) };
}
