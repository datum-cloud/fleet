import { describe, expect, it } from 'vitest';
import type { CableEndpoint, Device, PhysicalComponent, PhysicalRecord } from '../../../shared/fleet-api';
import { toInventory, type Inventory } from '../inventory';
import {
  connectorShape, deviceConnections, deviceTitle, localLabel, oppositeFaceCheck, peerLabel, portLayout, portTiles,
  interfaceAddresses, shortLabels, stateCounts, tileCounts, unmatchedLinks, viewNames,
  type ConnectionLink, type PortTile,
} from './device-connections';
import { humanName, isGeneratedName } from './display-names';
import { depthClaims, depthDevices, depthRecords } from './depth-fixtures';

// Synthetic records only.
const NS = 'default';
const C = (id: string, type: PhysicalComponent['type'], positions?: number, name = id): PhysicalComponent => ({ id, name, type, ...(positions ? { positions } : {}) });
const device = (name: string, components: PhysicalComponent[], extra: Partial<Device['spec']> = {}): Device => ({
  metadata: { name, namespace: NS },
  spec: { claimRef: { name: `${name}-claim` }, identity: { model: 'example-model', serial: `SYNTH-${name}` }, displayName: `Example ${name}`, topologyAuthority: 'Cable', components, ...extra },
});
const feed = (name: string, outlets: number): PhysicalRecord => ({
  kind: 'PowerFeed', metadata: { name, namespace: NS },
  spec: { displayName: `Feed ${name}`, supply: { type: 'AC', voltageV: 208, currentA: 30 }, terminations: Array.from({ length: outlets }, (_, index) => C(`outlet-${index + 1}`, 'PowerOutlet', undefined, `Outlet ${index + 1}`)) },
});
const D = (name: string, componentID: string, position = 1): CableEndpoint => ({ deviceRef: { name }, componentID, position });
const P = (name: string, componentID: string, position = 1): CableEndpoint => ({ powerFeedRef: { name }, componentID, position });
const cable = (name: string, medium: string, lanes: [string, CableEndpoint, CableEndpoint][]): PhysicalRecord => ({
  kind: 'Cable', metadata: { name, namespace: NS }, spec: { displayName: name, medium, lanes: lanes.map(([id, a, b]) => ({ id, a, b })) },
});
const inv = (devices: Device[], physical: PhysicalRecord[], issues?: Inventory['issues']): Inventory => ({ ...toInventory([], devices, physical), issues });

const server = device('server-01', [C('psu-1', 'PowerInlet', undefined, 'PSU 1'), C('psu-2', 'PowerInlet', undefined, 'PSU 2'), C('eth0', 'NetworkPort', undefined, 'Ethernet 0'), C('boot-ssd', 'InventoryItem')]);
const leaf = device('leaf-01', [C('swp1', 'NetworkPort'), C('swp2', 'NetworkPort'), C('swp49', 'NetworkPort', 4)]);
const link = (links: ConnectionLink[], componentID: string, position = 1) => links.filter(item => item.componentID === componentID && item.position === position);

