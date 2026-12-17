import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_OFFERINGS } from './fixtures';
import {
  projectHasOfferingFor,
  ALL_CONSUMERS,
  accessLabel,
  assignmentName,
  assignmentStatus,
  audienceFromValue,
  audienceLabel,
  audienceValue,
  freeLabel,
  holdsByReservation,
  inOfferingPool,
  offeringPoolCounts,
  poolCounts,
  reservationHolders,
  offeringPatch,
  offeringProfilesLabel,
  profileRestrictionLabel,
  profilesPatch,
  restriction,
  sortAssignments,
  statePatch,
  toRawAssignment,
  toRawMachineOffering,
  unsupportedProfiles,
} from './offerings';
import { toMachineCapacity, toMachineOffering, toOfferingAssignment, type OfferingAssignment } from '../types';
import { describe, expect, it } from 'vitest';

const POOL = 'fleet.datumapis.com/capacity-pool';

function assignment(overrides: Partial<OfferingAssignment> = {}): OfferingAssignment {
  return {
    name: 'a',
    offering: 'standard-metal',
    audience: { kind: 'all' },
    profiles: { mode: 'AllSupported' },
    state: 'Active',
    generation: 1,
    observedGeneration: 1,
    delivery: { eligible: 3, published: 3 },
    accepted: { state: 'True', reason: 'Valid' },
    revoked: { state: 'False', reason: 'Active' },
    published: { state: 'True', reason: 'Published', message: 'Every eligible project holds the granted class and profiles.' },
    ...overrides,
  };
}

describe('labels', () => {
  const projectLabel = (name: string) => (name === 'project-a' ? 'Example Org / Edge' : name);

  it('names every consumer, or the project by its organization / project label', () => {
    expect(audienceLabel({ kind: 'all' }, projectLabel)).toBe('All consumer projects');
    expect(audienceLabel({ kind: 'project', project: 'project-a' }, projectLabel)).toBe('Example Org / Edge');
    expect(audienceLabel({ kind: 'project', project: 'project-b' }, projectLabel)).toBe('project-b');
  });

  it('round-trips the audience picker value', () => {
    expect(audienceValue({ kind: 'all' })).toBe(ALL_CONSUMERS);
    expect(audienceFromValue(ALL_CONSUMERS)).toEqual({ kind: 'all' });
    expect(audienceFromValue('project-a')).toEqual({ kind: 'project', project: 'project-a' });
  });

  it('summarizes a profile restriction as All or the selected names', () => {
    expect(profileRestrictionLabel({ mode: 'AllSupported' })).toBe('All');
    expect(profileRestrictionLabel({ mode: 'Selected', profiles: ['small', 'large'] })).toBe('small, large');
  });

  it("summarizes an offering's profiles and access", () => {
    expect(offeringProfilesLabel({ allowedProfiles: ['a', 'b'], customProfiles: false })).toBe('a, b');
    expect(offeringProfilesLabel({ allowedProfiles: [], customProfiles: true })).toBe('None + custom');
    expect(accessLabel({ powerControl: true, consoleModes: [] })).toBe('Power on/off');
    expect(accessLabel({ powerControl: true, consoleModes: ['serial'] })).toBe('Power on/off · serial console');
    // Nothing consumers may do reads as nothing, not a dash.
    expect(accessLabel({ powerControl: false, consoleModes: [] })).toBe('');
  });

  it('orders assignments by offering, all consumers first, then project label', () => {
    const rows = [
      assignment({ name: 'z', offering: 'b' }),
      assignment({ name: 'p2', audience: { kind: 'project', project: 'project-b' } }),
      assignment({ name: 'p1', audience: { kind: 'project', project: 'project-a' } }),
      assignment({ name: 'all' }),
    ];
    const offeringLabel = (name: string) => ({ 'standard-metal': 'A standard', b: 'B other' })[name] ?? name;
    expect(sortAssignments(rows, offeringLabel, projectLabel).map((a) => a.name)).toEqual(['all', 'p1', 'p2', 'z']);
  });
});

