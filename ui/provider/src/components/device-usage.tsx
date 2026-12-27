// The Device page's capacity strip, under the identity facts: whether the
// server is sellable, its pool, who it is reserved for, the Machine on it and
// the offerings that sell its pool. A server that is not capacity yet offers
// Register capacity, or lists what is missing to register it. Devices that are
// not servers show nothing. See "Device page: capacity" in
// docs/development/staff-inventory-ui.md.
import { CircleDashed, Info } from 'lucide-react';
import { useState, type ReactNode } from 'react';
import { Button } from '@datum-cloud/datum-ui/button';
import { Link, useLocation } from 'react-router';
import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { deviceUsage, offeringsFor, useDeviceCapacity, type DeviceCapacityRead, type Usage } from '../lib/device-capacity';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { capacityHref, machineHref, offeringHref, projectHref } from '../lib/links';
import { useProjectLabels } from '../lib/reservation';
import { selectsBeyondPool, type MachineCapacity } from '../types';
import { CreateCapacityDialog } from './create-capacity-dialog';
import { SetLocationDialog } from './set-location-dialog';
import { labelWithModel } from '../lib/display-names';
import { useTabHref } from './inventory-record-layout';
import { ServerStateBadge, StatePopover } from './state-popover';
import { recordView, releasedFrom } from '../lib/server-page';
import { STAGE_LABEL } from '../lib/server-status';
import { INSTALL_SETTINGS_WORDS as I, SALE_WORDS, SERVER_PAGE } from '../../../shared/wording';
import { targetProblem } from '../lib/install-settings';
import { InstallSettingsDialog } from './install-settings-dialog';
import { useSalePermission } from './sale-dialog';

/** The plugin's mount path, `/plugins/<slug>`, from the current address. */
export function pluginBase(pathname: string): string {
  return pathname.match(/^\/plugins\/[^/]+/)?.[0] ?? '';
}

function Fact({ label, hidden, children }: { label: string; hidden?: boolean; children: ReactNode }) {
  return <div><dt className={hidden ? 'inventory-visually-hidden' : undefined}>{label}</dt><dd>{children}</dd></div>;
}

/** A muted word whose reason opens from a button beside it, by tap, click or keyboard. */
function Reasoned({ text, reason, className }: { text: ReactNode; reason?: string; className?: string }) {
  if (!reason) return <span className={className}>{text}</span>;
  return <span className={className}>{text}<StatePopover label={<Info size={13} aria-hidden="true" />} labelText="Why" reason={reason} /></span>;
}

/**
 * Fleet's summary as the Servers page shows it, for capacity, whose next step opens this
 * page's Hardware & management tab; a server not registered as capacity gets
 * a badge of its own.
 */
export function UsageBadge({ usage, records }: { usage: Usage; records?: { stage: keyof typeof STAGE_LABEL } }) {
  const tabHref = useTabHref();
  // Without a current summary, the stage the records imply, marked as such, as the Server page's ladder shows it.
  if (usage.state && !usage.state.current && records) {
    const state = { ...usage.state, stage: records.stage, stageLabel: STAGE_LABEL[records.stage] };
    return <span className="inventory-usage-badge" data-from="records">
      <ServerStateBadge state={state} />
      <span className="inventory-muted"> · {SERVER_PAGE.records.hint}</span>
    </span>;
  }
  if (usage.state) return <span className="inventory-usage-badge"><ServerStateBadge state={usage.state} nextTo={usage.state.next ? tabHref('hardware') : undefined} /></span>;
  return (
    <span className="inventory-usage-badge">
      <StatePopover label={usage.label} badge={usage.tone} reason={usage.reason ?? usage.label} next={usage.next ? { text: usage.next } : undefined} testId="fleet-plugin-usage-state" data={{ state: usage.key }} />
    </span>
  );
}

