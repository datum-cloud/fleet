// Create plan: one DeviceCommissioningPlan for one server, filled in from what
// the server reports and confirmed by staff. Creating it touches no server:
// Fleet runs nothing until someone asks to qualify. The content is what
// `hack/commissioning-request burnin-plan` prints, held to it by
// burnin-plan-vector.json. See "Server page: Create plan" in
// docs/development/staff-inventory-ui.md.
import { useQuery } from '@tanstack/react-query';
import type { Device } from '../../../shared/fleet-api';
import { PLAN_WORDS as P } from '../../../shared/wording';
import { selectorMatches } from '../types';
import { ApiError, PROVIDER_PROJECT, USE_FIXTURES, proxyFetch } from './api';
import { currentPlan, goPlanContent, PLANS_PATH, selectingPlans, type CommissioningPlan, type QualifyCheck, type QualifyFacts } from './commissioning';
import { powerSystem, type Caller } from './device-power';
import { PERMISSION_QUERY_KEY, selfSubjectAllowed } from './inventory-management';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import type { InventoryOperation } from './inventory-operation';
import { SUMMARY_MAX_AGE_MS } from './server-status';

/** The states a new plan is for. A server with anything else in its way is not offered one. */
const NEEDS_PLAN = new Set(['no-plan', 'plan-ambiguous', 'method-removed']);
/** The CRD's limit on supersedes. */
const MAX_SUPERSEDES = 16;
/** The importer's labels, which name one record only together. */
export const LABEL_IMPORT_SOURCE = 'netbox.miloapis.com/source';
const IMPORT_LABELS = [LABEL_IMPORT_SOURCE, 'netbox.miloapis.com/type', 'netbox.miloapis.com/id'];
const DIGEST = /^sha256:[0-9a-f]{64}$/;

// ---- Which server the plan is for ----

/**
 * The labels a plan for exactly this Device selects by, or undefined when it
 * has none that name it. This is the one place that chooses them. The importer
 * writes these three; when Fleet stamps its own label on every Device, only
 * this function changes.
 */
export function planSelector(device: Device): Record<string, string> | undefined {
  const labels = device.metadata.labels ?? {};
  return IMPORT_LABELS.every(key => labels[key]) ? Object.fromEntries(IMPORT_LABELS.map(key => [key, labels[key]])) : undefined;
}

// ---- Whether to offer it ----

/**
 * Whether the server is qualified now, or may be: a new plan ends that and
 * takes it off sale. The sale record's Prepared condition is Fleet's answer.
 * Without a definite one, the latest qualification that has a result decides:
 * it counts when it passed under a plan that still selects the server.
 */
export function qualifiedNow(device: Device, facts: QualifyFacts): boolean | undefined {
  if (facts.capacities.error !== undefined || facts.requests.error !== undefined || facts.plans.error !== undefined) return undefined;
  const prepared = facts.capacities.value.filter(item => (item.metadata.namespace ?? INVENTORY_NAMESPACE) === INVENTORY_NAMESPACE && item.spec.deviceRef?.name === device.metadata.name)
    .flatMap(item => item.status?.conditions?.filter(condition => condition.type === 'Prepared') ?? []);
  if (prepared.some(condition => condition.status === 'True')) return true;
  if (prepared.length && prepared.every(condition => condition.status === 'False' && condition.reason !== 'AllocationsUnreadable')) return false;
  const latest = facts.requests.value.filter(request => request.status?.evidence?.result && request.status.finishedAt)
    .sort((a, b) => Date.parse(b.status!.finishedAt!) - Date.parse(a.status!.finishedAt!))[0];
  const found = currentPlan(device, facts.plans.value);
  return latest?.status?.evidence?.result === 'Passed' && 'plan' in found && latest.spec.plan?.name === found.plan.metadata.name;
}

export interface PlanOffer {
  /** Why a plan cannot be created now; undefined when it can. */
  reason?: string;
  selector?: Record<string, string>;
  digest?: string;
  /** The plans that select this server now, which the new one supersedes. */
  supersedes: string[];
}

