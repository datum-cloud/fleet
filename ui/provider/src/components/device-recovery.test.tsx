import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Device, DeviceCustody, DeviceReleaseRecovery } from '../../../shared/fleet-api';
import { FIXTURE_NAMES, inventoryFixture } from '../lib/inventory-fixtures';
import { fixtureCustody } from '../lib/power-fixtures';
import { serverState, type RawServerStatus } from '../lib/server-status';
import { summary } from '../test/server-status';
import { capacityMenu, type CapacityTableRow } from './capacity-table';
import { DeviceRecoveryControl } from './device-recovery';
import { forgetUnanswered } from './erase-request';
import { RowMenu } from './row-menu';
import { useServerActions } from './server-actions';

const SERVER = FIXTURE_NAMES.server;
const named = () => structuredClone(inventoryFixture.devices.find(device => device.metadata.name === SERVER)!) as Device;
const NAME = named().spec.displayName!;
const CREATE = 'Create a DeviceReleaseRecovery to wipe and release it';
const stopped = (next = CREATE) => summary({ name: SERVER }, { stage: 'Releasing', health: 'NeedsAction', heldBy: { type: 'Release' }, reasons: [{ reason: 'WipeFailed' }], next });
const held = (fence = 12): DeviceCustody => ({ ...fixtureCustody(SERVER)!, spec: { ...fixtureCustody(SERVER)!.spec, holder: { type: 'Release', allocationRef: { name: 'alloc-a' } }, fence } });
const past = (status: DeviceReleaseRecovery['status']) => ({ metadata: { name: `${SERVER}-recovery-old`, creationTimestamp: '2026-01-02T03:04:05Z', labels: { 'fleet.datumapis.com/device-uid': named().metadata.uid } }, spec: { deviceRef: { name: SERVER } }, status }) as unknown as DeviceReleaseRecovery;

interface Api { allowed?: boolean; custody?: DeviceCustody; status?: RawServerStatus; recoveries?: DeviceReleaseRecovery[]; create?: () => Response }
const json = (data: unknown, status = 200) => Response.json(status < 400 ? { data } : { error: data }, { status });

/** The API, read afresh on each request so a test can change it. */
function stub(api: Api = {}) {
  const fetch = vi.fn(async (url: string, init: RequestInit = {}) => {
    if (url.includes('selfsubjectaccessreviews')) return json({ status: { allowed: api.allowed ?? true } });
    if (url.includes('selfsubjectreviews')) return json({ status: { userInfo: { username: 'alice@example.com', uid: 'alice-uid' } } });
    if (url.includes('/devicecustodies/')) return json(api.custody ?? held());
    if (url.includes('/serverstatuses')) return json({ items: [api.status ?? stopped()] });
    if (url.includes('/machineallocations')) return json({ items: [{ metadata: { name: 'alloc-a', namespace: 'default', uid: 'alloc-a-uid' }, spec: { deviceRef: { name: SERVER } }, status: { phase: 'Releasing' } }] });
    if (url.includes('/devicereleaserecoveries') && init.method === 'POST') return api.create?.() ?? json({ metadata: { name: 'created', uid: 'created-uid' } }, 201);
    if (url.includes('/devicereleaserecoveries')) return json({ items: api.recoveries ?? [] });
    throw new Error(`Unexpected request ${url}`);
  });
  vi.stubGlobal('fetch', fetch);
  return fetch;
}
const posts = (fetch: ReturnType<typeof stub>) => fetch.mock.calls.filter(([url, init]) => url.includes('/devicereleaserecoveries') && init?.method === 'POST');

function show() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(<QueryClientProvider client={client}><DeviceRecoveryControl device={named()} /></QueryClientProvider>);
  return client;
}
async function confirmRecovery() {
  await waitFor(() => expect(screen.getByRole('button', { name: 'Continue' })).toBeEnabled());
  fireEvent.change(screen.getByRole('textbox', { name: 'Reason' }), { target: { value: ' Drive replaced ' } });
  fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
}
async function openDialog() {
  const button = await screen.findByRole('button', { name: 'Recover' });
  await waitFor(() => expect(button).toBeEnabled());
  fireEvent.click(button);
  return screen.getByRole('dialog');
}
const settle = () => act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });

