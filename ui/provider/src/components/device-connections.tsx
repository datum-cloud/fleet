// The Device page's primary view: the device picture, then one dense table
// of its components. The picture is the drawn faceplate when the DeviceType
// records a layout, otherwise the grouped port tiles; it is never toggled.
// Hovering or focusing a tile outlines its row, and the row outlines its
// tile. See "Device page: picture and component table" in
// docs/development/staff-inventory-ui.md.
import { Table, TableBody, TableCaption, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { useId, useMemo, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { useInventoryRead } from '../lib/inventory-read';
import { inInventoryNamespace } from '../lib/inventory-namespace';
import { portTraffic, readTraffic, reportedInterfaces, trafficHistory, trafficMinutes, type TrafficMinutes } from '../lib/network-traffic';
import { interfaceGroups, nameRule, physicalPorts } from '../lib/network-interfaces';
import { deviceCatalog } from '../lib/hardware-catalog';
import { PortHistory } from './port-history';
import { FieldSelect } from './field-select';
import { Link } from 'react-router';
import type { ChassisFace, Device, PhysicalComponent, RackFace } from '../../../shared/fleet-api';
import type { Inventory } from '../inventory';
import {
  connectionGroups, deviceConnections, deviceTitle, groupOf, interfaceAddresses, linkStateWords, portTiles, shortFaceLabel, unmatchedLinks, urgentState, viewNames,
  type ConnectionGroup, type ConnectionLink, type DeviceConnections as JoinResult, type LinkState, type PortTile, type TraceHop, type ViewNames,
} from '../lib/device-connections';
import { faceplate } from '../lib/device-faceplate';
import { unobservedMacs } from '../lib/device-discovery';
import { componentChassisFace, componentRackFace, deviceMountedFace } from '../lib/rack-faces';
import { cableText, peerDetail, PeerTarget, peerText, portsWord, StateText, TileSummary, type Href } from './connection-parts';
import { PortFaceplate, type ComponentHighlight } from './device-faceplate';
import { usePortTelemetry } from './power-telemetry';
import { deviceDrawingModel, FaceplateDrawing, LayoutNotRecorded, moduleStateGlyph, moduleStateWords } from './faceplate-drawing';

/**
 * One table row: a recorded component, a catalog template the Device does
 * not record, a component a Cable names that the Device does not record, or
 * a Cable lane end that matches no recorded position.
 */
interface ComponentRow {
  key: string;
  name: string;
  id: string;
  type?: PhysicalComponent['type'];
  connector?: string;
  chassisFace?: ChassisFace;
  rackFace?: RackFace;
  positions: number;
  /** The most urgent state among its links; unset for a module or item that no Cable names. */
  state?: LinkState;
  links: ConnectionLink[];
  serial?: string;
  assetTag?: string;
  /** The recorded interface MAC address for a port of the same name. */
  mac?: string;
  /** Why the MAC needs checking: discovery read the host NICs and none reports it. */
  macNote?: string;
  /** The position the Cable names, for a lane end that matches no recorded position. */
  unmatched?: { position?: number };
  /** Recorded lanes of this physical port, by lane number. */
  lanes?: { lane: number; row: ComponentRow }[];
}

const GROUP_ORDER = connectionGroups.map(item => item.group);

/**
 * A Device's network ports: the ones it records and the device type's it
 * does not, split into physical ports and recorded lanes of them by the
 * naming rule of the Device's manufacturer. A recorded port the device type
 * lists, by id or by name, is a cage whatever its name.
 */
function devicePorts(device: Device, inventory: Inventory) {
  const catalog = deviceCatalog(device, inventory);
  const templates = (catalog?.model.spec.componentTemplates ?? []).filter(template => template.type === 'NetworkPort');
  const recorded = (device.spec.components ?? []).filter(component => component.type === 'NetworkPort')
    .map(component => ({ id: component.id, name: component.name, typed: templates.some(template => template.id === component.id || template.name === component.name) }));
  const unrecorded = templates.filter(template => !recorded.some(port => port.id === template.id || port.name === template.name))
    .map(template => ({ id: template.id, name: template.name, typed: true }));
  const rule = nameRule(catalog?.manufacturer.spec.canonicalName);
  return { ...physicalPorts([...recorded, ...unrecorded].filter(port => port.name), rule), rule };
}
type DevicePorts = ReturnType<typeof devicePorts>;

/**
 * Every component the Device records, then catalog templates and components
 * only a Cable names (grouped as the picture groups them), then Cable lane
 * ends that `deviceConnections()` cannot place, so every Cable naming the
 * Device has a row. A recorded lane of a physical port is not a row of its
 * own: it is kept on its port.
 */
function componentRows(device: Device, inventory: Inventory, join: JoinResult, unmatched: ConnectionLink[], lanes: DevicePorts['lanes']): ComponentRow[] {
  const tiles = new Map(portTiles(join.links).map(tile => [tile.key, tile]));
  const macs = interfaceAddresses(device).byComponent;
  const unobserved = unobservedMacs(device);
  const mounted = deviceMountedFace(device, inventory);
  const used = new Set<string>();
  const rows: (ComponentRow & { group: ConnectionGroup })[] = (device.spec.components ?? []).map((component, index) => {
    const group = groupOf[component.type];
    const tile = tiles.get(`${group}/${component.id}`);
    if (tile) used.add(tile.key);
    const chassisFace = componentChassisFace(device, inventory, component.id);
    return {
      key: `component/${index}`, group, name: component.name, id: component.id, type: component.type, connector: component.connector,
      chassisFace, rackFace: componentRackFace(mounted, chassisFace), positions: component.positions ?? 1,
      state: tile?.state, links: tile?.links ?? [], serial: component.serial, assetTag: component.assetTag, mac: macs.get(component.id),
      macNote: (device.spec.interfaces ?? []).filter(iface => iface.name === component.name || iface.name === component.id).map(iface => unobserved.get(iface.name)).find(Boolean),
    };
  });
  for (const tile of tiles.values()) {
    if (used.has(tile.key)) continue;
    rows.push({ key: `tile/${tile.key}`, group: tile.group, name: tile.name, id: tile.componentID, type: tile.type, connector: tile.connector, chassisFace: tile.chassisFace, rackFace: tile.rackFace, positions: tile.positions, state: tile.state, links: tile.links });
  }
  rows.sort((a, b) => GROUP_ORDER.indexOf(a.group) - GROUP_ORDER.indexOf(b.group));
  const ports = new Map(rows.map(row => [row.id, row]));
  const folded = new Set<ComponentRow>();
  // A recorded or catalog lane folds into its port, and its most urgent Cable state is the port's.
  for (const row of rows) {
    const lane = row.type === 'NetworkPort' ? lanes.get(row.id) : undefined;
    const port = lane && ports.get(lane.port.id);
    if (!lane || !port || port === row) continue;
    (port.lanes ??= []).push({ lane: lane.lane, row });
    if (port.state && row.state) port.state = urgentState([port.state, row.state]);
    folded.add(row);
  }
  return [...rows.filter(row => !folded.has(row)), ...unmatched.map(link => ({
    key: link.key, name: link.component?.name ?? link.componentID, id: link.componentID, type: link.component?.type, connector: link.component?.connector,
    chassisFace: link.chassisFace, rackFace: link.rackFace, positions: link.positions, state: link.state, links: [link], unmatched: { position: link.position },
  }))];
}

/** Short type words for the dense table; the picture's group headers keep the long ones. */
const TYPE_WORDS: Record<PhysicalComponent['type'], string> = {
  NetworkPort: 'Network', PowerInlet: 'Power inlet', PowerOutlet: 'Power outlet', ConsolePort: 'Console', ConsoleServerPort: 'Console server',
  FrontPort: 'Front pass-through', RearPort: 'Rear pass-through', Module: 'Module', InventoryItem: 'Item', DeviceBay: 'Device bay',
};

const positionPrefix = (row: ComponentRow, link: ConnectionLink) => row.unmatched || (row.positions <= 1 && link.position === 1) ? '' : `Position ${link.position} · `;
const unique = (items: string[]) => [...new Set(items)];

/** The path beyond the peer in words, for a tooltip: a denied peer stays nameless. */
function traceWords(hops: TraceHop[], names: ViewNames) {
  return hops.map(hop => `via internal path to ${hop.via.componentName ?? hop.via.componentID}${hop.via.position > 1 ? ` · position ${hop.via.position}` : ''}${hop.cable ? `, then ${names.cable(hop.cable)} to ${peerText(hop.peer, names)}` : `: ${linkStateWords[hop.state].toLowerCase()}`}`).join('; ');
}

/**
 * Words a cell keeps out of sight but not out of reach: the hover tooltip
 * and, hidden visually, the accessible text.
 */
function Aside({ text }: { text?: string }) {
  return text ? <span className="inventory-visually-hidden"> {text}</span> : null;
}

/** The peer for each cabled position, the Cable as a small secondary link, and the onward path as a count. */
function ConnectedCell({ row, namespace, href, names }: { row: ComponentRow; namespace?: string; href: Href; names: ViewNames }) {
  const cabled = row.links.filter(link => link.cable);
  const open = row.links.filter(link => !link.cable);
  if (!cabled.length) {
    // No cable recorded reads Unknown, never empty: an empty cell would look free.
    if (row.state === 'none') return <span className="inventory-muted">Unknown</span>;
    return null;
  }
  return (
    <ul className="inventory-component-links">
      {cabled.map(link => {
        const detail = peerDetail(link);
        const onward = link.trace.length ? traceWords(link.trace, names) : undefined;
        return (
          <li key={link.key} title={[detail, onward && `Onward: ${onward}`].filter(Boolean).join('\n') || undefined}>
            {positionPrefix(row, link)}<PeerTarget peer={link.peer} namespace={namespace} href={href} names={names} />
            <Aside text={detail} />
            {' '}<span className="inventory-component-via">via <Link to={href('Cable', namespace, link.cable!.name)} title={cableText(link)}>{names.cable(link.cable!)}</Link></span>
            {onward && <span className="inventory-component-via"> · +{link.trace.length} {link.trace.length === 1 ? 'hop' : 'hops'}<Aside text={onward} /></span>}
          </li>
        );
      })}
      {open.length > 0 && row.positions > 1 && <li className="inventory-muted">No cable recorded at position {open.map(link => link.position).join(', ')}</li>}
    </ul>
  );
}

function StateCell({ row }: { row: ComponentRow }) {
  const reasons = unique(row.links.flatMap(link => link.reasons)).join(' ');
  const checks = unique(row.links.flatMap(link => link.checks)).join(' ');
  return (
    <span title={[reasons, checks].filter(Boolean).join('\n') || undefined}>
      {row.state ? <StateText state={row.state} /> : <span className="inventory-muted"><span className="inventory-connection-glyph" aria-hidden="true">{moduleStateGlyph.recorded}</span> {moduleStateWords.recorded}</span>}
      <Aside text={reasons} />
      {checks && <span className="inventory-connection-check"> · Check<Aside text={checks.replace(/^Check:\s*/, '')} /></span>}
    </span>
  );
}

/**
 * The dense component table: one row per component, about 30 px each. The
 * component id, the reasons behind a state and the Cable's medium are
 * tooltips (and accessible text), not columns. With Cables denied, only the
 * components are listed: no state and no peer.
 */
interface Traffic {
  /** A physical port's rate, the sum of the interfaces it carries; "Not reported" when none has one. Nothing for any other component. */
  port: (component: string) => string | undefined;
  /** The interfaces a physical port carries, when it carries more than one. */
  lanes: (component: string) => InterfaceRate[];
  history: (component: string) => React.ReactNode;
}
type InterfaceRate = { name: string; lane?: number; words?: string };
/** The port card says a port reports nothing; a table cell stays empty instead of repeating it on every row. */
const reported = (words?: string) => words === 'Not reported' ? undefined : words;

/** One lane under its physical port: reported by the device, recorded with a Cable, or carrying a Cable recorded on the port. */
interface LaneRow {
  key: string; name: string; lane?: number; words?: string;
  /** The recorded lane component, when there is one. */
  row?: ComponentRow;
  /** The lane's Cable state and peers: the lane component's, and any Cable on the port's own component that lands on this lane. */
  view?: ComponentRow;
}

/**
 * The lane a Cable on the port's own component lands on once the port shows
 * lanes: the breakout lane its end names, else lane 1, which the port's own
 * name is.
 */
const portCableLane = (link: ConnectionLink) => link.breakoutLane ?? 1;

/**
 * A port's lanes: each interface the device reports on it when it reports
 * more than one, each recorded lane that a Cable names, and each breakout
 * lane a Cable on the port names, so every Cable stays in sight. A recorded
 * lane the device does not report, with no Cable, is not shown. Once a port
 * shows lanes, the Cables on the port's own component move to their lane, so
 * the port row names no single peer; a port without lanes keeps its Cable.
 * Conflicts are the links' own states: this only places them.
 */
function laneRows(port: ComponentRow, traffic?: Traffic): { lanes: LaneRow[]; port: ComponentRow } {
  if (port.type !== 'NetworkPort' || port.unmatched) return { lanes: [], port };
  const lanes = new Map<string | number, LaneRow>();
  const add = (lane: number | undefined, name: string) => {
    const key = lane ?? name;
    const entry = lanes.get(key) ?? { key: `${port.key}/lane/${key}`, name, lane };
    lanes.set(key, entry);
    return entry;
  };
  for (const iface of traffic?.lanes(port.id) ?? []) add(iface.lane, iface.name).words = iface.words;
  for (const { lane, row } of port.lanes ?? []) {
    if (lanes.has(lane) || row.links.some(link => link.cable)) add(lane, row.name).row = row;
  }
  const moved = port.links.filter(link => link.cable);
  if (!lanes.size && !moved.some(link => link.breakoutLane !== undefined)) return { lanes: [], port };
  const landed = new Map<LaneRow, ConnectionLink[]>();
  for (const link of moved) {
    const lane = add(portCableLane(link), port.name);
    landed.set(lane, [...landed.get(lane) ?? [], link]);
  }
  for (const lane of lanes.values()) {
    const links = [...lane.row?.links ?? [], ...landed.get(lane) ?? []];
    if (!lane.row && !links.length) continue;
    const states = [...lane.row?.state ? [lane.row.state] : [], ...(landed.get(lane) ?? []).map(link => link.state)];
    lane.view = { key: lane.key, name: lane.name, id: lane.row?.id ?? port.id, positions: 1, links, state: states.length ? urgentState(states) : undefined };
  }
  return {
    lanes: [...lanes.values()].sort((a, b) => (a.lane ?? 0) - (b.lane ?? 0) || a.name.localeCompare(b.name, 'en', { numeric: true })),
    port: moved.length ? { ...port, links: port.links.filter(link => !link.cable) } : port,
  };
}

/** Interface names and their rates, compact: the port card's lanes and the Device's other interfaces. */
function InterfaceRates({ items, label }: { items: InterfaceRate[]; label: string }) {
  return <ul className="inventory-traffic-interfaces" aria-label={label}>
    {items.map(item => <li key={item.name} title={item.words ? `${item.name} · ${item.words}` : item.name}>
      <span>{item.name}</span>{item.words && <span className="inventory-muted"> {item.words}</span>}
    </li>)}
  </ul>;
}

function ComponentTable({ rows, cablesDenied, namespace, href, names, highlight, describedBy, traffic }: { rows: ComponentRow[]; cablesDenied: boolean; namespace?: string; href: Href; names: ViewNames; highlight: ComponentHighlight; describedBy: string; traffic?: Traffic }) {
  const every = rows.flatMap(row => [row, ...(row.lanes ?? []).map(lane => lane.row)]);
  const serials = every.some(row => row.serial);
  const tags = every.some(row => row.assetTag);
  const macs = every.some(row => row.mac);
  return (
    <div className="inventory-scroll inventory-connection-table" role="region" tabIndex={0} aria-label="Components table" aria-describedby={describedBy}>
      <Table className="inventory-dense-table">
        <TableCaption className="inventory-visually-hidden">Components{cablesDenied ? '' : ' and Cables'}</TableCaption>
        <TableHeader>
          <TableRow>
            <TableHead>Component</TableHead>
            <TableHead>Type</TableHead>
            <TableHead>Face</TableHead>
            {!cablesDenied && <><TableHead>State</TableHead><TableHead>Connected to</TableHead></>}
            {macs && <TableHead>MAC address</TableHead>}
            {serials && <TableHead>Serial</TableHead>}
            {traffic && <TableHead>Port traffic</TableHead>}
            {tags && <TableHead>Asset tag</TableHead>}
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map(row => ({ row, ...laneRows(row, traffic) })).map(({ row, lanes, port }) => [
            <TableRow
              key={row.key}
              data-state={row.state}
              data-unmatched={row.unmatched ? '' : undefined}
              data-highlight={highlight.id === row.id ? '' : undefined}
              onPointerEnter={event => { if (event.pointerType === 'mouse') highlight.set(row.id); }}
              onPointerLeave={event => { if (event.pointerType === 'mouse') highlight.clear(row.id); }}
              onFocus={() => highlight.set(row.id)}
              onBlur={() => highlight.clear(row.id)}
            >
              <TableCell>
                <span title={row.name !== row.id ? row.id : undefined}>{row.name}</span>
                {row.unmatched && <span className="inventory-muted"> · {row.unmatched.position === undefined ? 'position not recorded' : `position ${row.unmatched.position}`}</span>}
              </TableCell>
              <TableCell>
                {row.type ? TYPE_WORDS[row.type] : 'Not on this Device'}
                {(row.connector || row.positions > 1) && <span className="inventory-muted"> {[row.connector, row.positions > 1 && `${row.positions} positions`].filter(Boolean).join(' · ')}</span>}
              </TableCell>
              <TableCell>{shortFaceLabel(row.chassisFace, row.rackFace)}</TableCell>
              {!cablesDenied && <>
                <TableCell><StateCell row={port} /></TableCell>
                <TableCell><ConnectedCell row={port} namespace={namespace} href={href} names={names} /></TableCell>
              </>}
              {macs && <TableCell className="inventory-numeric">{row.macNote ? <span data-tone="warning" title={row.macNote}>{row.mac}<span className="inventory-visually-hidden">. Check: {row.macNote}</span></span> : row.mac}</TableCell>}
              {serials && <TableCell className="inventory-numeric">{row.serial}</TableCell>}
              {traffic && <TableCell>{row.type === 'NetworkPort' && !row.unmatched ? reported(traffic.port(row.id)) : undefined}</TableCell>}
              {tags && <TableCell className="inventory-numeric">{row.assetTag}</TableCell>}
            </TableRow>,
            // Lanes follow their port and outline with it: the picture draws the port, not the lane.
            ...lanes.map(lane => (
              <TableRow
                key={lane.key}
                data-lane=""
                data-state={lane.view?.state}
                data-highlight={highlight.id === row.id ? '' : undefined}
                onPointerEnter={event => { if (event.pointerType === 'mouse') highlight.set(row.id); }}
                onPointerLeave={event => { if (event.pointerType === 'mouse') highlight.clear(row.id); }}
                onFocus={() => highlight.set(row.id)}
                onBlur={() => highlight.clear(row.id)}
              >
                <TableCell><span title={lane.row && lane.row.id !== lane.name ? lane.row.id : undefined}>{lane.name}</span></TableCell>
                <TableCell className="inventory-muted">{lane.lane === undefined ? undefined : `Lane ${lane.lane}`}</TableCell>
                <TableCell />
                {!cablesDenied && <>
                  <TableCell>{lane.view && <StateCell row={lane.view} />}</TableCell>
                  <TableCell>{lane.view && <ConnectedCell row={lane.view} namespace={namespace} href={href} names={names} />}</TableCell>
                </>}
                {macs && <TableCell className="inventory-numeric">{lane.row?.mac}</TableCell>}
                {serials && <TableCell className="inventory-numeric">{lane.row?.serial}</TableCell>}
                {traffic && <TableCell>{lane.words}</TableCell>}
                {tags && <TableCell className="inventory-numeric">{lane.row?.assetTag}</TableCell>}
              </TableRow>
            )),
          ])}
        </TableBody>
      </Table>
    </div>
  );
}

type DeviceProps = { device: Device; inventory: Inventory; href: Href };

export function DeviceConnections(props: DeviceProps) {
  const { device, inventory } = props;
  const ports = useMemo(() => devicePorts(device, inventory), [device, inventory]);
  const readable = !inventory.issues?.Device && (inventory.unboundDevices.includes(device) || inventory.slots.some(slot => slot.devices.includes(device)));
  if (import.meta.env.VITE_FLEET_FIXTURES !== 'true' && readable && inInventoryNamespace(device) && device.spec.components?.some(component => component.type === 'NetworkPort')) {
    return <DeviceTraffic {...props} ports={ports} />;
  }
  return <ConnectionsView {...props} ports={ports} />;
}

function DeviceTraffic(props: DeviceProps & { ports: DevicePorts }) {
  const { name, namespace } = props.device.metadata;
  const [minutes, setMinutes] = useState<TrafficMinutes>(60);
  const read = useInventoryRead(() => readTraffic(namespace!, name, AbortSignal.timeout(15000), minutes));
  const query = useQuery({ queryKey: ['fleet-port-traffic', namespace, name, minutes], queryFn: read, refetchInterval: 60000, retry: false });
  const now = Date.now() / 1000;
  const series = query.data;
  const errorText = query.isError ? (query.error.message === 'Not available to you' ? 'Not available to you' : 'Metrics unavailable') : undefined;
  // Each reported interface finds its physical port by name; the rest are the Device's other interfaces.
  const groups = useMemo(() => series && interfaceGroups(props.ports.physical, reportedInterfaces(series), props.ports.rule), [series, props.ports]);
  const physical = new Map(props.ports.physical.map(port => [port.id, port.name]));
  const carried = (id: string) => (groups?.byPort.get(id) ?? []).map(iface => iface.name);
  const traffic: Traffic = {
    port: id => series && physical.has(id) ? portTraffic(series, carried(id), now) ?? 'Not reported' : undefined,
    // Lanes show whenever the port's traffic is not just its own name's, such as lane 2 alone.
    lanes: id => {
      const lanes = groups?.byPort.get(id) ?? [];
      return series && lanes.some(iface => iface.name !== physical.get(id)) ? lanes.map(iface => ({ ...iface, words: portTraffic(series, [iface.name], now) })) : [];
    },
    history: id => series && <PortHistory now={now} minutes={minutes} samples={trafficHistory(series, carried(id)).samples} />,
  };
  // The total adds physical ports only: a port channel or VLAN interface repeats its members' traffic.
  const aggregate = series && groups && trafficHistory(series, [...groups.byPort.values()].flat().map(iface => iface.name));
  const others = series && groups?.other.map(iface => ({ name: iface, words: portTraffic(series, [iface], now) }));
  // One line: the title, why there is no chart when there is none, then the range.
  const status = !aggregate ? errorText ?? 'Loading traffic…' : !aggregate.reporting ? 'Not reported' : undefined;
  const overview = <section aria-label="Device network traffic" className="inventory-component-panel p-3">
    <div className="inventory-traffic-bar">
      <h4>Device network traffic</h4>
      {status && <span className="inventory-muted">{status}</span>}
      <FieldSelect aria-label="Time range" value={String(minutes)}
        options={trafficMinutes.map(value => ({ value: String(value), label: value === 60 ? '1 hour' : value === 120 ? '2 hours' : `${value} minutes` }))}
        onValueChange={next => { const selected = trafficMinutes.find(value => String(value) === next); if (selected) setMinutes(selected); }} />
    </div>
    {aggregate && !status && <PortHistory now={now} samples={aggregate.samples} minutes={minutes} />}
    {others && others.length > 0 && <InterfaceRates items={others} label="Other interfaces" />}
  </section>;
  return <ConnectionsView {...props} traffic={traffic} overview={overview} />;
}

function ConnectionsView({ device, inventory, href, ports, traffic, overview }: DeviceProps & { ports: DevicePorts; traffic?: Traffic; overview?: React.ReactNode }) {
  const headingID = useId();
  const summaryID = useId();
  const join = useMemo(() => deviceConnections(device, inventory), [device, inventory]);
  const unmatched = useMemo(() => unmatchedLinks(device, inventory, join.links), [device, inventory, join]);
  const rows = useMemo(() => componentRows(device, inventory, join, unmatched, ports.lanes), [device, inventory, join, unmatched, ports]);
  const names = useMemo(() => viewNames([...join.links, ...unmatched]), [join, unmatched]);
  // The picture and the count show physical ports; a recorded lane is in the
  // table under its port, and its most urgent Cable state is the port tile's.
  const fold = useMemo(() => {
    const states = new Map<string, LinkState[]>();
    for (const link of join.links) {
      const lane = ports.lanes.get(link.componentID);
      if (lane) states.set(lane.port.id, [...states.get(lane.port.id) ?? [], link.state]);
    }
    return (tile: PortTile): PortTile => {
      const lanes = states.get(tile.componentID);
      return lanes ? { ...tile, state: urgentState([tile.state, ...lanes]) } : tile;
    };
  }, [join, ports]);
  const physicalTile = (tile: PortTile) => !ports.lanes.has(tile.componentID);
  const tiles = useMemo(() => connectionGroups.flatMap(item => portTiles(join.links.filter(link => link.group === item.group)).filter(physicalTile).map(fold)), [join, ports, fold]);
  // The faces come from faceplate(), which draws recorded components with
  // unknown states when Cables are denied.
  const plate = useMemo(() => {
    const drawn = faceplate(device, inventory);
    const faces = drawn.faces
      .map(face => ({ ...face, clusters: face.clusters.map(cluster => ({ ...cluster, tiles: cluster.tiles.filter(physicalTile).map(fold) })).filter(cluster => cluster.tiles.length) }))
      .filter(face => face.clusters.length);
    return { ...drawn, faces };
  }, [device, inventory, ports, fold]);
  // One picture: the drawing when the model records a layout, otherwise the
  // grouped tiles labelled "Layout not recorded". Never both, never toggled.
  // The drawing draws template cells only, so a lane with no cell of its own is never on it.
  const drawing = useMemo(() => {
    const model = deviceDrawingModel(device, inventory);
    return { ...model, tiles: new Map([...model.tiles].map(([id, tile]) => [id, fold(tile)])) };
  }, [device, inventory, fold]);
  const drawn = drawing.layout.recorded;
  const cablesDenied = join.cableAccess === 'denied';
  const namespace = device.metadata.namespace;
  const title = deviceTitle(device);
  const [highlighted, setHighlighted] = useState<string>();
  const highlight = useMemo<ComponentHighlight>(() => ({ id: highlighted, set: setHighlighted, clear: id => setHighlighted(value => value === id ? undefined : value) }), [highlighted]);
  const powerTelemetry = usePortTelemetry({ kind: 'Device', namespace: device.metadata.namespace, name: device.metadata.name, label: title }, { cablesDenied });
  const telemetry: typeof powerTelemetry = tile => {
    const words = tile.type === 'NetworkPort' ? traffic?.port(tile.componentID) : undefined;
    if (!traffic || !words) return powerTelemetry(tile);
    const lanes = traffic.lanes(tile.componentID);
    return { words, source: 'Observed at this network port', section: <>
      <p><strong>Port traffic</strong> · {words}</p>
      {traffic.history(tile.componentID)}
      {lanes.length > 0 && <InterfaceRates items={lanes} label={`${tile.name} lanes`} />}
    </> };
  };

  const picture = drawn
    ? <FaceplateDrawing drawing={drawing} namespace={namespace} href={href} telemetry={telemetry} dense highlight={highlight} />
    : plate.faces.length ? <><LayoutNotRecorded /><PortFaceplate faces={plate.faces} namespace={namespace} href={href} names={names} cablesDenied={cablesDenied} collapseCatalogOnly={!cablesDenied} telemetry={telemetry} dense highlight={highlight} /></> : null;

  // The one count line. Unreadable Cables make every connection unknown, never zero.
  const summary = cablesDenied
    ? <>{rows.length} {rows.length === 1 ? 'component' : 'components'} · <span className="inventory-muted">Cable records are unavailable to you.</span></>
    : <>{portsWord(tiles.length)}{tiles.length > 0 && <> · <TileSummary tiles={tiles} /></>}{join.catalog === 'unavailable' && <span className="inventory-muted"> · device type unavailable</span>}</>;

  return (
    <section className="inventory-connections" aria-labelledby={headingID}>
      <h4 id={headingID} className="inventory-visually-hidden">Components and connections</h4>
      {picture && <div className="inventory-device-picture">{picture}</div>}
      {overview}
      {rows.length ? (
        <div className="inventory-component-panel">
          <div className="inventory-component-bar">
            <p id={summaryID} className="inventory-connection-summary">{summary}</p>
          </div>
          <ComponentTable rows={rows} cablesDenied={cablesDenied} namespace={namespace} href={href} names={names} highlight={highlight} describedBy={summaryID} traffic={traffic} />
        </div>
      ) : <p className="inventory-muted">No typed components or Cable terminations are recorded for this Device.</p>}
    </section>
  );
}
