// The server page: a condensed header with
// the name, badges, model, location and power, then every fact as a card of
// one kind, the site page's SiteSection on datum-ui Card. One card per topic,
// in page order: Identity, Location and Power and health; Network and
// Lifecycle; Recent operations; Hardware, Power feeds and Firmware; Components
// and cabling; BMC and discovery; then History and Records collapsed. Values
// are fields Fleet records; an absent one reads "Not recorded", and a list of
// what is not reported is one muted line. Words come from ui/shared/wording.ts.
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@datum-cloud/datum-ui/collapsible';
import { Card } from '@datum-cloud/datum-ui/card';
import { useQueries } from '@tanstack/react-query';
import { ArrowLeft, ChevronRight, MapPin, Power, Server } from 'lucide-react';
import { useId, useMemo, useState, type ReactNode } from 'react';
import { Link, useLocation } from 'react-router';
import { HEALTH_WORDS, HOLDER_WORDS, SERVER_PAGE } from '../../../shared/wording';
import type { RawDevice } from '../inventory';
import type { PhysicalRecord } from '../../../shared/fleet-api';
import { displayLabel } from '../lib/display-names';
import { comparedSystem, conditionChips, hostNics, linkState, powerWord, speedWords, staleReason } from '../lib/device-discovery';
import { interfaceAddresses } from '../lib/device-connections';
import { deviceDepth, depthLabel, zeroUInRack } from '../lib/device-depth';
import { portTraffic, readTraffic } from '../lib/network-traffic';
import { devicePlacement, placementFacility, zeroUText } from '../lib/device-placement';
import { ACTION_WORDS } from '../lib/device-power';
import { deviceCatalog, deviceModelLabel, listedTypes } from '../lib/hardware-catalog';
import { projectHref } from '../lib/links';
import { operationOutcome, operationView, useOperations, type OperationRecord } from '../lib/operations';
import { ageWords, firmwareRows, ladder, powerRows, uplinkRows, whoFacts, type UplinkRow } from '../lib/server-page';
import { useSummaryClock, type ServerHealth } from '../lib/server-status';
import { DeviceUsage, pluginBase } from './device-usage';
import { BmcChip } from './device-discovery';
import { drawWords } from './power-feed-path';
import { readingWords, useTelemetry } from './power-telemetry';
import { useInstalledHardware } from './device-installed-hardware';
import { ServerHistory } from './server-history';
import { FactRows, healthTone, Pill, stageTone, type FactRow, type Tone } from './fleet-ui';
import type { DetailHelpers } from './inventory-record-detail';
import { useServerSummary } from './server-page';
import { SiteSection } from './site-page';
import './server-page.css';

const W = SERVER_PAGE.cards;
const FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

/** Which page a shared card is on: its anchor and test id carry it. */
export type CardScope = 'server' | 'device';
/** A card's anchor, for an issue's Review link. */
export const cardId = (scope: CardScope, key: string) => `fleet-${scope}-${key}`;
export const serverCardId = (key: string) => cardId('server', key);
export const HEALTH_KEY: Record<ServerHealth, keyof typeof HEALTH_WORDS> = { OK: 'ok', NeedsAction: 'needs-action', Unknown: 'unknown' };
export const NONE = <Text size="sm" textColor="muted">{W.notRecorded}</Text>;
export const or = (value: ReactNode) => value === undefined || value === null || value === '' ? NONE : value;
const age = (now: number, at?: string) => { const time = at ? Date.parse(at) : NaN; return Number.isFinite(time) ? ageWords(Math.max(0, now - time)) : undefined; };

/** The server's stage, as the summary says or, without a current one, as the records imply. */
function useStage(device: RawDevice) {
  const { state, records } = useServerSummary(device);
  const stage = state.current ? state.stage : records.stage;
  const label = state.current ? state.stageLabel : ladder(stage).find(step => step.state === 'current')?.staff;
  return { stage, label, health: state.health };
}

/** Where the Device is: its facility, rack and units, reported or planned. */
export function usePlace(device: RawDevice, helpers: DetailHelpers) {
  return useMemo(() => {
    const projected = devicePlacement(device, helpers.inventory);
    const placement = projected?.placement;
    const namespace = device.metadata.namespace;
    const facility = placement ? placementFacility(placement, namespace, helpers.inventory) : undefined;
    const zeroU = !!projected && zeroUInRack(projected, helpers.inventory);
    const units = zeroU ? zeroUText(placement) : placement?.position === undefined ? undefined : `U${placement.position}${(placement.height ?? 1) > 1 ? `–U${placement.position + (placement.height ?? 1) - 1}` : ''}`;
    const sites = facility ? helpers.inventory.physical.filter(record => record.kind === 'Site' && record.metadata.namespace === namespace && record.spec.facilityRefs?.some(ref => ref.name === facility)) : [];
    return { projected, placement, facility, units, sites, zeroU };
  }, [device, helpers.inventory]);
}

