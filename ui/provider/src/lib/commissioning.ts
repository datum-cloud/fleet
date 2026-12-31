// Qualify: one DeviceCommissioning of one server under its current plan.
// The coordinator decides admission (internal/custody/commissioning.go,
// coordinator.go and adoption.go). This repeats the checks the page's records
// can answer, so the dialog can name every blocker before anything is sent,
// and leaves the rest to it. The request is what
// `hack/commissioning-request commission` prints: the same canonical plan
// content and the same digest, held to Go's by commissioning-vectors.json,
// which Go and TypeScript tests both read. See "Server page: Qualify" in
// docs/development/staff-inventory-ui.md.
import { useQuery } from '@tanstack/react-query';
import { LABEL_DEVICE_UID, type Device, type DeviceCustody, type LabelSelector, type List, type ObjectMeta, type OperationCreator } from '../../../shared/fleet-api';
import { HEALTH_REASON_WORDS, QUALIFY_WORDS as Q } from '../../../shared/wording';
import { selectorMatches, type RawMachineCapacity } from '../types';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, USE_FIXTURES, listAllProvider, proxyFetch } from './api';
import { fetchCustody, type Caller } from './device-power';
import { labelWithModel } from './display-names';
import { runsExternalWorkload } from './external-workload';
import { readFailure } from './failure';
import { PERMISSION_QUERY_KEY, selfSubjectAllowed } from './inventory-management';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import type { InventoryOperation } from './inventory-operation';
import { wiped } from './install-settings';
import { durationWords, type RawOperation } from './operations';
import { allocationRecords, capacityDevices, type AllocationRecord } from './reservation';
import type { RawServerStatus, ServerStateView } from './server-status';

const API = `/apis/fleet.datumapis.com/v1alpha1/namespaces/${INVENTORY_NAMESPACE}`;
/** Where DeviceCommissioningPlans are listed and created. */
export const PLANS_PATH = `${API}/devicecommissioningplans`;
const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
/** The label a plan bound to one Device selects it by (runningHostTargetLabel). */
const TARGET_LABEL = 'fleet.datumapis.com/burnin-target';
/** The interface a plan without a method boots from (CommissioningBootInterface). */
const BOOT_INTERFACE = 'primary';
/** The reason's limit in the CRD, in characters. */
export const REASON_MAX = 512;

export interface PlanContent {
  inspection: {
    cpu: { architecture: string; cores: number };
    memory: { capacity: string };
    disks: { count: number; minCapacity: string };
    interfaces: { count: number };
  };
  firmware?: { component: string; version: string }[];
  burnIn: {
    method?: string;
    image: { name: string; digest: string; firmwareModes?: string[]; downloads?: { name: string; reference: string }[] };
    duration: string;
  };
}

export interface CommissioningPlan {
  metadata: ObjectMeta;
  spec: { creator: OperationCreator; deviceSelector: LabelSelector; supersedes?: string[]; content: PlanContent };
}

// ---- Go's canonical form and digest ----

const NS = { h: 3_600_000_000_000n, m: 60_000_000_000n, s: 1_000_000_000n };

/** A plan's duration in seconds, by the CRD's own pattern; undefined when it is not one. */
export function planSeconds(text: string): number | undefined {
  const match = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/.exec(text);
  if (!match || !text) return undefined;
  const total = BigInt(match[1] ?? 0) * NS.h + BigInt(match[2] ?? 0) * NS.m + BigInt(match[3] ?? 0) * NS.s;
  return Number(total / NS.s);
}

/** The duration as Go's time.Duration prints it: "10m" is "10m0s". */
function goDuration(text: string): string {
  const seconds = planSeconds(text);
  if (seconds === undefined) throw new Error(`The plan's duration ${text} cannot be read.`);
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  const s = seconds % 60;
  return h ? `${h}h${m}m${s}s` : m ? `${m}m${s}s` : `${s}s`;
}

