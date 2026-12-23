import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { INSTALL_SETTINGS_WORDS } from '../../../shared/wording';
import { FIXTURE_CAPACITIES } from '../lib/fixtures';
import { toMachineCapacity } from '../types';
import { startBatch, type Batch, type BulkTarget } from '../lib/bulk';
import { ApiError } from '../lib/api';
import { BulkBar, BulkDialog, BulkResults, resetBulkRun, useBulkRun, type BulkStart } from './bulk-actions';

// Synthetic fixture records only. The API is a stub: no request leaves the test.
const raw = (name: string) => FIXTURE_CAPACITIES.find((item) => item.metadata.name === name)!;
// The batch acts on the inventory namespace only, where its permission is checked.
const target = (name: string): BulkTarget => ({ key: `default/${name}`, label: name, capacity: { ...toMachineCapacity(raw(name)), namespace: 'default' }, stage: 'offered' });

type Call = { method: string; url: string; body?: unknown };
function stubApi(refuse: string) {
  const calls: Call[] = [];
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit = {}) => {
    const method = init.method ?? 'GET';
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    calls.push({ method, url, body });
    const reply = (status: number, payload: unknown) => ({ ok: status < 300, status, json: async () => payload });
    if (method === 'PATCH') {
      if (url.includes(refuse)) return reply(403, { error: 'admission webhook "registration.fleet.datumapis.com" denied the request: capacity cannot leave Disabled: its Device is not Active; clear it first' });
      const name = decodeURIComponent(url.split('/machinecapacities/')[1].split('?')[0]);
      const current = raw(name);
      return reply(200, { data: { ...current, spec: { ...current.spec, ...body.spec } } });
    }
    return reply(200, { data: { items: [] } });
  }));
  return calls;
}
afterEach(() => vi.unstubAllGlobals());

function renderDialog(targets: BulkTarget[], onStart: (start: BulkStart) => void, action: 'takeOff' | 'putUp' = 'takeOff') {
  return render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter><BulkDialog action={action} targets={targets} onClose={() => {}} onStart={onStart} /></MemoryRouter></QueryClientProvider>);
}

describe('the bulk dialog', () => {
  it('names the servers that go on sale with empty install settings, and only those', () => {
    stubApi('');
    const off = (name: string, over: object = {}) => ({ ...target(name), capacity: { ...target(name).capacity!, allocationPolicy: 'Disabled', ...over } });
    renderDialog([off('central1-baremetal-01'), off('central1-baremetal-04', { installTarget: { bootInterface: 'eth0', targetDiskSerial: 'SYNTH-D1' } }), target('central1-baremetal-02')], vi.fn(), 'putUp');
    expect(screen.getByTestId('fleet-plugin-bulk-no-install')).toHaveTextContent(INSTALL_SETTINGS_WORDS.warningBulk(1, 'central1-baremetal-01'));
  });

  it('checks every change with a dry run, moves a refusal to Skipped, asks for the typed count, and starts one batch under one request ID', async () => {
    const calls = stubApi('central1-baremetal-04');
    const onStart = vi.fn();
    // 01 and 04 are for sale; 03 is already off sale.
    renderDialog([target('central1-baremetal-01'), target('central1-baremetal-04'), target('central1-baremetal-03')], onStart);
    const dialog = screen.getByTestId('fleet-plugin-bulk-dialog');
    const count = (state: string) => within(dialog).getByTestId(`fleet-plugin-bulk-preflight-${state}`).dataset.count;
    expect([count('change'), count('done'), count('skip')]).toEqual(['2', '1', '0']);
    fireEvent.change(screen.getByTestId('fleet-plugin-bulk-reason'), { target: { value: 'PDU swap, change CHG-0001' } });
    fireEvent.click(screen.getByTestId('fleet-plugin-bulk-check'));
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-bulk-preflight')).toHaveAttribute('data-fresh', 'true'));
    // Every check is a dry run; nothing was written.
    const patches = calls.filter((call) => call.method === 'PATCH');
    expect(patches).toHaveLength(2);
    expect(patches.every((call) => call.url.includes('dryRun=All'))).toBe(true);
    expect([count('change'), count('done'), count('skip')]).toEqual(['1', '1', '1']);
    expect(within(dialog).getByTestId('fleet-plugin-bulk-preflight-skip')).toHaveTextContent(/Refused in the check/);
    // Take off sale is destructive: the count of servers that change must be typed.
    const run = screen.getByTestId('fleet-plugin-bulk-run');
    expect(run).toBeDisabled();
    fireEvent.change(screen.getByTestId('fleet-plugin-bulk-typed'), { target: { value: '2' } });
    expect(run).toBeDisabled();
    fireEvent.change(screen.getByTestId('fleet-plugin-bulk-typed'), { target: { value: '1' } });
    expect(run).toBeEnabled();
    const requestId = screen.getByTestId('fleet-plugin-bulk-request').textContent!.match(/Request (r-[0-9a-f]{8})/)![1];
    // Each dry run already carried the reason with the request ID.
    expect(patches.map((call) => (call.body as { metadata: { annotations: Record<string, string> } }).metadata.annotations['fleet.datumapis.com/change-reason'])).toEqual(Array(2).fill(`PDU swap, change CHG-0001 (request ${requestId})`));
    fireEvent.click(run);
    const batch: Batch = onStart.mock.calls[0][0].batch;
    expect(batch.requestId).toBe(requestId);
    expect(batch.items.map((item) => [item.target.label, item.state])).toEqual([['central1-baremetal-01', 'queued'], ['central1-baremetal-04', 'skipped'], ['central1-baremetal-03', 'skipped']]);
    // Still nothing written: the page runs the batch.
    expect(calls.filter((call) => call.method === 'PATCH' && !call.url.includes('dryRun=All'))).toHaveLength(0);
  });
});