/** Whether the dialog offers a new plan for the server, or undefined when a plan is not what it lacks. */
export function planOffer(facts: QualifyFacts, check: QualifyCheck, now = Date.now()): PlanOffer | undefined {
  const device = facts.device.value;
  if (!device || !check.blockers.length || !check.blockers.every(item => NEEDS_PLAN.has(item.key))) return undefined;
  const plans = facts.plans.value ?? [];
  const selecting = selectingPlans(device, plans).map(plan => plan.metadata.name).sort();
  // Every one, so deleting one later brings no other back. Past the limit, only those not yet superseded: they keep the rest superseded.
  const found = currentPlan(device, plans);
  const supersedes = selecting.length <= MAX_SUPERSEDES ? selecting : 'plan' in found ? [found.plan.metadata.name] : found.reason === 'ambiguous' ? found.names : [];
  const refuse = (reason: string): PlanOffer => ({ reason, supersedes });
  const qualified = qualifiedNow(device, facts);
  if (qualified === undefined) return refuse(P.refused.qualifiedUnread);
  if (qualified) return refuse(P.refused.qualified);
  if (facts.summary.error !== undefined) return refuse(P.refused.summaryUnread(facts.summary.error));
  const summary = facts.summary.value?.status;
  if (!summary || summary.deviceRef?.uid !== device.metadata.uid || !(now - Date.parse(summary.computedAt) <= SUMMARY_MAX_AGE_MS)) return refuse(P.refused.summaryStale);
  const digest = summary.burnInImageDigest;
  if (!digest || !DIGEST.test(digest)) return refuse(P.refused.noImage);
  const selector = planSelector(device);
  if (!selector) return refuse(P.refused.noLabels);
  if (facts.devices.error !== undefined) return refuse(P.refused.devicesUnread(facts.devices.error));
  const matched = facts.devices.value.filter(item => (item.metadata.namespace ?? INVENTORY_NAMESPACE) === INVENTORY_NAMESPACE && selectorMatches({ matchLabels: selector }, item.metadata.labels ?? {}));
  if (matched.length !== 1 || matched[0].metadata.uid !== device.metadata.uid) return refuse(P.refused.shared);
  if (supersedes.length > MAX_SUPERSEDES) return refuse(P.refused.tooMany(supersedes.length));
  return { selector, digest, supersedes };
}

// ---- The form ----

export interface PlanForm { architecture: string; cores: string; memory: string; disks: string; minDisk: string; interfaces: string; minutes: string }

const count = (value: number | undefined) => (value ? String(value) : '');
/** MiB as the plan writes it. Memory must match exactly, so it is never rounded. */
const mebibytes = (value: number) => (value % 1024 === 0 ? `${value / 1024}Gi` : `${value}Mi`);

/** The sizes of the disks Fleet's inspection counts: present, with a capacity (readDisk in internal/redfish/hardware.go). */
export const countedDisks = (device: Device) =>
  powerSystem(device)?.storage?.drives?.filter(drive => !drive.absent).map(drive => drive.capacityBytes ?? 0).filter(size => size > 0) ?? [];

/** The hardware the latest inspection of this server recorded. The sale record keeps it only while the server is qualified, when no plan is offered. */
function inspected(facts: Pick<QualifyFacts, 'requests'>) {
  return (facts.requests.value ?? []).filter(request => request.status?.evidence?.hardware && request.status.finishedAt)
    .sort((a, b) => Date.parse(b.status!.finishedAt!) - Date.parse(a.status!.finishedAt!))[0]?.status?.evidence?.hardware;
}

/**
 * The form, filled in for staff to check. A value nothing reported stays empty.
 * Cores and memory must match what inspection adds up from each processor and
 * memory module. Discovery reads the BMC's own totals, which some BMCs round,
 * so an earlier inspection comes first. `differs` holds the BMC's reading where
 * it is not the same. Only an inspection reads the architecture.
 */
export function planForm(device: Device, facts: Pick<QualifyFacts, 'requests'>): { form: PlanForm; differs: Partial<Record<keyof PlanForm, string>> } {
  const system = powerSystem(device);
  const sizes = countedDisks(device);
  const smallest = sizes.length ? Math.floor(Math.min(...sizes) / 2 ** 30) : 0;
  const hardware = inspected(facts);
  const architecture = hardware?.cpu?.architecture;
  const reported = { cores: count(system?.processors?.cores), memory: system?.memoryMiB ? mebibytes(system.memoryMiB) : '' };
  const memory = hardware?.memory;
  const mib = memory && size(memory) ? inMebibytes(memory) : undefined;
  const form: PlanForm = {
    architecture: architecture === 'amd64' || architecture === 'arm64' ? architecture : '',
    cores: count(hardware?.cpu?.cores) || reported.cores, memory: mib ? mebibytes(mib) : reported.memory,
    disks: count(sizes.length), minDisk: smallest ? `${smallest}Gi` : '', interfaces: count(system?.networkInterfaces?.length), minutes: '10',
  };
  return { form, differs: {
    ...(reported.cores && reported.cores !== form.cores && { cores: reported.cores }),
    ...(reported.memory && reported.memory !== form.memory && { memory: reported.memory }),
  } };
}

