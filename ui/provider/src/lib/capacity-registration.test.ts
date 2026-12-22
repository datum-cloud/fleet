import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Device, DeviceClaim, MachineCapacity, PhysicalRecord } from '../../../shared/fleet-api';
import { attachDevice, attachPatch, attachRefusal, capacityNameFor, deviceSite, isRegistered, isServer, offeredServer, plannedCapacityBody, registerCapacity, registerPlannedCapacity, ineligibleReason, REGISTRATION_OPERATION, registrationAction, registrationChoices, registrationPools, REGISTRATION_DEVICE_UID, REGISTRATION_DEVICE_VERSION, RegistrationUnknown, searchChoices } from './capacity-registration';
import { writeFailure } from './failure';
import { InventoryOperationScope } from './inventory-operation';

const device: Device = { metadata: { name: 'chosen-hardware', namespace: 'default', uid: 'device-1', resourceVersion: '7' }, spec: { claimRef: { name: 'installation' }, identity: { model: 'test', serial: 'serial-1', systemUUID: '11111111-1111-1111-1111-111111111111' } } };
const PLACE = { location: 'us-central-1' };
const transport = vi.fn<typeof fetch>();
beforeEach(() => {
  transport.mockReset(); vi.stubGlobal('fetch', transport);
  transport.mockImplementation(async (input, init) => {
    if (String(input).includes('selfsubjectaccessreviews')) return Response.json({ data: { status: { allowed: true } } });
    if (init?.method === 'POST') { const body = JSON.parse(String(init.body)); return Response.json({ data: { ...body, metadata: { ...body.metadata, uid: 'capacity-1' } } }); }
    return Response.json({ data: device });
  });
});

it('uses the exact selected Device, its slot as the name and claim, Disabled/Retain, its Location and no synthetic policy', async () => {
  const result = await registerCapacity(device, 'operation-1', new InventoryOperationScope().begin(), PLACE);
  expect(result.metadata.name).toBe('installation');
  expect(result.spec).toEqual({ deviceClaimRef: { name: 'installation' }, deviceRef: { name: 'chosen-hardware' }, allocationPolicy: 'Disabled', reclaimPolicy: 'Retain', cleaningPolicyRef: { name: '' }, locationRef: { name: 'us-central-1' } });
  expect(result.metadata.annotations).toMatchObject({ [REGISTRATION_DEVICE_UID]: 'device-1', [REGISTRATION_DEVICE_VERSION]: '7' });
  expect(result.status).toBeUndefined();
  const writes = transport.mock.calls.filter(([url, init]) => String(url).includes('machinecapacities?') && init?.method === 'POST');
  expect(writes).toHaveLength(1);
  expect(String(writes[0][0])).toContain('/projects/datum-cloud/control-plane/apis/metal.datumapis.com/v1alpha1/namespaces/default/machinecapacities');
});

it.each(['uid', 'resourceVersion'] as const)('rejects stale selected %s without refreshing or dispatching', async field => {
  transport.mockImplementation(async input => String(input).includes('selfsubjectaccessreviews') ? Response.json({ data: { status: { allowed: true } } }) : Response.json({ data: { ...device, metadata: { ...device.metadata, [field]: 'changed' } } }));
  await expect(registerCapacity(device, 'operation', new InventoryOperationScope().begin(), PLACE)).rejects.toThrow('selected Device changed');
  expect(transport.mock.calls.some(([url]) => String(url).includes('machinecapacities?'))).toBe(false);
});

it('does not dispatch on permission revocation', async () => {
  transport.mockResolvedValue(Response.json({ data: { status: { allowed: false } } }));
  await expect(registerCapacity(device, 'operation', new InventoryOperationScope().begin(), PLACE)).rejects.toThrow('permission is denied');
  expect(transport).toHaveBeenCalledTimes(1);
});

it('fences a session change before dispatch', async () => {
  const scope = new InventoryOperationScope();
  transport.mockImplementation(async () => { scope.invalidate(); return Response.json({ data: { status: { allowed: true } } }); });
  await expect(registerCapacity(device, 'operation', scope.begin(), PLACE)).rejects.toThrow('No write was dispatched');
  expect(transport).toHaveBeenCalledTimes(1);
});

