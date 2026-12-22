import { ApiError } from './api';
import type { RawDevice, RawDeviceClaim } from '../inventory';
import type { PhysicalRecord } from '../../../shared/fleet-api';
import type { RawMachineCapacity, RawMachineOffering, RawMachineOfferingAssignment, RawMachineProfile } from '../types';

// Synthetic MachineCapacities used while the Fleet API cannot be read
// (VITE_FLEET_FIXTURES=true). The namespace, pool label and provider come from
// config/standalone/fixtures.yaml, and the conditions are the ones Fleet's
// capacity projector writes (internal/custody/capacity.go), so every state
// the Servers page names appears: free, in use (one with stale evidence),
// reserved, unhealthy, not commissioned, disabled, releasing, and one just
// enrolled with nothing observed. Three show the release choice: one
// reserved with "take the server back" and in use through it, one whose
// reservation was removed but whose take-back Fleet refused, and one being
// taken back. Servers are in example-location, which every fixture project
// has (machine-fixtures.ts), except one in example-location-2, which only
// example-project-charlie has, and one with no Location, which no Machine
// can be given.

const NAMESPACE = 'fleet-provider';
const LOCATION = 'example-location';
const POOL = 'fleet.datumapis.com/capacity-pool';
const LABELS = { [POOL]: 'central-metal' };
const EDGE = { [POOL]: 'edge-metal' };

function spec(device: string, allocationPolicy: RawMachineCapacity['spec']['allocationPolicy'], reservedFor?: string, reclaim = false, location: string | null = LOCATION): RawMachineCapacity['spec'] {
  return {
    deviceClaimRef: { name: `${device}-install` },
    deviceRef: { name: device },
    ...(location && { locationRef: { name: location } }),
    allocationPolicy,
    cleaningPolicyRef: { name: 'synthetic-tenant-reuse-v1' },
    reclaimPolicy: 'Retain',
    ...(reservedFor && { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: reservedFor } }),
    // The API defaults it to Retain, so every record reads back with one.
    reservationReleasePolicy: reclaim ? 'Reclaim' : 'Retain',
  };
}

const HARDWARE = {
  cpu: { architecture: 'amd64', sockets: 2, cores: 24, threads: 48 },
  memory: { capacity: '128Gi' },
};

type Status = 'True' | 'False' | 'Unknown';
const c = (type: string, status: Status, reason: string, message?: string) => ({ type, status, reason, ...(message && { message }) });
const PREPARED = c('Prepared', 'True', 'Commissioned', 'the server passed commissioning under the current plan');
const HEALTHY = c('Healthy', 'True', 'EvidenceCurrent', 'commissioning and discovery evidence are current');
const NOT_HEALTHY = c('Available', 'False', 'NotHealthy', 'the server is not healthy');
const held = (holder: string) => c('Available', 'False', 'Held', `the holder is ${holder}`);

// A server no provider profile fits: Reserve says so and links to Profiles.
const LARGE_HARDWARE = {
  cpu: { architecture: 'amd64', sockets: 2, cores: 64, threads: 128 },
  memory: { capacity: '512Gi' },
};

function capacity(name: string, device: string, labels: Record<string, string>, capacitySpec: RawMachineCapacity['spec'], conditions?: ReturnType<typeof c>[], hardware = HARDWARE): RawMachineCapacity {
  return { metadata: { name, namespace: NAMESPACE, labels, resourceVersion: '1' }, spec: capacitySpec, ...(conditions && { status: { hardware, conditions } }) };
}

// The consumer projects (machine-fixtures.ts) the capacity below is reserved
// for or used by. Every tab reads these same records: the Machine a project
// runs on a server is the one the Servers page, the Device page and the
// project view show on it.
const ALPHA = 'example-project-alpha';
const BRAVO = 'example-project-bravo';

const AVAILABLE = c('Available', 'True', 'Available', 'the server can be allocated');

