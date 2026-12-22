import { describe, expect, it } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { PLAN_WORDS as P } from '../../../shared/wording';
import type { RawMachineCapacity } from '../types';
import vector from './burnin-plan-vector.json';
import { checkQualify, currentPlan, type CommissioningPlan, type QualifyFacts } from './commissioning';
import { newPlanName, planForm, planOffer, planProblems, planRequest, planSelector, qualifiedNow, type PlanForm } from './commissioning-plan';
import type { RawOperation } from './operations';
import type { RawServerStatus } from './server-status';

const NOW = Date.parse('2026-01-01T12:00:00Z');
const ENDPOINT = 'https://192.0.2.10:443';
const DIGEST = vector.plan.spec.content.burnIn.image.digest;
const LABELS = vector.plan.spec.deviceSelector.matchLabels;
const drives = [...Array.from({ length: 6 }, (_, index) => ({ id: `nvme-${index}`, capacityBytes: 960_197_124_096 })), { id: 'usb-0', protocol: 'USB' }];
const device = (over: { labels?: Record<string, string>; uid?: string; memoryMiB?: number } = {}): Device => ({
  metadata: { name: 'srv-1', namespace: 'default', uid: over.uid ?? 'uid-1', generation: 2, labels: over.labels ?? { ...LABELS, other: 'x' } },
  spec: { claimRef: { name: 'c' }, identity: { model: 'R1', serial: 'SYNTH-1', systemUUID: 'uuid-1' }, bmc: { endpoint: ENDPOINT } },
  status: {
    conditions: [{ type: 'IdentityMatched', status: 'True', observedGeneration: 2 }],
    discovery: { tls: { endpoint: ENDPOINT, publicKeySHA256: 'ab' }, inventory: { endpoint: ENDPOINT, systems: [{ id: 'S', uuid: 'UUID-1', processors: { cores: 128 }, memoryMiB: over.memoryMiB ?? 1_179_648, storage: { drives }, networkInterfaces: [{ id: '1' }, { id: '2' }, { id: '3' }, { id: '4' }] }] } },
  },
}) as unknown as Device;
const plan = (name: string, over: { method?: string; supersedes?: string[]; labels?: Record<string, string> } = {}): CommissioningPlan => ({
  metadata: { name, namespace: 'default', uid: `uid-${name}`, generation: 1 },
  spec: { creator: { username: 'a@example.com' }, deviceSelector: { matchLabels: over.labels ?? { other: 'x' } }, ...(over.supersedes && { supersedes: over.supersedes }), content: { ...vector.plan.spec.content, burnIn: { ...vector.plan.spec.content.burnIn, method: over.method ?? 'HTTPSBootBurnIn' } } },
});
/** A plan of the removed method counts only for the Device its target label names. */
const removed = plan('old', { method: 'RunningHostSSH', labels: { 'fleet.datumapis.com/burnin-target': 'uid-1' } });
const targeted = () => device({ labels: { ...LABELS, 'fleet.datumapis.com/burnin-target': 'uid-1' } });
const capacity = (status: string, reason = 'x') => ({ metadata: { name: 'c', namespace: 'default' }, spec: { deviceRef: { name: 'srv-1' } }, status: { conditions: [{ type: 'Prepared', status, reason }] } }) as unknown as RawMachineCapacity;
const run = (result: string, finishedAt: string, name = 'old') => ({ metadata: { name: `r-${finishedAt}` }, spec: { deviceRef: { name: 'srv-1' }, plan: { name } }, status: { phase: 'Succeeded', finishedAt, evidence: { result, hardware: vector.inspected } } }) as RawOperation;
const summary = (over: object = {}) => ({ metadata: { name: 'srv-1' }, status: { stage: 'Reachable', health: 'OK', heldBy: { type: 'None' }, deviceRef: { name: 'srv-1', uid: 'uid-1' }, computedAt: new Date(NOW - 30_000).toISOString(), burnInImageDigest: DIGEST, ...over } }) as RawServerStatus;
const facts = (over: Partial<QualifyFacts> = {}): QualifyFacts => ({ device: { value: device() }, custody: { value: null }, plans: { value: [] }, requests: { value: [] }, devices: { value: [over.device?.value ?? device()] }, capacities: { value: [] }, allocations: { value: [] }, summary: { value: summary() }, ...over });
const offer = (over: Partial<QualifyFacts> = {}) => { const read = facts(over); return planOffer(read, checkQualify({ uid: 'uid-1' }, read), NOW); };
const form = vector.form as PlanForm;