it.each(['network', 'timeout', 'session', 'bad receipt'])('retains an unknown outcome after dispatch: %s', async failure => {
  const scope = new InventoryOperationScope();
  transport.mockImplementation(async (input, init) => {
    if (String(input).includes('selfsubjectaccessreviews')) return Response.json({ data: { status: { allowed: true } } });
    if (init?.method !== 'POST') return Response.json({ data: device });
    if (failure === 'network') throw new Error('network interrupted');
    if (failure === 'timeout') return Response.json({ error: 'timeout' }, { status: 504 });
    if (failure === 'session') scope.invalidate();
    return Response.json({ data: { metadata: {} } });
  });
  await expect(registerCapacity(device, 'operation', scope.begin(), PLACE)).rejects.toBeInstanceOf(RegistrationUnknown);
  expect(transport.mock.calls.some(([, init]) => init?.method === 'DELETE')).toBe(false);
});

it('marks every Device sharing a normalized hardware alias as conflicting', () => {
  const twin: Device = { metadata: { name: 'twin', namespace: 'default', uid: 'device-2', resourceVersion: '1' }, spec: { claimRef: { name: 'installation' }, identity: { model: 'test', serial: ' SERIAL-1 ', systemUUID: '22222222-2222-2222-2222-222222222222' } } };
  const unrelated: Device = { ...twin, metadata: { ...twin.metadata, name: 'unrelated', uid: 'device-3' }, spec: { ...twin.spec, identity: { model: 'test', serial: 'serial-3', systemUUID: '33333333-3333-3333-3333-333333333333' } } };
  expect(ineligibleReason(device, [device, twin, unrelated])).toContain('Conflicting');
  expect(ineligibleReason(twin, [device, twin, unrelated])).toContain('Conflicting');
  expect(ineligibleReason(unrelated, [device, twin, unrelated])).toBeUndefined();
  const hosted = (uid: string, id: string): Device => ({ ...unrelated, metadata: { ...unrelated.metadata, uid }, spec: { ...unrelated.spec, identity: { model: 'test', serial: `serial-${uid}`, systemUUID: uid === 'a' ? '44444444-4444-4444-4444-444444444444' : '55555555-5555-5555-5555-555555555555' }, providerHostRef: { system: 'Provider', type: 'server', id } } });
  expect(ineligibleReason(hosted('a', 'host-1'), [hosted('a', 'host-1'), hosted('b', ' HOST-1')])).toContain('Conflicting');
  expect(capacityNameFor(device)).toBe('installation');
});

it('rejects partial and unidentified identity and non-default inventory', () => {
  expect(ineligibleReason({ ...device, spec: { ...device.spec, identity: { model: 'test', serial: 'only-serial' } } })).toContain('ambiguous');
  expect(ineligibleReason({ ...device, metadata: { ...device.metadata, namespace: 'other' } })).toContain('unavailable');
});

it('registers only Active Devices and still counts Retired ones as conflicts', async () => {
  expect(ineligibleReason({ ...device, spec: { ...device.spec, lifecycle: 'Active' } })).toBeUndefined();
  expect(ineligibleReason({ ...device, spec: { ...device.spec, lifecycle: 'Decommissioning' } })).toBe('Device is Decommissioning; only an Active Device can be registered');
  expect(ineligibleReason({ ...device, spec: { ...device.spec, lifecycle: 'Retired' } })).toBe('Device is Retired; only an Active Device can be registered');
  const retiredTwin: Device = { metadata: { name: 'retired-twin', namespace: 'default', uid: 'device-9', resourceVersion: '1' }, spec: { claimRef: { name: 'installation' }, lifecycle: 'Retired', identity: { model: 'test', serial: 'SERIAL-1', systemUUID: '99999999-9999-9999-9999-999999999999' } } };
  expect(ineligibleReason(device, [device, retiredTwin])).toContain('Conflicting');
  await expect(registerCapacity({ ...device, spec: { ...device.spec, lifecycle: 'Decommissioning' } }, 'operation', new InventoryOperationScope().begin(), PLACE)).rejects.toThrow('only an Active Device');
  expect(transport).not.toHaveBeenCalled();
});

