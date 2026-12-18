// One site on the Sites page: its header, its racks, and
// the equipment that is not a server. The servers are the All servers list
// itself, scoped to the site's facilities (pages/capacity-list.tsx).

import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Button, LinkButton } from '@datum-cloud/datum-ui/button';
import { Card } from '@datum-cloud/datum-ui/card';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@datum-cloud/datum-ui/tabs';
import { ArrowUpRight, Building2, ChevronLeft, ChevronRight, LayoutGrid, MapPin } from 'lucide-react';
import { useState } from 'react';
import { Link } from 'react-router';
import type { ReactNode } from 'react';
import { SITE_PAGE_WORDS as W } from '../../../shared/wording';
import { displayLabel } from '../lib/display-names';
import { deviceHref } from '../lib/links';
import { FUNCTION_LABEL } from '../lib/hardware-catalog';
import { EQUIPMENT_FUNCTIONS, type EquipmentFunction, type SiteDevice, type SiteScope } from '../lib/site-scope';
import { RACK_FUNCTIONS, rackTally, type FacilityRacks, type RackDevice, type RackFunction } from '../lib/site-racks';
import { RACK_WORDS } from '../../../shared/wording';
import { CountChipGroup, type Count, type Tone } from './fleet-ui';
import type { RackUnitCounts } from '../lib/rack-units';
import './site-page.css';

/**
 * One section of a site's page on its own card: a heading with its count and
 * a hint, actions at the right, then the body. Sections stand apart instead of
 * running together as headings over flat tables.
 */
