import { ApiError } from './api-error';
import { fixtureOperatingSystem, installMachines, installStore } from './install-fixtures';
import { MACHINE_FINALIZER } from '../../../shared/fleet-api';
import type { PowerState } from '../../../shared/fleet-api';
import type { RawMachine, RawMachineClass, RawMachineProfile } from '../types';

// How long the fixture server takes to report a requested power state.
const FIXTURE_POWER_DELAY_MS = 4_000;

// Synthetic machines used while the Fleet API cannot be read
// (VITE_FLEET_FIXTURES=true). Class, profile and location names come from
// config/standalone/fixtures.yaml, and each status is what Fleet's standalone
// runner writes (internal/standalone/runner.go): a powered-off handoff, a machine
// waiting for capacity, and a deleted machine still held by the release
// finalizer. A fourth machine is still connecting a second network interface,
// so the list's Address column and the detail page's network have data. A
// fifth is on and has an install running. install-fixtures.ts adds a Machine
// for every other state of the Operating system slot, and more servers and machines without one.
// Addresses are documentation ranges (RFC 5737, RFC 3849).

const SPEC = {
  machineClassRef: { name: 'standard-metal' },
  machineProfileRef: { name: 'general-purpose-24c-128g' },
  locationRef: { name: 'us-central-1' },
} as const;

const PLACEMENT = { locationRef: { name: 'us-central-1' } };

// What the requested-hardware projector pins from the exact profile; the
// same on every machine here because they share one profile.
const REQUESTED: NonNullable<RawMachine['status']>['requestedHardware'] = {
  cpu: { architecture: 'amd64', cores: 24 },
  memory: { capacity: '128Gi' },
  source: {
    machineGeneration: 1,
    profileRef: { name: 'general-purpose-24c-128g' },
    profileGeneration: 1,
    profileDigest: 'sha256:0000000000000000000000000000000000000000000000000000000000000000',
  },
};
const REQUEST_RESOLVED = { type: 'RequestResolved', status: 'True', reason: 'Resolved' } as const;

const BOUND_STATUS: NonNullable<RawMachine['status']> = {
  phase: 'Ready',
  placement: PLACEMENT,
  acceptedProfileRef: { name: 'general-purpose-24c-128g' },
  requestedHardware: REQUESTED,
  allocatedHardware: {
    observedAt: '2026-11-05T12:00:00Z',
    hardware: {
      cpu: { architecture: 'amd64', sockets: 2, cores: 24, threads: 48 },
      memory: { capacity: '128Gi' },
    },
  },
  power: { state: 'Off', observedAt: new Date(Date.now() - 60_000).toISOString() },
  conditions: [
    { type: 'Accepted', status: 'True', reason: 'SyntheticFixtureAccepted' },
    { type: 'Bound', status: 'True', reason: 'ExclusiveBinding' },
    { type: 'NetworkReady', status: 'True', reason: 'NoAttachmentsRequired' },
    { type: 'Ready', status: 'True', reason: 'PoweredOffHandoff' },
    REQUEST_RESOLVED,
  ],
};

