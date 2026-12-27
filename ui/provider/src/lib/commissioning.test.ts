import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Device, DeviceCustody } from '../../../shared/fleet-api';
import { QUALIFY_WORDS as Q } from '../../../shared/wording';
import { checkQualify, commissioningRequest, currentPlan, planDigest, planSeconds, planSpecJSON, qualifyUnavailable, reasonProblem, type CommissioningPlan, type QualifyFacts } from './commissioning';
import { stateOf } from '../test/server-status';
import vectors from './commissioning-vectors.json';
import { BMC_FAULT_STEPS, type ServerStage } from './server-status';

describe('the request is Go\'s (commissioning-vectors.json, checked by internal/custody too)', () => {
  for (const vector of vectors.cases) {
    it(vector.name, async () => {
      const plan = vector.plan as unknown as CommissioningPlan;
      expect(await planDigest(plan)).toBe(vector.digest);
      expect(await commissioningRequest(vector.device as unknown as Device, plan, vector.reason, vector.creator)).toEqual(vector.request);
    });
  }
  it('covers the cases that differ between the two languages', () => {
    const text = JSON.stringify(vectors.cases.map(item => item.plan));
    for (const part of ['"duration":"10m"', '<boot>', 'matchExpressions', 'supersedes', 'firmware', 'example-author-uid']) expect(text).toContain(part);
    expect(vectors.cases.some(item => !('method' in item.plan.spec.content.burnIn))).toBe(true);
  });
  it('keeps numeric label keys in Go\'s order', () => {
    const plan = vectors.cases.find(item => item.name.startsWith('label expressions'))!.plan as unknown as CommissioningPlan;
    expect(planSpecJSON(plan.spec)).toContain('"matchLabels":{"10":"ten","2":"two","fleet.');
  });
});

const KEY = 'ab'.repeat(32);
const ENDPOINT = 'https://192.0.2.10:443';
const device = (over: Partial<Device['spec']> = {}, labels: Record<string, string> = { model: 'r1' }): Device => ({
  metadata: { name: 'srv-1', namespace: 'default', uid: 'uid-1', generation: 2, labels },
  spec: { claimRef: { name: 'c' }, identity: { model: 'R1', serial: 'SYNTH-1', systemUUID: 'uuid-1' }, bmc: { endpoint: ENDPOINT }, ...over },
  status: {
    conditions: [{ type: 'IdentityMatched', status: 'True', observedGeneration: 2 }] as NonNullable<Device['status']>['conditions'],
    discovery: { tls: { observedAt: '', endpoint: ENDPOINT, publicKeySHA256: KEY }, inventory: { observedAt: '', endpoint: ENDPOINT } },
  },
});
const plan = (name = 'p', { selector = { matchLabels: { model: 'r1' } }, supersedes, method = 'HTTPSBootBurnIn', duration = '10m0s', meta }: { selector?: CommissioningPlan['spec']['deviceSelector']; supersedes?: string[]; method?: string; duration?: string; meta?: object } = {}): CommissioningPlan => ({
  metadata: { name, namespace: 'default', uid: `uid-${name}`, generation: 1, ...meta },
  spec: { creator: { username: 'a@example.com' }, deviceSelector: selector, supersedes, content: { inspection: { cpu: { architecture: 'amd64', cores: 1 }, memory: { capacity: '1Gi' }, disks: { count: 1, minCapacity: '1Gi' }, interfaces: { count: 1 } }, burnIn: { ...(method && { method }), image: { name: 'i', digest: 'sha256:0' }, duration } } },
});
const custody = (holder: string, active?: string): DeviceCustody => ({ metadata: { name: 'srv-1' }, spec: { deviceRef: { name: 'srv-1' }, holder: { type: holder as 'None' }, fence: 1, ...(active && { activeOperation: { kind: active, name: 'op-1', fence: 1, phase: 'Dispatched' as const, admittedAt: '', deadline: '', creator: { username: 'x' } } }) } });
const facts = (over: Partial<QualifyFacts> = {}): QualifyFacts => ({ device: { value: device() }, custody: { value: custody('None') }, plans: { value: [plan()] }, requests: { value: [] }, devices: { value: [device()] }, capacities: { value: [] }, allocations: { value: [] }, summary: { value: null }, ...over });
const keys = (over: Partial<QualifyFacts> = {}, target: { uid?: string } = { uid: 'uid-1' }) => { const found = checkQualify(target, facts(over)); return { blockers: found.blockers.map(item => item.key), waits: found.waits.map(item => item.key), unread: found.unread.map(item => item.key) }; };
const CLEAR = { blockers: [], waits: [], unread: [] };