describe('assignmentStatus', () => {
  it('reads a delivered assignment as published to its projects, with the condition last', () => {
    expect(assignmentStatus(assignment())).toEqual({
      type: 'success',
      label: 'Published to 3 projects',
      reason: 'Live in 3 projects.',
      raw: 'Published True (Published)',
    });
    expect(assignmentStatus(assignment({ delivery: { eligible: 1, published: 1 } })).label).toBe('Published to 1 project');
    expect(assignmentStatus(assignment({ delivery: undefined })).label).toBe('Published');
  });

  it('never reads unreported status as delivered', () => {
    const status = assignmentStatus(
      assignment({ observedGeneration: undefined, delivery: undefined, accepted: { state: 'Unknown' }, revoked: { state: 'Unknown' }, published: { state: 'Unknown' } })
    );
    expect(status).toMatchObject({ type: 'muted', label: 'Not checked yet' });
  });

  it('marks status from an earlier generation as updating', () => {
    expect(assignmentStatus(assignment({ generation: 2, observedGeneration: 1 }))).toMatchObject({ type: 'muted', label: 'Updating' });
  });

  it.each([
    ['OfferingNotFound', 'Not published: offering missing'],
    ['InvalidMode', 'Not published: invalid profile choice'],
  ])('puts a rejection first, in words, with its message and condition (%s)', (reason, label) => {
    const status = assignmentStatus(
      assignment({ accepted: { state: 'False', reason, message: 'Fleet message.' }, published: { state: 'False', reason: 'PublicationPending' } })
    );
    expect(status).toEqual({ type: 'danger', label, reason: 'Fleet message.', raw: `Accepted False (${reason})` });
  });

  it('reads some unsupported profiles as published, with a warning naming them', () => {
    const status = assignmentStatus(
      assignment({ accepted: { state: 'False', reason: 'ProfileNotOffered', message: 'The offering does not support: gpu-8x, huge-1t. Those profiles grant nothing.' } })
    );
    expect(status).toMatchObject({ type: 'warning', label: 'Published to 3 projects', unsupported: ['gpu-8x', 'huge-1t'] });
    expect(status.reason).toMatch(/Not offered, so they grant nothing: gpu-8x, huge-1t\.$/);
    expect(status.raw).toContain('Accepted False (ProfileNotOffered)');
    expect(unsupportedProfiles('Something else.')).toEqual([]);
  });

  it('reads a suspended assignment as Suspended, and any other revocation as not published', () => {
    const suspended = assignmentStatus(assignment({ state: 'Suspended', revoked: { state: 'True', reason: 'Suspended', message: 'The assignment is suspended.' } }));
    expect(suspended).toEqual({ type: 'muted', label: 'Suspended', reason: 'No new Machines; running ones keep going.', raw: 'Revoked True (Suspended)' });
    const empty = assignmentStatus(assignment({ revoked: { state: 'True', reason: 'NoPermittedProfiles' } }));
    expect(empty).toEqual({ type: 'warning', label: 'Not published: no offered profiles', reason: 'NoPermittedProfiles', raw: 'Revoked True (NoPermittedProfiles)' });
  });

  it('tells pending, conflicting and audience-less delivery apart', () => {
    const published = (reason: string) => assignment({ delivery: { eligible: 3, published: 1 }, published: { state: 'False', reason, message: `${reason} message` } });
    expect(assignmentStatus(published('PublicationPending'))).toEqual({ type: 'warning', label: 'Publishing: 1 of 3 projects', reason: 'PublicationPending message', raw: 'Published False (PublicationPending)' });
    expect(assignmentStatus(published('PublicationConflict'))).toMatchObject({ type: 'danger', label: 'Not published: name conflict', reason: 'PublicationConflict message' });
    expect(assignmentStatus(published('NoEligibleProjects'))).toMatchObject({ type: 'muted', label: 'Not published: no consumer projects' });
    expect(assignmentStatus(published('SomethingNew'))).toMatchObject({ type: 'warning', label: 'Not published: SomethingNew' });
  });

  it('reads unknown delivery as Unknown', () => {
    expect(assignmentStatus(assignment({ published: { state: 'Unknown', reason: 'DeliveryUnknown', message: 'The catalog could not be read in: project-a.' } }))).toEqual({
      type: 'muted',
      label: 'Unknown',
      reason: 'The catalog could not be read in: project-a.',
      raw: 'Published Unknown (DeliveryUnknown)',
    });
  });

  it('reads the fixture assignments', () => {
    expect(FIXTURE_ASSIGNMENTS.map((raw) => assignmentStatus(toOfferingAssignment(raw)).label)).toEqual(['Published to 4 projects', 'Suspended', 'Published to 1 project', 'Suspended', 'Published to 4 projects']);
  });
});

