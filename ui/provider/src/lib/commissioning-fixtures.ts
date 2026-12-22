// Synthetic Qualify facts for the fixture preview and the screenshots,
// chosen by the address: `?fixture=qualify-<scenario>`. Nothing here is sent
// anywhere. A scenario applies to whichever server's dialog opens, so the
// preview needs no Device of its own per state; without one the dialog reads
// the preview's records as they are.
import { LABEL_DEVICE_UID, type Device, type DeviceCustody } from '../../../shared/fleet-api';
import type { CommissioningPlan, QualifyFacts } from './commissioning';
import { FIXTURE_INVENTORY_CAPACITIES } from './fixtures';
import { FIXTURE_NAMES, inventoryFixture } from './inventory-fixtures';
import type { RawOperation } from './operations';
import type { AllocationRecord } from './reservation';

const SCENARIOS = ['ready', 'waiting', 'wiped', 'no-plan', 'no-image', 'ambiguous', 'blocked', 'not-active', 'old-plan', 'no-interface', 'adopted', 'unreadable', 'running', 'passed', 'failed', 'refused'] as const;
export type QualifyScenario = (typeof SCENARIOS)[number];

/** The Qualify state the address asks the preview for. */
export function qualifyScenario(): QualifyScenario | undefined {
  const name = new URLSearchParams(globalThis.location?.search).get('fixture')?.replace(/^qualify-/, '');
  return SCENARIOS.find(item => item === name);
}

const MODEL_LABEL = 'fleet.datumapis.com/hardware-model';
/** The importer's labels, which together name one record. */
const IMPORTED = { 'netbox.miloapis.com/source': 'example-source', 'netbox.miloapis.com/type': 'dcim.device', 'netbox.miloapis.com/id': '1013' };
const KEY = 'ab'.repeat(32);
const plan = (name: string, method: string | undefined = 'HTTPSBootBurnIn', labels: Record<string, string> = { [MODEL_LABEL]: 'example-r1' }): CommissioningPlan => ({
  metadata: { name, namespace: 'default', uid: `synthetic-plan-${name}`, generation: 1 },
  spec: {
    creator: { username: 'plan-author@example.com' },
    deviceSelector: { matchLabels: labels },
    content: {
      inspection: { cpu: { architecture: 'amd64', cores: 64 }, memory: { capacity: '512Gi' }, disks: { count: 2, minCapacity: '400Gi' }, interfaces: { count: 2 } },
      burnIn: { ...(method && { method }), image: { name: 'fleet-burnin', digest: `sha256:${'0'.repeat(64)}` }, duration: '10m0s' },
    },
  },
});

/** What this page asked for; it stays in memory. */
const created: RawOperation[] = [];
const plansCreated: CommissioningPlan[] = [];
export const addFixturePlan = (item: CommissioningPlan) => { plansCreated.push(item); };
const MIN = 60_000;
const at = (now: number, minutesAgo: number) => new Date(now - minutesAgo * MIN).toISOString();

function ended(suffix: string, now: number, status: RawOperation['status']): RawOperation {
  const device = FIXTURE_NAMES.availableServer;
  return {
    metadata: { name: `${device}-commission-${suffix}`, namespace: 'default', uid: `synthetic-${suffix}`, creationTimestamp: at(now, 31) },
    spec: { deviceRef: { name: device }, creator: { username: 'staff@example.com' }, authority: { serviceRequest: { reason: 'New delivery, ready to qualify' } } },
    status,
  };
}

/** The qualifications the scenario shows, and those requested on this page. */
export function fixtureCommissionings(now: number): RawOperation[] {
  const run = { admittedAt: at(now, 30), deadline: at(now, -50), finishedAt: at(now, 4) };
  const scenario = qualifyScenario();
  return [
    ...created,
    ...(scenario === 'running' ? [ended('x7r2k', now, { phase: 'Dispatched', admittedAt: at(now, 6), deadline: at(now, -64) })] : []),
    ...(scenario === 'passed' ? [ended('p4s8d', now, { phase: 'Succeeded', ...run, evidence: { result: 'Passed' } })] : []),
    ...(scenario === 'failed' ? [ended('f2l9m', now, { phase: 'Succeeded', ...run, evidence: { result: 'Failed', failedPhase: 'Inspect', mismatches: ['memory is 384Gi, the plan expects 512Gi', 'disks: 1, the plan expects 2'] } })] : []),
    ...(scenario === 'refused' ? [ended('r6j3c', now, { phase: 'Failed', reason: 'PlanNotCurrent', message: 'the Device has no current plan (NoCurrentPlan)', finishedAt: at(now, 30) })] : []),
  ];
}

export function addFixtureCommissioning(body: { metadata: { generateName: string; namespace: string; labels: Record<string, string> }; spec: RawOperation['spec'] }): RawOperation {
  const raw: RawOperation = { metadata: { ...body.metadata, name: `${body.metadata.generateName}${Math.random().toString(36).slice(2, 7)}`, uid: crypto.randomUUID(), creationTimestamp: new Date().toISOString() }, spec: body.spec, status: { phase: 'Pending' } };
  created.unshift(raw);
  return raw;
}