/**
 * The plan content as Go re-encodes it: the fields of
 * CommissioningPlanContent in their order, empty optional ones left out.
 */
export function goPlanContent(content: PlanContent): PlanContent {
  const { inspection, firmware, burnIn } = content;
  return {
    inspection: {
      cpu: { architecture: inspection.cpu.architecture, cores: inspection.cpu.cores },
      memory: { capacity: inspection.memory.capacity },
      disks: { count: inspection.disks.count, minCapacity: inspection.disks.minCapacity },
      interfaces: { count: inspection.interfaces.count },
    },
    ...(firmware?.length && { firmware: firmware.map(({ component, version }) => ({ component, version })) }),
    burnIn: {
      ...(burnIn.method && { method: burnIn.method }),
      image: {
        name: burnIn.image.name, digest: burnIn.image.digest,
        ...(burnIn.image.firmwareModes?.length && { firmwareModes: burnIn.image.firmwareModes }),
        ...(burnIn.image.downloads?.length && { downloads: burnIn.image.downloads.map(({ name, reference }) => ({ name, reference })) }),
      },
      duration: goDuration(burnIn.duration),
    },
  };
}

/** A string or value as encoding/json writes it: HTML characters and the two line separators escaped. */
const goJSON = (value: unknown) => JSON.stringify(value).replace(/[<>&\u2028\u2029]/g, char => `\\u${char.charCodeAt(0).toString(16).padStart(4, '0')}`);

/** The bytes Go digests for a plan: json.Marshal of its spec. */
export function planSpecJSON({ creator, deviceSelector, supersedes, content }: CommissioningPlan['spec']): string {
  // Written by hand, as a JavaScript object would move a label key like "1" to the front; Go sorts map keys.
  const labels = Object.entries(deviceSelector.matchLabels ?? {}).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)).map(([key, value]) => `${goJSON(key)}:${goJSON(value)}`);
  const expressions = (deviceSelector.matchExpressions ?? []).map(({ key, operator, values }) => ({ key, operator, ...(values?.length && { values }) }));
  const selector = [labels.length && `"matchLabels":{${labels.join(',')}}`, expressions.length && `"matchExpressions":${goJSON(expressions)}`].filter(Boolean).join(',');
  return [
    `{"creator":${goJSON({ username: creator.username, ...(creator.uid && { uid: creator.uid }) })}`,
    `"deviceSelector":{${selector}}`,
    ...(supersedes?.length ? [`"supersedes":${goJSON(supersedes)}`] : []),
    `"content":${goJSON(goPlanContent(content))}}`,
  ].join(',');
}

/** Whether this page can hash: browsers offer it only on HTTPS (and localhost). */
export const canDigest = () => !!globalThis.crypto?.subtle;

async function sha256(text: string): Promise<string> {
  const sum = await globalThis.crypto.subtle.digest('SHA-256', new TextEncoder().encode(text));
  return [...new Uint8Array(sum)].map(byte => byte.toString(16).padStart(2, '0')).join('');
}

/** The plan's digest, as SpecDigest computes it. */
export const planDigest = async (plan: CommissioningPlan) => `sha256:${await sha256(planSpecJSON(plan.spec))}`;

// ---- The Device's current plan ----

const runningHostBound = (method?: string) => method === 'RunningHostSSH' || method === 'HTTPSBootDiagnostic';
const pinnedByUID = (method?: string) => runningHostBound(method) || method === 'HTTPSBootBurnIn';

const NAME = /^([A-Za-z0-9][A-Za-z0-9_.-]*)?[A-Za-z0-9]$/;
const SUBDOMAIN = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/;
const labelValue = (value: string) => value === '' || (value.length <= 63 && NAME.test(value));
function labelKey(key: string): boolean {
  const parts = key.split('/');
  const name = parts.pop()!;
  return parts.length <= 1 && (parts.length === 0 || (parts[0].length <= 253 && SUBDOMAIN.test(parts[0]))) && name.length <= 63 && NAME.test(name);
}

