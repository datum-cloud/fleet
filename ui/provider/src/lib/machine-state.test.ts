import { describe, expect, it } from 'vitest';
import type { Condition } from '../../../shared/conditions';
import type { Machine as RawMachine } from '../../../shared/fleet-api';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_INVENTORY_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from './fixtures';
import { FIXTURE_ALLOCATIONS, FIXTURE_CONSUMER_PROJECTS, fixtureProjectMachines } from './machine-fixtures';
import { grantFor, isReclaimed, machineAllocation, machineState, poolFor, reasonWords, type MachineStateInput } from './machine-state';
import { withBinding, type AllocationRecord } from './reservation';
import { offeringPoolCounts } from './offerings';
import { toMachineCapacity, toMachineOffering, toMachineProfile, toOfferingAssignment, type MachineCapacity, type MachineOffering, type OfferingAssignment } from '../types';

const PROJECT = 'example-project-a';
const c = (type: string, status: Condition['status'], reason?: string, message?: string): Condition => ({ type, status, reason, message });

function machine(conditions: Condition[] = [], overrides: { class?: string; profile?: string; deleting?: boolean; uid?: string } = {}): RawMachine {
  return {
    metadata: { name: 'm-1', namespace: 'default', uid: overrides.uid, ...(overrides.deleting && { deletionTimestamp: '2026-12-01T00:00:00Z' }) },
    spec: { machineClassRef: { name: overrides.class ?? 'standard' }, machineProfileRef: { name: overrides.profile ?? 'gp' }, locationRef: { name: 'loc' } },
    status: { conditions },
  };
}

const offering = (over: Partial<MachineOffering> = {}): MachineOffering => ({
  name: 'standard', label: 'Standard', allowedProfiles: ['gp'], customProfiles: false, consoleModes: [], powerControl: false,
  capacityNamespace: 'ns', capacityPool: 'pool-a', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'pool-a' } }, ...over,
});

const assignment = (over: Partial<OfferingAssignment> = {}): OfferingAssignment => ({
  name: 'a', offering: 'standard', audience: { kind: 'project', project: PROJECT }, profiles: { mode: 'AllSupported' }, state: 'Active',
  accepted: { state: 'True' }, revoked: { state: 'False' }, published: { state: 'True' }, ...over,
});

const capacity = (name: string, available: 'True' | 'False', over: Partial<MachineCapacity> = {}): MachineCapacity => ({
  name, namespace: 'ns', pool: 'pool-a', device: `dev-${name}`, allocationPolicy: 'Enabled', location: 'loc',
  prepared: { state: 'True' }, healthy: { state: 'True' }, available: { state: available, reason: available === 'False' ? 'Allocated' : undefined }, ...over,
});

const allocation = (over: { phase?: string; machine?: string; project?: string; uid?: string; capacity?: string } = {}): AllocationRecord => ({
  metadata: { name: `alloc-${over.capacity ?? 'c-1'}`, labels: over.uid ? { 'fleet.datumapis.com/machine-uid': over.uid } : undefined },
  spec: {
    consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: over.project ?? PROJECT },
    machineCapacityRef: { namespace: 'ns', name: over.capacity ?? 'c-1' },
    deviceRef: { name: 'dev-c-1' },
    machineRef: { namespace: 'default', name: over.machine ?? 'm-1' },
  },
  status: { phase: over.phase ?? 'Active' },
});

const waiting = [c('Accepted', 'True', 'MachineAccepted'), c('Bound', 'False', 'InsufficientCapacity', 'No matching machine')];
/** A general reason: the provider side may say why. */
const unpublished = [c('Bound', 'False', 'MachineClassPending')];

function state(m: RawMachine, over: Partial<MachineStateInput> = {}) {
  return machineState({ machine: m, project: PROJECT, offerings: [offering()], assignments: [assignment()], capacities: [capacity('c-1', 'False')], allocations: [], ...over });
}