it('reads an admission refusal as final, with its reason', async () => {
  transport.mockImplementation(async (input, init) => {
    if (String(input).includes('selfsubjectaccessreviews')) return Response.json({ data: { status: { allowed: true } } });
    if (init?.method !== 'POST') return Response.json({ data: device });
    return Response.json({ error: 'admission webhook "registration.example.test" denied the request: the Device is not Active' }, { status: 403 });
  });
  const error = await registerCapacity(device, 'operation', new InventoryOperationScope().begin(), PLACE).catch((caught) => caught);
  expect(error).not.toBeInstanceOf(RegistrationUnknown);
  expect(writeFailure(error).reason).toBe('Fleet refused it: the Device is not Active');
});

it('labels the capacity with the chosen pool, checks the receipt carries it, and refuses an invalid pool', async () => {
  const result = await registerCapacity(device, 'operation-1', new InventoryOperationScope().begin(), { ...PLACE, pool: 'general-metal' });
  expect(result.metadata.labels).toEqual({ 'fleet.datumapis.com/capacity-pool': 'general-metal' });
  await expect(registerCapacity(device, 'operation-2', new InventoryOperationScope().begin(), { ...PLACE, pool: 'bad pool' })).rejects.toThrow('Pool name');
  // A Location is required; nothing is dispatched without one.
  await expect(registerCapacity(device, 'operation-4', new InventoryOperationScope().begin(), { location: '' })).rejects.toThrow('Choose a Location.');
  // A receipt without the label is not the requested binding.
  transport.mockImplementation(async (input, init) => {
    if (String(input).includes('selfsubjectaccessreviews')) return Response.json({ data: { status: { allowed: true } } });
    if (init?.method === 'POST') { const body = JSON.parse(String(init.body)); return Response.json({ data: { ...body, metadata: { ...body.metadata, labels: {}, uid: 'capacity-1' } } }); }
    return Response.json({ data: device });
  });
  await expect(registerCapacity(device, 'operation-3', new InventoryOperationScope().begin(), { ...PLACE, pool: 'general-metal' })).rejects.toBeInstanceOf(RegistrationUnknown);
});

