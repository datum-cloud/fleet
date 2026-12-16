import { ApiError, fetchCatalog, fetchMachines, useCatalog, useMachines } from './api';
import { FIXTURE_CLASSES, FIXTURE_MACHINES, FIXTURE_PROFILES } from './fixtures';
import type { RawMachine } from '../types';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, renderHook, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const machine = (n: number): RawMachine => ({
  ...FIXTURE_MACHINES[0],
  metadata: { name: `m-${String(n).padStart(3, '0')}`, namespace: 'default' },
});
const machines = (count: number) => Array.from({ length: count }, (_, i) => machine(i));
const expired = () => Response.json({ kind: 'Status', code: 410, reason: 'Expired', message: 'continue token expired' }, { status: 410 });

/** An API server that pages each collection by limit and continue. */
function server(collections: Record<string, unknown[]>) {
  return vi.fn(async (input: string, init?: RequestInit) => {
    init?.signal?.throwIfAborted();
    const url = new URL(input, 'http://portal');
    const items = collections[url.pathname.split('/').at(-1)!] ?? [];
    const limit = Number(url.searchParams.get('limit'));
    const start = Number(url.searchParams.get('continue') ?? 0);
    const next = start + limit;
    return Response.json({
      items: items.slice(start, next),
      metadata: next < items.length ? { continue: String(next) } : {},
    });
  });
}

function stub<T>(fetcher: T): T {
  vi.stubGlobal('fetch', fetcher);
  return fetcher;
}

function wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>;
}

describe('list reads', () => {
  it('reads every machine of a project with more than one page', async () => {
    const fetch = stub(server({ machines: machines(250) }));
    const names = (await fetchMachines('demo')).map((m) => m.name);
    expect(names).toEqual(machines(250).map((m) => m.metadata.name));
    expect(fetch).toHaveBeenCalledTimes(3);
  });

  it('reads one page when there is only one, and nothing for an empty project', async () => {
    const fetch = stub(server({ machines: machines(100) }));
    expect(await fetchMachines('demo')).toHaveLength(100);
    expect(fetch).toHaveBeenCalledTimes(1);
    stub(server({}));
    expect(await fetchMachines('demo')).toEqual([]);
  });

  it('sends the continue token back encoded', async () => {
    const fetch = stub(
      vi.fn()
        .mockResolvedValueOnce(Response.json({ items: [machine(1)], metadata: { continue: 'next+/=' } }))
        .mockResolvedValueOnce(Response.json({ items: [machine(2)] }))
    );
    expect(await fetchMachines('demo')).toHaveLength(2);
    expect(fetch.mock.calls[1][0]).toMatch(/\/machines\?limit=100&continue=next%2B%2F%3D$/);
  });

  it('finds classes and profiles past the first page, so a published profile reads as published', async () => {
    const [cls] = FIXTURE_CLASSES;
    const [profile] = FIXTURE_PROFILES;
    const filler = <T extends { metadata: { name: string } }>(item: T, name: string) =>
      Array.from({ length: 100 }, (_, i) => ({ ...item, metadata: { name: `${name}-${i}` } }));
    stub(
      server({
        machineclasses: [...filler(cls, 'class'), { ...cls, metadata: { name: 'last' }, status: { resolvedClass: { profilePolicy: { allowedProfiles: [{ name: profile.metadata.name }] } } } }],
        machineprofiles: [...filler(profile, 'profile'), profile],
      })
    );
    const last = (await fetchCatalog('demo')).find((o) => o.className === 'last');
    expect(last?.profiles).toEqual([expect.objectContaining({ name: profile.metadata.name, published: true })]);
  });

  it('starts again from the first page when the continue token expired, without repeating an item', async () => {
    const all = server({ machines: machines(250) });
    let expiries = 1;
    const fetch = stub(vi.fn(async (input: string) => (input.includes('continue=200') && expiries-- > 0 ? expired() : all(input))));
    const names = (await fetchMachines('demo')).map((m) => m.name);
    expect(names).toEqual(machines(250).map((m) => m.metadata.name));
    expect(fetch).toHaveBeenCalledTimes(6);
  });

  it('gives up when the token keeps expiring', async () => {
    const all = server({ machines: machines(250) });
    const fetch = stub(vi.fn(async (input: string) => (input.includes('continue=') ? expired() : all(input))));
    await expect(fetchMachines('demo')).rejects.toMatchObject({ status: 410 });
    expect(fetch).toHaveBeenCalledTimes(6);
  });

  it('does not start again when the first page itself answers 410', async () => {
    const fetch = stub(vi.fn(async () => expired()));
    await expect(fetchMachines('demo')).rejects.toMatchObject({ status: 410 });
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it('fails rather than loops when a token repeats or the list never ends', async () => {
    const fetch = stub(vi.fn(async () => Response.json({ items: [], metadata: { continue: 'again' } })));
    await expect(fetchMachines('demo')).rejects.toThrow('Pagination repeated');
    expect(fetch).toHaveBeenCalledTimes(2);

    let page = 0;
    stub(vi.fn(async () => Response.json({ items: [], metadata: { continue: String(page++) } })));
    await expect(fetchMachines('demo')).rejects.toBeInstanceOf(ApiError);
    expect(page).toBe(1_000);
  });
});

describe('list queries', () => {
  it('shows an error, not the pages already read, when a later page fails', async () => {
    const all = server({ machines: machines(250) });
    stub(vi.fn(async (input: string) => (input.includes('continue=200') ? Response.json({}, { status: 500 }) : all(input))));
    const { result } = renderHook(() => useMachines('demo'), { wrapper });
    await waitFor(() => expect(result.current.error).toMatchObject({ status: 500 }));
    expect(result.current.data).toBeUndefined();
  });

  it.each([
    ['machines', useMachines, 1],
    ['the catalog', useCatalog, 2],
  ])('stops reading %s when the user leaves the page', async (_, useList, requests) => {
    const signals: AbortSignal[] = [];
    const release: (() => void)[] = [];
    stub(
      vi.fn((_input: string, init?: RequestInit) => {
        init?.signal?.throwIfAborted();
        if (init?.signal) signals.push(init.signal);
        return new Promise((resolve) => release.push(() => resolve(Response.json({ items: [], metadata: { continue: 'next' } }))));
      })
    );
    const { unmount } = renderHook(() => useList('demo'), { wrapper });
    await waitFor(() => expect(signals).toHaveLength(requests));
    unmount();
    expect(signals.every((signal) => signal.aborted)).toBe(true);
    await act(async () => release.forEach((done) => done()));
    expect(signals).toHaveLength(requests);
  });

  it('never overlaps two reads, however long one takes', async () => {
    vi.useFakeTimers();
    const all = server({ machines: machines(250) });
    let open = 0;
    let most = 0;
    const fetch = stub(
      vi.fn(async (input: string) => {
        most = Math.max(most, ++open);
        await new Promise((resolve) => setTimeout(resolve, 8_000));
        open--;
        return all(input);
      })
    );
    const { result, unmount } = renderHook(() => useMachines('demo'), { wrapper });
    // Each read takes 24 s against a 10 s poll.
    await act(() => vi.advanceTimersByTimeAsync(120_000));
    expect(result.current.data).toHaveLength(250);
    expect(fetch.mock.calls.length).toBeGreaterThan(6);
    expect(most).toBe(1);
    unmount();
  });
});