describe('an API that refuses the change reason (before fleet#441)', () => {
  it('checks the change without the reason, says the reason will not be recorded, and labels the run that way', async () => {
    vi.stubGlobal('fetch', vi.fn(async (_url: string, init: RequestInit = {}) => {
      const reply = (status: number, payload: unknown) => ({ ok: status < 300, status, json: async () => payload });
      if ((init.method ?? 'GET') !== 'PATCH') return reply(200, { data: { items: [] } });
      const body = JSON.parse(String(init.body));
      // An admission that refuses the change-reason annotation; the change alone passes.
      if (body.metadata.annotations['fleet.datumapis.com/change-reason']) return reply(403, { error: 'admission webhook "registration.fleet.datumapis.com" denied the request: registered capacity changes only its allocation policy, cleaning policy, pool label, reservation, reservation release policy and HTTPS install target; registration annotations cannot be added, changed or removed' });
      return reply(200, { data: raw('central1-baremetal-01') });
    }));
    renderDialog([target('central1-baremetal-01')], vi.fn());
    fireEvent.change(screen.getByTestId('fleet-plugin-bulk-reason'), { target: { value: 'PDU swap' } });
    fireEvent.click(screen.getByTestId('fleet-plugin-bulk-check'));
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-bulk-no-reason')).toBeInTheDocument());
    expect(screen.getByTestId('fleet-plugin-bulk-preflight-change')).toHaveAttribute('data-count', '1');
    expect(screen.getByTestId('fleet-plugin-bulk-run')).toHaveTextContent('Take off sale without the reason · 1');
  });
});