export const FIXTURE_CAPACITIES: RawMachineCapacity[] = [
  capacity('central1-baremetal-01', 'synthetic-device-central-01', LABELS, spec('synthetic-device-central-01', 'Enabled'), [PREPARED, HEALTHY, AVAILABLE]),
  // In use by example-project-bravo's app-01.
  capacity('central1-baremetal-02', 'synthetic-device-central-02', LABELS, spec('synthetic-device-central-02', 'Enabled'), [PREPARED, HEALTHY, held('Allocation')]),
  { metadata: { name: 'central1-baremetal-03', namespace: NAMESPACE, labels: LABELS, resourceVersion: '1' }, spec: spec('synthetic-device-central-03', 'Disabled') },
  capacity('central1-baremetal-04', 'synthetic-device-central-04', LABELS, spec('synthetic-device-central-04', 'Enabled', BRAVO), [PREPARED, HEALTHY, AVAILABLE]),
  capacity('central1-baremetal-05', 'synthetic-device-central-05', LABELS, spec('synthetic-device-central-05', 'Enabled'), [PREPARED, c('Healthy', 'False', 'DiscoveryNotCurrent', 'discovery evidence is missing or old'), NOT_HEALTHY]),
  capacity('central1-baremetal-06', 'synthetic-device-central-06', LABELS, spec('synthetic-device-central-06', 'Disabled'), [c('Prepared', 'False', 'NotCommissioned', 'no commissioning has succeeded'), c('Healthy', 'False', 'NotPrepared', 'the server is not prepared'), NOT_HEALTHY]),
  capacity('central1-baremetal-07', 'synthetic-device-central-07', LABELS, spec('synthetic-device-central-07', 'Disabled'), [PREPARED, HEALTHY, c('Available', 'False', 'AllocationDisabled', 'the allocation policy is not enabled')]),
  capacity('central1-baremetal-08', 'synthetic-device-central-08', LABELS, spec('synthetic-device-central-08', 'Enabled'), [PREPARED, HEALTHY, held('Release')]),
  capacity('edge1-baremetal-01', 'synthetic-device-edge-01', EDGE, spec('synthetic-device-edge-01', 'Enabled'), [PREPARED, HEALTHY, AVAILABLE]),
  // Reserved for example-project-alpha, but no offering sells edge-metal: its row offers Open to project.
  capacity('edge1-baremetal-02', 'synthetic-device-edge-02', EDGE, spec('synthetic-device-edge-02', 'Enabled', ALPHA), [PREPARED, HEALTHY, AVAILABLE]),
  capacity('edge1-baremetal-03', 'synthetic-device-edge-03', EDGE, spec('synthetic-device-edge-03', 'Enabled'), [PREPARED, HEALTHY, AVAILABLE], LARGE_HARDWARE),
  // Reserved for example-project-bravo, taken back when the reservation ends; its reserved-01 runs on it.
  capacity('central1-baremetal-09', 'synthetic-device-central-09', LABELS, spec('synthetic-device-central-09', 'Enabled', BRAVO, true), [PREPARED, HEALTHY, held('Allocation')]),
  // Its reservation for example-project-alpha was removed; Fleet was refused taking it back from reserved-02.
  capacity('central1-baremetal-10', 'synthetic-device-central-10', LABELS, spec('synthetic-device-central-10', 'Enabled', undefined, true), [PREPARED, HEALTHY, held('Allocation')]),
  // Being taken back from example-project-charlie's reserved-03.
  capacity('central1-baremetal-11', 'synthetic-device-central-11', LABELS, spec('synthetic-device-central-11', 'Enabled', undefined, true), [PREPARED, HEALTHY, held('Release')]),
  // Released earlier keeping the Machine running: unreserved, still running example-project-alpha's reserved-05; its row offers Take server back.
  capacity('central1-baremetal-12', 'synthetic-device-central-12', LABELS, spec('synthetic-device-central-12', 'Enabled'), [PREPARED, HEALTHY, held('Allocation')]),
  // Registered without a Location: no Machine can be given it until one is set.
  capacity('central1-baremetal-13', 'synthetic-device-central-13', LABELS, spec('synthetic-device-central-13', 'Enabled', undefined, false, null), [PREPARED, HEALTHY, AVAILABLE]),
  // In a Location only example-project-charlie has: reserving it for another project cannot give that project a Machine.
  capacity('central1-baremetal-14', 'synthetic-device-central-14', LABELS, spec('synthetic-device-central-14', 'Enabled', undefined, false, 'example-location-2'), [PREPARED, HEALTHY, AVAILABLE]),
];

