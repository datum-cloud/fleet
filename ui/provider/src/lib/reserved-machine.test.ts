import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MachineStepAborted, existingMachine, heldElsewhere, locationProblem, machineFailedAfterReserve, deliveredName, machineResult, NAME_CANDIDATES, machineTarget, MachineStepError, PUBLICATION_WAIT, stepProfile, usableLocations, waitForPublication } from './reserved-machine';
import { ApiError } from './api';
import { FIXTURE_CAPACITIES, fixtureProfiles } from './fixtures';
import type { AllocationRecord } from './reservation';
import { toMachineCapacity, toMachineOffering, toMachineProfile, type MachineCapacity } from '../types';
import type { Machine as RawMachine } from '../../../shared/fleet-api';

const PROJECT = 'example-project-alpha';
const RESERVED = 'central-metal-reserved';
const PROFILES = fixtureProfiles.list().map(toMachineProfile);
const offering = toMachineOffering({
  metadata: { name: RESERVED },
  spec: { profilePolicy: { allowedProfiles: [{ name: PROFILES[0].name }] }, capacity: { machineCapacities: { namespace: 'fleet-provider', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } }, reservedOnly: true } },
});
const server = (name: string, extra: Partial<MachineCapacity> = {}): MachineCapacity => ({ ...toMachineCapacity(FIXTURE_CAPACITIES[0]), name, reservedFor: PROJECT, reservedForRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, ...extra });
const machine = (name: string, machineClass = RESERVED, extra: Partial<RawMachine['metadata']> = {}): RawMachine => ({
  metadata: { name, namespace: 'default', creationTimestamp: '2026-12-01T00:00:00Z', ...extra },
  spec: { machineClassRef: { name: machineClass }, machineProfileRef: { name: 'p' }, locationRef: { name: 'l' } },
});
const allocation = (machineName: string): AllocationRecord => ({
  metadata: { name: `allocation-${machineName}` },
  spec: { consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, machineCapacityRef: { namespace: 'fleet-provider', name: 'other' }, deviceRef: { name: 'd' }, machineRef: { namespace: 'default', name: machineName } },
  status: { phase: 'Active' },
});

describe('deliveredName', () => {
  const capacity = { namespace: 'fleet-provider', name: 'central1-baremetal-01' };
  const PINNED = ['machine-thjep', 'machine-yesyx', 'machine-b2syd'];

  it('names the Machine machine- and five Crockford characters, the same every time', () => {
    const name = deliveredName(capacity, PROJECT);
    expect(name).toMatch(/^machine-[0-9a-hjkmnp-tv-z]{5}$/);
    expect(deliveredName({ ...capacity }, PROJECT)).toBe(name);
  });

  it('gives fixed names for a fixed server and project', () => {
    // Pinned so a change to the hash or its inputs shows up here: every flow, old and new, must agree on these.
    expect([0, 1, 2].map((n) => deliveredName(capacity, PROJECT, n))).toEqual(PINNED);
  });

  it('gives a server a new set of names when it moves to another project', () => {
    const here = Array.from({ length: NAME_CANDIDATES + 1 }, (_, n) => deliveredName(capacity, PROJECT, n));
    const there = Array.from({ length: NAME_CANDIDATES + 1 }, (_, n) => deliveredName(capacity, 'example-project-bravo', n));
    expect(there.filter((name) => here.includes(name))).toEqual([]);
  });

  it('never repeats the server name, and differs by server, project and candidate', () => {
    expect(deliveredName(capacity, PROJECT)).not.toContain('central');
    const names = new Set([
      deliveredName(capacity, PROJECT),
      deliveredName({ ...capacity, name: 'central1-baremetal-02' }, PROJECT),
      deliveredName(capacity, 'example-project-bravo'),
      ...Array.from({ length: NAME_CANDIDATES }, (_, i) => deliveredName(capacity, PROJECT, i + 1)),
    ]);
    expect(names.size).toBe(NAME_CANDIDATES + 3);
  });
});