export function SiteSection({ id, title, count, hint, aside, testId, children }: { id?: string; title: string; count?: ReactNode; hint?: string; aside?: ReactNode; testId?: string; children: ReactNode }) {
  const headingId = `${id ?? testId}-title`;
  return (
    <Card id={id} role="region" aria-labelledby={headingId} className="min-w-0 scroll-mt-4 gap-0 overflow-hidden rounded-lg py-0 shadow-none" data-testid={testId}>
      <div className="fleet-card-band flex flex-wrap items-center gap-x-3 gap-y-1 border-b px-4 py-3">
        <Text as="h2" id={headingId} size="lg" weight="semibold">{title}</Text>
        {count !== undefined && <Text size="xs" textColor="muted" className="rounded-full bg-muted px-2 py-0.5 tabular-nums" data-testid="fleet-plugin-site-section-count">{count}</Text>}
        {hint && <Text size="xs" textColor="muted">{hint}</Text>}
        {aside && <span className="fleet-site-section-aside ml-auto flex min-w-0 items-center gap-2">{aside}</span>}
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

/** Each section's anchor, for a link to one section. */
export const siteSectionId = (key: 'racks' | 'servers' | EquipmentFunction) => `fleet-site-${key}`;

/**
 * The site's one header, as in the design: its code large, then a muted line
 * of where it is, its facilities and its racks, and the two ways out at the
 * right. A site of several facilities lists each, with its rack count.
 */
export function SiteHeader({ scope, backHref, inventoryHref, elevationsHref }: { scope: SiteScope; backHref: string; inventoryHref: string; elevationsHref?: string }) {
  const several = scope.facilities.length > 1;
  const heights = scope.racks.map((rack) => rack.units);
  const totalUnits = heights.length > 0 && heights.every((units) => units) ? heights.reduce((sum: number, units) => sum + units!, 0) : undefined;
  const racksIn = (facility: string) => scope.racks.filter((rack) => rack.facility === facility).length;
  return (
    <div className="flex flex-col gap-2" data-testid="fleet-plugin-site-header">
      <Link to={backHref} className="fleet-link inline-flex w-fit items-center gap-1 text-sm"><ChevronLeft size={14} aria-hidden="true" />{W.back}</Link>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
        <div className="flex min-w-0 flex-col gap-1">
          <div className="flex flex-wrap items-baseline gap-x-3">
            <Text as="h1" className="text-3xl font-bold leading-tight tracking-tight">{scope.title}</Text>
            {scope.subtitle && <Text textColor="muted">{scope.subtitle}</Text>}
          </div>
          <div className="fleet-site-facts">
            {scope.locations.length > 0 && (
              <span className="fleet-site-fact" data-testid="fleet-plugin-site-location">
                <MapPin size={14} aria-hidden="true" /><span className="sr-only">{W.location}: </span>{scope.locations.join(', ')}
              </span>
            )}
            <span className="fleet-site-fact" data-testid="fleet-plugin-site-facilities">
              <Building2 size={14} aria-hidden="true" /><span className="sr-only">{W.facility(scope.facilities.length)}: </span>
              <ul className="fleet-site-facility-list">
                {scope.facilities.map((facility) => (
                  <li key={facility.name} data-facility={facility.name}>
                    <span className="text-foreground">{facility.code}</span>
                    {facility.title && facility.title !== facility.code && <> {facility.title}</>}
                    {several && <> ({W.rackCount(racksIn(facility.name))})</>}
                  </li>
                ))}
              </ul>
            </span>
            <span className="fleet-site-fact" data-testid="fleet-plugin-site-racks">
              <span className="sr-only">{W.racks}: </span>
              {scope.racks.length ? `${W.rackCount(scope.racks.length)}${totalUnits ? `, ${totalUnits}U` : ''}` : W.noRacks}
            </span>
          </div>
        </div>
        <div className="fleet-site-header-actions ml-auto flex flex-wrap items-center gap-2">
          {elevationsHref && <LinkButton as={Link} href={elevationsHref} type="secondary" theme="outline" size="xs" className="fleet-site-header-button" icon={<LayoutGrid size={14} aria-hidden="true" />} data-testid="fleet-plugin-site-elevations">{W.elevations}</LinkButton>}
          <LinkButton as={Link} href={inventoryHref} type="secondary" theme="outline" size="xs" className="fleet-site-header-button" icon={<ArrowUpRight size={14} aria-hidden="true" />} data-testid="fleet-plugin-site-inventory">{W.inInventory}</LinkButton>
        </div>
      </div>
    </div>
  );
}

/**
 * Every Device at the site that is not a server: a switch in the card's
 * heading picks one kind (Network, Power, Passive, and Unclassified when any
 * is), each with its count, and the card shows that kind's table, each row
 * its rack and unit where a placement records them. Nothing is
 * shown for what Fleet does not record (cabling here, for one).
 */
export function SiteEquipment({ equipment, base, several }: { equipment: SiteDevice[]; base: string; several: boolean }) {
  const byKind = new Map(EQUIPMENT_FUNCTIONS.map((fn) => [fn, equipment.filter((item) => item.fn === fn)]));
  // Network, Power and Passive always show, disabled at none; Unclassified only when a Device is.
  const kinds = EQUIPMENT_FUNCTIONS.filter((fn) => fn !== 'unclassified' || byKind.get(fn)!.length > 0);
  const firstWithDevices = kinds.find((fn) => byKind.get(fn)!.length > 0) ?? kinds[0];
  const [chosen, choose] = useState<EquipmentFunction>();
  const selected = chosen && byKind.get(chosen)!.length > 0 ? chosen : firstWithDevices;
  const rows = byKind.get(selected)!;
  return (
    <Tabs value={selected} onValueChange={(value) => choose(value as EquipmentFunction)} className="gap-0">
      <SiteSection
        title={W.equipment}
        count={equipment.length.toLocaleString('en-US')}
        testId="fleet-plugin-site-equipment"
        aside={(
          <TabsList className="fleet-segmented" aria-label={W.equipmentKinds}>
            {kinds.map((fn) => {
              const count = byKind.get(fn)!.length;
              return (
                <TabsTrigger key={fn} value={fn} disabled={count === 0} data-testid={`fleet-plugin-site-tab-${fn}`} data-count={count}>
                  {W.functions[fn]}<span className="fleet-site-kind-count">{count.toLocaleString('en-US')}</span>
                </TabsTrigger>
              );
            })}
          </TabsList>
        )}
      >
        <TabsContent value={selected} className="min-w-0 overflow-x-auto" data-testid={`fleet-plugin-site-${selected}`} data-function={selected}>
          {selected === 'unclassified' && <Text as="p" size="xs" textColor="muted" className="border-b px-4 py-1.5">{W.unclassifiedHint}</Text>}
          {rows.length === 0
            ? <Text as="p" size="sm" textColor="muted" className="px-4 py-2">{W.none}</Text>
            : <EquipmentTable rows={rows} base={base} several={several} />}
        </TabsContent>
      </SiteSection>
    </Tabs>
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
  return (
    <SiteSection id={siteSectionId('racks')} title={W.racksSection} count={facilities.reduce((sum, f) => sum + f.racks.length, 0).toLocaleString('en-US')} testId="fleet-plugin-site-racks-section">
      {facilities.map(({ facility, racks, unracked }) => (
        <SiteGroup key={facility.name} title={facility.code} detail={facility.title && facility.title !== facility.code ? facility.title : undefined} count={W.rackCount(racks.length)} testId="fleet-plugin-site-facility-racks">
          {racks.length === 0 && unracked.length === 0
            ? <Text as="p" size="sm" textColor="muted" className="px-4 py-2">{W.noFacilityRacks}</Text>
            : (
              <ul className="divide-y">
                {racks.map((rack) => <RackRow key={rack.name} label={rack.label} name={rack.name} height={rack.height} units={rack.units} devices={rack.devices} byFunction={rack.byFunction} base={base} />)}
                {unracked.length > 0 && <RackRow label={W.unracked} hint={W.unrackedHint} devices={unracked} byFunction={rackTally(unracked)} base={base} />}
              </ul>
            )}
        </SiteGroup>
      ))}
    </SiteSection>
  );
}

const CHIP_TONE: Record<RackFunction, Tone> = { server: 'inUse', network: 'info', power: 'unknown', passive: 'unknown', unclassified: 'unknown' };

/**
 * A rack's units as one bar: used, planned and not recorded, in that order, never "free" (a unit no
 * record names may be empty or unrecorded). Its words say the same, so the bar is one image to a
 * screen reader. Without a height or readable placements it says so instead of drawing.
 */
function UnitsBar({ units, height, label }: { units?: RackUnitCounts; height?: number; label: string }) {
  if (!units) return <Text size="sm" textColor="muted" data-testid="fleet-plugin-site-rack-units">{height === undefined ? W.noHeight : W.unitsUnknown}</Text>;
  const words = W.unitsLine(units.used, units.planned, units.unrecorded, units.height);
  const pct = (value: number) => `${(value / units.height) * 100}%`;
  return (
    <div className="flex min-w-0 flex-col gap-1" data-testid="fleet-plugin-site-rack-units">
      <div className="fleet-units-bar" role="img" aria-label={`${label}: ${words}`}>
        {units.used > 0 && <span data-part="used" style={{ width: pct(units.used) }} />}
        {units.planned > 0 && <span data-part="planned" style={{ width: pct(units.planned) }} />}
      </div>
      <Text size="xs" textColor="muted" aria-hidden="true" className="tabular-nums">
        <span data-units="used">{units.used}U</span> {W.unitWords.used} · <span data-units="planned">{units.planned}U</span> {W.unitWords.planned} · <span data-units="unrecorded">{units.unrecorded}U</span> {W.unitWords.unrecorded}
      </Text>
    </div>
  );
}

function RackRow({ label, name, hint, height, units, devices, byFunction, base }: { label: string; name?: string; hint?: string; height?: number; units?: RackUnitCounts; devices: RackDevice[]; byFunction: Record<RackFunction, number>; base: string }) {
  const [open, setOpen] = useState(false);
  const chips: Count[] = RACK_FUNCTIONS.map((fn) => ({ key: fn, count: byFunction[fn], word: W.chip[fn](byFunction[fn]), tone: CHIP_TONE[fn] }));
  return (
    <li data-testid="fleet-plugin-site-rack" data-rack={name ?? 'unracked'}>
      <div className="fleet-site-rack-row">
        <div className="min-w-0">
          {devices.length > 0
            ? (
              <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link inline-flex items-center gap-1 font-semibold text-foreground" aria-expanded={open} aria-label={open ? W.hide(label) : W.show(label)} onClick={() => setOpen((value) => !value)}>
                <ChevronRight size={14} aria-hidden="true" className={open ? 'rotate-90 transition-transform' : 'transition-transform'} />{label}
              </Button>
            )
            : <span className="inline-flex items-center gap-1 fleet-rack-indent font-semibold">{label}</span>}
          {name && <Text size="xs" textColor="muted" className="block fleet-rack-indent">{height !== undefined ? RACK_WORDS.units.of(height) : W.noHeight}</Text>}
          {hint && <Text size="xs" textColor="muted" className="block fleet-rack-indent">{hint}</Text>}
        </div>
        <div className="min-w-0">{name ? <UnitsBar units={units} height={height} label={label} /> : null}</div>
        <div className="min-w-0"><CountChipGroup items={chips} /></div>
        <div className="text-right">{name && <Link to={`${base}/inventory?kind=Rack&record=${encodeURIComponent(name)}&namespace=default`} className="fleet-link text-sm" aria-label={W.elevationOf(label)}>{W.elevation}</Link>}</div>
      </div>
      {open && (
        <div className="overflow-x-auto border-t bg-muted/30" data-testid="fleet-plugin-site-rack-devices" data-rack={name ?? 'unracked'}>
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
        </div>
      )}
    </li>
  );
}
