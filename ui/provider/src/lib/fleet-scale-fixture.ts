// A synthetic fleet of 2,000 servers over three sites, for the Servers list at
// fleet scale (asset-clarity slice P1). The preview selects it with
// `?fixture=fleet-scale`; tests import it directly. Every name, serial and
// address is made up. The mix is fixed by a seeded generator, so counts are
// the same on every load.

import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import type { RawMachineCapacity, RawMachineOffering } from '../types';
import { CAPACITY_POOL_LABEL } from '../types';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { quantityValue } from './profile-fit';
import type { AllocationRecord } from './reservation';
import type { RawServerStatus, ServerHealth, ServerHolderType, ServerStage } from './server-status';

export const FLEET_SCALE_SCENARIO = 'fleet-scale';

/** Whether the preview asked for this dataset. */
export const fleetScaleSelected = () => new URLSearchParams(globalThis.location?.search).get('fixture') === FLEET_SCALE_SCENARIO;

const SERVER_COUNT = 2000;
const PER_RACK = 20;

interface FacilityPlan { name: string; code: string; site: string; location: string; servers: number; pools: { pool: string; model: string; share: number }[] }

const SITES = [
  { name: 'example-site-east', code: 'us-east-1', displayName: 'US East' },
  { name: 'example-site-central', code: 'us-central-1', displayName: 'US Central' },
  { name: 'example-site-west-eu', code: 'eu-west-1', displayName: 'EU West' },
];

const FACILITIES: FacilityPlan[] = [
  { name: 'example-exc1', code: 'EXC1', site: 'example-site-east', location: 'us-east-1', servers: 600, pools: [{ pool: 'gpu-exc1', model: 'example-2u-gpu', share: 0.3 }, { pool: 'compute-exc1', model: 'example-1u-compute', share: 0.7 }] },
  { name: 'example-exb1', code: 'EXB1', site: 'example-site-central', location: 'us-central-1', servers: 600, pools: [{ pool: 'compute-exb', model: 'example-1u-compute', share: 1 }] },
  { name: 'example-exb2', code: 'EXB2', site: 'example-site-central', location: 'us-central-1', servers: 300, pools: [{ pool: 'storage-exb', model: 'example-2u-storage', share: 1 }] },
  { name: 'example-exa1', code: 'EXA1', site: 'example-site-west-eu', location: 'eu-west-1', servers: 500, pools: [{ pool: 'compute-exa1', model: 'example-1u-compute', share: 1 }] },
];

/**
 * Each model's hardware: what its sale records report (sockets, cores, memory, and a GPU model's GPUs), and what
 * BMC discovery reads from its Devices (the processor model, drives and network ports), and the profile its
 * sale records expect (none for a server not for sale), all synthetic.
 */
const MODELS: Record<string, { displayName: string; model: string; profile: string; cores: number; memory: string; cpu: string; drives: { count: number; bytes: number; protocol: string; media: string }; nics: { count: number; mbps: number }; gpus?: { count: number; model: string } }> = {
  'example-1u-compute': { displayName: 'Example 1U compute', model: 'EX-1U-C', profile: 'general-purpose-32c-256g', cores: 32, memory: '256Gi', cpu: 'Example EX-7313 16-Core Processor', drives: { count: 2, bytes: 960e9, protocol: 'NVMe', media: 'SSD' }, nics: { count: 2, mbps: 25_000 } },
  'example-2u-gpu': { displayName: 'Example 2U GPU', model: 'EX-2U-G', profile: 'gpu-4x-eg48', cores: 64, memory: '1Ti', cpu: 'Example EX-9334 32-Core Processor', drives: { count: 4, bytes: 3.84e12, protocol: 'NVMe', media: 'SSD' }, nics: { count: 2, mbps: 100_000 }, gpus: { count: 4, model: 'Example EG-48' } },
  'example-2u-storage': { displayName: 'Example 2U storage', model: 'EX-2U-S', profile: 'storage-dense-192tb', cores: 24, memory: '192Gi', cpu: 'Example EX-4310 12-Core Processor', drives: { count: 12, bytes: 16e12, protocol: 'SAS', media: 'HDD' }, nics: { count: 2, mbps: 25_000 } },
};

