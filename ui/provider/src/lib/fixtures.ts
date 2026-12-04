import { ApiError } from './api';
import type { RawDevice, RawDeviceClaim } from '../inventory';
import type { PhysicalRecord } from '../../../shared/fleet-api';
import type { RawMachineCapacity, RawMachineOffering, RawMachineOfferingAssignment, RawMachineProfile } from '../types';
import type { AllocationRecord } from './reservation';

// Synthetic MachineCapacities used while the Fleet API cannot be read
// (VITE_FLEET_FIXTURES=true). The namespace, pool label and provider come from
// config/standalone/fixtures.yaml, and the hardware and conditions are what
// Fleet's standalone runner writes (internal/standalone/runner.go): one
// capacity free, one allocated, and one just enrolled with nothing observed.

const NAMESPACE = 'fleet-provider';
const LABELS = { 'fleet.datumapis.com/capacity-pool': 'central-metal' };

function spec(device: string, allocationPolicy: RawMachineCapacity['spec']['allocationPolicy']): RawMachineCapacity['spec'] {
  return {
    deviceRef: { name: device },
    allocationPolicy,
    cleaningPolicyRef: { name: 'synthetic-tenant-reuse-v1' },
    reclaimPolicy: 'Retain',
  };
}

const HARDWARE = {
  cpu: { architecture: 'amd64', sockets: 2, cores: 24, threads: 48 },
  memory: { capacity: '128Gi' },
};

const EVIDENCE_CURRENT = [
  { type: 'Prepared', status: 'True', reason: 'SyntheticEvidence' },
  { type: 'Healthy', status: 'True', reason: 'SyntheticEvidence' },
] as const;

export const FIXTURE_CAPACITIES: RawMachineCapacity[] = [
  {
    metadata: { name: 'central1-baremetal-01', namespace: NAMESPACE, labels: LABELS },
    spec: spec('synthetic-device-central-01', 'Enabled'),
    status: {
      hardware: HARDWARE,
      conditions: [...EVIDENCE_CURRENT, { type: 'Available', status: 'True', reason: 'SyntheticEvidence' }],
    },
  },
  {
    metadata: { name: 'central1-baremetal-02', namespace: NAMESPACE, labels: LABELS },
    spec: spec('synthetic-device-central-02', 'Enabled'),
    status: {
      hardware: HARDWARE,
      conditions: [...EVIDENCE_CURRENT, { type: 'Available', status: 'False', reason: 'Allocated' }],
    },
  },
  {
    metadata: { name: 'central1-baremetal-03', namespace: NAMESPACE, labels: LABELS },
    spec: spec('synthetic-device-central-03', 'Disabled'),
  },
];

// Capacity for servers in the preview inventory (inventory-fixtures.ts), in
// its namespace and one pool, so the Device pages show every usage state: one
// in use by a Machine, one available, one reserved for a project and one
// unhealthy. Other servers there have no capacity: example-srv-a02-02 can be
// registered, example-srv-a03-04 has no serial or system UUID, and switches,
// PDUs and patch panels are not servers.
const INVENTORY_POOL = { 'fleet.datumapis.com/capacity-pool': 'example-dc1-metal' };
const inventoryCapacity = (device: string, conditions: { type: string; status: 'True' | 'False' | 'Unknown'; reason: string }[], extra: Partial<RawMachineCapacity['spec']> = {}): RawMachineCapacity => ({
  metadata: { name: `device-synthetic-${device}`, namespace: 'default', labels: INVENTORY_POOL, annotations: { 'fleet.datumapis.com/registration-device-uid': `synthetic-${device}` } },
  spec: { ...spec(device, 'Enabled'), ...extra },
  status: { hardware: HARDWARE, conditions },
});

export const FIXTURE_INVENTORY_CAPACITIES: RawMachineCapacity[] = [
  inventoryCapacity('example-srv-a01-01', [...EVIDENCE_CURRENT, { type: 'Available', status: 'False', reason: 'Allocated' }]),
  inventoryCapacity('example-srv-a02-03', [...EVIDENCE_CURRENT, { type: 'Available', status: 'True', reason: 'SyntheticEvidence' }]),
  inventoryCapacity('example-srv-a01-02', [...EVIDENCE_CURRENT, { type: 'Available', status: 'True', reason: 'SyntheticEvidence' }], { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'example-project' } }),
  inventoryCapacity('example-srv-a01-05', [
    { type: 'Prepared', status: 'True', reason: 'SyntheticEvidence' },
    { type: 'Healthy', status: 'False', reason: 'DiscoveryNotCurrent' },
    { type: 'Available', status: 'False', reason: 'NotHealthy' },
  ]),
];

