import { Text } from '@datum-cloud/datum-ui/typography';
import { useMemo } from 'react';
import { Link } from 'react-router';
import { SERVER_PAGE } from '../../../../shared/wording';
import type { RawDevice } from '../../inventory';
import { powerRows } from '../../lib/server-page';
import type { DetailHelpers } from '../inventory-record-detail';
import { readingWords, useTelemetry } from '../power-telemetry';
import { SiteSection } from '../site-page';
import { blank, CardTable, muted, serverCardId, W } from './shared';

/** Each PSU's feed and the PDU outlet on the way, from Cable records, with its draw when telemetry reports it. */
export function PowerFeedsCard({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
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
