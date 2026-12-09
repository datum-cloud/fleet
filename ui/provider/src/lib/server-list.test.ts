import { describe, expect, it } from 'vitest';
import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { modelHasBmcPort, serverRegistrationSteps } from './device-capacity';
import { joinServers } from './server-list';

// Synthetic records only.
const device = (name: string, spec: Partial<Device['spec']> = {}, namespace = 'default'): Device =>
  ({ metadata: { name, namespace, uid: `uid-${name}` }, spec: { claimRef: { name: `${name}-plan` }, identity: { model: 'example-1u' }, ...spec } }) as Device;
const capacity = (name: string, deviceName?: string, namespace = 'default') => ({ name, namespace, device: deviceName });

const withBmc = device('server-a', { bmc: { endpoint: 'https://192.0.2.10' } } as Partial<Device['spec']>);
const unsold = device('server-b', { bmc: { endpoint: 'https://192.0.2.11' } } as Partial<Device['spec']>);
const noBmcSameModel = device('server-c');
const switchDevice = device('switch-a', { identity: { model: 'example-switch' } } as Partial<Device['spec']>);

describe('joinServers', () => {
  it('lists every server once: a Device with its sale record, a Device with none, and a sale record with no Device', () => {
    const sold = capacity('sale-a', 'server-a');
    const orphan = capacity('sale-orphan');
    const rows = joinServers([sold, orphan], [withBmc, unsold, switchDevice]);
    expect(rows).toEqual([{ device: withBmc, capacity: sold }, { device: unsold }, { capacity: orphan }]);
  });

  it('takes a Device a sale record names as a server, with or without a BMC', () => {
    const named = device('server-d', { identity: { model: 'example-other' } } as Partial<Device['spec']>);
    const sale = capacity('sale-d', 'server-d');
    expect(joinServers([sale], [named])).toEqual([{ device: named, capacity: sale }]);
  });

  it('takes a Device of a server model with no BMC recorded as a server, and leaves other Devices out', () => {
    expect(joinServers([], [withBmc, noBmcSameModel, switchDevice]).map((row) => row.device?.metadata.name)).toEqual(['server-a', 'server-c']);
  });

  it('keeps a sale record outside the inventory, or naming a Device that is not listed, as its own row', () => {
    const elsewhere = capacity('sale-elsewhere', 'server-a', 'other');
    const missing = capacity('sale-missing', 'server-gone');
    expect(joinServers([elsewhere, missing], [withBmc])).toEqual([{ device: withBmc }, { capacity: elsewhere }, { capacity: missing }]);
  });

  it('puts a second sale record for one Device on the same row, never a second row', () => {
    const first = capacity('sale-1', 'server-a');
    const second = capacity('sale-2', 'server-a');
    expect(joinServers([first, second], [withBmc])).toEqual([{ device: withBmc, capacity: first, extra: [second] }]);
  });

  it('lists sale records alone while the Devices are unread', () => {
    const sold = capacity('sale-a', 'server-a');
    expect(joinServers([sold], undefined)).toEqual([{ capacity: sold }]);
  });
});

// Imported models (NetBox) record a server's IPMI port long before anyone
// records its BMC address; staging's GPU and CPU servers were missing from
// the Servers list for exactly that reason.
const model = (name: string, spec: Partial<PhysicalRecord['spec']>): PhysicalRecord =>
  ({ kind: 'DeviceType', metadata: { name, namespace: 'default' }, spec: { displayName: name, ...spec } }) as PhysicalRecord;
const gpuModel = model('example-gpu-8u', { componentTemplates: [{ id: 'ipmi', name: 'IPMI1', type: 'NetworkPort', face: 'Rear', layout: { bank: 'ipmi', row: 1, column: 1 } }] } as Partial<PhysicalRecord['spec']>);
const cpuModel = model('example-cpu-1u', { faceplate: { banks: [{ id: 'ipmi', face: 'Rear', rows: 1, columns: 1 }] } });
const routerModel = model('example-router', { componentTemplates: [{ id: 'fxp0', name: 'fxp0', type: 'NetworkPort', face: 'Front', layout: { bank: 'mgmt', row: 1, column: 1 } }] } as Partial<PhysicalRecord['spec']>);
const pduModel = model('example-pdu', {});
const typed = (name: string, type: string) => device(name, { deviceTypeRef: { name: type }, identity: { model: type } } as Partial<Device['spec']>);

describe('a server by its model', () => {
  it('reads an IPMI, BMC, iDRAC or iLO port or bank as a server management controller, and a switch or router mgmt port as not', () => {
    expect(modelHasBmcPort(gpuModel)).toBe(true);
    expect(modelHasBmcPort(cpuModel)).toBe(true);
    expect(modelHasBmcPort(model('example-idrac', { componentTemplates: [{ id: 'm', name: 'iDRAC', type: 'NetworkPort', face: 'Rear' }] } as Partial<PhysicalRecord['spec']>))).toBe(true);
    expect(modelHasBmcPort(routerModel)).toBe(false);
    expect(modelHasBmcPort(pduModel)).toBe(false);
    expect(modelHasBmcPort(undefined)).toBe(false);
  });

  it('lists a Device whose model has a BMC port with no BMC address recorded, and leaves routers and PDUs out', () => {
    const devices = [typed('gpu-a', 'example-gpu-8u'), typed('cpu-a', 'example-cpu-1u'), typed('rtr-a', 'example-router'), typed('pdu-a', 'example-pdu')];
    const types = [gpuModel, cpuModel, routerModel, pduModel];
    expect(joinServers([], devices, types).map((row) => row.device?.metadata.name)).toEqual(['gpu-a', 'cpu-a']);
    // Without the models read, the BMC test alone finds none of them.
    expect(joinServers([], devices)).toEqual([]);
  });

  it('matches the model in the Device namespace only', () => {
    const elsewhere = { ...gpuModel, metadata: { ...gpuModel.metadata, namespace: 'other' } };
    expect(joinServers([], [typed('gpu-a', 'example-gpu-8u')], [elsewhere])).toEqual([]);
  });

  it('asks for the BMC address first when a server has none recorded', () => {
    expect(serverRegistrationSteps(typed('gpu-a', 'example-gpu-8u'))[0].todo).toBe('Record its BMC endpoint');
    expect(serverRegistrationSteps(withBmc).map((step) => step.todo)).not.toContain('Record its BMC endpoint');
  });
});
