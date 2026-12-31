import { Text } from '@datum-cloud/datum-ui/typography';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Link, useLocation } from 'react-router';
import type { ReactNode } from 'react';
import { HOLDER_WORDS, OS_STATE_WORDS, SERVER_PAGE } from '../../../../shared/wording';
import type { RawDevice } from '../../inventory';
import { listedTypes } from '../../lib/hardware-catalog';
import { projectHref } from '../../lib/links';
import { whoFacts } from '../../lib/server-page';
import { useDeviceOperations } from '../../lib/operations';
import { osRow } from '../../lib/server-os';
import { DeviceUsage, pluginBase } from '../device-usage';
import { Pill, stageTone } from '../fleet-ui';
import type { DetailHelpers } from '../inventory-record-detail';
import { useServerSummary } from '../server-page';
import { SiteSection } from '../site-page';
import { StaffWhen } from '../staff-when';
import { age, Facts, NONE, serverCardId, useStage, W } from './shared';

export function LifecycleCard({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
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
    {/* The sale record, as label and value rows (server-page.css): the OS, then state, pool, Location with Change, reservation, Machine and offerings, or the register step. */}
    <div className="fleet-server-sale border-t px-4 py-3">
      <Text as="h3" size="xs" weight="semibold" textColor="muted" className="mb-1 uppercase tracking-wide">{L.sale}</Text>
      <OsFact device={device} />
      <DeviceUsage device={device} devices={helpers.entries.flatMap(entry => entry.kind === 'Device' ? [entry.record as RawDevice] : [])} types={listedTypes(helpers.inventory)} />
    </div>
  </SiteSection>;
}

/** The OS row: the boot disk record on the server's summary, or Unknown with why. Never read from an installation. */
function OsFact({ device }: { device: RawDevice }) {
  const O = W.os;
  const { status, state, missing, now } = useServerSummary(device);
  const running = status?.status?.operation;
  // The install the summary names, as the banner reads it: its catalog label and exact image.
  const install = useDeviceOperations(device).data?.records.find(record => running?.kind === 'DeviceInstallation' && record.kind === running.kind && record.name === running.name);
  const row = osRow({ summary: status, current: state.current, missing, install });
  const tip = (message: string | undefined, content: ReactNode) => message ? <Tooltip message={message}><span className="cursor-default" tabIndex={0}>{content}</span></Tooltip> : content;
  const value = row.kind === 'loading' ? null : row.kind === 'installed'
    ? <span>{tip(row.name, row.label ? [row.label, row.build].filter(Boolean).join(' · ') : OS_STATE_WORDS.Installed.staff)}{row.installedAt && <>{row.label ? ` · ${O.installed} ` : ' '}<StaffWhen at={row.installedAt} form="relative" now={now} /></>}</span>
    : tip(row.tip, row.text);
  return <dl className="inventory-fact-strip" data-testid="fleet-plugin-server-os"><div><dt>{O.label}</dt><dd aria-busy={row.kind === 'loading' || undefined}>{value}</dd></div></dl>;
}
