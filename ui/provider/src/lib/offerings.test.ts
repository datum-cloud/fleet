import { FIXTURE_ASSIGNMENTS, FIXTURE_OFFERINGS } from './fixtures';
import {
  ALL_CONSUMERS,
  accessLabel,
  assignmentName,
  assignmentStatus,
  audienceFromValue,
  audienceLabel,
  audienceValue,
  offeringPatch,
  offeringProfilesLabel,
  profileRestrictionLabel,
  profilesPatch,
  restriction,
  sortAssignments,
  statePatch,
  toRawAssignment,
  toRawMachineOffering,
} from './offerings';
import { toMachineOffering, toOfferingAssignment, type OfferingAssignment } from '../types';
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
    expect(accessLabel({ powerControl: true, consoleModes: [] })).toBe('Power');
    expect(accessLabel({ powerControl: true, consoleModes: ['serial'] })).toBe('Power · Console: serial');
    expect(accessLabel({ powerControl: false, consoleModes: [] })).toBe('—');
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
  it('reads a delivered assignment as Published with its counts', () => {
    expect(assignmentStatus(assignment())).toEqual({
      type: 'success',
      label: 'Published · 3/3',
      reason: 'Every eligible project holds the granted class and profiles.',
    });
  });

  it('never reads unreported status as delivered', () => {
    const status = assignmentStatus(
      assignment({ observedGeneration: undefined, delivery: undefined, accepted: { state: 'Unknown' }, revoked: { state: 'Unknown' }, published: { state: 'Unknown' } })
    );
    expect(status).toMatchObject({ type: 'muted', label: 'Not evaluated' });
  });

  it('marks status from an earlier generation as updating', () => {
    expect(assignmentStatus(assignment({ generation: 2, observedGeneration: 1 }))).toMatchObject({ type: 'muted', label: 'Updating' });
  });

  it('puts a rejection first, with its message as the reason', () => {
    const status = assignmentStatus(
      assignment({ accepted: { state: 'False', reason: 'ProfileNotOffered', message: 'The offering does not support: large.' }, published: { state: 'False', reason: 'PublicationPending' } })
    );
    expect(status).toEqual({ type: 'danger', label: 'Rejected', reason: 'The offering does not support: large.' });
  });

  it('reads a suspended assignment as quietly revoked, and any other revocation as a warning', () => {
    const suspended = assignmentStatus(assignment({ state: 'Suspended', revoked: { state: 'True', reason: 'Suspended', message: 'The assignment is suspended.' } }));
    expect(suspended).toEqual({ type: 'muted', label: 'Revoked', reason: 'The assignment is suspended.' });
    const empty = assignmentStatus(assignment({ revoked: { state: 'True', reason: 'NoPermittedProfiles' } }));
    expect(empty).toEqual({ type: 'warning', label: 'Revoked', reason: 'NoPermittedProfiles' });
  });

  it('tells pending, conflicting and audience-less delivery apart', () => {
    const published = (reason: string) => assignment({ delivery: { eligible: 3, published: 1 }, published: { state: 'False', reason, message: `${reason} message` } });
    expect(assignmentStatus(published('PublicationPending'))).toEqual({ type: 'warning', label: 'Pending · 1/3', reason: 'PublicationPending message' });
    expect(assignmentStatus(published('PublicationConflict'))).toEqual({ type: 'danger', label: 'Conflict · 1/3', reason: 'PublicationConflict message' });
    expect(assignmentStatus(published('NoEligibleProjects'))).toMatchObject({ type: 'muted', label: 'No projects' });
  });

  it('reads unknown delivery as Unknown', () => {
    expect(assignmentStatus(assignment({ published: { state: 'Unknown', reason: 'DeliveryUnknown', message: 'The catalog could not be read in: project-a.' } }))).toEqual({
      type: 'muted',
      label: 'Unknown',
      reason: 'The catalog could not be read in: project-a.',
    });
  });

  it('reads the fixture assignments', () => {
    expect(FIXTURE_ASSIGNMENTS.map((raw) => assignmentStatus(toOfferingAssignment(raw)).label)).toEqual(['Published · 2/2', 'Revoked', 'Published · 1/1', 'Revoked']);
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
