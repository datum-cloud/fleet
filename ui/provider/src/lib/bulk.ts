// Bulk actions on the Servers list (proposal slice P3, decision D15 A): the
// batch runs in the browser, one request per server with bounded
// concurrency, under one request ID that every write's reason carries.
// Preflight sorts the selection into Will change, Already done and Skipped
// before any write; the run sorts the sent servers into Done, Failed and
// Unknown (sent, no answer), never counting Unknown as either. Retry
// touches only the failed servers. Pure functions and an injected writer,
// so the engine is tested without the API.

import type { Device, DeviceCustody, DevicePowerOperation, PowerAction } from '../../../shared/fleet-api';
import { BULK_WORDS as B, type StageKey } from '../../../shared/wording';
import type { MachineCapacity } from '../types';
import { ACTION_WORDS, offeredActions, powerBlock, powerSystem } from './device-power';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { refusalOf } from './sale-settings';
import { STAGE_LABEL } from './server-facets';

export type SaleBulkAction = 'putUp' | 'takeOff';
export type BulkAction = SaleBulkAction | PowerAction;

export const isSaleAction = (action: BulkAction): action is SaleBulkAction => action === 'putUp' || action === 'takeOff';

/** Actions that stop a server or take capacity away: the count must be typed to run them. */
export const needsTypedCount = (action: BulkAction) => action !== 'putUp' && action !== 'On';

export const actionWord = (action: BulkAction) => isSaleAction(action) ? B.actions[action] : ACTION_WORDS[action];

/** One selected server, as the list read it. */
export interface BulkTarget {
  /** The Servers list's row key. */
  key: string;
  label: string;
  /** Its sale record with who holds it; absent for a server nobody registered. */
  capacity?: MachineCapacity;
  device?: Device;
  stage?: StageKey;
  /** "Organization / Project" of the customer using it, when one is. */
  customer?: string;
}

export type PreflightState = 'change' | 'done' | 'skip';

export interface PreflightItem {
  target: BulkTarget;
  state: PreflightState;
  /** Why it is already done or skipped. */
  reason?: string;
}

// Stages before qualification passed: putting such a server up for sale is refused by admission.
const NOT_QUALIFIED = new Set<StageKey>(['planned', 'received', 'racked', 'reachable']);

/** Put up for sale / Take off sale, per server, from the records the list read. */
export function salePreflight(action: SaleBulkAction, targets: BulkTarget[]): PreflightItem[] {
  return targets.map((target): PreflightItem => {
    const { capacity, stage } = target;
    if (!capacity) return { target, state: 'skip', reason: B.skip.noSaleRecord };
    if (capacity.planned) return { target, state: 'skip', reason: B.skip.planned };
    if (capacity.deleting) return { target, state: 'skip', reason: B.skip.deleting };
    // The page checks sale permission in every namespace the selection touches, so Take off sale acts in any of them.
    if (action === 'takeOff') return capacity.allocationPolicy === 'Enabled' ? { target, state: 'change' } : { target, state: 'done', reason: B.done.offSale };
    if (capacity.allocationPolicy === 'Enabled') return { target, state: 'done', reason: B.done.forSale };
    // One pool, Location and cleaning policy for the batch: they resolve in the inventory namespace only.
    if (capacity.namespace !== INVENTORY_NAMESPACE) return { target, state: 'skip', reason: B.skip.otherNamespace };
    if (stage === 'retired') return { target, state: 'skip', reason: B.skip.retired };
    if (stage && NOT_QUALIFIED.has(stage)) return { target, state: 'skip', reason: B.skip.qualifyFirst(STAGE_LABEL[stage]) };
    return { target, state: 'change' };
  });
}

/** What the page read about one Device's power before the batch: its custody and its operations. */
export interface PowerReading {
  custody?: DeviceCustody | null;
  operations?: DevicePowerOperation[];
  failed?: boolean;
}

/** Power on, off, restart or cycle, per server, by the Device page's own power checks (powerBlock). */
export function powerPreflight(action: PowerAction, targets: BulkTarget[], readings: Map<string, PowerReading>): PreflightItem[] {
  return targets.map((target): PreflightItem => {
    const { device } = target;
    if (!device) return { target, state: 'skip', reason: B.skip.noDevice };
    const reading = readings.get(target.key);
    if (!reading || reading.failed) return { target, state: 'skip', reason: B.skip.readFailed };
    const block = powerBlock(device, { custody: reading.custody, operations: reading.operations });
    if (block) return { target, state: 'skip', reason: block };
    if (!offeredActions(device).includes(action)) return { target, state: 'skip', reason: B.skip.notOffered(ACTION_WORDS[action]) };
    const state = powerSystem(device)?.powerState;
    if (action === 'On' && state === 'On') return { target, state: 'done', reason: B.done.on };
    if (action === 'ForceOff' && state === 'Off') return { target, state: 'done', reason: B.done.off };
    return { target, state: 'change' };
  });
}

export const countStates = (items: { state: string }[]) => {
  const counts: Record<string, number> = {};
  for (const item of items) counts[item.state] = (counts[item.state] ?? 0) + 1;
  return counts;
};

// ---- The run ----

export type ResultState = 'queued' | 'sent' | 'done' | 'failed' | 'unknown' | 'skipped';

export interface BatchItem {
  target: BulkTarget;
  state: ResultState;
  /** The API's reason for a failure, why it was skipped, or what is not known. */
  message?: string;
  /** The request ID of the batch that last wrote this server: a retry's, after Retry failed. */
  requestId?: string;
}

