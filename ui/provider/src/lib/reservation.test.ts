import { afterEach, describe, expect, it, vi } from 'vitest';
import { activeCustomers, bindingPhase, capacityActions, projectLabel, ReservationError, reserveCapacity, reserveWithOffering, withBinding } from './reservation';
import { fixtureCapacities } from './fixtures';
import { ApiError } from './api';
import { capacityState } from './capacity-state';
import { PROVIDER_PROJECT } from './api';
import { FIXTURE_CAPACITIES } from './fixtures';
import { toMachineCapacity } from '../types';

describe('capacity reservation view', () => {
  const consumer = {
    metadata: { name: 'consumer', generation: 2 },
    spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: 'customer' } },
    status: { phase: 'Active', observedGeneration: 2, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 2 }, { type: 'Suspended', status: 'False', observedGeneration: 2 }] },
  };

  it('offers only unique, approved, unsuspended customers of Metal', () => {
    expect(
      activeCustomers([
        consumer,
        consumer,
        { ...consumer, spec: { ...consumer.spec, serviceRef: { name: 'another' } } },
        { ...consumer, status: { ...consumer.status, phase: 'PendingApproval' } },
        { ...consumer, status: { ...consumer.status, conditions: [] } },
        { ...consumer, metadata: { ...consumer.metadata, generation: 3 } },
        { ...consumer, spec: { ...consumer.spec, consumerProjectRef: { name: PROVIDER_PROJECT } } },
      ])
    ).toEqual(['customer']);
  });

  it('labels a project by its organization and its display name, then description, then name', () => {
    const project = (annotations?: Record<string, string>, owner?: string) => ({ metadata: { name: 'project-abc12', annotations }, spec: owner ? { ownerRef: { kind: 'Organization', name: owner } } : undefined });
    const organization = { metadata: { name: 'org-1', annotations: { 'kubernetes.io/display-name': 'Acme Inc' } } };
    expect(projectLabel(project({ 'kubernetes.io/display-name': 'Edge', 'kubernetes.io/description': 'Older' }, 'org-1'), organization)).toBe('Acme Inc / Edge');
    expect(projectLabel(project({ 'kubernetes.io/display-name': ' ', 'kubernetes.io/description': 'Older' }, 'org-1'))).toBe('org-1 / Older');
    expect(projectLabel(project())).toBe('project-abc12');
    expect(projectLabel({ metadata: { name: 'project-abc12' }, spec: { ownerRef: { kind: 'User', name: 'someone' } } })).toBe('project-abc12');
  });

  it('reads the reservation from the capacity', () => {
    const raw = FIXTURE_CAPACITIES[0];
    const reserved = { ...raw, spec: { ...raw.spec, reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'customer' } } };
    expect(toMachineCapacity(reserved).reservedFor).toBe('customer');
    expect(toMachineCapacity(raw).reservedFor).toBeUndefined();
  });

  const capacity = { ...toMachineCapacity(FIXTURE_CAPACITIES[0]), deviceUID: 'asset' };
  const allocation = {
    metadata: { name: 'alloc', labels: { 'fleet.datumapis.com/device-uid': 'asset' } },
    spec: {
      consumerRef: { kind: 'Project', apiGroup: 'resourcemanager.miloapis.com', name: 'customer' },
      deviceRef: { name: capacity.device! },
      machineRef: { namespace: 'work', name: 'database' },
      machineCapacityRef: { name: capacity.name, namespace: capacity.namespace! },
    },
    status: { phase: 'Active' },
  };

  it('joins the bound Machine only to its own server and ignores released history', () => {
    expect(withBinding(capacity, [allocation, { ...allocation, status: { phase: 'Released' } }])).toMatchObject({ machine: 'database', machineNamespace: 'work', machineProject: 'customer' });
    expect(withBinding({ ...capacity, deviceUID: 'replacement' }, [allocation]).machine).toBeUndefined();
    expect(withBinding(capacity, [{ ...allocation, spec: { ...allocation.spec, machineCapacityRef: { name: capacity.name, namespace: 'other' } } }]).machine).toBeUndefined();
  });

  it('never shows unread or conflicting allocations as an idle server', () => {
    expect(withBinding(capacity).bindingUnknown).toBe(true);
    expect(withBinding(capacity, [allocation, allocation]).bindingUnknown).toBe(true);
    expect(withBinding(capacity, []).bindingUnknown).toBeUndefined();
  });

  afterEach(() => vi.unstubAllGlobals());

  it('reserves with a typed project reference and the version read, and clears with null', async () => {
    const fetch = vi.fn(async () => new Response(JSON.stringify({ data: {} }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    await reserveCapacity({ capacity: { name: 'capacity-a', namespace: 'default', resourceVersion: '41' }, project: 'customer' });
    await reserveCapacity({ capacity: { name: 'capacity-a', namespace: 'default', resourceVersion: '42' } });
    const [[url, reserve], [, clear]] = fetch.mock.calls as unknown as [string, RequestInit][];
    expect(url).toMatch(/\/namespaces\/default\/machinecapacities\/capacity-a$/);
    expect(reserve).toMatchObject({ method: 'PATCH', headers: { 'Content-Type': 'application/merge-patch+json' } });
    expect(JSON.parse(reserve.body as string)).toEqual({ metadata: { resourceVersion: '41' }, spec: { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'customer' } } });
    expect(JSON.parse(clear.body as string)).toEqual({ metadata: { resourceVersion: '42' }, spec: { reservedFor: null } });
  });

  it('refuses a fixture write made against an older version with 409', () => {
    const [raw] = FIXTURE_CAPACITIES;
    const current = fixtureCapacities.get(raw.metadata.namespace!, raw.metadata.name);
    expect(() => fixtureCapacities.patch(raw.metadata.namespace!, raw.metadata.name, { metadata: { resourceVersion: 'stale' }, spec: { reservedFor: null } }))
      .toThrow(expect.objectContaining({ status: 409 }) as unknown as ApiError);
    expect(fixtureCapacities.get(raw.metadata.namespace!, raw.metadata.name).metadata.resourceVersion).toBe(current.metadata.resourceVersion);
  });

  it('reads the allocation phase: empty is Pending, Released is history, an unknown phase is unknown', () => {
    const phased = (phase?: string) => ({ ...allocation, status: phase === undefined ? undefined : { phase } });
    expect(bindingPhase(phased(undefined))).toBe('Pending');
    expect(bindingPhase(phased(''))).toBe('Pending');
    expect(bindingPhase(phased('Releasing'))).toBe('Releasing');
    expect(bindingPhase(phased('Bound'))).toBeUndefined();
    expect(withBinding(capacity, [phased('Releasing')])).toMatchObject({ machine: 'database', machinePhase: 'Releasing' });
    expect(withBinding(capacity, [phased(undefined)])).toMatchObject({ machinePhase: 'Pending' });
  });

  it('names the consumer by kind and group, not by name alone', () => {
    const namespaceConsumer = { ...allocation, spec: { ...allocation.spec, consumerRef: { kind: 'Namespace', name: 'customer' } } };
    expect(withBinding(capacity, [namespaceConsumer])).toMatchObject({ machine: 'database', machineProject: undefined, machineConsumer: { kind: 'Namespace', name: 'customer' } });
  });
});