describe('poolCounts', () => {
  it('counts the servers a request may take: free for anyone, and reserved for the project asking', () => {
    const capacities = FIXTURE_CAPACITIES.map(toMachineCapacity);
    const counts = poolCounts(capacities, 'fleet-provider', 'central-metal');
    // central1-baremetal-13 has no Location, so it is never free.
    expect(counts).toEqual({ total: 14, free: 2, reserved: 1, unknown: 0 });
    expect(freeLabel(counts)).toBe('2 free · 1 reserved of 14');
    expect(poolCounts(capacities, 'fleet-provider', 'central-metal', { project: 'example-project-bravo' })).toEqual({ total: 14, free: 3, reserved: 0, unknown: 0 });
    // A Machine's Location: only servers in it are free for it.
    expect(poolCounts(capacities, 'fleet-provider', 'central-metal', { location: 'example-location-2' })).toEqual({ total: 14, free: 1, reserved: 0, unknown: 0 });
    expect(freeLabel(poolCounts(capacities, 'fleet-provider', 'edge-metal'))).toBe('2 free · 1 reserved of 3');
    expect(freeLabel(poolCounts(capacities, 'other', 'central-metal'))).toBe('0 free of 0');
  });

  it('does not count a server whose hardware does not fit', () => {
    const capacities = FIXTURE_CAPACITIES.map(toMachineCapacity);
    expect(poolCounts(capacities, 'fleet-provider', 'central-metal', { fits: () => false })).toEqual({ total: 14, free: 0, reserved: 0, unknown: 0 });
  });
});

describe('assignment writes', () => {
  it('names an assignment from its offering and audience', () => {
    expect(assignmentName('standard-metal', { kind: 'all' })).toBe('standard-metal.all-consumers');
    expect(assignmentName('standard-metal', { kind: 'project', project: 'project-a' })).toBe('standard-metal.project.project-a');
  });

  it('grants every consumer all profiles by omitting the restriction', () => {
    expect(toRawAssignment('standard-metal', { kind: 'all' }, restriction('AllSupported', ['ignored']))).toEqual({
      metadata: { name: 'standard-metal.all-consumers' },
      spec: { machineOfferingRef: { name: 'standard-metal' }, audience: { entitledProjects: { enabled: true } }, state: 'Active' },
    });
  });

  it('grants one project the selected profiles, without duplicates', () => {
    expect(toRawAssignment('standard-metal', { kind: 'project', project: 'project-a' }, restriction('Selected', ['small', 'small', 'large']))).toEqual({
      metadata: { name: 'standard-metal.project.project-a' },
      spec: {
        machineOfferingRef: { name: 'standard-metal' },
        profiles: { mode: 'Selected', allowedProfiles: [{ name: 'small' }, { name: 'large' }] },
        audience: { projectRef: { name: 'project-a' } },
        state: 'Active',
      },
    });
  });

  it('patches only the profiles or the state', () => {
    expect(profilesPatch({ mode: 'AllSupported' })).toEqual({ spec: { profiles: null } });
    expect(profilesPatch({ mode: 'Selected', profiles: ['small'] })).toEqual({ spec: { profiles: { mode: 'Selected', allowedProfiles: [{ name: 'small' }] } } });
    expect(statePatch('Suspended')).toEqual({ spec: { state: 'Suspended' } });
  });
});