const OFFERING_NAMES: Record<string, string> = {
  'gpu-exc1': 'GPU metal · EXC1',
  'compute-exc1': 'Compute metal · EXC1',
  'compute-exb': 'Compute metal · EXB',
  'storage-exb': 'Storage metal · EXB',
  'compute-exa1': 'Compute metal · EXA1',
};

/** Customer projects, by resource name, with the label staff read. */
export const FLEET_SCALE_PROJECT_LABELS: Record<string, string> = {
  'example-scale-acme-web': 'Example Acme / Web',
  'example-scale-acme-batch': 'Example Acme / Batch',
  'example-scale-globex-ml': 'Example Globex / Training',
  'example-scale-initech-db': 'Example Initech / Databases',
  'example-scale-umbrella-ci': 'Example Umbrella / CI runners',
  'example-scale-hooli-edge': 'Example Hooli / Edge',
};
const PROJECTS = Object.keys(FLEET_SCALE_PROJECT_LABELS);

// A small seeded generator (mulberry32), so the mix is stable.
function generator(seed: number) {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = state;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

/** What each synthetic server is, chosen once per server by weight. */
type Kind =
  | 'unregistered' | 'unregistered-unracked' | 'unchecked' | 'not-qualified' | 'qualification-failed' | 'no-plan' | 'discovery-stale'
  | 'not-for-sale' | 'no-location' | 'available' | 'reserved' | 'in-use' | 'in-use-stale' | 'allocating' | 'releasing' | 'service' | 'operation' | 'retired';

const WEIGHTS: [Kind, number][] = [
  ['unregistered', 25], ['unregistered-unracked', 10], ['unchecked', 15], ['not-qualified', 30], ['qualification-failed', 12], ['no-plan', 8],
  ['discovery-stale', 20], ['not-for-sale', 60], ['no-location', 10], ['available', 300], ['reserved', 90], ['in-use', 1300],
  ['in-use-stale', 15], ['allocating', 10], ['releasing', 25], ['service', 15], ['operation', 10], ['retired', 45],
];
const TOTAL_WEIGHT = WEIGHTS.reduce((sum, [, weight]) => sum + weight, 0);

function pick(random: () => number): Kind {
  let roll = random() * TOTAL_WEIGHT;
  for (const [kind, weight] of WEIGHTS) {
    roll -= weight;
    if (roll < 0) return kind;
  }
  return 'in-use';
}

type Status = 'True' | 'False' | 'Unknown';
const condition = (type: string, status: Status, reason: string, message?: string) => ({ type, status, reason, ...(message && { message }) });
const PREPARED = condition('Prepared', 'True', 'Commissioned');
const HEALTHY = condition('Healthy', 'True', 'EvidenceCurrent');
const AVAILABLE = condition('Available', 'True', 'Available');
const held = (holder: string) => condition('Available', 'False', 'Held', `the holder is ${holder}`);

function conditionsFor(kind: Kind) {
  switch (kind) {
    case 'unchecked': return undefined;
    case 'not-qualified': return [condition('Prepared', 'False', 'NotCommissioned'), condition('Healthy', 'False', 'NotPrepared'), condition('Available', 'False', 'NotHealthy')];
    case 'qualification-failed': return [condition('Prepared', 'False', 'CommissioningFailed'), condition('Healthy', 'False', 'NotPrepared'), condition('Available', 'False', 'NotHealthy')];
    case 'no-plan': return [condition('Prepared', 'False', 'NoCurrentPlan'), condition('Healthy', 'False', 'NotPrepared'), condition('Available', 'False', 'NotHealthy')];
    case 'discovery-stale': return [PREPARED, condition('Healthy', 'False', 'DiscoveryNotCurrent'), condition('Available', 'False', 'NotHealthy')];
    case 'in-use-stale': return [PREPARED, condition('Healthy', 'False', 'DiscoveryNotCurrent'), held('Allocation')];
    case 'in-use': case 'allocating': return [PREPARED, HEALTHY, held('Allocation')];
    case 'releasing': return [PREPARED, HEALTHY, held('Release')];
    case 'service': return [PREPARED, HEALTHY, held('Service')];
    case 'operation': return [PREPARED, HEALTHY, held('None')];
    case 'retired': return [PREPARED, HEALTHY, held('Retired')];
    default: return [PREPARED, HEALTHY, AVAILABLE];
  }
}

const pad = (value: number, width = 2) => String(value).padStart(width, '0');

export interface FleetScaleFixture {
  physical: PhysicalRecord[];
  devices: Device[];
  capacities: RawMachineCapacity[];
  allocations: AllocationRecord[];
  offerings: RawMachineOffering[];
  /** Server summaries as Fleet's projector would write them for each kind of server; computedAt is filled in when read. */
  serverStatuses: RawServerStatus[];
}

type Summary = { stage: ServerStage; health: ServerHealth; reasons: string[]; summary: string; next?: string; heldBy?: ServerHolderType; phase?: string; operation?: boolean };

// The summary the projector writes for each kind (internal/serverstatus/verdict.go: stageOf, healthOf and the
// findings). The fixture's Devices carry no discovery evidence, so these are written out rather than derived;
// they follow the projector's rules for the records each kind stands for.
const BMC_PROBLEMS: [string, string, string][] = [
  ['BMCKeyNotApproved', "The management controller's TLS key has not been approved.", 'Approve the BMC key'],
  ['BMCUnreachable', "Fleet cannot reach the server's management controller.", 'Check the BMC address and its network'],
  ['DiscoveryNotCurrent', 'The last hardware read is older than Fleet allows.', 'Retry discovery'],
];

function summaryFor(kind: Kind, racked: boolean, random: () => number, machineName: string, project: string): Summary {
  const machine = `${machineName} in ${project}`;
  const [code, message, next] = BMC_PROBLEMS[Math.floor(random() * BMC_PROBLEMS.length)];
  switch (kind) {
    case 'unregistered': case 'unregistered-unracked':
      return { stage: racked ? 'Racked' : 'Received', health: 'OK', reasons: ['DiscoveryPending'], summary: 'BMC discovery has not read the server yet.', next: 'Wait for discovery, or retry it' };
    case 'unchecked': return { stage: 'Racked', health: 'Unknown', reasons: ['NotChecked'], summary: 'Fleet has not checked this server yet.' };
    case 'not-qualified': return { stage: 'Reachable', health: 'NeedsAction', reasons: ['NotCommissioned'], summary: 'The server has not been qualified.', next: 'Qualify the server' };
    case 'qualification-failed': return { stage: 'Reachable', health: 'NeedsAction', reasons: ['CommissioningFailed'], summary: 'The last qualification failed.', next: 'Check the qualification result, then qualify again' };
    case 'no-plan': return { stage: 'Reachable', health: 'NeedsAction', reasons: ['NoCurrentPlan'], summary: 'No approved qualification plan applies to the server.', next: 'Approve a qualification plan for it' };
    case 'discovery-stale': return { stage: 'Qualified', health: 'NeedsAction', reasons: [code], summary: message, next };
    case 'not-for-sale': return { stage: 'Qualified', health: 'OK', reasons: ['AllocationDisabled'], summary: 'The server is not for sale.', next: 'Put up for sale' };
    case 'no-location': return { stage: 'Qualified', health: 'NeedsAction', reasons: ['NoLocation'], summary: 'It has no Location, so no Machine can be given it.', next: 'Set its Location' };
    case 'available': return { stage: 'Offered', health: 'OK', reasons: ['Available'], summary: 'Free for any project with an offering for its pool.' };
    case 'reserved': return { stage: 'Offered', health: 'OK', reasons: ['Reserved'], summary: 'Only its project can use this server.' };
    case 'in-use': return { stage: 'InUse', health: 'OK', reasons: ['InUse'], summary: `Used by ${machine}.`, heldBy: 'Customer', phase: 'Active' };
    case 'in-use-stale': return { stage: 'InUse', health: 'NeedsAction', reasons: ['InUse', code], summary: `Used by ${machine}; ${message.charAt(0).toLowerCase()}${message.slice(1)}`, next, heldBy: 'Customer', phase: 'Active' };
    case 'allocating': return { stage: 'InUse', health: 'OK', reasons: ['Allocating'], summary: `Being allocated to ${machine}.`, heldBy: 'Customer', phase: 'Pending' };
    case 'releasing': return { stage: 'Releasing', health: 'OK', reasons: ['Releasing'], summary: `Released by ${project}, wiping after ${machineName} was deleted.`, heldBy: 'Release', phase: 'Releasing' };
    case 'service': return { stage: 'Qualified', health: 'OK', reasons: ['InService'], summary: 'Held for staff work.', heldBy: 'Service' };
    case 'operation': return { stage: 'Qualified', health: 'OK', reasons: ['OperationRunning'], summary: 'An operation is running on it.', operation: true };
    case 'retired': return { stage: 'Retired', health: 'OK', reasons: ['Retired'], summary: 'The server is retired.', heldBy: 'Retired' };
  }
}

/** Kinds BMC discovery has read: every one but a server never registered or not yet checked. */
const DISCOVERED = (kind: Kind) => kind !== 'unregistered' && kind !== 'unregistered-unracked' && kind !== 'unchecked';

function discoveryFor(name: string, model: (typeof MODELS)[string], kind: Kind, serial: number): NonNullable<Device['status']>['discovery'] {
  const endpoint = `https://bmc-${name}.example.invalid`;
  const off = kind === 'not-for-sale' || kind === 'retired' || serial % 11 === 0;
  return {
    lastAttemptAt: '2026-12-01T00:00:00Z',
    lastAttemptEndpoint: endpoint,
    inventory: {
      observedAt: '2026-12-01T00:00:00Z',
      endpoint,
      systems: [{
        id: 'System.Embedded.1',
        manufacturer: 'Example Maker',
        model: model.model,
        powerState: off ? 'Off' : 'On',
        processors: { model: model.cpu, sockets: 2, cores: model.cores, threads: model.cores * 2 },
        memoryMiB: (quantityValue(model.memory) ?? 0) / 2 ** 20,
        storage: { drives: Array.from({ length: model.drives.count }, (_, i) => ({ id: `Disk.${i}`, capacityBytes: model.drives.bytes, protocol: model.drives.protocol, mediaType: model.drives.media })) },
        networkInterfaces: Array.from({ length: model.nics.count }, (_, i) => ({ id: `NIC.${i + 1}`, linkStatus: 'LinkUp', speedMbps: model.nics.mbps })),
      }],
    },
  };
}

function build(): FleetScaleFixture {
  const random = generator(0x5eed);
  const meta = (name: string) => ({ name, namespace: INVENTORY_NAMESPACE, resourceVersion: '1' });
  const physical: PhysicalRecord[] = [
    ...SITES.map((site): PhysicalRecord => ({ kind: 'Site', metadata: meta(site.name), spec: { displayName: site.displayName, code: site.code, facilityRefs: FACILITIES.filter((f) => f.site === site.name).map((f) => ({ name: f.name })) } })),
    ...FACILITIES.map((facility): PhysicalRecord => ({ kind: 'Facility', metadata: meta(facility.name), spec: { displayName: facility.code, code: facility.code, locationRef: { name: facility.location } } })),
    // Two feeds per four racks; EXB2's supply ratings are not recorded, so its card says so rather than showing 0.
    ...FACILITIES.flatMap((facility) => Array.from({ length: Math.ceil(facility.servers / PER_RACK / 2) }, (_, index): PhysicalRecord => ({
      kind: 'PowerFeed',
      metadata: meta(`${facility.name}-feed-${pad(index + 1)}`),
      spec: { displayName: `${facility.code} feed ${index + 1}`, facilityRef: { name: facility.name }, ...(facility.code !== 'EXB2' && { supply: { type: 'AC', phase: 'three', voltageV: 415, currentA: 32 } }) },
    }))),
    ...Object.entries(MODELS).map(([name, model]): PhysicalRecord => ({ kind: 'DeviceType', metadata: meta(name), spec: { displayName: model.displayName, model: model.model, manufacturerRef: { name: 'example-maker' } } })),
  ];
  const devices: Device[] = [];
  const capacities: RawMachineCapacity[] = [];
  const allocations: AllocationRecord[] = [];
  const serverStatuses: RawServerStatus[] = [];
  let serial = 0;
  for (const facility of FACILITIES) {
    const racks = Math.ceil(facility.servers / PER_RACK);
    const site = facility.code.toLowerCase();
    for (let r = 0; r < racks; r++) {
      const rack = `${facility.name}-rack-${String.fromCharCode(65 + Math.floor(r / 20))}${pad((r % 20) + 1)}`;
      const rackLabel = `${String.fromCharCode(65 + Math.floor(r / 20))}${pad((r % 20) + 1)}`;
      physical.push({ kind: 'Rack', metadata: meta(rack), spec: { displayName: `Rack ${rackLabel}`, facilityRef: { name: facility.name }, heightUnits: 42 } });
      // Each rack holds one pool's model, so a rack reads as one kind of server.
      const cut = r / racks;
      let share = 0;
      const plan = facility.pools.find((p) => (share += p.share) > cut) ?? facility.pools[facility.pools.length - 1];
      const model = MODELS[plan.model];
      for (let u = 0; u < PER_RACK && r * PER_RACK + u < facility.servers; u++) {
        serial++;
        const kind = pick(random);
        const racked = kind !== 'unregistered-unracked';
        // A server still on the receiving dock has a serial-based name, so nothing points it at a facility.
        const name = racked ? `srv-${site}-${rackLabel.toLowerCase()}-${pad(u + 1)}` : `srv-dock-${pad(serial, 4)}`;
        devices.push({
          metadata: { name, namespace: INVENTORY_NAMESPACE, uid: `uid-${name}`, resourceVersion: '1' },
          spec: {
            claimRef: { name: `claim-${name}` },
            deviceTypeRef: { name: plan.model },
            function: 'server',
            identity: { manufacturer: 'Example Maker', model: model.model, serial: `EXS${pad(serial, 6)}` },
            displayName: racked ? `${rackLabel.toLowerCase()}-${pad(u + 1)}.${site}` : `dock-${pad(serial, 4)}`,
            bmc: { endpoint: `https://bmc-${name}.example.invalid` },
            ...(racked && { reportedPlacement: { revision: 1, observedAt: '2026-11-01T00:00:00Z', reason: 'Racked', reference: 'synthetic', facilityRef: { name: facility.name }, rackRef: { name: rack }, position: 2 + u * 2, height: 1 } }),
          },
          // What BMC discovery read, for every server it has reached. The power state follows from the kind and the
          // serial, never from the generator, so adding it leaves every other value the fixture draws unchanged.
          ...(DISCOVERED(kind) && { status: { discovery: discoveryFor(name, model, kind, serial) } }),
        });
        const registered = kind !== 'unregistered' && kind !== 'unregistered-unracked';
        const project = PROJECTS[Math.floor(random() * PROJECTS.length)];
        const said = summaryFor(kind, racked, random, `m-${name}`, project);
        serverStatuses.push({
          metadata: { name, namespace: INVENTORY_NAMESPACE },
          status: {
            displayName: racked ? `${rackLabel.toLowerCase()}-${pad(u + 1)}.${site}` : `dock-${pad(serial, 4)}`,
            deviceRef: { name },
            ...(registered && { machineCapacityRef: { name: `cap-${name}` } }),
            stage: said.stage,
            health: said.health,
            reasons: said.reasons.map((reason) => ({ reason })),
            summary: said.summary,
            ...(said.next && { next: said.next }),
            forSale: registered && kind !== 'not-for-sale',
            heldBy: { type: said.heldBy ?? 'None', ...((said.heldBy === 'Customer' || said.heldBy === 'Release') && { project, machine: { namespace: 'default', name: `m-${name}` }, allocationPhase: said.phase }) },
            ...(said.operation && { operation: { kind: 'DevicePowerOperation', name: `power-${name}`, phase: 'Dispatched' } }),
            ...(racked && { placement: { facility: facility.name, rack, position: 2 + u * 2 } }),
            model: model.model,
            pool: plan.pool,
            location: facility.location,
            computedAt: '',
          },
        });
        if (!registered) continue;
        const conditions = conditionsFor(kind);
        const reserved = kind === 'reserved' || (kind === 'in-use' && random() < 0.1);
        capacities.push({
          metadata: {
            name: `cap-${name}`,
            namespace: INVENTORY_NAMESPACE,
            labels: { [CAPACITY_POOL_LABEL]: plan.pool },
            annotations: { 'fleet.datumapis.com/registration-device-uid': `uid-${name}` },
            resourceVersion: '1',
          },
          spec: {
            deviceClaimRef: { name: `${name}-install` },
            deviceRef: { name },
            ...(kind !== 'no-location' && { locationRef: { name: facility.location } }),
            allocationPolicy: kind === 'not-for-sale' ? 'Disabled' : 'Enabled',
            cleaningPolicyRef: { name: 'synthetic-tenant-reuse-v1' },
            reclaimPolicy: 'Retain',
            reservationReleasePolicy: 'Retain',
            ...(kind !== 'not-for-sale' && { expectedMachineProfileRef: { name: model.profile } }),
            ...(reserved && { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: project } }),
          },
          ...(conditions && { status: { hardware: { cpu: { architecture: 'amd64', sockets: 2, cores: model.cores, threads: model.cores * 2 }, memory: { capacity: model.memory }, ...(model.gpus && { gpus: Array.from({ length: model.gpus.count }, (_, i) => ({ name: `gpu${i}`, vendor: 'Example', model: model.gpus!.model })) }) }, conditions } }),
        });
        const phase = kind === 'allocating' ? 'Pending' : kind === 'releasing' ? 'Releasing' : kind === 'in-use' || kind === 'in-use-stale' ? 'Active' : undefined;
        if (phase !== undefined) {
          allocations.push({
            metadata: { name: `allocation-${name}`, creationTimestamp: '2026-11-15T09:00:00Z', labels: { 'fleet.datumapis.com/device-uid': `uid-${name}` } },
            spec: {
              consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: project },
              machineCapacityRef: { namespace: INVENTORY_NAMESPACE, name: `cap-${name}` },
              deviceRef: { name },
              machineRef: { namespace: 'default', name: `m-${name}` },
            },
            status: { ...(phase !== 'Pending' && { phase }) },
          });
        }
      }
    }
  }
  const offerings: RawMachineOffering[] = Object.entries(OFFERING_NAMES).map(([pool, displayName]) => ({
    metadata: { name: pool, resourceVersion: '1', annotations: { 'kubernetes.io/display-name': displayName }, creationTimestamp: '2026-11-01T00:00:00Z' },
    spec: {
      profilePolicy: { allowedProfiles: [], customProfiles: { enabled: false } },
      access: { consoleModes: [], powerControl: true },
      capacity: { machineCapacities: { namespace: INVENTORY_NAMESPACE, selector: { matchLabels: { [CAPACITY_POOL_LABEL]: pool } } } },
    },
  }));
  if (devices.length !== SERVER_COUNT) throw new Error(`fleet-scale fixture built ${devices.length} servers, not ${SERVER_COUNT}`);
  return { physical, devices, capacities, allocations, offerings, serverStatuses };
}

let built: FleetScaleFixture | undefined;

/** The dataset, built on first use. */
export function fleetScaleFixture(): FleetScaleFixture {
  return (built ??= build());
}

/** The summaries, computed now, so they read as current. */
export function fleetScaleServerStatuses(now = Date.now()): RawServerStatus[] {
  const computedAt = new Date(now).toISOString().replace(/\.\d{3}Z$/, 'Z');
  return fleetScaleFixture().serverStatuses.map((item) => ({ ...item, status: { ...item.status!, computedAt } }));
}