/** Whether the API machinery accepts the selector and it selects by something: an empty one is no plan's. */
function usableSelector({ matchLabels = {}, matchExpressions = [] }: LabelSelector): boolean {
  if (!Object.keys(matchLabels).length && !matchExpressions.length) return false;
  return Object.entries(matchLabels).every(([key, value]) => labelKey(key) && labelValue(value)) && matchExpressions.every(({ key, operator, values = [] }) => {
    if (!labelKey(key) || !values.every(labelValue)) return false;
    if (operator === 'In' || operator === 'NotIn') return values.length > 0;
    return (operator === 'Exists' || operator === 'DoesNotExist') && values.length === 0;
  });
}

export type CurrentPlan = { plan: CommissioningPlan } | { reason: 'none' } | { reason: 'ambiguous'; names: string[] };

/** The stored plans that select the Device, superseded or not. */
export function selectingPlans(device: Device, plans: CommissioningPlan[]): CommissioningPlan[] {
  const labels = device.metadata.labels ?? {};
  return plans.filter(({ metadata, spec }) => {
    if (metadata.deletionTimestamp || !metadata.uid || !metadata.generation || !spec.creator?.username) return false;
    if (runningHostBound(spec.content.burnIn.method) && (!device.metadata.uid || spec.deviceSelector.matchLabels?.[TARGET_LABEL] !== device.metadata.uid)) return false;
    return usableSelector(spec.deviceSelector) && selectorMatches(spec.deviceSelector, labels);
  });
}

/** The Device's current plan, by CurrentPlan's rule (internal/custody/commissioning.go). */
export function currentPlan(device: Device, plans: CommissioningPlan[]): CurrentPlan {
  const selecting = selectingPlans(device, plans);
  const superseded = new Set(selecting.flatMap(plan => (plan.spec.supersedes ?? []).filter(name => name !== plan.metadata.name)));
  const matching = selecting.filter(plan => !superseded.has(plan.metadata.name));
  if (matching.length === 1) return { plan: matching[0] };
  if (!selecting.length) return { reason: 'none' };
  return { reason: 'ambiguous', names: (matching.length ? matching : selecting).map(plan => plan.metadata.name).sort() };
}

// ---- What the dialog reads, and what stands in the way ----

/** A read's value, or why it failed. */
type Read<Value> = { value: Value; error?: undefined } | { value?: undefined; error: string };

export interface QualifyFacts {
  device: Read<Device | null>;
  custody: Read<DeviceCustody | null>;
  plans: Read<CommissioningPlan[]>;
  /** This Device incarnation's commissionings. */
  requests: Read<RawOperation[]>;
  devices: Read<Device[]>;
  capacities: Read<RawMachineCapacity[]>;
  allocations: Read<AllocationRecord[]>;
  /** Fleet's summary, which carries the burn-in image the server's site reports; null when there is none. */
  summary: Read<RawServerStatus | null>;
}

export interface Finding { key: string; text: string }

export interface QualifyCheck {
  plan?: CommissioningPlan;
  /** What Fleet would refuse now. Every one, in the order Fleet checks. */
  blockers: Finding[];
  /** What Fleet would wait for a short time, then cancel the request. */
  waits: Finding[];
  /** What this session could not read, and Fleet decides after sending. */
  unread: Finding[];
  /**
   * The sale record has install settings and a verified wipe is the server's
   * latest result. Admitting a qualification raises custody's fence, so the
   * wipe stops being current whatever the run's result, and the allocator
   * then refuses the server (cleanHandoff in internal/allocation/physical.go).
   */
  endsWipe?: boolean;
}

const ENDED = ['Succeeded', 'Failed', 'Cancelled'];