export const FIXTURE_MACHINES: RawMachine[] = [
  {
    metadata: {
      name: 'example',
      namespace: 'default',
      uid: 'uid-example',
      creationTimestamp: '2026-11-05T11:58:00Z',
      finalizers: [MACHINE_FINALIZER],
    },
    spec: SPEC,
    status: BOUND_STATUS,
  },
  {
    metadata: {
      name: 'build-runner',
      namespace: 'default',
      uid: 'uid-build-runner',
      creationTimestamp: '2026-11-06T09:15:00Z',
      finalizers: [MACHINE_FINALIZER],
    },
    spec: SPEC,
    status: {
      phase: 'Pending',
      placement: PLACEMENT,
      requestedHardware: REQUESTED,
      conditions: [
        { type: 'Accepted', status: 'True', reason: 'SyntheticFixtureAccepted' },
        {
          type: 'Bound',
          status: 'False',
          reason: 'InsufficientCapacity',
          message: 'The only synthetic machine is allocated to another consumer.',
        },
        { type: 'Ready', status: 'False', reason: 'InsufficientCapacity' },
        REQUEST_RESOLVED,
      ],
    },
  },
  {
    metadata: {
      name: 'old-worker',
      namespace: 'default',
      uid: 'uid-old-worker',
      creationTimestamp: '2026-10-20T08:00:00Z',
      deletionTimestamp: '2026-11-05T12:30:00Z',
      finalizers: [MACHINE_FINALIZER],
    },
    spec: SPEC,
    status: BOUND_STATUS,
  },
  {
    metadata: {
      name: 'web-1',
      namespace: 'default',
      uid: 'uid-web-1',
      creationTimestamp: '2026-11-04T16:40:00Z',
      finalizers: [MACHINE_FINALIZER],
    },
    spec: { ...SPEC, powerState: 'On' },
    status: {
      ...BOUND_STATUS,
      phase: 'Pending',
      // Asked to turn on a minute ago; the server hasn't reached it yet.
      power: { ...BOUND_STATUS.power, state: 'Off', pendingSince: new Date(Date.now() - 60_000).toISOString() },
      network: {
        interfaces: [
          {
            name: 'primary',
            network: { apiGroup: 'networking.datumapis.com', kind: 'Network', namespace: 'default', name: 'production' },
            addresses: [
              { address: '192.0.2.10', family: 'IPv4', primary: true },
              { address: '2001:db8::10', family: 'IPv6' },
            ],
            conditions: ['Allocated', 'Prepared', 'Programmed'].map((type) => ({ type, status: 'True' as const, reason: 'Reported' })),
          },
          {
            name: 'storage',
            network: { apiGroup: 'networking.datumapis.com', kind: 'Network', namespace: 'default', name: 'storage' },
            // The network's three attach conditions, as Fleet copies them: no address yet.
            conditions: [
              { type: 'Allocated', status: 'Unknown', reason: 'NotReported', lastTransitionTime: '2026-11-05T12:00:00Z' },
              { type: 'Prepared', status: 'Unknown', reason: 'NotReported' },
              { type: 'Programmed', status: 'Unknown', reason: 'NotReported' },
            ],
          },
        ],
      },
      conditions: [
        { type: 'Accepted', status: 'True', reason: 'SyntheticFixtureAccepted' },
        { type: 'Bound', status: 'True', reason: 'ExclusiveBinding' },
        { type: 'NetworkReady', status: 'False', reason: 'NetworkPending', message: 'Interface storage is waiting for an address.' },
        { type: 'Ready', status: 'False', reason: 'NetworkPending' },
        REQUEST_RESOLVED,
      ],
    },
  },
  {
    metadata: {
      name: 'train-03',
      namespace: 'default',
      uid: 'uid-train-03',
      creationTimestamp: '2026-12-08T09:00:00Z',
      finalizers: [MACHINE_FINALIZER],
    },
    spec: { ...SPEC, powerState: 'On' },
    status: {
      ...BOUND_STATUS,
      power: { state: 'On', observedAt: new Date(Date.now() - 30_000).toISOString() },
      // The server's own addresses, from the provider's inventory.
      addresses: [
        { address: '203.0.113.30', prefixLength: 24, family: 'IPv4', primary: true },
        { address: '2001:db8:30::30', prefixLength: 64, family: 'IPv6' },
      ],
    },
  },
];

// Machines created in fixture mode are kept in memory until the page reloads.
// A new machine has no status, so it lists as Pending, as it would before
// Fleet admits it.
const machines = [...FIXTURE_MACHINES, ...installMachines(SPEC, BOUND_STATUS)];
const SEEDED = machines.length;

export const fixtureMachines = {
  // Each Machine with the OS status Fleet's projector would write now.
  list: (): RawMachine[] =>
    machines.map((machine) => {
      const operatingSystem = fixtureOperatingSystem(machine, fixtureInstalls.list());
      return operatingSystem && machine.status ? { ...machine, status: { ...machine.status, operatingSystem } } : machine;
    }),
  create: (machine: RawMachine): RawMachine => {
    if (machines.some((c) => c.metadata.name === machine.metadata.name)) {
      throw new ApiError(409, `machines "${machine.metadata.name}" already exists`);
    }
    const created = {
      ...machine,
      metadata: { ...machine.metadata, uid: `uid-${machine.metadata.name}`, creationTimestamp: new Date().toISOString() },
    };
    machines.push(created);
    return created;
  },
  // Power records the setting now and reports it a few seconds later, so the
  // page shows Powering on or off until then.
  setPower: (name: string, state: PowerState): void => {
    const index = machines.findIndex((c) => c.metadata.name === name);
    if (index === -1) throw new ApiError(404, `machines "${name}" not found`);
    const machine = machines[index];
    const power = machine.status?.power;
    machines[index] = {
      ...machine,
      spec: { ...machine.spec, powerState: state },
      ...(machine.status && power && power.state !== state && { status: { ...machine.status, power: { ...power, pendingSince: new Date().toISOString() } } }),
    };
    setTimeout(() => {
      const i = machines.findIndex((c) => c.metadata.name === name);
      const machine = machines[i];
      if (i === -1 || machine.spec.powerState !== state || !machine.status?.power) return;
      machines[i] = { ...machine, status: { ...machine.status, power: { state, observedAt: new Date().toISOString() } } };
    }, FIXTURE_POWER_DELAY_MS);
  },
  restart: (name: string, request: string): void => {
    const index = machines.findIndex((c) => c.metadata.name === name);
    if (index === -1) throw new ApiError(404, `machines "${name}" not found`);
    machines[index] = { ...machines[index], spec: { ...machines[index].spec, restartRequest: request } };
  },
  // Releasing keeps the Machine until Fleet frees its capacity and removes the
  // finalizer; nothing does that in fixture mode, so it stays Releasing.
  release: (name: string): void => {
    const index = machines.findIndex((c) => c.metadata.name === name);
    if (index === -1) throw new ApiError(404, `machines "${name}" not found`);
    const machine = machines[index];
    if (machine.metadata.deletionTimestamp) return;
    machines[index] = {
      ...machine,
      metadata: { ...machine.metadata, deletionTimestamp: new Date().toISOString() },
    };
  },
};