describe('machineState', () => {
  it('reads a ready Machine as running on its server, named by the caller', () => {
    const s = state(machine([c('Bound', 'True', 'MachineAllocationActive'), c('Ready', 'True', 'Handoff')]), {
      allocations: [allocation()],
      serverLabel: (cap) => `Server ${cap?.name}`,
    });
    expect(s).toMatchObject({ kind: 'Running', label: 'Ready on Server c-1', short: 'Ready', attention: undefined });
    expect(s.capacity?.name).toBe('c-1');
    expect(s.allocation?.metadata.name).toBe('alloc-c-1');
    // Plain names first, then the condition as Fleet wrote it.
    expect(s.conditions).toEqual(['Bound to a server: True · MachineAllocationActive', 'Ready: True · Handoff']);
  });

  it('reads an allocation-only binding as in use, and an unready one as preparing', () => {
    const bound = [c('Bound', 'True', 'MachineAllocationActive')];
    expect(state(machine([...bound, c('Ready', 'False', 'AllocationOnly')]), { allocations: [allocation()] })).toMatchObject({ kind: 'Bound', label: 'Allocated, not provisioned on c-1', short: 'Allocated, not provisioned' });
    expect(state(machine([...bound, c('Ready', 'False', 'InstallPending')]), { allocations: [allocation()] })).toMatchObject({ kind: 'Preparing', label: 'Preparing on c-1', attention: 'unavailable' });
    expect(state(machine(waiting), { allocations: [allocation()] })).toMatchObject({ kind: 'Preparing', label: 'Binding to c-1', short: 'Binding' });
    expect(state(machine(waiting))).toMatchObject({ short: 'Waiting for capacity · 0 free of 1' });
  });

  it('reads a Machine whose server the provider took back as Taken back, with Fleet\'s message and no step to bind it again', () => {
    const taking = "The provider is taking this Machine's server back because its reservation was removed; this Machine will not be bound again.";
    const reclaimed = [c('Accepted', 'True', 'MachineAccepted'), c('Bound', 'False', 'ReclaimedByProvider', taking), c('Ready', 'False', 'ReclaimedByProvider', taking)];
    // While the release runs its allocation is still there: the state stays Taken back, never Binding.
    const s = state(machine(reclaimed), { allocations: [allocation({ phase: 'Releasing' })] });
    expect(s).toMatchObject({ kind: 'Reclaimed', label: 'Taken back', short: 'Taken back', attention: undefined, reason: taking });
    expect(s.next).toBeUndefined();
    // Once released, with a server reserved for the project and no allocation, it does not read as waiting either.
    const done = state(machine([c('Bound', 'False', 'ReclaimedByProvider'), c('Ready', 'False', 'ReclaimedByProvider')]), { capacities: [capacity('c-1', 'True', { reservedFor: PROJECT })] });
    expect(done).toMatchObject({ kind: 'Reclaimed', reason: "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again." });
    expect(done.next).toBeUndefined();
    expect(isReclaimed(machine(reclaimed))).toBe(true);
    expect(isReclaimed(machine(waiting))).toBe(false);
    // Accepted, with only the reason on Bound and an Unknown status: still taken back, never Waiting for capacity.
    const unknown = state(machine([c('Accepted', 'True', 'MachineAccepted'), c('Bound', 'Unknown', 'ReclaimedByProvider')]), { capacities: [capacity('c-1', 'True', { reservedFor: PROJECT })] });
    expect(unknown).toMatchObject({ kind: 'Reclaimed', label: 'Taken back' });
    expect(unknown.label).not.toMatch(/Waiting/);
    // Recovered by staff, without a message: the same state, and its own reason.
    const recovered = machine([c('Accepted', 'True', 'MachineAccepted'), c('Bound', 'False', 'RecoveredByStaff'), c('Ready', 'False', 'RecoveredByStaff')]);
    expect(state(recovered)).toMatchObject({ kind: 'Reclaimed', label: 'Taken back', reason: "Staff recovered this Machine's server; this Machine will not be bound again." });
    expect(isReclaimed(recovered)).toBe(true);
    // Bound again: a stale Ready that still says ReclaimedByProvider does not mask it.
    const again = machine([c('Accepted', 'True', 'MachineAccepted'), c('Bound', 'True', 'MachineAllocationActive'), c('Ready', 'False', 'ReclaimedByProvider', taking)]);
    expect(isReclaimed(again)).toBe(false);
    expect(state(again, { allocations: [allocation({ phase: 'Active' })] }).kind).not.toBe('Reclaimed');
  });

  it('reads a deleted Machine as releasing, before anything else', () => {
    expect(state(machine([c('Ready', 'True')], { deleting: true }), { allocations: [allocation()] })).toMatchObject({ kind: 'Releasing', label: 'Releasing c-1' });
  });

  it('says when the release of a deleted Machine has stopped, not once its allocation is over', () => {
    const deleted = machine([c('Ready', 'True')], { deleting: true });
    const reason = (phase: string, stopped: boolean) => state(deleted, { allocations: [allocation({ phase })], releaseStopped: () => stopped }).reason;
    expect(reason('Releasing', true)).toBe('Deleted, but the release of its server has stopped. The server stays held.');
    expect(reason('Releasing', false)).toBe('Deleted; Fleet is releasing and wiping its server.');
    expect(reason('Released', true)).toBe('Deleted; Fleet is releasing and wiping its server.');
  });

  it('reads a deleted Machine whose release Fleet could not prove as release not confirmed', () => {
    const unproven = machine([c('Bound', 'True', 'MachineAllocationActive'), c('Ready', 'False', 'ReleaseUnproven')], { deleting: true });
    expect(state(unproven, { allocations: [allocation({ phase: 'Releasing' })] })).toMatchObject({ kind: 'ReleaseUnproven', short: 'Release not confirmed', attention: 'conflict', label: 'Release not confirmed on c-1' });
    // The next step opens the server: its pool here, its Device page when it is in the inventory.
    expect(state(unproven, { allocations: [allocation({ phase: 'Releasing' })] }).next).toEqual({ text: 'Open c-1', to: 'capacity', pool: 'pool-a' });
    const inInventory = { ...allocation({ phase: 'Releasing' }), spec: { ...allocation().spec, machineCapacityRef: { namespace: 'default', name: 'c-1' } } };
    expect(state(unproven, { allocations: [inInventory] }).next).toEqual({ text: 'Open c-1', to: 'device', name: 'dev-c-1' });
  });

  it("counts only servers in the Machine's Location, and says Fleet's sentence, which names the Location, verbatim", () => {
    const said = 'No matching server is currently available in Location "loc".';
    const elsewhere = [capacity('c-1', 'True', { location: 'other-loc' }), capacity('c-2', 'True', { location: undefined })];
    const s = state(machine([c('Accepted', 'True', 'MachineAccepted'), c('Bound', 'False', 'InsufficientCapacity', said)]), { capacities: elsewhere });
    expect(s).toMatchObject({ kind: 'Waiting', label: 'Waiting for capacity · 0 free of 2', reason: said });
    // Without a message the UI's own words stand.
    expect(state(machine([c('Bound', 'False', 'InsufficientCapacity')]), { capacities: elsewhere }).reason).toBe('No free server fits the request.');
  });

  it('counts free capacity in the offering pool as this project may use it', () => {
    const capacities = [
      capacity('c-1', 'False'),
      capacity('c-2', 'True', { reservedFor: 'another-project' }),
      capacity('c-3', 'True', { reservedFor: PROJECT }),
      capacity('c-4', 'True', { pool: 'pool-b' }),
      capacity('c-5', 'True', { namespace: 'other' }),
    ];
    const s = state(machine(waiting), { capacities });
    expect(s).toMatchObject({ kind: 'Waiting', label: 'Waiting for capacity · 1 free · 1 reserved of 3', attention: 'unavailable', pool: { free: 1, reserved: 1, total: 3 } });
    expect(s.next).toBeUndefined();
    const none = state(machine(waiting), { capacities: capacities.slice(0, 2) });
    expect(none).toMatchObject({ label: 'Waiting for capacity · 0 free · 1 reserved of 2', next: { text: 'See servers in pool-a', to: 'capacity', pool: 'pool-a' } });
    expect(none.reason).toBe('Every otherwise free server in pool-a is reserved for another project.');
    // An empty pool outside the inventory namespace still leads to the servers not registered as capacity.
    expect(state(machine(waiting), { capacities: [] })).toMatchObject({ label: 'Waiting for capacity · no servers in pool', next: { text: 'Unregistered servers', to: 'register' } });
    expect(state(machine(waiting), { capacities: [], offerings: [offering({ capacityNamespace: 'default' })] }).next).toEqual({ text: 'Register a server', to: 'register' });
  });

  it('does not count a free server whose hardware does not fit the profile', () => {
    const profiles = [{ name: 'gp', cpu: '', memory: '', disks: 0, interfaces: 0, spec: { cpu: { architecture: 'amd64', cores: 64 }, memory: { capacity: '512Gi' } } }];
    const small = capacity('c-2', 'True', { hardware: { cpu: { architecture: 'amd64', cores: 24 }, memory: { capacity: '128Gi' } } });
    expect(state(machine(waiting), { capacities: [small], profiles }).pool).toEqual({ total: 1, free: 0, reserved: 0, unknown: 0 });
    expect(state(machine(waiting), { capacities: [small] }).pool).toEqual({ total: 1, free: 1, reserved: 0, unknown: 0 });
  });

  it('counts only the servers the offering selector selects, beyond the pool label, as Offerings does', () => {
    const narrow = offering({ selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'pool-a' }, matchExpressions: [{ key: 'rack', operator: 'In', values: ['r1'] }] } });
    const inRack = capacity('c-1', 'True', { labels: { 'fleet.datumapis.com/capacity-pool': 'pool-a', rack: 'r1' } });
    const elsewhere = capacity('c-2', 'True', { labels: { 'fleet.datumapis.com/capacity-pool': 'pool-a', rack: 'r2' } });
    expect(poolFor(narrow, [inRack, elsewhere], PROJECT)).toEqual({ total: 1, free: 1, reserved: 0, unknown: 0 });
    expect(poolFor(narrow, [inRack, elsewhere], PROJECT)).toEqual(offeringPoolCounts(narrow, [inRack, elsewhere], { project: PROJECT }));
    expect(state(machine(waiting), { offerings: [narrow], capacities: [elsewhere] }).label).toBe('Waiting for capacity · no servers in pool');
  });

  it('never counts a server free while its allocation binding is unknown, and says why', () => {
    const unread = withBinding(capacity('c-1', 'True'), undefined);
    const s = state(machine(waiting), { capacities: [unread], bindingError: 'Permission denied (403)' });
    expect(s).toMatchObject({ kind: 'Waiting', label: 'Waiting for capacity · ? free of 1', pool: { free: 0, unknown: 1 } });
    expect(s.reason).toBe('Free servers in pool-a cannot be counted: allocations could not be read (Permission denied (403)).');
    expect(s.next).toBeUndefined();
  });

  it('counts a server named by a Pending allocation as taken, as the Servers page shows it Allocating', () => {
    const pending = { ...allocation({ phase: '', machine: 'other', capacity: 'c-1' }) };
    const bound = withBinding(capacity('c-1', 'True'), [pending]);
    expect(state(machine(waiting), { capacities: [bound] }).pool).toEqual({ total: 1, free: 0, reserved: 0, unknown: 0 });
  });

  it('treats an accepted Machine with no Bound reason yet as waiting', () => {
    expect(state(machine([c('Accepted', 'True')])).kind).toBe('Waiting');
  });

  it('names a class with no offering', () => {
    expect(state(machine(unpublished, { class: 'gone' }))).toMatchObject({ kind: 'OfferingNotFound', label: 'Offering not found', attention: 'conflict', next: { to: 'offerings' } });
  });

  it('names a project no assignment grants the offering to', () => {
    const elsewhere = assignment({ audience: { kind: 'project', project: 'another-project' } });
    const s = state(machine([c('Accepted', 'False', 'AccessNotGranted')]), { assignments: [elsewhere] });
    expect(s).toMatchObject({ kind: 'NoGrant', label: 'No access grant for this project', next: { text: 'Grant Standard', to: 'offerings' } });
  });

  it('counts an assignment to all consumer projects as a grant', () => {
    expect(state(machine(waiting), { assignments: [assignment({ audience: { kind: 'all' } })] }).kind).toBe('Waiting');
  });

  it('reads an offering as suspended only when every applicable assignment is', () => {
    const suspended = assignment({ state: 'Suspended' });
    expect(state(machine(unpublished), { assignments: [suspended] })).toMatchObject({ kind: 'Suspended', label: 'Offering suspended', next: { text: 'Resume Standard' } });
    const active = assignment({ name: 'all', audience: { kind: 'all' } });
    expect(state(machine(unpublished), { assignments: [suspended, active] }).kind).toBe('Blocked');
    // The Machine's own reason wins: one waiting for capacity passed the grant check.
    expect(state(machine(waiting), { assignments: [suspended] }).kind).toBe('Waiting');
  });

  it('names a profile the grant does not cover', () => {
    expect(state(machine(unpublished, { profile: 'big' })).kind).toBe('ProfileNotOffered');
    const selected = assignment({ profiles: { mode: 'Selected', profiles: ['other'] } });
    expect(state(machine(unpublished), { offerings: [offering({ allowedProfiles: ['gp', 'other'] })], assignments: [selected] })).toMatchObject({ kind: 'ProfileNotOffered', label: 'Hardware profile not in the offering' });
  });

  it('does not call a custom profile unoffered when the grant allows custom profiles', () => {
    const s = state(machine(unpublished, { profile: 'customer-own' }), { offerings: [offering({ customProfiles: true })] });
    expect(s.kind).toBe('Blocked');
    // Selected never grants custom profiles.
    const selected = assignment({ profiles: { mode: 'Selected', profiles: ['gp'] } });
    expect(state(machine(unpublished, { profile: 'customer-own' }), { offerings: [offering({ customProfiles: true })], assignments: [selected] }).kind).toBe('ProfileNotOffered');
  });

  it("shows the Machine's own reason when the provider side cannot be read", () => {
    const rejected = machine([c('Accepted', 'False', 'AccessNotGranted', 'not granted')]);
    expect(machineState({ machine: rejected, project: PROJECT })).toMatchObject({ kind: 'Rejected', label: 'Rejected · Not granted', attention: 'conflict', reason: 'No active access grant gives this project the offering or hardware profile.' });
    const pending = machine([c('Bound', 'False', 'MachineClassPending')]);
    expect(machineState({ machine: pending, project: PROJECT })).toMatchObject({ kind: 'Blocked', label: 'Offering not published yet' });
    expect(machineState({ machine: machine(waiting), project: PROJECT })).toMatchObject({ kind: 'Waiting', label: 'Waiting for capacity' });
  });

  it("shows the Machine's own reason when every provider check passes", () => {
    expect(state(machine([c('Accepted', 'False', 'PublicationDrift')]))).toMatchObject({ kind: 'Rejected', label: 'Rejected · Machine class out of date' });
    expect(state(machine([c('Bound', 'False', 'MachineProfilePending')]))).toMatchObject({ kind: 'Blocked', label: 'Hardware profile not published yet' });
  });

  it('guesses nothing from the provider side while its reads load', () => {
    const elsewhere = assignment({ audience: { kind: 'project', project: 'another-project' } });
    expect(state(machine([]), { assignments: [elsewhere], loading: true })).toMatchObject({ kind: 'Checking' });
    expect(state(machine([c('Accepted', 'False', 'AccessNotGranted')]), { assignments: [elsewhere], loading: true })).toMatchObject({ kind: 'Rejected', label: 'Rejected · Not granted' });
  });

  it('tells a profile that does not exist from one the offering does not grant', () => {
    const unresolved = machine([c('RequestResolved', 'False', 'ProfileNotFound')], { profile: 'big' });
    const profiles = [{ name: 'gp', cpu: '', memory: '', disks: 0, interfaces: 0, spec: { cpu: { architecture: 'amd64', cores: 1 }, memory: { capacity: '1Gi' } } }];
    expect(state(unresolved, { profiles })).toMatchObject({ kind: 'ProfileMissing', label: 'Hardware profile not found', next: { to: 'profiles' } });
    expect(state(unresolved, { profiles: [...profiles, { ...profiles[0], name: 'big' }] })).toMatchObject({ kind: 'ProfileNotOffered', next: { to: 'offerings', offering: 'standard' } });
    // Granted by the offering but deleted from the provider: it is not published.
    expect(state(machine([c('Accepted', 'False', 'AccessNotGranted')]), { profiles: [] })).toMatchObject({ kind: 'ProfileMissing' });
  });

  it('reads RequestResolved before the general reasons', () => {
    expect(state(machine([c('RequestResolved', 'False', 'ProfileInvalid'), c('Bound', 'False', 'InsufficientCapacity')]))).toMatchObject({ kind: 'Rejected', label: 'Rejected · Hardware profile invalid' });
  });

  it('skips an assignment Fleet reads as granting nothing', () => {
    expect(state(machine([]), { assignments: [assignment({ grantsNothing: true })] }).kind).toBe('NoGrant');
  });

  it('reads a Machine with no conditions as pending', () => {
    expect(state(machine([]))).toMatchObject({ kind: 'Pending', label: 'Pending', conditions: [] });
  });
});