/** Every reason Fleet would refuse or hold a qualification now, from what the page can read. */
export function checkQualify(target: { uid?: string }, facts: QualifyFacts): QualifyCheck {
  const blockers: Finding[] = [];
  const waits: Finding[] = [];
  const unread: Finding[] = [];
  const block = (key: string, text: string) => { blockers.push({ key, text }); };
  const wait = (key: string, text: string) => { waits.push({ key, text }); };
  const device = facts.device.value;
  if (facts.device.error !== undefined) block('device-unread', Q.blocked.unread(Q.reads.device, facts.device.error));
  else if (!device?.metadata.uid) block('device-gone', Q.blocked.gone);
  else if (target.uid && device.metadata.uid !== target.uid) block('device-replaced', Q.blocked.replaced);
  if (!device?.metadata.uid || blockers.length) return { blockers, waits, unread };

  if (device.spec.lifecycle && device.spec.lifecycle !== 'Active') block('not-active', device.spec.lifecycle === 'Retired' ? Q.blocked.retired : Q.blocked.decommissioning);
  if (runsExternalWorkload(device)) block('external-workload', Q.blocked.externalWorkload);

  if (facts.custody.error !== undefined) block('custody-unread', Q.blocked.unread(Q.reads.custody, facts.custody.error));
  else if (facts.custody.value) {
    // No custody record is not a blocker: the coordinator writes one when it takes the request.
    const { holder, activeOperation } = facts.custody.value.spec;
    if (activeOperation) block('operation-running', Q.blocked.running(activeOperation.kind));
    if (holder.type === 'Allocation') block('held', Q.blocked.held);
    else if (holder.type === 'Release') block('releasing', Q.blocked.releasing);
    else if (holder.type === 'Retired') { if (!blockers.some(item => item.key === 'not-active')) block('retired', Q.blocked.retired); }
    else if (holder.type !== 'None' && !activeOperation) block('held-by-staff', Q.blocked.staff);
  }

  const clean = !!facts.custody.value && wiped(facts.custody.value);
  const endsWipe = clean && !!facts.capacities.value?.some(({ metadata, spec }) => (metadata.namespace ?? INVENTORY_NAMESPACE) === INVENTORY_NAMESPACE && !!spec.httpsInstall && spec.deviceRef?.name === device.metadata.name);
  if (clean && facts.capacities.error !== undefined) unread.push({ key: 'install-settings', text: Q.unread.installSettings });

  if (facts.requests.error !== undefined) block('requests-unread', Q.blocked.unread(Q.reads.requests, facts.requests.error));
  else {
    const running = facts.custody.value?.spec.activeOperation?.name;
    const waiting = facts.requests.value.find(request => !ENDED.includes(request.status?.phase ?? 'Pending') && request.metadata.name !== running);
    if (waiting) block('requested', Q.blocked.requested(waiting.metadata.name));
  }

  const adopts = facts.capacities.value?.some(({ metadata, spec }) => (metadata.namespace ?? INVENTORY_NAMESPACE) === INVENTORY_NAMESPACE && !!spec.adoption && spec.deviceRef?.name === device.metadata.name);
  if (facts.capacities.error !== undefined) unread.push({ key: 'adoption', text: Q.unread.adoption });
  else if (adopts) {
    if (facts.allocations.error !== undefined) unread.push({ key: 'adoption', text: Q.unread.adoption });
    else if (!facts.allocations.value.some(({ metadata, spec, status }) => !!spec.adoption && metadata.namespace === INVENTORY_NAMESPACE && spec.deviceRef.name === device.metadata.name && metadata.labels?.[LABEL_DEVICE_UID] === device.metadata.uid && status?.phase === 'Released')) block('adopted', Q.blocked.adopted);
  }

  const { bmc, identity } = device.spec;
  if (!bmc?.endpoint) block('no-bmc', Q.blocked.noBMC);
  if (!identity.systemUUID) block('no-uuid', Q.blocked.noUUID);
  // Admission takes it, but the site's worker refuses a Device without one (Commissioning.preflight in internal/site/redfishwork).
  if (!identity.serial?.trim()) block('no-serial', Q.blocked.noSerial);
  if (bmc?.endpoint && identity.systemUUID) {
    const matched = device.status?.conditions?.find(condition => condition.type === 'IdentityMatched');
    // Stricter than admission, which also accepts a match from before an address-only edit; discovery moves it to this generation within seconds.
    const current = matched?.observedGeneration === device.metadata.generation;
    if (matched?.status === 'False' && current) block('identity-mismatch', Q.blocked.identity);
    else if (matched?.status !== 'True' || !current) wait('identity', Q.waits.identity);
    if (!device.status?.discovery?.inventory) wait('discovery', Q.waits.discovery);
    const tls = device.status?.discovery?.tls;
    if (!tls?.publicKeySHA256 || tls.endpoint !== bmc.endpoint) wait('key', Q.waits.key);
  }
  const key = device.status?.discovery?.tls?.publicKeySHA256;
  if (key) {
    if (facts.devices.error !== undefined) unread.push({ key: 'shared-key', text: Q.unread.key });
    else {
      const sharing = facts.devices.value.filter(other => other.metadata.uid !== device.metadata.uid && other.spec.lifecycle !== 'Retired' && other.status?.discovery?.tls?.publicKeySHA256 === key);
      if (sharing.length) block('shared-key', Q.blocked.sharedKey(sharing.map(labelWithModel).join(', ')));
    }
  }

  if (facts.plans.error !== undefined) { block('plans-unread', Q.blocked.unread(Q.reads.plans, facts.plans.error)); return { blockers, waits, unread }; }
  const found = currentPlan(device, facts.plans.value);
  if (!('plan' in found)) {
    if (found.reason === 'none') block('no-plan', Q.blocked.noPlan);
    else block('plan-ambiguous', Q.blocked.ambiguous(found.names.join(', ')));
    return { blockers, waits, unread };
  }
  const { plan } = found;
  const { method, duration } = plan.spec.content.burnIn;
  const seconds = planSeconds(duration);
  if (method === 'RunningHostSSH') block('method-removed', Q.blocked.methodRemoved(plan.metadata.name));
  else if (method === 'HTTPSBootDiagnostic') block('diagnostic', Q.blocked.diagnostic(plan.metadata.name));
  else if (method && method !== 'HTTPSBootBurnIn') block('method-unknown', Q.blocked.methodUnknown(plan.metadata.name, method));
  else if (seconds === undefined || (method && (seconds < 60 || seconds > 1800))) block('duration', Q.blocked.duration(plan.metadata.name, duration));
  else if (!method && !device.spec.interfaces?.some(item => item.name === BOOT_INTERFACE && item.macAddress)) block('boot-interface', Q.blocked.bootInterface);
  if (!canDigest()) block('insecure', Q.blocked.insecure);
  return { plan, blockers, waits, unread, endsWipe };
}

