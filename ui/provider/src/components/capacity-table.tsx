import { MakeUsable, type ReservationFix } from './make-usable';
import { RowMenu, type RowAction } from './row-menu';
import { ServerStateBadge, StatePopover } from './state-popover';
import { type PlannedStateKey, type PlannedStateView } from '../lib/capacity-state';
import { releasedFrom } from '../lib/server-page';
import { recoveryIsNext, type ServerStateView } from '../lib/server-status';
import { collidingLabels, distinctLabel } from '../lib/display-names';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { capacityServerKey, deviceHardwareHref, deviceHref, deviceServerKey, machineHref, projectHref, rackElevationHref, slotServerKey } from '../lib/links';
import { siteStatusTone, splitProjectLabel, type HardwareSpec, type SiteStatusTone } from '../lib/server-spec';
import type { CapacityActions } from '../lib/reservation';
import type { MachineTarget } from '../lib/reserved-machine';
import type { FacetValues, ServerGroup, ServerVerdict } from '../lib/server-facets';
import type { ServerPlacement } from '../lib/server-placement';
import { OBSERVED_SOURCES, matchWords, sourceWords, type HardwareSummary } from '../lib/server-hardware';
import { BULK_WORDS, HEALTH_REASON_WORDS, INSTALL_SETTINGS_WORDS, OPERATION_WORDS, OPERATIONS_WORDS, QUALIFY_WORDS, RECOVER_WORDS, SALE_WORDS, RESERVE_WORDS, SERVER_LIST_WORDS, SERVER_PAGE, WIPE_WORDS } from '../../../shared/wording';
import { saleVerb } from '../lib/sale-settings';
import type { SaleTarget } from './sale-dialog';
import type { QualifyTarget } from './qualify-dialog';
import { qualifyUnavailable } from '../lib/commissioning';
import { wipeRowBlock } from '../lib/device-wipe';
import { useSearchDraft } from '../lib/use-search-draft';
import type { CapacityRow } from '../types';
import type { Device, DeviceClaim, DeviceCustody } from '../../../shared/fleet-api';
import { Button, LinkButton } from '@datum-cloud/datum-ui/button';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { GroupedTable } from '@datum-cloud/datum-ui/grouped-table';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { CircleAlert, CircleHelp, RefreshCw, Search, TriangleAlert, Undo2 } from 'lucide-react';
import { createContext, useContext, useMemo, useState, type ReactNode } from 'react';
import { Link, useParams } from 'react-router';
import { ScrollFrame } from './scroll-fade';
import { HardwareCard } from './hardware-card';
import { OperationCell, OperationLine } from './operations';
import type { OperationRecord } from '../lib/operations';
import { knownPower, powerDoubt, type PowerRead } from '../lib/power-reading';
import './capacity.css';
import { Pill, stageKeyTone, stageTone } from './fleet-ui';
import { STAGE_LABEL } from '../lib/server-facets';
import './server-list.css';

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
  /** The UID of the Device the page read, for the actions that go to that incarnation. */
  liveDeviceUID?: string;
  /** The Device page the name links to, or why there is none ("No device record"). */
  deviceLink?: { linked: true } | { linked: false; reason: string };
  /** Reserved, usable, and with no Machine bound or waiting: the Machine Deliver a machine makes. */
  machineTarget?: MachineTarget;
  /** The Machine to create once Open to project has written the offering. */
  usableTarget?: MachineTarget;
  /** Stage, health, held by, operation and next step (serverVerdict). */
  verdict?: ServerVerdict;
  /** The facet values the filter row counts it under. */
  facets?: FacetValues;
  /** Site › Facility › Rack › U and model, from the Device and the placement records. */
  placement?: ServerPlacement;
  /** What staff type to confirm an action on it, and what its Device is called: the label without the model. */
  typedName?: string;
  /** The Device's recorded serial number. */
  serial?: string;
  /** More the search matches: the Device's serial, asset tag and BMC address, where the server is, and its hardware. */
  searchText?: string;
  /** What hardware it is, and where each value came from (hardwareSummary). */
  hardwareView?: HardwareSummary;
  /** The hardware in staff's terms, processor first, for a site's list (hardwareSpec). */
  spec?: HardwareSpec;
  /** The power state the BMC last reported, and when discovery read it. */
  power?: PowerRead;
  /** The address of the Machine on it, when its project's Machines were read. */
  address?: string;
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

