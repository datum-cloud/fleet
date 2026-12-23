// Put up for sale and Take off sale (proposal §8 slice 7, journey J2): one
// merge patch to a server's sale record (MachineCapacity) that sets For sale
// (spec.allocationPolicy), the pool label, the Location and the cleaning
// policy. The same patch runs first as a server-side dry run, so staff see
// what will change and any refusal before anything is written. Each write
// carries the staff reason and a request ID in the change-reason annotation
// the activity policies read (docs/development/activity-policies.md).

import { SALE_WORDS as S } from '../../../shared/wording';
import { ApiError, METAL_API, PROVIDER_PROJECT, USE_FIXTURES, proxyFetch } from './api';
import { CAPACITY_POOL_LABEL, POOL_MESSAGE, POOL_PATTERN } from './capacity-registration';
import { offeringsFor } from './device-capacity';
import { fleetRefusal } from './failure';
import { InventoryValidationError } from './inventory-hardware';
import { releaseStopped, type ServerStateView } from './server-status';
import { toMachineCapacity, type MachineCapacity, type MachineOffering, type RawMachineCapacity } from '../types';

export const CHANGE_REASON = 'fleet.datumapis.com/change-reason';
export const SALE_FIELD_MANAGER = 'fleet-sale-settings';

export type SaleVerb = 'putUp' | 'takeOff';

/** Take off sale for a server that is for sale; Put up for sale for any other. */
export const saleVerb = (capacity: Pick<MachineCapacity, 'allocationPolicy'>): SaleVerb => (capacity.allocationPolicy === 'Enabled' ? 'takeOff' : 'putUp');

/** What staff choose in the dialog. Take off sale reads only the reason. */
export interface SaleChoice {
  pool: string;
  location: string;
  cleaningPolicy: string;
  reason: string;
}

/** A short ID that groups this request's writes in History: "r-" and 8 hex digits. */
export function newRequestId(random: (bytes: Uint8Array<ArrayBuffer>) => Uint8Array<ArrayBuffer> = (bytes) => crypto.getRandomValues(bytes)): string {
  return `r-${[...random(new Uint8Array(new ArrayBuffer(4)))].map((byte) => byte.toString(16).padStart(2, '0')).join('')}`;
}

/** The annotation's text: the reason, then the request ID, which History shows after it. */
export const reasonText = (reason: string, requestId: string) => `${reason.trim()} (request ${requestId})`;

/** Why the choice cannot be checked yet, or undefined when it can. */
export function choiceProblem(verb: SaleVerb, choice: SaleChoice): string | undefined {
  if (!choice.reason.trim()) return S.reasonHint;
  if (verb === 'takeOff') return undefined;
  if (!choice.pool) return S.choose(S.pool);
  if (!POOL_PATTERN.test(choice.pool)) return `${S.pool}: ${POOL_MESSAGE}`;
  if (!choice.location) return S.choose(S.location);
  if (!choice.cleaningPolicy) return S.choose(S.cleaning);
  return undefined;
}

export interface SalePatch {
  metadata: { resourceVersion?: string; labels?: Record<string, string>; annotations: Record<string, string | null> };
  spec: { allocationPolicy: 'Enabled' | 'Disabled'; cleaningPolicyRef?: { name: string }; locationRef?: { name: string } };
}

/**
 * The merge patch for one sale write, guarded by the version read. Take off
 * sale changes For sale alone: admission refuses any other change to the
 * pool or cleaning policy of a server that is for sale. Without a reason the
 * annotation is set to null, so an old reason is never sent again.
 */
export function salePatch(capacity: Pick<MachineCapacity, 'resourceVersion'>, verb: SaleVerb, choice: SaleChoice, { requestId, withReason }: { requestId: string; withReason: boolean }): SalePatch {
  const annotations = { [CHANGE_REASON]: withReason ? reasonText(choice.reason, requestId) : null };
  if (verb === 'takeOff') return { metadata: { resourceVersion: capacity.resourceVersion, annotations }, spec: { allocationPolicy: 'Disabled' } };
  return {
    metadata: { resourceVersion: capacity.resourceVersion, labels: { [CAPACITY_POOL_LABEL]: choice.pool }, annotations },
    spec: { allocationPolicy: 'Enabled', cleaningPolicyRef: { name: choice.cleaningPolicy }, locationRef: { name: choice.location } },
  };
}

export interface SaleChange {
  key: 'forSale' | 'pool' | 'location' | 'cleaning';
  label: string;
  before: string;
  after: string;
}