/** "10 min": how long the plan's burn-in runs. */
export const planDuration = (plan: CommissioningPlan) => durationWords((planSeconds(plan.spec.content.burnIn.duration) ?? 0) * 1000);

// ---- Where the action is offered ----

/** Fleet's reason codes whose next step is to qualify the server or to give it one plan, and a stale reading or summary, which settle nothing. */
const QUALIFY_REASONS = new Set(['NotCommissioned', 'CommissioningFailed', 'PlanChanged', 'Adopted', 'IdentityChanged', 'NotRegistered', 'NoCurrentPlan', 'PlanAmbiguous', 'DiscoveryStale', 'SummaryStale']);

export interface QualifyUnavailable {
  /** A held, retired or unread server is not offered the action; one that is only busy, or whose BMC needs a reset first, lists it disabled. */
  kind: 'hidden' | 'busy';
  reason: string;
}

/**
 * Why Qualify is not available for a server, from Fleet's summary, or
 * undefined when it is. It only rules out what the summary settles: with no
 * current summary the action stays, as the dialog reads the live records.
 */
export function qualifyUnavailable(state: Pick<ServerStateView, 'stage' | 'heldBy' | 'operation' | 'reasonCode' | 'externalWorkload' | 'resetBMC' | 'waitBMC' | 'next'> & { reason?: string }, { lifecycle, machine }: { lifecycle?: Device['spec']['lifecycle']; machine?: boolean } = {}): QualifyUnavailable | undefined {
  const hidden = (reason: string): QualifyUnavailable => ({ kind: 'hidden', reason });
  if (lifecycle === 'Retired' || state.stage === 'Retired' || state.heldBy === 'Retired') return hidden(lifecycle === 'Decommissioning' ? Q.blocked.decommissioning : Q.blocked.retired);
  if (lifecycle === 'Decommissioning') return hidden(Q.blocked.decommissioning);
  // The step the page shows beside the action; a release behind a faulty BMC does not finish by itself.
  const waits = state.waitBMC && `${HEALTH_REASON_WORDS[state.waitBMC]}. ${state.next}.`;
  if (state.stage === 'Releasing' || state.heldBy === 'Release') return hidden(waits ?? Q.blocked.releasing);
  if (state.stage === 'InUse' || state.heldBy === 'Customer' || machine) return hidden(Q.blocked.held);
  if (state.operation || state.heldBy === 'Service') return { kind: 'busy', reason: state.operation ? Q.busy : Q.blocked.staff };
  if (state.externalWorkload || state.reasonCode === 'ExternalWorkload') return hidden(Q.blocked.externalWorkload);
  // The action agrees with the next step the page shows beside it.
  if (state.resetBMC) return { kind: 'busy', reason: `${HEALTH_REASON_WORDS[state.resetBMC]}.` };
  if (waits) return { kind: 'busy', reason: waits };
  if (state.next?.startsWith('Qualify the server')) return undefined;
  if (state.reasonCode && QUALIFY_REASONS.has(state.reasonCode)) return undefined;
  if (state.stage && ['Planned', 'Received', 'Racked'].includes(state.stage)) return hidden(!state.reasonCode || state.reasonCode === 'DiscoveryPending' ? Q.tooEarly : state.reason ?? Q.tooEarly);
  return undefined;
}

