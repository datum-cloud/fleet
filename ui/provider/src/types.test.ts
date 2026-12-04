import {
  capacityState,
  formatConstraint,
  selectsBeyondPool,
  toMachineCapacity,
  toMachineOffering,
  toMachineProfile,
  toOfferingAssignment,
  type RawMachineCapacity,
  type RawMachineOfferingAssignment,
  type RawMachineProfile,
} from './types';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from './lib/fixtures';
import { describe, expect, it } from 'vitest';

function bare(spec: Partial<RawMachineCapacity['spec']> = {}): RawMachineCapacity {
  return {
    metadata: { name: 'bare' },
    spec: {
      deviceRef: { name: 'device-1' },
      allocationPolicy: 'Disabled',
      cleaningPolicyRef: { name: 'wipe' },
      reclaimPolicy: 'Retain',
      ...spec,
    },
  };
}

describe('toMachineCapacity', () => {
  it('maps synthetic capacity written by the standalone runner', () => {
    expect(toMachineCapacity(FIXTURE_CAPACITIES[0])).toEqual({
      name: 'central1-baremetal-01',
      namespace: 'fleet-provider',
      device: 'synthetic-device-central-01',
      pool: 'central-metal',
      allocationPolicy: 'Enabled',
      cpu: '24 cores / 48 threads · amd64',
      memory: '128Gi',
      prepared: { state: 'True', reason: 'SyntheticEvidence' },
      healthy: { state: 'True', reason: 'SyntheticEvidence' },
      available: { state: 'True', reason: 'SyntheticEvidence' },
    });
  });

  it('treats absent conditions as Unknown', () => {
    const capacity = toMachineCapacity(bare());
    expect(capacity.prepared).toEqual({ state: 'Unknown', reason: undefined });
    expect(capacity.available.state).toBe('Unknown');
  });

  it('leaves unobserved hardware absent', () => {
    const capacity = toMachineCapacity(bare());
    expect(capacity.cpu).toBeUndefined();
    expect(capacity.memory).toBeUndefined();
  });

  it('keeps the backing Device reference', () => {
    expect(toMachineCapacity(bare()).device).toBe('device-1');
  });
});

describe('capacityState', () => {
  const conditions = (prepared: string, healthy: string, available: string, reason = 'Evidence') => [
    { type: 'Prepared', status: prepared, reason }, { type: 'Healthy', status: healthy, reason }, { type: 'Available', status: available, reason },
  ] as NonNullable<RawMachineCapacity['status']>['conditions'];
  const state = (allocationPolicy: 'Enabled' | 'Disabled', c?: ReturnType<typeof conditions>) =>
    capacityState(toMachineCapacity({ ...bare({ allocationPolicy }), status: c && { conditions: c } }));

  it('reads the fixture capacity as Available, Allocated and Disabled', () => {
    expect(FIXTURE_CAPACITIES.map((c) => capacityState(toMachineCapacity(c)))).toEqual(['Available', 'Allocated', 'Disabled']);
  });

  it('never reads unreported conditions as Available', () => {
    expect(state('Enabled')).toBe('Unknown');
    expect(state('Enabled', conditions('Unknown', 'True', 'True'))).toBe('Unknown');
    expect(state('Enabled', conditions('True', 'True', 'True'))).toBe('Available');
  });

  it('reads Healthy=False as Unhealthy even when Disabled', () => {
    expect(state('Disabled', conditions('True', 'False', 'False'))).toBe('Unhealthy');
    expect(state('Disabled')).toBe('Disabled');
  });

  it('tells Allocated apart from other unavailable capacity', () => {
    expect(state('Enabled', conditions('True', 'True', 'False', 'Allocated'))).toBe('Allocated');
    expect(state('Enabled', conditions('False', 'True', 'False', 'NotPrepared'))).toBe('Unavailable');
  });
});

describe('formatConstraint', () => {
  it('renders exact, ranges, floors, ceilings and any', () => {
    expect(formatConstraint({ exact: 2 })).toBe('2');
    expect(formatConstraint({ min: 16, max: 32 }, ' cores')).toBe('16 cores–32 cores');
    expect(formatConstraint({ min: '128Gi' })).toBe('≥ 128Gi');
    expect(formatConstraint({ max: 4 })).toBe('≤ 4');
    expect(formatConstraint({})).toBe('Any');
    expect(formatConstraint(undefined)).toBe('Any');
  });
});