describe('capacityActions', () => {
  const T = (reason: string) => ({ state: 'True' as const, reason });
  const F = (reason: string, message?: string) => ({ state: 'False' as const, reason, message });
  const ready = { allocationPolicy: 'Enabled', prepared: T('Commissioned'), healthy: T('EvidenceCurrent'), available: T('Available') };
  const held = { ...ready, available: F('Held', 'the holder is Allocation') };
  type Input = Parameters<typeof capacityState>[0] & { reservedFor?: string; machine?: string; machineProject?: string; registrationProtected?: boolean };
  const actions = (capacity: Input) => capacityActions(capacity, capacityState(capacity));

  it('offers Reserve only on an available server', () => {
    expect(actions(ready)).toEqual({ reserve: {}, delete: {} });
    // Only the blocking clause: the state's reason is in its own popover.
    expect(actions({ ...ready, allocationPolicy: 'Disabled' }).reserve?.reason).toBe('Disabled');
  });

  it.each([
    ['unhealthy', { ...ready, healthy: F('DiscoveryNotCurrent'), available: F('NotHealthy') }, 'Unhealthy'],
    ['not ready', { ...ready, prepared: F('NotCommissioned'), healthy: F('NotPrepared'), available: F('NotHealthy') }, 'Not ready'],
    ['retired', { ...ready, available: F('DeviceNotActive') }, 'Not active'],
  ])('lists Reserve disabled on a server that is %s, with the blocking clause only', (_, capacity, why) => {
    expect(actions(capacity).reserve?.reason).toBe(why);
  });

  it('disables Reserve and Delete while a Machine holds the server', () => {
    const result = actions({ ...held, machine: 'example-db', machinePhase: 'Active', machineProject: 'example-project-a' });
    expect(result.reserve?.reason).toBe('In use');
    expect(result.delete?.reason).toBe('A Machine uses it');
    expect(actions({ ...held, machine: 'example-db', machinePhase: 'Releasing' }).delete?.reason).toBe('Being wiped');
    expect(actions({ ...held, machine: 'example-db', machinePhase: 'Pending' }).delete?.reason).toBe('Being allocated');
  });

  it('offers Change only on a reserved, usable server and Release on any reserved one', () => {
    expect(actions({ ...ready, reservedFor: 'example-project-b' })).toEqual({ change: {}, release: {}, delete: {} });
    const busy = actions({ ...held, reservedFor: 'example-project-b', machine: 'example-db', machinePhase: 'Active', machineProject: 'example-project-b' });
    expect(busy.change?.reason).toBeTruthy();
    expect(busy.release).toEqual({});
    expect(busy.reserve).toBeUndefined();
  });

  it('never lists Delete for a server registration protects', () => {
    expect(actions({ ...ready, registrationProtected: true }).delete).toBeUndefined();
  });
});

