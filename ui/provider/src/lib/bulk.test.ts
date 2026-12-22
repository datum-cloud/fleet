import { describe, expect, it, vi } from 'vitest';
import type { MachineCapacity } from '../types';
import { ApiError } from './api';
import { failedOrUnknownKeys, failedTargets, mergeRetry, recheckUnknown, resultsFailedFirst, runBatch, salePreflight, startBatch, type BatchItem, type BulkTarget } from './bulk';
import { CHANGE_REASON, salePatch, type SaleChoice } from './sale-settings';

// Synthetic records only.
const capacity = (name: string, extra: Partial<MachineCapacity> = {}) => ({ name, namespace: 'default', device: name, allocationPolicy: 'Disabled', labels: {}, resourceVersion: '7', prepared: { state: 'True' }, healthy: { state: 'True' }, available: { state: 'True' }, ...extra }) as unknown as MachineCapacity;
const target = (name: string, extra: Partial<BulkTarget> = {}): BulkTarget => ({ key: `device:default/${name}`, label: name, capacity: capacity(name), stage: 'qualified', ...extra });

describe('bulk preflight', () => {
  it('sorts Put up for sale into will change, already done and skipped, each with its reason', () => {
    const items = salePreflight('putUp', [
      target('srv-a'),
      target('srv-b', { capacity: capacity('srv-b', { allocationPolicy: 'Enabled' }) }),
      target('srv-c', { stage: 'reachable' }),
      target('srv-d', { capacity: undefined }),
    ]);
    expect(items.map((item) => [item.target.label, item.state, item.reason])).toEqual([
      ['srv-a', 'change', undefined],
      ['srv-b', 'done', 'Already for sale.'],
      ['srv-c', 'skip', 'Stage Reachable: qualify first.'],
      ['srv-d', 'skip', 'No sale record: register the server first.'],
    ]);
  });

  it('skips a planned server: it has no Device and cannot be put on sale', () => {
    const items = salePreflight('putUp', [target('srv-p', { capacity: capacity('srv-p', { planned: true }) })]);
    expect(items.map((item) => [item.state, item.reason])).toEqual([['skip', 'Planned: no server is attached yet, so it cannot be put on sale.']]);
  });

  it('takes a server off sale whatever holds it: in-use servers keep their customers', () => {
    const items = salePreflight('takeOff', [target('srv-a', { capacity: capacity('srv-a', { allocationPolicy: 'Enabled', machine: 'm-1' }), stage: 'in-use' }), target('srv-b')]);
    expect(items.map((item) => item.state)).toEqual(['change', 'done']);
  });
});

