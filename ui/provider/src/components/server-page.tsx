// The staff Server page: the Device page, for a Device that is a server
// (proposal §3 "The Server page", slice 6). A condensed header with the Power,
// Qualify, Wipe and Recover actions, then one column of cards (server-cards/), every one the same
// datum-ui Card, with
// no tabs: what is it and is it OK first, the hardware and its cabling after,
// and History and Records collapsed at the bottom. Non-server Devices keep the
// plain Device page. Every word comes from ui/shared/wording.ts. See "Server
// page" in docs/development/staff-inventory-ui.md.
import { useMemo, type ReactNode } from 'react';
import { SERVER_PAGE } from '../../../shared/wording';
import type { RawDevice } from '../inventory';
import { useProjectLabels } from '../lib/reservation';
import { recordView, type RecordView } from '../lib/server-page';
import { indexServerStatuses, missingFrom, serverState, summaryForDevice, useServerStatuses, useSummaryClock, type MissingSummary, type RawServerStatus, type ServerStateView } from '../lib/server-status';
import { DevicePowerControl } from './device-power';
import { DeviceRecoveryControl } from './device-recovery';
import { DeviceWipeControl } from './device-wipe';
import { QualifyControl } from './qualify-dialog';
import { ServerCards, serverCardId } from './server-cards';
import type { DetailHelpers, DetailView } from './inventory-record-detail';
import { useDeviceCapacity } from '../lib/device-capacity';
import './capacity.css';
import './server-page.css';

const W = SERVER_PAGE;

/** The server's summary and its words, read the way the Servers page reads them. */
export function useServerSummary(device: RawDevice): { status?: RawServerStatus; state: ServerStateView; missing: MissingSummary; projectLabel: (name: string) => string; now: number; records: RecordView } {
  const read = useServerStatuses(true);
  const now = useSummaryClock();
  const status = useMemo(() => summaryForDevice(indexServerStatuses(read.data), device), [read.data, device]);
  // The records the header already shows, so the page never contradicts it while the summary is not current.
  const capacity = useDeviceCapacity(true).byDevice?.get(device.metadata.name)?.[0];
  const records = useMemo(() => recordView(device, capacity), [device, capacity]);
  const projectLabel = useProjectLabels([status?.status?.heldBy.project, status?.status?.reservedFor?.name, records.machine?.project, records.sale?.reservedFor]);
  const missing = missingFrom(read);
  const state = serverState(status, { missing, projectLabel, now });
  return { status, state, missing, projectLabel, now, records };
}

/** The header's actions: Power ▾, a menu of the actions the BMC offers, Qualify, Wipe, and Recover while a stopped release needs it. */
export function ServerActions({ device }: { device: RawDevice }) {
  const { state, records } = useServerSummary(device);
  return <div className="server-actions flex flex-wrap items-center gap-2" role="group" aria-label={W.actions.label} data-testid="fleet-plugin-server-actions">
    <DevicePowerControl device={device} menu label={W.actions.power} />
    <QualifyControl device={device} state={state} machine={!!records.machine} label={W.actions.qualify} />
    <DeviceWipeControl device={device} label={W.actions.wipe} />
    <DeviceRecoveryControl device={device} label={W.actions.recover} />
  </div>;
}

/**
 * The Server page's parts, built on the Device page's (deviceDetail): its
 * issues, its BMC and discovery facts and its component view are reused as
 * cards (server-cards/). There are no tabs; an issue's Review link goes to
 * the card that shows it.
 */
export function serverDetail(device: RawDevice, helpers: DetailHelpers, base: DetailView, locationEditor?: ReactNode): DetailView {
  return {
    summary: undefined,
    // The discovery card renders only when the Device has management facts, so no link points at one that is absent.
    issues: base.issues.map(issue => {
      if (!issue.tab) return issue;
      const card = issue.tab === 'location' ? 'location' : base.parts?.management ? 'discovery' : undefined;
      return { ...issue, tab: undefined, href: card && `#${serverCardId(card)}` };
    }),
    primary: <ServerCards device={device} helpers={helpers} components={base.primary} management={base.parts?.management} locationEditor={locationEditor} />,
    tabs: [],
    about: base.about,
  };
}