describe('existingMachine', () => {
  const base = { project: PROJECT, offering, allocations: [] as AllocationRecord[] };

  it('names the Machine bound to the server', () => {
    const bound = server('s1', { machine: 'web-01', machineNamespace: 'default' });
    expect(existingMachine({ ...base, capacity: bound, machines: [], capacities: [bound] })).toEqual({ name: 'web-01', namespace: 'default', bound: true });
  });

  it('counts an unbound Machine of the class as this server’s while there are no more free reserved servers than waiting Machines', () => {
    const one = server('s1');
    expect(existingMachine({ ...base, capacity: one, machines: [machine('waiting')], capacities: [one] })).toEqual({ name: 'waiting', namespace: 'default', bound: false });
    const two = [server('s1'), server('s2')];
    expect(existingMachine({ ...base, capacity: two[0], machines: [machine('waiting')], capacities: two })).toBeUndefined();
    expect(existingMachine({ ...base, capacity: two[0], machines: [machine('w1'), machine('w2')], capacities: two })?.bound).toBe(false);
  });

  it('ignores Machines of other classes, being deleted, or bound elsewhere', () => {
    const one = server('s1');
    const machines = [machine('other', 'standard-metal'), machine('gone', RESERVED, { deletionTimestamp: '2026-12-02T00:00:00Z' }), machine('elsewhere')];
    expect(existingMachine({ ...base, capacity: one, machines, capacities: [one], allocations: [allocation('elsewhere')] })).toBeUndefined();
  });

  it('never counts a Machine the provider took a server back from: it will not bind again', () => {
    const one = server('s1');
    const message = "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again.";
    const taken = { ...machine('example-server-01'), status: { conditions: [{ type: 'Bound', status: 'False' as const, reason: 'ReclaimedByProvider', message }, { type: 'Ready', status: 'False' as const, reason: 'ReclaimedByProvider', message }] } };
    expect(existingMachine({ ...base, capacity: one, machines: [taken], capacities: [one] })).toBeUndefined();
    // A Machine still waiting beside it is counted as before.
    expect(existingMachine({ ...base, capacity: one, machines: [taken, machine('waiting')], capacities: [one] })).toEqual({ name: 'waiting', namespace: 'default', bound: false });
  });

  it('does not take the Machine of the project a reservation moved from for this project\'s', () => {
    const consumer = (name: string) => ({ apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name });
    const moved = server('s1', { machine: 'web-01', machineNamespace: 'default', machineConsumer: consumer('example-project-bravo') });
    expect(heldElsewhere(moved, PROJECT)).toBe(true);
    expect(existingMachine({ ...base, capacity: moved, machines: [], capacities: [moved] })).toBeUndefined();
    const own = { ...moved, machineConsumer: consumer(PROJECT) };
    expect(heldElsewhere(own, PROJECT)).toBe(false);
    expect(existingMachine({ ...base, capacity: own, machines: [], capacities: [own] })).toEqual({ name: 'web-01', namespace: 'default', bound: true });
  });
});