describe('deviceConnections', () => {
  it('classifies a single recorded cable as cable recorded, with both ports', () => {
    const result = deviceConnections(server, inv([server, leaf], [cable('dac-01', 'Copper', [['l1', D('server-01', 'eth0'), D('leaf-01', 'swp1')]])]));
    const [eth0] = link(result.links, 'eth0');
    expect(eth0).toMatchObject({ state: 'cabled', group: 'network', cable: { name: 'dac-01', medium: 'Copper', laneID: 'l1' }, peer: { kind: 'Device', access: 'readable', name: 'leaf-01', componentID: 'swp1' } });
    expect(peerLabel(eth0.peer)).toBe('Example leaf-01 · swp1');
  });

  it('classifies an uncabled port as no cable recorded, never free', () => {
    const result = deviceConnections(server, inv([server], []));
    const [eth0] = link(result.links, 'eth0');
    expect(eth0.state).toBe('none');
    expect(eth0.cable).toBeUndefined();
    expect(Object.keys(stateCounts(result.links))).not.toContain('free');
    // Items that do not terminate cables are left out unless a Cable names them.
    expect(link(result.links, 'boot-ssd')).toEqual([]);
  });

  it('marks two Cables claiming the same port as records disagree, keeping both', () => {
    const result = deviceConnections(server, inv([server, leaf], [
      cable('dac-01', 'Copper', [['l1', D('server-01', 'eth0'), D('leaf-01', 'swp1')]]),
      cable('dac-02', 'Copper', [['l1', D('server-01', 'eth0'), D('leaf-01', 'swp2')]]),
    ]));
    const claims = link(result.links, 'eth0');
    expect(claims.map(item => [item.state, item.cable?.name])).toEqual([['conflict', 'dac-01'], ['conflict', 'dac-02']]);
    expect(claims[0].reasons.join(' ')).toMatch(/2 Cable lanes name this position/);
  });

  it('marks a far port claimed by another Cable as records disagree', () => {
    const other = device('server-02', [C('eth0', 'NetworkPort')]);
    const result = deviceConnections(server, inv([server, other, leaf], [
      cable('dac-01', 'Copper', [['l1', D('server-01', 'eth0'), D('leaf-01', 'swp1')]]),
      cable('dac-02', 'Copper', [['l1', D('server-02', 'eth0'), D('leaf-01', 'swp1')]]),
    ]));
    const [eth0] = link(result.links, 'eth0');
    expect(eth0.state).toBe('conflict');
    expect(eth0.reasons.join(' ')).toMatch(/peer port is named by 2 Cable lanes: dac-01, dac-02/);
  });

  it('lets distinct breakout lanes share one port, and shows each lane', () => {
    const lane = (end: CableEndpoint, breakoutLane: number): CableEndpoint => ({ ...end, breakoutLane });
    const others = [2, 3].map(n => device(`server-0${n}`, [C('eth0', 'NetworkPort')]));
    const breakout = cable('brk-01', 'Copper', [1, 2, 3].map(n => [`l${n}`, lane(D('leaf-01', 'swp2'), n), D(`server-0${n}`, 'eth0')]));
    const records = inv([server, ...others, leaf], [breakout]);
    const [eth0] = link(deviceConnections(server, records).links, 'eth0');
    expect(eth0).toMatchObject({ state: 'cabled', peer: { componentID: 'swp2', breakoutLane: 1 } });
    expect(peerLabel(eth0.peer)).toBe('Example leaf-01 · swp2 · lane 1');
    const swp2 = link(deviceConnections(leaf, records).links, 'swp2');
    expect(swp2.map(item => [item.state, item.breakoutLane])).toEqual([['cabled', 1], ['cabled', 2], ['cabled', 3]]);
    expect(localLabel(swp2[1])).toBe('swp2 · lane 2');
    const tile = portTiles(deviceConnections(leaf, records).links).find(item => item.componentID === 'swp2')!;
    expect(tile.lanes.map(lane => lane.state)).toEqual(['cabled']);
    expect(tile.state).toBe('cabled');
    expect(tileCounts(portTiles(deviceConnections(leaf, records).links)).conflict).toBe(0);
  });

  it('marks a whole-port Cable beside a breakout lane, or one lane named twice, as records disagree', () => {
    const lane = (end: CableEndpoint, breakoutLane: number): CableEndpoint => ({ ...end, breakoutLane });
    const other = device('server-02', [C('eth0', 'NetworkPort')]);
    for (const second of [D('leaf-01', 'swp2'), lane(D('leaf-01', 'swp2'), 1)]) {
      const records = inv([server, other, leaf], [
        cable('brk-01', 'Copper', [['l1', lane(D('leaf-01', 'swp2'), 1), D('server-01', 'eth0')]]),
        cable('dac-02', 'Copper', [['l1', second, D('server-02', 'eth0')]]),
      ]);
      expect(link(deviceConnections(leaf, records).links, 'swp2').map(item => item.state)).toEqual(['conflict', 'conflict']);
      expect(portTiles(deviceConnections(leaf, records).links).find(item => item.componentID === 'swp2')!.state).toBe('conflict');
      expect(link(deviceConnections(server, records).links, 'eth0')[0].reasons.join(' ')).toMatch(/peer port is named by 2 Cable lanes/);
    }
  });

  it('marks a Cable naming a component the Device does not record as records disagree', () => {
    const result = deviceConnections(server, inv([server, leaf], [cable('dac-stray', 'Copper', [['l1', D('server-01', 'eth9'), D('leaf-01', 'swp2')]])]));
    const [orphan] = link(result.links, 'eth9');
    expect(orphan).toMatchObject({ state: 'conflict', group: 'unrecorded', component: undefined });
    expect(orphan.reasons[0]).toMatch(/names component "eth9", which this Device does not record/);
  });

  it('marks a Cable naming a position above the recorded count as records disagree', () => {
    const result = deviceConnections(server, inv([server, leaf], [cable('dac-03', 'Copper', [['l1', D('server-01', 'eth0', 2), D('leaf-01', 'swp2')]])]));
    expect(link(result.links, 'eth0', 1)[0].state).toBe('none');
    const [orphan] = link(result.links, 'eth0', 2);
    expect(orphan).toMatchObject({ state: 'conflict', group: 'network' });
    expect(orphan.reasons[0]).toMatch(/position 2; this Device records 1/);
  });

  it('marks a peer component the peer does not record as records disagree', () => {
    const result = deviceConnections(server, inv([server, leaf], [cable('dac-01', 'Copper', [['l1', D('server-01', 'eth0'), D('leaf-01', 'swp99')]])]));
    expect(link(result.links, 'eth0')[0]).toMatchObject({ state: 'conflict', reasons: ['The peer does not record component "swp99".'] });
  });

  it('marks a missing peer record as peer unavailable, naming only what the Cable records', () => {
    const result = deviceConnections(server, inv([server], [cable('dac-01', 'Copper', [['l1', D('server-01', 'eth0'), D('leaf-02', 'swp1')]])]));
    const [eth0] = link(result.links, 'eth0');
    expect(eth0.state).toBe('unavailable');
    expect(eth0.peer).toMatchObject({ access: 'missing', name: 'leaf-02' });
    expect(peerLabel(eth0.peer)).toBe('leaf-02 · swp1 (record not found)');
  });

  it('marks a denied peer collection as peer unavailable without leaking its identity', () => {
    const result = deviceConnections(server, inv([server], [
      feed('feed-a', 8),
      cable('pwr-01', 'Power', [['power', P('feed-a', 'outlet-7'), D('server-01', 'psu-1')]]),
    ], { PowerFeed: { status: 403 } }));
    const [psu] = link(result.links, 'psu-1');
    expect(psu.state).toBe('unavailable');
    expect(psu.peer).toEqual({ kind: 'PowerFeed', access: 'denied' });
    expect(JSON.stringify(psu.peer)).not.toMatch(/feed-a|outlet-7/);
    expect(peerLabel(psu.peer)).toBe('Power feed unavailable');
  });

  it('treats denied Cable reads as unknown connections, not as no cable recorded', () => {
    const result = deviceConnections(server, inv([server], [], { Cable: { status: 403 } }));
    expect(result).toMatchObject({ cableAccess: 'denied', links: [] });
  });

  it('lists DeviceType templates the Device does not record as catalog only', () => {
    const typed = device('server-03', [C('eth0', 'NetworkPort')], { deviceTypeRef: { name: 'example-type' } });
    const physical: PhysicalRecord[] = [
      { kind: 'Manufacturer', metadata: { name: 'example-maker', namespace: NS }, spec: { displayName: 'Example maker', canonicalName: 'Example maker' } },
      { kind: 'DeviceType', metadata: { name: 'example-type', namespace: NS }, spec: { displayName: 'Example type', manufacturerRef: { name: 'example-maker' }, model: 'example-model', componentTemplates: [C('eth0', 'NetworkPort'), C('eth1', 'NetworkPort'), C('psu-1', 'PowerInlet')] } },
    ];
    const result = deviceConnections(typed, inv([typed], physical));
    expect(result.catalog).toBe('compared');
    expect(result.links.filter(item => item.state === 'catalog').map(item => [item.componentID, item.group])).toEqual([['eth1', 'network'], ['psu-1', 'power']]);
    expect(deviceConnections(typed, inv([typed], physical, { DeviceType: { status: 403 } })).catalog).toBe('unavailable');
  });

  it('maps each breakout lane to its own position and peer', () => {
    const servers = [1, 2, 3, 4].map(n => device(`server-1${n}`, [C('eth0', 'NetworkPort')]));
    const breakout = cable('brk-49', 'Copper', [1, 2, 3, 4].map(n => [`lane-${n}`, D('leaf-01', 'swp49', n), D(`server-1${n}`, 'eth0')]));
    const data = inv([leaf, ...servers], [breakout]);
    const result = deviceConnections(leaf, data);
    expect([1, 2, 3, 4].map(n => link(result.links, 'swp49', n)[0]).map(item => [item.state, item.cable?.laneID, item.cable?.laneCount, item.peer?.name])).toEqual([
      ['cabled', 'lane-1', 4, 'server-11'], ['cabled', 'lane-2', 4, 'server-12'], ['cabled', 'lane-3', 4, 'server-13'], ['cabled', 'lane-4', 4, 'server-14'],
    ]);
    expect(localLabel(link(result.links, 'swp49', 3)[0])).toBe('swp49 · position 3');
    const [fromServer] = link(deviceConnections(servers[2], data).links, 'eth0');
    expect(fromServer.peer).toMatchObject({ name: 'leaf-01', componentID: 'swp49', position: 3, multiPosition: true });
    expect(peerLabel(fromServer.peer)).toMatch(/· swp49 · position 3$/);
  });

  it('joins PSU inlets to PowerFeed outlets with the recorded rating, leaving other inlets unknown', () => {
    const result = deviceConnections(server, inv([server], [feed('feed-a', 8), cable('pwr-01', 'Power', [['power', P('feed-a', 'outlet-7'), D('server-01', 'psu-1')]])]));
    const [psu1] = link(result.links, 'psu-1');
    expect(psu1).toMatchObject({ state: 'cabled', group: 'power', peer: { kind: 'PowerFeed', componentName: 'Outlet 7', supply: 'AC · 208 V · 30 A' } });
    expect(link(result.links, 'psu-2')[0].state).toBe('none');
  });

  it('marks a PowerFeed outlet the feed does not record as records disagree', () => {
    const result = deviceConnections(server, inv([server], [feed('feed-a', 2), cable('pwr-01', 'Power', [['power', P('feed-a', 'outlet-7'), D('server-01', 'psu-1')]])]));
    expect(link(result.links, 'psu-1')[0].state).toBe('conflict');
  });

  it('traces a PSU through a PDU outlet-to-inlet path to its feed', () => {
    const pdu = device('pdu-01', [C('inlet', 'PowerInlet', undefined, 'Inlet'), C('out-3', 'PowerOutlet', undefined, 'Outlet 3')], { internalMappings: [{ from: { componentID: 'out-3', position: 1 }, to: { componentID: 'inlet', position: 1 } }] });
    const data = inv([server, pdu], [
      feed('feed-a', 8),
      cable('pwr-srv', 'Power', [['power', D('pdu-01', 'out-3'), D('server-01', 'psu-1')]]),
      cable('pwr-pdu', 'Power', [['power', P('feed-a', 'outlet-1'), D('pdu-01', 'inlet')]]),
    ]);
    const [psu1] = link(deviceConnections(server, data).links, 'psu-1');
    expect(psu1.peer).toMatchObject({ name: 'pdu-01', componentName: 'Outlet 3' });
    expect(psu1.trace).toEqual([expect.objectContaining({ via: { componentID: 'inlet', componentName: 'Inlet', position: 1 }, state: 'cabled', cable: expect.objectContaining({ name: 'pwr-pdu' }), peer: expect.objectContaining({ kind: 'PowerFeed', name: 'feed-a', componentName: 'Outlet 1' }) })]);
    // From the PDU itself, the outlet shows its own internal path.
    const [outlet] = link(deviceConnections(pdu, data).links, 'out-3');
    expect(outlet.internal).toEqual({ componentID: 'inlet', componentName: 'Inlet', position: 1 });
  });

  it('traces a pass-through path and stops with no cable recorded beyond the panel', () => {
    const panel = device('panel-01', [C('front-1', 'FrontPort'), C('rear-1', 'RearPort', 2)], { internalMappings: [{ from: { componentID: 'front-1', position: 1 }, to: { componentID: 'rear-1', position: 2 } }] });
    const data = inv([server, panel], [cable('cat6-01', 'Copper', [['l1', D('server-01', 'eth0'), D('panel-01', 'front-1')]])]);
    const [eth0] = link(deviceConnections(server, data).links, 'eth0');
    expect(eth0.state).toBe('cabled');
    expect(eth0.trace).toEqual([{ via: { componentID: 'rear-1', componentName: 'rear-1', position: 2 }, state: 'none', reasons: [] }]);
  });

  it('stops a trace at an unreadable hop without naming it', () => {
    const pdu = device('pdu-01', [C('inlet', 'PowerInlet'), C('out-3', 'PowerOutlet')], { internalMappings: [{ from: { componentID: 'out-3', position: 1 }, to: { componentID: 'inlet', position: 1 } }] });
    const data = inv([server, pdu], [
      cable('pwr-srv', 'Power', [['power', D('pdu-01', 'out-3'), D('server-01', 'psu-1')]]),
      cable('pwr-pdu', 'Power', [['power', P('feed-hidden', 'outlet-1'), D('pdu-01', 'inlet')]]),
    ], { PowerFeed: { status: 403 } });
    const [psu1] = link(deviceConnections(server, data).links, 'psu-1');
    expect(psu1.trace).toEqual([expect.objectContaining({ state: 'unavailable', peer: { kind: 'PowerFeed', access: 'denied' } })]);
  });

  it('ignores Cables in other namespaces', () => {
    const foreign = { ...cable('dac-x', 'Copper', [['l1', D('server-01', 'eth0'), D('leaf-01', 'swp1')]]), metadata: { name: 'dac-x', namespace: 'other' } };
    expect(link(deviceConnections(server, inv([server, leaf], [foreign])).links, 'eth0')[0].state).toBe('none');
  });
});

