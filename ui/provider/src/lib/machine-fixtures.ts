// Synthetic consumer projects, their Machines and the provider's
// MachineAllocations for fixture builds (VITE_FLEET_FIXTURES=true). Loaded
// lazily, so a normal build does not carry them. Together with the offerings
// and capacities in fixtures.ts they cover each state the Machines tab
// derives: two running Machines (one on a preview-inventory server, so its
// Device page shows it), one waiting for capacity, one in a project no
// assignment grants its offering to, one whose offering is suspended, one
// asking for a profile that does not exist, one deleted whose release Fleet
// could not confirm (its allocation Releasing), and one unreadable project.
// Four show a reservation's release choice: reserved-01 runs on a server
// taken back when its reservation ends, reserved-02 still holds a server
// Fleet was refused taking back, reserved-03 is being taken back from, and
// reserved-04 was taken back from. reserved-05 kept its server when the
// reservation was released, so the server can be taken back from it.

import { ApiError, PROVIDER_PROJECT } from './api';
import type { ProjectLocation } from './machines';
import type { AllocationRecord } from './reservation';
import type { Machine as RawMachine } from '../../../shared/fleet-api';
import type { Condition } from '../../../shared/conditions';

const PROJECT_LABELS: Record<string, string> = {
  'example-project-alpha': 'Example Org / Alpha',
  'example-project-bravo': 'Example Org / Bravo',
  'example-project-charlie': 'Second Example Org / Charlie',
  'example-project-delta': 'Second Example Org / Delta',
};

export const FIXTURE_CONSUMER_PROJECTS = Object.keys(PROJECT_LABELS);

/** The project's "organization / project" label, as fetchProjectLabel resolves it. */
export const fixtureProjectLabel = (name: string) => PROJECT_LABELS[name] ?? name;

const condition = (type: string, status: Condition['status'], reason: string, message: string, lastTransitionTime: string): Condition => ({ type, status, reason, message, lastTransitionTime, observedGeneration: 1 });

function machine(name: string, machineClass: string, profile: string, createdAt: string, conditions: Condition[], extra: Partial<NonNullable<RawMachine['status']>> = {}, deletedAt?: string): RawMachine {
  return {
    metadata: { name, namespace: 'default', generation: 1, creationTimestamp: createdAt, ...(deletedAt && { deletionTimestamp: deletedAt }) },
    spec: { machineClassRef: { name: machineClass }, machineProfileRef: { name: profile }, locationRef: { name: 'example-location' }, powerState: 'On' },
    status: { phase: 'Pending', conditions, ...extra },
  };
}

const accepted = (at: string) => condition('Accepted', 'True', 'MachineAccepted', 'The request is valid and granted.', at);
const RESERVED = 'central-metal-reserved';
const PROFILE = 'general-purpose-24c-128g';
const allocationOnly = (at: string) => condition('Ready', 'False', 'AllocationOnly', 'The server is bound; Fleet does not install it.', at);
const TAKING_BACK = "The provider is taking this Machine's server back because its reservation was removed; this Machine will not be bound again.";
const TAKEN_BACK = "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again.";
const reclaimed = (message: string, at: string) => [accepted('2026-11-25T09:00:01Z'), condition('Bound', 'False', 'ReclaimedByProvider', message, at), condition('Ready', 'False', 'ReclaimedByProvider', message, at)];

