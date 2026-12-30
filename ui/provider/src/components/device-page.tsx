// The Device page for a network, power or passive Device: the Server page's
// header and cards (server-cards/), one card per topic and no tabs. The
// cards follow the Device's function and the fields Fleet records for it:
// network gets Ports and cabling (the Server page's component view), power gets Outlets and feeds, both get
// Management when an address is recorded; passive gets Identity and Location
// only. History, with All operations, and Records sit collapsed at the bottom. Words come from ui/shared/wording.ts.
import { Text } from '@datum-cloud/datum-ui/typography';
import { useMemo, type ReactNode } from 'react';
import { Link } from 'react-router';
import { DEVICE_PAGE, HEALTH_WORDS, SERVER_PAGE } from '../../../shared/wording';
import type { PhysicalComponent } from '../../../shared/fleet-api';
import type { RawDevice } from '../inventory';
import { typeTitle } from '../lib/device-connections';
import { conditionChips } from '../lib/device-discovery';
import { deviceCatalog, effectiveFunction, FUNCTION_LABEL, listedTypes } from '../lib/hardware-catalog';
import { portRows, type PortRow } from '../lib/server-page';
import type { ServerHealth } from '../lib/server-status';
import { BmcChip } from './device-discovery';
import { DevicePowerControl, PowerReading, usePowerReading } from './device-power';
import { Pill, healthTone } from './fleet-ui';
import type { DetailHelpers, DetailView } from './inventory-record-detail';
import { drawWords } from './power-feed-path';
import { readingWords, useTelemetry } from './power-telemetry';
import { ServerHistory } from './server-history';
import { AddressTable, AllOperations, blank, CardTable, cardId, CollapsibleCard, Facts, HEALTH_KEY, IdentityCard, LocationCard, muted, NONE, or, RecordHeader } from './server-cards';
import { SiteSection } from './site-page';
import './server-page.css';

const W = DEVICE_PAGE;
const C = SERVER_PAGE.cards;
type DeviceFunction = NonNullable<ReturnType<typeof effectiveFunction>>;
const CONDITIONS = ['Reachable', 'Authenticated', 'IdentityMatched'];

/** The Device's function: its own, else its hardware model's class. Unclassified reads as undefined. */
function deviceFunction(device: RawDevice, helpers: DetailHelpers): DeviceFunction | undefined {
  return effectiveFunction(device, listedTypes(helpers.inventory)) ?? undefined;
}

/** Health from the BMC's discovery conditions, the only health Fleet reads for a Device that is not a server. */
export function deviceHealth(device: RawDevice): ServerHealth {
  const chips = conditionChips(device).filter(chip => CONDITIONS.includes(chip.type));
  if (!device.status?.conditions?.length) return 'Unknown';
  if (chips.some(chip => chip.status === 'False')) return 'NeedsAction';
  return chips.every(chip => chip.status === 'True') ? 'OK' : 'Unknown';
}

/** The header's one action: Power, only when the Device has a BMC to send it to. */
export function DeviceActions({ device }: { device: RawDevice }) {
  if (!device.spec.bmc) return null;
  return <div className="flex flex-wrap items-center gap-2" role="group" aria-label={W.actions.label} data-testid="fleet-plugin-device-actions">
    <DevicePowerControl device={device} menu label={W.actions.power} />
  </div>;
}

/** The header: back link, name with its kind and health, then model · location · power. */
export function DeviceHeader({ device, helpers, title, back, backLabel, headingRef }: { device: RawDevice; helpers: DetailHelpers; title: string; back: string; backLabel: string; headingRef?: React.Ref<HTMLDivElement> }) {
  const fn = deviceFunction(device, helpers);
  const health = deviceHealth(device);
  const telemetry = useTelemetry();
  const draw = drawWords(telemetry.source, telemetry.now, device);
  const reading = usePowerReading(device);
  const power = reading ? <PowerReading reading={reading} /> : (draw.freshness === 'missing' ? undefined : draw.text);
  const lifecycle = device.spec.lifecycle && device.spec.lifecycle !== 'Active' ? device.spec.lifecycle : undefined;
  return <RecordHeader device={device} helpers={helpers} title={title} back={back} backLabel={backLabel} headingRef={headingRef} scope="device" power={power}
    actions={device.spec.bmc ? <DeviceActions device={device} /> : undefined}
    badges={<>
      {fn && <Pill tone="info">{FUNCTION_LABEL[fn]}</Pill>}
      {lifecycle && <Pill tone={lifecycle === 'Retired' ? 'unknown' : 'attention'}>{lifecycle}</Pill>}
      <span title={device.status?.conditions?.length ? W.health.fromBmc : W.health.none}><Pill tone={healthTone(health)}>{HEALTH_WORDS[HEALTH_KEY[health]].staff}</Pill></span>
    </>} />;
}

function Peer({ row, helpers }: { row: PortRow; helpers: DetailHelpers }) {
  const text = row.peerRecord ? <Link to={helpers.href(row.peerRecord.kind, row.peerRecord.namespace, row.peerRecord.name)}>{row.peer}</Link> : row.peer;
  return <span data-attention={row.attention} className={row.attention === 'conflict' ? 'text-destructive' : row.attention ? 'text-muted-foreground' : undefined}>{text}</span>;
}

const POWER_PORTS: PhysicalComponent['type'][] = ['PowerInlet', 'PowerOutlet'];