describe('machineAllocation', () => {
  it('ignores released allocations and other projects, Machines and incarnations', () => {
    const m = machine([], { uid: 'uid-1' });
    expect(machineAllocation(m, PROJECT, [allocation({ phase: 'Released' })])).toBeUndefined();
    expect(machineAllocation(m, PROJECT, [allocation({ project: 'other' })])).toBeUndefined();
    expect(machineAllocation(m, PROJECT, [allocation({ machine: 'other' })])).toBeUndefined();
    expect(machineAllocation(m, PROJECT, [allocation({ uid: 'uid-0' })])).toBeUndefined();
    expect(machineAllocation(m, PROJECT, [allocation({ uid: 'uid-1' })])?.metadata.name).toBe('alloc-c-1');
  });

  it('names no allocation when more than one claims the Machine', () => {
    expect(machineAllocation(machine(), PROJECT, [allocation(), allocation({ capacity: 'c-2' })])).toBeUndefined();
  });
});

describe('grantFor', () => {
  it('adds Selected and AllSupported grants and skips suspended ones', () => {
    const o = offering({ allowedProfiles: ['gp', 'big'] });
    const grant = grantFor(o, [assignment({ profiles: { mode: 'Selected', profiles: ['big', 'gone'] } }), assignment({ name: 'b', state: 'Suspended' })], PROJECT);
    expect([...grant.profiles]).toEqual(['big']);
    expect(grantFor(o, [assignment({ audience: { kind: 'all' } })], PROJECT).profiles).toEqual(new Set(['gp', 'big']));
  });
});

