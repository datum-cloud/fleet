import { fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { ReactNode } from 'react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { FIXTURE_QUALIFICATION, fixtureOperations } from '../lib/operation-fixtures';
import { runningFor, useDeviceOperation, useRunningOperations } from '../lib/operations';
import { resetBulkRun } from './bulk-actions';
import { OperationCell, OperationLine, OperationsTab } from './operations';

// Synthetic fixture operations only; the API is a stub.
const MIN = 60_000;
const NOW = Date.parse('2026-12-10T12:00:00Z');
const device = { metadata: { name: FIXTURE_QUALIFICATION.device, namespace: 'default', uid: 'uid-q' }, spec: { claimRef: { name: 'p' }, identity: { model: 'X' } } } as unknown as Device;

function wrap(children: ReactNode) {
  return <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter>{children}</MemoryRouter></QueryClientProvider>;
}

/** The API as the Server page reads it: the Device's custody names the running qualification. */
function stubApi(at: number) {
  const records = fixtureOperations(NOW);
  const qualification = runningFor(records, device.metadata.name)!;
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    const reply = (payload: unknown) => ({ ok: true, status: 200, json: async () => ({ data: payload }) });
    if (url.includes('/devicecustodies/')) return reply({ metadata: { name: device.metadata.name, labels: { 'fleet.datumapis.com/device-uid': 'uid-q' } }, spec: { deviceRef: { name: device.metadata.name }, holder: { type: 'Service' }, fence: 2, activeOperation: { kind: 'DeviceCommissioning', name: qualification.name, fence: 2, phase: qualification.phase, admittedAt: qualification.admittedAt, deadline: qualification.deadline, creator: { username: 'staff@example.com' } } } });
    return { ok: false, status: 404, json: async () => ({ error: 'not found' }) };
  }));
  vi.useFakeTimers({ toFake: ['Date'] });
  vi.setSystemTime(at);
  return records;
}
beforeEach(() => resetBulkRun());
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

describe('one operation, three places', () => {
  async function linesAt(at: number) {
    const records = stubApi(at);
    const qualification = runningFor(records, device.metadata.name)!;
    // The Servers row's Operation cell.
    const row = render(wrap(<OperationCell record={qualification} now={Date.now()} fallback="—" />));
    const rowLine = within(row.container).getByTestId('fleet-plugin-operation-line');
    // The Server page reads the Device's operation from its custody, as the rows do from the custody collection.
    const { result } = renderHook(() => useDeviceOperation(device), { wrapper: ({ children }) => wrap(children) });
    await waitFor(() => expect(result.current?.name).toBe(qualification.name));
    const page = render(wrap(<OperationLine record={result.current!} now={Date.now()} />));
    const pageLine = within(page.container).getByTestId('fleet-plugin-operation-line');
    // Servers › Operations.
    const tab = render(wrap(<OperationsTab read={{ records, unreadable: [] }} serverOf={(name) => ({ label: name })} allServersHref="/servers" />));
    const tabLine = within(tab.container).getAllByTestId('fleet-plugin-operation-line').find((line) => line.closest('tr')?.textContent?.includes(device.metadata.name) && line.dataset.kind === 'DeviceCommissioning')!;
    return [rowLine, pageLine, tabLine];
  }

  it('reads the fixture qualification the same on the row, the Server page and the Operations tab', async () => {
    const lines = await linesAt(NOW);
    expect(lines.map((line) => line.textContent)).toEqual(Array(3).fill('Qualifying · Sent to the site · 2 h 10 min'));
    expect(lines.map((line) => line.dataset.timing)).toEqual(['normal', 'normal', 'normal']);
  });

  it('reads Needs action on all three once it is past the deadline Fleet set at admission', async () => {
    // Admitted 2 h 10 min before NOW with a 4 h deadline: 2 h later it is 10 min past it.
    const lines = await linesAt(NOW + 120 * MIN);
    expect(lines.map((line) => line.dataset.timing)).toEqual(['overdue', 'overdue', 'overdue']);
    expect(lines.map((line) => line.textContent)).toEqual(Array(3).fill('Qualifying · Sent to the site · 4 h 10 minNeeds action'));
  });
});

describe('Servers › Operations', () => {
  it('lists running and recently ended operations, and filters by kind and request', async () => {
    const records = fixtureOperations(NOW);
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(NOW);
    render(wrap(<OperationsTab read={{ records, unreadable: ['DeviceInstallation'] }} serverOf={(name) => ({ label: name })} allServersHref="/servers" />));
    // A kind that could not be read is named, never shown as nothing running.
    expect(screen.getByText(/could not be read.*Install/)).toBeInTheDocument();
    const lines = screen.getAllByTestId('fleet-plugin-operation-line');
    expect(lines.map((line) => line.dataset.timing)).toEqual(expect.arrayContaining(['overdue', 'normal']));
    expect(lines.map((line) => line.dataset.timing)).not.toContain('slow');
    expect(screen.getByTestId('fleet-plugin-operations-counts')).toHaveTextContent(/running/);
  });
});

