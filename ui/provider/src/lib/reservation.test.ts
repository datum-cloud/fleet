import { afterEach, describe, expect, it, vi } from 'vitest';
import { activeCustomers, allocationReclaim, bindingPhase, capacityActions, projectLabel, ReservationError, reserveCapacity, reserveWithOffering, withBinding } from './reservation';
import { fixtureCapacities } from './fixtures';
import { reasonLabel } from './server-facets';
import { ApiError } from './api';
import { stateOf, summary } from '../test/server-status';
import reclaimParity from './server-status-fixtures/reclaim-parity.json';
import { serverState, STOPPED_RELEASE_REASONS } from './server-status';
import { PROVIDER_PROJECT } from './api';
import { FIXTURE_CAPACITIES } from './fixtures';
import { toMachineCapacity } from '../types';
import type { PlannedStateKey } from './capacity-state';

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

  it('reserves with a typed project reference and the version read, and clears with null, the release choice in the same patch', async () => {
    const fetch = vi.fn(async () => new Response(JSON.stringify({ data: {} }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    await reserveCapacity({ capacity: { name: 'capacity-a', namespace: 'default', resourceVersion: '41' }, project: 'customer', reclaim: false });
    await reserveCapacity({ capacity: { name: 'capacity-a', namespace: 'default', resourceVersion: '42' }, reclaim: true });
    await reserveCapacity({ capacity: { name: 'capacity-a', namespace: 'default', resourceVersion: '43' }, reclaim: true, policyOnly: true });
    const [[url, reserve], [, clear], [, policy]] = fetch.mock.calls as unknown as [string, RequestInit][];
    expect(url).toMatch(/\/namespaces\/default\/machinecapacities\/capacity-a$/);
    expect(fetch).toHaveBeenCalledTimes(3);
    expect(reserve).toMatchObject({ method: 'PATCH', headers: { 'Content-Type': 'application/merge-patch+json' } });
    expect(JSON.parse(reserve.body as string)).toEqual({ metadata: { resourceVersion: '41' }, spec: { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'customer' }, reservationReleasePolicy: 'Retain' } });
    expect(JSON.parse(clear.body as string)).toEqual({ metadata: { resourceVersion: '42' }, spec: { reservedFor: null, reservationReleasePolicy: 'Reclaim' } });
    // The choice alone leaves the reservation untouched.
    expect(JSON.parse(policy.body as string)).toEqual({ metadata: { resourceVersion: '43' }, spec: { reservationReleasePolicy: 'Reclaim' } });
  });

  it('reads the allocation\'s Reclaimed condition and whether it was made through a reserved-only offering', () => {
    const reclaimed = (status: string, reason: string) => ({ ...allocation, spec: { ...allocation.spec, reservedOnly: true }, status: { phase: 'Active', conditions: [{ type: 'Reclaimed', status, reason }] } });
    expect(withBinding(capacity, [reclaimed('True', 'ReservationReleased')])).toMatchObject({ machine: 'database', machineReservedOnly: true, machineReclaim: 'releasing' });
    expect(withBinding(capacity, [reclaimed('False', 'ReleaseUnproven')])).toMatchObject({ machineReclaim: 'refused' });
    expect(withBinding(capacity, [allocation])).not.toHaveProperty('machineReclaim');
    expect(withBinding(capacity, [allocation])).not.toHaveProperty('machineReservedOnly');
    const through = { ...allocation, spec: { ...allocation.spec, reservedOnly: true, accepted: { machineOfferingRef: { name: 'dedicated' } } } };
    expect(withBinding(capacity, [through])).toMatchObject({ machineReservedOnly: true, machineOffering: 'dedicated' });
    expect(withBinding(capacity, [{ ...through, status: { phase: 'Released' } }])).not.toHaveProperty('machineOffering');
  });

  it('reads a take-back as the server status does', () => {
    for (const { name, phase, conditions, want } of reclaimParity) expect(allocationReclaim({ status: { phase, conditions } }) ?? '', name).toBe(want);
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
  const ready = { location: 'example-location' };
  const offered = stateOf({ stage: 'Offered' });
  const inUse = stateOf({ stage: 'InUse', heldBy: { type: 'Customer', allocationPhase: 'Active' } });
  const held = ready;
  type Input = Parameters<typeof capacityActions>[0];
  const actions = (capacity: Partial<Input>, state = offered) => capacityActions(capacity as Input, state);

  it('offers Reserve only on a server Fleet reads Offered and OK', () => {
    expect(actions(ready)).toEqual({ reserve: {}, delete: {} });
    // Only the blocking clause: the summary's reason is in its own popover.
    expect(actions(ready, stateOf({ stage: 'Qualified' })).reserve?.reason).toBe('Qualified');
  });

  it.each([
    ['needing action', stateOf({ stage: 'Qualified', health: 'NeedsAction' }), 'Qualified · Needs action'],
    ['offered with unknown health', stateOf({ stage: 'Offered', health: 'Unknown' }), 'Offered · Unknown'],
    ['retired', stateOf({ stage: 'Retired' }), 'Retired'],
  ])('lists Reserve disabled on a server %s, with the blocking clause only', (_, state, why) => {
    expect(actions(ready, state).reserve?.reason).toBe(why);
  });

  it('disables Reserve and Delete while a Machine holds the server, or Fleet is working on it', () => {
    const result = actions({ ...held, machine: 'example-db', machinePhase: 'Active' }, inUse);
    expect(result.reserve?.reason).toBe('In use');
    expect(result.delete?.reason).toBe('A Machine uses it');
    expect(actions(held, stateOf({ stage: 'Releasing' })).delete?.reason).toBe('Being wiped');
    expect(actions(held, stateOf({ stage: 'InUse', heldBy: { type: 'Customer', allocationPhase: 'Pending' } })).delete?.reason).toBe('Being allocated');
    expect(actions(held, stateOf({ stage: 'Qualified', heldBy: { type: 'Service' } })).delete?.reason).toBe('Fleet is working on it');
    expect(actions(held, stateOf({ stage: 'Qualified', operation: { kind: 'DeviceCommissioning', name: 'c-1' } })).delete?.reason).toBe('Fleet is working on it');
  });

  it('keeps Reserve disabled on a server for sale whose BMC hangs, and says why', () => {
    // It names the fault only, so it never says to reset a BMC that Fleet may be using.
    for (const next of ['Reset the BMC', "Wait until Fleet's work on the server has ended, then reset the BMC", 'Check that no wipe or erase still runs on the BMC, then reset the BMC']) {
      const hung = stateOf({ stage: 'Offered', health: 'NeedsAction', next, reasons: [{ reason: 'Available' }, { reason: 'BMCSystemUnanswered' }] });
      expect(actions(ready, hung).reserve?.reason).toBe('Offered · Needs action: BMC not answering for the server');
    }
  });

  it('says that a release has stopped, not that the server is being wiped', () => {
    const releasing = { ...held, machine: 'example-db', machinePhase: 'Releasing' as const };
    for (const reason of STOPPED_RELEASE_REASONS) {
      const stopped = stateOf({ stage: 'Releasing', health: 'NeedsAction', reasons: [{ reason }] });
      expect(actions(held, stopped).delete?.reason).toBe('Its release has stopped');
      expect(actions(releasing, stopped).delete?.reason).toBe('Its release has stopped');
      expect(reasonLabel(reason)).not.toBe(reason);
    }
    // No release runs for an allocation that is over.
    expect(actions(held, stateOf({ stage: 'Releasing', health: 'NeedsAction', reasons: [{ reason: 'HolderEnded' }] })).delete?.reason).toBe('An ended allocation holds it');
    // One that waits for a drive, or whose server has another problem, goes on.
    for (const reason of ['WaitingForDrive', 'BMCUnreachable']) {
      expect(actions(releasing, stateOf({ stage: 'Releasing', health: 'NeedsAction', reasons: [{ reason }] })).delete?.reason).toBe('Being wiped');
    }
    // An old summary says nothing about now.
    const old = serverState(summary({ name: 'a' }, { stage: 'Releasing', health: 'NeedsAction', reasons: [{ reason: 'WipeFailed' }] }, Date.now() - 10 * 60_000));
    expect(actions(releasing, old).delete?.reason).toBe('Being wiped');
  });

  it('never offers Delete on a server in use when Fleet\'s summary is missing, denied or stale', () => {
    const missing = serverState(undefined, { missing: 'unreadable' });
    const stale = serverState(summary({ name: 'a' }, { stage: 'Offered' }, Date.now() - 10 * 60_000));
    for (const state of [missing, stale]) {
      // The allocations the page read still say a Machine holds it.
      expect(actions({ ...held, machine: 'example-db', machinePhase: 'Active' }, state).delete?.reason).toBe('A Machine uses it');
      expect(actions({ ...held, machine: 'example-db', machinePhase: 'Pending' }, state).delete?.reason).toBe('Being allocated');
      expect(actions({ ...held, machine: 'example-db', machinePhase: 'Releasing' }, state).delete?.reason).toBe('Being wiped');
      expect(actions({ ...held, bindingUnknown: true }, state).delete?.reason).toBe('Allocations could not be read');
      // Nothing shows it idle either, so Delete waits, as Reserve does.
      expect(actions(held, state).delete?.reason).toBe('Its state is not known');
      expect(actions(held, state).reserve?.reason).toBeDefined();
    }
    // A current summary decides when the page could not read allocations: the projector read them.
    expect(actions({ ...held, bindingUnknown: true }, offered).delete).toEqual({});
    expect(actions({ ...held, bindingUnknown: true }, inUse).delete?.reason).toBe('A Machine uses it');
    // A Machine the allocations name wins over a current summary that has not caught up.
    expect(actions({ ...held, machine: 'example-db', machinePhase: 'Active' }, offered).delete?.reason).toBe('A Machine uses it');
    expect(actions(held, offered).delete).toEqual({});
  });

  it('offers Take server back only on an unreserved server still running an Active Machine a reservation bound', () => {
    const left = { ...held, machine: 'example-db', machinePhase: 'Active' as const, machineReservedOnly: true };
    expect(actions(left).takeBack).toEqual({});
    expect(actions({ ...left, reservedFor: 'example-project-a' }).takeBack).toBeUndefined();
    expect(actions({ ...left, machineReservedOnly: false }).takeBack).toBeUndefined();
    expect(actions({ ...left, machinePhase: 'Pending' }).takeBack).toBeUndefined();
    expect(actions({ ...left, machinePhase: 'Releasing' }).takeBack).toBeUndefined();
    expect(actions({ ...left, bindingUnknown: true }).takeBack).toBeUndefined();
    // Already set to take back: Fleet is on it, there is nothing to write.
    expect(actions({ ...left, reclaimOnRelease: true }).takeBack).toBeUndefined();
  });

  it('offers Edit and Release on any reserved server, also while a Machine uses it', () => {
    expect(actions({ ...ready, reservedFor: 'example-project-b' })).toEqual({ change: {}, release: {}, delete: {} });
    const busy = actions({ ...held, reservedFor: 'example-project-b', machine: 'example-db', machinePhase: 'Active' }, inUse);
    expect(busy.change).toEqual({});
    expect(busy.release).toEqual({});
    expect(busy.reserve).toBeUndefined();
  });

  it('offers Set Location on a server without one, whose Reserve says why it is unavailable', () => {
    const unplaced = actions({ ...ready, location: undefined }, stateOf({ stage: 'Qualified', health: 'NeedsAction' }));
    expect(unplaced.setLocation).toEqual({});
    expect(unplaced.reserve?.reason).toBe('Qualified · Needs action');
    expect(actions(ready).setLocation).toBeUndefined();
    expect(actions({ ...ready, location: undefined, deleting: true }).setLocation).toBeUndefined();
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
    expect(await reserveWithOffering({ capacity, project: 'proj-a', reclaim: false, step })).toEqual({ name: 'pool-a-reserved', created: true });
    expect(methods()).toEqual(['POST', 'PATCH']);
  });

  it('writes no reservation when the offering fails, and says the offering stage failed', async () => {
    fetcher.mockReset().mockResolvedValue(Response.json({ error: 'forbidden' }, { status: 403 }));
    vi.stubGlobal('fetch', fetcher);
    const error = await reserveWithOffering({ capacity, project: 'proj-a', reclaim: false, step }).catch((e: unknown) => e);
    expect(error).toBeInstanceOf(ReservationError);
    expect(error).toMatchObject({ stage: 'offering', offering: undefined, conflict: false });
    expect(methods()).toEqual(['POST']);
  });

  it('names the offering it created when the reservation then fails, and reads a 409 as a conflict', async () => {
    fetcher.mockReset().mockImplementation(async (_input, init) => (init?.method === 'POST' ? Response.json({ data: {} }) : Response.json({ error: 'modified' }, { status: 409 })));
    vi.stubGlobal('fetch', fetcher);
    const error = await reserveWithOffering({ capacity, project: 'proj-a', reclaim: false, step }).catch((e: unknown) => e);
    expect(error).toMatchObject({ stage: 'reservation', offering: { name: 'pool-a-reserved', created: true }, conflict: true });
  });

  it('writes only the reservation on release, or when the offering is ready', async () => {
    fetcher.mockReset().mockResolvedValue(Response.json({ data: {} }));
    vi.stubGlobal('fetch', fetcher);
    expect(await reserveWithOffering({ capacity, reclaim: true, step })).toBeUndefined();
    expect(methods()).toEqual(['PATCH']);
    expect(JSON.parse(String(fetcher.mock.calls[0][1]!.body))).toEqual({ metadata: { resourceVersion: '7' }, spec: { reservedFor: null, reservationReleasePolicy: 'Reclaim' } });
  });

  it('writes no offering for a change of the release choice alone', async () => {
    fetcher.mockReset().mockResolvedValue(Response.json({ data: {} }));
    vi.stubGlobal('fetch', fetcher);
    expect(await reserveWithOffering({ capacity, project: 'proj-a', reclaim: false, policyOnly: true, step })).toBeUndefined();
    expect(methods()).toEqual(['PATCH']);
    expect(JSON.parse(String(fetcher.mock.calls[0][1]!.body))).toEqual({ metadata: { resourceVersion: '7' }, spec: { reservationReleasePolicy: 'Retain' } });
  });
});

describe('a planned capacity\'s actions', () => {
  const planned = { planned: true, registrationProtected: true, location: 'example-location' } as const;
  const stage = { stageLabel: 'Planned', health: 'Unknown' as const, label: 'x', current: true };
  const view = (key: PlannedStateKey, reason = 'r') => ({ state: stage, planned: { key, reason } });
  const act = (capacity: Parameters<typeof capacityActions>[0], v: ReturnType<typeof view>) => capacityActions(capacity, v.state, v.planned);

  it('reserves whatever its delivery says, attaches only an arrived server, and lists Attach disabled with the reason on a mismatch or an incomplete identity', () => {
    expect(act(planned, view('awaiting-delivery'))).toEqual({ reserve: {} });
    expect(act(planned, view('unknown'))).toEqual({ reserve: {} });
    expect(act(planned, view('arrived'))).toEqual({ reserve: {}, attach: {} });
    expect(act(planned, view('mismatch', 'the Device at the slot is another model'))).toEqual({ reserve: {}, attach: { reason: 'the Device at the slot is another model' } });
    expect(act(planned, view('identity-incomplete', 'the Device records no system UUID'))).toEqual({ reserve: {}, attach: { reason: 'the Device records no system UUID' } });
    expect(act({ ...planned, reservedFor: 'example-project' }, view('arrived'))).toEqual({ change: {}, release: {}, attach: {} });
    // An installed server still needs to be Available to be reserved, and is never attached.
    expect(act({ ...planned, planned: undefined }, view('arrived'))).toEqual({ reserve: { reason: 'x' } });
  });
});