describe('the plan', () => {
  it('is what commissioning-request prints for the same server', () => {
    expect(planRequest(vector.name, offer()!, form, vector.creator)).toEqual(vector.plan);
  });
  it('is the server\'s only current plan, whatever selected it before', () => {
    const before = [plan('a'), plan('b'), plan('c', { supersedes: ['a'] }), plan('elsewhere', { labels: { other: 'y' } })];
    const found = offer({ plans: { value: before } })!;
    expect(found.supersedes).toEqual(['a', 'b', 'c']);
    const body = planRequest('new', found, form, vector.creator);
    const after = currentPlan(device(), [...before, { ...body, metadata: { ...body.metadata, uid: 'u', generation: 1 } }]);
    expect('plan' in after && after.plan.metadata.name).toBe('new');
  });
  it('replaces only the plans still in force once more than 16 select the server', () => {
    const chain = Array.from({ length: 20 }, (_, index) => plan(`p${index}`, index ? { supersedes: [`p${index - 1}`] } : {}));
    const found = offer({ plans: { value: [...chain, plan('extra')] } })!;
    expect(found).toMatchObject({ supersedes: ['extra', 'p19'] });
    const body = planRequest('new', found, form, vector.creator);
    const after = currentPlan(device(), [...chain, plan('extra'), { ...body, metadata: { ...body.metadata, uid: 'u', generation: 1 } }]);
    expect('plan' in after && after.plan.metadata.name).toBe('new');
  });
  it('has a new name each time', () => {
    expect(newPlanName(device())).toMatch(/^srv-1-burnin-[0-9a-f]{8}$/);
    expect(newPlanName(device())).not.toBe(newPlanName(device()));
    expect(newPlanName({ metadata: { name: `${'a'.repeat(199)}.${'b'.repeat(53)}` } }).length).toBeLessThanOrEqual(236);
  });
});

describe('the form', () => {
  const read = (over: Partial<QualifyFacts> = {}, on = device()) => planForm(on, facts(over)).form;
  it('is filled in from what the server reports, with no architecture unless one was inspected', () => {
    expect(read()).toEqual({ ...form, architecture: '' });
    expect(read({ requests: { value: [run('Failed', '2025-12-01T00:00:00Z')] } })).toEqual(form);
  });
  it('prefers the latest inspection\'s exact cores and memory, and says what the BMC reports instead', () => {
    const inspection = (finishedAt: string, cores: number, memory: string) => { const item = run('Failed', finishedAt); item.status!.evidence!.hardware = { ...vector.inspected, cpu: { ...vector.inspected.cpu, cores }, memory }; return item; };
    const requests = { value: [inspection('2025-11-01T00:00:00Z', 1, '1Gi'), inspection('2025-12-01T00:00:00Z', 96, '1Ti')] };
    const found = planForm(device(), facts({ requests }));
    expect(found.form).toEqual({ ...form, cores: '96', memory: '1024Gi' });
    expect(found.differs).toEqual({ cores: '128', memory: '1152Gi' });
  });
  it('never rounds memory, which must match exactly', () => {
    expect(read({}, device({ memoryMiB: 515_000 })).memory).toBe('515000Mi');
  });
  it('leaves empty what nothing reported, and an empty form cannot be sent', () => {
    const empty = planForm({ ...device(), status: undefined }, facts()).form;
    expect(empty).toEqual({ architecture: '', cores: '', memory: '', disks: '', minDisk: '', interfaces: '', minutes: '10' });
    expect(Object.keys(planProblems(empty)).sort()).toEqual(['architecture', 'cores', 'disks', 'interfaces', 'memory', 'minDisk']);
  });
  it.each([['architecture', 'x86_64'], ['cores', '0'], ['cores', '4097'], ['cores', '1.5'], ['memory', '512'], ['memory', '512GB'], ['disks', '65'], ['minDisk', '0Gi'], ['interfaces', ''], ['minutes', '31'], ['minutes', '0']] as const)('refuses %s %s', (key, value) => {
    expect(Object.keys(planProblems({ ...form, [key]: value }))).toEqual([key]);
    expect(() => planRequest('new', offer()!, { ...form, [key]: value }, vector.creator)).toThrow();
  });
  it('accepts the vector', () => expect(planProblems(form)).toEqual({}));
});

