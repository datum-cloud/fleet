// One site on the Sites page: its header, a line of counts by function, and
// the equipment that is not a server. The servers are the All servers list
// itself, scoped to the site's facilities (pages/capacity-list.tsx).

import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Button, LinkButton } from '@datum-cloud/datum-ui/button';
import { Card } from '@datum-cloud/datum-ui/card';
import { ChevronLeft, ChevronRight } from 'lucide-react';
import { Fragment, useState } from 'react';
import { Link } from 'react-router';
import type { ReactNode } from 'react';
import { SITE_PAGE_WORDS as W } from '../../../shared/wording';
import { displayLabel } from '../lib/display-names';
import { deviceHref } from '../lib/links';
import { FUNCTION_LABEL } from '../lib/hardware-catalog';
import { EQUIPMENT_FUNCTIONS, type EquipmentFunction, type SiteDevice, type SiteScope } from '../lib/site-scope';
import { RACK_FUNCTIONS, rackTally, type FacilityRacks, type RackDevice, type RackFunction } from '../lib/site-racks';
import { RACK_WORDS } from '../../../shared/wording';
import { StatStrip, type Stat } from './fleet-ui';

/**
 * One section of a site's page on its own card: a heading with its count and
 * a hint, actions at the right, then the body. Sections stand apart instead of
 * running together as headings over flat tables.
 */
export function SiteSection({ id, title, count, hint, aside, testId, children }: { id?: string; title: string; count?: ReactNode; hint?: string; aside?: ReactNode; testId?: string; children: ReactNode }) {
  const headingId = `${id ?? testId}-title`;
  return (
    <Card id={id} role="region" aria-labelledby={headingId} className="min-w-0 scroll-mt-4 gap-0 overflow-hidden rounded-lg py-0 shadow-none" data-testid={testId}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 border-b px-4 py-3">
        <Text as="h2" id={headingId} size="lg" weight="semibold">{title}</Text>
        {count !== undefined && <Text size="xs" textColor="muted" className="rounded-full bg-muted px-2 py-0.5 tabular-nums" data-testid="fleet-plugin-site-section-count">{count}</Text>}
        {hint && <Text size="xs" textColor="muted">{hint}</Text>}
        {aside && <span className="ml-auto flex flex-wrap items-center gap-2">{aside}</span>}
      </div>
      {children}
    </Card>
  );
}

/** A group inside a section's card, such as one facility's racks or one function's devices: a muted strip, then its table. */
function SiteGroup({ title, detail, count, aside, testId, id, fn, children }: { title: string; detail?: string; count?: ReactNode; aside?: ReactNode; testId?: string; id?: string; fn?: string; children: ReactNode }) {
  return (
    <div id={id} className="scroll-mt-4 border-b last:border-b-0" data-testid={testId} data-function={fn}>
      <div className="flex flex-wrap items-center gap-x-2 border-b bg-muted/40 px-4 py-1.5 text-sm">
        <Text size="sm" weight="semibold">{title}</Text>
        {detail && <Text size="sm" textColor="muted">{detail}</Text>}
        {count !== undefined && <Text size="xs" textColor="muted">{count}</Text>}
        {aside && <span className="ml-auto">{aside}</span>}
      </div>
      <div className="min-w-0 overflow-x-auto">{children}</div>
    </div>
  );
}

/** Each section's anchor: the summary's counts scroll to it. */
export const siteSectionId = (key: 'racks' | 'servers' | EquipmentFunction) => `fleet-site-${key}`;

/** Racks the header names one by one; above this it counts them. */
const RACKS_NAMED = 8;

/** The site's name, then one line of facts: its facilities, Location and racks. */
export function SiteHeader({ scope, backHref, inventoryHref }: { scope: SiteScope; backHref: string; inventoryHref: string }) {
  const several = scope.facilities.length > 1;
  // A few racks by name; more, by count per facility. The elevations are in Inventory.
  const codeOf = new Map(scope.facilities.map((facility) => [facility.name, facility.code]));
  const named = (rack: SiteScope['racks'][number]) => `${several ? `${codeOf.get(rack.facility)} ` : ''}${rack.label}${rack.units ? ` (${rack.units}U)` : ''}`;
  const rackDetail = scope.racks.length <= RACKS_NAMED ? scope.racks.map(named).join(', ')
    : several ? scope.facilities.map((facility) => `${facility.code} ${scope.racks.filter((rack) => rack.facility === facility.name).length}`).join(', ')
      : undefined;
  return (
    <div className="flex flex-col gap-2" data-testid="fleet-plugin-site-header">
      <Link to={backHref} className="fleet-link inline-flex w-fit items-center gap-1 text-sm"><ChevronLeft size={14} aria-hidden="true" />{W.back}</Link>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
        <Text as="h1" size="xl" weight="semibold">{scope.title}</Text>
        {scope.subtitle && <Text textColor="muted">{scope.subtitle}</Text>}
        <LinkButton as={Link} href={inventoryHref} type="secondary" theme="outline" size="small" className="ml-auto" data-testid="fleet-plugin-site-inventory">{W.inInventory}</LinkButton>
      </div>
      {/* One labelled row per fact, one line per facility: datum-ui has no description list, so a Card holds a two-column grid. */}
      <Card className="gap-0 rounded-md px-3 py-2 shadow-none">
        <dl className="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-6 gap-y-2 text-sm">
          <Fact label={W.facility(scope.facilities.length)} testId="fleet-plugin-site-facilities">
            <ul className="flex flex-col gap-1">
              {scope.facilities.map((facility) => (
                <li key={facility.name} className="flex flex-wrap items-baseline gap-x-2" data-facility={facility.name}>
                  <span className="font-medium">{facility.code}</span>
                  {facility.title && facility.title !== facility.code && <Text size="sm" textColor="muted">{facility.title}</Text>}
                </li>
              ))}
            </ul>
          </Fact>
          {scope.locations.length > 0 && <Fact label={W.location} testId="fleet-plugin-site-location">{scope.locations.join(', ')}</Fact>}
          <Fact label={W.racks} testId="fleet-plugin-site-racks">
            {scope.racks.length
              ? <span className="flex flex-wrap items-baseline gap-x-2"><span className="font-medium">{W.rackCount(scope.racks.length)}</span>{rackDetail && <Text size="sm" textColor="muted">{rackDetail}</Text>}</span>
              : <Text size="sm" textColor="muted">{W.noRacks}</Text>}
          </Fact>
        </dl>
      </Card>
    </div>
  );
}