function NameCell({ capacity, actions, lead }: { capacity: ShownRow; actions: RowAction[]; lead?: ReactNode }) {
  const { slug } = useParams();
  const identifiers = capacity.slot
    ? [capacity.name !== capacity.label && capacity.name, capacity.expectedProfile && `Expected ${capacity.expectedProfile}`, capacity.expectedDelivery && `Due ${capacity.expectedDelivery}`].filter(Boolean).join(' · ')
    : capacity.saleRecord === false
    ? [capacity.name !== (capacity.typedName ?? capacity.label) && `Device ${capacity.name}`, 'No sale record'].filter(Boolean).join(' · ')
    : [capacity.name, capacity.device && capacity.device !== (capacity.typedName ?? capacity.label) && `Device ${capacity.device}`].filter(Boolean).join(' · ');
  const text = capacity.shown === capacity.label ? capacity.label : <>{capacity.label}<Muted> · {capacity.name}</Muted></>;
  const noLink = capacity.deviceLink ? (capacity.deviceLink.linked ? undefined : capacity.deviceLink.reason) : noDeviceLinkReason(capacity, undefined);
  const name = !noLink && capacity.device
    ? <Link className="fleet-link" to={deviceHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, capacity.device)}>{text}</Link>
    : <Text weight="medium">{text}</Text>;
  return (
    <div className="fleet-name-cell" data-pin="name">
      <span>
        {/* The lead (a site's power dot) stays on the name's line. */}
        <span className={lead ? 'fleet-name-lead' : undefined}>
          {lead}
          <Tooltip message={identifiers} hidden={!identifiers || identifiers === capacity.label}>
            <span data-testid="fleet-plugin-capacity-name">{name}</span>
          </Tooltip>
        </span>
        {/* The Where column says the place; without it, the slot's own words do. */}
        {capacity.slot && <Muted><span data-testid="fleet-plugin-capacity-slot" title={slotText(capacity.slot)}> · {placementLine(capacity.placement) ? capacity.slot.model : slotText(capacity.slot)}</span></Muted>}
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
    capacity.machine, capacity.machineProjectLabel, capacity.machineProject, capacity.state.stageLabel, capacity.state.label, capacity.state.reason, capacity.searchText,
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
function MachineCell({ capacity, withProject = true }: { capacity: CapacityRow; withProject?: boolean }) {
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
  // While the server is released the project no longer holds it, so the cell says where the server comes from.
  const from = releasedFrom(capacity)?.toLowerCase();
  const showProject = withProject && project && (from || capacity.machineProject !== capacity.reservedFor);
  const identifiers = [`${capacity.machineNamespace ? `${capacity.machineNamespace}/` : ''}${capacity.machine}`, capacity.machineProject && `project ${capacity.machineProject}`].filter(Boolean).join(' · ');
  return (
    <Tooltip message={identifiers}>
      <span aria-label={project ? `${capacity.machine}${from ? `, ${from}` : ' in'} ${project}` : capacity.machine}>
        {capacity.machineProject && capacity.machineNamespace
          ? <Link className="fleet-link" to={machineHref(`/plugins/${slug}`, capacity.machineProject, capacity.machineNamespace, capacity.machine)}>{capacity.machine}</Link>
          : capacity.machine}
        {showProject && <Muted> · {from && `${from} `}{project}</Muted>}
      </span>
    </Tooltip>
  );
}

/** Why a reserved row carries the take-back mark: its release choice is not the default. */
export const RECLAIM_MARK = 'When this reservation is released or moved, the server is taken back from the Machine using it.';

// A reserved server whose reservation takes the server back when it ends; keeping the Machine running is the default and unmarked.
function ReclaimMark({ row }: { row: CapacityTableRow }) {
  if (!row.reclaimOnRelease) return null;
  return <StatePopover label={<Undo2 size={13} aria-hidden="true" />} labelText="Taken back when the reservation ends" reason={RECLAIM_MARK} testId="fleet-plugin-capacity-reclaim" data={{ mark: 'reclaim' }} />;
}

// Before the project a server comes from, while it is released or taken back: that project no longer holds it.
function ReleasedFrom({ row }: { row: CapacityTableRow }) {
  const from = releasedFrom(row);
  return from ? <Muted><span data-testid="fleet-plugin-server-released-from">{from}</span> </Muted> : null;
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
        <ReleasedFrom row={row} />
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

/**
 * Whether the listed servers are in more than one Location, a server without one counting as its own: only then
 * is Location a column. Once any server's facility is known, the Server cell says where it is instead.
 */
export function spansLocations(rows: Pick<CapacityTableRow, 'location' | 'placement'>[]): boolean {
  if (rows.some((row) => row.placement?.facility)) return false;
  return new Set(rows.map((row) => row.location ?? '')).size > 1;
}

const LOCATION_COLUMN: CapacityColumn = { id: 'location', header: 'Location', cell: ({ row }) => <Muted>{row.original.location ?? '—'}</Muted> };

/**
 * Where the server is: "EXC1 · A02 · U6". A facility recorded with no code
 * reads by its site's code, as its display name is a sentence; the full
 * name is the cell's tooltip.
 */
export function placementLine(placement?: ServerPlacement): string | undefined {
  if (!placement?.facility && !placement?.rack) return undefined;
  const facility = placement.facility && placement.facility.label === placement.facility.title && placement.site ? placement.site.label : placement.facility?.label;
  return [facility, placement.rack?.label, placement.position !== undefined && `U${placement.position}`].filter(Boolean).join(' · ');
}

function WhereCell({ row }: { row: ShownRow }) {
  const where = placementLine(row.placement);
  const facility = row.placement?.facility;
  return where
    ? <Text size="sm" textColor="muted" className="whitespace-nowrap" title={facility?.title ?? facility?.label} data-testid="fleet-plugin-server-where">{where}</Text>
    : <Muted>—</Muted>;
}

// The Device's serial number, to check against the label on the server.
function SerialCell({ row }: { row: ShownRow }) {
  return row.serial ? <Text size="sm" textColor="muted" className="whitespace-nowrap" data-testid="fleet-plugin-server-serial">{row.serial}</Text> : <Muted>—</Muted>;
}

// What hardware it is, in one line: the profile, what sets the price, its height, then the model's part number,
// muted, unless the Server column already names the server with it. A value nobody observed (expected from the profile, or declared for the model) is italic, and says
// where it came from in visually hidden text; a profile the reported hardware does not fit carries a warning
// mark. The cell takes keyboard focus, so its tooltip (every value, one line per source) opens without a mouse.
function HardwareCell({ row }: { row: ShownRow }) {
  const hardware = row.hardwareView;
  if (!hardware || (!hardware.profile && !hardware.parts.length && !hardware.model)) return <Muted>—</Muted>;
  const profile = hardware.profile;
  const model = row.label === `${hardware.model} · ${row.typedName}` ? undefined : hardware.model;
  const parts = [
    ...(profile ? [
      <span key="profile" className="fleet-hw-profile" data-mismatch={profile.mismatch ? '' : undefined} data-testid="fleet-plugin-server-hardware-profile">
        {profile.mismatch && <TriangleAlert size={12} aria-hidden="true" className="fleet-hw-mismatch" />}
        {profile.name}
        <span className="sr-only">{profile.mismatch ? ` (${profile.mismatch})` : profile.expected ? ' (expected profile)' : profile.bmc ? ' (matching profile per BMC)' : ' (matching profile)'}</span>
      </span>,
    ] : []),
    ...hardware.parts.map((part, index) => {
      const observed = part.height || OBSERVED_SOURCES.includes(part.source);
      return (
        <span key={`part-${index}`} className="fleet-hw-part" data-source={part.height ? undefined : part.source} data-observed={observed ? '' : undefined}>
          {part.text}
          {!observed && <span className="sr-only"> ({sourceWords(part.source, profile?.name).toLowerCase()})</span>}
        </span>
      );
    }),
  ];
  return (
    <Tooltip message={<span className="fleet-hw-title">{hardware.title}</span>} hidden={!hardware.title}>
      <span className="fleet-hw-cell" tabIndex={hardware.title ? 0 : undefined} data-testid="fleet-plugin-server-hardware">
        {parts.flatMap((part, index) => (index ? [<span key={`sep-${index}`} aria-hidden="true" className="fleet-hw-sep"> · </span>, part] : [part]))}
        {model && <span className="fleet-hw-model">{parts.length ? ' · ' : ''}{model}</span>}
      </span>
    </Tooltip>
  );
}

// The offering that sells it; with none, the profile it is expected to satisfy or matches, and why there is no offering in the tooltip.
function OfferingCell({ row }: { row: ShownRow }) {
  const offering = row.facets?.offering?.label ?? row.pool;
  if (offering) return <Muted>{offering}</Muted>;
  const why = row.saleRecord === false ? NOT_CAPACITY_LABEL : 'No offering sells it';
  const profile = row.hardwareView?.profile;
  if (profile) {
    const reason = `${why}. ${profile.expected ? sourceWords('profile', profile.name) : matchWords(profile)}.`;
    return (
      <Tooltip message={reason}>
        <span tabIndex={0} data-testid="fleet-plugin-server-offering-profile"><Muted>{profile.name}</Muted><span className="sr-only">: {reason}</span></span>
      </Tooltip>
    );
  }
  return <Muted>{row.saleRecord === false ? NOT_CAPACITY_LABEL : '—'}</Muted>;
}

// Health is the badge (Fleet's summary, as serverState words it), with its reason, next step and reason codes in
// the popover. Under it, the reason's short word, so a scan of the column says why without opening each one.
function HealthCell({ row }: { row: ShownRow }) {
  const { slug } = useParams();
  const onDevice = row.state.next && row.device && !(row.deviceLink && !row.deviceLink.linked) && row.namespace === INVENTORY_NAMESPACE;
  const to = !onDevice ? undefined : row.saleRecord === false ? deviceHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!) : deviceHardwareHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!);
  const code = row.verdict?.reason;
  const why = code && HEALTH_REASON_WORDS[code] && HEALTH_REASON_WORDS[code] !== row.state.label ? HEALTH_REASON_WORDS[code] : undefined;
  // The word is cut short to fit the column; the full reason is its tooltip, as it is the badge's popover.
  return (
    <span className="fleet-health-cell" data-health={row.verdict?.health}>
      <ServerStateBadge show="health" state={row.state} nextTo={to} />
      {why && (
        <Tooltip message={row.state.reason ?? why}>
          <Text as="span" size="xs" textColor="muted" className="fleet-wide-only fleet-health-why" data-testid="fleet-plugin-server-health-why">{why}</Text>
        </Tooltip>
      )}
    </span>
  );
}