/** The header: back link, name with stage and health, then model · location · power, and the Power action. */
export function ServerHeader({ device, helpers, title, back, backLabel, actions, headingRef }: { device: RawDevice; helpers: DetailHelpers; title: string; back: string; backLabel: string; actions: ReactNode; headingRef?: React.Ref<HTMLDivElement> }) {
  const { stage, label, health } = useStage(device);
  return <RecordHeader device={device} helpers={helpers} title={title} back={back} backLabel={backLabel} actions={actions} headingRef={headingRef} scope="server"
    badges={<>{stage && label && <Pill tone={stageTone(stage)}>{label}</Pill>}<Pill tone={healthTone(health)}>{HEALTH_WORDS[HEALTH_KEY[health]].staff}</Pill></>}
    power={powerWord(comparedSystem(device)?.powerState)} />;
}

/** The header every Device page shares: back link, name and badges, then model · location · power, and its actions at the right. */
export function RecordHeader({ device, helpers, title, back, backLabel, actions, headingRef, badges, power, scope }: { device: RawDevice; helpers: DetailHelpers; title: string; back: string; backLabel: string; actions?: ReactNode; headingRef?: React.Ref<HTMLDivElement>; badges: ReactNode; power?: string; scope: CardScope }) {
  const { placement, facility, units } = usePlace(device, helpers);
  const named = (kind: 'Facility' | 'Rack', name?: string) => { const record = name ? helpers.find(kind, device.metadata.namespace, name)?.record : undefined; return record ? displayLabel(record as PhysicalRecord) : name; };
  const where = [named('Facility', facility), named('Rack', placement?.rackRef?.name), units].filter(Boolean).join(' › ');
  return <div ref={headingRef} tabIndex={-1} className="inventory-record-header flex flex-col gap-2" data-testid={`fleet-plugin-${scope}-header`}>
    <Link to={back} className="fleet-link inline-flex w-fit items-center gap-1 text-sm"><ArrowLeft size={14} aria-hidden="true" />{backLabel}</Link>
    <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
      <div className="flex min-w-0 flex-col gap-1">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          <Text as="h1" className="text-3xl font-bold leading-tight tracking-tight">{title}</Text>
          <span className="inline-flex items-center gap-1" data-testid={`fleet-plugin-${scope}-badges`}>{badges}</span>
        </div>
        <div className="fleet-site-facts">
          <span className="fleet-site-fact"><Server size={14} aria-hidden="true" /><span className="sr-only">{W.model}: </span>{deviceModelLabel(device, helpers.inventory)}</span>
          <span className="fleet-site-fact"><MapPin size={14} aria-hidden="true" /><span className="sr-only">{W.location}: </span>{where || W.notRecorded}</span>
          {power && <span className="fleet-site-fact"><Power size={14} aria-hidden="true" /><span className="sr-only">{W.power}: </span>{power}</span>}
        </div>
      </div>
      {actions && <div className="fleet-site-header-actions ml-auto flex flex-wrap items-center gap-2">{actions}</div>}
    </div>
  </div>;
}

export function Facts({ rows }: { rows: FactRow[] }) {
  return <div className="px-4 py-3"><FactRows rows={rows} /></div>;
}

/** What is not reported, as one muted line instead of a row each. */
export function Missing({ text }: { text?: string }) {
  return text ? <Text as="p" size="xs" textColor="muted" className="px-4 pb-3" data-testid="fleet-plugin-server-missing">{text}</Text> : null;
}

/** "6 × A, 3 × B": equal values counted, in first-seen order. */
export function tally(values: string[]): string {
  const counts = new Map<string, number>();
  for (const value of values) counts.set(value, (counts.get(value) ?? 0) + 1);
  return [...counts].map(([value, count]) => count > 1 ? `${count} × ${value}` : value).join(', ');
}

const bytes = (value?: number) => !value ? undefined : value >= 1e12 ? `${(value / 1e12).toFixed(2)} TB` : `${Math.round(value / 1e9)} GB`;
const quantity = (value?: string) => value?.replace(/^(\d+(?:\.\d+)?)([KMGTP])i$/, '$1 $2iB');

export interface Column<T> { head: string; cell: (row: T) => ReactNode; empty?: (row: T) => boolean }