describe('the results panel', () => {
  const batch: Batch = {
    requestId: 'r-00009a21', action: 'putUp', reason: 'new delivery PO-0001', pool: 'example-pool', startedAt: 0, finished: true,
    items: [
      { target: target('central1-baremetal-01'), state: 'done' },
      { target: target('central1-baremetal-03'), state: 'unknown', message: 'Sent; no answer. It may have applied: check again.' },
      { target: target('central1-baremetal-06'), state: 'skipped', message: 'Stage Reachable: qualify first.' },
      { target: target('central1-baremetal-07'), state: 'failed', message: 'Refused: example reason.' },
    ],
  };

  it('lists failed first, then unknown and skipped, folds done into one line, and offers retry, select and check', () => {
    const handlers = { onRetryFailed: vi.fn(), onSelectFailed: vi.fn(), onCheckUnknown: vi.fn(), onDismiss: vi.fn() };
    render(<MemoryRouter><BulkResults batch={batch} serverHref={() => undefined} {...handlers} /></MemoryRouter>);
    const list = screen.getByTestId('fleet-plugin-bulk-result-list');
    expect([...list.querySelectorAll('li')].map((item) => item.dataset.state)).toEqual(['failed', 'unknown', 'skipped']);
    expect(screen.getByTestId('fleet-plugin-bulk-done')).toHaveTextContent('1 server');
    expect(screen.getByTestId('fleet-plugin-bulk-meta')).toHaveTextContent('Request r-00009a21 · reason: new delivery PO-0001');
    expect(screen.getByText(/nothing is rolled back/)).toBeInTheDocument();
    fireEvent.click(screen.getByTestId('fleet-plugin-bulk-retry'));
    fireEvent.click(screen.getByTestId('fleet-plugin-bulk-select-failed'));
    fireEvent.click(screen.getByTestId('fleet-plugin-bulk-check-unknown'));
    expect([handlers.onRetryFailed, handlers.onSelectFailed, handlers.onCheckUnknown].map((handler) => handler.mock.calls.length)).toEqual([1, 1, 1]);
    expect(screen.getByTestId('fleet-plugin-bulk-retry')).toHaveTextContent('Retry failed (1)');
  });
});

describe('one batch at a time, kept outside the page', () => {
  it('ignores a second start while a batch runs, merges a retry into the first batch, and re-reads each server with the writer that wrote it', async () => {
    const { result, unmount } = renderHook(() => useBulkRun(() => {}));
    resetBulkRun();
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const first = startBatch({ requestId: 'r-00000001', action: 'putUp', reason: 'x', now: 0, preflight: [
      { target: target('central1-baremetal-01'), state: 'change' }, { target: target('central1-baremetal-03'), state: 'change' }, { target: target('central1-baremetal-07'), state: 'change' },
    ] });
    const firstWriter = { write: vi.fn(async (t: BulkTarget) => { await gate; if (t.label.endsWith('03')) throw new ApiError(403, 'admission webhook "registration.fleet.datumapis.com" denied the request: refused'); if (t.label.endsWith('07')) throw new TypeError('Failed to fetch'); }), applied: vi.fn(async () => undefined) };
    act(() => result.current.start({ batch: first, writer: firstWriter }));
    await waitFor(() => expect(result.current.running).toBe(true));
    expect(result.current.blocked).toMatch(/running/);
    // A second start mid-run is ignored.
    const other = { write: vi.fn(async () => undefined), applied: vi.fn(async () => true) };
    act(() => result.current.start({ batch: startBatch({ requestId: 'r-00000002', action: 'takeOff', reason: 'y', now: 0, preflight: [{ target: target('central1-baremetal-04'), state: 'change' }] }), writer: other }));
    release();
    await waitFor(() => expect(result.current.batch?.finished).toBe(true));
    expect(other.write).not.toHaveBeenCalled();
    expect(result.current.batch!.items.map((item) => item.state)).toEqual(['done', 'failed', 'unknown']);
    // The Unknown keeps the bar from starting an unrelated batch until it is checked or dismissed.
    expect(result.current.blocked).toMatch(/Unknown/);
    // Retry the failed one: it is folded into the same panel; the Unknown stays.
    const retryWriter = { write: vi.fn(async () => undefined), applied: vi.fn(async () => true) };
    act(() => result.current.start({ batch: startBatch({ requestId: 'r-00000003', action: 'putUp', reason: 'x', now: 1, preflight: [{ target: target('central1-baremetal-03'), state: 'change' }] }), writer: retryWriter, retryOf: 'r-00000001' }));
    await waitFor(() => expect(result.current.batch!.items[1].state).toBe('done'));
    expect(result.current.batch!.items.map((item) => [item.state, item.requestId])).toEqual([['done', undefined], ['done', 'r-00000003'], ['unknown', undefined]]);
    // Check unknown re-reads the lost one with the first batch's writer, not the retry's.
    await waitFor(() => expect(result.current.running).toBe(false));
    act(() => result.current.checkUnknown());
    await waitFor(() => expect(firstWriter.applied).toHaveBeenCalledTimes(1));
    expect(retryWriter.applied).not.toHaveBeenCalled();
    unmount();
    // The batch outlives the page: a new mount sees it.
    expect(renderHook(() => useBulkRun(() => {})).result.current.batch?.requestId).toBe('r-00000001');
    resetBulkRun();
  });
});

