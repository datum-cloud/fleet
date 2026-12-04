import { describe, expect, it } from 'vitest';
import type { Condition } from '../../../shared/conditions';
import type { Machine as RawMachine } from '../../../shared/fleet-api';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_INVENTORY_CAPACITIES, FIXTURE_OFFERINGS } from './fixtures';
import { FIXTURE_ALLOCATIONS, FIXTURE_CONSUMER_PROJECTS, fixtureProjectMachines } from './machine-fixtures';
import { grantFor, machineAllocation, machineState, poolFor, reasonWords, type MachineStateInput } from './machine-state';
import type { AllocationRecord } from './reservation';
import { toMachineCapacity, toMachineOffering, toOfferingAssignment, type MachineCapacity, type MachineOffering, type OfferingAssignment } from '../types';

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
  name, namespace: 'ns', pool: 'pool-a', device: `dev-${name}`, allocationPolicy: 'Enabled',
  prepared: { state: 'True' }, healthy: { state: 'True' }, available: { state: available, reason: available === 'False' ? 'Allocated' : undefined }, ...over,
});

const allocation = (over: { phase?: string; machine?: string; project?: string; uid?: string; capacity?: string } = {}): AllocationRecord => ({
  metadata: { name: `alloc-${over.capacity ?? 'c-1'}`, labels: over.uid ? { 'fleet.datumapis.com/machine-uid': over.uid } : undefined },
  spec: {
    consumerRef: { kind: 'Project', name: over.project ?? PROJECT },
    machineCapacityRef: { namespace: 'ns', name: over.capacity ?? 'c-1' },
    deviceRef: { name: 'dev-c-1' },
    machineRef: { namespace: 'default', name: over.machine ?? 'm-1' },
  },
  status: { phase: over.phase ?? 'Active' },
});

const waiting = [c('Accepted', 'True', 'MachineAccepted'), c('Bound', 'False', 'InsufficientCapacity', 'No matching machine')];

function state(m: RawMachine, over: Partial<MachineStateInput> = {}) {
  return machineState({ machine: m, project: PROJECT, offerings: [offering()], assignments: [assignment()], capacities: [capacity('c-1', 'False')], allocations: [], ...over });
}