describe('reserveWithOffering', () => {
  const fetcher = vi.fn<typeof fetch>();
  const capacity = { name: 'srv-1', namespace: 'ns', resourceVersion: '7', pool: 'pool-a', labels: { 'fleet.datumapis.com/capacity-pool': 'pool-a' } };
  const step = { kind: 'create' as const, name: 'pool-a-reserved', profiles: ['gp'], raw: { metadata: { name: 'pool-a-reserved' }, spec: {} } as never };
  afterEach(() => vi.unstubAllGlobals());
  const methods = () => fetcher.mock.calls.map(([, init]) => init?.method);

  it('writes the offering, then the reservation', async () => {
    fetcher.mockReset().mockResolvedValue(Response.json({ data: {} }));
    vi.stubGlobal('fetch', fetcher);
    expect(await reserveWithOffering({ capacity, project: 'proj-a', step })).toEqual({ name: 'pool-a-reserved', created: true });
    expect(methods()).toEqual(['POST', 'PATCH']);
  });

  it('writes no reservation when the offering fails, and says the offering stage failed', async () => {
    fetcher.mockReset().mockResolvedValue(Response.json({ error: 'forbidden' }, { status: 403 }));
    vi.stubGlobal('fetch', fetcher);
    const error = await reserveWithOffering({ capacity, project: 'proj-a', step }).catch((e: unknown) => e);
    expect(error).toBeInstanceOf(ReservationError);
    expect(error).toMatchObject({ stage: 'offering', offering: undefined, conflict: false });
    expect(methods()).toEqual(['POST']);
  });

  it('names the offering it created when the reservation then fails, and reads a 409 as a conflict', async () => {
    fetcher.mockReset().mockImplementation(async (_input, init) => (init?.method === 'POST' ? Response.json({ data: {} }) : Response.json({ error: 'modified' }, { status: 409 })));
    vi.stubGlobal('fetch', fetcher);
    const error = await reserveWithOffering({ capacity, project: 'proj-a', step }).catch((e: unknown) => e);
    expect(error).toMatchObject({ stage: 'reservation', offering: { name: 'pool-a-reserved', created: true }, conflict: true });
  });

  it('writes only the reservation on release, or when the offering is ready', async () => {
    fetcher.mockReset().mockResolvedValue(Response.json({ data: {} }));
    vi.stubGlobal('fetch', fetcher);
    expect(await reserveWithOffering({ capacity, step })).toBeUndefined();
    expect(methods()).toEqual(['PATCH']);
    expect(JSON.parse(String(fetcher.mock.calls[0][1]!.body))).toEqual({ metadata: { resourceVersion: '7' }, spec: { reservedFor: null } });
  });
});