describe('a different action on the failed servers', () => {
  it('starts its own batch instead of folding into the one whose servers failed', async () => {
    const { result } = renderHook(() => useBulkRun(() => {}));
    resetBulkRun();
    const sale = startBatch({ requestId: 'r-00000010', action: 'putUp', reason: 'x', now: 0, preflight: [{ target: target('central1-baremetal-03'), state: 'change' }] });
    act(() => result.current.start({ batch: sale, writer: { write: async () => { throw new ApiError(403, 'admission webhook "registration.fleet.datumapis.com" denied the request: refused'); }, applied: async () => undefined } }));
    await waitFor(() => expect(result.current.batch?.finished).toBe(true));
    expect(result.current.batch!.items[0].state).toBe('failed');
    // Select failed, then Power on those servers: not a retry, so a fresh batch under its own request ID.
    const power = startBatch({ requestId: 'r-00000011', action: 'On', reason: 'y', now: 1, preflight: [{ target: target('central1-baremetal-03'), state: 'change' }] });
    act(() => result.current.start({ batch: power, writer: { write: async () => undefined, applied: async () => true }, retryOf: 'r-00000010' }));
    await waitFor(() => expect(result.current.batch?.requestId).toBe('r-00000011'));
    expect(result.current.batch!.action).toBe('On');
    resetBulkRun();
  });
});

describe('the bulk bar', () => {
  const renderBar = (blocks: Parameters<typeof BulkBar>[0]['blocks'], onAction = vi.fn()) => {
    render(<BulkBar count={3} onClear={() => {}} onAction={onAction} blocks={blocks} onSelectGroup={() => {}} />);
    fireEvent.keyDown(screen.getByTestId('fleet-plugin-bulk-actions'), { key: 'Enter' });
    return { onAction, menu: screen.getByRole('menu', { name: 'Actions (3)' }) };
  };

  it('starts each power action from its item when the staff member may run it', () => {
    const { onAction, menu } = renderBar({});
    const items = ['On', 'ForceOff', 'ForceRestart', 'PowerCycle'].map((action) => within(menu).getByTestId(`fleet-plugin-bulk-power-${action}`));
    items.forEach((item) => expect(item).not.toHaveAttribute('aria-disabled'));
    fireEvent.click(within(menu).getByTestId('fleet-plugin-bulk-power-ForceOff'));
    expect(onAction).toHaveBeenCalledWith('ForceOff');
  });

  it('disables only the blocked group, with its reason, and names a block on every action on the trigger', () => {
    const { onAction, menu } = renderBar({ power: 'Power operator permission is not available.' });
    expect(within(menu).getByTestId('fleet-plugin-bulk-power-On')).toHaveAccessibleDescription('Power operator permission is not available.');
    expect(within(menu).getByTestId('fleet-plugin-bulk-power-On')).toHaveAttribute('aria-disabled', 'true');
    fireEvent.click(within(menu).getByTestId('fleet-plugin-bulk-putUp'));
    expect(onAction).toHaveBeenCalledWith('putUp');
    cleanup();
    renderBar({ all: 'A bulk batch is already running.' });
    expect(screen.getByTestId('fleet-plugin-bulk-actions')).toHaveAttribute('title', 'A bulk batch is already running.');
    expect(screen.getByTestId('fleet-plugin-bulk-takeOff')).toHaveAttribute('aria-disabled', 'true');
  });
});