describe('a bulk run', () => {
  const choice: SaleChoice = { pool: 'example-pool', location: 'example-location', cleaningPolicy: 'example-cleaning', reason: 'new delivery PO-0001' };

  it('reports an API refusal as Failed and a lost reply as Unknown, carries the request ID in every write, and retries only the failed', async () => {
    const targets = [target('srv-a'), target('srv-b'), target('srv-c'), target('srv-d', { stage: 'reachable' })];
    const batch = startBatch({ requestId: 'r-0000abcd', action: 'putUp', reason: choice.reason, preflight: salePreflight('putUp', targets), now: 0 });
    const reasons: string[] = [];
    // srv-b: admission refuses; srv-c: the request is sent and no answer comes back.
    const write = vi.fn(async (item: BulkTarget) => {
      const patch = salePatch(item.capacity!, 'putUp', choice, { requestId: batch.requestId, withReason: true });
      reasons.push(patch.metadata.annotations[CHANGE_REASON]!);
      if (item.label === 'srv-b') throw new ApiError(403, 'admission webhook "registration.fleet.datumapis.com" denied the request: cleaning policy "example-cleaning" does not resolve');
      if (item.label === 'srv-c') return new Promise(() => {});
    });
    const updates: string[] = [];
    const result = await runBatch(batch, write, (next) => updates.push(next.items.map((item) => item.state[0]).join('')), { timeoutMs: 20 });
    expect(result.finished).toBe(true);
    expect(result.items.map((item) => [item.target.label, item.state])).toEqual([['srv-a', 'done'], ['srv-b', 'failed'], ['srv-c', 'unknown'], ['srv-d', 'skipped']]);
    expect(result.items[1].message).toMatch(/example-cleaning/);
    expect(result.items[2].message).toMatch(/no answer/);
    expect(reasons).toEqual(Array(3).fill('new delivery PO-0001 (request r-0000abcd)'));
    // Failed first, then unknown; skipped and done after.
    expect(resultsFailedFirst(result.items).map((item) => item.state)).toEqual(['failed', 'unknown', 'skipped', 'done']);

    // Retry failed: preflight again on the failed servers only; the done server is never written twice.
    write.mockClear();
    const retry = startBatch({ requestId: 'r-0000abce', action: 'putUp', reason: choice.reason, preflight: salePreflight('putUp', failedTargets(result)), now: 1 });
    await runBatch(retry, async () => undefined, () => {}, { timeoutMs: 20 });
    expect(retry.items.map((item) => item.target.label)).toEqual(['srv-b']);
    expect(failedOrUnknownKeys(result)).toEqual(['device:default/srv-b', 'device:default/srv-c']);
  });

  it('settles an Unknown only when a read sees the write: not seen yet and no answer both stay Unknown, never Failed', async () => {
    const batch = { ...startBatch({ requestId: 'r-1', action: 'takeOff', reason: 'x', preflight: [], now: 0 }), finished: true, items: [
      { target: target('srv-a'), state: 'unknown' as const }, { target: target('srv-b'), state: 'unknown' as const }, { target: target('srv-c'), state: 'unknown' as const }, { target: target('srv-d'), state: 'done' as const },
    ] };
    const answers: Record<string, boolean | undefined> = { 'srv-a': true, 'srv-b': false, 'srv-c': undefined };
    const read = vi.fn(async (item: BatchItem) => answers[item.target.label]);
    const result = await recheckUnknown(batch, read, () => {});
    expect(result.items.map((item) => item.state)).toEqual(['done', 'unknown', 'unknown', 'done']);
    expect(failedTargets(result)).toEqual([]);
    expect(read).toHaveBeenCalledTimes(3);
  });

  it('folds a retry into the batch it retries, so Done and Unknown servers stay in view', () => {
    const base = { ...startBatch({ requestId: 'r-1', action: 'putUp', reason: 'x', preflight: [], now: 0 }), finished: true, items: [
      { target: target('srv-a'), state: 'done' as const }, { target: target('srv-b'), state: 'failed' as const, message: 'refused' }, { target: target('srv-c'), state: 'unknown' as const },
    ] };
    const retry = { ...startBatch({ requestId: 'r-2', action: 'putUp', reason: 'x', preflight: salePreflight('putUp', [target('srv-b')]), now: 1 }), finished: true, items: [{ target: target('srv-b'), state: 'done' as const }] };
    const merged = mergeRetry(base, retry);
    expect(merged.items.map((item) => [item.target.label, item.state, item.requestId])).toEqual([['srv-a', 'done', undefined], ['srv-b', 'done', 'r-2'], ['srv-c', 'unknown', undefined]]);
    expect(merged.requestId).toBe('r-1');
  });

  it('takes a sale record in any namespace off sale, but puts up for sale only in the inventory namespace, where the batch\'s pool and policies resolve', () => {
    expect(salePreflight('takeOff', [target('srv-x', { capacity: capacity('srv-x', { namespace: 'other', allocationPolicy: 'Enabled' }) })])[0].state).toBe('change');
    expect(salePreflight('putUp', [target('srv-y', { capacity: capacity('srv-y', { namespace: 'other' }) })])[0]).toMatchObject({ state: 'skip', reason: expect.stringMatching(/another namespace/) });
  });

  it('never sends more than the concurrency limit at once', async () => {
    const targets = Array.from({ length: 10 }, (_, index) => target(`srv-${index}`));
    const batch = startBatch({ requestId: 'r-2', action: 'putUp', reason: 'x', preflight: salePreflight('putUp', targets), now: 0 });
    let inFlight = 0, most = 0;
    await runBatch(batch, async () => { inFlight++; most = Math.max(most, inFlight); await new Promise((resolve) => setTimeout(resolve, 2)); inFlight--; }, () => {}, { concurrency: 3 });
    expect(most).toBe(3);
  });
});