/** The one Machine bound to inventory-backed capacity: example-srv-a01-01. */
export const FIXTURE_ALLOCATIONS: AllocationRecord[] = [
  {
    metadata: { name: 'example-allocation-web-01', namespace: 'default', labels: { 'fleet.datumapis.com/device-uid': 'synthetic-example-srv-a01-01' } },
    spec: {
      consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'example-project' },
      machineCapacityRef: { namespace: 'default', name: 'device-synthetic-example-srv-a01-01' },
      deviceRef: { name: 'example-srv-a01-01' },
      machineRef: { namespace: 'default', name: 'web-01' },
    },
    status: { phase: 'Bound' },
  },
];

// Created capacity is kept in memory until the page reloads. A new record
// has no status: only Fleet's discovery reports hardware and conditions.
const capacities = [...FIXTURE_CAPACITIES, ...FIXTURE_INVENTORY_CAPACITIES];

export const fixtureCapacities = {
  list: (): RawMachineCapacity[] => [...capacities],
  create: (capacity: RawMachineCapacity): RawMachineCapacity => {
    const { name, namespace } = capacity.metadata;
    if (capacities.some((m) => m.metadata.name === name && m.metadata.namespace === namespace)) {
      throw new ApiError(409, `machinecapacities "${name}" already exists`);
    }
    const created = {
      ...capacity,
      metadata: { ...capacity.metadata, creationTimestamp: new Date().toISOString() },
    };
    capacities.push(created);
    return created;
  },
  delete: (namespace: string, name: string): void =>
    remove(capacities, 'machinecapacities', name, (m) => m.metadata.name === name && m.metadata.namespace === namespace),
};

// Removes the first record matching `match`, or fails like the API does.
function remove<T extends { metadata: { name: string } }>(
  records: T[],
  resource: string,
  name: string,
  match: (record: T) => boolean
): void {
  const index = records.findIndex(match);
  if (index === -1) throw new ApiError(404, `${resource} "${name}" not found`);
  records.splice(index, 1);
}

// The standalone fixture's profile. Created profiles are kept in memory so
// the create flow can be tried without the API; a reload resets them.
const profiles: RawMachineProfile[] = [
  {
    metadata: { name: 'general-purpose-24c-128g', creationTimestamp: '2026-11-05T12:00:00Z' },
    spec: { cpu: { architecture: 'amd64', cores: 24 }, memory: { capacity: '128Gi' } },
  },
];

export const fixtureProfiles = {
  list: (): RawMachineProfile[] => [...profiles],
  create: (profile: RawMachineProfile): RawMachineProfile => {
    if (profiles.some((p) => p.metadata.name === profile.metadata.name)) {
      throw new ApiError(409, `machineprofiles "${profile.metadata.name}" already exists`);
    }
    const created = {
      ...profile,
      metadata: { ...profile.metadata, creationTimestamp: new Date().toISOString() },
    };
    profiles.push(created);
    return created;
  },
  delete: (name: string): void =>
    remove(profiles, 'machineprofiles', name, (p) => p.metadata.name === name),
};

// The standalone fixture's offering, granted to every consumer and to one
// named project with a narrower, suspended grant. Created and edited
// offerings and assignments are kept in memory like profiles; a new
// assignment has no status until Fleet evaluates it.
const offerings: RawMachineOffering[] = [
  {
    metadata: {
      name: 'standard-metal',
      resourceVersion: '1',
      annotations: { 'kubernetes.io/display-name': 'Standard metal' },
      creationTimestamp: '2026-11-05T12:00:00Z',
    },
    spec: {
      profilePolicy: {
        allowedProfiles: [{ name: 'general-purpose-24c-128g' }],
        customProfiles: { enabled: false },
      },
      access: { consoleModes: [], powerControl: true },
      capacity: {
        machineCapacities: {
          namespace: 'fleet-provider',
          selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } },
        },
      },
    },
  },
];

const condition = (type: string, status: 'True' | 'False', reason: string, message: string) => ({ type, status, reason, message, observedGeneration: 1 });