/** The sale fields that differ between the record now and the record the write returns (or would return). */
export function saleChanges(before: MachineCapacity, after: MachineCapacity): SaleChange[] {
  const forSale = (capacity: MachineCapacity) => (capacity.allocationPolicy === 'Enabled' ? S.on : S.off);
  const rows: SaleChange[] = [
    { key: 'forSale', label: S.forSale, before: forSale(before), after: forSale(after) },
    { key: 'pool', label: S.pool, before: before.pool || S.none, after: after.pool || S.none },
    { key: 'location', label: S.location, before: before.location || S.none, after: after.location || S.none },
    { key: 'cleaning', label: S.cleaning, before: before.cleaningPolicy || S.none, after: after.cleaningPolicy || S.none },
  ];
  return rows.filter((row) => row.before !== row.after);
}

/** The offerings that gain or lose the server: those selling it after the write, and those selling it now. */
export function offeringImpact(before: MachineCapacity, after: MachineCapacity, offerings: MachineOffering[] | undefined): string[] {
  if (!offerings) return [S.offeringsUnread];
  const selling = (capacity: MachineCapacity) => (capacity.allocationPolicy === 'Enabled' ? offeringsFor(capacity, offerings) : []);
  const now = new Set(selling(before).map((offering) => offering.name));
  const next = selling(after);
  const gained = next.filter((offering) => !now.has(offering.name));
  const lost = selling(before).filter((offering) => !next.some((item) => item.name === offering.name));
  const lines: string[] = [];
  if (gained.length) lines.push(S.sells(gained.map((offering) => offering.label).join(', ')));
  if (lost.length) lines.push(S.stopsSelling(lost.map((offering) => offering.label).join(', ')));
  if (after.allocationPolicy === 'Enabled' && after.pool && !next.length) lines.push(S.noOffering(after.pool));
  return lines;
}

/**
 * What Take off sale does to whoever has the server. It never evicts: a
 * machine on the server keeps running, and a reservation stays.
 */
export function takeOffImpact(capacity: MachineCapacity & { reservedForLabel?: string; machineProjectLabel?: string; state?: ServerStateView }, projectLabel?: (project: string) => string): string[] {
  const named = (project: string, shown?: string) => shown ?? projectLabel?.(project) ?? project;
  if (capacity.bindingUnknown) return [S.holderUnknown];
  const lines: string[] = [];
  if (capacity.machine && (capacity.machinePhase === 'Releasing' || capacity.machineReclaim === 'releasing')) lines.push(releaseStopped(capacity.state) ? S.releaseStopped : S.releasing);
  else if (capacity.machine) lines.push(S.inUse(capacity.machine, named(capacity.machineProject ?? capacity.machineNamespace ?? '', capacity.machineProjectLabel)));
  if (capacity.reservedFor) lines.push(S.reserved(named(capacity.reservedFor, capacity.reservedForLabel)));
  else if (capacity.reservedForRef) lines.push(S.reserved(capacity.reservedForRef.name));
  return lines.length ? lines : [S.idle];
}

const capacityPath = (capacity: { namespace?: string; name: string }) =>
  `${METAL_API}/namespaces/${encodeURIComponent(capacity.namespace ?? '')}/machinecapacities/${encodeURIComponent(capacity.name)}`;

/** RFC 7386 merge patch, for the fixture's dry run. */
function merge(target: unknown, patch: unknown): unknown {
  if (patch === null || typeof patch !== 'object' || Array.isArray(patch)) return patch;
  const result: Record<string, unknown> = target && typeof target === 'object' && !Array.isArray(target) ? { ...(target as Record<string, unknown>) } : {};
  for (const [key, value] of Object.entries(patch)) {
    if (value === null) delete result[key];
    else result[key] = merge(result[key], value);
  }
  return result;
}

/** A dry run came back with a new version: the API wrote it. Never expected; said plainly if it happens. */
export class DryRunWrote extends Error {}

/**
 * Sends the sale patch. A dry run (`dryRun=All`) runs every admission check
 * and writes nothing; it must come back with the version it was sent.
 */
export async function writeSale(capacity: Pick<MachineCapacity, 'name' | 'namespace'>, patch: SalePatch, { dryRun }: { dryRun: boolean }): Promise<MachineCapacity> {
  if (USE_FIXTURES) {
    const { fixtureCapacities } = await import('./fixtures');
    if (!dryRun) return toMachineCapacity(fixtureCapacities.patch(capacity.namespace ?? '', capacity.name, patch));
    const current = fixtureCapacities.get(capacity.namespace ?? '', capacity.name);
    if (patch.metadata.resourceVersion && patch.metadata.resourceVersion !== current.metadata.resourceVersion) throw new ApiError(409, 'the object has been modified');
    return toMachineCapacity(merge(current, patch) as RawMachineCapacity);
  }
  const query = `?fieldManager=${SALE_FIELD_MANAGER}&fieldValidation=Strict${dryRun ? '&dryRun=All' : ''}`;
  const result = await proxyFetch<RawMachineCapacity>(PROVIDER_PROJECT, `${capacityPath(capacity)}${query}`, { method: 'PATCH', contentType: 'application/merge-patch+json', body: patch });
  if (dryRun && patch.metadata.resourceVersion && result.metadata.resourceVersion !== patch.metadata.resourceVersion) throw new DryRunWrote('The check came back with a new version.');
  return toMachineCapacity(result);
}