/** The Device with discovery that matches it, as a server ready to qualify has. */
function discovered(device: Device): Device {
  const endpoint = device.spec.bmc?.endpoint ?? 'https://192.0.2.90:443';
  const systemUUID = device.spec.identity.systemUUID ?? '00000000-0000-4000-8000-000000000090';
  const observedAt = new Date().toISOString();
  return {
    ...device,
    metadata: { ...device.metadata, generation: 1, labels: { ...device.metadata.labels, [MODEL_LABEL]: 'example-r1', ...IMPORTED } },
    spec: { ...device.spec, bmc: { endpoint }, identity: { ...device.spec.identity, systemUUID } },
    status: {
      conditions: [{ type: 'IdentityMatched', status: 'True', observedGeneration: 1, reason: 'Matched', message: '' }] as NonNullable<Device['status']>['conditions'],
      discovery: {
        tls: { observedAt, endpoint, publicKeySHA256: KEY },
        inventory: { observedAt, endpoint, systems: [{ id: 'System.1', uuid: systemUUID, processors: { cores: 64, threads: 128, sockets: 2 }, memoryMiB: 524_288, storage: { drives: [{ id: 'disk-0', capacityBytes: 480e9 }, { id: 'disk-1', capacityBytes: 480e9 }, { id: 'usb-0', protocol: 'USB' }, { id: 'usb-1', protocol: 'USB' }] }, networkInterfaces: [{ id: 'nic-0' }, { id: 'nic-1' }] }] },
      },
    },
  };
}

export async function fixtureQualifyFacts(name: string): Promise<QualifyFacts> {
  const scenario = qualifyScenario();
  const listed = inventoryFixture.devices.find(device => device.metadata.name === name) ?? null;
  const custody = await (await import('./operation-fixtures')).fixtureCustodyWithOperation(name);
  const digest = `sha256:${'1'.repeat(64)}`;
  const facts: QualifyFacts = {
    summary: { value: listed && { metadata: { name, namespace: 'default' }, status: { stage: 'Reachable', health: 'NeedsAction', heldBy: { type: 'None' }, deviceRef: { name, uid: listed.metadata.uid }, computedAt: new Date().toISOString(), ...(scenario !== 'no-image' && { burnInImageDigest: digest }) } } },
    device: { value: listed },
    custody: { value: custody },
    requests: { value: fixtureCommissionings(Date.now()).filter(item => item.spec.deviceRef.name === name) },
    plans: { value: [plan('example-r1-burnin-v1')] },
    devices: { value: inventoryFixture.devices },
    capacities: { value: FIXTURE_INVENTORY_CAPACITIES },
    allocations: { value: [] as AllocationRecord[] },
  };
  if (!scenario || !listed) return facts;
  const device = discovered(listed);
  facts.device = { value: device };
  facts.devices = { value: inventoryFixture.devices.map(item => (item.metadata.name === name ? device : item)) };
  switch (scenario) {
    case 'waiting': return { ...facts, device: { value: { ...device, status: undefined } }, devices: { error: 'Permission denied (403)' }, capacities: { error: 'Read failed (503)' } };
    case 'wiped': return {
      ...facts,
      capacities: { value: FIXTURE_INVENTORY_CAPACITIES.map(item => item.spec.deviceRef?.name === name ? { ...item, spec: { ...item.spec, httpsInstall: { bootInterface: 'eth0', targetDiskSerial: 'SYNTH-DISK-1' } } } : item) },
      custody: { value: { metadata: { name, namespace: 'default', labels: { [LABEL_DEVICE_UID]: device.metadata.uid! } }, spec: { deviceRef: { name }, holder: { type: 'None' }, fence: 3, held: { allocation: 'synthetic-allocation' }, lastResult: { kind: 'DeviceWipe', name: 'synthetic-wipe', fence: 3, phase: 'Succeeded', finishedAt: at(Date.now(), 90) } } } },
    };
    case 'no-image':
    case 'no-plan': return { ...facts, plans: { value: plansCreated }, capacities: { value: [] } };
    case 'ambiguous': return { ...facts, plans: { value: [plan('example-r1-burnin-v1'), plan('example-r1-burnin-v2'), ...plansCreated] }, capacities: { value: [] } };
    case 'not-active': return { ...facts, device: { value: { ...device, spec: { ...device.spec, lifecycle: 'Decommissioning' } } } };
    // A plan of the removed method counts only for the Device its target label names.
    case 'old-plan': return { ...facts, capacities: { value: [] }, plans: { value: [plan('example-r1-ssh-v1', 'RunningHostSSH', { 'fleet.datumapis.com/burnin-target': device.metadata.uid! }), ...plansCreated] }, device: { value: { ...device, metadata: { ...device.metadata, labels: { ...device.metadata.labels, 'fleet.datumapis.com/burnin-target': device.metadata.uid! } } } } };
    // Only a plan that names no method boots from the primary interface.
    case 'no-interface': return { ...facts, plans: { value: [plan('example-r1-network-v1', '')] }, device: { value: { ...device, spec: { ...device.spec, interfaces: [] } } } };
    case 'adopted': return { ...facts, capacities: { value: FIXTURE_INVENTORY_CAPACITIES.map(item => item.spec.deviceRef?.name === name ? { ...item, spec: { ...item.spec, adoption: { hardware: {} } } } : item) } };
    case 'unreadable': return { ...facts, plans: { error: 'Permission denied (403)' }, custody: { error: 'Read failed (503)' } };
    case 'blocked': {
      const other: Device = { ...device, metadata: { ...device.metadata, name: 'example-srv-spare-01', uid: 'synthetic-spare' }, spec: { ...device.spec, displayName: 'Compute spare 01' } };
      const holder: DeviceCustody['spec'] = { deviceRef: { name }, holder: { type: 'Allocation' }, fence: 3 };
      return {
        ...facts, plans: { value: [] }, devices: { value: [device, other] },
        device: { value: { ...device, status: { ...device.status, conditions: device.status!.conditions!.map(item => ({ ...item, status: 'False' as const })) } } },
        custody: { value: { metadata: { name, namespace: 'default', labels: { [LABEL_DEVICE_UID]: device.metadata.uid! } }, spec: holder } },
      };
    }
    default: return facts;
  }
}