const assignments: RawMachineOfferingAssignment[] = [
  {
    metadata: { name: 'standard-metal.all-consumers', generation: 1, creationTimestamp: '2026-11-05T12:00:00Z' },
    spec: { machineOfferingRef: { name: 'standard-metal' }, audience: { entitledProjects: { enabled: true } }, state: 'Active' },
    status: {
      observedGeneration: 1,
      delivery: { eligibleProjects: 2, publishedProjects: 2 },
      conditions: [
        condition('Accepted', 'True', 'Valid', 'The assignment is valid against its offering.'),
        condition('Revoked', 'False', 'Active', 'The assignment grants acquisition to its audience.'),
        condition('Published', 'True', 'Published', 'Every eligible project holds the granted class and profiles.'),
      ],
    },
  },
  {
    metadata: { name: 'standard-metal.project.example-project', generation: 2, creationTimestamp: '2026-11-06T12:00:00Z' },
    spec: {
      machineOfferingRef: { name: 'standard-metal' },
      profiles: { mode: 'Selected', allowedProfiles: [{ name: 'general-purpose-24c-128g' }] },
      audience: { projectRef: { name: 'example-project' } },
      state: 'Suspended',
    },
    status: {
      observedGeneration: 2,
      delivery: { eligibleProjects: 1, publishedProjects: 0 },
      conditions: [
        { ...condition('Accepted', 'True', 'Valid', 'The assignment is valid against its offering.'), observedGeneration: 2 },
        { ...condition('Revoked', 'True', 'Suspended', 'The assignment is suspended and grants no new acquisition. Existing allocations are unaffected.'), observedGeneration: 2 },
        { ...condition('Published', 'False', 'Revoked', 'The assignment contributes no access, so it publishes nothing.'), observedGeneration: 2 },
      ],
    },
  },
];

// RFC 7386: null removes a key, objects merge, anything else replaces.
function mergePatch(target: unknown, patch: unknown): unknown {
  if (patch === null || typeof patch !== 'object' || Array.isArray(patch)) return patch;
  const result: Record<string, unknown> = target && typeof target === 'object' && !Array.isArray(target) ? { ...(target as Record<string, unknown>) } : {};
  for (const [key, value] of Object.entries(patch)) {
    if (value === null) delete result[key];
    else result[key] = mergePatch(result[key], value);
  }
  return result;
}

function store<T extends { metadata: { name: string; resourceVersion?: string; generation?: number; creationTimestamp?: string } }>(records: T[], resource: string) {
  const find = (name: string) => {
    const index = records.findIndex((r) => r.metadata.name === name);
    if (index === -1) throw new ApiError(404, `${resource} "${name}" not found`);
    return index;
  };
  return {
    list: (): T[] => [...records],
    create: (record: T): T => {
      if (records.some((r) => r.metadata.name === record.metadata.name)) {
        throw new ApiError(409, `${resource} "${record.metadata.name}" already exists`);
      }
      const created = { ...record, metadata: { ...record.metadata, resourceVersion: '1', generation: 1, creationTimestamp: new Date().toISOString() } };
      records.push(created);
      return created;
    },
    patch: (name: string, patch: { metadata?: { resourceVersion?: string } }): T => {
      const index = find(name);
      const current = records[index];
      const expected = patch.metadata?.resourceVersion;
      if (expected && expected !== current.metadata.resourceVersion) {
        throw new ApiError(409, `the object has been modified; please apply your changes to the latest version and try again`);
      }
      const patched = mergePatch(current, patch) as T;
      const version = String(Number(current.metadata.resourceVersion ?? '1') + 1);
      records[index] = { ...patched, metadata: { ...patched.metadata, resourceVersion: version, generation: (current.metadata.generation ?? 1) + 1 } };
      return records[index];
    },
    delete: (name: string): void => {
      records.splice(find(name), 1);
    },
  };
}

export const FIXTURE_OFFERINGS = offerings.map((o) => structuredClone(o));
export const FIXTURE_ASSIGNMENTS = assignments.map((a) => structuredClone(a));

/** The offering that sells the preview inventory's pool (FIXTURE_INVENTORY_CAPACITIES). */
export const FIXTURE_INVENTORY_OFFERING: RawMachineOffering = {
  metadata: { name: 'example-dc1-metal', resourceVersion: '1', annotations: { 'kubernetes.io/display-name': 'Example DC1 metal' }, creationTimestamp: '2026-11-05T12:00:00Z' },
  spec: {
    profilePolicy: { allowedProfiles: [{ name: 'general-purpose-24c-128g' }], customProfiles: { enabled: false } },
    access: { consoleModes: [], powerControl: true },
    capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'example-dc1-metal' } } } },
  },
};
offerings.push(structuredClone(FIXTURE_INVENTORY_OFFERING));
export const fixtureOfferings = store(offerings, 'machineofferings');
export const fixtureAssignments = store(assignments, 'machineofferingassignments');

// Synthetic inventory: two planned slots, one with a registered Device whose
// NIC MACs are not yet mapped to ports, plus a Device whose claim is missing.
// Documentation-range addresses and MACs only.

const INVENTORY_NAMESPACE = 'default';