// The next step as one button to the page where it is done: the Device's Hardware & management tab, or the
// Device page for a server with no sale record. Without a Device page the step is plain text.
function NextStepCell({ row, wrap }: { row: ShownRow; wrap?: boolean }) {
  const { slug } = useParams();
  const next = row.verdict?.next ?? row.state.next;
  if (!next) return <Muted>—</Muted>;
  const linked = row.device && !(row.deviceLink && !row.deviceLink.linked) && row.namespace === INVENTORY_NAMESPACE;
  if (!linked) return <Muted>{next}</Muted>;
  const to = row.saleRecord === false ? deviceHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!) : deviceHardwareHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!);
  // A link-styled button, so the step never makes its row taller than one line of text.
  return <LinkButton as={Link} href={to} type="secondary" theme="link" size="link" className={`fleet-link${wrap ? ' h-auto whitespace-normal text-left' : ''}`} data-testid="fleet-plugin-server-next">{next}</LinkButton>;
}

// The summary's stage; without a current summary, the stage the records imply, marked as such (as the Server page's ladder).
function StageCell({ row }: { row: ShownRow }) {
  const { verdict, state } = row;
  if (verdict?.fromRecords && verdict.stage) {
    // One line: the mark, with the words in the tooltip, the accessible name and the footnote under the table.
    return <span className="inline-flex items-center gap-0.5 whitespace-nowrap" title={SERVER_PAGE.records.hint}><Pill tone={stageKeyTone(verdict.stage)} testId="fleet-plugin-capacity-stage">{STAGE_LABEL[verdict.stage]}</Pill><span aria-hidden="true" className="text-muted-foreground">{SERVER_LIST_WORDS.fromRecordsMark}</span><span className="sr-only">{SERVER_PAGE.records.hint}</span></span>;
  }
  return state.stage ? <Pill tone={stageTone(state.stage)} testId="fleet-plugin-capacity-stage">{state.stageLabel}</Pill> : <Text data-testid="fleet-plugin-capacity-stage">{state.stageLabel}</Text>;
}

// Who is using it: the reservation's project (with its marks and fix), and the bound Machine under it.
function CustomerCell({ row, onResult, onCreateMachine }: { row: ShownRow; onResult?: (result: string) => void; onCreateMachine?: CreateMachine }) {
  const { slug } = useParams();
  // Unreserved and in use: the customer is the Machine's project. While it is released, it is where the server comes from.
  const project = !row.reservedFor && !row.reservedForRef && row.machineProject;
  return (
    <span className="inline">
      {project
        ? <><ReleasedFrom row={row} /><Tooltip message={project} hidden={(row.machineProjectLabel ?? project) === project}><Link className="fleet-link" to={projectHref(`/plugins/${slug}`, project)} data-testid="fleet-plugin-capacity-machine-project">{row.machineProjectLabel ?? project}</Link></Tooltip></>
        : <ProjectCell row={row} onResult={onResult} onCreateMachine={onCreateMachine} />}
      {(row.machine || row.bindingUnknown) && <Text size="xs" textColor="muted"> · <MachineCell capacity={row} withProject={!project} /></Text>}
    </span>
  );
}

// Grouped, cells wrap inside their sized columns, the Next step button with them.
const columnsFor = (actionsOf: (row: ShownRow) => RowAction[], onResult?: (result: string) => void, onCreateMachine?: CreateMachine, location = false, wrap = false): CapacityColumn[] => [
  {
    id: 'name',
    accessorKey: 'label', size: 180,
    header: () => <span data-pin="name">{SERVER_LIST_WORDS.server}</span>,
    cell: ({ row }) => <NameCell capacity={row.original} actions={actionsOf(row.original)} />,
  },
  { id: 'stage', size: 96, header: SERVER_LIST_WORDS.stage, cell: ({ row }) => <StageCell row={row.original} /> },
  { id: 'state', size: 170, header: SERVER_LIST_WORDS.health, cell: ({ row }) => <HealthCell row={row.original} /> },
  { id: 'where', size: 120, header: SERVER_LIST_WORDS.where, cell: ({ row }) => <WhereCell row={row.original} /> },
  { id: 'serial', size: 120, header: SERVER_LIST_WORDS.serial, cell: ({ row }) => <SerialCell row={row.original} /> },
  { id: 'hardware', size: 230, header: SERVER_LIST_WORDS.hardware, cell: ({ row }) => <HardwareCell row={row.original} /> },
  { id: 'operation', size: 150, header: SERVER_LIST_WORDS.operation, cell: ({ row }) => <RowOperation row={row.original} /> },
  { id: 'reservedFor', size: 180, header: () => <><span className="fleet-wide-only">{SERVER_LIST_WORDS.customer}</span><span className="fleet-phone-only">Project</span></>, cell: ({ row }) => <CustomerCell row={row.original} onResult={onResult} onCreateMachine={onCreateMachine} /> },
  { id: 'offering', size: 150, header: SERVER_LIST_WORDS.offering, cell: ({ row }) => <OfferingCell row={row.original} /> },
  ...(location ? [LOCATION_COLUMN] : []),
  { id: 'next', size: 210, header: () => <span data-pin="next">{SERVER_LIST_WORDS.next}</span>, cell: ({ row }) => <span data-pin="next"><NextStepCell row={row.original} wrap={wrap} /></span> },
];

