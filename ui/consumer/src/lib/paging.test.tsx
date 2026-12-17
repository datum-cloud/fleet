import {
  ApiError,
  fetchCatalog,
  fetchMachines,
  pollInterval,
  useCatalog,
  useCreateMachine,
  useMachines,
  useReleaseMachine,
  useRestartMachine,
  useSetMachinePower,
} from './api';
import { FIXTURE_CLASSES, FIXTURE_MACHINES, FIXTURE_PROFILES } from './fixtures';
import type { RawMachine } from '../types';
import { focusManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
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

  it('reads on past a page with no items', async () => {
    stub(
      vi.fn()
        .mockResolvedValueOnce(Response.json({ items: null, metadata: { continue: 'next' } }))
        .mockResolvedValueOnce(Response.json({ items: [machine(1)] }))
    );
    expect(await fetchMachines('demo')).toHaveLength(1);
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
    const last = (await fetchCatalog('demo')).offerings.find((o) => o.className === 'last');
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
    // Each read takes 24 s. The window comes back every 5 s, which asks for a read each time.
    for (let i = 0; i < 24; i++) {
      await act(() => vi.advanceTimersByTimeAsync(5_000));
      act(() => focusManager.onFocus());
    }
    expect(result.current.data).toHaveLength(250);
    expect(fetch.mock.calls.length).toBeGreaterThan(6);
    expect(most).toBe(1);
    unmount();
  });
});

describe('polling', () => {
  const READY = FIXTURE_MACHINES[0];
  const SETTLING = FIXTURE_MACHINES[1];
  const list = (raw: RawMachine, count: number) =>
    Array.from({ length: count }, (_, i) => ({ ...raw, metadata: { name: `m-${i}` } }));

  it('waits longer for each page, up to a minute, and never less than the base', () => {
    expect([0, 1, 2, 5, 6, 100].map((pages) => pollInterval(10_000, pages))).toEqual([10_000, 10_000, 20_000, 50_000, 60_000, 60_000]);
  });

  it.each([
    ['one page', READY, 100, 10_000],
    ['one page still changing', SETTLING, 100, 3_000],
    ['three pages', READY, 250, 30_000],
    ['three pages still changing', SETTLING, 250, 9_000],
  ])('reads %s of machines again on time', async (_, raw, count, interval) => {
    vi.useFakeTimers();
    const fetch = stub(server({ machines: list(raw, count) }));
    const { unmount } = renderHook(() => useMachines('demo'), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(1));
    const once = fetch.mock.calls.length;
    await act(() => vi.advanceTimersByTimeAsync(interval - 10));
    expect(fetch).toHaveBeenCalledTimes(once);
    await act(() => vi.advanceTimersByTimeAsync(10));
    expect(fetch).toHaveBeenCalledTimes(2 * once);
    unmount();
  });

  it('counts the pages of profiles, not only of classes, for the catalog', async () => {
    vi.useFakeTimers();
    const profiles = Array.from({ length: 250 }, (_, i) => ({ ...FIXTURE_PROFILES[0], metadata: { name: `p-${i}` } }));
    const fetch = stub(server({ machineclasses: FIXTURE_CLASSES, machineprofiles: profiles }));
    const { result, unmount } = renderHook(() => useCatalog('demo'), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(1));
    expect(result.current.data).toHaveLength(FIXTURE_CLASSES.length);
    await act(() => vi.advanceTimersByTimeAsync(29_000));
    expect(fetch).toHaveBeenCalledTimes(4);
    await act(() => vi.advanceTimersByTimeAsync(1_000));
    expect(fetch).toHaveBeenCalledTimes(8);
    unmount();
  });
});

describe('writes', () => {
  const INPUT = { name: 'm-new', machineClass: 'c', machineProfile: 'p', location: 'l' };

  /** Lists answer at once until `hold`, then wait for ever; writes always answer. */
  function holdingServer() {
    const state = { held: false, lists: 0 };
    stub(
      vi.fn(async (_input: string, init?: RequestInit) => {
        if (init?.method !== 'GET') return Response.json({});
        state.lists++;
        if (state.held) await new Promise((_, reject) => init?.signal?.addEventListener('abort', () => reject(init.signal?.reason)));
        return Response.json({ items: [machine(1)] });
      })
    );
    return state;
  }

  it.each([
    ['create', () => useCreateMachine('demo'), INPUT],
    ['release', () => useReleaseMachine('demo'), 'm-001'],
    ['power', () => useSetMachinePower('demo'), { name: 'm-001', state: 'On' }],
    ['restart', () => useRestartMachine('demo'), 'm-001'],
  ])('finishes a %s without waiting for the list, which it reads again', async (_, useWrite, input) => {
    const state = holdingServer();
    const { result, unmount } = renderHook(() => ({ list: useMachines('demo'), write: useWrite() }), { wrapper });
    await waitFor(() => expect(result.current.list.data).toHaveLength(1));
    state.held = true;
    await act(async () => void (await result.current.write.mutateAsync(input as never)));
    expect(state.lists).toBe(2);
    unmount();
  });

  it('reads the list again on return when the user left before the refresh was done', async () => {
    const state = holdingServer();
    const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
    const shared = ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>;
    const first = renderHook(() => ({ list: useMachines('demo'), create: useCreateMachine('demo') }), { wrapper: shared });
    await waitFor(() => expect(first.result.current.list.data).toHaveLength(1));
    state.held = true;
    await act(async () => void (await first.result.current.create.mutateAsync(INPUT)));
    first.unmount();
    state.held = false;
    const back = renderHook(() => useMachines('demo'), { wrapper: shared });
    await waitFor(() => expect(state.lists).toBe(3));
    back.unmount();
  });
});
