import { describe, expect, it } from 'vitest';
import { applyServerQuery, facetOptions, groupServers, inView, needsAttention, readServerQuery, serverVerdict, viewCounts, writeServerQuery, type Faceted, type ServerQuery } from './server-facets';
import { STOPPED_RELEASE_REASONS } from './server-status';
import type { StageKey } from '../../../shared/wording';

describe('serverVerdict', () => {
  it('names the summary’s stage, health, reason and next step by the shared wording keys', () => {
    expect(serverVerdict({ state: { stage: 'InUse', health: 'OK', heldBy: 'Customer', reasonCode: 'InUse' } })).toEqual({ stage: 'in-use', health: 'ok', heldBy: 'customer', reason: 'InUse' });
    expect(serverVerdict({ state: { stage: 'Reachable', health: 'NeedsAction', heldBy: 'None', reasonCode: 'BMCKeyNotApproved', next: 'Approve the BMC key' } }))
      .toEqual({ stage: 'reachable', health: 'needs-action', heldBy: 'none', reason: 'BMCKeyNotApproved', next: 'Approve the BMC key' });
  });

  it('reads no summary as Unknown with no stage, never a stage it guessed', () => {
    expect(serverVerdict({ state: { health: 'Unknown', reasonCode: 'SummaryMissing' } })).toEqual({ health: 'unknown', heldBy: 'none', reason: 'SummaryMissing' });
  });

  it('names the operation holding the server', () => {
    expect(serverVerdict({ state: { stage: 'InUse', health: 'OK', heldBy: 'Customer', allocationPhase: 'Pending' } }).operation).toBe('allocating');
    expect(serverVerdict({ state: { stage: 'Releasing', health: 'OK', heldBy: 'Release' } }).operation).toBe('wiping');
    expect(serverVerdict({ state: { stage: 'Releasing', health: 'OK', heldBy: 'Customer', reasonCode: 'Reclaiming' } }).operation).toBe('reclaiming');
    expect(serverVerdict({ state: { stage: 'Qualified', health: 'OK', heldBy: 'None', operationKind: 'DevicePowerOperation' } }).operation).toBe('power');
    expect(serverVerdict({ state: { stage: 'Qualified', health: 'OK', heldBy: 'Service' } }).operation).toBe('service');
    expect(serverVerdict({ state: { stage: 'Offered', health: 'OK', heldBy: 'None' } }).operation).toBeUndefined();
    // A release or a reclaim that has stopped runs nothing, unless custody records an operation.
    for (const reasonCode of STOPPED_RELEASE_REASONS) {
      const stopped = { stage: 'Releasing', health: 'NeedsAction', heldBy: 'Release', reasonCode } as const;
      expect(serverVerdict({ state: stopped }).operation).toBeUndefined();
      expect(serverVerdict({ state: { ...stopped, reclaiming: true } }).operation).toBeUndefined();
      expect(serverVerdict({ state: { ...stopped, operationKind: 'DeviceWipe' } }).operation).toBe('wiping');
      expect(serverVerdict({ state: { ...stopped, operationKind: 'DevicePowerOperation' } }).operation).toBe('power');
      expect(serverVerdict({ state: { ...stopped, operationKind: 'DeviceBMCReset' } }).operation).toBe('running');
    }
  });
});

const item = (stage: StageKey, health: 'ok' | 'needs-action' | 'unknown', facility?: string): Faceted => ({
  verdict: { stage, health, heldBy: 'none', ...(health !== 'ok' && { reason: 'Other' }) },
  values: {
    stage: { key: stage, label: stage },
    health: { key: health, label: health },
    reason: health === 'ok' ? undefined : { key: 'Other', label: 'Other' },
    rack: undefined,
    facility: facility ? { key: facility, label: facility } : undefined,
    hardware: undefined,
    model: undefined,
    offering: undefined,
    held: { key: 'none', label: 'No one' },
    customer: undefined,
    capacity: undefined,
    operation: undefined,
  },
});

describe('facets, views and groups', () => {
  const items = [item('offered', 'ok', 'a'), item('offered', 'needs-action', 'b'), item('in-use', 'ok', 'a'), item('retired', 'ok'), item('releasing', 'unknown', 'b')];

  it('counts a facet against every other filter but its own', () => {
    const query: ServerQuery = { view: 'all', facets: { facility: ['a'] }, group: 'none' };
    expect(facetOptions(items, query, 'facility').map((o) => [o.key, o.count, o.selected])).toEqual([['a', 2, true], ['b', 2, false], ['-', 1, false]]);
    expect(facetOptions(items, query, 'stage').map((o) => [o.key, o.count])).toEqual([['offered', 1], ['in-use', 1]]);
    expect(applyServerQuery(items, query)).toHaveLength(2);
  });

  it('keeps a selected option at zero so it can be cleared', () => {
    const query: ServerQuery = { view: 'in-use', facets: { stage: ['retired'] }, group: 'none' };
    expect(facetOptions(items, query, 'stage').find((o) => o.key === 'retired')).toMatchObject({ count: 0, selected: true });
  });

  it('defines the built-in views', () => {
    expect(viewCounts(items, {})).toEqual({ all: 5, 'needs-attention': 2, 'for-sale': 2, 'in-use': 1, retiring: 2 });
    expect(inView('retiring', items[3].verdict)).toBe(true);
  });

  it('groups in stage order, with counts that add up', () => {
    const groups = groupServers(items, 'stage');
    expect(groups.map((g) => g.id)).toEqual(['offered', 'in-use', 'releasing', 'retired']);
    expect(groups.reduce((sum, g) => sum + g.rows.length, 0)).toBe(items.length);
    expect(groupServers(items, 'facility').map((g) => g.id)).toEqual(['a', 'b', '-']);
  });

  it('writes the view into the address and reads back the same query, keeping other parameters', () => {
    const query: ServerQuery = { view: 'needs-attention', facets: { stage: ['offered', 'in-use'], customer: ['Example Org, Inc.'] }, group: 'rack' };
    const params = writeServerQuery(new URLSearchParams('q=a0&pool=p&stage=old'), query);
    expect(params.get('q')).toBe('a0');
    expect(params.get('pool')).toBe('p');
    expect(readServerQuery(new URLSearchParams(params.toString()))).toEqual(query);
    expect(writeServerQuery(new URLSearchParams(), { view: 'all', facets: {}, group: 'none' }).toString()).toBe('');
    expect(readServerQuery(new URLSearchParams('view=bogus&group=bogus'))).toEqual({ view: 'all', facets: {}, group: 'none' });
  });
});

describe('needs attention', () => {
  it('counts a server whose health is not OK for a real reason, never one that only lacks a current summary', () => {
    expect(needsAttention({ health: 'needs-action', reason: 'CommissioningFailed' })).toBe(true);
    expect(needsAttention({ health: 'unknown', reason: 'DiscoveryStale' })).toBe(true);
    expect(needsAttention({ health: 'unknown', reason: 'SummaryMissing' })).toBe(false);
    expect(needsAttention({ health: 'unknown', reason: 'SummaryStale' })).toBe(false);
    expect(needsAttention({ health: 'ok' })).toBe(false);
    // The All servers tab uses the same test.
    expect(inView('needs-attention', { health: 'unknown', reason: 'SummaryMissing', heldBy: 'none' })).toBe(false);
  });
});