// ---- A site's list: who holds each server and whether anything is wrong, one line per server. ----

// Whether the server is on, by the Server page's rule: a filled dot, off a dim one, unread a hollow one. A state that is
// too old, or that an operation has run since, is an amber ring, and the label says why.
function PowerDot({ row }: { row: ShownRow }) {
  const { custodyOf, now } = useContext(OperationsContext);
  const custody = row.device && row.namespace === INVENTORY_NAMESPACE ? custodyOf?.(row.device) : undefined;
  const power = knownPower(row.power ?? {}, custody?.spec.lastResult);
  const state = power?.state === 'On' || power?.state === 'Off' ? power.state : undefined;
  const doubt = power && state && powerDoubt(power, now);
  const W = SERVER_LIST_WORDS.power;
  const words = !state ? W.unknown : doubt ? W.stale(W[state], doubt) : W[state];
  return <span className="fleet-power-dot" data-power={!state ? 'unknown' : doubt ? 'stale' : state} role="img" aria-label={words} title={words} data-testid="fleet-plugin-server-power" />;
}

// The rack and unit, linked to the rack's Elevation with the server selected; the full place is the tooltip.
function SiteWhereCell({ row }: { row: ShownRow }) {
  const { slug } = useParams();
  const rack = row.placement?.rack;
  if (!rack) return <Muted>—</Muted>;
  const position = row.placement?.position ?? row.slot?.position;
  const text = [rack.label, position !== undefined && `U${position}`].filter(Boolean).join(' · ');
  const device = row.device && row.namespace === INVENTORY_NAMESPACE && !row.planned ? row.device : undefined;
  return (
    <Link className="fleet-link fleet-site-where" to={rackElevationHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, rack.name, device)} title={placementLine(row.placement)} data-testid="fleet-plugin-server-where">
      {text}
    </Link>
  );
}

// What the hardware is: the server's hardware profile, else its processor (or GPUs), else its model. The card it opens
// lays out the server's hardware part by part (HardwareCard).
function SpecCell({ row }: { row: ShownRow }) {
  const modelLabel = row.placement?.model?.label ?? row.hardwareView?.model;
  // The height, unless the model's name already says it ("Example 2U storage").
  const height = row.placement?.height && !/\b\d+U\b/.test(modelLabel ?? '') ? `${row.placement.height}U` : undefined;
  const model = [modelLabel, height].filter(Boolean).join(' · ');
  return <HardwareCard spec={row.spec} profile={row.hardwareView?.profile} model={model || undefined} fallback={modelLabel} />;
}

// The customer: the organization, then the project, muted, each cut to a width. The whole name, the project's resource name, the offering and the reservation are the tooltip.
// A server nobody holds reads Available when it is offered, else Not for sale.
function SiteCustomerCell({ row, onResult, onCreateMachine }: { row: ShownRow; onResult?: (result: string) => void; onCreateMachine?: CreateMachine }) {
  const { slug } = useParams();
  const project = row.reservedFor ?? row.machineProject;
  if (!project) {
    if (row.reservedForRef) return <span><Muted>{`${row.reservedForRef.kind} ${row.reservedForRef.name}`}</Muted><ReclaimMark row={row} /></span>;
    if (row.bindingUnknown || row.plannedView) return <Muted>—</Muted>;
    return <Muted><span data-testid="fleet-plugin-server-unheld">{row.verdict?.stage === 'offered' ? SERVER_LIST_WORDS.available : SERVER_LIST_WORDS.notForSale}</span></Muted>;
  }
  const label = (row.reservedFor ? row.reservedForLabel : row.machineProjectLabel) ?? project;
  const { organization, project: own } = splitProjectLabel(label);
  const offering = row.facets?.offering?.label ?? row.pool;
  // The whole display name first, as the cell cuts a long one short. A short one repeats here: the cell cannot tell which it cut.
  const from = releasedFrom(row);
  const tip = [label !== project && label, `Project ${project}`, from && row.machineProject && `${from} ${row.machineProjectLabel ?? row.machineProject}`, offering && `Offering ${offering}`, row.reservedFor && (row.machine ? 'Reserved for this project' : 'Reserved, no Machine yet')].filter(Boolean).join('\n');
  return (
    <span className="fleet-site-customer">
      {!row.reservedFor && <ReleasedFrom row={row} />}
      <Tooltip message={<span className="fleet-hw-title">{tip}</span>}>
        <Link className="fleet-link" to={projectHref(`/plugins/${slug}`, project)} data-testid="fleet-plugin-server-customer">
          {organization && <><span className="fleet-site-name fleet-site-org">{organization}</span><span className="sr-only">, </span></>}
          <span className={organization ? 'fleet-site-name fleet-site-project' : 'fleet-site-name'}>{own}</span>
        </Link>
      </Tooltip>
      <ReclaimMark row={row} />
      {row.reservedFor && row.fix && <MakeUsable fix={row.fix} project={label} capacity={row} onDone={onResult} onUsable={row.usableTarget && onCreateMachine && (() => onCreateMachine(row.usableTarget!, true))} />}
    </span>
  );
}

const STATUS_ICON: Record<SiteStatusTone, typeof CircleAlert> = { fault: CircleAlert, attention: CircleHelp, operation: RefreshCw };

