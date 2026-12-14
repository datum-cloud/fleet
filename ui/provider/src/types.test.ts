import {
  formatConstraint,
  selectsBeyondPool,
  selectorMatches,
  toMachineCapacity,
  toMachineOffering,
  toMachineProfile,
  toOfferingAssignment,
  type RawMachineCapacity,
  type RawMachineOfferingAssignment,
  type RawMachineProfile,
} from './types';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from './lib/fixtures';
import { FIXTURE_ALLOCATIONS } from './lib/machine-fixtures';
import { capacityState } from './lib/capacity-state';
import { withBinding, type AllocationRecord } from './lib/reservation';
import { describe, expect, it } from 'vitest';

function bare(spec: Partial<RawMachineCapacity['spec']> = {}): RawMachineCapacity {
  return {
    metadata: { name: 'bare' },
    spec: {
      deviceClaimRef: { name: 'bare' },
      deviceRef: { name: 'device-1' },
      allocationPolicy: 'Disabled',
      cleaningPolicyRef: { name: 'wipe' },
      reclaimPolicy: 'Retain',
      ...spec,
    },
  };
}

describe('toMachineCapacity', () => {
  it('maps synthetic capacity as the capacity projector writes it', () => {
    expect(toMachineCapacity(FIXTURE_CAPACITIES[0])).toEqual({
      name: 'central1-baremetal-01',
      namespace: 'fleet-provider',
      device: 'synthetic-device-central-01',
      deviceClaim: 'synthetic-device-central-01-install',
      pool: 'central-metal',
      labels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' },
      location: 'example-location',
      allocationPolicy: 'Enabled',
      cpu: '24 cores / 48 threads · amd64',
      memory: '128Gi',
      prepared: { state: 'True', reason: 'Commissioned', message: 'the server passed commissioning under the current plan' },
      healthy: { state: 'True', reason: 'EvidenceCurrent', message: 'commissioning and discovery evidence are current' },
      available: { state: 'True', reason: 'Available', message: 'the server can be allocated' },
      delivered: { state: 'Unknown', reason: undefined, message: undefined },
      deviceUID: undefined,
      resourceVersion: '1',
      hardware: { cpu: { architecture: 'amd64', sockets: 2, cores: 24, threads: 48 }, memory: { capacity: '128Gi' } },
    });
  });

  it('reads a planned capacity: its slot, expected machine type and delivery, and no Device', () => {
    const planned = toMachineCapacity({
      metadata: { name: 'example-plan-u20', namespace: 'default' },
      spec: { deviceClaimRef: { name: 'example-plan-u20' }, expectedMachineProfileRef: { name: 'gpu-8x' }, expectedDelivery: '2027-03-01', allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain' },
      status: { conditions: [{ type: 'Delivered', status: 'False', reason: 'Arrived', message: 'one matching Device is recorded at the slot' }] },
    });
    expect(planned).toMatchObject({ deviceClaim: 'example-plan-u20', planned: true, expectedProfile: 'gpu-8x', expectedDelivery: '2027-03-01', delivered: { state: 'False', reason: 'Arrived' } });
    expect(planned.device).toBeUndefined();
    expect(toMachineCapacity(FIXTURE_CAPACITIES[0])).not.toHaveProperty('planned');
  });

  it('reads the Location the server is in, and none when spec.locationRef is unset', () => {
    const raw = FIXTURE_CAPACITIES[0];
    expect(toMachineCapacity({ ...raw, spec: { ...raw.spec, locationRef: { name: 'us-central-1' } } }).location).toBe('us-central-1');
    const { locationRef: _, ...unset } = raw.spec;
    expect(toMachineCapacity({ ...raw, spec: unset })).not.toHaveProperty('location');
  });

  it('reads only a Project reservation as a project, and keeps any other reference typed', () => {
    const raw = FIXTURE_CAPACITIES[0];
    const namespaceRef = { kind: 'Namespace', name: 'example-project-alpha' };
    const capacity = toMachineCapacity({ ...raw, spec: { ...raw.spec, reservedFor: namespaceRef } });
    expect(capacity.reservedFor).toBeUndefined();
    expect(capacity.reservedForRef).toEqual(namespaceRef);
  });

  it('treats absent conditions as Unknown', () => {
    const capacity = toMachineCapacity(bare());
    expect(capacity.prepared).toEqual({ state: 'Unknown', reason: undefined, message: undefined });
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

describe('fixture capacity', () => {
  it('shows every state the Servers page names but retired, which only a retired Device reaches', () => {
    const allocations = FIXTURE_ALLOCATIONS as AllocationRecord[];
    const keys = FIXTURE_CAPACITIES.map((c) => capacityState(withBinding(toMachineCapacity(c), allocations)).key);
    expect(new Set(keys)).toEqual(new Set(['available', 'no-location', 'in-use', 'unknown', 'reserved', 'unhealthy', 'not-ready', 'disabled', 'releasing']));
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
      spec: { cpu: { architecture: 'amd64', cores: 24 }, memory: { capacity: '128Gi' } },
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

  it('matches labels against a whole selector: matchLabels and each matchExpressions operator', () => {
    const pool = { 'fleet.datumapis.com/capacity-pool': 'p' };
    const labels = { ...pool, rack: 'r1' };
    expect(selectorMatches({ matchLabels: pool }, labels)).toBe(true);
    expect(selectorMatches({ matchLabels: { ...pool, rack: 'r2' } }, labels)).toBe(false);
    expect(selectorMatches({ matchExpressions: [{ key: 'rack', operator: 'In', values: ['r1', 'r3'] }] }, labels)).toBe(true);
    expect(selectorMatches({ matchExpressions: [{ key: 'rack', operator: 'NotIn', values: ['r1'] }] }, labels)).toBe(false);
    expect(selectorMatches({ matchExpressions: [{ key: 'gpu', operator: 'NotIn', values: ['a'] }] }, labels)).toBe(true);
    expect(selectorMatches({ matchExpressions: [{ key: 'rack', operator: 'Exists' }] }, labels)).toBe(true);
    expect(selectorMatches({ matchExpressions: [{ key: 'rack', operator: 'DoesNotExist' }] }, labels)).toBe(false);
    expect(selectorMatches({ matchExpressions: [{ key: 'rack', operator: 'Gt', values: ['0'] }] }, labels)).toBe(false);
    expect(selectorMatches(undefined, labels)).toBe(true);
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
    expect(assignment.delivery).toEqual({ eligible: 4, published: 4 });
    expect(assignment.observedGeneration).toBe(1);
    expect(assignment.published).toEqual({ state: 'True', reason: 'Published', message: 'Every eligible project holds the granted class and profiles.' });
    expect(assignment.revoked).toMatchObject({ state: 'False', reason: 'Active' });
  });
});
