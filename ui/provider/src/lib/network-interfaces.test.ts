import { describe, expect, it } from 'vitest';
import { interfaceGroups, interfacePlace, physicalPorts } from './network-interfaces';

// The interface table a 32-cage switch reports with cages 1 and 2 broken out
// four ways: the names are the vendor's own, the ids are synthetic.
const REPORTED = [
  ...[1, 2].flatMap(port => [1, 2, 3, 4].map(lane => `Ethernet${port}/${lane}`)),
  ...Array.from({ length: 30 }, (_, index) => `Ethernet${index + 3}/1`),
  'Ethernet33', 'Ethernet34', 'Management1',
  'Port-Channel1', 'Port-Channel2', 'Port-Channel11', 'Port-Channel101', 'Port-Channel102', 'Port-Channel103', 'Port-Channel2000', 'Vlan4094',
];
// The device type's ports: one per cage, plus two fixed ports and management.
const TEMPLATES = [...Array.from({ length: 32 }, (_, index) => `Ethernet${index + 1}/1`), 'Ethernet33', 'Ethernet34', 'Management1'];
const port = (name: string, index: number) => ({ id: `port-${index}`, name });
const PORTS = TEMPLATES.map(port);

describe('the interface name rule', () => {
  it('reads the names a switch reports', () => {
    expect(REPORTED).toHaveLength(49);
    expect(interfacePlace('Ethernet1/1')).toEqual({ port: 'Ethernet1/1', lane: 1 });
    expect(interfacePlace('Ethernet1/4')).toEqual({ port: 'Ethernet1/1', lane: 4 });
    expect(interfacePlace('Ethernet2/3')).toEqual({ port: 'Ethernet2/1', lane: 3 });
    expect(interfacePlace('Ethernet32/1')).toEqual({ port: 'Ethernet32/1', lane: 1 });
    expect(interfacePlace('Ethernet33')).toEqual({ port: 'Ethernet33' });
    expect(interfacePlace('Management1')).toEqual({ port: 'Management1' });
    for (const name of ['Port-Channel1', 'Port-Channel2000', 'Vlan4094', 'Loopback0']) expect(interfacePlace(name)).toBeNull();
  });
  it('recognises nothing else', () => {
    for (const name of ['ethernet1/1', 'Ethernet0/1', 'Ethernet1/0', 'Ethernet1/1/1', 'Ethernet', 'Ethernet1/', 'Et1/1', 'swp1', 'eth0', ' Ethernet1/1']) expect(interfacePlace(name)).toBeUndefined();
  });
});

describe('physical ports and recorded lanes', () => {
  it('folds a recorded lane into the port that carries it', () => {
    const recorded = [...PORTS, port('Ethernet1/2', 100), port('Ethernet1/3', 101), port('Ethernet21/2', 102)];
    const { physical, lanes } = physicalPorts(recorded);
    expect(physical).toEqual(PORTS);
    expect([...lanes].map(([id, lane]) => [id, lane.port.name, lane.lane])).toEqual([['port-100', 'Ethernet1/1', 2], ['port-101', 'Ethernet1/1', 3], ['port-102', 'Ethernet21/1', 2]]);
  });
  it('keeps a lane as a port when its port is not recorded, or two ports share its name', () => {
    const recorded = [port('Ethernet5/2', 0), port('Ethernet6/1', 1), port('Ethernet6/1', 2), port('Ethernet6/2', 3), port('eth0', 4)];
    expect(physicalPorts(recorded)).toEqual({ physical: recorded, lanes: new Map() });
  });
});

describe('grouping reported interfaces', () => {
  it('puts each interface under its physical port in lane order and lists the rest', () => {
    const { byPort, other } = interfaceGroups(PORTS, [...REPORTED].reverse());
    expect(byPort.get('port-0')).toEqual([1, 2, 3, 4].map(lane => ({ name: `Ethernet1/${lane}`, lane })));
    expect(byPort.get('port-1')?.map(iface => iface.name)).toEqual(['Ethernet2/1', 'Ethernet2/2', 'Ethernet2/3', 'Ethernet2/4']);
    expect(byPort.get('port-20')).toEqual([{ name: 'Ethernet21/1', lane: 1 }]);
    expect(byPort.get('port-32')).toEqual([{ name: 'Ethernet33', lane: undefined }]);
    expect(byPort.get('port-34')).toEqual([{ name: 'Management1', lane: undefined }]);
    expect(byPort.size).toBe(35);
    expect([...byPort.values()].flat()).toHaveLength(41);
    expect(other).toEqual(['Port-Channel1', 'Port-Channel2', 'Port-Channel11', 'Port-Channel101', 'Port-Channel102', 'Port-Channel103', 'Port-Channel2000', 'Vlan4094']);
  });
  it('matches a name no rule knows to the port of the same name', () => {
    const { byPort, other } = interfaceGroups([port('eth0', 0), port('Ethernet7/2', 1)], ['eth0', 'eth1', 'Ethernet7/2']);
    expect([...byPort]).toEqual([['port-0', [{ name: 'eth0', lane: undefined }]], ['port-1', [{ name: 'Ethernet7/2', lane: undefined }]]]);
    expect(other).toEqual(['eth1']);
  });
  it('never puts a port channel or VLAN interface on a port, even one recorded under that name', () => {
    const { byPort, other } = interfaceGroups([port('Ethernet1/1', 0), port('Port-Channel1', 1), port('Vlan10', 2)], ['Ethernet1/1', 'Port-Channel1', 'Vlan10']);
    expect([...byPort.keys()]).toEqual(['port-0']);
    expect(other).toEqual(['Port-Channel1', 'Vlan10']);
  });
  it('shows an interface whose port is missing or shared with the Device, never dropping it', () => {
    const { byPort, other } = interfaceGroups([port('Ethernet1/1', 0), port('Ethernet1/1', 1)], ['Ethernet1/1', 'Ethernet1/2', 'Ethernet9/1', 'Ethernet9/1']);
    expect(byPort.size).toBe(0);
    expect(other).toEqual(['Ethernet1/1', 'Ethernet1/2', 'Ethernet9/1']);
  });
});