// Blank when the server is healthy and nothing runs on it. Otherwise the running operation, or the health reason in a few words,
// coloured by how much it matters; the full reason and the next step are the tooltip, and the words link to where the step is done.
function SiteStatusCell({ row }: { row: ShownRow }) {
  const { slug } = useParams();
  const { runningOn, now, unknown } = useContext(OperationsContext);
  const record = row.device && row.namespace === INVENTORY_NAMESPACE ? runningOn(row.device) : undefined;
  if (row.plannedView) return <span className="fleet-site-status" data-tone="planned" data-testid="fleet-plugin-server-status"><Muted>{row.plannedView.label}</Muted></span>;
  const verdict = row.verdict;
  const tone = verdict && siteStatusTone({ health: verdict.health, reason: verdict.reason, fault: row.state.tone === 'fault', operation: !!record || !!verdict.operation });
  if (!tone) return unknown ? <Muted>{OPERATIONS_WORDS.unknown}</Muted> : null;
  const Icon = STATUS_ICON[tone];
  if (tone === 'operation') {
    return (
      <span className="fleet-site-status" data-tone="operation" data-row-attention="operation" data-testid="fleet-plugin-server-status">
        <Icon size={13} aria-hidden="true" />
        {record ? <OperationLine record={record} now={now} compact /> : <Text size="sm">{OPERATION_WORDS[verdict!.operation ?? 'none']}</Text>}
      </span>
    );
  }
  const code = verdict!.reason;
  const words = (code && HEALTH_REASON_WORDS[code]) || row.state.label;
  const tip = [row.state.reason, row.state.next && `Next: ${row.state.next}`].filter(Boolean).join('\n');
  const linked = row.state.next && row.device && !(row.deviceLink && !row.deviceLink.linked) && row.namespace === INVENTORY_NAMESPACE;
  const to = linked ? (row.saleRecord === false ? deviceHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!) : deviceHardwareHref(`/plugins/${slug}`, INVENTORY_NAMESPACE, row.device!)) : undefined;
  return (
    <Tooltip message={<span className="fleet-hw-title">{tip}</span>} hidden={!tip}>
      <span className="fleet-site-status" data-tone={tone} data-row-attention={tone} tabIndex={to ? undefined : 0} data-testid="fleet-plugin-server-status">
        <Icon size={13} aria-hidden="true" />
        {to ? <Link className="fleet-link" to={to}>{words}</Link> : <span>{words}</span>}
      </span>
    </Tooltip>
  );
}

/** A site's columns: Server · Hardware · Where · Customer · Machine · Address · Status. */
const siteColumnsFor = (actionsOf: (row: ShownRow) => RowAction[], onResult?: (result: string) => void, onCreateMachine?: CreateMachine): CapacityColumn[] => [
  {
    id: 'name',
    accessorKey: 'label', size: 150,
    header: () => <span data-pin="name">{SERVER_LIST_WORDS.server}</span>,
    cell: ({ row }) => <NameCell capacity={row.original} actions={actionsOf(row.original)} lead={!row.original.plannedView && <PowerDot row={row.original} />} />,
  },
  { id: 'hardware', size: 220, header: SERVER_LIST_WORDS.hardware, cell: ({ row }) => <SpecCell row={row.original} /> },
  { id: 'where', size: 90, header: SERVER_LIST_WORDS.where, cell: ({ row }) => <SiteWhereCell row={row.original} /> },
  { id: 'customer', size: 190, header: SERVER_LIST_WORDS.customer, cell: ({ row }) => <SiteCustomerCell row={row.original} onResult={onResult} onCreateMachine={onCreateMachine} /> },
  { id: 'machine', size: 130, header: SERVER_LIST_WORDS.machine, cell: ({ row }) => (row.original.machine || row.original.bindingUnknown ? <MachineCell capacity={row.original} withProject={false} /> : null) },
  { id: 'address', size: 130, header: SERVER_LIST_WORDS.address, cell: ({ row }) => (row.original.address ? <span className="fleet-site-address" data-testid="fleet-plugin-server-address">{row.original.address}</span> : null) },
  { id: 'status', size: 200, header: SERVER_LIST_WORDS.status, cell: ({ row }) => <SiteStatusCell row={row.original} /> },
];

/** A site's Machine and Address columns no listed row has a value for: the table leaves them out. */
export function emptySiteColumns(rows: Pick<CapacityTableRow, 'machine' | 'bindingUnknown' | 'address'>[]): ('machine' | 'address')[] {
  return [
    ...(!rows.some((row) => row.machine || row.bindingUnknown) ? ['machine' as const] : []),
    ...(!rows.some((row) => row.address) ? ['address' as const] : []),
  ];
}

/** Columns that collapse when no row the table shows has a value for them. */
export type CollapsibleColumn = 'serial' | 'operation' | 'reservedFor' | 'offering';

/**
 * The Serial, Operation, Customer and Offering columns no listed row has a value for:
 * the table leaves them out. Operation stays while custody could not be read,
 * as each row then says its operation is unknown.
 */
export function emptyColumns(rows: Pick<CapacityTableRow, 'device' | 'namespace' | 'verdict' | 'reservedFor' | 'reservedForRef' | 'machine' | 'machineProject' | 'bindingUnknown' | 'fix' | 'facets' | 'pool' | 'hardwareView' | 'serial'>[], operations: Pick<RowOperations, 'runningOn' | 'unknown'>): CollapsibleColumn[] {
  const empty: CollapsibleColumn[] = [];
  const running = (row: (typeof rows)[number]) => !!row.verdict?.operation || (!!row.device && row.namespace === INVENTORY_NAMESPACE && !!operations.runningOn(row.device));
  if (!rows.some((row) => row.serial)) empty.push('serial');
  if (!operations.unknown && !rows.some(running)) empty.push('operation');
  if (!rows.some((row) => row.reservedFor || row.reservedForRef || row.machine || row.machineProject || row.bindingUnknown || row.fix)) empty.push('reservedFor');
  if (!rows.some((row) => row.facets?.offering || row.pool || row.hardwareView?.profile)) empty.push('offering');
  return empty;
}

/** Opens Mark as capacity for a planned slot, or Attach server for a planned capacity. */
export type RowDialog = (row: CapacityTableRow) => void;

/** The row menu's entries, from the actions the row allows. */
/** Put up for sale / Take off sale in a row's menu: what opens the dialog, and why it is disabled when it is. */
export interface SaleAction {
  start: (target: SaleTarget) => void;
  /** Opens Install settings, a write to the same sale record. */
  install?: (row: CapacityTableRow) => void;
  blocked?: string;
}

/** Qualify in a row's menu: what opens the dialog, and why it is disabled when it is. */
export interface QualifyAction {
  start: (target: QualifyTarget) => void;
  blocked?: string;
}

/** Wipe or Recover in a row's menu, offered only to staff who may ask for it: what opens the dialog. */
export interface EraseAction {
  start: (target: { device: string; uid: string; label: string }) => void;
}

