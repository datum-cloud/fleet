import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { INSTALL_SETTINGS_WORDS as I } from '../../../shared/wording';
import { InventoryOperationScope } from './inventory-operation';
import { DISCOVERY_MAX_AGE_MS } from './device-discovery';
import { devicesWithMac, portPatch, recordPort, unrecordedPorts } from './record-port';

const A = I.addPort;
const UUID = '00000000-0000-4000-8000-0000000000aa';
const ENDPOINT = 'https://192.0.2.30:443';
const NIC1 = { id: 'NIC.1', macAddress: '00:00:5E:00:53:01' };
const NIC2 = { id: 'NIC.2', macAddress: '00:00:5e:00:53:02' };
const PORT = { name: 'NIC.1', mac: '00:00:5e:00:53:01' };
function device({ spec = {}, metadata = {}, nics = [NIC1, NIC2], matched = 'True', endpoint = ENDPOINT, observedAt = new Date().toISOString() }: { spec?: object; metadata?: object; nics?: object[]; matched?: string; endpoint?: string; observedAt?: string } = {}): Device {
  return {
    metadata: { name: 'srv-1', namespace: 'default', uid: 'uid-1', resourceVersion: '7', generation: 2, ...metadata },
    spec: { claimRef: { name: 'c' }, identity: { model: 'm', systemUUID: UUID }, bmc: { endpoint: ENDPOINT }, ...spec },
    status: {
      conditions: [{ type: 'IdentityMatched', status: matched, observedGeneration: 1 }],
      discovery: { inventory: { endpoint, observedAt, systems: [{ id: 's', uuid: UUID, networkInterfaces: nics }] } },
    },
  } as unknown as Device;
}
const other = (over: object) => ({ metadata: { name: 'srv-2', namespace: 'default', uid: 'uid-2' }, spec: {}, ...over }) as unknown as Device;
const problems = (value: Device) => unrecordedPorts(value).map((port) => port.problem);

afterEach(() => vi.unstubAllGlobals());

describe('ports only the BMC reports', () => {
  it('keep the BMC’s name, with the MAC address in the record’s form', () => {
    expect(unrecordedPorts(device())).toEqual([PORT, { name: 'NIC.2', mac: NIC2.macAddress }]);
    // Matching is by MAC address: a port recorded under another name is on the record.
    expect(unrecordedPorts(device({ spec: { interfaces: [{ name: 'primary', macAddress: '00:00:5e:00:53:01' }] } })).map((port) => port.name)).toEqual(['NIC.2']);
  });

  it('cannot be added one by one for a reason of their own', () => {
    expect(problems(device({ nics: [{ id: 'a', macAddress: '01:00:5e:00:53:01' }, { id: 'b', macAddress: '00:00:00:00:00:00' }, { id: 'c', macAddress: '00:00:5e:00:53:03' }, { id: 'd', macAddress: '00:00:5e:00:53:03' }, { id: 'e' }] })))
      .toEqual([A.badMac, A.badMac, A.sharedMac, A.sharedMac]);
    expect(problems(device({ spec: { interfaces: [{ name: 'NIC.1' }], unmappedMACAddresses: [NIC2.macAddress] } }))).toEqual([A.nameTaken, A.unmapped]);
    expect(problems(device({ nics: [{ id: 'n'.repeat(64), macAddress: NIC1.macAddress }] }))).toEqual([I.portIssue.longName]);
  });

  it('cannot be added while the BMC may be another server’s, or the record cannot change', () => {
    expect(problems(device({ matched: 'False' }))).toEqual([A.identity, A.identity]);
    expect(problems(device({ matched: 'Unknown' }))).toEqual([A.identity, A.identity]);
    expect(problems(device({ endpoint: 'https://192.0.2.31:443' }))).toEqual([A.identity, A.identity]);
    expect(problems(device({ observedAt: new Date(Date.now() - DISCOVERY_MAX_AGE_MS - 1000).toISOString() }))).toEqual([A.old, A.old]);
    expect(problems(device({ metadata: { managedFields: [{ manager: 'kustomize-controller' }] } }))).toEqual([A.notEditable, A.notEditable]);
    expect(problems(device({ spec: { interfaces: Array.from({ length: 32 }, (_, n) => ({ name: `p${n}` })) } }))).toEqual([A.full, A.full]);
  });
});