// The server's Location, set or changed in place: a Machine is given only a server in its own Location.
function LocationFact({ capacity, server, onWritten }: { capacity: MachineCapacity; server: string; onWritten: () => void }) {
  const [open, setOpen] = useState(false);
  const verb = capacity.location ? 'Change' : 'Set';
  return <Fact label="Location">
    {capacity.location
      ? <span>{capacity.location}</span>
      : <Reasoned className="inventory-muted" text="None" reason="No location: no Machine can be given this server" />}
    {!capacity.deleting && <> <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" aria-label={`${verb} Location`} data-testid="fleet-plugin-device-location-edit" onClick={() => setOpen(true)}>{verb}</Button></>}
    <SetLocationDialog capacity={open ? { ...capacity, label: server } : undefined} onClose={() => setOpen(false)} onDone={onWritten} />
  </Fact>;
}

// Whether a customer can install an operating system here, and the action that sets it. A planned server has neither.
function InstallFact({ capacity, device, server, onWritten }: { capacity: MachineCapacity; device: Device; server: string; onWritten: () => void }) {
  const [open, setOpen] = useState(false);
  const denied = useSalePermission(capacity.namespace, !capacity.planned);
  if (capacity.planned) return null;
  const target = capacity.installTarget;
  const problem = target && targetProblem(target, device);
  const blocked = denied ?? (capacity.deleting ? SALE_WORDS.deleting : undefined);
  return <Fact label={I.row}>
    <span data-testid="fleet-plugin-device-installs" data-state={!target ? 'empty' : problem ? 'unusable' : 'set'}>
      {!target ? <Reasoned className="inventory-muted" text={I.notSetUp} reason={I.notSetUpReason} />
        : problem ? <Reasoned text={I.setUpUnusable} reason={I.unusable(problem)} />
          : <Reasoned text={I.setUp} reason={I.target(target.targetDiskSerial, target.bootInterface)} />}
    </span>{' '}
    <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" disabled={!!blocked} title={blocked} data-testid="fleet-plugin-device-install-edit" onClick={() => setOpen(true)}>{I.action}</Button>
    <InstallSettingsDialog server={open ? { name: capacity.name, namespace: capacity.namespace, label: server } : undefined} onClose={() => setOpen(false)} onDone={onWritten} />
  </Fact>;
}

function CapacityFacts({ capacity, device, read, base, server }: { capacity: MachineCapacity; device: Device; read: DeviceCapacityRead; base: string; server: string }) {
  const label = useProjectLabels([capacity.reservedFor, capacity.machineProject]);
  const offerings = read.offerings && offeringsFor(capacity, read.offerings);
  const from = releasedFrom(capacity)?.toLowerCase();
  const machineProject = capacity.machineProject && (from || capacity.machineProject !== capacity.reservedFor) ? label(capacity.machineProject) : undefined;
  return <>
    <Fact label="Pool">{capacity.pool
      ? <Link to={capacityHref(base, capacity.pool)}>{capacity.pool}</Link>
      : <Reasoned className="inventory-muted" text="—" reason="No pool label: no offering can sell it" />}</Fact>
    <LocationFact capacity={capacity} server={server} onWritten={read.refetch} />
    <InstallFact capacity={capacity} device={device} server={server} onWritten={read.refetch} />
    {capacity.reservedFor && <Fact label="Reserved for">
      <Link to={projectHref(base, capacity.reservedFor)}>{label(capacity.reservedFor)}</Link>
    </Fact>}
    {capacity.bindingUnknown
      ? <Fact label="Machine"><Reasoned className="inventory-muted" text="Unknown" reason="Allocations could not be read, or more than one names this server" /></Fact>
      : capacity.machine && <Fact label="Machine">
        {capacity.machineProject
          ? <Link to={machineHref(base, capacity.machineProject, capacity.machineNamespace ?? '', capacity.machine)}>{capacity.machine}</Link>
          : <span>{capacity.machine}</span>}
        {machineProject && <> · {from && `${from} `}<Link to={projectHref(base, capacity.machineProject!)}>{machineProject}</Link></>}
      </Fact>}
    {read.offeringsError
      ? <Fact label="Offerings"><Reasoned className="inventory-muted" text="Unreadable" reason={`Offerings: ${read.offeringsError.status === 403 ? 'permission denied' : 'read failed'} (${read.offeringsError.status})`} /></Fact>
      : offerings && capacity.pool && <Fact label="Offerings">{offerings.length
        ? offerings.map((offering, index) => <span key={offering.name}>{index > 0 && ', '}<Link to={offeringHref(base, offering.name)} aria-label={selectsBeyondPool(offering) ? `${offering.label}: its selector also narrows by other labels` : offering.label}>{offering.label}</Link></span>)
        : <Reasoned className="inventory-muted" text="None" reason={`No offering selects pool ${capacity.pool}`} />}</Fact>}
  </>;
}

/**
 * The capacity strip. `devices` is every listed Device, so a shared hardware
 * identity is found as the registration form finds it.
 */
export function DeviceUsage({ device, devices, types }: { device: Device; devices: Device[]; types: PhysicalRecord[] | undefined }) {
  const read = useDeviceCapacity(true);
  const { pathname } = useLocation();
  const base = pluginBase(pathname);
  const own = device.metadata.namespace === INVENTORY_NAMESPACE ? read.byDevice?.get(device.metadata.name)?.[0] ?? read.bySlot?.get(device.spec.claimRef?.name ?? '') : undefined;
  const projectLabel = useProjectLabels([own?.reservedFor, own?.machineProject]);
  const entry = deviceUsage(device, read, devices, { projectLabel }, types);
  if (!entry) return null;
  return <dl className="inventory-fact-strip inventory-usage" aria-label="Sale" data-testid="fleet-plugin-device-usage">
    {entry.kind === 'pending' && <Fact label="Sale"><span className="inventory-muted" aria-busy="true">Checking…</span></Fact>}
    {entry.kind === 'unreadable' && <Fact label="Sale"><Reasoned className="inventory-muted" text="Unreadable" reason={entry.reason} /></Fact>}
    {entry.kind === 'capacity' && <>
      <Fact label="Sale"><UsageBadge usage={entry.usage} records={recordView(device, entry.capacity)} /></Fact>
      <CapacityFacts capacity={entry.capacity} device={device} read={read} base={base} server={labelWithModel(device)} />
    </>}
    {entry.kind === 'none' && <>
      <Fact label="Sale"><UsageBadge usage={entry.usage} /></Fact>
      {entry.steps.length === 0
        ? <Fact label="Register" hidden><span className="inventory-usage-action"><CreateCapacityDialog initialDevice={{ namespace: device.metadata.namespace ?? INVENTORY_NAMESPACE, name: device.metadata.name }} onRegistered={read.refetch} /></span></Fact>
        : <Fact label="To register" hidden><ul className="inventory-usage-steps" aria-label="To register">
          {entry.steps.map(step => <li key={step.todo}><CircleDashed size={12} aria-hidden="true" /><StatePopover label={step.todo} attention="unavailable" reason={step.reason} /></li>)}
        </ul></Fact>}
    </>}
  </dl>;
}
