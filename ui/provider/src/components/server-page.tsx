// The staff Server page: the Device page, for a Device that is a server
// (proposal §3 "The Server page", slice 6; Pencil frames "Proposal — Server
// detail" and "Proposal — Server page · Hardware & cabling"). It answers "is
// it OK, and who is using it?" from Fleet's server summary (ServerStatus)
// before any tab. Non-server Devices keep the plain Device page. Every word
// comes from ui/shared/wording.ts. See "Server page" in
// docs/development/staff-inventory-ui.md.
import { Button } from '@datum-cloud/datum-ui/button';
import { Col, Row } from '@datum-cloud/datum-ui/grid';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Card } from '@datum-cloud/datum-ui/card';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@datum-cloud/datum-ui/dropdown';
import { useQueries } from '@tanstack/react-query';
import { Check, ChevronDown } from 'lucide-react';
import { useId, useMemo, useState, type ReactNode } from 'react';
import { Link, useLocation } from 'react-router';
import { HEALTH_WORDS, HOLDER_WORDS, SALE_WORDS, SERVER_PAGE } from '../../../shared/wording';
import { displayLabel } from '../lib/display-names';
import { saleVerb } from '../lib/sale-settings';
import { SaleDialog, useSalePermission } from './sale-dialog';
import type { RawDevice } from '../inventory';
import { PROVIDER_PROJECT } from '../lib/api';
import { machineHref, projectHref } from '../lib/links';
import { portTraffic, readTraffic } from '../lib/network-traffic';
import { useProjectLabels } from '../lib/reservation';
import { ageWords, firmwareRows, ladder, powerRows, recordView, uplinkRows, whoFacts, type RecordView, type UplinkRow } from '../lib/server-page';
import { indexServerStatuses, missingFrom, serverState, summaryForDevice, useServerStatuses, useSummaryClock, type RawServerStatus, type ServerHealth, type ServerStateView } from '../lib/server-status';
import { readingWords, useTelemetry } from './power-telemetry';
import { DevicePowerControl } from './device-power';
import { pluginBase } from './device-usage';
import { SmallTable, type RecordTab } from './inventory-record-layout';
import type { DetailHelpers, DetailView } from './inventory-record-detail';
import { FactRows, Future, healthTone, Panel, Pill, stageTone, type FactRow } from './fleet-ui';
import { useDeviceCapacity } from '../lib/device-capacity';
import { useDeviceOperation } from '../lib/operations';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { OperationLine } from './operations';
import { ServerHistory } from './server-history';
import './capacity.css';
import './server-page.css';

const W = SERVER_PAGE;
const FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

const HEALTH_KEY: Record<ServerHealth, keyof typeof HEALTH_WORDS> = { OK: 'ok', NeedsAction: 'needs-action', Unknown: 'unknown' };

/** The server's summary and its words, read the way the Servers page reads them. */
export function useServerSummary(device: RawDevice): { status?: RawServerStatus; state: ServerStateView; projectLabel: (name: string) => string; now: number; records: RecordView } {
  const read = useServerStatuses(true);
  const now = useSummaryClock();
  const status = useMemo(() => summaryForDevice(indexServerStatuses(read.data), device), [read.data, device]);
  // The records the header already shows, so the page never contradicts it while the summary is not current.
  const capacity = useDeviceCapacity(true).byDevice?.get(device.metadata.name)?.[0];
  const records = useMemo(() => recordView(device, capacity), [device, capacity]);
  const projectLabel = useProjectLabels([status?.status?.heldBy.project, status?.status?.reservedFor?.name, records.machine?.project, records.sale?.reservedFor]);
  const state = serverState(status, { missing: missingFrom(read), projectLabel, now });
  return { status, state, projectLabel, now, records };
}

// Unknown is grey, never red: it is not a failure.
function HealthBadge({ health }: { health: ServerHealth }) {
  return <Pill tone={healthTone(health)}>{HEALTH_WORDS[HEALTH_KEY[health]].staff}</Pill>;
}

/** Stage and health badges in front of the Device page's own header: where it is, its identity facts and its sale strip. */
function ServerBadges({ device }: { device: RawDevice }) {
  const { state, records } = useServerSummary(device);
  const stage = state.current ? state.stage : records.stage;
  return <span className="mr-2 inline-flex items-center gap-1 align-middle" data-testid="fleet-plugin-server-badges">
    {stage && <Pill tone={stageTone(stage)}>{state.current ? state.stageLabel : ladder(stage).find(step => step.state === 'current')?.staff}</Pill>}
    <HealthBadge health={state.health} />
  </span>;
}