// Capacity for servers in the preview inventory (inventory-fixtures.ts), in
// its namespace and one pool, so the Device pages show each state: in use by
// example-project-alpha's web-01 while its discovery evidence went stale,
// available, reserved for example-project-bravo, and unhealthy. Other servers
// there have no capacity: example-srv-a02-02 can be registered,
// example-srv-a03-04 has no serial or system UUID, and switches, PDUs and
// patch panels are not servers.
const INVENTORY_POOL = { [POOL]: 'example-dc1-metal' };
const inventoryCapacity = (device: string, conditions: ReturnType<typeof c>[], reservedFor?: string, httpsInstall?: RawMachineCapacity['spec']['httpsInstall']): RawMachineCapacity => ({
  metadata: { name: `${device}-install`, namespace: 'default', labels: INVENTORY_POOL, resourceVersion: '1', annotations: { 'fleet.datumapis.com/registration-device-uid': `synthetic-${device}` } },
  spec: { ...spec(device, 'Enabled', reservedFor), ...(httpsInstall && { httpsInstall }) },
  status: { hardware: HARDWARE, conditions },
});

export const FIXTURE_INVENTORY_CAPACITIES: RawMachineCapacity[] = [
  inventoryCapacity('example-srv-a01-01', [PREPARED, c('Healthy', 'False', 'DiscoveryNotCurrent', 'discovery evidence is missing or old'), held('Allocation')], undefined, { bootInterface: 'eth0', targetDiskSerial: 'SYNTH-A01-01-D1' }),
  inventoryCapacity('example-srv-a02-03', [PREPARED, HEALTHY, AVAILABLE]),
  inventoryCapacity('example-srv-a01-02', [PREPARED, HEALTHY, AVAILABLE], BRAVO),
  inventoryCapacity('example-srv-a01-05', [PREPARED, c('Healthy', 'False', 'DiscoveryNotCurrent', 'discovery evidence is missing or old'), NOT_HEALTHY]),
  // A planned slot marked as capacity and reserved for example-project-alpha before its server is delivered.
  {
    metadata: { name: 'example-plan-a02-u35', namespace: 'default', labels: INVENTORY_POOL, resourceVersion: '1', annotations: { 'fleet.datumapis.com/registration-operation': 'synthetic-plan' } },
    spec: {
      deviceClaimRef: { name: 'example-plan-a02-u35' }, expectedMachineProfileRef: { name: 'general-purpose-24c-128g' }, expectedDelivery: '2027-03-01',
      allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain', locationRef: { name: LOCATION },
      reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: ALPHA }, reservationReleasePolicy: 'Retain',
    },
    status: { conditions: [c('Delivered', 'False', 'AwaitingDelivery', 'no identified Device is recorded at the slot')] },
  },
];

// Created capacity is kept in memory until the page reloads. A new record
// has no status: only Fleet's discovery reports hardware and conditions.
const capacities = [...FIXTURE_CAPACITIES, ...FIXTURE_INVENTORY_CAPACITIES].map((record) => structuredClone(record));
const capacityIndex = (namespace: string, name: string) => {
  const index = capacities.findIndex((m) => m.metadata.name === name && m.metadata.namespace === namespace);
  if (index === -1) throw new ApiError(404, `machinecapacities "${name}" not found`);
  return index;
};