beforeEach(() => vi.stubGlobal('confirm', vi.fn(() => true)));
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); forgetUnanswered(); });

describe('Recover control', () => {
  it('asks again naming the server, then sends exactly what custody showed, once', async () => {
    const fetch = stub();
    show();
    expect(await openDialog()).toHaveTextContent('Allocation alloc-a · holder Release · fence 12');
    await confirmRecovery();
    expect(posts(fetch)).toHaveLength(0);
    expect(screen.getByRole('alert')).toHaveTextContent(`Erase every drive of ${NAME} and release it?`);
    fireEvent.click(screen.getByRole('button', { name: `Recover ${NAME}` }));
    await waitFor(() => expect(posts(fetch)).toHaveLength(1));
    const [url, init] = posts(fetch)[0];
    expect(url).toMatch(/\/namespaces\/default\/devicereleaserecoveries$/);
    expect(JSON.parse(String(init!.body))).toEqual({
      apiVersion: 'fleet.datumapis.com/v1alpha1',
      kind: 'DeviceReleaseRecovery',
      metadata: { generateName: `${SERVER}-recovery-`, namespace: 'default', labels: { 'fleet.datumapis.com/device-uid': named().metadata.uid, 'fleet.datumapis.com/allocation-uid': 'alloc-a-uid' } },
      spec: {
        creator: { username: 'alice@example.com', uid: 'alice-uid' },
        deviceRef: { name: SERVER },
        authority: { serviceRequest: { reason: 'Drive replaced' } },
        expectedSystemUUID: named().spec.identity.systemUUID!.toLowerCase(),
        allocationRef: { name: 'alloc-a' },
        expectedHolder: 'Release',
        expectedFence: 12,
      },
    });
  });

  it('asks again when custody changes after Continue, and sends nothing', async () => {
    const api: Api = {};
    const fetch = stub(api);
    const client = show();
    await openDialog();
    await confirmRecovery();
    api.custody = held(13);
    await act(async () => { await client.refetchQueries(); });
    await waitFor(() => expect(screen.queryByRole('button', { name: `Recover ${NAME}` })).toBeNull());
    expect(screen.getByRole('dialog')).toHaveTextContent('Server changed. Nothing was sent.');
    expect(screen.getByRole('dialog')).toHaveTextContent('fence 13');
    expect(posts(fetch)).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    fireEvent.click(screen.getByRole('button', { name: `Recover ${NAME}` }));
    await waitFor(() => expect(posts(fetch)).toHaveLength(1));
    expect(JSON.parse(String(posts(fetch)[0][1]!.body)).spec.expectedFence).toBe(13);
  });

  it('is hidden without the recovery operator permission', async () => {
    const fetch = stub({ allowed: false });
    show();
    await settle();
    expect(screen.queryByRole('button', { name: 'Recover' })).toBeNull();
    const review = JSON.parse(String(fetch.mock.calls.find(([url]) => url.includes('selfsubjectaccessreviews'))![1]!.body));
    expect(review.spec.resourceAttributes).toEqual({ group: 'fleet.datumapis.com', version: 'v1alpha1', resource: 'devicereleaserecoveries', namespace: 'default', verb: 'create' });
  });

  it.each<[string, RawServerStatus]>([
    ['another step comes first', stopped('Put the drive back, then let discovery read the server')],
    ['the release goes on', summary({ name: SERVER }, { stage: 'Releasing', heldBy: { type: 'Release' } })],
    ['the server is free', summary({ name: SERVER }, { stage: 'Offered' })],
  ])('is hidden when %s', async (_, status) => {
    const fetch = stub({ status });
    show();
    await waitFor(() => expect(fetch.mock.calls.some(([url]) => url.includes('/serverstatuses'))).toBe(true));
    await settle();
    expect(screen.queryByRole('button', { name: 'Recover' })).toBeNull();
  });

  it('is disabled while a recovery is in progress, and shows it', async () => {
    stub({ recoveries: [past({ phase: 'Wiping' })] });
    show();
    const button = await screen.findByRole('button', { name: 'Recover' });
    await waitFor(() => expect(button).toHaveAccessibleDescription(`Recovery ${SERVER}-recovery-old is in progress`));
    expect(button).toBeDisabled();
    expect(await screen.findByTestId('fleet-plugin-recover-outcome')).toHaveTextContent(/^Recover · Wiping/);
  });

  it('says in the dialog why Fleet refused the last one', async () => {
    stub({ recoveries: [past({ phase: 'Failed', reason: 'DrivesNotErasable', message: 'the site would refuse disk-0', finishedAt: '2026-01-02T03:05:05Z' })] });
    show();
    expect(await openDialog()).toHaveTextContent(`Last recovery ${SERVER}-recovery-old: Refused · DrivesNotErasable · the site would refuse disk-0`);
  });

  it('says Fleet’s refusal of the create and that nothing was created', async () => {
    stub({ create: () => json('admission webhook "admission.example.test" denied the request: the creator is not the caller', 403) });
    show();
    await openDialog();
    await confirmRecovery();
    fireEvent.click(screen.getByRole('button', { name: `Recover ${NAME}` }));
    await waitFor(() => expect(within(screen.getByRole('dialog')).getByRole('status')).toHaveTextContent('Fleet refused it: the creator is not the caller. Nothing was created.'));
  });

  it('stays off after an unknown outcome', async () => {
    const fetch = stub({ create: () => json('Upstream timeout', 504) });
    show();
    await openDialog();
    await confirmRecovery();
    fireEvent.click(screen.getByRole('button', { name: `Recover ${NAME}` }));
    await waitFor(() => expect(screen.getByRole('dialog')).toHaveTextContent('Outcome unknown.'));
    expect(screen.getByRole('button', { name: 'Continue' })).toBeDisabled();
    expect(posts(fetch)).toHaveLength(1);
  });
});