/** The cleaning policies in the sale record's namespace, by name. Admission resolves the reference there. */
export async function fetchCleaningPolicies(namespace: string): Promise<string[]> {
  if (USE_FIXTURES) return ['synthetic-tenant-reuse-v1'];
  const list = await proxyFetch<{ items?: { metadata: { name: string; deletionTimestamp?: string } }[] }>(PROVIDER_PROJECT, `/apis/fleet.datumapis.com/v1alpha1/namespaces/${encodeURIComponent(namespace)}/cleaningpolicies`);
  return (list.items ?? []).filter((item) => !item.metadata.deletionTimestamp).map((item) => item.metadata.name).sort();
}

export interface SalePermission {
  allowed: boolean;
  /** Why not, in staff words; absent when allowed. */
  reason?: string;
}

/** Whether this staff user may patch sale records, by a SelfSubjectAccessReview. Fixtures may. */
export async function salePermission(namespace = 'default'): Promise<SalePermission> {
  if (USE_FIXTURES) return { allowed: true };
  const result = await proxyFetch<{ status?: { allowed?: boolean; denied?: boolean; evaluationError?: string } }>(PROVIDER_PROJECT, '/apis/authorization.k8s.io/v1/selfsubjectaccessreviews', {
    method: 'POST',
    body: { apiVersion: 'authorization.k8s.io/v1', kind: 'SelfSubjectAccessReview', spec: { resourceAttributes: { group: 'metal.datumapis.com', version: 'v1alpha1', resource: 'machinecapacities', namespace, verb: 'patch' } } },
  });
  const allowed = result.status?.allowed === true && result.status.denied !== true && !result.status.evaluationError;
  return allowed ? { allowed } : { allowed, reason: result.status?.evaluationError ? S.permissionUnknown : S.denied };
}

export type Refusal = { kind: 'conflict' | 'reason' | 'refused' | 'unknown'; text: string };

/**
 * A failed check or write in plain words. 409 is a conflict (read again);
 * an admission refusal of the reason annotation offers the fallback; a reply
 * that never came is Unknown, never "failed".
 */
export function refusalOf(error: unknown, requestId: string): Refusal {
  if (error instanceof DryRunWrote) return { kind: 'unknown', text: S.unknown(requestId) };
  // A rule the portal checked itself, before it sent anything.
  if (error instanceof InventoryValidationError) return { kind: 'refused', text: S.refusal.local(error.message) };
  if (!(error instanceof ApiError)) return { kind: 'unknown', text: S.unknown(requestId) };
  if (error.status === 409) return { kind: 'conflict', text: S.changed };
  if (error.status >= 500 || error.status === 0) return { kind: 'unknown', text: S.unknown(requestId) };
  // Admission also answers 403, so ask whether Fleet refused it before blaming the role.
  const refusal = fleetRefusal(error);
  if (refusal) return admissionRefusal(refusal) ?? { kind: 'refused', text: S.refusal.fleet(refusal) };
  if (error.status === 401 || error.status === 403) return { kind: 'refused', text: S.refusal.denied };
  if (error.status === 404) return { kind: 'refused', text: S.refusal.notFound };
  return { kind: 'refused', text: S.refusal.other(error.status) };
}

/** Plainer words for the refusals staff meet most. */
function admissionRefusal(message: string): Refusal | undefined {
  const refused = (text: string): Refusal => ({ kind: 'refused', text });
  if (message.includes('registration annotations cannot be added')) return { kind: 'reason', text: S.refusal.reasonAnnotation };
  if (message.includes('without a cleaning policy')) return refused(S.refusal.noCleaning);
  const missing = /cleaning policy "([^"]+)" does not resolve/.exec(message);
  if (missing) return refused(S.refusal.cleaningMissing(missing[1]));
  if (message.includes('cleaning policy owner is unavailable')) return refused(S.refusal.cleaningOwner);
  if (message.includes('capacity-pool label')) return refused(S.refusal.noPool);
  if (message.includes('disable it before changing')) return refused(S.refusal.enabledLocked);
  if (message.includes('shares recorded hardware identity')) return refused(S.refusal.duplicate);
  const device = /capacity cannot leave Disabled: (its Device [^;]+)/.exec(message);
  if (device) return refused(S.refusal.deviceState(device[1]));
  return undefined;
}