function claim(name: string, position: number): RawDeviceClaim {
  return {
    metadata: { name, namespace: INVENTORY_NAMESPACE, creationTimestamp: '2026-01-02T03:04:05Z' },
    spec: {
      lifecycle: 'Installation',
      expectedIdentity: { manufacturer: 'Example Vendor', model: 'Example 1U' },
      placement: { scope: 'RackUnits', facilityRef: { name: 'example-facility' }, rackRef: { name: 'rack-01' }, position, height: 1, face: 'front' },
    },
  };
}

export const fixtureDeviceClaims: RawDeviceClaim[] = [claim('rack-01-u12', 12), claim('rack-01-u10', 10)];

export const fixtureDevices: RawDevice[] = [
  {
    metadata: { name: 'rack-01-u12-synthetic-0001', namespace: INVENTORY_NAMESPACE, creationTimestamp: '2026-01-09T10:00:00Z' },
    spec: {
      claimRef: { name: 'rack-01-u12' },
      identity: { manufacturer: 'Example Vendor', model: 'Example 1U', serial: 'SYNTHETIC-0001', systemUUID: '00000000-0000-4000-8000-000000000001' },
      bmc: { endpoint: 'https://192.0.2.100:443' },
      unmappedMACAddresses: ['00:00:5e:00:53:01', '00:00:5e:00:53:02'],
    },
  },
  {
    metadata: { name: 'orphan-synthetic-0009', namespace: INVENTORY_NAMESPACE, creationTimestamp: '2026-01-10T10:00:00Z' },
    spec: {
      claimRef: { name: 'rack-02-u01' },
      identity: { model: 'Example 2U', systemUUID: '00000000-0000-4000-8000-000000000009' },
    },
  },
];

export const fixturePhysicalRecords: PhysicalRecord[] = [
  { kind: 'Facility', metadata: { name: 'example-facility', namespace: INVENTORY_NAMESPACE, uid: 'synthetic-facility-uid' }, spec: { displayName: 'Example facility', locationRef: { name: 'example-region' }, identifiers: [{ provider: 'example-provider', type: 'PremisesCode', value: 'EX1' }] } },
  { kind: 'Rack', metadata: { name: 'rack-01', namespace: INVENTORY_NAMESPACE }, spec: { displayName: 'Rack 01', facilityRef: { name: 'example-facility' }, heightUnits: 42 } },
  { kind: 'PowerFeed', metadata: { name: 'feed-a', namespace: INVENTORY_NAMESPACE }, spec: { displayName: 'Feed A', facilityRef: { name: 'example-facility' }, rackRef: { name: 'rack-01' }, supply: { type: 'AC', voltageV: 208, currentA: 30, phase: 'Single' }, terminations: [{ id: 'outlet-1', name: 'Outlet 1', type: 'PowerOutlet', connector: 'IEC C13', positions: 1 }], upstreamSources: [{ system: 'example-provider', type: 'Supply', id: 'synthetic-supply-a' }] } },
  { kind: 'Cable', metadata: { name: 'power-01', namespace: INVENTORY_NAMESPACE }, spec: { displayName: 'Server power cable', medium: 'Power', lanes: [{ id: 'power', a: { powerFeedRef: { name: 'feed-a' }, componentID: 'outlet-1', position: 1 }, b: { deviceRef: { name: 'rack-01-u12-synthetic-0001' }, componentID: 'psu-1', position: 1 } }] } },
  { kind: 'Site', metadata: { name: 'example-site', namespace: INVENTORY_NAMESPACE, uid: 'synthetic-site-uid' }, spec: { displayName: 'Example operational site', code: 'EX3', facilityRefs: [{ name: 'example-facility' }] } },
];

export const fixturePhysicalClaims: RawDeviceClaim[] = fixtureDeviceClaims.map(record => ({ ...record, spec: { ...record.spec, displayName: `Server installation · U${record.spec.placement.position}`, placement: { scope: 'RackUnits', rackRef: { name: 'rack-01' }, position: record.spec.placement.position, height: 1, face: 'front' } } }));

export const fixturePhysicalDevices: RawDevice[] = fixtureDevices.map((record, index) => index ? record : ({ ...record, spec: { ...record.spec, displayName: 'Example compute server', assetTag: 'EXAMPLE-001', topologyAuthority: 'Cable', modelShape: { heightUnits: 1, fullDepth: true }, components: [{ id: 'psu-1', name: 'Power supply 1', type: 'PowerInlet', connector: 'IEC C14', positions: 1 }, { id: 'eth0', name: 'Ethernet 0', type: 'NetworkPort', connector: 'SFP28', positions: 1 }] } }));