/** Each inlet's feed and each outlet's load, from Cable records, with the draw telemetry reports. */
function OutletsCard({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const O = W.outlets;
  const rows = useMemo(() => portRows(device, helpers.inventory, POWER_PORTS), [device, helpers.inventory]);
  const { source, now } = useTelemetry();
  const recorded = (device.spec.components ?? []).some(component => POWER_PORTS.includes(component.type));
  if (!recorded) return null;
  const draw = (componentID: string) => readingWords(source.read({ kind: 'Device', namespace: device.metadata.namespace, name: device.metadata.name, componentID }), now) ?? undefined;
  // Inlets first: what feeds the PDU, then what it powers.
  const ordered = rows && [...rows].sort((a, b) => Number(a.type === 'PowerOutlet') - Number(b.type === 'PowerOutlet'));
  return <SiteSection id={cardId('device', 'outlets')} title={O.title} count={rows?.length} testId="fleet-plugin-device-outlets">
    {ordered?.length && ordered.every(row => row.attention === 'none') ? <Text as="p" size="sm" textColor="muted" className="border-b px-4 py-2" data-testid="fleet-plugin-device-no-cables">{O.noCables}</Text> : null}
    {!ordered ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{O.peersUnknown}</Text>
      : <CardTable label={O.title} rows={ordered} rowKey={row => row.componentID} columns={[
        { head: O.port, cell: row => <span className="font-medium">{row.port}</span> },
        { head: O.type, cell: row => typeTitle(row.type, 1) },
        { head: O.powers, cell: row => <Peer row={row} helpers={helpers} />, empty: row => row.attention === 'none' },
        { head: O.cable, cell: row => muted(row.cable), empty: row => !row.cable },
        { head: O.draw, cell: row => muted(draw(row.componentID)), empty: row => blank(draw(row.componentID)) },
      ]} />}
  </SiteSection>;
}

/** The management address and provider host, when recorded, with the BMC's state, then the Device's addresses. */
function ManagementCard({ device }: { device: RawDevice }) {
  const M = W.management;
  const { bmc, providerHostRef } = device.spec;
  if (!bmc && !providerHostRef && !device.spec.addresses?.length) return null;
  return <SiteSection id={cardId('device', 'management')} title={M.title} testId="fleet-plugin-device-management">
    <Facts rows={[
      { label: M.address, value: or(bmc?.endpoint && <code className="break-all text-xs">{bmc.endpoint}</code>) },
      ...(providerHostRef ? [{ label: M.providerHost, value: <code className="break-all text-xs">{`${providerHostRef.system}/${providerHostRef.type}/${providerHostRef.id}`}</code> }] : []),
      ...(device.status?.conditions?.length ? [{ label: M.bmc, value: <dl className="contents"><BmcChip device={device} /></dl> }] : []),
    ]} />
    <AddressTable device={device} className="border-t" />
  </SiteSection>;
}

function RecordsFacts({ device }: { device: RawDevice }) {
  const R = W.records;
  return <Facts rows={[
    { label: R.device, value: <code>{device.metadata.name}</code> },
    { label: R.model, value: device.spec.deviceTypeRef ? <code>{device.spec.deviceTypeRef.name}</code> : NONE },
    { label: R.slot, value: <code>{device.spec.claimRef.name}</code> },
  ]} />;
}

/**
 * Every card for this Device's function, in page order. `components` is the
 * Device page's picture and component table, each port with its Cable and
 * peer: the network Device's Ports and cabling card, as on the Server page.
 */
export function DeviceCards({ device, helpers, components, locationEditor }: { device: RawDevice; helpers: DetailHelpers; components: ReactNode; locationEditor?: ReactNode }) {
  const fn = deviceFunction(device, helpers);
  const active = fn !== 'passive';
  const ports = !!device.spec.components?.length || !!deviceCatalog(device, helpers.inventory)?.model.spec.componentTemplates?.length;
  return <div className="fleet-server-cards fleet-device-cards" data-testid="fleet-plugin-device-cards">
    <IdentityCard device={device} helpers={helpers} scope="device" />
    <LocationCard device={device} helpers={helpers} editor={locationEditor} scope="device" />
    {active && <ManagementCard device={device} />}
    {active && fn !== 'power' && ports && <div className="fleet-server-card-full"><SiteSection id={cardId('device', 'ports')} title={W.ports.title} testId="fleet-plugin-device-ports"><div className="min-w-0 px-4 py-3">{components}</div></SiteSection></div>}
    {active && fn !== 'network' && <div className="fleet-server-card-full"><OutletsCard device={device} helpers={helpers} /></div>}
    <div className="fleet-server-card-full"><CollapsibleCard id={cardId('device', 'history')} title={C.history.title} testId="fleet-plugin-device-history-card"><div className="px-4 py-3"><ServerHistory device={device} bare /></div>{active && <AllOperations device={device} />}</CollapsibleCard></div>
    <div className="fleet-server-card-full"><CollapsibleCard id={cardId('device', 'records')} title={C.records.title} testId="fleet-plugin-device-records"><RecordsFacts device={device} /></CollapsibleCard></div>
  </div>;
}

/**
 * The page for a Device that is not a server, built on the Device page's
 * issues (deviceDetail). There are no tabs; an issue about the location links
 * to the Location card, and any other issue has no link.
 */
export function deviceCardsDetail(device: RawDevice, helpers: DetailHelpers, base: DetailView, locationEditor?: ReactNode): DetailView {
  return {
    summary: undefined,
    issues: base.issues.map(issue => !issue.tab ? issue : { ...issue, tab: undefined, href: issue.tab === 'location' ? `#${cardId('device', 'location')}` : undefined }),
    primary: <DeviceCards device={device} helpers={helpers} components={base.primary} locationEditor={locationEditor} />,
    tabs: [],
    about: base.about,
  };
}
