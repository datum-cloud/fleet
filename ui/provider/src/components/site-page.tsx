// One site on the Sites page: its header, a line of counts by function, and
// the equipment that is not a server. The servers are the All servers list
// itself, scoped to the site's facilities (pages/capacity-list.tsx).

import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Text } from '@datum-cloud/datum-ui/typography';
import { ChevronLeft } from 'lucide-react';
import { Link } from 'react-router';
import type { ReactNode } from 'react';
import { SITE_PAGE_WORDS as W } from '../../../shared/wording';
import { displayLabel } from '../lib/display-names';
import { deviceHref } from '../lib/links';
import { EQUIPMENT_FUNCTIONS, type EquipmentFunction, type SiteDevice, type SiteScope } from '../lib/site-scope';
import { Panel, StatStrip, type Stat } from './fleet-ui';

/** Each section's anchor: the summary's counts scroll to it. */
export const siteSectionId = (key: 'servers' | EquipmentFunction) => `fleet-site-${key}`;

/** Racks the header names one by one; above this it counts them. */
const RACKS_NAMED = 8;

/** The site's name, then one line of facts: its facilities, Location and racks. */
export function SiteHeader({ scope, backHref, inventoryHref }: { scope: SiteScope; backHref: string; inventoryHref: string }) {
  const several = scope.facilities.length > 1;
  // A few racks by name; more, by count per facility, so the line stays one line. The elevations are in Inventory.
  const codeOf = new Map(scope.facilities.map((facility) => [facility.name, facility.code]));
  const named = (rack: SiteScope['racks'][number]) => `${several ? `${codeOf.get(rack.facility)} ` : ''}${rack.label}${rack.units ? ` (${rack.units}U)` : ''}`;
  const racks = !scope.racks.length ? W.noRacks
    : scope.racks.length <= RACKS_NAMED ? `${scope.racks.length} · ${scope.racks.map(named).join(', ')}`
      : several ? `${scope.racks.length} · ${scope.facilities.map((facility) => `${facility.code} ${scope.racks.filter((rack) => rack.facility === facility.name).length}`).join(', ')}`
        : String(scope.racks.length);
  return (
    <div className="flex flex-col gap-1" data-testid="fleet-plugin-site-header">
      <Link to={backHref} className="fleet-link inline-flex w-fit items-center gap-1 text-sm"><ChevronLeft size={14} aria-hidden="true" />{W.back}</Link>
      <div className="flex flex-wrap items-baseline gap-x-3">
        <Text as="h1" size="xl" weight="semibold">{scope.title}</Text>
        {scope.subtitle && <Text textColor="muted">{scope.subtitle}</Text>}
      </div>
      <dl className="flex flex-wrap gap-x-5 gap-y-1 text-sm">
        <Fact label={W.facility(scope.facilities.length)} testId="fleet-plugin-site-facilities">
          {scope.facilities.map((facility) => [facility.code, facility.title].filter(Boolean).join(' · ')).join(several ? '; ' : '')}
        </Fact>
        {scope.locations.length > 0 && <Fact label={W.location} testId="fleet-plugin-site-location">{scope.locations.join(', ')}</Fact>}
        <Fact label={W.racks} testId="fleet-plugin-site-racks">{racks}</Fact>
        <span><Link to={inventoryHref} className="fleet-link">{W.inInventory}</Link></span>
      </dl>
    </div>
  );
}

function Fact({ label, testId, children }: { label: string; testId: string; children: ReactNode }) {
  return (
    <div className="flex gap-1" data-testid={testId}>
      <dt className="text-muted-foreground">{label}:</dt>
      <dd>{children}</dd>
    </div>
  );
}