describe('toMachineProfile', () => {
  it('maps the standalone fixture profile', () => {
    expect(toMachineProfile(fixtureProfiles.list()[0])).toEqual({
      name: 'general-purpose-24c-128g',
      cpu: '24 cores · amd64',
      memory: '128Gi',
      gpus: undefined,
      disks: 0,
      interfaces: 0,
      createdAt: '2026-11-05T12:00:00Z',
    });
  });

  it('summarizes GPU requirements', () => {
    const profile = toMachineProfile({
      metadata: { name: 'gpu' },
      spec: {
        cpu: { architecture: 'amd64', cores: 64 },
        memory: { capacity: '256Gi' },
        gpus: { count: { exact: 4 }, vendor: 'nvidia', models: ['h100'] },
      },
    });
    expect(profile.cpu).toBe('64 cores · amd64');
    expect(profile.memory).toBe('256Gi');
    expect(profile.gpus).toBe('4 × nvidia h100');
  });

  it('reports a stored profile that predates the exact contract as invalid', () => {
    const stale = {
      metadata: { name: 'stale' },
      spec: { cpu: { architecture: 'amd64', cores: { min: 16 } }, memory: { capacity: { min: '64Gi' } } },
    } as unknown as RawMachineProfile;
    const profile = toMachineProfile(stale);
    expect(profile.cpu).toBe('Invalid · amd64');
    expect(profile.memory).toBe('Invalid');
  });
});

describe('toMachineOffering', () => {
  it('maps the fixture offering, naming it by its display-name annotation', () => {
    expect(toMachineOffering(FIXTURE_OFFERINGS[0])).toEqual({
      name: 'standard-metal',
      label: 'Standard metal',
      displayName: 'Standard metal',
      resourceVersion: '1',
      allowedProfiles: ['general-purpose-24c-128g'],
      customProfiles: false,
      consoleModes: [],
      powerControl: true,
      capacityNamespace: 'fleet-provider',
      capacityPool: 'central-metal',
      selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } },
      createdAt: '2026-11-05T12:00:00Z',
    });
  });

  it('keeps the resource name as the label, and defaults absent policy to nothing granted', () => {
    const offering = toMachineOffering({
      metadata: { name: 'bare' },
      spec: { profilePolicy: {}, capacity: { machineCapacities: { namespace: 'ns' } } },
    });
    expect(offering).toMatchObject({ label: 'bare', displayName: undefined, allowedProfiles: [], customProfiles: false, consoleModes: [], powerControl: false, capacityPool: undefined });
  });

  it('tells a pool-only selector from one that says more', () => {
    const pool = { 'fleet.datumapis.com/capacity-pool': 'p' };
    expect(selectsBeyondPool({ selector: { matchLabels: pool } })).toBe(false);
    expect(selectsBeyondPool({ selector: undefined })).toBe(false);
    expect(selectsBeyondPool({ selector: { matchLabels: { ...pool, rack: 'a' } } })).toBe(true);
    expect(selectsBeyondPool({ selector: { matchExpressions: [{ key: 'gpu', operator: 'Exists' }] } })).toBe(true);
  });
});

describe('toOfferingAssignment', () => {
  const raw = (spec: Partial<RawMachineOfferingAssignment['spec']>, status?: RawMachineOfferingAssignment['status']): RawMachineOfferingAssignment => ({
    metadata: { name: 'a', generation: 3 },
    spec: { machineOfferingRef: { name: 'standard-metal' }, audience: { entitledProjects: { enabled: true } }, state: 'Active', ...spec },
    status,
  });

  it('maps every consumer project with all profiles when profiles are omitted', () => {
    expect(toOfferingAssignment(raw({}))).toMatchObject({
      name: 'a',
      offering: 'standard-metal',
      audience: { kind: 'all' },
      profiles: { mode: 'AllSupported' },
      state: 'Active',
      generation: 3,
      observedGeneration: undefined,
      delivery: undefined,
      accepted: { state: 'Unknown' },
      published: { state: 'Unknown' },
      revoked: { state: 'Unknown' },
    });
  });

  it('maps a named project with selected profiles', () => {
    const assignment = toOfferingAssignment(
      raw({ audience: { projectRef: { name: 'project-a' } }, profiles: { mode: 'Selected', allowedProfiles: [{ name: 'small' }, { name: 'large' }] }, state: 'Suspended' })
    );
    expect(assignment.audience).toEqual({ kind: 'project', project: 'project-a' });
    expect(assignment.profiles).toEqual({ mode: 'Selected', profiles: ['small', 'large'] });
    expect(assignment.state).toBe('Suspended');
  });

  it('reads AllSupported written explicitly the same as omitted', () => {
    expect(toOfferingAssignment(raw({ profiles: { mode: 'AllSupported' } })).profiles).toEqual({ mode: 'AllSupported' });
  });

  it('keeps delivery counts and condition reasons and messages', () => {
    const assignment = toOfferingAssignment(FIXTURE_ASSIGNMENTS[0]);
    expect(assignment.delivery).toEqual({ eligible: 2, published: 2 });
    expect(assignment.observedGeneration).toBe(1);
    expect(assignment.published).toEqual({ state: 'True', reason: 'Published', message: 'Every eligible project holds the granted class and profiles.' });
    expect(assignment.revoked).toMatchObject({ state: 'False', reason: 'Active' });
  });
});