const MACHINES: Record<string, RawMachine[]> = {
  'example-project-alpha': [
    machine('web-01', 'example-dc1-metal', 'general-purpose-24c-128g', '2026-11-20T09:00:00Z', [
      accepted('2026-11-20T09:00:02Z'),
      condition('RequestResolved', 'True', 'Resolved', 'The profile resolved to exact hardware.', '2026-11-20T09:00:02Z'),
      condition('Bound', 'True', 'MachineAllocationActive', "Device custody names this Machine's allocation.", '2026-11-20T09:00:05Z'),
      condition('Ready', 'True', 'SyntheticHandoffReady', 'The server is handed over.', '2026-11-20T09:20:00Z'),
    ], { phase: 'Ready', power: { state: 'On' } }),
    machine('old-01', 'standard-metal', 'general-purpose-24c-128g', '2026-11-10T09:00:00Z', [
      accepted('2026-11-10T09:00:02Z'),
      condition('RequestResolved', 'True', 'Resolved', 'The profile resolved to exact hardware.', '2026-11-10T09:00:02Z'),
      condition('Bound', 'True', 'MachineAllocationActive', "Device custody names this Machine's allocation.", '2026-11-10T09:00:05Z'),
      condition('Ready', 'False', 'ReleaseUnproven', 'Fleet cannot show that nothing ran on this server while it was bound, so it stays allocated until staff resolve it.', '2026-12-03T17:00:00Z'),
    ], { phase: 'Ready', power: { state: 'Off' } }, '2026-12-03T16:59:00Z'),
    machine('batch-01', 'gpu-metal', 'general-purpose-24c-128g', '2026-12-01T14:00:00Z', [
      accepted('2026-12-01T14:00:01Z'),
      condition('Bound', 'False', 'InsufficientCapacity', 'No matching server is currently available in Location "example-location".', '2026-12-01T14:00:01Z'),
    ]),
    machine('reserved-02', RESERVED, PROFILE, '2026-11-26T09:00:00Z', [
      accepted('2026-11-26T09:00:01Z'),
      condition('Bound', 'True', 'MachineAllocationActive', "Device custody names this Machine's allocation.", '2026-11-26T09:00:04Z'),
      allocationOnly('2026-11-26T09:00:04Z'),
    ]),
    machine('reserved-05', RESERVED, PROFILE, '2026-11-23T09:00:00Z', [
      accepted('2026-11-23T09:00:01Z'),
      condition('Bound', 'True', 'MachineAllocationActive', "Device custody names this Machine's allocation.", '2026-11-23T09:00:04Z'),
      allocationOnly('2026-11-23T09:00:04Z'),
    ]),
  ],
  'example-project-bravo': [
    machine('app-01', 'standard-metal', 'general-purpose-24c-128g', '2026-11-24T10:00:00Z', [
      accepted('2026-11-24T10:00:01Z'),
      condition('RequestResolved', 'True', 'Resolved', 'The profile resolved to exact hardware.', '2026-11-24T10:00:01Z'),
      condition('Bound', 'True', 'MachineAllocationActive', "Device custody names this Machine's allocation.", '2026-11-24T10:00:04Z'),
      condition('Ready', 'True', 'SyntheticHandoffReady', 'The server is handed over.', '2026-11-24T10:18:00Z'),
    ], { phase: 'Ready', power: { state: 'On' } }),
    machine('db-01', 'gpu-metal', 'general-purpose-24c-128g', '2026-12-02T08:30:00Z', [
      condition('Accepted', 'False', 'AccessNotGranted', 'No active assignment grants this class to the project.', '2026-12-02T08:30:01Z'),
    ]),
    machine('cache-01', 'standard-metal', 'memory-heavy-48c-512g', '2026-12-03T11:00:00Z', [
      condition('RequestResolved', 'False', 'ProfileNotFound', 'MachineProfile "memory-heavy-48c-512g" was not found.', '2026-12-03T11:00:01Z'),
      condition('Bound', 'False', 'MachineProfilePending', 'machineprofiles "memory-heavy-48c-512g" not found', '2026-12-03T11:00:01Z'),
    ]),
    machine('reserved-01', RESERVED, PROFILE, '2026-11-27T09:00:00Z', [
      accepted('2026-11-27T09:00:01Z'),
      condition('Bound', 'True', 'MachineAllocationActive', "Device custody names this Machine's allocation.", '2026-11-27T09:00:04Z'),
      allocationOnly('2026-11-27T09:00:04Z'),
    ]),
  ],
  'example-project-charlie': [
    machine('render-01', 'gpu-metal', 'general-purpose-24c-128g', '2026-11-28T16:45:00Z', [
      condition('Accepted', 'False', 'AccessNotGranted', 'No active assignment grants this class to the project.', '2026-11-28T16:45:01Z'),
    ]),
    machine('reserved-03', RESERVED, PROFILE, '2026-11-25T09:00:00Z', reclaimed(TAKING_BACK, '2026-12-04T10:00:00Z')),
    machine('reserved-04', RESERVED, PROFILE, '2026-11-21T09:00:00Z', reclaimed(TAKEN_BACK, '2026-12-02T10:00:00Z')),
  ],
};

/** A project's Machines, or the 403 the unreadable project answers with. */
export function fixtureProjectMachines(project: string): RawMachine[] {
  if (project === 'example-project-delta') throw new ApiError(403, `machines.metal.datumapis.com is forbidden: User "example-staff" cannot list resource "machines" in project "${project}"`);
  return structuredClone(MACHINES[project] ?? []);
}