describe('another Device with the MAC address', () => {
  it('is found on its record, in either form, and by its BMC, also when it is retired', () => {
    const recorded = other({ spec: { interfaces: [{ name: 'x', macAddress: PORT.mac }] } });
    const unmapped = other({ spec: { unmappedMACAddresses: [PORT.mac] } });
    const observed = other({ status: { discovery: { inventory: { systems: [{ id: 's', networkInterfaces: [NIC1] }] } } } });
    const manager = other({ status: { discovery: { inventory: { managers: [{ id: 'm', networkInterfaces: [NIC1] }] } } } });
    const retired = other({ spec: { lifecycle: 'Retired', interfaces: [{ name: 'x', macAddress: PORT.mac }] } });
    for (const found of [recorded, unmapped, observed, manager, retired]) expect(devicesWithMac([device(), found], device(), PORT.mac)).toEqual([found]);
    expect(devicesWithMac([device(), other({})], device(), PORT.mac)).toEqual([]);
  });
});

describe('the write', () => {
  const answer = (data: unknown, status = 200) => Response.json(status < 400 ? { data } : { error: 'Failed' }, { status });
  function stub({ current = device(), devices = [device()], allowed = true, patch }: { current?: Device; devices?: Device[] | number; allowed?: boolean; patch?: () => Response } = {}) {
    const fetch = vi.fn(async (url: string, init: RequestInit = {}) => {
      if (url.includes('selfsubjectaccessreviews')) return answer({ status: { allowed } });
      if (init.method === 'PATCH') return patch ? patch() : answer({ ...current, metadata: { ...current.metadata, resourceVersion: '8' }, spec: { ...current.spec, interfaces: [{ name: PORT.name, macAddress: PORT.mac }] } });
      if (url.includes('/devices/')) return answer(current);
      return typeof devices === 'number' ? answer({}, devices) : answer({ items: devices });
    });
    vi.stubGlobal('fetch', fetch);
    return () => fetch.mock.calls.filter(([, init]) => init?.method === 'PATCH');
  }
  const run = () => recordPort(device(), PORT, new InventoryOperationScope().begin());

  it('adds one entry against the exact record read', async () => {
    const patches = stub();
    expect((await run()).metadata.resourceVersion).toBe('8');
    expect(patches()).toHaveLength(1);
    const [url, init] = patches()[0];
    expect(url).toContain('/namespaces/default/devices/srv-1?fieldManager=fleet-staff-inventory-ui');
    expect(new Headers(init!.headers).get('content-type')).toBe('application/json-patch+json');
    expect(JSON.parse(String(init!.body))).toEqual([
      { op: 'test', path: '/metadata/uid', value: 'uid-1' },
      { op: 'test', path: '/metadata/resourceVersion', value: '7' },
      { op: 'add', path: '/spec/interfaces', value: [{ name: 'NIC.1', macAddress: '00:00:5e:00:53:01' }] },
    ]);
  });

  it('names a retired Device that has the MAC address as the record to delete', async () => {
    const holder = (name: string, lifecycle?: string) => ({ ...other({ spec: { lifecycle, interfaces: [{ name: 'x', macAddress: PORT.mac }] } }), metadata: { name, namespace: 'default', uid: `uid-${name}` } }) as Device;
    stub({ devices: [device(), holder('srv-old', 'Retired')] });
    await expect(run()).rejects.toThrow(A.takenRetired('srv-old'));
    stub({ devices: [device(), holder('srv-old', 'Retired'), holder('srv-2')] });
    await expect(run()).rejects.toThrow(A.taken('srv-2'));
  });

  it('appends to the ports already there', () => {
    expect(portPatch(device({ spec: { interfaces: [{ name: 'a' }] } }), PORT)[2]).toEqual({ op: 'add', path: '/spec/interfaces/-', value: { name: 'NIC.1', macAddress: PORT.mac } });
  });

  it.each([
    ['the record changed', { current: device({ metadata: { resourceVersion: '9' } }) }],
    ['the record was replaced', { current: device({ metadata: { uid: 'uid-9' } }) }],
    ['the user may not', { allowed: false }],
    ['another Device has the MAC address', { devices: [device(), other({ spec: { interfaces: [{ name: 'x', macAddress: PORT.mac }] } })] }],
    ['the other Devices cannot be read', { devices: 503 }],
  ])('sends nothing when %s', async (_why, api) => {
    const patches = stub(api);
    await expect(run()).rejects.toThrow();
    expect(patches()).toHaveLength(0);
  });

  it('reads a failed precondition as a change, and an unconfirmed answer as unknown', async () => {
    stub({ patch: () => answer({}, 422) });
    await expect(run()).rejects.toMatchObject({ status: 409 });
    stub({ patch: () => answer(device()) });
    await expect(run()).rejects.toThrow('could not be confirmed');
  });
});
