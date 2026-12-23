// The writes a bulk batch sends, one per server, and how "Check again"
// re-reads a server whose reply was lost. Each takes `dryRun`: preflight sends
// the same request with dryRun=All, so admission answers before anything is
// written. Every write carries the batch's request ID in its reason.

import type { PowerAction } from '../../../shared/fleet-api';
import { BULK_WORDS as B } from '../../../shared/wording';
import type { MachineCapacity, MachineOffering } from '../types';
import type { BulkTarget, SaleBulkAction } from './bulk';
import { offeringsFor } from './device-capacity';
import { createBulkPowerOperation, findBulkPowerOperation, type Caller } from './device-power';
import { ApiError, USE_FIXTURES } from './api';
import { fetchCapacity } from './reservation';
import { reasonText, salePatch, writeSale, type SaleChoice } from './sale-settings';

export interface BulkWriter {
  /** The server's write; with `dryRun`, admission's answer and nothing written. Resolves to the record as written (or as it would be). */
  write: (target: BulkTarget, dryRun: boolean) => Promise<unknown>;
  /** After a lost reply: true when the write landed, false when it did not, undefined when that cannot be told yet. */
  applied: (target: BulkTarget) => Promise<boolean | undefined>;
}

/**
 * `withReason` false sends the change without the change-reason annotation,
 * for an API whose admission still refuses it (before fleet#441); the dialog
 * says so before anything runs, as the single-server dialog does.
 */
export function saleWriter(action: SaleBulkAction, choice: SaleChoice, requestId: string, withReason = true): BulkWriter {
  const wanted = action === 'putUp' ? 'Enabled' : 'Disabled';
  return {
    write: async (target, dryRun) => {
      if (USE_FIXTURES && !dryRun) await fixtureFault(target);
      return writeSale(target.capacity!, salePatch(target.capacity!, action, choice, { requestId, withReason }), { dryRun });
    },
    // Only seeing the change settles a lost reply; not seeing it yet leaves it Unknown.
    applied: async (target) => (await fetchCapacity(target.capacity!)).allocationPolicy === wanted || undefined,
  };
}

/**
 * The fixture preview's injected faults for bulk writes (slice P3): one
 * refused by admission, one whose reply never arrives. Only in fixture mode,
 * and only for bulk live writes, so dry runs and the single-server dialog
 * are unaffected.
 */
async function fixtureFault(target: BulkTarget) {
  const fault = (await import('./fixtures')).FIXTURE_WRITE_FAULTS[target.capacity?.name ?? ''];
  if (fault === 'refuse') throw new ApiError(403, 'admission webhook "registration.fleet.datumapis.com" denied the request: cleaning policy "example-secure-wipe" does not resolve');
  if (fault === 'lost') throw new TypeError('Failed to fetch');
}

/** `withReason` false leaves out the change-reason annotation (the service request keeps the reason and request ID). */
export function powerWriter(action: PowerAction, reason: string, requestId: string, caller: Caller, withReason = true): BulkWriter {
  const text = reasonText(reason, requestId);
  return {
    write: (target, dryRun) => createBulkPowerOperation(target.device!, action, text, caller, { dryRun, annotate: withReason }),
    // A lost create may or may not exist: finding the operation with this request ID settles it; not finding it yet does not,
    // so a retry never creates a second operation for a server whose first may still land.
    applied: async (target) => (await findBulkPowerOperation(target.device!, requestId)) ? true : undefined,
  };
}

/**
 * The batch's effect on offerings, from each server's record before and as
 * the dry run returned it: how many free servers each offering gains or
 * loses. Only servers for sale count toward an offering.
 */
export function saleImpact(pairs: { before: MachineCapacity; after: MachineCapacity }[], offerings: MachineOffering[]): string[] {
  const delta = new Map<string, { label: string; count: number }>();
  const add = (offering: MachineOffering, by: number) => { const entry = delta.get(offering.name) ?? { label: offering.label, count: 0 }; entry.count += by; delta.set(offering.name, entry); };
  const selling = (capacity: MachineCapacity) => capacity.allocationPolicy === 'Enabled' && !capacity.machine && !capacity.reservedFor ? offeringsFor(capacity, offerings) : [];
  for (const { before, after } of pairs) {
    const was = new Set(selling(before).map((offering) => offering.name));
    const now = selling(after);
    for (const offering of now) if (!was.has(offering.name)) add(offering, 1);
    for (const offering of selling(before)) if (!now.some((item) => item.name === offering.name)) add(offering, -1);
  }
  const lines = [...delta.values()].filter((entry) => entry.count !== 0).sort((a, b) => a.label.localeCompare(b.label))
    .map((entry) => entry.count > 0 ? B.preflight.gains(entry.label, entry.count) : B.preflight.drops(entry.label, -entry.count));
  return lines.length ? lines : [B.preflight.noImpact];
}