/** Creates a Machine in a fixture project, kept until the page reloads; one of the same name answers 409. */
export function fixtureCreateMachine(project: string, request: Pick<RawMachine, 'metadata' | 'spec'>): RawMachine {
  const machines = fixtureProjectMachines(project);
  if (machines.some((m) => m.metadata.name === request.metadata.name)) throw new ApiError(409, `machines "${request.metadata.name}" already exists`);
  const created: RawMachine = { ...request, metadata: { ...request.metadata, namespace: request.metadata.namespace ?? 'default', generation: 1, resourceVersion: '1', creationTimestamp: new Date().toISOString() } };
  MACHINES[project] = [...(MACHINES[project] ?? []), created];
  return structuredClone(created);
}

const location = (name: string, display: string): ProjectLocation => ({
  metadata: { name, annotations: { 'kubernetes.io/display-name': display } },
  status: { conditions: [{ type: 'Ready', status: 'True', reason: 'Ready' }] },
});

/**
 * Each fixture project has example-location; Charlie, and the provider
 * project, where servers are registered, also have example-location-2.
 */
export function fixtureProjectLocations(project: string): ProjectLocation[] {
  if (project === 'example-project-charlie' || project === PROVIDER_PROJECT) return [location('example-location', 'Example Location'), location('example-location-2', 'Second Example Location')];
  return [location('example-location', 'Example Location')];
}

// deviceUID is the Device incarnation label Fleet stamps when the capacity records one (its registration annotation).
const allocation = (machine: string, project: string, capacity: { namespace: string; name: string }, device: string, createdAt: string, deviceUID?: string, phase = 'Active', reclaimed?: Pick<Condition, 'status' | 'reason'>): AllocationRecord => ({
  metadata: { name: `allocation-${machine}`, creationTimestamp: createdAt, ...(deviceUID && { labels: { 'fleet.datumapis.com/device-uid': deviceUID } }) },
  spec: {
    consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: project },
    machineCapacityRef: capacity,
    deviceRef: { name: device },
    machineRef: { namespace: 'default', name: machine },
    ...(machine.startsWith('reserved-') && { reservedOnly: true }),
  },
  status: { phase, ...(reclaimed && { conditions: [{ type: 'Reclaimed', ...reclaimed }] }) },
});

const PROVIDER = 'fleet-provider';

/**
 * The provider's MachineAllocations, in its phases (Pending, Active,
 * Releasing, Released): one Active per running Machine, naming the capacity
 * in fixtures.ts that the Servers page shows in use, and one Releasing for
 * the deleted old-01, on the server the Servers page shows being wiped.
 * The reserved-only ones show the take-back: Active for reserved-01, Active
 * with the take-back refused for reserved-02, Releasing while reserved-03's
 * server is taken back, and Released for reserved-04.
 */
export const FIXTURE_ALLOCATIONS: AllocationRecord[] = [
  allocation('web-01', 'example-project-alpha', { namespace: 'default', name: 'device-synthetic-example-srv-a01-01' }, 'example-srv-a01-01', '2026-11-20T09:00:04Z', 'synthetic-example-srv-a01-01'),
  allocation('app-01', 'example-project-bravo', { namespace: 'fleet-provider', name: 'central1-baremetal-02' }, 'synthetic-device-central-02', '2026-11-24T10:00:03Z'),
  allocation('old-01', 'example-project-alpha', { namespace: 'fleet-provider', name: 'central1-baremetal-08' }, 'synthetic-device-central-08', '2026-11-10T09:00:04Z', undefined, 'Releasing'),
  allocation('reserved-01', 'example-project-bravo', { namespace: PROVIDER, name: 'central1-baremetal-09' }, 'synthetic-device-central-09', '2026-11-27T09:00:03Z'),
  allocation('reserved-02', 'example-project-alpha', { namespace: PROVIDER, name: 'central1-baremetal-10' }, 'synthetic-device-central-10', '2026-11-26T09:00:03Z', undefined, 'Active', { status: 'False', reason: 'ReleaseUnproven' }),
  allocation('reserved-03', 'example-project-charlie', { namespace: PROVIDER, name: 'central1-baremetal-11' }, 'synthetic-device-central-11', '2026-11-25T09:00:03Z', undefined, 'Releasing', { status: 'True', reason: 'ReservationReleased' }),
  allocation('reserved-05', 'example-project-alpha', { namespace: PROVIDER, name: 'central1-baremetal-12' }, 'synthetic-device-central-12', '2026-11-23T09:00:03Z'),
  allocation('reserved-04', 'example-project-charlie', { namespace: PROVIDER, name: 'central1-baremetal-01' }, 'synthetic-device-central-01', '2026-11-21T09:00:03Z', undefined, 'Released', { status: 'True', reason: 'ReservationReleased' }),
];