describe('reasonWords', () => {
  it('splits a reason into words', () => {
    expect(reasonWords('MachineClassPending')).toBe('Machine class pending');
    expect(reasonWords('BMCUnavailable')).toBe('BMC unavailable');
  });
});

describe('the fixture Machines', () => {
  it('cover bound Machines, a release not confirmed, waiting, no grant, suspended and a missing profile', () => {
    const offerings = FIXTURE_OFFERINGS.map(toMachineOffering);
    const assignments = FIXTURE_ASSIGNMENTS.map(toOfferingAssignment);
    const capacities = [...FIXTURE_CAPACITIES, ...FIXTURE_INVENTORY_CAPACITIES].map(toMachineCapacity);
    const profiles = fixtureProfiles.list().map(toMachineProfile);
    const labels = FIXTURE_CONSUMER_PROJECTS.filter((p) => p !== 'example-project-delta').flatMap((project) =>
      fixtureProjectMachines(project).map((m) => `${m.metadata.name}: ${machineState({ machine: m, project, offerings, assignments, capacities, profiles, allocations: FIXTURE_ALLOCATIONS }).label}`)
    );
    expect(labels).toEqual([
      'web-01: Ready on example-srv-a01-01-install',
      'old-01: Release not confirmed on central1-baremetal-08',
      'batch-01: Waiting for capacity · no servers in pool',
      'reserved-02: Allocated, not provisioned on central1-baremetal-10',
      'reserved-05: Allocated, not provisioned on central1-baremetal-12',
      'app-01: Ready on central1-baremetal-02',
      'db-01: No access grant for this project',
      'cache-01: Hardware profile not found',
      'reserved-01: Allocated, not provisioned on central1-baremetal-09',
      'render-01: Offering suspended',
      'reserved-03: Taken back',
      'reserved-04: Taken back',
    ]);
    expect(() => fixtureProjectMachines('example-project-delta')).toThrow(/forbidden/);
  });
});