export interface Batch {
  requestId: string;
  action: BulkAction;
  reason: string;
  /** For Put up for sale: the pool the batch sells into. */
  pool?: string;
  startedAt: number;
  finished: boolean;
  items: BatchItem[];
}

/** A request that got no answer within this long is Unknown: it may have applied. */
export const BULK_TIMEOUT_MS = 30_000;
/** At most this many writes in flight. */
export const BULK_CONCURRENCY = 4;

class LostReply extends Error {}

/** A write's outcome in the batch's words: a refusal fails, a reply that never came is Unknown. */
export function outcomeOf(error: unknown, requestId: string): Pick<BatchItem, 'state' | 'message'> {
  if (error instanceof LostReply) return { state: 'unknown', message: B.results.lostReply };
  const refusal = refusalOf(error, requestId);
  return refusal.kind === 'unknown' ? { state: 'unknown', message: B.results.lostReply } : { state: 'failed', message: refusal.text };
}

const withTimeout = <T,>(work: Promise<T>, ms: number) => new Promise<T>((resolve, reject) => {
  const timer = setTimeout(() => reject(new LostReply()), ms);
  work.then((value) => { clearTimeout(timer); resolve(value); }, (error) => { clearTimeout(timer); reject(error); });
});

/** The first batch state: the servers to write queued, the rest skipped or already done with their reasons. */
export function startBatch({ requestId, action, reason, pool, preflight, now = Date.now() }: { requestId: string; action: BulkAction; reason: string; pool?: string; preflight: PreflightItem[]; now?: number }): Batch {
  return {
    requestId, action, reason, ...(pool && { pool }), startedAt: now, finished: false,
    items: preflight.map((item) => item.state === 'change' ? { target: item.target, state: 'queued' } : { target: item.target, state: 'skipped', message: item.reason }),
  };
}

/**
 * Sends every queued server's write, at most `concurrency` at a time, and
 * reports each change. A server that succeeded is never rolled back.
 */
export async function runBatch(batch: Batch, write: (target: BulkTarget) => Promise<unknown>, onUpdate: (batch: Batch) => void, { concurrency = BULK_CONCURRENCY, timeoutMs = BULK_TIMEOUT_MS } = {}): Promise<Batch> {
  let current = batch;
  const set = (index: number, item: Partial<BatchItem>) => {
    current = { ...current, items: current.items.map((existing, at) => at === index ? { ...existing, ...item } : existing) };
    onUpdate(current);
  };
  const queue = current.items.flatMap((item, index) => item.state === 'queued' ? [index] : []);
  const worker = async () => {
    for (let index = queue.shift(); index !== undefined; index = queue.shift()) {
      set(index, { state: 'sent', message: undefined });
      try {
        await withTimeout(write(current.items[index].target), timeoutMs);
        set(index, { state: 'done', message: undefined });
      } catch (error) {
        set(index, outcomeOf(error, current.requestId));
      }
    }
  };
  await Promise.all(Array.from({ length: Math.max(1, Math.min(concurrency, queue.length)) }, worker));
  current = { ...current, finished: true };
  onUpdate(current);
  return current;
}

/** The failed servers' targets: Retry failed runs preflight again on these alone. */
export const failedTargets = (batch: Batch) => batch.items.filter((item) => item.state === 'failed').map((item) => item.target);

/** The failed and unknown servers' row keys: Select failed puts them back in the selection. */
export const failedOrUnknownKeys = (batch: Batch) => batch.items.filter((item) => item.state === 'failed' || item.state === 'unknown').map((item) => item.target.key);

/**
 * Check again: re-reads each Unknown server. Only a read that sees the write
 * settles it, as Done. A read that does not see it yet leaves it Unknown: a
 * lost write can still land after the read, so it is never counted as failed
 * and never offered for retry.
 */
export async function recheckUnknown(batch: Batch, applied: (item: BatchItem) => Promise<boolean | undefined>, onUpdate: (batch: Batch) => void): Promise<Batch> {
  let current = batch;
  for (const [index, item] of batch.items.entries()) {
    if (item.state !== 'unknown') continue;
    let seen: boolean | undefined;
    try { seen = await applied(item); } catch { seen = undefined; }
    const next: Partial<BatchItem> = seen === true ? { state: 'done', message: undefined } : { state: 'unknown', message: B.results.notSeenYet };
    current = { ...current, items: current.items.map((existing, at) => at === index ? { ...existing, ...next } : existing) };
    onUpdate(current);
  }
  return current;
}

/**
 * A retry's outcome folded into the batch it retries: the retried servers
 * take the retry's state and request ID, everything else (Done, Unknown,
 * Skipped) stays in view.
 */
export function mergeRetry(base: Batch, retry: Batch): Batch {
  // The retry holds the failed servers only, so each of its items replaces that server's failure.
  const retried = new Map(retry.items.map((item) => [item.target.key, item]));
  return {
    ...base,
    finished: retry.finished,
    items: base.items.map((item) => { const next = retried.get(item.target.key); return next ? { ...next, requestId: retry.requestId } : item; }),
  };
}

/** Results failed first, then unknown, skipped and done; queued and sent keep their place at the top while running. */
const ORDER: Record<ResultState, number> = { failed: 0, unknown: 1, sent: 2, queued: 3, skipped: 4, done: 5 };
export const resultsFailedFirst = (items: BatchItem[]) => [...items].sort((a, b) => ORDER[a.state] - ORDER[b.state] || a.target.label.localeCompare(b.target.label, undefined, { numeric: true }));
