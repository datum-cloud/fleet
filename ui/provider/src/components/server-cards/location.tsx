import { Text } from '@datum-cloud/datum-ui/typography';
import type { ReactNode } from 'react';
import { Link } from 'react-router';
import type { RawDevice } from '../../inventory';
import { deviceDepth, depthLabel } from '../../lib/device-depth';
import type { DetailHelpers } from '../inventory-record-detail';
import { SiteSection } from '../site-page';
import { cardId, Facts, NONE, or, usePlace, W, type CardScope } from './shared';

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