function Fact({ label, testId, children }: { label: string; testId: string; children: ReactNode }) {
  return (
    <div className="contents" data-testid={testId}>
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="min-w-0">{children}</dd>
    </div>
  );
}

/** Servers, Network, Power, Passive and, when any, Unclassified: each count opens its section. Unknown counts read "?", never 0. */
export function SiteSummary({ racks, servers, equipment }: { racks: number; servers?: number; equipment?: SiteDevice[] }) {
  const count = (fn: EquipmentFunction) => equipment?.filter((item) => item.fn === fn).length;
  const value = (n: number | undefined) => (n === undefined ? '?' : n.toLocaleString('en-US'));
  const items: Stat[] = [
    { key: 'racks', label: W.functions.racks, value: value(racks), count: racks, ...(racks > 0 && { to: `#${siteSectionId('racks')}` }) },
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
    <SiteSection title={W.equipment} count={equipment.length.toLocaleString('en-US')} hint={W.equipmentHint} testId="fleet-plugin-site-equipment">
      {EQUIPMENT_FUNCTIONS.map((fn) => {
        const rows = equipment.filter((item) => item.fn === fn);
        if (fn === 'unclassified' && !rows.length) return null;
        return (
          <SiteGroup key={fn} id={siteSectionId(fn)} fn={fn} title={W.functions[fn]} count={rows.length.toLocaleString('en-US')} aside={fn === 'unclassified' ? <Text size="xs" textColor="muted">{W.unclassifiedHint}</Text> : undefined} testId={`fleet-plugin-site-${fn}`}>
            {rows.length === 0
              ? <Text as="p" size="sm" textColor="muted" className="px-4 py-2">{W.none}</Text>
              : <EquipmentTable rows={rows} base={base} several={several} />}
          </SiteGroup>
        );
      })}
    </SiteSection>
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

const FUNCTION_WORD: Record<RackFunction, string> = { server: W.functions.servers, network: W.functions.network, power: W.functions.power, passive: W.functions.passive, unclassified: W.functions.unclassified };
const units = (n: number) => RACK_WORDS.units.value(n);

/**
 * Site > Facility > Rack > Device: one panel per facility, a row per rack
 * with its height, its units by what the records put in them (the Rack
 * page's own counts) and its Devices by function, opening to those Devices
 * top first. Its elevation is the Rack page in Inventory, which each rack
 * links to. Devices at the facility in no rack are the last row, Unracked.
 */
export function SiteRacks({ facilities, base }: { facilities: FacilityRacks[]; base: string }) {
  const shownFunctions = RACK_FUNCTIONS.filter((fn) => fn !== 'unclassified' || facilities.some((f) => f.racks.some((r) => r.byFunction.unclassified > 0) || f.unracked.some((d) => d.fn === 'unclassified')));
  return (
    <SiteSection id={siteSectionId('racks')} title={W.racksSection} count={facilities.reduce((sum, f) => sum + f.racks.length, 0).toLocaleString('en-US')} hint={W.racksHint} testId="fleet-plugin-site-racks-section">
      {facilities.map(({ facility, racks, unracked }) => (
        <SiteGroup key={facility.name} title={facility.code} detail={facility.title && facility.title !== facility.code ? facility.title : undefined} count={W.rackCount(racks.length)} testId="fleet-plugin-site-facility-racks">
          {racks.length === 0 && unracked.length === 0
            ? <Text as="p" size="sm" textColor="muted" className="px-4 py-2">{W.noFacilityRacks}</Text>
            : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{W.rackHead.rack}</TableHead>
                    <TableHead className="text-right">{W.rackHead.height}</TableHead>
                    <TableHead className="text-right">{W.rackHead.used}</TableHead>
                    <TableHead className="text-right">{W.rackHead.planned}</TableHead>
                    <TableHead className="text-right" title={RACK_WORDS.units.unrecordedHint}>{W.rackHead.unrecorded}</TableHead>
                    {shownFunctions.map((fn) => <TableHead key={fn} className="text-right">{FUNCTION_WORD[fn]}</TableHead>)}
                    <TableHead><span className="sr-only">{W.elevation}</span></TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {racks.map((rack) => (
                    <RackRow key={rack.name} label={rack.label} name={rack.name} devices={rack.devices} byFunction={rack.byFunction} functions={shownFunctions} base={base}
                      height={rack.height !== undefined ? units(rack.height) : <Text size="sm" textColor="muted">{W.noHeight}</Text>}
                      used={rack.units ? units(rack.units.used) : '?'} planned={rack.units ? units(rack.units.planned) : '?'} unrecorded={rack.units ? units(rack.units.unrecorded) : '?'} />
                  ))}
                  {unracked.length > 0 && (
                    <RackRow label={W.unracked} hint={W.unrackedHint} devices={unracked} byFunction={rackTally(unracked)} functions={shownFunctions} base={base} height="—" used="—" planned="—" unrecorded="—" />
                  )}
                </TableBody>
              </Table>
            )}
        </SiteGroup>
      ))}
    </SiteSection>
  );
}

function RackRow({ label, name, hint, devices, byFunction, functions, base, height, used, planned, unrecorded }: { label: string; name?: string; hint?: string; devices: RackDevice[]; byFunction: Record<RackFunction, number>; functions: RackFunction[]; base: string; height: ReactNode; used: ReactNode; planned: ReactNode; unrecorded: ReactNode }) {
  const [open, setOpen] = useState(false);
  const columns = 6 + functions.length;
  return (
    <Fragment>
      <TableRow data-testid="fleet-plugin-site-rack" data-rack={name ?? 'unracked'}>
        <TableCell>
          {devices.length > 0
            ? (
              <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link inline-flex items-center gap-1 text-foreground" aria-expanded={open} aria-label={open ? W.hide(label) : W.show(label)} onClick={() => setOpen((value) => !value)}>
                <ChevronRight size={14} aria-hidden="true" className={open ? 'rotate-90 transition-transform' : 'transition-transform'} />{label}
              </Button>
            )
            : <span className="inline-flex items-center gap-1 pl-[18px]">{label}</span>}
          {hint && <Text size="xs" textColor="muted" className="block">{hint}</Text>}
        </TableCell>
        <TableCell className="text-right tabular-nums">{height}</TableCell>
        <TableCell className="text-right tabular-nums" data-units="used">{used}</TableCell>
        <TableCell className="text-right tabular-nums">{planned}</TableCell>
        <TableCell className="text-right tabular-nums" data-units="unrecorded">{unrecorded}</TableCell>
        {functions.map((fn) => <TableCell key={fn} className="text-right tabular-nums" data-function={fn}>{byFunction[fn] > 0 ? byFunction[fn] : <Text size="sm" textColor="muted">0</Text>}</TableCell>)}
        <TableCell className="text-right">{name && <Link to={`${base}/inventory?kind=Rack&record=${encodeURIComponent(name)}&namespace=default`} className="fleet-link" aria-label={W.elevationOf(label)}>{W.elevation}</Link>}</TableCell>
      </TableRow>
      {open && (
        <TableRow data-testid="fleet-plugin-site-rack-devices" data-rack={name ?? 'unracked'}>
          <TableCell colSpan={columns} className="bg-muted/30 p-0">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="w-24 text-right">{W.deviceHead.unit}</TableHead>
                  <TableHead className="w-20">{W.deviceHead.face}</TableHead>
                  <TableHead>{W.deviceHead.device}</TableHead>
                  <TableHead>{W.deviceHead.function}</TableHead>
                  <TableHead>{W.deviceHead.model}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {devices.map(({ device, fn, placement }) => {
                  const shown = displayLabel(device);
                  const span = placement.position === undefined ? undefined : (placement.height ?? 1) > 1 ? `U${placement.position}–U${placement.position + placement.height! - 1}` : `U${placement.position}`;
                  return (
                    <TableRow key={device.metadata.name} data-testid="fleet-plugin-site-rack-device" data-device={device.metadata.name}>
                      <TableCell className="text-right tabular-nums">{span ?? <Text size="sm" textColor="muted">{name ? W.unitUnknown : '—'}</Text>}</TableCell>
                      <TableCell className="capitalize">{placement.face ?? '—'}</TableCell>
                      <TableCell><Link to={deviceHref(base, device.metadata.namespace ?? 'default', device.metadata.name)} className="fleet-link" aria-label={W.open(shown)}>{shown}</Link></TableCell>
                      <TableCell>{fn === 'unclassified' ? W.functions.unclassified : FUNCTION_LABEL[fn]}</TableCell>
                      <TableCell>{placement.model?.label ?? '—'}</TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
          </TableCell>
        </TableRow>
      )}
    </Fragment>
  );
}