// ---- Reads ----

async function attempt<Value>(read: Promise<Value>): Promise<Read<Value>> {
  try { return { value: await read }; } catch (error) {
    if (error instanceof ApiError && error.status === 401) throw error;
    return { error: readFailure(error).reason };
  }
}

/** Everything the dialog checks, read together; each read that fails says why instead of hiding the others. */
export async function fetchQualifyFacts(name: string): Promise<QualifyFacts> {
  if (USE_FIXTURES) return (await import('./commissioning-fixtures')).fixtureQualifyFacts(name);
  const one = <Value,>(plural: string) => attempt(proxyFetch<Value>(PROVIDER_PROJECT, `${API}/${plural}/${encodeURIComponent(name)}`).catch(error => {
    if (error instanceof ApiError && error.status === 404) return null;
    throw error;
  }));
  const device = await one<Device>('devices');
  const uid = device.value?.metadata.uid;
  const [custody, requests, plans, devices, capacities, allocations, summary] = await Promise.all([
    attempt(device.value ? fetchCustody(device.value) : Promise.resolve(null)),
    attempt(uid ? listAllProvider<RawOperation>(`${API}/devicecommissionings?labelSelector=${encodeURIComponent(`${LABEL_DEVICE_UID}=${uid}`)}`) : Promise.resolve([])),
    attempt(listAllProvider<CommissioningPlan>(PLANS_PATH)),
    attempt(capacityDevices()),
    attempt(listAllProvider<RawMachineCapacity>(`${METAL_API}/namespaces/${INVENTORY_NAMESPACE}/machinecapacities`)),
    attempt(allocationRecords()),
    one<RawServerStatus>('serverstatuses'),
  ]);
  return { device, custody, requests, plans, devices, capacities, allocations, summary };
}

export const QUALIFY_QUERY_KEY = [PLUGIN_ID, 'qualify', PROVIDER_PROJECT, INVENTORY_NAMESPACE] as const;

