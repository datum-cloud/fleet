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
import { HEALTH_WORDS, SERVER_PAGE } from '../../../shared/wording';
import type { RawDevice } from '../inventory';
import { PROVIDER_PROJECT } from '../lib/api';
import { machineHref, projectHref } from '../lib/links';
import { portTraffic, readTraffic } from '../lib/network-traffic';
import { useProjectLabels } from '../lib/reservation';
import { ageWords, firmwareRows, ladder, powerRows, uplinkRows, whoFacts, type UplinkRow } from '../lib/server-page';
import { indexServerStatuses, missingFrom, serverState, summaryForDevice, useServerStatuses, useSummaryClock, type RawServerStatus, type ServerHealth, type ServerStateView } from '../lib/server-status';
import { readingWords, useTelemetry } from './power-telemetry';
import { DevicePowerControl } from './device-power';
import { pluginBase } from './device-usage';
import { Facts, FactSection, SmallTable, type RecordTab } from './inventory-record-layout';
import type { DetailHelpers, DetailView } from './inventory-record-detail';
import { Future, healthTone, Panel, Pill, stageTone } from './fleet-ui';
import './capacity.css';
import './server-page.css';

const W = SERVER_PAGE;
const FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

const HEALTH_KEY: Record<ServerHealth, keyof typeof HEALTH_WORDS> = { OK: 'ok', NeedsAction: 'needs-action', Unknown: 'unknown' };

/** The server's summary and its words, read the way the Servers page reads them. */
export function useServerSummary(device: RawDevice): { status?: RawServerStatus; state: ServerStateView; projectLabel: (name: string) => string; now: number } {
  const read = useServerStatuses(true);
  const now = useSummaryClock();
  const status = useMemo(() => summaryForDevice(indexServerStatuses(read.data), device), [read.data, device]);
  const projectLabel = useProjectLabels([status?.status?.heldBy.project, status?.status?.reservedFor?.name]);
  const state = serverState(status, { missing: missingFrom(read), projectLabel, now });
  return { status, state, projectLabel, now };
}

// Unknown is grey, never red: it is not a failure.
function HealthBadge({ health }: { health: ServerHealth }) {
  return <Pill tone={healthTone(health)}>{HEALTH_WORDS[HEALTH_KEY[health]].staff}</Pill>;
}

/** Stage and health badges in front of the Device page's own header: where it is, its identity facts and its sale strip. */
function ServerBadges({ device }: { device: RawDevice }) {
  const { state } = useServerSummary(device);
  return <span className="mr-2 inline-flex items-center gap-1 align-middle" data-testid="fleet-plugin-server-badges">
    {state.stage && <Pill tone={stageTone(state.stage)}>{state.stageLabel}</Pill>}
    <HealthBadge health={state.health} />
  </span>;
}

/** The nine stages, the current one marked. A read-only status, so not datum-ui's interactive Stepper. */
function StageLadder({ state, now, since }: { state: ServerStateView; now: number; since?: string }) {
  const steps = ladder(state.stage);
  const age = since && Number.isFinite(Date.parse(since)) ? ageWords(now - Date.parse(since)) : undefined;
  // Done steps lime with a check, the current one navy, the rest grey (datum-ui badge and theme colours).
  const tone = { passed: 'fleet-lime', current: 'bg-foreground text-background font-semibold', ahead: 'bg-muted text-muted-foreground', unknown: 'bg-muted text-muted-foreground' } as const;
  return <ol className="flex flex-wrap gap-0.5" aria-label={W.ladder.label} data-testid="fleet-plugin-server-ladder">
    {steps.map(step => <li key={step.key} data-state={step.state} title={step.means} aria-current={step.state === 'current' ? 'step' : undefined}
      className={`flex grow items-center gap-1 rounded-sm px-2 py-1 text-xs ${tone[step.state]}`}>
      {step.state === 'passed' && <Check size={12} aria-hidden="true" />}
      <span className="truncate">{step.staff}</span>
      {step.state === 'current' && <span className="font-normal">{age ? W.ladder.since(age) : <span className="inventory-visually-hidden">{W.ladder.current}</span>}</span>}
    </li>)}
  </ol>;
}