describe('offering writes', () => {
  it('creates an offering with named profiles, a display name and no console access', () => {
    expect(
      toRawMachineOffering({ name: 'c', displayName: ' Compute ', allowedProfiles: ['a', 'b'], capacity: 'default/pool', powerControl: false })
    ).toEqual({
      metadata: { name: 'c', annotations: { 'kubernetes.io/display-name': 'Compute' } },
      spec: {
        profilePolicy: { allowedProfiles: [{ name: 'a' }, { name: 'b' }], customProfiles: { enabled: false } },
        access: { consoleModes: [], powerControl: false },
        capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { [POOL]: 'pool' } } } },
      },
    });
    expect(toRawMachineOffering({ name: 'c', allowedProfiles: ['a'], capacity: 'default/pool' }).metadata).toEqual({ name: 'c' });
  });

  const offering = toMachineOffering(FIXTURE_OFFERINGS[0]);

  it('patches the edited fields at the version read, leaving capacity alone when the pool is unchanged', () => {
    expect(
      offeringPatch(offering, { displayName: 'Standard metal', allowedProfiles: ['general-purpose-24c-128g', 'b'], capacity: 'fleet-provider/central-metal', powerControl: false })
    ).toEqual({
      metadata: { resourceVersion: '1' },
      spec: {
        profilePolicy: { allowedProfiles: [{ name: 'general-purpose-24c-128g' }, { name: 'b' }] },
        access: { powerControl: false },
      },
    });
  });

  it('removes a cleared display name', () => {
    expect(offeringPatch(offering, { displayName: ' ', allowedProfiles: ['x'], capacity: 'fleet-provider/central-metal' }).metadata).toEqual({
      resourceVersion: '1',
      annotations: { 'kubernetes.io/display-name': null },
    });
  });

  it('replaces the whole selector with the new pool', () => {
    const wider = { ...offering, selector: { matchLabels: { [POOL]: 'central-metal', rack: 'a' }, matchExpressions: [{ key: 'gpu', operator: 'Exists' }] } };
    expect(offeringPatch(wider, { displayName: 'Standard metal', allowedProfiles: ['x'], capacity: 'edge/edge-metal' }).spec.capacity).toEqual({
      machineCapacities: { namespace: 'edge', selector: { matchLabels: { [POOL]: 'edge-metal', rack: null }, matchExpressions: null } },
    });
  });
});

describe('reserved-only offering writes', () => {
  const offering = toMachineOffering(FIXTURE_OFFERINGS[0]);

  it('creates a reserved-only offering when asked, and an ordinary one otherwise', () => {
    expect(toRawMachineOffering({ name: 'c', allowedProfiles: ['a'], capacity: 'default/pool', reservedOnly: true }).spec.capacity).toEqual({
      machineCapacities: { namespace: 'default', selector: { matchLabels: { [POOL]: 'pool' } } },
      reservedOnly: true,
    });
    expect(toRawMachineOffering({ name: 'c', allowedProfiles: ['a'], capacity: 'default/pool', reservedOnly: false }).spec.capacity).not.toHaveProperty('reservedOnly');
  });

  it('reads reservedOnly only when it is true', () => {
    expect(toMachineOffering(FIXTURE_OFFERINGS.find((o) => o.metadata.name === 'central-metal-reserved')!).reservedOnly).toBe(true);
    expect(offering.reservedOnly).toBeUndefined();
  });

  it('patches reservedOnly only when it changes, removing it when turned off, and keeps the selector', () => {
    const values = { displayName: 'Standard metal', allowedProfiles: ['x'], capacity: 'fleet-provider/central-metal' };
    expect(offeringPatch(offering, { ...values, reservedOnly: true }).spec.capacity).toEqual({ reservedOnly: true });
    expect(offeringPatch({ ...offering, reservedOnly: true }, { ...values, reservedOnly: false }).spec.capacity).toEqual({ reservedOnly: null });
    expect(offeringPatch({ ...offering, reservedOnly: true }, { ...values, reservedOnly: true }).spec).not.toHaveProperty('capacity');
    expect(offeringPatch(offering, { ...values, capacity: 'edge/edge-metal', reservedOnly: true }).spec.capacity).toEqual({
      machineCapacities: { namespace: 'edge', selector: { matchLabels: { [POOL]: 'edge-metal' }, matchExpressions: null } },
      reservedOnly: true,
    });
  });
});