/** The nine stages, the current one marked. A read-only status, so not datum-ui's interactive Stepper. */
function StageLadder({ stage, now, since, hint }: { stage?: ServerStateView['stage']; now: number; since?: string; hint?: string }) {
  const steps = ladder(stage);
  const age = since && Number.isFinite(Date.parse(since)) ? ageWords(now - Date.parse(since)) : undefined;
  // Done steps lime with a check, the current one navy, the rest grey (datum-ui badge and theme colours).
  const tone = { passed: 'fleet-lime', current: 'bg-foreground text-background font-semibold', ahead: 'bg-muted text-muted-foreground', unknown: 'bg-muted text-muted-foreground' } as const;
  return <ol className="flex flex-wrap gap-0.5" aria-label={W.ladder.label} data-testid="fleet-plugin-server-ladder">
    {steps.map(step => <li key={step.key} data-state={step.state} title={step.means} aria-current={step.state === 'current' ? 'step' : undefined}
      className={`flex grow items-center gap-1 rounded-sm px-2 py-1 text-xs ${tone[step.state]}`}>
      {step.state === 'passed' && <Check size={12} aria-hidden="true" />}
      <span className="truncate">{step.staff}</span>
      {step.state === 'current' && <span className="font-normal">{age ? W.ladder.since(age) : hint ?? <span className="inventory-visually-hidden">{W.ladder.current}</span>}</span>}
    </li>)}
  </ol>;
}

function OkCard({ status, state, now }: { status?: RawServerStatus; state: ServerStateView; now: number }) {
  const computed = state.computedAt ? Date.parse(state.computedAt) : NaN;
  return <Panel title={W.ok.title} count={<HealthBadge health={state.health} />} aside={<Text size="xs" textColor="muted">{W.ok.description}</Text>} testId="fleet-plugin-server-ok">
    {!state.current
      // One quiet line, not "Unknown" in every row: only health and the next step need the summary.
      ? <Text as="p" size="sm" textColor="muted" data-testid="fleet-plugin-server-summary-missing">{W.records.summaryMissing}</Text>
      : <div className="flex flex-col gap-3">
        <FactRows rows={[
          { label: W.ok.reason, value: state.reason },
          ...(state.operation ? [{ label: W.ok.operation, value: state.operation }] : []),
          ...(Number.isFinite(computed) ? [{ label: W.ok.evidence, value: W.ok.computed(ageWords(now - computed)) }] : []),
        ]} />
        {/* The amber of a Needs action badge (status-badge.tsx), so the strip and the pill read as one state in both themes. */}
        <div className={`rounded-md border px-3 py-2 text-sm ${state.next ? 'border-amber-200 bg-amber-100 text-amber-800 dark:border-amber-800 dark:bg-amber-900/20 dark:text-amber-400' : 'bg-muted/40'}`} data-tone={state.next ? 'action' : undefined} data-testid="fleet-plugin-server-next">
          <strong>{W.ok.next}</strong> <span>{state.next ?? W.ok.nothing}</span>
        </div>
        {state.raw.length > 0 && <details className="text-xs text-muted-foreground">
          <summary className="cursor-pointer">{W.ok.detail}</summary>
          <ul className="mt-1 list-disc pl-5">{state.raw.map(line => <li key={line}>{line}</li>)}</ul>
        </details>}
      </div>}
    {status && !state.current && state.raw.length > 0 && <details className="mt-2 text-xs text-muted-foreground">
      <summary className="cursor-pointer">{W.ok.detail}</summary>
      <ul className="mt-1 list-disc pl-5">{state.raw.map(line => <li key={line}>{line}</li>)}</ul>
    </details>}
  </Panel>;
}