describe('Recover from a row’s menu', () => {
  const shown = vi.fn();
  function Row({ status }: { status: RawServerStatus }) {
    const device = named();
    const actions = useServerActions({ show: shown, clear: () => {}, wipe: name => (name === SERVER ? device : undefined) });
    const row = { name: SERVER, namespace: 'default', device: SERVER, liveDeviceUID: device.metadata.uid, label: NAME, saleRecord: false, state: serverState(status), actions: {}, labels: {} } as unknown as CapacityTableRow;
    const start = (open?: typeof actions.startWipe) => open && { start: open };
    return <><RowMenu label="Actions" actions={capacityMenu(row, undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined, start(actions.startWipe), undefined, start(actions.startRecover))} />{actions.dialogs}</>;
  }
  const showRow = (status: RawServerStatus) => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><Row status={status} /></QueryClientProvider>);
  const openMenu = async () => fireEvent.keyDown(await screen.findByTestId('fleet-plugin-row-menu'), { key: 'Enter' });

  it('opens the same dialog and sends the same request once', async () => {
    const fetch = stub();
    showRow(stopped());
    await waitFor(async () => { await openMenu(); expect(screen.getByRole('menuitem', { name: /^Recover…/ })).toBeInTheDocument(); });
    fireEvent.click(screen.getByRole('menuitem', { name: /^Recover…/ }));
    await screen.findByRole('dialog');
    await confirmRecovery();
    fireEvent.click(screen.getByRole('button', { name: `Recover ${NAME}` }));
    await waitFor(() => expect(shown).toHaveBeenCalledWith('Recovery requested'));
    expect(posts(fetch)).toHaveLength(1);
  });

  it('is not listed when a recovery is not the next step', async () => {
    stub();
    showRow(summary({ name: SERVER }, { stage: 'Offered' }));
    await waitFor(async () => { await openMenu(); expect(screen.getByRole('menuitem', { name: /^Wipe…/ })).toBeInTheDocument(); });
    await settle();
    expect(screen.queryByRole('menuitem', { name: /Recover/ })).toBeNull();
  });
});
