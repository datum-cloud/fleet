// The server page: a condensed header with
// the name, badges, model, location and power, then every fact as a card of
// one kind, the site page's SiteSection on datum-ui Card. One card per topic,
// in page order: Identity, Location and Power and health; Network and
// Lifecycle; Hardware, Power feeds and Firmware; Components and cabling; BMC
// and discovery; then History, with All operations, and Records collapsed. A
// running operation is the header's banner, not a card. Values
// are fields Fleet records; an absent one reads "Not recorded", and a list of
// what is not reported is one muted line. Words come from ui/shared/wording.ts.
// Each card is its own file here; this one lays them out and keeps the
// exports the Server and Device pages import.
import type { ReactNode } from 'react';
import { Link, useLocation } from 'react-router';
import type { RawDevice } from '../../inventory';
import { pluginBase } from '../device-usage';
import { ServerHistory } from '../server-history';
import type { DetailHelpers } from '../inventory-record-detail';
import { SiteSection } from '../site-page';
import { FirmwareCard } from './firmware';
import { HardwareCard } from './hardware';
import { HealthCard } from './health';
import { IdentityCard } from './identity';
import { LifecycleCard } from './lifecycle';
import { LocationCard } from './location';
import { NetworkCard } from './network';
import { serverOperationsHref } from './operation-banner';
import { PowerFeedsCard } from './power-feeds';
import { RecordsFacts } from './records';
import { CollapsibleCard, serverCardId, W } from './shared';
import '../server-page.css';

export { RecordHeader, ServerHeader } from './header';
export { IdentityCard } from './identity';
export { LocationCard } from './location';
export { AddressTable } from './network';
export { OperationBanner, OperationBannerRow, serverOperationsHref } from './operation-banner';
export { blank, CardTable, cardId, CollapsibleCard, Facts, HEALTH_KEY, Missing, muted, NONE, or, serverCardId, tally, usePlace, type CardScope, type Column } from './shared';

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
    <div className="fleet-server-card-wide"><HardwareCard device={device} /></div>
    <div className="fleet-server-card-stack"><PowerFeedsCard device={device} helpers={helpers} /><FirmwareCard device={device} /></div>
    <div className="fleet-server-card-full"><SiteSection id={serverCardId('components')} title={W.components.title} testId="fleet-plugin-server-components"><div className="min-w-0 px-4 py-3">{components}</div></SiteSection></div>
    {management && <div className="fleet-server-card-full"><SiteSection id={serverCardId('discovery')} title={W.discovery.title} testId="fleet-plugin-server-discovery"><div className="fleet-server-discovery min-w-0 px-4 py-3">{management}</div></SiteSection></div>}
    <div className="fleet-server-card-full"><CollapsibleCard id={serverCardId('history')} title={W.history.title} testId="fleet-plugin-server-history-card"><div className="px-4 py-3"><ServerHistory device={device} bare /></div><AllOperations device={device} /></CollapsibleCard></div>
    <div className="fleet-server-card-full"><CollapsibleCard id={serverCardId('records')} title={W.records.title} testId="fleet-plugin-server-records"><RecordsFacts device={device} /></CollapsibleCard></div>
  </div>;
}

/** The History card's last line: every operation on this Device, on the Operations page. */
export function AllOperations({ device }: { device: RawDevice }) {
  const base = pluginBase(useLocation().pathname);
  return <div className="border-t px-4 py-2"><Link to={serverOperationsHref(base, device.metadata.name)} className="fleet-link text-sm">{W.history.allOperations}</Link></div>;
}