describe('machineTarget and stepProfile', () => {
  it('targets a reserved, usable server with none bound, with a profile the offering allows that it fits', () => {
    expect(machineTarget({ ...server('s1'), label: 'Server 1' }, [offering], PROFILES)).toEqual({ project: PROJECT, capacity: expect.objectContaining({ name: 's1' }), label: 'Server 1', offering: RESERVED, profile: PROFILES[0].name, location: 'example-location' });
  });

  it('targets an adopted server, uncommissioned and not on sale, by its declared hardware', () => {
    const raw = FIXTURE_CAPACITIES[0];
    const hardware = raw.status?.hardware;
    if (!hardware) throw new Error('the fixture server has no hardware');
    const adopted = toMachineCapacity({ ...raw, spec: { ...raw.spec, allocationPolicy: 'Disabled', adoption: { hardware } }, status: { conditions: [{ type: 'Prepared', status: 'False', reason: 'Adopted' }] } });
    expect(adopted.adopted).toBe(true);
    expect(machineTarget({ ...adopted, name: 's1', reservedFor: PROJECT, reservedForRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, label: 'Server 1' }, [offering], PROFILES)).toMatchObject({ project: PROJECT, offering: RESERVED, profile: PROFILES[0].name });
  });

  it('uses the declared hardware of an adopted server, not what discovery reports', () => {
    const raw = FIXTURE_CAPACITIES[0];
    const reported = raw.status?.hardware;
    if (!reported) throw new Error('the fixture server has no hardware');
    const declared = { cpu: { architecture: 'amd64', cores: 3 }, memory: { capacity: '7Gi' } };
    const adopted = toMachineCapacity({ ...raw, spec: { ...raw.spec, adoption: { hardware: declared } }, status: { ...raw.status, hardware: reported } });
    expect(adopted.hardware).toEqual(declared);
    expect(adopted.cpu).toBe('3 cores · amd64');
    expect(adopted.memory).toBe('7Gi');
    expect(toMachineCapacity(raw).hardware).toEqual(reported);
  });

  it('targets nothing when the server is unreserved, bound, unknown or not yet usable', () => {
    expect(machineTarget({ ...server('s1', { reservedFor: undefined, reservedForRef: undefined }), label: 'x' }, [offering], PROFILES)).toBeUndefined();
    expect(machineTarget({ ...server('s1', { machine: 'web-01' }), label: 'x' }, [offering], PROFILES)).toBeUndefined();
    expect(machineTarget({ ...server('s1', { bindingUnknown: true }), label: 'x' }, [offering], PROFILES)).toBeUndefined();
    expect(machineTarget({ ...server('s1'), label: 'x' }, [], PROFILES)).toBeUndefined();
    // Without a Location no Machine could ever be given the server: Set Location comes first.
    expect(machineTarget({ ...server('s1', { location: undefined }), label: 'x' }, [offering], PROFILES)).toBeUndefined();
  });

  it('takes the profile from the step that makes the server usable', () => {
    const hardware = server('s1');
    expect(stepProfile({ kind: 'create', name: 'n', profiles: [PROFILES[0].name], raw: {} as never }, PROFILES, hardware)).toBe(PROFILES[0].name);
    expect(stepProfile({ kind: 'add-profiles', offering: { ...offering, allowedProfiles: ['other'] }, profiles: [PROFILES[0].name] }, PROFILES, hardware)).toBe(PROFILES[0].name);
    expect(stepProfile({ kind: 'blocked', reason: 'r' }, PROFILES, hardware)).toBeUndefined();
  });
});

describe('usableLocations', () => {
  it('leaves out Locations being deleted or not Ready, and sorts by name', () => {
    const locations = [
      { metadata: { name: 'b' } },
      { metadata: { name: 'a' }, status: { conditions: [{ type: 'Ready', status: 'True' as const }] } },
      { metadata: { name: 'c' }, status: { conditions: [{ type: 'Ready', status: 'False' as const }] } },
      { metadata: { name: 'd', deletionTimestamp: '2026-12-01T00:00:00Z' } },
    ];
    expect(usableLocations(locations).map((l) => l.metadata.name)).toEqual(['a', 'b']);
  });
});

describe('locationProblem', () => {
  const ready = (name: string) => ({ metadata: { name }, status: { conditions: [{ type: 'Ready', status: 'True' as const }] } });
  it("says why a Machine in the server's Location could never bind in the project, or nothing when it can", () => {
    expect(locationProblem('us-central-1', [ready('us-central-1'), ready('us-east-1')])).toBeUndefined();
    expect(locationProblem(undefined, [ready('us-central-1')])).toBe('the server has no Location');
    expect(locationProblem('us-central-1', [ready('us-east-1')], 'Org / P')).toBe('Org / P has no Location us-central-1');
    expect(locationProblem('us-central-1', [{ metadata: { name: 'us-central-1' }, status: { conditions: [{ type: 'Ready', status: 'False' as const }] } }])).toBe('Location us-central-1 of the project is not ready');
    expect(locationProblem('us-central-1', [{ metadata: { name: 'us-central-1', deletionTimestamp: '2026-12-01T00:00:00Z' } }])).toBe('the project has no Location us-central-1');
  });
});