/** Servers, Network, Power, Passive and, when any, Unclassified: each count opens its section. Unknown counts read "?", never 0. */
export function SiteSummary({ servers, equipment }: { servers?: number; equipment?: SiteDevice[] }) {
  const count = (fn: EquipmentFunction) => equipment?.filter((item) => item.fn === fn).length;
  const value = (n: number | undefined) => (n === undefined ? '?' : n.toLocaleString('en-US'));
  const items: Stat[] = [
    { key: 'servers', label: W.functions.servers, value: value(servers), count: servers, to: `#${siteSectionId('servers')}` },
    ...EQUIPMENT_FUNCTIONS.filter((fn) => fn !== 'unclassified' || (count(fn) ?? 0) > 0)
      .map((fn) => ({ key: fn, label: W.functions[fn], value: value(count(fn)), count: count(fn), ...((count(fn) ?? 0) > 0 && { to: `#${siteSectionId(fn)}` }) })),
  ];
  return <StatStrip label={W.byFunction} items={items} testId="fleet-plugin-site-summary" />;
}

/**
 * Every Device at the site that is not a server, one panel per function,
 * each row its rack and unit where a placement records them. Nothing is
 * shown for what Fleet does not record (cabling here, for one).
 */
export function SiteEquipment({ equipment, base, several }: { equipment: SiteDevice[]; base: string; several: boolean }) {
  return (
    <section className="flex flex-col gap-3" aria-labelledby="fleet-site-equipment" data-testid="fleet-plugin-site-equipment">
      <div className="flex flex-wrap items-baseline gap-x-3">
        <Text as="h2" id="fleet-site-equipment" size="lg" weight="semibold">{W.equipment}</Text>
        <Text size="xs" textColor="muted">{W.equipmentHint}</Text>
      </div>
      {EQUIPMENT_FUNCTIONS.map((fn) => {
        const rows = equipment.filter((item) => item.fn === fn);
        if (fn === 'unclassified' && !rows.length) return null;
        return (
          <div key={fn} id={siteSectionId(fn)} className="scroll-mt-4" data-function={fn}>
            <Panel title={W.functions[fn]} count={<Text size="xs" textColor="muted">{rows.length.toLocaleString('en-US')}</Text>} aside={fn === 'unclassified' ? <Text size="xs" textColor="muted">{W.unclassifiedHint}</Text> : undefined} flush testId={`fleet-plugin-site-${fn}`}>
              {rows.length === 0
                ? <Text as="p" size="sm" textColor="muted" className="px-3 py-2">{W.none}</Text>
                : <EquipmentTable rows={rows} base={base} several={several} />}
            </Panel>
          </div>
        );
      })}
    </section>
  );
}

function EquipmentTable({ rows, base, several }: { rows: SiteDevice[]; base: string; several: boolean }) {
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>{W.head.device}</TableHead>
          <TableHead>{W.head.model}</TableHead>
          {several && <TableHead>{W.head.facility}</TableHead>}
          <TableHead>{W.head.rack}</TableHead>
          <TableHead className="text-right">{W.head.position}</TableHead>
          <TableHead>{W.head.face}</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map(({ device, placement }) => {
          const name = displayLabel(device);
          const lifecycle = device.spec.lifecycle && device.spec.lifecycle !== 'Active' ? device.spec.lifecycle : undefined;
          return (
            <TableRow key={device.metadata.name} data-testid="fleet-plugin-site-device" data-device={device.metadata.name}>
              <TableCell>
                <Link to={deviceHref(base, device.metadata.namespace ?? 'default', device.metadata.name)} className="fleet-link" aria-label={W.open(name)}>{name}</Link>
                {lifecycle && <Text size="xs" textColor="muted"> · {lifecycle}</Text>}
              </TableCell>
              <TableCell>{placement.model?.label ?? '—'}</TableCell>
              {several && <TableCell>{placement.facility?.label ?? '—'}</TableCell>}
              <TableCell>{placement.rack?.label ?? <Text size="sm" textColor="muted">{W.notRacked}</Text>}</TableCell>
              <TableCell className="text-right tabular-nums">
                {placement.position !== undefined ? `U${placement.position}` : placement.rack ? <Text size="sm" textColor="muted">{W.noPosition}</Text> : '—'}
              </TableCell>
              <TableCell className="capitalize">{placement.face ?? (placement.position !== undefined ? <Text size="sm" textColor="muted">{W.noPosition}</Text> : '—')}</TableCell>
            </TableRow>
          );
        })}
      </TableBody>
    </Table>
  );
}
