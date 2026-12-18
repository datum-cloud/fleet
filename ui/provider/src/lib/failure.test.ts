import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError, fetchMachineCapacities, fetchMachineProfiles } from './api';
import { allocationRecords } from './reservation';
import { readFailure, writeFailure } from './failure';

afterEach(() => vi.unstubAllGlobals());

const response = (data: unknown) => ({ ok: true, status: 200, json: async () => ({ data }) });

describe('failure words', () => {
  it('never carries the server text of a read or a write', () => {
    expect(readFailure(new ApiError(403, 'secret internal detail'))).toEqual({ denied: true, reason: 'Permission denied (403)' });
    expect(readFailure(new ApiError(500, 'secret internal detail')).reason).toBe('Read failed (500)');
    for (const status of [401, 403, 404, 409, 422, 500]) expect(writeFailure(new ApiError(status, 'secret internal detail')).reason).not.toContain('secret');
    expect(writeFailure(new ApiError(409, 'x')).conflict).toBe(true);
    expect(writeFailure(new ApiError(422, 'x')).reason).toBe('Rejected (422)');
  });

  it("keeps this package's own error text, which is written for staff", () => {
    expect(writeFailure(new Error('The selected Device changed.')).reason).toBe('The selected Device changed.');
  });
});

describe('provider list reads', () => {
  it.each([
    ['capacity', fetchMachineCapacities, '/machinecapacities?limit=100'],
    ['profiles', fetchMachineProfiles, '/machineprofiles?limit=100'],
    ['allocations', allocationRecords, '/machineallocations?limit=100'],
  ])('read every page of %s', async (_, read, path) => {
    const item = (name: string) => ({ metadata: { name, namespace: 'default' }, spec: { deviceRef: { name } } });
    const fetch = vi.fn()
      .mockResolvedValueOnce(response({ items: [item('a')], metadata: { continue: 'next+page' } }))
      .mockResolvedValueOnce(response({ items: [item('b')] }));
    vi.stubGlobal('fetch', fetch);
    const items = await (read as () => Promise<{ name?: string; metadata?: { name: string } }[]>)();
    expect(items.map((item) => item.name ?? item.metadata?.name)).toEqual(['a', 'b']);
    expect(fetch.mock.calls[0][0]).toContain(path);
    expect(fetch.mock.calls[1][0]).toContain('continue=next%2Bpage');
  });

  it('starts again from the first page when the continue token expired', async () => {
    const item = (name: string) => ({ metadata: { name, namespace: 'default' }, spec: { deviceRef: { name } } });
    const first = response({ items: [item('a')], metadata: { continue: 'next' } });
    const fetch = vi.fn()
      .mockResolvedValueOnce(first)
      .mockResolvedValueOnce({ ok: false, status: 410, json: async () => ({ error: 'expired' }) })
      .mockResolvedValueOnce(first)
      .mockResolvedValueOnce(response({ items: [item('b')] }));
    vi.stubGlobal('fetch', fetch);
    expect((await fetchMachineCapacities()).map((capacity) => capacity.name)).toEqual(['a', 'b']);
    expect(fetch.mock.calls[2][0]).not.toContain('continue=');
  });

  it('fails rather than loops when a continue token repeats', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(response({ items: [], metadata: { continue: 'again' } })));
    await expect(fetchMachineCapacities()).rejects.toThrow('Pagination repeated');
  });
});