describe('component faces in the connection join', () => {
  const faced = toInventory(depthClaims, depthDevices, depthRecords);
  const named = (name: string) => depthDevices.find(record => record.metadata.name === name)!;

  it('inherits chassis faces from templates and derives the rack face from the mounted face', () => {
    const { links } = deviceConnections(named('leaf-01'), faced);
    expect(link(links, 'swp1')[0]).toMatchObject({ chassisFace: 'Front', rackFace: 'rear' });
    expect(link(links, 'psu-1')[0]).toMatchObject({ chassisFace: 'Rear', rackFace: 'front' });
    const compute = deviceConnections(named('compute-07'), faced).links;
    expect(link(compute, 'eth0')[0]).toMatchObject({ chassisFace: 'Rear', rackFace: 'rear' });
    expect(link(compute, 'console')[0]).toMatchObject({ chassisFace: 'Front', rackFace: 'front' });
  });

  it('keeps the face unknown without a template, and the rack face unknown without a mounted face', () => {
    expect(link(deviceConnections(named('appliance-03'), faced).links, 'net0')[0]).toMatchObject({ chassisFace: undefined, rackFace: undefined });
    const unmounted = { ...named('leaf-01'), spec: { ...named('leaf-01').spec, reportedPlacement: { ...named('leaf-01').spec.reportedPlacement!, face: undefined } } };
    const [swp1] = link(deviceConnections(unmounted, faced).links, 'swp1');
    expect(swp1).toMatchObject({ chassisFace: 'Front', rackFace: undefined });
    const hidden = deviceConnections(named('leaf-01'), { ...faced, issues: { DeviceType: { status: 403 } } }).links;
    expect(hidden.every(item => item.chassisFace === undefined && item.rackFace === undefined)).toBe(true);
  });

  it('adds a soft check, never a conflict, when a Cable lands on opposite rack faces', () => {
    const { links } = deviceConnections(named('compute-07'), faced);
    const [eth1] = link(links, 'eth1');
    expect(eth1.state).toBe('cabled');
    expect(eth1.reasons).toEqual([]);
    expect(eth1.peer?.rackFace).toBe('front');
    expect(eth1.checks).toEqual(['Check: this end is on the rack rear and the far end on the rack front. Confirm the records; opposite faces can be correct.']);
    // The reversed leaf's chassis-front ports face the rack rear, like eth0.
    const [eth0] = link(links, 'eth0');
    expect(eth0).toMatchObject({ state: 'cabled', rackFace: 'rear', peer: { rackFace: 'rear' }, checks: [] });
    // Power feeds have no faces.
    expect(link(links, 'psu-1')[0].checks).toEqual([]);
  });

  it('never derives a face for an unreadable peer', () => {
    const { links } = deviceConnections(named('compute-07'), { ...faced, issues: { Device: { status: 403 } } });
    const [eth1] = link(links, 'eth1');
    expect(eth1.peer).toEqual({ kind: 'Device', access: 'denied' });
    expect(eth1.checks).toEqual([]);
  });

  it.each([[undefined, 'rear'], ['front', undefined], ['front', 'front']] as const)('adds no check for %s to %s', (local, far) => {
    expect(oppositeFaceCheck(local, far)).toEqual([]);
  });
});