describe('the register picker', () => {
  const server = (name: string, uid: string, extra: Partial<Device['spec']> = {}): Device => ({ metadata: { name, namespace: 'default', uid, resourceVersion: '1' }, spec: { claimRef: { name: `plan-${name}` }, bmc: { endpoint: 'https://192.0.2.1:443' }, identity: { model: 'Example 1U', serial: `serial-${uid}`, systemUUID: `${uid.padStart(8, '0').slice(-8)}-1111-1111-1111-111111111111` }, ...extra } });
  const capacityFor = (name?: string, slot = `plan-${name}`): MachineCapacity => ({ metadata: { name: slot, namespace: 'default', labels: { 'fleet.datumapis.com/capacity-pool': 'general-metal' } }, spec: { deviceClaimRef: { name: slot }, ...(name && { deviceRef: { name } }), allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain' } });

  it('treats a Device with a management controller endpoint as a server', () => {
    expect(isServer(server('srv', '1'))).toBe(true);
    expect(isServer({ ...server('pdu', '2'), spec: { ...server('pdu', '2').spec, bmc: undefined } })).toBe(false);
    expect(isServer({ ...server('panel', '3'), spec: { ...server('panel', '3').spec, bmc: { endpoint: ' ' } } })).toBe(false);
  });

  it('knows a Device is registered by the capacity that names it, or taken by the capacity of its slot', () => {
    expect(isRegistered(server('srv', '1'), [capacityFor('srv', 'elsewhere')])).toBe(true);
    // A planned capacity at its slot: the server is attached to it, never registered beside it.
    expect(isRegistered(server('srv', '1'), [capacityFor(undefined, 'plan-srv')])).toBe(true);
    expect(isRegistered(server('srv', '1'), [capacityFor('other')])).toBe(false);
  });

  it('phrases what is missing as the action that fixes it', () => {
    const base = server('srv', '11111111');
    expect(registrationAction(base)).toBeUndefined();
    expect(registrationAction({ ...base, spec: { ...base.spec, identity: { model: 'x', unidentified: true } } })).toBe('Record its serial number and system UUID');
    expect(registrationAction({ ...base, spec: { ...base.spec, identity: { model: 'x', serial: 'to be filled by o.e.m.', systemUUID: '11111111-1111-1111-1111-111111111111' } } })).toBe('Replace the placeholder serial number or system UUID');
    const twin = { ...base, metadata: { ...base.metadata, name: 'twin', uid: 'other' } };
    expect(registrationAction(base, [base, twin])).toBe('Resolve the duplicate Device that shares its identity');
    expect(registrationAction({ ...base, metadata: { ...base.metadata, deletionTimestamp: '2026-01-01T00:00:00Z' } })).toBe('Wait: the Device is being deleted');
  });

  it('offers unregistered servers only, registrable ones first, each group by name in natural order', () => {
    const devices = [server('srv-10', '10'), server('srv-9', '9'), server('srv-2', '2', { lifecycle: 'Retired' }), server('srv-1', '1'), { ...server('pdu-1', '5'), spec: { ...server('pdu-1', '5').spec, bmc: undefined } }];
    const choices = registrationChoices(devices, [capacityFor('srv-1')]);
    expect(choices.map(choice => [choice.label, choice.action])).toEqual([
      ['srv-9', undefined],
      ['srv-10', undefined],
      ['srv-2', 'Set the Device Active (it is Retired)'],
    ]);
    expect(searchChoices(choices, 'SRV-1').map(choice => choice.label)).toEqual(['srv-10']);
    expect(searchChoices(choices, 'example 1u')).toHaveLength(3);
  });

  it('offers a BMC Device unless its effective function is something other than server', () => {
    const model = (name: string, kind: 'server' | 'passive'): PhysicalRecord => ({ kind: 'DeviceType', metadata: { name, namespace: 'default' }, spec: { displayName: name, manufacturerRef: { name: 'example-vendor' }, model: name, class: kind } });
    const types = [model('example-1u', 'server'), model('example-blank', 'passive')];
    const devices = [
      server('own-network', '1', { function: 'network' }),
      server('passive-model', '2', { deviceTypeRef: { name: 'example-blank' } }),
      server('unset', '3'),
      server('own-server', '4', { function: 'server', deviceTypeRef: { name: 'example-blank' } }),
    ];
    expect(offeredServer(devices[0], types)).toBe(false);
    expect(offeredServer(devices[1], types)).toBe(false);
    expect(offeredServer(devices[2], types)).toBe(true);
    expect(offeredServer(devices[3], types)).toBe(true);
    expect(registrationChoices(devices, [], undefined, types).map(choice => choice.label)).toEqual(['own-server', 'unset']);
    // Models unread: nothing is excluded on class, an own function still is.
    expect(registrationChoices(devices, [], undefined, undefined).map(choice => choice.label)).toEqual(['own-server', 'passive-model', 'unset']);
  });

  it('finds a server’s site through its placement, its installation plan, or a rack', () => {
    const site: PhysicalRecord = { kind: 'Site', metadata: { name: 'site-a', namespace: 'default' }, spec: { displayName: 'Example site', code: 'EX1', facilityRefs: [{ name: 'facility-a' }] } };
    const rack: PhysicalRecord = { kind: 'Rack', metadata: { name: 'rack-a', namespace: 'default' }, spec: { displayName: 'Rack A', facilityRef: { name: 'facility-a' } } };
    const claim = (name: string, placement: DeviceClaim['spec']['placement']): DeviceClaim => ({ metadata: { name, namespace: 'default' }, spec: { deviceTypeRef: { name: 'x' }, lifecycle: 'Installation', placement } });
    const records = { sites: [site], racks: [rack], claims: [claim('plan-by-rack', { scope: 'RackUnits', rackRef: { name: 'rack-a' } }), claim('plan-elsewhere', { scope: 'Facility', facilityRef: { name: 'facility-b' } })] };
    expect(deviceSite(server('by-rack', '1'), records)?.spec.code).toBe('EX1');
    expect(deviceSite(server('elsewhere', '2'), records)).toBeUndefined();
    const reported = server('reported', '3', { reportedPlacement: { revision: 1, observedAt: '2026-01-01T00:00:00Z', reason: 'x', reference: 'x', facilityRef: { name: 'facility-a' } } });
    expect(deviceSite(reported, records)?.metadata.name).toBe('site-a');
    expect(registrationChoices([reported], [], records)[0]).toMatchObject({ site: 'EX1', model: 'Example 1U' });
    expect(deviceSite(reported, undefined)).toBeUndefined();
  });

  it('lists the pools registered capacity carries', () => {
    expect(registrationPools([capacityFor('a'), { ...capacityFor('b'), metadata: { name: 'b', labels: { 'fleet.datumapis.com/capacity-pool': 'edge' } } }, { ...capacityFor('c'), metadata: { name: 'c' } }])).toEqual(['edge', 'general-metal']);
  });
});

describe('a planned slot', () => {
  const claim: DeviceClaim = { metadata: { name: 'example-plan-u20', namespace: 'default' }, spec: { lifecycle: 'Installation', deviceTypeRef: { name: 'example-ex-g1' }, placement: { scope: 'RackUnits', rackRef: { name: 'rack-a' }, position: 20, height: 1, face: 'front' } } };
  const PLANNED = { pool: 'gpu-metal', location: 'example-location', profile: 'gpu-8x', expectedDelivery: '2027-03-01' };

  it('is marked as Disabled capacity named after its claim, with the expected profile and no Device', async () => {
    expect(plannedCapacityBody(claim, 'operation-p', PLANNED)).toEqual({
      apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'MachineCapacity',
      metadata: { name: 'example-plan-u20', namespace: 'default', labels: { 'fleet.datumapis.com/capacity-pool': 'gpu-metal' }, annotations: { [REGISTRATION_OPERATION]: 'operation-p' } },
      spec: { deviceClaimRef: { name: 'example-plan-u20' }, expectedMachineProfileRef: { name: 'gpu-8x' }, expectedDelivery: '2027-03-01', allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain', locationRef: { name: 'example-location' } },
    });
    await registerPlannedCapacity(claim, 'operation-p', { ...PLANNED, expectedDelivery: undefined });
    const writes = transport.mock.calls.filter(([, init]) => init?.method === 'POST');
    expect(writes).toHaveLength(1);
    const body = JSON.parse(String(writes[0][1]!.body));
    expect(body.spec.deviceRef).toBeUndefined();
    expect(body.spec.expectedDelivery).toBeUndefined();
    expect(body.spec.allocationPolicy).toBe('Disabled');
  });

  it('refuses a missing machine type, Location or malformed date without dispatching', async () => {
    await expect(registerPlannedCapacity(claim, 'op', { ...PLANNED, profile: '' })).rejects.toThrow('expected machine type');
    await expect(registerPlannedCapacity(claim, 'op', { ...PLANNED, location: '' })).rejects.toThrow('Choose a Location.');
    await expect(registerPlannedCapacity(claim, 'op', { ...PLANNED, expectedDelivery: 'March' })).rejects.toThrow('YYYY-MM-DD');
    expect(transport).not.toHaveBeenCalled();
  });
});

describe('attaching an arrived server', () => {
  const arrived: Device = { ...device, spec: { ...device.spec, claimRef: { name: 'example-plan-u20' } } };
  const planned = { name: 'example-plan-u20', namespace: 'default', deviceClaim: 'example-plan-u20', planned: true, resourceVersion: '41' };

  it('sets the Device and pins its incarnation and version, guarded by the capacity version, and nothing else', async () => {
    expect(attachPatch(planned, arrived)).toEqual({
      metadata: { resourceVersion: '41', annotations: { [REGISTRATION_DEVICE_UID]: 'device-1', [REGISTRATION_DEVICE_VERSION]: '7' } },
      spec: { deviceRef: { name: 'chosen-hardware' } },
    });
    transport.mockImplementation(async () => Response.json({ data: arrived }));
    await attachDevice(planned, arrived);
    const patches = transport.mock.calls.filter(([, init]) => init?.method === 'PATCH');
    expect(patches).toHaveLength(1);
    expect(String(patches[0][0])).toContain('/namespaces/default/machinecapacities/example-plan-u20');
    expect((patches[0][1]!.headers as Record<string, string>)['Content-Type']).toBe('application/merge-patch+json');
    expect(JSON.parse(String(patches[0][1]!.body))).toEqual(attachPatch(planned, arrived));
  });

  it('refuses a Device of another slot, an attached capacity, or a changed Device', async () => {
    expect(attachRefusal(planned, device)).toBe('The server is not recorded at this slot.');
    expect(attachRefusal({ ...planned, planned: false }, arrived)).toBe('A server is already attached.');
    transport.mockImplementation(async () => Response.json({ data: { ...arrived, metadata: { ...arrived.metadata, resourceVersion: '8' } } }));
    await expect(attachDevice(planned, arrived)).rejects.toThrow('The server changed');
    expect(transport.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(false);
  });
});