describe('reserved-only grants and counts', () => {
  const capacities = FIXTURE_CAPACITIES.map(toMachineCapacity);
  const reserved = toMachineOffering(FIXTURE_OFFERINGS.find((o) => o.metadata.name === 'central-metal-reserved')!);
  const offerings = FIXTURE_OFFERINGS.map(toMachineOffering);
  const central04 = capacities.find((c) => c.name === 'central1-baremetal-04')!;
  const central01 = capacities.find((c) => c.name === 'central1-baremetal-01')!;

  it('grants a project a server reserved for it, with no assignment, and nothing else', () => {
    // Without the ordinary offering's assignment, only the reserved-only one sells central-metal.
    expect(projectHasOfferingFor(central04, 'example-project-bravo', offerings, [])).toBe(true);
    expect(projectHasOfferingFor(central04, 'example-project-alpha', offerings, [])).toBe(false);
    expect(projectHasOfferingFor(central01, 'example-project-bravo', offerings, [])).toBe(false);
    // An assignment of a reserved-only offering does not open an unreserved server.
    const assigned = [assignment({ offering: 'central-metal-reserved', audience: { kind: 'project', project: 'example-project-alpha' } })];
    expect(projectHasOfferingFor(central01, 'example-project-alpha', [reserved], assigned)).toBe(false);
  });

  it('says which projects hold it through reservations', () => {
    expect(reservationHolders(reserved, capacities)).toEqual([{ project: 'example-project-bravo', servers: 2 }]);
    expect(reservationHolders(offerings[0], capacities)).toEqual([]);
    expect(holdsByReservation(reserved, 'example-project-bravo', capacities)).toBe(true);
    expect(holdsByReservation(reserved, 'example-project-alpha', capacities)).toBe(false);
    expect(holdsByReservation(reserved, 'example-project-bravo', undefined)).toBeUndefined();
    expect(holdsByReservation(offerings[0], 'example-project-bravo', undefined)).toBe(false);
  });

  it('counts a reservation only on a server the project can use, as Fleet does', () => {
    const PROJECT = 'example-project-bravo';
    const mine = capacities.find((c) => c.reservedFor === PROJECT && c.allocationPolicy === 'Enabled' && inOfferingPool(c, reserved))!;
    const { machine: _machine, machineProject: _project, machineReservedOnly: _reservedOnly, machineOffering: _through, ...idle } = mine;
    const holds = (change: Partial<typeof mine>) => holdsByReservation(reserved, PROJECT, [{ ...idle, ...change }]);
    const off = { allocationPolicy: 'Disabled' };
    expect(holds({})).toBe(true);
    expect(holds(off)).toBe(false);
    expect(holds({ deleting: true })).toBe(false);
    expect(holds({ ...off, adopted: true })).toBe(true);
    expect(holds({ ...off, planned: true })).toBe(true);
    expect(holds({ ...off, expectedProfile: 'general-purpose-24c-128g' })).toBe(true);
    const bound = (name: string, through = reserved.name) => ({ ...off, machine: 'web-01', machineReservedOnly: true, machineProject: name, machineOffering: through });
    expect(holds(bound(PROJECT))).toBe(true);
    expect(holds(bound('example-project-alpha'))).toBe(false);
    expect(holds(bound(PROJECT, 'another-offering'))).toBe(false);
  });

  it("counts only the project's reserved servers as its pool, and none free without a project", () => {
    expect(freeLabel(offeringPoolCounts(reserved, capacities, { project: 'example-project-bravo' })!)).toBe('1 free of 2');
    expect(offeringPoolCounts(reserved, capacities, { project: 'example-project-alpha' })).toEqual({ total: 0, free: 0, reserved: 0, unknown: 0 });
    expect(offeringPoolCounts(reserved, capacities)).toEqual({ total: 2, free: 0, reserved: 1, unknown: 0 });
    expect(poolCounts(capacities, 'fleet-provider', 'central-metal', { reservedOnly: true, project: 'example-project-bravo' }).free).toBe(1);
  });
});

describe('projectHasOfferingFor', () => {
  const offerings = FIXTURE_OFFERINGS.map(toMachineOffering);
  const assignments = FIXTURE_ASSIGNMENTS.map(toOfferingAssignment);
  const central = { namespace: 'fleet-provider', pool: 'central-metal' };

  it('is true for a project an Active assignment of an offering for the pool covers', () => {
    expect(projectHasOfferingFor(central, 'example-project-alpha', offerings, assignments)).toBe(true);
    expect(projectHasOfferingFor({ namespace: 'default', pool: 'example-dc1-metal' }, 'example-project-charlie', offerings, assignments)).toBe(true);
  });

  it('is false when only a suspended assignment, or none, covers the pool', () => {
    const suspendedOnly = assignments.filter((a) => a.audience.kind === 'project');
    expect(projectHasOfferingFor(central, 'example-project-bravo', offerings, suspendedOnly)).toBe(false);
    expect(projectHasOfferingFor({ namespace: 'fleet-provider', pool: 'edge-metal' }, 'example-project-alpha', offerings, assignments)).toBe(false);
    expect(projectHasOfferingFor({ namespace: 'fleet-provider' }, 'example-project-alpha', offerings, assignments)).toBe(false);
  });

  it('is unknown while offerings or assignments are unread', () => {
    expect(projectHasOfferingFor(central, 'example-project-alpha', undefined, assignments)).toBeUndefined();
    expect(projectHasOfferingFor(central, 'example-project-alpha', offerings, undefined)).toBeUndefined();
  });
});