describe('name condensation', () => {
  const record = (name: string, displayName?: string) => ({ metadata: { name }, spec: { displayName } });

  it('prefers display names and human resource names, never generated ones', () => {
    expect(isGeneratedName('netbox-ca213d185ea9153b853f295e')).toBe(true);
    expect(isGeneratedName('00000000-0000-4000-8000-000000000001')).toBe(true);
    expect(isGeneratedName('pdu-a.rack-01.ex1')).toBe(false);
    expect(humanName(record('netbox-30ba6ae0ee289bda385a7a96', 'Leaf 1'))).toBe('Leaf 1');
    expect(humanName(record('pdu-a.rack-01.ex1'))).toBe('pdu-a.rack-01.ex1');
    // Importers often copy the generated name into displayName.
    expect(humanName(record('netbox-30ba6ae0ee289bda385a7a96', 'netbox-30ba6ae0ee289bda385a7a96'))).toBeUndefined();
    const imported = device('netbox-30ba6ae0ee289bda385a7a96', [], { displayName: undefined, identity: { manufacturer: 'Example Networks', model: 'EX-1' } });
    expect(deviceTitle(imported)).toBe('Example Networks EX-1');
  });

  it('names unnamed records by kind and medium, and disambiguates records that would read the same', () => {
    const host = (name: string) => device(name, [C('eth0', 'NetworkPort')], { displayName: undefined });
    const subject = device('server-09', [C('eth0', 'NetworkPort'), C('eth1', 'NetworkPort'), C('eth2', 'NetworkPort')]);
    const data = inv([subject, host('netbox-30ba6ae0ee289bda385a7a96'), host('netbox-41cb7bf1ff39acebb496b8a7'), host('rack9-host')], [
      { ...cable('netbox-ca213d185ea9153b853f295e', 'Copper', [['l1', D('server-09', 'eth0'), D('netbox-30ba6ae0ee289bda385a7a96', 'eth0')]]) },
      { ...cable('netbox-77aa13d185ea9153b853a1c0', 'Copper', [['l1', D('server-09', 'eth1'), D('netbox-41cb7bf1ff39acebb496b8a7', 'eth0')]]) },
      { ...cable('netbox-99bb13d185ea9153b853b2d1', 'Fibre', [['l1', D('server-09', 'eth2'), D('rack9-host', 'eth0')]]) },
    ]);
    const { links } = deviceConnections(subject, data);
    const names = viewNames(links);
    const [eth0, eth1, eth2] = ['eth0', 'eth1', 'eth2'].map(id => link(links, id)[0]);
    expect(eth0.cable?.label).toBeUndefined();
    expect([eth0, eth1, eth2].map(item => names.cable(item.cable!))).toEqual(['Copper cable #295e', 'Copper cable #a1c0', 'Fibre cable']);
    expect([eth0, eth1, eth2].map(item => names.peer(item.peer!))).toEqual(['Unnamed device #7a96', 'Unnamed device #b8a7', 'rack9-host']);
    expect(peerLabel(eth0.peer, names.peer(eth0.peer!))).toBe('Unnamed device #7a96 · eth0');
  });

  it('never names or disambiguates a denied peer', () => {
    const data = inv([server], [feed('feed-a', 8), feed('feed-b', 8),
      cable('pwr-01', 'Power', [['power', P('feed-a', 'outlet-1'), D('server-01', 'psu-1')]]),
      cable('pwr-02', 'Power', [['power', P('feed-b', 'outlet-1'), D('server-01', 'psu-2')]]),
    ], { PowerFeed: { status: 403 } });
    const { links } = deviceConnections(server, data);
    const names = viewNames(links);
    expect(links.filter(item => item.peer).map(item => names.peer(item.peer!))).toEqual(['Power feed unavailable', 'Power feed unavailable']);
  });
});