/** A card's table: a column whose every cell is empty is left out, so a table never shows a column of Not reported. */
export function CardTable<T>({ label, columns, rows, rowKey }: { label: string; columns: Column<T>[]; rows: T[]; rowKey: (row: T, index: number) => string }) {
  const shown = columns.filter(column => !column.empty || rows.some(row => !column.empty!(row)));
  return <div className="min-w-0 overflow-x-auto"><Table aria-label={label} className="inventory-dense-table">
    <TableHeader><TableRow>{shown.map(column => <TableHead key={column.head}>{column.head}</TableHead>)}</TableRow></TableHeader>
    <TableBody>{rows.map((row, index) => <TableRow key={rowKey(row, index)}>{shown.map(column => <TableCell key={column.head}>{column.cell(row)}</TableCell>)}</TableRow>)}</TableBody>
  </Table></div>;
}

/** A card that opens on demand, with the same frame and heading as every other card. Its body mounts only when open. */
export function CollapsibleCard({ id, title, testId, children }: { id: string; title: string; testId: string; children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const headingId = useId();
  return <Card id={id} role="region" aria-labelledby={headingId} className="min-w-0 scroll-mt-4 gap-0 overflow-hidden rounded-lg py-0 shadow-none" data-testid={testId}>
    <Collapsible open={open} onOpenChange={setOpen}>
      <Text as="h2" id={headingId} size="lg" weight="semibold" className={open ? 'border-b' : undefined}>
        <CollapsibleTrigger className="fleet-collapsible-trigger flex w-full items-center gap-2 px-4 py-3 text-left">
          <ChevronRight size={16} aria-hidden="true" />{title}
        </CollapsibleTrigger>
      </Text>
      <CollapsibleContent>{open && children}</CollapsibleContent>
    </Collapsible>
  </Card>;
}

export function IdentityCard({ device, helpers, scope = 'server' }: { device: RawDevice; helpers: DetailHelpers; scope?: CardScope }) {
  const I = W.identity;
  const identity = device.spec.identity;
  const catalog = deviceCatalog(device, helpers.inventory);
  const system = comparedSystem(device);
  return <SiteSection id={cardId(scope, 'identity')} title={I.title} testId={`fleet-plugin-${scope}-identity`}>
    <Facts rows={[
      { label: I.model, value: catalog ? helpers.reference('DeviceType', device.metadata.namespace, catalog.model.metadata.name)
        : <span title={device.spec.deviceTypeRef ? I.catalogUnavailable : I.observation}>{deviceModelLabel(device, helpers.inventory)}</span> },
      { label: I.manufacturer, value: or(identity.manufacturer ?? system?.manufacturer) },
      { label: I.serial, value: or(identity.serial && <span className="tabular-nums">{identity.serial}</span>) },
      { label: I.assetTag, value: or(device.spec.assetTag) },
      { label: I.systemUUID, value: or(identity.systemUUID && <code className="break-all text-xs">{identity.systemUUID}</code>) },
    ]} />
  </SiteSection>;
}

/** Where it is, and how the records say so: the reported placement or the planned slot, its depth, and the editor that corrects it. */
export function LocationCard({ device, helpers, editor, scope = 'server' }: { device: RawDevice; helpers: DetailHelpers; editor?: ReactNode; scope?: CardScope }) {
  const P = W.place;
  const { projected, placement, facility, units, sites, zeroU } = usePlace(device, helpers);
  const namespace = device.metadata.namespace;
  const rack = placement?.rackRef?.name;
  const report = projected?.basis === 'Reported placement' ? device.spec.reportedPlacement : undefined;
  const depth = deviceDepth(device, helpers.inventory);
  return <SiteSection id={cardId(scope, 'location')} title={P.title} testId={`fleet-plugin-${scope}-location`}
    aside={<span className="flex flex-wrap items-center gap-3">{editor}{rack && <Link to={helpers.href('Rack', namespace, rack)} className="fleet-link text-sm">{P.elevation}</Link>}</span>}>
    <Facts rows={[
      { label: P.site, value: sites.length ? <span className="inline-flex flex-wrap gap-x-2">{sites.map(site => <span key={site.metadata.name}>{helpers.reference('Site', namespace, site.metadata.name)}</span>)}</span> : NONE },
      { label: P.facility, value: facility ? helpers.reference('Facility', namespace, facility) : NONE },
      { label: P.rack, value: rack ? helpers.reference('Rack', namespace, rack) : NONE },
      { label: P.units, value: or(units && `${units}${placement?.height ? ` (${placement.height}U)` : ''}`) },
      { label: P.face, value: zeroU && !placement?.face ? <Text size="sm" textColor="muted">—</Text> : or(placement?.face) },
      { label: P.depth, value: depth.source === 'unknown' ? NONE : `${depthLabel(depth)} · ${depth.full ? P.bothFaces : P.oneFace}` },
      { label: P.recordedBy, value: or(report ? P.reported(report.revision, report.observedAt?.slice(0, 10)) : projected ? P.planned : undefined) },
      ...(report?.reason || report?.reference ? [{ label: P.evidence, value: [report.reason, report.reference].filter(Boolean).join(' · ') }] : []),
      { label: P.plannedSlot, value: helpers.inventory.issues?.DeviceClaim ? NONE : helpers.reference('DeviceClaim', namespace, device.spec.claimRef.name) },
    ]} />
  </SiteSection>;
}

const CONDITION_TONE = (status: string): Tone => status === 'True' ? 'ok' : status === 'False' ? 'fault' : 'unknown';

function HealthCard({ device }: { device: RawDevice }) {
  const H = W.health;
  const { state } = useServerSummary(device);
  const now = useSummaryClock();
  const discovery = device.status?.discovery;
  const system = comparedSystem(device);
  const power = powerWord(system?.powerState);
  const observed = age(now, discovery?.inventory?.observedAt);
  const chips = conditionChips(device).filter(chip => ['Reachable', 'Authenticated', 'IdentityMatched'].includes(chip.type));
  const lastCheck = age(now, discovery?.lastAttemptAt);
  const telemetry = useTelemetry();
  const draw = drawWords(telemetry.source, telemetry.now, device);
  return <SiteSection id={serverCardId('health')} title={H.title} testId="fleet-plugin-server-health">
    <Facts rows={[
      { label: H.power, value: power ? <>{power}{observed && <Text size="xs" textColor="muted"> · {H.observed(observed)}</Text>}</> : NONE },
      ...(draw.freshness === 'missing' ? [] : [{ label: H.draw, value: <span className="inventory-telemetry-line inventory-numeric" data-freshness={draw.freshness} title={draw.text}>
        {draw.freshness === 'stale' && <span aria-hidden="true">◷ </span>}<span aria-hidden="true">{draw.short ?? draw.text}</span><span className="inventory-visually-hidden">{draw.text}</span>
      </span> }]),
      { label: H.bmc, value: device.status?.conditions?.length ? <span className="inline-flex flex-wrap items-center gap-1"><dl className="contents"><BmcChip device={device} /></dl>{chips.map(chip => <span key={chip.type} title={chip.reason}><Pill tone={CONDITION_TONE(chip.status)}>{chip.word}</Pill></span>)}</span> : NONE },
      { label: H.health, value: <span className="inline-flex flex-wrap items-center gap-2"><Pill tone={healthTone(state.health)}>{HEALTH_WORDS[HEALTH_KEY[state.health]].staff}</Pill>{state.current && <Text size="sm">{state.reason}</Text>}</span> },
      ...(state.current && state.next ? [{ label: H.next, value: <span data-testid="fleet-plugin-server-next">{state.next}</span> }] : []),
      { label: H.lastCheck, value: or(lastCheck && H.ago(lastCheck)) },
    ]} />
  </SiteSection>;
}

const mac = (value?: string) => (value ?? '').toLowerCase().replace(/[^0-9a-f]/g, '');

/** The switch port's traffic, one metrics read per switch. The fixture preview has no metrics. */
function useUplinkTraffic(rows: UplinkRow[] | undefined): (row: UplinkRow) => string | undefined {
  const switches = [...new Map((rows ?? []).flatMap(row => row.peerRef ? [[`${row.peerRef.namespace}/${row.peerRef.name}`, row.peerRef] as const] : [])).values()];
  const reads = useQueries({
    queries: switches.map(peer => ({
      queryKey: ['fleet-port-traffic', peer.namespace, peer.name, 10],
      queryFn: ({ signal }: { signal: AbortSignal }) => readTraffic(peer.namespace ?? 'default', peer.name, signal, 10),
      enabled: !FIXTURES,
      refetchInterval: 60_000,
      retry: false,
    })),
  });
  const now = Date.now() / 1000;
  return row => {
    if (!row.peerRef) return undefined;
    const index = switches.findIndex(peer => peer.name === row.peerRef!.name && peer.namespace === row.peerRef!.namespace);
    const series = reads[index]?.data;
    return (series && portTraffic(series, [row.peerRef.port], now)) ?? undefined;
  };
}

const UNKNOWN_WORDS = new Set<string>([SERVER_PAGE.hardware.notRecorded, SERVER_PAGE.hardware.notReported, '—', '']);
export const blank = (value?: string) => value === undefined || UNKNOWN_WORDS.has(value);
export const muted = (value?: string) => blank(value) ? <Text size="sm" textColor="muted">{value || W.notRecorded}</Text> : value;

/**
 * Every network port in one table: its MAC, the switch port its Cable reaches,
 * and the link and speed the BMC last reported, with switch traffic when
 * metrics report it. Without recorded ports, the spec interfaces and the
 * BMC's NICs stand in.
 */
function NetworkCard({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const N = W.network;
  const uplinks = useMemo(() => uplinkRows(device, helpers.inventory), [device, helpers.inventory]);
  const traffic = useUplinkTraffic(uplinks);
  const macs = interfaceAddresses(device).byComponent;
  const nics = hostNics(device);
  const managers = device.status?.discovery?.inventory?.managers?.flatMap(manager => manager.networkInterfaces ?? []) ?? [];
  const observed = (address?: string) => [...nics, ...managers].find(nic => address && mac(nic.macAddress) === mac(address));
  const interfaces = (device.spec.interfaces ?? []).map(item => ({ name: item.name, mac: item.macAddress, nic: observed(item.macAddress) }));
  for (const nic of nics) if (!interfaces.some(row => mac(row.mac) && mac(row.mac) === mac(nic.macAddress))) interfaces.push({ name: nic.id, mac: nic.macAddress, nic });
  const bmcNic = managers.find(nic => nic.macAddress && nic.linkStatus) ?? managers.find(nic => nic.macAddress);
  if (device.spec.bmc && bmcNic) interfaces.unshift({ name: N.bmcRow, mac: bmcNic.macAddress, nic: bmcNic });
  const count = uplinks?.length ? uplinks.length : interfaces.length;
  return <SiteSection id={serverCardId('network')} title={N.title} count={count} testId="fleet-plugin-server-network">
    <div className="border-b px-4 py-3"><FactRows rows={[{ label: N.bmcAddress, value: or(device.spec.bmc?.endpoint && <code className="break-all text-xs">{device.spec.bmc.endpoint}</code>) }]} /></div>
    {!uplinks && <Text as="p" size="sm" textColor="muted" className="border-b px-4 py-2">{N.peersUnknown}</Text>}
    {uplinks?.length ? <CardTable label={N.ports} rows={uplinks} rowKey={row => row.componentID} columns={[
      { head: N.port, cell: row => <span className="font-medium">{row.port}</span> },
      { head: N.mac, cell: row => <code className="text-xs">{or(macs.get(row.componentID))}</code>, empty: row => !macs.get(row.componentID) },
      { head: N.connectedTo, cell: row => <span data-attention={row.attention} className={row.attention === 'conflict' ? 'text-destructive' : row.attention ? 'text-muted-foreground' : undefined}>{row.peerDevice ? <Link to={helpers.href('Device', row.peerDevice.namespace, row.peerDevice.name)}>{row.peer}</Link> : row.peer}</span> },
      { head: N.link, cell: row => blank(row.link) ? muted(row.link) : <Pill tone={row.link === 'Up' ? 'ok' : row.linkTone ? 'attention' : 'unknown'}>{row.link}</Pill>, empty: row => blank(row.link) },
      { head: N.speed, cell: row => muted(row.speed), empty: row => blank(row.speed) },
      { head: N.traffic, cell: row => muted(traffic(row)), empty: row => blank(traffic(row)) },
    ]} />
      : null}
    {/* The interfaces with their MACs and the link the BMC reports, when the recorded ports do not carry them. */}
    {(!uplinks?.length || !uplinks.some(row => macs.get(row.componentID))) && (interfaces.length === 0
      ? !uplinks?.length && <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{N.none}</Text>
      : <div className={uplinks?.length ? 'border-t' : undefined}><CardTable label={N.interfaces} rows={interfaces} rowKey={(row, index) => `${row.name}/${row.mac ?? index}`} columns={[
          { head: N.interface, cell: row => <span className="font-medium">{row.name}</span> },
          { head: N.mac, cell: row => <code className="text-xs">{or(row.mac)}</code>, empty: row => !row.mac },
          { head: N.link, cell: row => { const link = row.nic && linkState(row.nic); return link ? <Pill tone={link.tone ? 'attention' : 'ok'}>{link.label}</Pill> : NONE; }, empty: row => !row.nic },
          { head: N.speed, cell: row => or(speedWords(row.nic?.speedMbps)), empty: row => !row.nic?.speedMbps },
        ]} /></div>)}
  </SiteSection>;
}

function LifecycleCard({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const L = W.lifecycle;
  const who = SERVER_PAGE.who;
  const { status, state, projectLabel, now, records } = useServerSummary(device);
  const { stage, label } = useStage(device);
  const base = pluginBase(useLocation().pathname);
  const since = state.current ? age(now, status?.status?.stageSince) : undefined;
  const facts = state.current ? whoFacts(status, state, projectLabel) : undefined;
  const project = facts?.project?.name ?? records.machine?.project;
  const hint = state.current ? undefined : SERVER_PAGE.records.hint;
  return <SiteSection id={serverCardId('lifecycle')} title={L.title} testId="fleet-plugin-server-lifecycle">
    <Facts rows={[
      { label: L.stage, value: stage && label ? <span className="inline-flex flex-wrap items-center gap-2"><Pill tone={stageTone(stage)}>{label}</Pill>{since && <Text size="xs" textColor="muted">{L.since(since)}</Text>}</span> : NONE, ...(hint && { hint }) },
      { label: who.holder, value: facts?.holder ?? (records.holder ? HOLDER_WORDS[records.holder].staff : who.unknown), ...(hint && records.holder && { hint }) },
      ...(facts?.customer ? [{ label: who.customer, value: facts.customer }] : []),
      ...(project ? [{ label: (facts ? facts.releasedFrom : records.machine?.releasedFrom) ?? who.project, value: <Link to={projectHref(base, project)}>{facts?.project?.label ?? projectLabel(project)}</Link> }] : []),
      ...(facts?.allocation ? [{ label: who.allocation, value: facts.allocation }] : []),
      { label: L.record, value: device.spec.lifecycle ?? 'Active' },
    ]} />
    {/* The sale record, as label and value rows (server-page.css): state, pool, Location with Change, reservation, Machine and offerings, or the register step. */}
    <div className="fleet-server-sale border-t px-4 py-3">
      <Text as="h3" size="xs" weight="semibold" textColor="muted" className="mb-1 uppercase tracking-wide">{L.sale}</Text>
      <DeviceUsage device={device} devices={helpers.entries.flatMap(entry => entry.kind === 'Device' ? [entry.record as RawDevice] : [])} types={listedTypes(helpers.inventory)} />
    </div>
  </SiteSection>;
}

// A qualification's outcome is its result, not its phase; every other kind shows its phase, as before.
const resultOf = (record: OperationRecord) => record.kind === 'DeviceCommissioning' ? operationOutcome(record) : undefined;
const detailOf = (record: OperationRecord) => resultOf(record)?.detail ?? record.message ?? record.reason ?? record.why;
const PHASE_TONE: Record<string, Tone> = { Succeeded: 'ok', Failed: 'fault', Cancelled: 'unknown' };
const when = (value?: string) => value ? value.slice(0, 16).replace('T', ' ') : undefined;

/** The newest operations on this Device. `hideEmpty` leaves the card out once the read finds none. */
export function OperationsCard({ device, scope = 'server', hideEmpty = false }: { device: RawDevice; scope?: CardScope; hideEmpty?: boolean }) {
  const O = W.operations;
  const read = useOperations(true);
  const now = useSummaryClock();
  const base = pluginBase(useLocation().pathname);
  const records = useMemo(() => (read.data?.records ?? [])
    .filter(record => record.device === device.metadata.name)
    .sort((a, b) => (b.createdAt ?? '').localeCompare(a.createdAt ?? ''))
    .slice(0, 5), [read.data, device.metadata.name]);
  const name = (record: OperationRecord) => {
    const view = operationView(record, now);
    return record.action ? `${view.kindLabel} · ${ACTION_WORDS[record.action] ?? record.action}` : view.kindLabel;
  };
  if (hideEmpty && read.data && !read.data.unreadable.length && records.length === 0) return null;
  return <SiteSection id={cardId(scope, 'operations')} title={O.title} count={read.data ? records.length : undefined} testId={`fleet-plugin-${scope}-operations`}
    aside={<Link to={`${base}/operations`} className="fleet-link text-sm">{O.all}</Link>}>
    {read.data?.unreadable.length ? <Text as="p" size="xs" textColor="muted" className="border-b px-4 py-2">{O.unreadable(read.data.unreadable.join(', '))}</Text> : null}
    {read.isLoading ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3" aria-busy="true">…</Text>
      : read.error && !read.data ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{O.unreadable(O.title)}</Text>
        : records.length === 0 ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{O.none}</Text>
          : <CardTable label={O.title} rows={records} rowKey={record => `${record.kind}/${record.name}`} columns={[
            { head: O.operation, cell: record => <span className="font-medium">{name(record)}</span> },
            { head: O.result, cell: record => { const result = resultOf(record); return <Pill tone={result?.tone ?? (record.phase ? PHASE_TONE[record.phase] ?? 'info' : 'unknown')}>{result?.label ?? record.phase ?? O.running}</Pill>; } },
            { head: O.started, cell: record => <span className="tabular-nums">{or(when(record.admittedAt ?? record.createdAt))}</span> },
            { head: O.finished, cell: record => <span className="tabular-nums">{or(when(record.finishedAt))}</span> },
            { head: O.detail, cell: record => <span className="block min-w-64 whitespace-normal break-words" title={detailOf(record)}>{detailOf(record) ?? ''}</span>, empty: record => !detailOf(record) },
          ]} />}
  </SiteSection>;
}

/** What the server is built from, in plain words: the sale record's hardware where it reports it, else what the BMC observed, and each drive. */
function HardwareCard({ device }: { device: RawDevice }) {
  const H = W.hardware;
  const { hardware } = useInstalledHardware(device);
  const inventory = device.status?.discovery?.inventory;
  const system = inventory && !staleReason(inventory, device) ? comparedSystem(device) : undefined;
  const cpu = hardware?.cpu;
  const processors = system?.processors;
  const cores = cpu?.cores ?? processors?.cores;
  const threads = cpu?.threads ?? processors?.threads;
  const sockets = cpu?.sockets ?? processors?.sockets;
  const facts: [string, string | undefined][] = [
    [H.cpu, [cpu?.model ?? processors?.model, cpu?.architecture].filter(Boolean).join(' · ')],
    [H.cores, [cores && H.coreCount(cores), threads && H.threadCount(threads), sockets && H.socketCount(sockets)].filter(Boolean).join(' · ')],
    [H.memory, quantity(hardware?.memory?.capacity) ?? (system?.memoryMiB ? `${Math.round(system.memoryMiB / 1024)} GiB` : undefined)],
    [H.disks, hardware?.disks?.length ? tally(hardware.disks.map(disk => [quantity(disk.capacity), disk.media, disk.interface].filter(Boolean).join(' ') || disk.name)) : undefined],
    [H.nics, hardware?.interfaces?.length ? tally(hardware.interfaces.map(nic => [nic.speed, nic.type].filter(Boolean).join(' ') || nic.name)) : undefined],
    [H.gpus, hardware?.gpus?.length ? tally(hardware.gpus.map(gpu => [gpu.vendor, gpu.model, quantity(gpu.memory)].filter(Boolean).join(' ') || gpu.name)) : undefined],
    [H.bootMode, hardware?.firmware?.bootMode],
  ];
  const drives = (system?.storage?.drives ?? []).filter(drive => !drive.absent);
  const missing = facts.filter(([, value]) => !value).map(([label]) => label);
  return <SiteSection id={serverCardId('hardware')} title={H.title} testId="fleet-plugin-server-hardware">
    {facts.some(([, value]) => value) && <Facts rows={facts.flatMap(([label, value]) => value ? [{ label, value }] : [])} />}
    <Missing text={missing.length ? H.notReported(missing.join(', ')) : undefined} />
    {drives.length > 0 && <div className="border-t">
      <CardTable label={H.drives} rows={drives} rowKey={drive => drive.id} columns={[
        { head: H.drive, cell: drive => <span className="font-medium">{drive.model ?? drive.id}</span> },
        { head: H.capacity, cell: drive => <span className="tabular-nums">{or(bytes(drive.capacityBytes))}</span>, empty: drive => !drive.capacityBytes },
        { head: H.protocol, cell: drive => or(drive.protocol), empty: drive => !drive.protocol },
        { head: H.media, cell: drive => or(drive.mediaType), empty: drive => !drive.mediaType },
        { head: H.serial, cell: drive => <span className="tabular-nums">{or(drive.serialNumber)}</span>, empty: drive => !drive.serialNumber },
      ]} />
    </div>}
  </SiteSection>;
}

/** Each PSU's feed and the PDU outlet on the way, from Cable records, with its draw when telemetry reports it. */
function PowerFeedsCard({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const P = W.powerFeeds;
  const H = SERVER_PAGE.hardware;
  const rows = useMemo(() => powerRows(device, helpers.inventory), [device, helpers.inventory]);
  const { source, now } = useTelemetry();
  const draw = (componentID: string) => readingWords(source.read({ kind: 'Device', namespace: device.metadata.namespace, name: device.metadata.name, componentID }), now) ?? undefined;
  return <SiteSection id={serverCardId('power')} title={P.title} count={rows?.length} testId="fleet-plugin-server-power-feeds">
    {!rows ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{H.feedsUnknown}</Text>
      : !rows.length ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{P.none}</Text>
        : <CardTable label={P.title} rows={rows} rowKey={row => row.componentID} columns={[
          { head: H.psu, cell: row => <span className="font-medium">{row.psu}</span> },
          { head: H.feed, cell: row => row.feedRef ? <Link to={helpers.href('PowerFeed', row.feedRef.namespace, row.feedRef.name)}>{row.feed}</Link> : muted(row.feed) },
          { head: H.outlet, cell: row => muted(row.outlet), empty: row => blank(row.outlet) },
          { head: H.rated, cell: row => muted(row.rated), empty: row => blank(row.rated) },
          { head: H.draw, cell: row => muted(draw(row.componentID)), empty: row => blank(draw(row.componentID)) },
        ]} />}
  </SiteSection>;
}

/** The versions Fleet records: the BMC's and the drives', counted by version. BIOS and NIC versions are not read yet. */
function FirmwareCard({ device }: { device: RawDevice }) {
  const F = W.firmware;
  const H = SERVER_PAGE.hardware;
  const { now } = useTelemetry();
  const rows = firmwareRows(device, now);
  const known = rows.filter(row => !blank(row.version));
  const bmc = known.filter(row => row.part.startsWith(H.bmcFirmware));
  const drives = known.filter(row => row.part.startsWith(H.drive('')));
  const missing = rows.filter(row => blank(row.version) && !row.part.startsWith(H.drive(''))).map(row => row.part);
  const facts = [
    ...bmc.map(row => ({ label: row.part === H.bmcFirmware ? F.bmc : row.part, value: <>{row.version}{row.source && <Text size="xs" textColor="muted"> · {row.source}</Text>}</> })),
    ...(drives.length ? [{ label: F.drives, value: tally(drives.map(row => row.version)) }] : []),
  ];
  return <SiteSection id={serverCardId('firmware')} title={F.title} testId="fleet-plugin-server-firmware">
    {facts.length > 0 && <Facts rows={facts} />}
    <Missing text={missing.length ? F.notRecorded(missing.join(', ')) : undefined} />
  </SiteSection>;
}

/** The API records behind the page. */
function RecordsFacts({ device }: { device: RawDevice }) {
  const { status, state, records } = useServerSummary(device);
  const summary = state.current ? status?.status : undefined;
  const O = SERVER_PAGE.overview;
  const sale = summary?.machineCapacityRef?.name ?? records.sale?.name;
  return <Facts rows={[
    { label: O.device, value: <code>{device.metadata.name}</code> },
    { label: O.capacity, value: sale ? <code>{sale}</code> : O.none },
    { label: O.summary, value: status ? <code>{status.metadata.name}</code> : SERVER_PAGE.noSummary },
  ]} />;
}

/**
 * Every card, in page order. `components` is the Device page's picture and
 * component table, `management` its BMC and discovery facts, and
 * `locationEditor` the control that sets or corrects the reported placement.
 */
export function ServerCards({ device, helpers, components, management, locationEditor }: { device: RawDevice; helpers: DetailHelpers; components: ReactNode; management?: ReactNode; locationEditor?: ReactNode }) {
  return <div className="fleet-server-cards" data-testid="fleet-plugin-server-cards">
    <IdentityCard device={device} helpers={helpers} />
    <LocationCard device={device} helpers={helpers} editor={locationEditor} />
    <HealthCard device={device} />
    <div className="fleet-server-card-wide"><NetworkCard device={device} helpers={helpers} /></div>
    <LifecycleCard device={device} helpers={helpers} />
    <div className="fleet-server-card-full"><OperationsCard device={device} /></div>
    <div className="fleet-server-card-wide"><HardwareCard device={device} /></div>
    <div className="fleet-server-card-stack"><PowerFeedsCard device={device} helpers={helpers} /><FirmwareCard device={device} /></div>
    <div className="fleet-server-card-full"><SiteSection id={serverCardId('components')} title={W.components.title} testId="fleet-plugin-server-components"><div className="min-w-0 px-4 py-3">{components}</div></SiteSection></div>
    {management && <div className="fleet-server-card-full"><SiteSection id={serverCardId('discovery')} title={W.discovery.title} testId="fleet-plugin-server-discovery"><div className="fleet-server-discovery min-w-0 px-4 py-3">{management}</div></SiteSection></div>}
    <div className="fleet-server-card-full"><CollapsibleCard id={serverCardId('history')} title={W.history.title} testId="fleet-plugin-server-history-card"><div className="px-4 py-3"><ServerHistory device={device} bare /></div></CollapsibleCard></div>
    <div className="fleet-server-card-full"><CollapsibleCard id={serverCardId('records')} title={W.records.title} testId="fleet-plugin-server-records"><RecordsFacts device={device} /></CollapsibleCard></div>
  </div>;
}