describe('reserved-only offerings', () => {
  const reservedOnly = offering({ name: 'standard', reservedOnly: true });
  const mine = capacity('c-1', 'True', { reservedFor: PROJECT });
  const theirs = capacity('c-2', 'True', { reservedFor: 'example-project-b' });
  const free = capacity('c-3', 'True');

  it('grants every profile to a project a server it selects is reserved for, with no assignment', () => {
    const grant = grantFor(reservedOnly, [], PROJECT, undefined, [mine, theirs, free]);
    expect([...grant.profiles]).toEqual(['gp']);
    expect(grant.reserved).toBe(true);
    expect(grant.by).toEqual([]);
    expect(grantFor(reservedOnly, [], PROJECT, undefined, [theirs, free]).reserved).toBe(false);
    expect(grantFor(reservedOnly, [], PROJECT, undefined, undefined).reserved).toBeUndefined();
    expect(grantFor(offering(), [], PROJECT, undefined, [mine])).not.toHaveProperty('reserved');
  });

  it('reads no missing grant for a Machine whose project holds the offering through a reservation', () => {
    const s = state(machine(unpublished), { offerings: [reservedOnly], assignments: [], capacities: [mine] });
    expect(s.kind).not.toBe('NoGrant');
    expect(s.kind).toBe('Blocked');
  });

  it('says no server is reserved for the project, and points to the pool, when it holds none', () => {
    const s = state(machine(unpublished), { offerings: [reservedOnly], assignments: [], capacities: [theirs, free] });
    expect(s).toMatchObject({ kind: 'NoGrant', label: 'No server reserved for this project', next: { to: 'capacity', pool: 'pool-a' } });
    expect(s.reason).toBe('Standard is sold only with a reservation, and this project has no reserved server in pool-a that it can use.');
  });

  it('guesses nothing while capacity is unread', () => {
    expect(state(machine(unpublished), { offerings: [reservedOnly], assignments: [], capacities: undefined }).kind).toBe('Blocked');
  });

  it('stands even when every assignment is suspended', () => {
    const s = state(machine(unpublished), { offerings: [reservedOnly], assignments: [assignment({ state: 'Suspended' })], capacities: [mine] });
    expect(s.kind).not.toBe('Suspended');
  });

  it("counts only the project's reserved servers while it waits", () => {
    const s = state(machine(waiting), { offerings: [reservedOnly], assignments: [], capacities: [mine, theirs, free] });
    expect(s.label).toBe('Waiting for capacity · 1 free of 1');
    const none = state(machine(waiting), { offerings: [reservedOnly], assignments: [], capacities: [theirs, free] });
    expect(none.label).toBe('Waiting for capacity · none reserved');
    expect(none.reason).toBe('No server in pool-a is reserved for this project.');
    expect(none.next).toEqual({ text: 'See servers in pool-a', to: 'capacity', pool: 'pool-a' });
  });
});