describe('Servers › Operations for one server', () => {
  it('lists every operation of the server the address names, however old, and clears back to all', async () => {
    const records = fixtureOperations(NOW);
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(NOW);
    const old = { kind: 'DeviceInstallation' as const, name: 'old-install', device: device.metadata.name, phase: 'Failed' as const, createdAt: '2026-11-01T10:00:00Z', finishedAt: '2026-11-01T11:00:00Z' };
    render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={[`/operations?op_server=${device.metadata.name}`]}><OperationsTab read={{ records: [...records, old], unreadable: [] }} serverOf={(name) => ({ label: `label ${name}` })} allServersHref="/servers" /></MemoryRouter></QueryClientProvider>);
    const table = () => within(screen.getByTestId('fleet-plugin-operations-table'));
    const servers = () => table().getAllByRole('row').slice(1).map((row) => within(row).getAllByRole('cell')[0].textContent);
    expect(new Set(servers())).toEqual(new Set([`label ${device.metadata.name}`]));
    expect(servers()).toHaveLength(records.filter((record) => record.device === device.metadata.name).length + 1);
    expect(screen.getByTestId('fleet-plugin-operations-server')).toHaveTextContent(`label ${device.metadata.name}`);
    fireEvent.click(screen.getByRole('button', { name: 'Show all servers' }));
    expect(screen.queryByTestId('fleet-plugin-operations-server')).toBeNull();
    expect(new Set(servers()).size).toBeGreaterThan(1);
  });
});

describe('what runs on each Device, from custody', () => {
  const custody = (name: string, uid: string) => ({ metadata: { name, labels: { 'fleet.datumapis.com/device-uid': uid } }, spec: { deviceRef: { name }, holder: { type: 'Service' }, fence: 1, activeOperation: { kind: 'DeviceWipe', name: `${name}-wipe`, fence: 1, phase: 'Dispatched', admittedAt: '2026-12-10T11:00:00Z', deadline: '2026-12-10T11:40:00Z', creator: { username: 'x' } } } });

  it('reads one custody list, keeps the running operation of each listed Device incarnation, and drops one for another incarnation', async () => {
    const wipe = { metadata: { name: 'srv-a-wipe' }, spec: { deviceRef: { name: 'srv-a' } }, status: { phase: 'Dispatched', fence: 1, progress: { step: 'Erasing', stepStartedAt: '2026-12-10T11:10:00Z', lastReportAt: '2026-12-10T11:20:00Z', reportedAt: '2026-12-10T11:20:00Z' } } };
    vi.stubGlobal('fetch', vi.fn(async (url: unknown) => ({ ok: true, status: 200, json: async () => ({ data: String(url).includes('/devicewipes/') ? wipe : { items: [custody('srv-a', 'uid-a'), custody('srv-b', 'uid-old')] } }) })));
    const uids: Record<string, string> = { 'srv-a': 'uid-a', 'srv-b': 'uid-b' };
    const { result } = renderHook(() => useRunningOperations(true, (name) => uids[name]), { wrapper: ({ children }) => wrap(children) });
    await waitFor(() => expect(result.current.byDevice.get('srv-a')?.progress).toBeDefined());
    expect(result.current.byDevice.size).toBe(1);
    expect(result.current.byDevice.get('srv-a')).toMatchObject({ kind: 'DeviceWipe', phase: 'Dispatched', deadline: '2026-12-10T11:40:00Z', progress: { step: 'Erasing', lastReportAt: '2026-12-10T11:20:00Z' } });
    // One custody list, then each running wipe by name: never the whole wipe collection.
    expect(vi.mocked(fetch).mock.calls.map(([url]) => String(url))).toEqual([expect.stringMatching(/\/devicecustodies\?limit=500$/), expect.stringMatching(/\/devicewipes\/srv-a-wipe$/)]);
  });

  it("does not show a wipe's step from a fence custody has left", async () => {
    // Custody already names srv-a's new fence; its wipe was read before the status caught up. srv-b's step is current.
    const wipe = (name: string, fence: number) => ({ metadata: { name: `${name}-wipe` }, spec: { deviceRef: { name } }, status: { phase: 'Dispatched', fence, progress: { step: 'Erasing', stepStartedAt: '2026-12-10T11:10:00Z', reportedAt: '2026-12-10T11:20:00Z' } } });
    const moved = custody('srv-a', 'uid-a');
    moved.spec.activeOperation.fence = 2;
    vi.stubGlobal('fetch', vi.fn(async (url: unknown) => ({ ok: true, status: 200, json: async () => ({ data: String(url).includes('/devicewipes/srv-a') ? wipe('srv-a', 1) : String(url).includes('/devicewipes/') ? wipe('srv-b', 1) : { items: [moved, custody('srv-b', 'uid-b')] } }) })));
    const { result } = renderHook(() => useRunningOperations(true, (name) => name.replace('srv', 'uid')), { wrapper: ({ children }) => wrap(children) });
    await waitFor(() => expect(result.current.byDevice.get('srv-b')?.progress).toBeDefined());
    expect(result.current.byDevice.get('srv-a')).toMatchObject({ kind: 'DeviceWipe', phase: 'Dispatched', admittedAt: '2026-12-10T11:00:00Z' });
    expect(result.current.byDevice.get('srv-a')?.progress).toBeUndefined();
  });

  it('says what runs is not known when custody cannot be read, never that nothing runs', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => ({ ok: false, status: 403, json: async () => ({ error: 'forbidden' }) })));
    const { result } = renderHook(() => useRunningOperations(true, () => undefined), { wrapper: ({ children }) => wrap(children) });
    await waitFor(() => expect(result.current.failed).toBe(true));
    expect(result.current.byDevice.size).toBe(0);
  });
});