/** Whether this staff user may create DeviceCommissionings. */
export async function qualifyPermission(): Promise<boolean> {
  if (USE_FIXTURES) return true;
  return selfSubjectAllowed({ group: 'fleet.datumapis.com', version: 'v1alpha1', resource: 'devicecommissionings', namespace: INVENTORY_NAMESPACE, verb: 'create' });
}

export function useQualifyPermission(enabled: boolean) {
  return useQuery({ queryKey: [...PERMISSION_QUERY_KEY, 'DeviceCommissioning', INVENTORY_NAMESPACE, 'create'], queryFn: qualifyPermission, enabled, retry: false, gcTime: 600_000, staleTime: 600_000 });
}

/** Why this staff user cannot qualify, for a menu entry, or undefined when they can. */
export function useQualifyDenied(enabled: boolean): string | undefined {
  const permission = useQualifyPermission(enabled);
  if (permission.isError) return Q.permission.unknown;
  if (permission.data === undefined) return Q.permission.checking;
  return permission.data ? undefined : Q.permission.denied;
}

// ---- The one write ----

/** Why a reason cannot be sent, or undefined. The CRD counts characters, not UTF-16 units. */
export function reasonProblem(reason: string): string | undefined {
  const length = [...reason.trim()].length;
  return length === 0 ? Q.reasonRequired : length > REASON_MAX ? Q.reasonTooLong(length) : undefined;
}

/** The DeviceCommissioning `commissioning-request commission` prints for this Device, plan, caller and reason. */
export async function commissioningRequest(device: Pick<Device, 'metadata'>, plan: CommissioningPlan, reason: string, caller: Caller) {
  const problem = reasonProblem(reason);
  if (problem) throw new ApiError(422, problem);
  if (!device.metadata.uid || !plan.metadata.uid || !plan.metadata.generation) throw new ApiError(409, 'The Device or its plan has no UID or generation.');
  const { method } = plan.spec.content.burnIn;
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'DeviceCommissioning',
    metadata: { generateName: `${device.metadata.name}-commission-`, namespace: device.metadata.namespace ?? INVENTORY_NAMESPACE, labels: { [LABEL_DEVICE_UID]: device.metadata.uid } },
    spec: {
      // The webhook compares the uid too, and wants none when the caller has none.
      creator: { username: caller.username, ...(caller.uid && { uid: caller.uid }) },
      deviceRef: { name: device.metadata.name },
      authority: { serviceRequest: { reason: reason.trim() } },
      plan: {
        name: plan.metadata.name, generation: plan.metadata.generation, digest: await planDigest(plan),
        ...(pinnedByUID(method) ? { planUID: plan.metadata.uid } : { approval: `${plan.metadata.name}-${(await sha256(`fleet.datumapis.com/plan-approval/${plan.metadata.uid}`)).slice(0, 16)}` }),
        content: goPlanContent(plan.spec.content),
      },
    },
  };
}

/**
 * Creates the DeviceCommissioning once. Its name is generated, so a second
 * POST would qualify the server twice: a caller that cannot confirm the
 * outcome must not send it again.
 */
export async function createCommissioning(device: Device, plan: CommissioningPlan, reason: string, caller: Caller, operation: InventoryOperation): Promise<RawOperation> {
  operation.assertCurrent();
  const body = await commissioningRequest(device, plan, reason, caller);
  if (!await qualifyPermission()) throw new ApiError(403, Q.permission.denied);
  await operation.settle();
  operation.dispatch();
  if (USE_FIXTURES) return (await import('./commissioning-fixtures')).addFixtureCommissioning(body);
  const created = await proxyFetch<RawOperation>(PROVIDER_PROJECT, `${API}/devicecommissionings`, { method: 'POST', body }).catch(error => { operation.assertCurrent(); throw error; });
  operation.assertCurrent();
  if (!created?.metadata?.uid) throw new Error('The create outcome could not be confirmed.');
  return created;
}