describe('waitForPublication', () => {
  const fetcher = vi.fn<typeof fetch>();
  const published = (status: string) => Response.json({ data: { metadata: { name: RESERVED }, spec: {}, status: { reservations: [{ project: PROJECT, published: status, reason: 'x' }] } } });
  beforeEach(() => {
    fetcher.mockReset();
    vi.stubGlobal('fetch', fetcher);
  });
  afterEach(() => vi.unstubAllGlobals());

  it('returns once the project shows the class published', async () => {
    fetcher.mockResolvedValueOnce(published('False')).mockResolvedValueOnce(published('True'));
    await waitForPublication(RESERVED, PROJECT, { timeoutMs: 100, intervalMs: 5 });
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it('gives up after a bounded number of reads', async () => {
    fetcher.mockImplementation(async () => published('False'));
    await expect(waitForPublication(RESERVED, PROJECT, { timeoutMs: 40, intervalMs: 10 })).rejects.toThrow(`class ${RESERVED} was not published to the project in time`);
    expect(fetcher.mock.calls.length).toBeLessThanOrEqual(5);
    expect(PUBLICATION_WAIT.timeoutMs / PUBLICATION_WAIT.intervalMs).toBeLessThanOrEqual(30);
  });

  it('stops when its signal aborts, during the wait or before it', async () => {
    fetcher.mockImplementation(async () => published('False'));
    const controller = new AbortController();
    const waiting = waitForPublication(RESERVED, PROJECT, { timeoutMs: 10_000, intervalMs: 1_000 }, controller.signal);
    await new Promise((resolve) => setTimeout(resolve, 10));
    controller.abort();
    await expect(waiting).rejects.toBeInstanceOf(MachineStepAborted);
    expect(fetcher).toHaveBeenCalledTimes(1);
    await expect(waitForPublication(RESERVED, PROJECT, { timeoutMs: 100, intervalMs: 10 }, controller.signal)).rejects.toBeInstanceOf(MachineStepAborted);
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it('says a refused read in the read-failure words', async () => {
    fetcher.mockResolvedValue(Response.json({ error: 'forbidden' }, { status: 403 }));
    await expect(waitForPublication(RESERVED, PROJECT, { timeoutMs: 40, intervalMs: 10 })).rejects.toThrow('The offering could not be read: Permission denied (403)');
  });
});

describe('what the page says', () => {
  it('says what was created, or found, after a reservation or alone', () => {
    expect(machineResult({ name: 'm', created: true }, 'Server 1', 'Org / P', true)).toBe('Reserved Server 1 for Org / P and created Machine m.');
    expect(machineResult({ name: 'm', created: false }, 'Server 1', 'Org / P', true)).toBe('Reserved Server 1 for Org / P; Machine m was already there.');
    expect(machineResult({ name: 'm', created: true }, 'Server 1', 'Org / P', false)).toBe('Created Machine m for Server 1 in Org / P.');
  });

  it('says a failed Machine after a reservation in one line, a 403 as permission', () => {
    expect(machineFailedAfterReserve('Server 1', 'Org / P', new ApiError(403, 'machines is forbidden: internal detail'))).toBe('Reserved Server 1 for Org / P, but no Machine was created: Permission denied (403).');
    expect(machineFailedAfterReserve('Server 1', 'Org / P', new MachineStepError('the project has no Location'))).toBe('Reserved Server 1 for Org / P, but no Machine was created: the project has no Location.');
  });
});
