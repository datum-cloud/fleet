// Synthetic consumer projects, their Machines and the provider's
// MachineAllocations for fixture builds (VITE_FLEET_FIXTURES=true). Loaded
// lazily, so a normal build does not carry them. Together with the offerings
// and capacities in fixtures.ts they cover each state the Machines tab
// derives: a bound Machine, one waiting for capacity, one in a project no
// assignment grants its offering to, one whose offering is suspended, one
// asking for a profile the offering lacks, and one unreadable project.

import { ApiError } from './api';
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

function machine(name: string, machineClass: string, profile: string, createdAt: string, conditions: Condition[], extra: Partial<NonNullable<RawMachine['status']>> = {}): RawMachine {
  return {
    metadata: { name, namespace: 'default', generation: 1, creationTimestamp: createdAt },
    spec: { machineClassRef: { name: machineClass }, machineProfileRef: { name: profile }, locationRef: { name: 'example-location' }, powerState: 'On' },
    status: { phase: 'Pending', conditions, ...extra },
  };
}

const accepted = (at: string) => condition('Accepted', 'True', 'MachineAccepted', 'The request is valid and granted.', at);

const MACHINES: Record<string, RawMachine[]> = {
  'example-project-alpha': [
    machine('web-01', 'standard-metal', 'general-purpose-24c-128g', '2026-11-20T09:00:00Z', [
      accepted('2026-11-20T09:00:02Z'),
      condition('RequestResolved', 'True', 'Resolved', 'The profile resolved to exact hardware.', '2026-11-20T09:00:02Z'),
      condition('Bound', 'True', 'MachineAllocationActive', "Device custody names this Machine's allocation.", '2026-11-20T09:00:05Z'),
      condition('Ready', 'True', 'SyntheticHandoffReady', 'The server is handed over.', '2026-11-20T09:20:00Z'),
    ], { phase: 'Ready', power: { state: 'On' } }),
    machine('batch-01', 'gpu-metal', 'general-purpose-24c-128g', '2026-12-01T14:00:00Z', [
      accepted('2026-12-01T14:00:01Z'),
      condition('Bound', 'False', 'InsufficientCapacity', 'No matching machine is currently available.', '2026-12-01T14:00:01Z'),
    ]),
  ],
  'example-project-bravo': [
    machine('db-01', 'gpu-metal', 'general-purpose-24c-128g', '2026-12-02T08:30:00Z', [
      condition('Accepted', 'False', 'AccessNotGranted', 'No active assignment grants this class to the project.', '2026-12-02T08:30:01Z'),
    ]),
    machine('cache-01', 'standard-metal', 'memory-heavy-48c-512g', '2026-12-03T11:00:00Z', [
      condition('Bound', 'False', 'MachineProfilePending', 'machineprofiles "memory-heavy-48c-512g" not found', '2026-12-03T11:00:01Z'),
    ]),
  ],
  'example-project-charlie': [
    machine('render-01', 'gpu-metal', 'general-purpose-24c-128g', '2026-11-28T16:45:00Z', [
      condition('Accepted', 'False', 'AccessNotGranted', 'No active assignment grants this class to the project.', '2026-11-28T16:45:01Z'),
    ]),
  ],
};

/** A project's Machines, or the 403 the unreadable project answers with. */
export function fixtureProjectMachines(project: string): RawMachine[] {
  if (project === 'example-project-delta') throw new ApiError(403, `machines.metal.datumapis.com is forbidden: User "example-staff" cannot list resource "machines" in project "${project}"`);
  return structuredClone(MACHINES[project] ?? []);
}

export const FIXTURE_ALLOCATIONS: AllocationRecord[] = [
  {
    metadata: { name: 'allocation-web-01', creationTimestamp: '2026-11-20T09:00:04Z' },
    spec: {
      consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'example-project-alpha' },
      machineCapacityRef: { namespace: 'fleet-provider', name: 'central1-baremetal-02' },
      deviceRef: { name: 'synthetic-device-central-02' },
      machineRef: { namespace: 'default', name: 'web-01' },
    },
    status: { phase: 'Active' },
  },
];