describe('the offer', () => {
  it('is made when no plan, several, or only one of the removed method selects the server', () => {
    expect(offer()).toEqual({ selector: LABELS, digest: DIGEST, supersedes: [] });
    expect(offer({ plans: { value: [plan('a'), plan('b')] } })?.reason).toBeUndefined();
    expect(offer({ device: { value: targeted() }, plans: { value: [removed] } })).toMatchObject({ supersedes: ['old'] });
  });
  it('is not made when a plan works, or when something else is in the way', () => {
    expect(offer({ plans: { value: [plan('a')] } })).toBeUndefined();
    expect(offer({ custody: { value: { metadata: { name: 'srv-1' }, spec: { deviceRef: { name: 'srv-1' }, holder: { type: 'Allocation' }, fence: 1 } } } })).toBeUndefined();
    expect(offer({ plans: { error: 'denied' } })).toBeUndefined();
  });
  it.each<[string, Partial<QualifyFacts>, string]>([
    ['the site reports no image', { summary: { value: summary({ burnInImageDigest: undefined }) } }, P.refused.noImage],
    ['the summary is unread', { summary: { error: 'Permission denied (403)' } }, P.refused.summaryUnread('Permission denied (403)')],
    ['there is no summary', { summary: { value: null } }, P.refused.summaryStale],
    ['the summary is old', { summary: { value: summary({ computedAt: new Date(NOW - 600_000).toISOString() }) } }, P.refused.summaryStale],
    ['the summary is another incarnation\'s', { summary: { value: summary({ deviceRef: { name: 'srv-1', uid: 'uid-0' } }) } }, P.refused.summaryStale],
    ['the server has no importer labels', { device: { value: device({ labels: { other: 'x' } }) } }, P.refused.noLabels],
    ['another record has the same labels', { devices: { value: [device(), { ...device({ uid: 'uid-2' }), status: undefined }] } }, P.refused.shared],
    ['the other servers are unread', { devices: { error: 'Read failed (503)' } }, P.refused.devicesUnread('Read failed (503)')],
    ['too many plans select it', { plans: { value: Array.from({ length: 17 }, (_, index) => plan(`p${index}`)) } }, P.refused.tooMany(17)],
    ['the server is qualified', { device: { value: targeted() }, plans: { value: [removed] }, capacities: { value: [capacity('True')] } }, P.refused.qualified],
    ['qualification is unread', { capacities: { error: 'Read failed (503)' } }, P.refused.qualifiedUnread],
  ])('is refused when %s', (_, over, reason) => expect(offer(over)?.reason).toBe(reason));

  it('selects by all three importer labels or none', () => {
    for (const key of Object.keys(LABELS)) expect(planSelector(device({ labels: { ...LABELS, [key]: '' } }))).toBeUndefined();
  });
});

it('reads qualified from the sale record, else from the latest result under the current plan', () => {
  const read = (over: Partial<QualifyFacts>) => qualifiedNow(targeted(), facts({ plans: { value: [removed] }, ...over }));
  const passed = run('Passed', '2025-12-01T00:00:00Z');
  expect(read({ requests: { value: [passed] } })).toBe(true);
  expect(read({ requests: { value: [run('Failed', '2025-12-02T00:00:00Z'), passed] } })).toBe(false);
  expect(read({ requests: { value: [run('Passed', '2025-12-01T00:00:00Z', 'another')] } })).toBe(false);
  // The sale record is definite, except while Fleet could not read what decides it.
  expect(read({ requests: { value: [passed] }, capacities: { value: [capacity('False', 'Adopted')] } })).toBe(false);
  expect(read({ requests: { value: [passed] }, capacities: { value: [capacity('False', 'AllocationsUnreadable')] } })).toBe(true);
});