function WhoCard({ status, state, projectLabel, records }: { status?: RawServerStatus; state: ServerStateView; projectLabel: (name: string) => string; records: RecordView }) {
  const base = pluginBase(useLocation().pathname);
  const projectLink = (name: string) => <Link to={projectHref(base, name)}>{projectLabel(name)}</Link>;
  let rows: FactRow[];
  if (state.current) {
    const who = whoFacts(status, state, projectLabel);
    const machine = who.machine && (who.machine.project
      ? <Link to={machineHref(base, who.machine.project, who.machine.namespace, who.machine.name)}>{who.machine.name}</Link>
      : who.machine.name);
    rows = [
      { label: W.who.holder, value: who.holder },
      ...(who.customer ? [{ label: W.who.customer, value: who.customer }] : []),
      ...(who.project ? [{ label: W.who.project, value: <Link to={projectHref(base, who.project.name)}>{who.project.label}</Link> }] : []),
      ...(machine ? [{ label: W.who.machine, value: machine }] : []),
      ...(who.allocation ? [{ label: W.who.allocation, value: who.allocation }] : []),
      ...(who.reservedFor ? [{ label: W.who.reservedFor, value: <Link to={projectHref(base, who.reservedFor.name)}>{who.reservedFor.label}</Link> }] : []),
    ];
  } else {
    // From the sale record and its allocation, the reads the header already uses.
    const hint = W.records.hint;
    const machine = records.machine;
    rows = [
      { label: W.who.holder, value: records.holder ? HOLDER_WORDS[records.holder].staff : W.who.unknown, ...(records.holder && { hint }) },
      ...(machine?.project ? [{ label: W.who.project, value: projectLink(machine.project), hint }] : []),
      ...(machine ? [{ label: W.who.machine, value: machine.project && machine.namespace ? <Link to={machineHref(base, machine.project, machine.namespace, machine.name)}>{machine.name}</Link> : machine.name, hint }] : []),
      ...(records.sale?.reservedFor ? [{ label: W.who.reservedFor, value: projectLink(records.sale.reservedFor), hint }] : []),
    ];
  }
  return <Panel title={W.who.title} aside={<Text size="xs" textColor="muted">{state.current ? W.who.description : W.records.whoDescription}</Text>} testId="fleet-plugin-server-who">
    <FactRows rows={rows} />
  </Panel>;
}

