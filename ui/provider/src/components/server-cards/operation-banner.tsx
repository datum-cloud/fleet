// The operation banner: one slim row under the header's facts line while an
// install, wipe, BMC reset or qualification runs, or after one ended in a way
// that needs action (lib/operation-banner.ts). A spinner or icon, the bold
// lead, muted details, then the API's Next sentence and Open detail at the
// right. No pill. At most one, and none for Succeeded or Cancelled.
import { SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { ArrowRight, CircleX, TriangleAlert } from 'lucide-react';
import { Fragment } from 'react';
import { Link, useLocation } from 'react-router';
import { OPERATION_BANNER_WORDS as W } from '../../../../shared/wording';
import type { RawDevice } from '../../inventory';
import { bannerRecord, isBannerKindRecord, operationBanner, unreadableBanner, type OperationBannerView } from '../../lib/operation-banner';
import { useCustody } from '../../lib/device-power';
import { custodyOperation, useDeviceOperations } from '../../lib/operations';
import { useHeldMachineOs } from '../../lib/server-os';
import { useSummaryClock } from '../../lib/server-status';
import { pluginBase } from '../device-usage';
import { useServerSummary } from '../server-page';
import { StaffWhen } from '../staff-when';

/** The Operations page, filtered to one server: Open detail until an operation has a page of its own. */
export const serverOperationsHref = (base: string, device: string) => `${base}/operations?op_server=${encodeURIComponent(device)}`;

/** The banner for this Device's operation, or nothing. */
export function OperationBanner({ device }: { device: RawDevice }) {
  const read = useDeviceOperations(device);
  const custody = useCustody(device);
  const { records } = useServerSummary(device);
  const held = useHeldMachineOs(records.machine);
  const os = held.status === 'ok' ? held.os : undefined;
  const now = useSummaryClock();
  // null: custody was read and names nothing running; undefined: not known.
  const active = custody.data === undefined || custody.isError ? undefined : custody.data ? custodyOperation(custody.data) ?? null : null;
  const record = bannerRecord(read.data?.records, device.metadata.name, active, now);
  // The image by its catalog label only, from the holding Machine; its raw name is the record's, for the tooltip.
  const view = active && isBannerKindRecord(active) ? operationBanner(record, now, { image: os?.attempt?.image?.label, reinstall: os?.state === 'Reinstalling' })
    : read.isError || read.data?.unreadable.length ? unreadableBanner()
      : operationBanner(record, now, { image: os?.attempt?.image?.label, reinstall: os?.state === 'Reinstalling' });
  const href = serverOperationsHref(pluginBase(useLocation().pathname), device.metadata.name);
  return view ? <OperationBannerRow view={view} now={now} href={href} /> : null;
}

/** One banner, drawn from its view. */
export function OperationBannerRow({ view, now, href }: { view: OperationBannerView; now: number; href?: string }) {
  const icon = view.tone === 'danger' ? <CircleX size={15} aria-hidden="true" />
    : view.tone === 'warning' ? <TriangleAlert size={15} aria-hidden="true" />
      : <SpinnerIcon size="xs" aria-hidden />;
  const lead = <b className="font-semibold">{view.lead}</b>;
  return <div className="fleet-op-banner" role="status" data-tone={view.tone} data-state={view.state} data-testid="fleet-plugin-operation-banner">
    <span className="fleet-op-banner-icon">{icon}</span>
    <span className="fleet-op-banner-lead">
      {view.tip ? <Tooltip message={view.tip}><span className="cursor-default" tabIndex={0}>{lead}</span></Tooltip> : lead}
      {view.at && <span className="fleet-op-banner-muted"> {view.at}</span>}
      {view.details.map((detail, i) => <Fragment key={i}>
        <span className="fleet-op-banner-muted" aria-hidden="true"> · </span>
        <span className="fleet-op-banner-muted" data-testid="fleet-plugin-operation-banner-detail">
          {'text' in detail ? detail.text : <>{detail.prefix && `${detail.prefix} `}<StaffWhen at={detail.at} form="absolute" now={now} /></>}
        </span>
      </Fragment>)}
    </span>
    {(view.next || href) && <span className="fleet-op-banner-end">
      {view.next && <span className="fleet-op-banner-next" title={view.next}><span className="fleet-op-banner-muted">{W.next} </span><span data-testid="fleet-plugin-operation-banner-next">{view.next}</span></span>}
      {href && <Link to={href} className="fleet-link inline-flex items-center gap-1">{W.open}<ArrowRight size={14} aria-hidden="true" /></Link>}
    </span>}
  </div>;
}