describe('the Device\'s current plan', () => {
  const found = (plans: CommissioningPlan[], on = device()) => { const result = currentPlan(on, plans); return 'plan' in result ? result.plan.metadata.name : result.reason; };
  it('is the one matching plan no other matching plan supersedes', () => {
    expect(found([plan('a'), plan('b', { supersedes: ['a'] })])).toBe('b');
    expect(found([plan('a'), plan('b')])).toBe('ambiguous');
    expect(found([plan('a', { supersedes: ['b'] }), plan('b', { supersedes: ['a'] })])).toBe('ambiguous');
    // A plan that does not match the Device supersedes nothing for it; one naming itself changes nothing.
    expect(found([plan('a', { supersedes: ['a'] }), plan('b', { supersedes: ['a'], selector: { matchLabels: { model: 'r2' } } })])).toBe('a');
  });
  it('skips plans Go skips', () => {
    expect(found([plan('a', { selector: {} })])).toBe('none');
    expect(found([plan('a', { meta: { deletionTimestamp: 'now' } })])).toBe('none');
    expect(found([plan('a', { meta: { generation: 0 } })])).toBe('none');
    expect(found([plan('a', { selector: { matchExpressions: [{ key: 'gone', operator: 'NotIn' }] } })])).toBe('none');
    expect(found([plan('a', { selector: { matchExpressions: [{ key: 'gone', operator: 'DoesNotExist' }] } })])).toBe('a');
    expect(found([plan('a', { selector: { matchExpressions: [{ key: 'model', operator: 'Gt', values: ['1'] }] } })])).toBe('none');
    expect(found([plan('a', { method: 'HTTPSBootDiagnostic' })])).toBe('none');
  });
});