/** The ladder and the two answer cards: the page's primary view. */
function ServerAnswers({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const { status, state, projectLabel, now, records } = useServerSummary(device);
  return <div className="flex flex-col gap-3">
    {state.current
      ? <StageLadder stage={state.stage} now={now} since={status?.status?.stageSince} />
      : <StageLadder stage={records.stage} now={now} hint={W.records.hint} />}
    <Glance device={device} helpers={helpers} state={state} records={records} />
    <Row gutter={[12, 12]}>
      <Col xs={24} lg={14}><OkCard status={status} state={state} now={now} /></Col>
      <Col xs={24} lg={10}><WhoCard status={status} state={state} projectLabel={projectLabel} records={records} /></Col>
    </Row>
  </div>;
}

// Stages that mean qualification passed under the current plan.
const QUALIFIED_STAGES = new Set(['Qualified', 'Offered', 'InUse', 'Releasing']);

/** Five tiles that answer the first questions at a glance. What Fleet cannot read yet is a placeholder naming its slice. */
function Glance({ device, helpers, state, records }: { device: RawDevice; helpers: DetailHelpers; state: ServerStateView; records: RecordView }) {
  const G = W.glance;
  const uplinks = useMemo(() => uplinkRows(device, helpers.inventory), [device, helpers.inventory]);
  const power = useMemo(() => powerRows(device, helpers.inventory), [device, helpers.inventory]);
  const feeds = new Set((power ?? []).flatMap(row => row.feedRef ? [row.feedRef.name] : [])).size;
  const fromRecords = { passed: G.passed, failed: G.failed, 'not-qualified': G.notQualified } as const;
  // The running operation, read as the Servers row and Servers › Operations read it (operationView).
  const operation = useDeviceOperation(device.metadata.namespace === INVENTORY_NAMESPACE ? device : undefined);
  const now = useSummaryClock();
  const qualification = !state.current ? (records.qualification ? fromRecords[records.qualification] : G.unknown)
    : state.reasonCode === 'CommissioningFailed' ? G.failed
      : state.stage && QUALIFIED_STAGES.has(state.stage) ? G.passed : G.notQualified;
  const tiles: { key: string; label: string; value: ReactNode; sub?: ReactNode }[] = [
    { key: 'uplinks', label: G.uplinks, value: uplinks ? G.ports(uplinks.length, uplinks.filter(row => row.peerRef || !row.attention).length) : G.unknown, sub: <Future>{G.linkFuture}</Future> },
    { key: 'power', label: G.power, value: power ? G.psus(power.length, feeds) : G.unknown },
    { key: 'draw', label: G.draw, value: W.hardware.notReported, sub: <Future>{G.drawFuture}</Future> },
    { key: 'qualification', label: G.qualification, value: qualification, sub: <Future>{G.planFuture}</Future> },
    { key: 'running', label: G.running, value: operation ? <OperationLine record={operation} now={now} /> : state.operation ?? (state.current ? G.nothingRunning : G.seeOperations) },
  ];
  return <div role="group" aria-label={G.label} className="flex flex-wrap gap-2" data-testid="fleet-plugin-server-glance">
    {tiles.map(tile => <Card key={tile.key} data-key={tile.key} className="min-w-0 grow gap-0.5 rounded-md px-3 py-2 shadow-none">
      <Text size="xs" weight="semibold" textColor="muted" className="uppercase tracking-wide">{tile.label}</Text>
      <Text size="sm" weight="semibold">{tile.value}</Text>
      {tile.sub}
    </Card>)}
  </div>;
}

// ---- Header actions ----

/** A button whose API is not built yet: shown disabled, with its reason as tooltip and accessible text. */
function NotBuilt({ label, reason }: { label: string; reason: string }) {
  const id = useId();
  return <span className="inline-flex" title={reason}>
    <Button type="secondary" theme="outline" size="small" htmlType="button" disabled aria-describedby={id}>{label}</Button>
    <span id={id} className="inventory-visually-hidden">{reason}</span>
  </span>;
}

function MoreMenu({ device }: { device: RawDevice }) {
  const [message, setMessage] = useState('');
  const command = `datumctl get serverstatus ${device.metadata.name} -n ${device.metadata.namespace ?? 'default'} --project ${PROVIDER_PROJECT} -o yaml`;
  const copy = () => {
    if (!navigator.clipboard) { setMessage(W.actions.copyFailed); return; }
    void navigator.clipboard.writeText(command).then(() => setMessage(W.actions.copied), () => setMessage(W.actions.copyFailed));
  };
  const off = [
    { key: 'reserve', label: W.actions.reserve, reason: W.notBuilt.reserve },
    { key: 'retire', label: W.actions.retire, reason: W.notBuilt.retire },
  ];
  return <>
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>
        <Button type="secondary" theme="outline" size="small" htmlType="button" aria-label={W.actions.moreLabel} data-testid="fleet-plugin-server-more" icon={<ChevronDown size={14} aria-hidden="true" />} iconPosition="right">{W.actions.more}</Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="fleet-row-menu" aria-label={W.actions.moreLabel}>
        <DropdownMenuItem onSelect={copy} className="fleet-row-menu-item" title={command}><span>{W.actions.copyCli}</span></DropdownMenuItem>
        {off.map(item => <DropdownMenuItem key={item.key} disabled className="fleet-row-menu-item" aria-description={item.reason}>
          <span>{item.label}</span><span className="fleet-row-menu-reason">{item.reason}</span>
        </DropdownMenuItem>)}
      </DropdownMenuContent>
    </DropdownMenu>
    <span role="status" className="inventory-visually-hidden">{message}</span>
  </>;
}

/**
 * Put up for sale or Take off sale, by the sale record's For sale. Disabled,
 * with the reason as its tooltip, when there is no sale record or this staff
 * user may not patch sale records. What the write did shows beside it.
 */
function SaleButton({ device }: { device: RawDevice }) {
  const capacity = useDeviceCapacity(true).byDevice?.get(device.metadata.name)?.[0];
  const blocked = useSalePermission(device.metadata.namespace ?? 'default', !!capacity);
  const projectLabel = useProjectLabels([capacity?.reservedFor, capacity?.machineProject]);
  const { state } = useServerSummary(device);
  const [open, setOpen] = useState(false);
  const [done, setDone] = useState('');
  const label = (capacity ? saleVerb(capacity) : 'putUp') === 'putUp' ? W.actions.putUpForSale : W.actions.takeOffSale;
  const reason = !capacity ? SALE_WORDS.noSaleRecord : capacity.deleting ? SALE_WORDS.deleting : blocked;
  return <>
    {reason ? <NotBuilt label={label} reason={reason} />
      : <Button type="secondary" theme="outline" size="small" htmlType="button" onClick={() => { setDone(''); setOpen(true); }} data-testid="fleet-plugin-server-sale">{label}</Button>}
    {done && <Text size="xs" textColor="muted" role="status" data-testid="fleet-plugin-server-sale-done">{done}</Text>}
    <SaleDialog target={open && capacity ? { capacity: { ...capacity, state }, label: displayLabel(device) } : undefined} onClose={() => setOpen(false)} onDone={setDone} projectLabel={projectLabel} />
  </>;
}

/** Power ▾, Qualify, Put up for sale or Take off sale, Edit record, More. `edit` is the inventory edit control, labelled Edit record. */
export function ServerActions({ device, edit, refresh }: { device: RawDevice; edit: ReactNode; refresh?: ReactNode }) {
  return <div className="server-actions flex flex-wrap items-center gap-2" role="group" aria-label={W.actions.label} data-testid="fleet-plugin-server-actions">
    {refresh}
    <DevicePowerControl device={device} menu label={W.actions.power} />
    <NotBuilt label={W.actions.qualify} reason={W.notBuilt.qualify} />
    <SaleButton device={device} />
    {edit}
    <MoreMenu device={device} />
  </div>;
}

// ---- Hardware & cabling ----

/** The switch port's traffic, one metrics read per switch. The fixture preview has no metrics, so it reads Not reported. */
function useUplinkTraffic(rows: UplinkRow[] | undefined): (row: UplinkRow) => string {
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
    if (!row.peerRef) return '—';
    const index = switches.findIndex(peer => peer.name === row.peerRef!.name && peer.namespace === row.peerRef!.namespace);
    const series = reads[index]?.data;
    return (series && portTraffic(series, [row.peerRef.port], now)) ?? W.hardware.notReported;
  };
}