const whole = (text: string, max: number) => /^[1-9]\d*$/.test(text.trim()) && Number(text) <= max;
const size = (text: string) => /^[1-9][0-9]{0,6}(Mi|Gi|Ti)$/.test(text.trim());
const inMebibytes = (text: string) => Number.parseInt(text, 10) * { Mi: 1, Gi: 1024, Ti: 1024 ** 2 }[text.trim().slice(-2) as 'Mi' | 'Gi' | 'Ti'];

/** What is wrong with each value, by the CRD's rules and the burn-in's 1 to 30 minutes. */
export function planProblems(form: PlanForm): Partial<Record<keyof PlanForm, string>> {
  return {
    ...(form.architecture !== 'amd64' && form.architecture !== 'arm64' && { architecture: P.problem.architecture }),
    ...(!whole(form.cores, 4096) && { cores: P.problem.count(4096) }),
    ...(!size(form.memory) && { memory: P.problem.size }),
    ...(!whole(form.disks, 64) && { disks: P.problem.count(64) }),
    ...(!size(form.minDisk) && { minDisk: P.problem.size }),
    ...(!whole(form.interfaces, 64) && { interfaces: P.problem.count(64) }),
    ...(!whole(form.minutes, 30) && { minutes: P.problem.count(30) }),
  };
}

/** A name no plan has used. A name that was superseded stays superseded, so it is never reused. */
export function newPlanName(device: Pick<Device, 'metadata'>): string {
  const suffix = [...crypto.getRandomValues(new Uint8Array(4))].map(byte => byte.toString(16).padStart(2, '0')).join('');
  return `${device.metadata.name.slice(0, 200).replace(/[^a-z0-9]+$/, '')}-burnin-${suffix}`;
}

/** The plan the form describes. */
export function planRequest(name: string, offer: PlanOffer, form: PlanForm, caller: Caller) {
  if (offer.reason || !offer.selector || !offer.digest || Object.keys(planProblems(form)).length) throw new ApiError(422, P.outcome.refused);
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'DeviceCommissioningPlan',
    metadata: { name, namespace: INVENTORY_NAMESPACE },
    spec: {
      creator: { username: caller.username, ...(caller.uid && { uid: caller.uid }) },
      deviceSelector: { matchLabels: offer.selector },
      ...(offer.supersedes.length && { supersedes: offer.supersedes }),
      content: goPlanContent({
        inspection: {
          cpu: { architecture: form.architecture, cores: Number(form.cores) }, memory: { capacity: form.memory.trim() },
          disks: { count: Number(form.disks), minCapacity: form.minDisk.trim() }, interfaces: { count: Number(form.interfaces) },
        },
        burnIn: { method: 'HTTPSBootBurnIn', image: { name: 'fleet-burnin', digest: offer.digest }, duration: `${Number(form.minutes)}m` },
      }),
    },
  };
}

// ---- Permission and the one write ----

export async function planPermission(): Promise<boolean> {
  if (USE_FIXTURES) return true;
  return selfSubjectAllowed({ group: 'fleet.datumapis.com', version: 'v1alpha1', resource: 'devicecommissioningplans', namespace: INVENTORY_NAMESPACE, verb: 'create' });
}

/** Why this staff user cannot create a plan, or undefined when they can. */
export function usePlanDenied(enabled: boolean): string | undefined {
  const permission = useQuery({ queryKey: [...PERMISSION_QUERY_KEY, 'DeviceCommissioningPlan', INVENTORY_NAMESPACE, 'create'], queryFn: planPermission, enabled, retry: false, gcTime: 600_000, staleTime: 600_000 });
  if (permission.isError) return P.permission.unknown;
  if (permission.data === undefined) return P.permission.checking;
  return permission.data ? undefined : P.permission.denied;
}

/**
 * Creates the plan. Its name is chosen before the first try, so a second try
 * after a lost answer is refused with 409 and never makes a second plan.
 */
export async function createPlan(device: Device, facts: QualifyFacts, body: ReturnType<typeof planRequest>, operation: InventoryOperation): Promise<void> {
  operation.assertCurrent();
  // The same rule Fleet uses must leave this plan, and only it, for the server.
  const candidate = { ...body, metadata: { ...body.metadata, uid: 'new', generation: 1 } } as CommissioningPlan;
  const after = currentPlan(device, [...(facts.plans.value ?? []), candidate]);
  if (!('plan' in after) || after.plan !== candidate) throw new ApiError(422, P.outcome.refused);
  if (!await planPermission()) throw new ApiError(403, P.permission.denied);
  await operation.settle();
  operation.dispatch();
  if (USE_FIXTURES) { (await import('./commissioning-fixtures')).addFixturePlan(candidate); return; }
  await proxyFetch(PROVIDER_PROJECT, PLANS_PATH, { method: 'POST', body }).catch(error => { operation.assertCurrent(); throw error; });
  operation.assertCurrent();
}