export function capacityMenu(row: CapacityTableRow, onReserve: ((row: CapacityTableRow, mode: ReservationMode) => void) | undefined, onDelete: ((row: CapacityTableRow) => void) | undefined, onCreateMachine?: CreateMachine, onSetLocation?: SetLocation, sale?: SaleAction, onMark?: RowDialog, onAttach?: RowDialog, qualify?: QualifyAction, wipe?: EraseAction, /** Why this staff user cannot change reservations. */ reserveBlocked?: string, recover?: EraseAction): RowAction[] {
  const { actions, machineTarget } = row;
  const entries: RowAction[] = [];
  if (onMark && actions.mark) entries.push({ key: 'mark', label: 'Mark as capacity…', disabledReason: actions.mark.reason, onSelect: () => onMark(row) });
  if (onAttach && actions.attach) entries.push({ key: 'attach', label: 'Attach server…', disabledReason: actions.attach.reason, onSelect: () => onAttach(row) });
  // A planned server has no Device and is never supply: no sale control. Nor has a server without a sale record: its row's next step says what comes first.
  if (sale && row.saleRecord !== false && !row.planned) {
    const verb = saleVerb(row);
    entries.push({ key: 'sale', label: `${verb === 'putUp' ? SALE_WORDS.putUp : SALE_WORDS.takeOff}…`, disabledReason: sale.blocked ?? (row.deleting ? SALE_WORDS.deleting : undefined), onSelect: () => sale.start({ capacity: row, label: row.label }) });
    if (sale.install) entries.push({ key: 'install', label: `${INSTALL_SETTINGS_WORDS.action}…`, disabledReason: sale.blocked ?? (row.deleting ? SALE_WORDS.deleting : undefined), onSelect: () => sale.install!(row) });
  }
  // A server with or without a sale record can be qualified; it needs a Device in the inventory, and nobody using it.
  if (qualify && row.device && !row.planned && row.namespace === INVENTORY_NAMESPACE && (!row.deviceLink || row.deviceLink.linked)) {
    const unavailable = qualifyUnavailable(row.state, { machine: !!row.machine });
    const device = row.device;
    if (unavailable?.kind !== 'hidden') entries.push({ key: 'qualify', label: QUALIFY_WORDS.menu, disabledReason: qualify.blocked ?? unavailable?.reason, onSelect: () => qualify.start({ device, uid: row.liveDeviceUID, label: row.label, typedName: row.typedName }) });
  }
  // Wipe is for a free server; the row says why not from its summary, and the dialog checks the rest as the Server page does.
  if (wipe && row.device && row.liveDeviceUID && !row.planned && row.namespace === INVENTORY_NAMESPACE && (!row.deviceLink || row.deviceLink.linked)) {
    const target = { device: row.device, uid: row.liveDeviceUID, label: row.label };
    entries.push({ key: 'wipe', label: WIPE_WORDS.menu, destructive: true, disabledReason: wipeRowBlock(row.state, { machine: !!row.machine }), onSelect: () => wipe.start(target) });
  }
  // Recover is listed only while Fleet's summary says it is the next step; the dialog checks the rest as the Server page does.
  if (recover && recoveryIsNext(row.state) && row.device && row.liveDeviceUID && !row.planned && row.namespace === INVENTORY_NAMESPACE && (!row.deviceLink || row.deviceLink.linked)) {
    const target = { device: row.device, uid: row.liveDeviceUID, label: row.label };
    entries.push({ key: 'recover', label: RECOVER_WORDS.menu, destructive: true, disabledReason: row.state.operation && RECOVER_WORDS.blocked.running(row.state.operationKind), onSelect: () => recover.start(target) });
  }
  if (onSetLocation && actions.setLocation) entries.push({ key: 'set-location', label: 'Set Location…', onSelect: () => onSetLocation(row) });
  if (onCreateMachine && machineTarget) entries.push({ key: 'create-machine', label: 'Deliver a machine…', onSelect: () => onCreateMachine(machineTarget) });
  if (onReserve && actions.reserve) entries.push({ key: 'reserve', label: 'Reserve…', disabledReason: reserveBlocked ?? actions.reserve.reason, onSelect: () => onReserve(row, 'reserve') });
  if (onReserve && actions.change) entries.push({ key: 'change', label: 'Edit reservation…', disabledReason: reserveBlocked ?? actions.change.reason, onSelect: () => onReserve(row, 'change') });
  if (onReserve && actions.release) entries.push({ key: 'release', label: 'Release reservation…', disabledReason: reserveBlocked ?? actions.release.reason, onSelect: () => onReserve(row, 'release') });
  if (onReserve && actions.takeBack) entries.push({ key: 'take-back', label: 'Take server back…', destructive: true, disabledReason: reserveBlocked, onSelect: () => onReserve(row, 'take-back') });
  // Deleting ends the reservation, so Fleet asks for the same permission; an unreserved server needs none.
  const deleteBlocked = reserveBlocked && (row.reservedFor || row.reservedForRef || row.adopted) ? RESERVE_WORDS.deleteEnds(reserveBlocked) : undefined;
  if (onDelete && actions.delete) entries.push({ key: 'delete', label: 'Delete…', destructive: true, disabledReason: deleteBlocked ?? actions.delete.reason, onSelect: () => onDelete(row) });
  return entries;
}

/** A row's key in the table and in the bulk selection: a server with no sale record is keyed by its Device. */
export const capacityRowKey = (capacity: Pick<CapacityTableRow, 'saleRecord' | 'namespace' | 'name' | 'slot'>) => `${capacity.saleRecord === false ? (capacity.slot ? 'slot:' : 'device:') : ''}${capacity.namespace ?? ''}/${capacity.name}`;
const rowId = capacityRowKey;

/** The bulk selection the table shows as a checkbox column (slice P3). */
export interface TableSelection {
  selected: ReadonlySet<string>;
  /** Selects or clears these rows. */
  set: (keys: string[], on: boolean) => void;
}

// The selection reaches the checkboxes through context, so the column definitions stay the same object across
// renders: datum-ui rebuilds the table's columns when they change, which would remount every checkbox.
const SelectionContext = createContext<{ selection: TableSelection; keys: string[] } | undefined>(undefined);

function SelectAllBox() {
  const context = useContext(SelectionContext);
  if (!context) return null;
  const { selection, keys } = context;
  const on = keys.filter((key) => selection.selected.has(key)).length;
  return <Checkbox checked={on > 0 && on === keys.length ? true : on > 0 ? 'indeterminate' : false} onCheckedChange={(value) => selection.set(keys, value === true)} aria-label={BULK_WORDS.selectShown} data-testid="fleet-plugin-select-all" />;
}