describe('machineState', () => {
  it('reads a ready Machine as running on its server, named by the caller', () => {
    const s = state(machine([c('Bound', 'True', 'MachineAllocationActive'), c('Ready', 'True', 'Handoff')]), {
      allocations: [allocation()],
      serverLabel: (cap) => `Server ${cap?.name}`,
    });
    expect(s).toMatchObject({ kind: 'Running', label: 'Running on Server c-1', short: 'Running', attention: undefined });
    expect(s.capacity?.name).toBe('c-1');
    expect(s.allocation?.metadata.name).toBe('alloc-c-1');
    expect(s.conditions).toEqual(['Bound True · MachineAllocationActive', 'Ready True · Handoff']);
  });

  it('reads an allocation-only binding as bound, and an unready one as preparing', () => {
    const bound = [c('Bound', 'True', 'MachineAllocationActive')];
    expect(state(machine([...bound, c('Ready', 'False', 'AllocationOnly')]), { allocations: [allocation()] })).toMatchObject({ kind: 'Bound', label: 'Bound to c-1' });
    expect(state(machine([...bound, c('Ready', 'False', 'InstallPending')]), { allocations: [allocation()] })).toMatchObject({ kind: 'Preparing', label: 'Preparing on c-1', attention: 'unavailable' });
    expect(state(machine(waiting), { allocations: [allocation()] })).toMatchObject({ kind: 'Preparing', label: 'Binding to c-1', short: 'Binding' });
    expect(state(machine(waiting))).toMatchObject({ short: 'Waiting for capacity · 0 of 1 free' });
  });

  it('reads a deleted Machine as releasing, before anything else', () => {
    expect(state(machine([c('Ready', 'True')], { deleting: true }), { allocations: [allocation()] })).toMatchObject({ kind: 'Releasing', label: 'Releasing c-1' });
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
    expect(s).toMatchObject({ kind: 'Waiting', label: 'Waiting for capacity · 1 of 3 free', attention: 'unavailable', pool: { free: 1, total: 3 } });
    expect(s.next).toBeUndefined();
    const none = state(machine(waiting), { capacities: capacities.slice(0, 2) });
    expect(none).toMatchObject({ label: 'Waiting for capacity · 0 of 2 free', next: { to: 'capacity', pool: 'pool-a' } });
    expect(state(machine(waiting), { capacities: [] }).label).toBe('Waiting for capacity · no servers in pool');
  });

  it('does not count a pool when the offering selects more than the pool label', () => {
    const narrow = offering({ selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'pool-a', rack: 'r1' } } });
    expect(state(machine(waiting), { offerings: [narrow] }).label).toBe('Waiting for capacity');
    expect(poolFor(narrow, [capacity('c-1', 'True')], PROJECT)).toBeUndefined();
  });

  it('treats an accepted Machine with no Bound reason yet as waiting', () => {
    expect(state(machine([c('Accepted', 'True')])).kind).toBe('Waiting');
  });

  it('names a class with no offering', () => {
    expect(state(machine(waiting, { class: 'gone' }))).toMatchObject({ kind: 'OfferingNotFound', label: 'Offering not found', attention: 'conflict', next: { to: 'offerings' } });
  });

  it('names a project no assignment grants the offering to', () => {
    const elsewhere = assignment({ audience: { kind: 'project', project: 'another-project' } });
    const s = state(machine([c('Accepted', 'False', 'AccessNotGranted')]), { assignments: [elsewhere] });
    expect(s).toMatchObject({ kind: 'NoGrant', label: 'No offering assigned to this project', next: { text: 'Assign Standard', to: 'offerings' } });
  });

  it('counts an assignment to all consumer projects as a grant', () => {
    expect(state(machine(waiting), { assignments: [assignment({ audience: { kind: 'all' } })] }).kind).toBe('Waiting');
  });

  it('reads an offering as suspended only when every applicable assignment is', () => {
    const suspended = assignment({ state: 'Suspended' });
    expect(state(machine(waiting), { assignments: [suspended] })).toMatchObject({ kind: 'Suspended', label: 'Offering suspended', next: { text: 'Resume Standard' } });
    const active = assignment({ name: 'all', audience: { kind: 'all' } });
    expect(state(machine(waiting), { assignments: [suspended, active] }).kind).toBe('Waiting');
  });

  it('names a profile the grant does not cover', () => {
    expect(state(machine(waiting, { profile: 'big' })).kind).toBe('ProfileNotOffered');
    const selected = assignment({ profiles: { mode: 'Selected', profiles: ['other'] } });
    expect(state(machine(waiting), { offerings: [offering({ allowedProfiles: ['gp', 'other'] })], assignments: [selected] })).toMatchObject({ kind: 'ProfileNotOffered', label: 'Profile not in the offering' });
  });

  it('does not call a custom profile unoffered when the grant allows custom profiles', () => {
    const s = state(machine(waiting, { profile: 'customer-own' }), { offerings: [offering({ customProfiles: true })] });
    expect(s.kind).toBe('Waiting');
    // Selected never grants custom profiles.
    const selected = assignment({ profiles: { mode: 'Selected', profiles: ['gp'] } });
    expect(state(machine(waiting, { profile: 'customer-own' }), { offerings: [offering({ customProfiles: true })], assignments: [selected] }).kind).toBe('ProfileNotOffered');
  });

  it("shows the Machine's own reason when the provider side cannot be read", () => {
    const rejected = machine([c('Accepted', 'False', 'AccessNotGranted', 'not granted')]);
    expect(machineState({ machine: rejected, project: PROJECT })).toMatchObject({ kind: 'Rejected', label: 'Access not granted', attention: 'conflict' });
    const pending = machine([c('Bound', 'False', 'MachineClassPending')]);
    expect(machineState({ machine: pending, project: PROJECT })).toMatchObject({ kind: 'Blocked', label: 'Machine class pending' });
    expect(machineState({ machine: machine(waiting), project: PROJECT })).toMatchObject({ kind: 'Waiting', label: 'Waiting for capacity' });
  });

  it("shows the Machine's own reason when every provider check passes", () => {
    expect(state(machine([c('Accepted', 'False', 'PublicationDrift')]))).toMatchObject({ kind: 'Rejected', label: 'Publication drift' });
    expect(state(machine([c('Bound', 'False', 'MachineProfilePending')]))).toMatchObject({ kind: 'Blocked', label: 'Machine profile pending' });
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
  it('cover bound Machines, waiting, no grant, suspended and an unknown profile', () => {
    const offerings = FIXTURE_OFFERINGS.map(toMachineOffering);
    const assignments = FIXTURE_ASSIGNMENTS.map(toOfferingAssignment);
    const capacities = [...FIXTURE_CAPACITIES, ...FIXTURE_INVENTORY_CAPACITIES].map(toMachineCapacity);
    const labels = FIXTURE_CONSUMER_PROJECTS.filter((p) => p !== 'example-project-delta').flatMap((project) =>
      fixtureProjectMachines(project).map((m) => `${m.metadata.name}: ${machineState({ machine: m, project, offerings, assignments, capacities, allocations: FIXTURE_ALLOCATIONS }).label}`)
    );
    expect(labels).toEqual([
      'web-01: Running on device-synthetic-example-srv-a01-01',
      'batch-01: Waiting for capacity · no servers in pool',
      'app-01: Running on central1-baremetal-02',
      'db-01: No offering assigned to this project',
      'cache-01: Profile not in the offering',
      'render-01: Offering suspended',
    ]);
    expect(() => fixtureProjectMachines('example-project-delta')).toThrow(/forbidden/);
  });
});