function OkCard({ status, state, now }: { status?: RawServerStatus; state: ServerStateView; now: number }) {
  const computed = state.computedAt ? Date.parse(state.computedAt) : NaN;
  return <Panel title={W.ok.title} count={<HealthBadge health={state.health} />} aside={<Text size="xs" textColor="muted">{W.ok.description}</Text>} testId="fleet-plugin-server-ok">
    <div className="flex flex-col gap-3">
      <Facts items={[
        { label: W.ok.health, value: <HealthBadge health={state.health} />, always: true },
        { label: W.ok.reason, value: state.reason, always: true },
        { label: W.ok.operation, value: state.operation },
        { label: W.ok.evidence, value: Number.isFinite(computed) && W.ok.computed(ageWords(now - computed)) },
      ]} />
      {/* The amber of a Needs action badge (status-badge.tsx), so the strip and the pill read as one state in both themes. */}
      <div className={`rounded-md border px-3 py-2 text-sm ${state.next ? 'border-amber-200 bg-amber-100 text-amber-800 dark:border-amber-800 dark:bg-amber-900/20 dark:text-amber-400' : 'bg-muted/40'}`} data-tone={state.next ? 'action' : undefined} data-testid="fleet-plugin-server-next">
        <strong>{W.ok.next}</strong> <span>{state.next ?? (state.current ? W.ok.nothing : W.ok.nextUnknown)}</span>
      </div>
      {(state.raw.length > 0 || (status && !state.current)) && <details className="text-xs text-muted-foreground">
        <summary className="cursor-pointer">{W.ok.detail}</summary>
        <ul className="mt-1 list-disc pl-5">{state.raw.map(line => <li key={line}>{line}</li>)}</ul>
      </details>}
    </div>
  </Panel>;
}

function WhoCard({ status, state, projectLabel }: { status?: RawServerStatus; state: ServerStateView; projectLabel: (name: string) => string }) {
  const base = pluginBase(useLocation().pathname);
  const who = whoFacts(status, state, projectLabel);
  const machine = who.machine && (who.machine.project
    ? <Link to={machineHref(base, who.machine.project, who.machine.namespace, who.machine.name)}>{who.machine.name}</Link>
    : who.machine.name);
  return <Panel title={W.who.title} aside={<Text size="xs" textColor="muted">{W.who.description}</Text>} testId="fleet-plugin-server-who">
    <div className="flex flex-col gap-3">
      <Facts items={[
        { label: W.who.holder, value: who.unknown ? <span title={who.unknown}>{who.holder}<span className="inventory-visually-hidden"> · {who.unknown}</span></span> : who.holder, always: true },
        { label: W.who.customer, value: who.customer },
        { label: W.who.project, value: who.project && <Link to={projectHref(base, who.project.name)}>{who.project.label}</Link> },
        { label: W.who.machine, value: machine },
        { label: W.who.allocation, value: who.allocation },
        { label: W.who.reservedFor, value: who.reservedFor && <Link to={projectHref(base, who.reservedFor.name)}>{who.reservedFor.label}</Link> },
      ]} />
      {who.unknown && <p className="inventory-muted">{who.unknown}</p>}
    </div>
  </Panel>;
}