// Installs requested in fixture mode are kept in memory too, and run by
// themselves to Ready. A machine then names its finished install, as Fleet does.
// One for a machine without a server waits until the page reloads.
export const fixtureInstalls = installStore({
  hasServer: (name) => !!machines.find((c) => c.metadata.name === name)?.status?.allocatedHardware,
  onInstalled: (name, installation) => {
    const index = machines.findIndex((c) => c.metadata.name === name);
    if (index === -1) return;
    machines[index] = {
      ...machines[index],
      status: { ...machines[index].status, currentInstallationRef: { name: installation } },
    };
  },
});

// A consumer project's catalog: standard-metal published from the provider
// project with two profiles, and a second class whose publication has not
// resolved.
const PUBLISHER = { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'datum-cloud' };

export const FIXTURE_CLASSES: RawMachineClass[] = [
  {
    metadata: { name: 'standard-metal' },
    spec: { source: { publisherRef: PUBLISHER, machineOfferingRef: { name: 'standard-metal' } } },
    status: {
      evaluatedRevision: 'class-revision-example',
      resolvedClass: {
        profilePolicy: {
          allowedProfiles: [{ name: 'general-purpose-24c-128g' }, { name: 'accelerated-32c-256g' }],
          customProfiles: { enabled: false },
        },
        access: { consoleModes: [], powerControl: true },
        locations: [{ name: 'us-central-1' }],
      },
      conditions: [{ type: 'SourceResolved', status: 'True' }],
    },
  },
  {
    metadata: { name: 'high-memory-metal' },
    spec: { source: { publisherRef: PUBLISHER, machineOfferingRef: { name: 'high-memory-metal' } } },
    status: { conditions: [{ type: 'SourceResolved', status: 'Unknown' }] },
  },
];

export const FIXTURE_PROFILES: RawMachineProfile[] = [
  {
    metadata: { name: 'general-purpose-24c-128g' },
    spec: { cpu: { architecture: 'amd64', cores: 24 }, memory: { capacity: '128Gi' } },
  },
  {
    metadata: { name: 'accelerated-32c-256g' },
    spec: {
      cpu: { architecture: 'amd64', cores: 32 },
      memory: { capacity: '256Gi' },
      gpus: { count: { exact: 4 }, vendor: 'nvidia' },
    },
  },
];

// Projects for the Machines page's other states, by name. Any other project has
// the machines and classes above.
const EMPTY_PROJECTS = ['no-machines', 'no-offerings', 'offerings-fail'];

/** The project's machines. An empty project lists only those deployed since the page loaded. */
export function fixtureProjectMachines(projectId: string): RawMachine[] {
  if (projectId === 'no-access') throw new ApiError(403, 'synthetic refusal');
  if (projectId === 'machines-fail') throw new ApiError(500, 'synthetic failure');
  const list = fixtureMachines.list();
  return EMPTY_PROJECTS.includes(projectId) ? list.slice(SEEDED) : list;
}

export function fixtureProjectClasses(projectId: string): RawMachineClass[] {
  if (projectId === 'offerings-fail') throw new ApiError(500, 'synthetic failure');
  return projectId === 'no-offerings' || projectId === 'nothing-to-deploy' ? [] : FIXTURE_CLASSES;
}
