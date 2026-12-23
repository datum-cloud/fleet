import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError, fetchMachineCapacities, fetchMachineProfiles } from './api';
import { allocationRecords } from './reservation';
import { fleetRefusal, readFailure, writeFailure } from './failure';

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

  it.each([
    ['a webhook', 403, 'admission webhook "creator.example.test" denied the request: the server is not Active.'],
    ['a webhook with its own status', 422, 'admission webhook "creator.example.test" denied the request: the server is not Active'],
    ['a policy', 403, `devices.example.test "srv-1" is forbidden: ValidatingAdmissionPolicy 'example' with binding 'example' denied request: the server is not Active`],
  ])('gives the reason of a refusal by %s, not a missing permission', (_, status, message) => {
    expect(writeFailure(new ApiError(status, message))).toEqual({ denied: false, conflict: false, reason: 'Fleet refused it: the server is not Active' });
  });

  it('says Fleet refused when admission gives no reason', () => {
    expect(fleetRefusal(new ApiError(400, 'admission webhook "creator.example.test" denied the request without explanation'))).toBe('Fleet refused it without a reason');
  });

  it('still reads a missing permission as one', () => {
    const forbidden = new ApiError(403, 'devices.example.test "srv-1" is forbidden: User "example-staff" cannot patch resource "devices"');
    expect(fleetRefusal(forbidden)).toBeUndefined();
    expect(writeFailure(forbidden)).toEqual({ denied: true, conflict: false, reason: 'Permission denied (403)' });
    expect(fleetRefusal(new ApiError(500, 'failed calling webhook "creator.example.test": timeout'))).toBeUndefined();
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