/** The ladder and the two answer cards: the page's primary view. */
function ServerAnswers({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const { status, state, projectLabel, now } = useServerSummary(device);
  return <div className="flex flex-col gap-4">
    <StageLadder state={state} now={now} since={state.current ? status?.status?.stageSince : undefined} />
    <Glance device={device} helpers={helpers} state={state} />
    <Row gutter={[16, 16]}>
      <Col xs={24} lg={14}><OkCard status={status} state={state} now={now} /></Col>
      <Col xs={24} lg={10}><WhoCard status={status} state={state} projectLabel={projectLabel} /></Col>
    </Row>
  </div>;
}

// Stages that mean qualification passed under the current plan.
const QUALIFIED_STAGES = new Set(['Qualified', 'Offered', 'InUse', 'Releasing']);

/** Five tiles that answer the first questions at a glance. What Fleet cannot read yet is a placeholder naming its slice. */
function Glance({ device, helpers, state }: { device: RawDevice; helpers: DetailHelpers; state: ServerStateView }) {
  const G = W.glance;
  const uplinks = useMemo(() => uplinkRows(device, helpers.inventory), [device, helpers.inventory]);
  const power = useMemo(() => powerRows(device, helpers.inventory), [device, helpers.inventory]);
  const feeds = new Set((power ?? []).flatMap(row => row.feedRef ? [row.feedRef.name] : [])).size;
  const qualification = !state.current ? G.unknown
    : state.reasonCode === 'CommissioningFailed' ? G.failed
      : state.stage && QUALIFIED_STAGES.has(state.stage) ? G.passed : G.notQualified;
  const tiles: { key: string; label: string; value: ReactNode; sub?: ReactNode }[] = [
    { key: 'uplinks', label: G.uplinks, value: uplinks ? G.ports(uplinks.length, uplinks.filter(row => row.peerRef || !row.attention).length) : G.unknown, sub: <Future>{G.linkFuture}</Future> },
    { key: 'power', label: G.power, value: power ? G.psus(power.length, feeds) : G.unknown },
    { key: 'draw', label: G.draw, value: W.hardware.notReported, sub: <Future>{G.drawFuture}</Future> },
    { key: 'qualification', label: G.qualification, value: qualification, sub: <Future>{G.planFuture}</Future> },
    { key: 'running', label: G.running, value: state.operation ?? (state.current ? G.nothingRunning : G.unknown), sub: <Future>{G.historyFuture}</Future> },
  ];
  return <div role="group" aria-label={G.label} className="flex flex-wrap gap-3" data-testid="fleet-plugin-server-glance">
    {tiles.map(tile => <Card key={tile.key} data-key={tile.key} className="min-w-0 grow gap-1 rounded-md px-3 py-2">
      <Text size="xs" weight="semibold" textColor="muted" className="uppercase tracking-wide">{tile.label}</Text>
      <Text weight="semibold">{tile.value}</Text>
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
    { key: 'take-off-sale', label: W.actions.takeOffSale, reason: W.notBuilt.takeOffSale },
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

/** Power ▾, Qualify, Edit record, More. `edit` is the inventory edit control, labelled Edit record. */
export function ServerActions({ device, edit, refresh }: { device: RawDevice; edit: ReactNode; refresh?: ReactNode }) {
  return <div className="server-actions flex flex-wrap items-center gap-2" role="group" aria-label={W.actions.label} data-testid="fleet-plugin-server-actions">
    {refresh}
    <DevicePowerControl device={device} menu label={W.actions.power} />
    <NotBuilt label={W.actions.qualify} reason={W.notBuilt.qualify} />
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
  return <FactSection title={H.uplinks}>
    <p className="inventory-muted">{H.uplinksDescription}</p>
    {!rows ? <p>{H.peersUnknown}</p> : !rows.length ? <p className="inventory-muted">{H.noPorts}</p>
      : <SmallTable label={H.uplinks} head={[H.port, H.peer, H.speed, H.link, H.traffic]} rows={rows.map(row => [
        row.port,
        <span data-attention={row.attention} className={row.attention === 'conflict' ? 'text-destructive' : row.attention ? 'text-muted-foreground' : undefined}>{row.peerDevice ? <Link to={helpers.href('Device', row.peerDevice.namespace, row.peerDevice.name)}>{row.peer}</Link> : row.peer}</span>,
        row.speed,
        <span data-tone={row.linkTone} className={row.linkTone ? 'text-warning' : undefined}>{row.link}</span>,
        traffic(row),
      ])} />}
    <p className="inventory-muted">{H.uplinksNote}</p>
  </FactSection>;
}

function Power({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const rows = useMemo(() => powerRows(device, helpers.inventory), [device, helpers.inventory]);
  const { source, now } = useTelemetry();
  const H = W.hardware;
  return <FactSection title={H.power}>
    <p className="inventory-muted">{H.powerDescription}</p>
    {!rows ? <p>{H.feedsUnknown}</p> : !rows.length ? <p className="inventory-muted">{H.noPsus}</p>
      : <SmallTable label={H.power} head={[H.psu, H.feed, H.outlet, H.rated, H.draw]} rows={rows.map(row => [
        row.psu,
        row.feedRef ? <Link to={helpers.href('PowerFeed', row.feedRef.namespace, row.feedRef.name)}>{row.feed}</Link> : <span className="inventory-muted">{row.feed}</span>,
        row.outlet,
        row.rated,
        readingWords(source.read({ kind: 'Device', namespace: device.metadata.namespace, name: device.metadata.name, componentID: row.componentID }), now) ?? H.notReported,
      ])} />}
    <p className="inventory-muted">{H.powerNote}</p>
  </FactSection>;
}

function Firmware({ device }: { device: RawDevice }) {
  const { now } = useTelemetry();
  const H = W.hardware;
  return <FactSection title={H.firmware}>
    <p className="inventory-muted">{H.firmwareDescription}</p>
    <Facts items={firmwareRows(device, now).map(row => ({ label: row.part, value: row.source ? `${row.version} · ${row.source}` : row.version, always: true }))} />
    <p className="inventory-muted">{H.firmwareNote}</p>
  </FactSection>;
}

function Sensors() {
  return <FactSection title={W.hardware.sensors}>
    <Text>{W.hardware.notReported}</Text>
    <Future>{W.hardware.sensorsNote}</Future>
  </FactSection>;
}

// ---- Overview ----

function Overview({ device }: { device: RawDevice }) {
  const { status } = useServerSummary(device);
  const summary = status?.status;
  const O = W.overview;
  return <div className="flex flex-col gap-4">
    <FactSection title={O.sale}>
      <p className="inventory-muted">{O.saleDescription}</p>
      <Facts items={[
        { label: O.forSale, value: summary && (summary.forSale ? O.on : O.off), always: true, empty: W.who.unknown },
        // Without a summary these are unknown, not unrecorded.
        { label: O.pool, value: summary?.pool, always: true, ...(!summary && { empty: W.who.unknown }) },
        { label: O.location, value: summary?.location, always: true, ...(!summary && { empty: W.who.unknown }) },
      ]} />
    </FactSection>
    <FactSection title={O.record}>
      <p className="inventory-muted">{O.recordDescription}</p>
      <Facts items={[
        { label: O.device, value: <code>{device.metadata.name}</code>, always: true },
        { label: O.capacity, value: summary?.machineCapacityRef && <code>{summary.machineCapacityRef.name}</code>, always: true, empty: O.none },
        { label: O.summary, value: status && <code>{status.metadata.name}</code>, always: true, empty: W.noSummary },
      ]} />
    </FactSection>
    <FactSection title={W.history.title}><p className="inventory-muted">{W.history.placeholder}</p></FactSection>
  </div>;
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
      id: 'hardware', label: W.tabs.hardware, content: <Row gutter={[24, 16]} className="server-hardware">
        <Col xs={24} lg={16} className="flex flex-col gap-4">
          <Uplinks device={device} helpers={helpers} />
          <Power device={device} helpers={helpers} />
          <FactSection title={W.hardware.components}>
            <p className="inventory-muted">{W.hardware.componentsDescription}</p>
            {base.primary}
          </FactSection>
          <FactSection title={W.hardware.management}>{hardware?.content}</FactSection>
        </Col>
        <Col xs={24} lg={8} className="flex flex-col gap-4">
          <FactSection title={W.hardware.placement}>{location?.content}</FactSection>
          <Firmware device={device} />
          <Sensors />
        </Col>
      </Row>,
    },
    ...(operations ? [{ ...operations, label: W.tabs.operations }] : []),
    { id: 'history', label: W.tabs.history, content: <p className="inventory-muted" data-testid="fleet-plugin-server-history">{W.history.placeholder}</p> },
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