function Uplinks({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const rows = useMemo(() => uplinkRows(device, helpers.inventory), [device, helpers.inventory]);
  const traffic = useUplinkTraffic(rows);
  const H = W.hardware;
  return <Panel title={H.uplinks} aside={<Text size="xs" textColor="muted">{H.uplinksDescription}</Text>}>
    {!rows ? <p>{H.peersUnknown}</p> : !rows.length ? <p className="inventory-muted">{H.noPorts}</p>
      : <SmallTable label={H.uplinks} head={[H.port, H.peer, H.speed, H.link, H.traffic]} rows={rows.map(row => [
        row.port,
        <span data-attention={row.attention} className={row.attention === 'conflict' ? 'text-destructive' : row.attention ? 'text-muted-foreground' : undefined}>{row.peerDevice ? <Link to={helpers.href('Device', row.peerDevice.namespace, row.peerDevice.name)}>{row.peer}</Link> : row.peer}</span>,
        row.speed,
        <span data-tone={row.linkTone} className={row.linkTone ? 'text-warning' : undefined}>{row.link}</span>,
        traffic(row),
      ])} />}
    <Text as="p" size="xs" textColor="muted" className="mt-2">{H.uplinksNote}</Text>
  </Panel>;
}

function Power({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const rows = useMemo(() => powerRows(device, helpers.inventory), [device, helpers.inventory]);
  const { source, now } = useTelemetry();
  const H = W.hardware;
  return <Panel title={H.power} aside={<Text size="xs" textColor="muted">{H.powerDescription}</Text>}>
    {!rows ? <p>{H.feedsUnknown}</p> : !rows.length ? <p className="inventory-muted">{H.noPsus}</p>
      : <SmallTable label={H.power} head={[H.psu, H.feed, H.outlet, H.rated, H.draw]} rows={rows.map(row => [
        row.psu,
        row.feedRef ? <Link to={helpers.href('PowerFeed', row.feedRef.namespace, row.feedRef.name)}>{row.feed}</Link> : <span className="inventory-muted">{row.feed}</span>,
        row.outlet,
        row.rated,
        readingWords(source.read({ kind: 'Device', namespace: device.metadata.namespace, name: device.metadata.name, componentID: row.componentID }), now) ?? H.notReported,
      ])} />}
    <Text as="p" size="xs" textColor="muted" className="mt-2">{H.powerNote}</Text>
  </Panel>;
}

function Firmware({ device }: { device: RawDevice }) {
  const { now } = useTelemetry();
  const H = W.hardware;
  return <Panel title={H.firmware} aside={<Text size="xs" textColor="muted">{H.firmwareDescription}</Text>}>
    <FactRows rows={firmwareRows(device, now).map(row => ({ label: row.part, value: row.source ? `${row.version} · ${row.source}` : row.version }))} />
    <Text as="p" size="xs" textColor="muted" className="mt-2">{H.firmwareNote}</Text>
  </Panel>;
}

function Sensors() {
  return <Panel title={W.hardware.sensors} count={<Future>{W.hardware.notReported}</Future>}>
    <Text as="p" size="sm" textColor="muted">{W.hardware.sensorsNote}</Text>
  </Panel>;
}

// ---- Overview ----

function Overview({ device }: { device: RawDevice }) {
  const { status, state, records } = useServerSummary(device);
  const summary = state.current ? status?.status : undefined;
  const O = W.overview;
  // Without a current summary, the sale record answers the same three questions.
  const sale = summary ? { forSale: summary.forSale, pool: summary.pool, location: summary.location } : records.sale;
  const hint = summary ? undefined : W.records.hint;
  // Sale and Records side by side.
  return <Row gutter={[12, 12]}>
    <Col xs={24} lg={12}><Panel title={O.sale} aside={<Text size="xs" textColor="muted">{summary ? O.saleDescription : W.records.saleDescription}</Text>} testId="fleet-plugin-server-sale">
      <FactRows rows={[
        { label: O.forSale, value: sale ? (sale.forSale ? O.on : O.off) : W.records.noSaleRecord, ...(sale && hint && { hint }) },
        { label: O.pool, value: sale?.pool ?? '—', ...(sale?.pool && hint && { hint }) },
        { label: O.location, value: sale?.location ?? '—', ...(sale?.location && hint && { hint }) },
      ]} />
    </Panel></Col>
    <Col xs={24} lg={12}><Panel title={O.record} aside={<Text size="xs" textColor="muted">{O.recordDescription}</Text>} testId="fleet-plugin-server-records">
      <FactRows rows={[
        { label: O.device, value: <code>{device.metadata.name}</code> },
        { label: O.capacity, value: (summary?.machineCapacityRef?.name ?? records.sale?.name) ? <code>{summary?.machineCapacityRef?.name ?? records.sale?.name}</code> : O.none },
        { label: O.summary, value: status ? <code>{status.metadata.name}</code> : W.noSummary },
      ]} />
    </Panel></Col>
  </Row>;
}

/**
 * The Server page's parts, built on the Device page's (deviceDetail): its
 * issues, its Location, Hardware & management and Operations tabs and its
 * component view are reused, regrouped into Overview, Hardware & cabling,
 * Operations and History. The header keeps the Device page's identity
 * strip and sale strip, with the stage and health in front.
 */
export function serverDetail(device: RawDevice, helpers: DetailHelpers, base: DetailView): DetailView {
  const tab = (id: string) => base.tabs.find(item => item.id === id);
  const location = tab('location');
  const hardware = tab('hardware');
  const operations = tab('operations');
  const tabs: RecordTab[] = [
    { id: 'overview', label: W.tabs.overview, content: <Overview device={device} /> },
    {
      id: 'hardware', label: W.tabs.hardware, content: <div className="server-hardware flex min-w-0 flex-col gap-4 lg:flex-row lg:items-start">
        <div className="flex min-w-0 flex-1 flex-col gap-4">
          <Uplinks device={device} helpers={helpers} />
          <Power device={device} helpers={helpers} />
          <Panel title={W.hardware.components} aside={<Text size="xs" textColor="muted">{W.hardware.componentsDescription}</Text>}>{base.primary}</Panel>
          <Panel title={W.hardware.management}>{hardware?.content}</Panel>
        </div>
        <div className="flex min-w-0 flex-col gap-4 lg:w-96 lg:shrink-0">
          <Panel title={W.hardware.placement}>{location?.content}</Panel>
          <Firmware device={device} />
          <Sensors />
        </div>
      </div>,
    },
    ...(operations ? [{ ...operations, label: W.tabs.operations }] : []),
    { id: 'history', label: W.tabs.history, content: <ServerHistory device={device} /> },
  ];
  return {
    summary: <><ServerBadges device={device} />{base.summary}</>,
    // The Device page's Location tab is the Placement part of Hardware & cabling here.
    issues: base.issues.map(issue => issue.tab === 'location' ? { ...issue, tab: 'hardware' } : issue),
    primary: <ServerAnswers device={device} helpers={helpers} />,
    tabs,
    about: base.about,
  };
}