function SelectRowBox({ row }: { row: ShownRow }) {
  const context = useContext(SelectionContext);
  if (!context) return null;
  const key = rowId(row);
  return <Checkbox checked={context.selection.selected.has(key)} onCheckedChange={(value) => context.selection.set([key], value === true)} aria-label={BULK_WORDS.selectRow(row.shown)} data-testid="fleet-plugin-select-row" />;
}

/** datum-ui's selection column (createSelectionColumn), its checkboxes bound to the page's selection. */
const SELECTION_COLUMN = {
  renderHeader: () => <SelectAllBox />,
  renderCell: ({ row }: { row: { original: ShownRow } }) => <SelectRowBox row={row.original} />,
};

/**
 * What runs on each Device, from custody (slice P4), and the page's one clock,
 * so every row reads its operation at the same instant. `unknown` when
 * custody could not be read: a row then says so, never "nothing running".
 * `custodyOf` is the same read's custody of a listed Device, for its power.
 */
export interface RowOperations { runningOn: (device: string) => OperationRecord | undefined; custodyOf?: (device: string) => DeviceCustody | undefined; now: number; unknown: boolean }
export const OperationsContext = createContext<RowOperations>({ runningOn: () => undefined, now: 0, unknown: false });

/** The row's running operation through operationView, as the Server page and Operations show it; else the summary's word. */
function RowOperation({ row }: { row: ShownRow }) {
  const { runningOn, now, unknown } = useContext(OperationsContext);
  const record = row.device && row.namespace === INVENTORY_NAMESPACE ? runningOn(row.device) : undefined;
  return <OperationCell record={record} now={now} fallback={unknown ? OPERATIONS_WORDS.unknown : OPERATION_WORDS[row.verdict?.operation ?? 'none']} />;
}

/**
 * The grouped table. datum-ui's GroupedTable draws every row of every group,
 * a closed group's too (hidden at height 0), so 2,000 servers grouped would
 * draw 2,000 rows. Only open groups hand it their rows: closing a group drops
 * its rows, opening one draws them. Selecting all then selects the rows in
 * open groups, as the ungrouped table's selects the page shown.
 */
function GroupedServers({ groups, columns, selection, empty, layout }: {
  groups: { id: string; title: ReactNode; rows: ShownRow[] }[];
  layout: 'all' | 'site';
  columns: CapacityColumn[];
  selection?: TableSelection;
  empty: ReactNode;
}) {
  const [open, setOpen] = useState<string[]>(() => {
    const total = groups.reduce((sum, group) => sum + group.rows.length, 0);
    return total <= OPEN_GROUP_ROWS ? groups.map((group) => group.id) : groups.slice(0, 1).filter((group) => group.rows.length <= OPEN_GROUP_ROWS).map((group) => group.id);
  });
  const { drawn, selectable } = useMemo(() => {
    const isOpen = new Set(open);
    const drawn = groups.map((group) => (isOpen.has(group.id) ? group : { ...group, rows: [] }));
    // With every group closed datum-ui would draw only the empty message, so the first
    // group keeps one row, hidden inside it, and that row can never be selected.
    if (!drawn.some((group) => group.rows.length) && groups[0]?.rows.length) drawn[0] = { ...drawn[0], rows: groups[0].rows.slice(0, 1) };
    return { drawn, selectable: groups.filter((group) => isOpen.has(group.id)).flatMap((group) => group.rows) };
  }, [groups, open]);
  return (
    // GroupedTable draws its own frame and scrolls sideways below the columns' sized width.
    <div className="fleet-server-pins" data-testid="fleet-plugin-capacity-table" data-grouped="true" data-layout={layout}>
      <GroupedTable
        cellClassName="whitespace-normal px-2 py-1"
        columns={columns}
        groups={drawn}
        getRowId={rowId}
        {...(selection && {
          // datum-ui's grouped table adds its own checkbox column when row selection is on; it is controlled from the page's selection.
          enableRowSelection: true,
          rowSelection: Object.fromEntries(selectable.filter((row) => selection.selected.has(rowId(row))).map((row) => [rowId(row), true])),
          onRowSelectionChange: (update: Record<string, boolean> | ((old: Record<string, boolean>) => Record<string, boolean>)) => {
            const old = Object.fromEntries(selectable.filter((row) => selection.selected.has(rowId(row))).map((row) => [rowId(row), true]));
            const next = typeof update === 'function' ? update(old) : update;
            const keys = selectable.map(rowId);
            selection.set(keys.filter((key) => next[key] && !old[key]), true);
            selection.set(keys.filter((key) => old[key] && !next[key]), false);
          },
        })}
        expanded={open}
        onExpandedChange={setOpen}
        empty={empty}
      />
    </div>
  );
}

/** Rows a page of the ungrouped table shows. */
export const SERVER_PAGE_SIZE = 50;

/** Groups larger than this start closed, so a grouped fleet opens on its group headers. */
const OPEN_GROUP_ROWS = 200;