describe('port tiles', () => {
  const tile = (name: string, componentID = name, extra: Partial<PortTile> = {}): PortTile => ({ key: componentID, group: 'network', componentID, name, shape: 'generic', positions: 1, state: 'none', lanes: [], links: [], ...extra });

  it('groups positions into one tile per component, showing the most urgent lane', () => {
    const servers = [1, 2].map(n => device(`server-1${n}`, [C('eth0', 'NetworkPort')]));
    const data = inv([leaf, ...servers], [
      cable('brk-49', 'Copper', [[`lane-1`, D('leaf-01', 'swp49', 1), D('server-11', 'eth0')]]),
      cable('brk-49b', 'Copper', [[`lane-1`, D('leaf-01', 'swp49', 2), D('server-12', 'eth0')], [`lane-2`, D('leaf-01', 'swp49', 2), D('server-11', 'eth0')]]),
    ]);
    const tiles = portTiles(deviceConnections(leaf, data).links);
    const swp49 = tiles.find(item => item.componentID === 'swp49')!;
    expect(swp49.lanes.map(lane => [lane.position, lane.state, lane.links.length])).toEqual([[1, 'conflict', 1], [2, 'conflict', 2], [3, 'none', 1], [4, 'none', 1]]);
    expect(swp49.state).toBe('conflict');
    expect(tiles.map(item => item.componentID)).toEqual(['swp1', 'swp2', 'swp49']);
    expect(tileCounts(tiles)).toEqual({ cabled: 0, none: 2, conflict: 1, unavailable: 0, catalog: 0 });
  });

  it('derives short faceplate labels that stay unique within a group', () => {
    const labels = shortLabels([
      tile('PSU 1'), tile('swp49'), tile('Ethernet 0', 'eth0'), tile('Outlet 24', 'outlet-24'), tile('Front port 1', 'front-port-1'), tile('Rear port 1', 'rear-port-1'),
      tile('Serial console', 'console'), tile('Management interface', 'management-interface'),
    ]);
    const tiles = ['PSU 1', 'swp49', 'eth0', 'outlet-24', 'front-port-1', 'rear-port-1', 'console', 'management-interface'];
    // "1" would repeat for the front and rear ports, so both take initials.
    // condensedName() gives the shared abbreviations (eth0, O24) first.
    expect(tiles.map(key => labels.get(key))).toEqual(['PSU 1', 'swp49', 'eth0', 'O24', 'FP1', 'RP1', 'console', 'Manage…']);
    // Identical names with nothing else to tell them apart are numbered.
    const same = shortLabels([tile('Uplink port', 'uplink-port-a'), tile('Uplink port', 'uplink-port-b')]);
    expect([same.get('uplink-port-a'), same.get('uplink-port-b')]).toEqual(['Uplink…·1', 'Uplink…·2']);
  });

  it('shapes tiles only for connectors that clearly name a family', () => {
    expect(['RJ45', 'rj-45 keystone', 'SFP28', 'SFP+', 'QSFP28', 'QSFP-DD', 'IEC C14', 'C13', 'IEC C20', 'LC duplex', undefined, 'C130 custom'].map(connectorShape))
      .toEqual(['rj45', 'rj45', 'sfp', 'sfp', 'qsfp', 'qsfp', 'iec', 'iec', 'iec', 'lc', 'generic', 'generic']);
  });

  it('lays tiles out by face, then by type in recorded order, with an unknown face when none is recorded', () => {
    const sw = device('switch-02', [C('swp1', 'NetworkPort'), C('swp2', 'NetworkPort'), C('console', 'ConsolePort'), C('psu-1', 'PowerInlet')]);
    const { links } = deviceConnections(sw, inv([sw], []));
    expect(portLayout(links).map(face => [face.title, face.clusters.map(cluster => cluster.title)])).toEqual([['Face unknown', ['Network', 'Console', 'Power']]]);
    const faces = portLayout(links, item => item.group === 'power' ? 'Rear' : 'Front');
    expect(faces.map(face => [face.face, face.clusters.map(cluster => cluster.tiles.map(item => item.componentID))])).toEqual([
      ['Front', [['swp1', 'swp2'], ['console']]],
      ['Rear', [['psu-1']]],
    ]);
  });
});