describe('what stands in the way', () => {
  it('is nothing for a free, discovered server with one plan, with or without custody', () => {
    expect(keys()).toEqual(CLEAR);
    expect(keys({ custody: { value: null } })).toEqual(CLEAR);
  });
  const on = (value: Device): Partial<QualifyFacts> => ({ device: { value } });
  const adopted = { capacities: { value: [{ metadata: { name: 'c', namespace: 'default' }, spec: { deviceRef: { name: 'srv-1' }, adoption: { hardware: {} } } }] as unknown as QualifyFacts['capacities']['value'] } } as Partial<QualifyFacts>;
  const cases: [string, Partial<QualifyFacts>, string[]][] = [
    ['a missing record', { device: { value: null } }, ['device-gone']],
    ['an unreadable record', { device: { error: 'Read failed' } }, ['device-unread']],
    ['a retired server', on(device({ lifecycle: 'Retired' })), ['not-active']],
    ['a server being decommissioned', on(device({ lifecycle: 'Decommissioning' })), ['not-active']],
    ['a workload Fleet did not install', on(device({ externalWorkload: { state: 'Running', revision: 1, reason: 'synthetic' } })), ['external-workload']],
    ['nothing once that workload ended', on(device({ externalWorkload: { state: 'Ended', revision: 2, reason: 'synthetic' } })), []],
    ['a customer', { custody: { value: custody('Allocation') } }, ['held']],
    ['a release', { custody: { value: custody('Release', 'DeviceWipe') } }, ['operation-running', 'releasing']],
    ['a running operation', { custody: { value: custody('Service', 'DevicePowerOperation') } }, ['operation-running']],
    ['a staff hold', { custody: { value: custody('Service') } }, ['held-by-staff']],
    ['a retired custody', { custody: { value: custody('Retired') } }, ['retired']],
    ['unreadable custody', { custody: { error: 'Read failed' } }, ['custody-unread']],
    ['a waiting request', { requests: { value: [{ metadata: { name: 'q' }, spec: { deviceRef: { name: 'srv-1' } } }] } }, ['requested']],
    ['unreadable requests', { requests: { error: 'Read failed' } }, ['requests-unread']],
    ['an adoption', adopted, ['adopted']],
    ['no BMC', on(device({ bmc: undefined })), ['no-bmc']],
    ['no system UUID', on(device({ identity: { model: 'R1', serial: 'SYNTH-1' } })), ['no-uuid']],
    ['no serial number, which the site refuses', on(device({ identity: { model: 'R1', systemUUID: 'uuid-1' } })), ['no-serial']],
    ['another identity', on({ ...device(), status: { ...device().status, conditions: [{ type: 'IdentityMatched', status: 'False', observedGeneration: 2 }] as NonNullable<Device['status']>['conditions'] } }), ['identity-mismatch']],
    ['a shared BMC key', { devices: { value: [device(), { ...device(), metadata: { name: 'srv-2', uid: 'uid-2' } }] } }, ['shared-key']],
    ['no plan', { plans: { value: [] } }, ['no-plan']],
    ['two plans', { plans: { value: [plan('a'), plan('b')] } }, ['plan-ambiguous']],
    ['unreadable plans', { plans: { error: 'Permission denied (403)' } }, ['plans-unread']],
    ['an unknown method', { plans: { value: [plan('a', { method: 'Other' })] } }, ['method-unknown']],
    ['a removed method', { plans: { value: [plan('a', { method: 'RunningHostSSH', selector: { matchLabels: { 'fleet.datumapis.com/burnin-target': 'uid-1' } } })] }, ...on(device({}, { 'fleet.datumapis.com/burnin-target': 'uid-1' })) }, ['method-removed']],
    ['a diagnostic', { plans: { value: [plan('a', { method: 'HTTPSBootDiagnostic', selector: { matchLabels: { 'fleet.datumapis.com/burnin-target': 'uid-1' } } })] }, ...on(device({}, { 'fleet.datumapis.com/burnin-target': 'uid-1' })) }, ['diagnostic']],
    ['too long a burn-in', { plans: { value: [plan('a', { duration: '31m' })] } }, ['duration']],
    ['no boot interface for a plan without a method', { plans: { value: [plan('a', { method: '', duration: '2h' })] } }, ['boot-interface']],
  ];
  for (const [name, over, blockers] of cases) it(`is ${name}`, () => { expect(keys(over).blockers).toEqual(blockers); });

  it('names every blocker, not the first', () => {
    expect(keys({ custody: { value: custody('Allocation') }, plans: { value: [] }, ...on(device({ bmc: undefined, identity: { model: 'R1' } })) }).blockers).toEqual(['held', 'no-bmc', 'no-uuid', 'no-serial', 'no-plan']);
  });
  it('is a wait, not a refusal, while discovery has not caught up', () => {
    expect(keys(on({ ...device(), status: undefined }))).toEqual({ blockers: [], waits: ['identity', 'discovery', 'key'], unread: [] });
    const old = device(); old.metadata.generation = 3;
    expect(keys(on(old))).toEqual({ ...CLEAR, waits: ['identity'] });
    expect(keys(on(device({ bmc: { endpoint: 'https://192.0.2.99:443' } }))).waits).toEqual(['key']);
  });
  it('lets a retired server keep the same key, and an adoption a finished release wiped', () => {
    expect(keys({ devices: { value: [{ ...device({ lifecycle: 'Retired' }), metadata: { name: 'old', uid: 'uid-2' } }] } })).toEqual(CLEAR);
    const released = (phase: string, uid = 'uid-1') => ({ ...adopted, allocations: { value: [{ metadata: { name: 'a', namespace: 'default', labels: { 'fleet.datumapis.com/device-uid': uid } }, spec: { deviceRef: { name: 'srv-1' }, adoption: {} }, status: { phase } }] } as unknown as QualifyFacts['allocations'] });
    expect(keys(released('Released')).blockers).toEqual([]);
    expect(keys(released('Active')).blockers).toEqual(['adopted']);
    expect(keys(released('Released', 'uid-0')).blockers).toEqual(['adopted']);
  });
  it('says what it could not check, and leaves it to Fleet', () => {
    expect(keys({ devices: { error: 'x' }, capacities: { error: 'x' } })).toEqual({ ...CLEAR, unread: ['adoption', 'shared-key'] });
  });
  it('refuses another incarnation than the page read', () => { expect(keys({}, { uid: 'uid-0' }).blockers).toEqual(['device-replaced']); });
  it('needs the browser\'s digest, which only HTTPS offers', () => {
    vi.stubGlobal('crypto', {});
    expect(keys().blockers).toEqual(['insecure']);
  });
});
afterEach(() => { vi.unstubAllGlobals(); });