export const fixtureCapacities = {
  list: (): RawMachineCapacity[] => [...capacities],
  get: (namespace: string, name: string): RawMachineCapacity => structuredClone(capacities[capacityIndex(namespace, name)]),
  /** A merge patch guarded by metadata.resourceVersion, as the API applies it. */
  patch: (namespace: string, name: string, patch: { metadata?: { resourceVersion?: string }; spec?: object }): RawMachineCapacity => {
    const index = capacityIndex(namespace, name);
    const current = capacities[index];
    const expected = patch.metadata?.resourceVersion;
    if (expected && expected !== current.metadata.resourceVersion) throw new ApiError(409, 'the object has been modified');
    const patched = mergePatch(current, patch) as RawMachineCapacity;
    capacities[index] = { ...patched, metadata: { ...patched.metadata, resourceVersion: String(Number(current.metadata.resourceVersion ?? '1') + 1) } };
    return capacities[index];
  },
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
  // A second product whose pool has no servers yet, granted to one project
  // and suspended for another: the Machines tab's waiting and suspended cases.
  {
    metadata: {
      name: 'gpu-metal',
      resourceVersion: '1',
      annotations: { 'kubernetes.io/display-name': 'GPU metal' },
      creationTimestamp: '2026-11-12T12:00:00Z',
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
          selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'gpu-metal' } },
        },
      },
    },
  },
  // Sold only with a reservation: example-project-bravo holds it through
  // central1-baremetal-04, with no assignment. Reserving another server in
  // central-metal grants it to that server's project the same way, as Fleet
  // does; the UI reads the grant from the capacity list, so the fixture's
  // writes show it with no more simulation.
  {
    metadata: { name: 'central-metal-reserved', resourceVersion: '1', creationTimestamp: '2026-11-15T12:00:00Z' },
    spec: {
      profilePolicy: { allowedProfiles: [{ name: 'general-purpose-24c-128g' }], customProfiles: { enabled: false } },
      access: { consoleModes: [], powerControl: true },
      capacity: { machineCapacities: { namespace: 'fleet-provider', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } }, reservedOnly: true },
    },
  },
  // The product the preview inventory's servers are sold as, granted to
  // every consumer project.
  {
    metadata: { name: 'example-dc1-metal', resourceVersion: '1', annotations: { 'kubernetes.io/display-name': 'Example DC1 metal' }, creationTimestamp: '2026-11-05T12:00:00Z' },
    spec: {
      profilePolicy: { allowedProfiles: [{ name: 'general-purpose-24c-128g' }], customProfiles: { enabled: false } },
      access: { consoleModes: [], powerControl: true },
      capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'example-dc1-metal' } } } },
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
      delivery: { eligibleProjects: 4, publishedProjects: 4 },
      conditions: [
        condition('Accepted', 'True', 'Valid', 'The assignment is valid against its offering.'),
        condition('Revoked', 'False', 'Active', 'The assignment grants acquisition to its audience.'),
        condition('Published', 'True', 'Published', 'Every eligible project holds the granted class and profiles.'),
      ],
    },
  },
  {
    metadata: { name: 'standard-metal.project.example-project-bravo', generation: 2, creationTimestamp: '2026-11-06T12:00:00Z' },
    spec: {
      machineOfferingRef: { name: 'standard-metal' },
      profiles: { mode: 'Selected', allowedProfiles: [{ name: 'general-purpose-24c-128g' }] },
      audience: { projectRef: { name: 'example-project-bravo' } },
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
  {
    metadata: { name: 'gpu-metal.project.example-project-alpha', generation: 1, creationTimestamp: '2026-11-12T12:00:00Z' },
    spec: { machineOfferingRef: { name: 'gpu-metal' }, audience: { projectRef: { name: 'example-project-alpha' } }, state: 'Active' },
    status: {
      observedGeneration: 1,
      delivery: { eligibleProjects: 1, publishedProjects: 1 },
      conditions: [
        condition('Accepted', 'True', 'Valid', 'The assignment is valid against its offering.'),
        condition('Revoked', 'False', 'Active', 'The assignment grants acquisition to its audience.'),
        condition('Published', 'True', 'Published', 'Every eligible project holds the granted class and profiles.'),
      ],
    },
  },
  {
    metadata: { name: 'gpu-metal.project.example-project-charlie', generation: 2, creationTimestamp: '2026-11-12T12:00:00Z' },
    spec: { machineOfferingRef: { name: 'gpu-metal' }, audience: { projectRef: { name: 'example-project-charlie' } }, state: 'Suspended' },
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
  {
    metadata: { name: 'example-dc1-metal.all-consumers', generation: 1, creationTimestamp: '2026-11-05T12:00:00Z' },
    spec: { machineOfferingRef: { name: 'example-dc1-metal' }, audience: { entitledProjects: { enabled: true } }, state: 'Active' },
    status: {
      observedGeneration: 1,
      delivery: { eligibleProjects: 4, publishedProjects: 4 },
      conditions: [
        condition('Accepted', 'True', 'Valid', 'The assignment is valid against its offering.'),
        condition('Revoked', 'False', 'Active', 'The assignment grants acquisition to its audience.'),
        condition('Published', 'True', 'Published', 'Every eligible project holds the granted class and profiles.'),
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
    get: (name: string): T => structuredClone(records[find(name)]),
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
export const FIXTURE_INVENTORY_OFFERING = FIXTURE_OFFERINGS.find((o) => o.metadata.name === 'example-dc1-metal')!;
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
      deviceTypeRef: { name: 'example-1u' },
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
      function: 'server',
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

/**
 * Faults the preview injects into live sale writes (slice P3), so a bulk
 * run shows a partial failure: one refused by admission, one whose reply
 * never arrives. Dry runs pass, so preflight still says Will change.
 */
export const FIXTURE_WRITE_FAULTS: Record<string, 'refuse' | 'lost'> = {
  'central1-baremetal-05': 'refuse',
  'central1-baremetal-08': 'lost',
};