export function CapacityTable({
  capacities,
  groups,
  bare = false,
  onDelete,
  onReserve,
  reserveBlocked,
  onClear,
  onResult,
  onCreateMachine,
  onSetLocation,
  onMark,
  onAttach,
  sale,
  qualify,
  wipe,
  recover,
  selection,
  omitColumns,
  columnRows,
  layout = 'all',
}: {
  capacities: CapacityTableRow[];
  /** Opens Mark as capacity for a planned slot. */
  onMark?: RowDialog;
  /** Opens Attach server for a planned capacity whose server arrived. */
  onAttach?: RowDialog;
  /** The rows in groups (Group by); absent, one paged table. */
  groups?: ServerGroup<CapacityTableRow>[];
  /** Inside a panel that draws the frame: no border of its own. */
  bare?: boolean;
  onDelete: (capacity: CapacityTableRow) => void;
  onReserve?: (capacity: CapacityTableRow, mode: ReservationMode) => void;
  /** Why this staff user cannot change reservations, or undefined when they can. */
  reserveBlocked?: string;
  /** Says what a row's own action (Open to project) did. */
  onResult?: (result: string) => void;
  /** Opens Deliver a machine for a reserved server with none. */
  onCreateMachine?: CreateMachine;
  /** Opens Set Location for a server without one. */
  onSetLocation?: SetLocation;
  /** Opens Put up for sale / Take off sale. */
  sale?: SaleAction;
  /** Opens Qualify. */
  qualify?: QualifyAction;
  /** Opens Wipe. */
  wipe?: EraseAction;
  /** Opens Recover. */
  recover?: EraseAction;
  /** Clears the filters; offered when they leave nothing to show. */
  onClear?: () => void;
  /** The bulk selection; absent, the table has no checkbox column. */
  selection?: TableSelection;
  /** Columns a page leaves out by id, such as a site's page leaving out Operation. Keep it a stable array. */
  omitColumns?: readonly string[];
  /** Every server the page lists before search and filters: which columns collapse is read from these, so filtering never changes the columns. */
  columnRows?: CapacityTableRow[];
  /** A site's page lists who holds each server and its status (siteColumnsFor); All servers keeps its own columns. */
  layout?: 'all' | 'site';
}) {
  const colliding = useMemo(() => collidingLabels(capacities.map((capacity) => capacity.label)), [capacities]);
  const shownOf = useMemo(() => (capacity: CapacityTableRow): ShownRow => ({ ...capacity, shown: distinctLabel(capacity.label, capacity.name, colliding) }), [colliding]);
  const rows = useMemo<ShownRow[]>(() => capacities.map(shownOf), [capacities, shownOf]);
  // Like the collapsing columns, Location is read from every listed server, so filtering never changes the columns.
  const location = spansLocations(columnRows ?? capacities);
  const saleStart = sale?.start;
  const saleInstall = sale?.install;
  const saleBlocked = sale?.blocked;
  const operations = useContext(OperationsContext);
  // A string, so the columns are rebuilt only when which ones collapse changes.
  const collapsed = (layout === 'site' ? emptySiteColumns(columnRows ?? capacities) : emptyColumns(columnRows ?? capacities, operations)).join(' ');
  const qualifyStart = qualify?.start;
  const qualifyBlocked = qualify?.blocked;
  const wipeStart = wipe?.start;
  const recoverStart = recover?.start;
  const withActions = useMemo<CapacityColumn[]>(
    () => {
      const actionsOf = (row: ShownRow) => capacityMenu(row, onReserve, onDelete, onCreateMachine, onSetLocation, saleStart && { start: saleStart, install: saleInstall, blocked: saleBlocked }, onMark, onAttach, qualifyStart && { start: qualifyStart, blocked: qualifyBlocked }, wipeStart && { start: wipeStart }, reserveBlocked, recoverStart && { start: recoverStart });
      const columns = layout === 'site' ? siteColumnsFor(actionsOf, onResult, onCreateMachine) : columnsFor(actionsOf, onResult, onCreateMachine, location, !!groups);
      return columns.filter((column) => !omitColumns?.includes(column.id ?? '') && !collapsed.split(' ').includes(column.id ?? ''));
    },
    [onDelete, onReserve, reserveBlocked, onResult, onCreateMachine, onSetLocation, saleStart, saleInstall, saleBlocked, qualifyStart, qualifyBlocked, wipeStart, recoverStart, onMark, onAttach, location, !!groups, omitColumns, collapsed, layout]
  );
  const empty = (
    <span className="flex flex-col items-center gap-2 py-8" data-testid="fleet-plugin-capacity-no-match">
      <Text textColor="muted">Nothing matches these filters.</Text>
      {onClear && (
        <Button type="secondary" theme="outline" size="small" htmlType="button" onClick={onClear}>
          Clear filters
        </Button>
      )}
    </span>
  );
  const grouped = useMemo(
    () =>
      groups?.map((group) => ({
        id: group.id,
        // The counts follow the title, as in the design, so they stay in view when the table scrolls sideways.
        title: (
          <span className="inline-flex flex-wrap items-baseline gap-3">
            <span data-testid="fleet-plugin-server-group-title">{group.title}</span>
            <Text size="xs" textColor="muted" weight="normal" data-testid="fleet-plugin-server-group-meta" data-count={group.rows.length}>
              {[SERVER_LIST_WORDS.servers(group.rows.length), ...group.stages.map((stage) => `${stage.count.toLocaleString('en-US')} ${stage.label}`)].join(' · ')}
            </Text>
          </span>
        ),
        rows: [...group.rows].sort((a, b) => a.label.localeCompare(b.label, undefined, { numeric: true })).map(shownOf),
      })),
    [groups, shownOf]
  );
  if (grouped) {
    // Remount when the grouping changes, so its open groups start over.
    return <GroupedServers key={grouped.map((group) => group.id).join('|')} groups={grouped} columns={withActions} selection={selection} empty={empty} layout={layout} />;
  }
  const selectionValue = selection && { selection, keys: rows.map(rowId) };
  return (
    <SelectionContext.Provider value={selectionValue}>
      <DataTable.Client
        data={rows}
        columns={withActions}
        getRowId={rowId}
        {...(selection && { enableRowSelection: SELECTION_COLUMN })}
        pageSize={SERVER_PAGE_SIZE}
        defaultSort={[{ id: 'name', desc: false }]}
        className="space-y-2">
        {/* Its own component, so the scroll fade follows the frame DataTable mounts, not one before it. */}
        <ScrollFrame className={`fleet-table fleet-phone-columns fleet-server-pins overflow-hidden${bare ? '' : ' rounded-lg border'}`} data-testid="fleet-plugin-capacity-table" data-select={selection ? '' : undefined} data-layout={layout}>
          {/* datum-ui's compact density, one step tighter: a server per 32 px line, as the reference lists. */}
          <DataTable.Content emptyMessage={empty} density="compact" headerCellClassName="h-8 px-2" cellClassName="px-2 py-1" />
        </ScrollFrame>
        {layout !== 'site' && rows.some((row) => row.verdict?.fromRecords) && <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-from-records-note">{SERVER_LIST_WORDS.fromRecordsNote}</Text>}
        {rows.length > SERVER_PAGE_SIZE && <DataTable.Pagination />}
      </DataTable.Client>
    </SelectionContext.Provider>
  );
}

// ---- Filters and summary ----

export interface CapacityFilters {
  search: string;
  /** A project, from a link: its reservation or its Machine's project. */
  project: string;
  /** A pool, from an offering's link. */
  pool: string;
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
      (!filters.server || serverKey(row) === filters.server) &&
      matchesCapacitySearch(row, filters.search)
  );
}

/** The search box: it keeps its own text and applies it after a typing pause, or at once on Enter. */
export function ServerSearch({ search, onSearch }: { search: string; onSearch: (value: string) => void }) {
  const { draft, change, flush } = useSearchDraft(search, onSearch);
  return (
    <Label className="inventory-search fleet-capacity-search">
      <Search size={18} aria-hidden="true" />
      <Input type="search" aria-label="Search servers" placeholder="Search servers…" value={draft} onChange={(event) => change(event.target.value)} onKeyDown={(event) => { if (event.key === 'Enter') flush(); }} />
    </Label>
  );
}