describe('links against every Cable that names the Device', () => {
  // The same match the Device page's former Cable records tab used: any lane
  // end that names the Device, in its namespace.
  const naming = (inventory: Inventory, name: string) => inventory.physical
    .filter(record => record.kind === 'Cable' && record.metadata.namespace === NS && record.spec.lanes?.some(lane => lane.a.deviceRef?.name === name || lane.b.deviceRef?.name === name))
    .map(record => record.metadata.name).sort();
  const shown = (links: ConnectionLink[]) => [...new Set(links.flatMap(item => item.cable ? [item.cable.name] : []))].sort();
  const omitted = { deviceRef: { name: 'server-01' }, componentID: 'eth0' } as CableEndpoint;
  const records = [
    feed('feed-a', 2),
    cable('pwr-01', 'Power', [['l1', P('feed-a', 'outlet-1'), D('server-01', 'psu-1')]]),
    cable('ghost-01', 'Copper', [['l1', D('server-01', 'ghost'), D('leaf-01', 'swp1')]]),
    cable('high-01', 'Copper', [['l1', D('server-01', 'eth0', 3), D('leaf-01', 'swp2')]]),
    cable('zero-01', 'Copper', [['l1', D('server-01', 'eth0'), D('leaf-01', 'swp49', 1)], ['l2', D('server-01', 'eth0', 0), D('leaf-01', 'swp49', 2)]]),
    cable('omitted-01', 'Power', [['l1', omitted, P('feed-a', 'outlet-2')]]),
    cable('other-01', 'Copper', [['l1', D('leaf-01', 'swp49', 3), D('leaf-01', 'swp49', 4)]]),
  ];

  it('misses lane ends at a position below 1 or with no position, which unmatchedLinks() returns', () => {
    const inventory = inv([server, leaf], records);
    const { links } = deviceConnections(server, inventory);
    // An unknown component and a position above the recorded count are joined as disagreements.
    expect(link(links, 'ghost')[0]).toMatchObject({ state: 'conflict', group: 'unrecorded', cable: { name: 'ghost-01' } });
    expect(link(links, 'eth0', 3)[0]).toMatchObject({ state: 'conflict', cable: { name: 'high-01' } });
    // A recorded component at position 0, or with no position, is not.
    expect(links.some(item => item.cable?.name === 'zero-01' && item.cable.laneID === 'l2')).toBe(false);
    expect(shown(links)).toEqual(naming(inventory, 'server-01').filter(name => name !== 'omitted-01'));

    const extra = unmatchedLinks(server, inventory, links);
    expect(extra.map(item => [item.cable?.name, item.cable?.laneID, item.position, item.state, item.reasons[0]])).toEqual([
      ['zero-01', 'l2', 0, 'conflict', 'The Cable names position 0; this Device records one position for "eth0".'],
      ['omitted-01', 'l1', undefined, 'conflict', 'The Cable names no position; this Device records one position for "eth0".'],
    ]);
    expect(extra[1].peer).toMatchObject({ kind: 'PowerFeed', access: 'readable', name: 'feed-a', componentID: 'outlet-2' });
    expect(shown([...links, ...extra])).toEqual(naming(inventory, 'server-01'));
  });

  it('keeps a denied peer nameless on an unmatched lane end, and returns nothing when Cables are denied', () => {
    const denied = inv([server, leaf], records, { PowerFeed: { status: 403 } });
    const extra = unmatchedLinks(server, denied, deviceConnections(server, denied).links);
    expect(extra.find(item => item.cable?.name === 'omitted-01')?.peer).toEqual({ kind: 'PowerFeed', access: 'denied' });
    const hidden = inv([server, leaf], records, { Cable: { status: 403 } });
    expect(unmatchedLinks(server, hidden, deviceConnections(server, hidden).links)).toEqual([]);
  });
});

describe('interfaceAddresses', () => {
  it('matches interfaces to components by name or id and lists the rest', () => {
    const device = { metadata: { name: 'synthetic-server', namespace: 'default' }, spec: {
      claimRef: { name: 'plan' }, identity: { model: 'Example' },
      components: [{ id: 'nic-0', name: 'eth0', type: 'NetworkPort' }, { id: 'eth1', name: 'Port 2', type: 'NetworkPort' }],
      interfaces: [{ name: 'eth0', macAddress: '00:00:5e:00:53:a0' }, { name: 'eth1', macAddress: '00:00:5e:00:53:a1' }, { name: 'eth9', macAddress: '00:00:5e:00:53:a9' }, { name: 'eth0' }],
    } } as Device;
    const { byComponent, unplaced } = interfaceAddresses(device);
    expect([...byComponent]).toEqual([['nic-0', '00:00:5e:00:53:a0'], ['eth1', '00:00:5e:00:53:a1']]);
    expect(unplaced).toEqual([{ name: 'eth9', macAddress: '00:00:5e:00:53:a9' }]);
  });
});
