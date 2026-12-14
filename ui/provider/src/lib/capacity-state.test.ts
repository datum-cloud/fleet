import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import { discoveryProblem } from './device-discovery';
import type { Device } from '../../../shared/fleet-api';
import { capacityRefusal, capacityState, KNOWN_CAPACITY_REASONS, type CapacityConditionInput, type CapacityStateInput } from './capacity-state';

const T = (reason: string): CapacityConditionInput => ({ state: 'True', reason });
const F = (reason: string, message?: string): CapacityConditionInput => ({ state: 'False', reason, message });
const READY = { allocationPolicy: 'Enabled', location: 'example-location', prepared: T('Commissioned'), healthy: T('EvidenceCurrent') };
const labels = (name: string) => ({ 'example-project': 'Example Org / Example Project' })[name] ?? name;

const state = (input: CapacityStateInput) => capacityState(input, { projectLabel: labels });

describe('capacityState', () => {
  it('reads a free server as available, with every condition in raw', () => {
    expect(state({ ...READY, available: T('Available') })).toEqual({
      key: 'available',
      label: 'Available',
      tone: 'positive',
      reason: 'Free for any project with an offering for its pool.',
      raw: 'Prepared True (Commissioned) · Healthy True (EvidenceCurrent) · Available True (Available)',
    });
  });

  it('reads a free server with no Location as No Location, never available, and refuses it as Fleet does', () => {
    const unplaced = { ...READY, location: undefined, available: T('Available') };
    expect(state(unplaced)).toMatchObject({ key: 'no-location', label: 'Needs location', tone: 'attention', reason: 'It has no Location, so no Machine can be given it.' });
    // Reserved, it is still given to nobody.
    expect(state({ ...unplaced, reservedFor: 'example-project' }).key).toBe('no-location');
    // A server switched off for allocation says so first.
    expect(state({ ...unplaced, allocationPolicy: 'Disabled' }).key).toBe('disabled');
    expect(capacityRefusal(unplaced)).toBe('location');
    expect(capacityRefusal({ ...READY, available: T('Available') }, { location: 'example-location-2' })).toBe('location');
    expect(capacityRefusal({ ...READY, available: T('Available') }, { location: 'example-location' })).toBeUndefined();
  });

  it('reads a reserved free server as reserved for its project, by label', () => {
    expect(state({ ...READY, reservedFor: 'example-project', available: T('Available') })).toMatchObject({
      key: 'reserved', label: 'Reserved', tone: 'neutral', reason: 'Only Example Org / Example Project can use this server.',
    });
    // Without a label function the project keeps its resource name.
    expect(capacityState({ ...READY, reservedFor: 'example-project', available: T('Available') }).reason).toBe('Only example-project can use this server.');
    // Another kind of consumer is named by kind, never mistaken for a project of the same name.
    expect(state({ ...READY, reservedForRef: { kind: 'Namespace', name: 'example-project' }, available: T('Available') }).reason).toBe('Only Namespace example-project can use this server.');
  });

  it('reads a server held by a Machine as in use, never as a warning', () => {
    const view = state({ ...READY, available: F('Held', 'the holder is Allocation'), machine: 'example-db', machinePhase: 'Active', machineProject: 'example-project' });
    expect(view).toMatchObject({ key: 'in-use', label: 'In use', tone: 'neutral', reason: 'Used by example-db in Example Org / Example Project.' });
    expect(view.next).toBeUndefined();
  });

  it('reads each allocation phase as its own state: only Active is in use', () => {
    const bound = { ...READY, available: F('Held', 'the holder is Allocation'), machine: 'example-db', machineProject: 'example-project' };
    expect(state({ ...bound, machinePhase: 'Pending' })).toMatchObject({ key: 'busy', label: 'Allocating', reason: 'Being allocated to example-db in Example Org / Example Project.' });
    expect(state({ ...bound, machinePhase: 'Releasing', available: F('Held', 'the holder is Release') })).toMatchObject({ key: 'releasing', label: 'Releasing', reason: 'Being wiped after example-db in Example Org / Example Project was deleted.' });
    expect(state(bound)).toMatchObject({ key: 'unknown' });
  });

  it('says in one line when the server is being taken back from its Machine, or taking it back was refused', () => {
    const bound = { ...READY, available: F('Held', 'the holder is Allocation'), machine: 'example-db', machineProject: 'example-project' };
    expect(state({ ...bound, machinePhase: 'Active', machineReclaim: 'releasing' })).toMatchObject({ key: 'releasing', label: 'Releasing', reason: 'Being taken back from example-db in Example Org / Example Project because its reservation was removed.' });
    expect(state({ ...bound, machinePhase: 'Releasing', machineReclaim: 'releasing' })).toMatchObject({ key: 'releasing', reason: 'Being taken back from example-db in Example Org / Example Project because its reservation was removed.' });
    // Refused: the allocation stays Active, so the server stays in use, with a warning mark and the refusal.
    const refused = state({ ...bound, machinePhase: 'Active', machineReclaim: 'refused' });
    expect(refused).toMatchObject({ key: 'in-use', label: 'In use', tone: 'neutral', warning: true, reason: 'Used by example-db in Example Org / Example Project. Taking it back was refused: Fleet cannot show that nothing ran on it.' });
    expect(state({ ...bound, machinePhase: 'Active' }).warning).toBeUndefined();
  });

  it('keeps a held server in use when its evidence is stale, and says what to do', () => {
    // The combination reviewers saw: Healthy False with Available Held.
    const view = state({ allocationPolicy: 'Enabled', prepared: T('Commissioned'), healthy: F('DiscoveryNotCurrent'), available: F('Held', 'the holder is Allocation'), machine: 'example-db', machinePhase: 'Active', machineProject: 'example-project' });
    expect(view).toMatchObject({
      key: 'in-use', tone: 'neutral', next: 'Retry discovery',
      reason: 'Used by example-db in Example Org / Example Project; Fleet has no current hardware read from its management controller.',
      raw: 'Prepared True (Commissioned) · Healthy False (DiscoveryNotCurrent) · Available False (Held)',
    });
  });

  it('reads an allocation hold without a known Machine as in use', () => {
    expect(state({ ...READY, available: F('Held', 'the holder is Allocation') })).toMatchObject({ key: 'in-use', reason: 'Allocated to a Machine.' });
    expect(state({ ...READY, available: F('Held', 'the holder is Allocation'), bindingUnknown: true })).toMatchObject({ key: 'in-use', reason: 'Allocated to a Machine; allocations could not be read.' });
  });

  it.each([
    ['Release', 'releasing', 'Releasing'],
    ['Service', 'busy', 'In service'],
    ['None', 'busy', 'Busy'],
    ['Retired', 'retired', 'Retired'],
    ['Somethingelse', 'busy', 'Busy'],
  ])('reads other holders by what holds the server: %s', (holder, key, label) => {
    expect(state({ ...READY, available: F('Held', `the holder is ${holder}`) })).toMatchObject({ key, label, tone: 'neutral' });
  });

  it.each([
    ['DeviceUnidentified', 'not-ready', 'Record its serial number and system UUID'],
    ['DeviceReplaced', 'not-ready', 'Register the new Device'],
    ['NotCommissioned', 'not-ready', 'Qualify the server'],
    ['CommissioningFailed', 'unhealthy', 'Check the qualification result, then qualify again'],
    ['NoCurrentPlan', 'not-ready', 'Approve a qualification plan for it'],
    ['PlanAmbiguous', 'not-ready', 'Leave one plan that applies'],
    ['PlanChanged', 'not-ready', 'Qualify the server again'],
  ])('explains Prepared False (%s) with a next step', (reason, key, next) => {
    const view = state({ allocationPolicy: 'Disabled', prepared: F(reason), healthy: F('NotPrepared'), available: F('NotHealthy') });
    expect(view).toMatchObject({ key, next });
    expect(view.reason).toMatch(/^[A-Z].*\.$/);
    expect(view.reason).not.toMatch(/Prepared|NotPrepared|NotHealthy/);
  });

  it.each([
    ['DiscoveryNotCurrent', 'Retry discovery'],
    ['IdentityChanged', 'Check the hardware, then qualify again'],
  ])('reads Healthy False (%s) as unhealthy in red', (reason, next) => {
    expect(state({ ...READY, healthy: F(reason), available: F('NotHealthy') })).toMatchObject({ key: 'unhealthy', label: 'Unhealthy', tone: 'fault', next });
  });

  it.each([
    ['CustodyMissing', 'not-ready', 'Not ready', undefined],
    ['AllocationDisabled', 'disabled', 'Not for sale', 'Put up for sale'],
    ['DeviceNotActive', 'retired', 'Not active', undefined],
    ['IdentityConflict', 'not-ready', 'Duplicate', 'Resolve the duplicate Device'],
    ['CleaningPolicyUnresolved', 'not-ready', 'Not ready', 'Set a cleaning policy that exists'],
  ])('explains Available False (%s)', (reason, key, label, next) => {
    const view = state({ ...READY, available: F(reason) });
    expect(view).toMatchObject({ key, label });
    expect(view.next).toBe(next);
  });

  it('reads an unchecked cleaning policy as unknown, not free', () => {
    expect(state({ ...READY, available: { state: 'Unknown', reason: 'CleaningPolicyUnknown' } })).toMatchObject({ key: 'unknown', tone: 'attention', reason: 'Its cleaning policy could not be checked.' });
  });

  it('never reads unreported or partly reported conditions as available', () => {
    expect(state({ allocationPolicy: 'Disabled' })).toMatchObject({ key: 'unknown', reason: 'Fleet has not checked this server yet.', raw: 'Prepared Unknown · Healthy Unknown · Available Unknown' });
    expect(state({ ...READY, healthy: { state: 'Unknown' }, available: T('Available') })).toMatchObject({ key: 'unknown' });
    expect(state({ ...READY, available: { state: 'Unknown' } })).toMatchObject({ key: 'unknown' });
  });

  it('keeps an attached server\'s state and marks a contested slot with Fleet\'s message', () => {
    const message = 'Device server-2 is also recorded at the slot.';
    const free = { ...READY, available: T('Available') };
    expect(state({ ...free, delivered: T('Attached') })).not.toHaveProperty('warning');
    expect(state({ ...free, delivered: { state: 'True', reason: 'SlotContested', message } })).toMatchObject({ key: 'available', reason: `Free for any project with an offering for its pool. ${message}`, warning: true });
  });

  it('reads Available True on Disabled capacity as disabled', () => {
    expect(state({ ...READY, allocationPolicy: 'Disabled', available: T('Available') })).toMatchObject({ key: 'disabled' });
  });

  it('names a reason it has no wording for rather than hiding it', () => {
    expect(state({ ...READY, available: F('SomethingNew') }).reason).toBe('Fleet reports the server cannot be allocated (SomethingNew).');
    expect(state({ ...READY, healthy: F('SomethingNew') }).reason).toBe('Fleet reports the server is unhealthy (SomethingNew).');
    expect(state({ prepared: F('SomethingNew') }).reason).toBe('Fleet reports the server is not prepared (SomethingNew).');
  });

  it('has wording for every reason the capacity projector writes', () => {
    // Read the Go source so a new reason fails here until it has words.
    const source = readFileSync('../../internal/custody/capacity.go', 'utf8');
    const written = [...source.matchAll(/\b(?:no|condition)\(Condition(Prepared|Healthy|Available),\s*(?:metav1\.Condition\w+,\s*)?(?:"(\w+)"|Reason(\w+))/g)]
      .map(([, type, literal, constant]) => [type, literal ?? constant] as const);
    expect(written.length).toBeGreaterThan(20);
    for (const [type, reason] of written) {
      expect(KNOWN_CAPACITY_REASONS[type as keyof typeof KNOWN_CAPACITY_REASONS], `${type} ${reason}`).toContain(reason);
    }
  });

  it('names a failed discovery in the Device page\'s own words', () => {
    const device = { status: { conditions: [
      { type: 'Reachable', status: 'True', reason: 'ServiceRootRead' },
      { type: 'Authenticated', status: 'False', reason: 'PinNotApproved' },
    ] } } as unknown as Device;
    const cause = discoveryProblem(device);
    const view = capacityState({ ...READY, healthy: F('DiscoveryNotCurrent'), available: F('NotHealthy') }, { discovery: cause });
    expect(view).toMatchObject({ key: 'unhealthy', reason: "The management controller's TLS key has not been approved.", next: 'Approve the BMC key' });
    expect(view.reason).toBe(cause?.reason);
  });
});

describe('capacityRefusal', () => {
  const free = { ...READY, available: T('Available') };
  it('never reads a server free while its allocations are unknown', () => {
    expect(capacityRefusal(free)).toBeUndefined();
    expect(capacityRefusal({ ...free, bindingUnknown: true })).toBe('binding-unknown');
    expect(capacityRefusal({ ...free, bindingUnknown: true }, { project: 'example-project' })).toBe('binding-unknown');
  });

  it('gives a known refusal before the unknown binding', () => {
    expect(capacityRefusal({ ...free, bindingUnknown: true, reservedFor: 'example-project' })).toBe('reserved');
    expect(capacityRefusal({ ...free, bindingUnknown: true }, { fits: false })).toBe('profile');
    expect(capacityRefusal({ ...READY, available: F('NotHealthy'), bindingUnknown: true })).toBe('not-available');
  });
});

describe('a planned capacity', () => {
  const PLANNED: CapacityStateInput = { planned: true, allocationPolicy: 'Disabled', location: 'example-location' };

  it('reads its Delivered condition, never its other conditions, and is never for sale', () => {
    expect(state({ ...PLANNED, delivered: F('AwaitingDelivery') })).toMatchObject({ key: 'awaiting-delivery', label: 'Awaiting delivery', tone: 'neutral', raw: 'Delivered False (AwaitingDelivery)' });
    expect(state({ ...PLANNED, delivered: F('Arrived') })).toMatchObject({ key: 'arrived', label: 'Arrived', tone: 'attention', next: 'Attach server' });
    expect(state({ ...PLANNED, delivered: F('Mismatch', 'two candidate Devices are recorded at the slot') })).toMatchObject({ key: 'mismatch', label: 'Mismatch', tone: 'fault', reason: 'two candidate Devices are recorded at the slot' });
    // Unknown, or a Delivered True that has not caught up with the spec, never reads as arrived.
    expect(state(PLANNED)).toMatchObject({ key: 'unknown', reason: 'Fleet has not reported whether its server arrived.' });
    expect(state({ ...PLANNED, delivered: T('Attached') }).key).toBe('unknown');
    // A missing slot is its own unknown, with the condition's message.
    const missing = state({ ...PLANNED, delivered: { state: 'Unknown', reason: 'DeviceClaimMissing', message: 'DeviceClaim slot-example does not exist.' } });
    expect(missing).toMatchObject({ key: 'unknown', label: 'Slot missing', tone: 'fault', reason: 'DeviceClaim slot-example does not exist.' });
    expect(state({ ...PLANNED, delivered: { state: 'Unknown', reason: 'InventoryUnreadable', message: 'The Devices recorded at the slot could not be read.' } })).toMatchObject({ key: 'unknown', label: 'Unknown' });
    // Even with every other condition claiming it is ready, it is not supply.
    const claimed = { ...PLANNED, ...READY, allocationPolicy: 'Enabled', available: T('Available'), delivered: F('AwaitingDelivery') };
    expect(state(claimed).key).toBe('awaiting-delivery');
    expect(capacityRefusal(claimed)).toBe('disabled');
    for (const reason of ['AwaitingDelivery', 'Arrived', 'Mismatch']) expect(state({ ...PLANNED, delivered: F(reason) }).next).not.toBe('Put up for sale');
  });
});