describe('where it is offered', () => {
  it('follows Fleet\'s summary, by code', () => {
    for (const reasonCode of ['NotCommissioned', 'CommissioningFailed', 'PlanChanged', 'Adopted', 'IdentityChanged', 'NoCurrentPlan', 'PlanAmbiguous', 'NotRegistered']) expect(qualifyUnavailable({ stage: 'Racked', heldBy: 'None', reasonCode })).toBeUndefined();
    for (const stage of ['Reachable', 'Qualified', 'Offered'] as const) expect(qualifyUnavailable({ stage, heldBy: 'None' })).toBeUndefined();
    // No current summary: the dialog reads the live records.
    expect(qualifyUnavailable({ reasonCode: 'SummaryMissing' })).toBeUndefined();
    expect(qualifyUnavailable({ stage: 'Racked', heldBy: 'None', reasonCode: 'SummaryStale' })).toBeUndefined();
  });
  it('leaves a stale reading to the dialog, and gives Fleet\'s own reason for the others', () => {
    for (const stage of ['Received', 'Racked'] as const) expect(qualifyUnavailable({ stage, heldBy: 'None', reasonCode: 'DiscoveryStale', reason: 'Read two days ago.' })).toBeUndefined();
    expect(qualifyUnavailable({ stage: 'Racked', heldBy: 'None', reasonCode: 'BMCKeyNotApproved', reason: 'The BMC key has not been approved.' })).toEqual({ kind: 'hidden', reason: 'The BMC key has not been approved.' });
  });
  it('agrees with the next step when the BMC is at fault', () => {
    const read = (stage: ServerStage, next: string, ...codes: string[]) => qualifyUnavailable(stateOf({ stage, health: 'NeedsAction', next, reasons: codes.map(reason => ({ reason })) }));
    for (const [fault, words] of [['BMCSystemUnanswered', 'BMC not answering for the server.'], ['BMCRedfishStuck', 'BMC Redfish service stuck.']] as const) {
      const reset = BMC_FAULT_STEPS[fault]!;
      const disabled = { kind: 'busy', reason: words };
      // Beside a state, and standing in for a stale read.
      for (const state of ['NotRegistered', 'Adopted', 'CheckPending']) expect(read('Received', reset, state, fault)).toEqual(disabled);
      expect(read('Received', reset, fault)).toEqual(disabled);
      expect(read('Qualified', reset, 'AllocationDisabled', fault)).toEqual(disabled);
      // Fleet would refuse the reset, or qualifying is a problem of its own.
      for (const state of ['NotRegistered', 'NotCommissioned']) expect(read('Received', 'Qualify the server', state, fault)).toBeUndefined();
      expect(read('Received', reset, 'ExternalWorkload', fault)).toEqual({ kind: 'hidden', reason: Q.blocked.externalWorkload });
      // Fleet may be working on the server: the reason says to wait, not to reset the BMC now.
      const wait = `Wait until Fleet's work on the server has ended, then r${reset.slice(1)}`;
      const check = `Check that no wipe or erase still runs on the BMC, then r${reset.slice(1)}`;
      for (const step of [wait, check]) {
        for (const codes of [['Available', fault], [fault]]) expect(read('Qualified', step, ...codes)).toEqual({ kind: 'busy', reason: `${words} ${step}.` });
        // A release that waits for the reset does not finish by itself.
        for (const state of ['Releasing', 'Recovering']) expect(read('Releasing', step, state, fault)).toEqual({ kind: 'hidden', reason: `${words} ${step}.` });
      }
      expect(qualifyUnavailable(stateOf({ stage: 'Qualified', health: 'NeedsAction', next: wait, operation: { kind: 'DeviceWipe', name: 'w-1' }, reasons: [{ reason: fault }] }))).toEqual({ kind: 'busy', reason: Q.busy });
      expect(read('InUse', reset, 'InUse', fault)).toEqual({ kind: 'hidden', reason: Q.blocked.held });
    }
  });
  it('is not for a server someone holds, or one that is retired or unread', () => {
    const hidden = (reason: string) => ({ kind: 'hidden', reason });
    expect(qualifyUnavailable({ stage: 'InUse', heldBy: 'Customer' })).toEqual(hidden(Q.blocked.held));
    expect(qualifyUnavailable({ stage: 'Reachable', heldBy: 'None', reasonCode: 'ExternalWorkload' })).toEqual(hidden(Q.blocked.externalWorkload));
    expect(qualifyUnavailable({}, { machine: true })).toEqual(hidden(Q.blocked.held));
    expect(qualifyUnavailable({ stage: 'Releasing', heldBy: 'Release' })).toEqual(hidden(Q.blocked.releasing));
    expect(qualifyUnavailable({ stage: 'Retired' })).toEqual(hidden(Q.blocked.retired));
    expect(qualifyUnavailable({}, { lifecycle: 'Decommissioning' })).toEqual(hidden(Q.blocked.decommissioning));
    expect(qualifyUnavailable({ stage: 'Racked', heldBy: 'None', reasonCode: 'DiscoveryPending' })).toEqual(hidden(Q.tooEarly));
    expect(qualifyUnavailable({ stage: 'Qualified', heldBy: 'Service', operation: 'DevicePowerOperation x' })).toEqual({ kind: 'busy', reason: Q.busy });
  });
});

it('bounds the reason by characters and reads plan durations', () => {
  expect(reasonProblem('  ')).toBe(Q.reasonRequired);
  expect(reasonProblem('😀'.repeat(512))).toBeUndefined();
  expect(reasonProblem('😀'.repeat(513))).toBe(Q.reasonTooLong(513));
  expect([planSeconds('1h2m3s'), planSeconds('90s'), planSeconds(''), planSeconds('1.5h')]).toEqual([3723, 90, undefined, undefined]);
});
