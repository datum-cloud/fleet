import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Device, DeviceCustody, DeviceWipeRequest } from '../../../shared/fleet-api';
import { FIXTURE_NAMES, inventoryFixture } from '../lib/inventory-fixtures';
import { fixtureCustody } from '../lib/power-fixtures';
import { fixtureWipeRequests } from '../lib/wipe-fixtures';
import { DeviceWipeControl } from './device-wipe';

const named = (name: string) => structuredClone(inventoryFixture.devices.find(device => device.metadata.name === name)!) as Device;
const SERVER = FIXTURE_NAMES.server;
const NAME = named(SERVER).spec.displayName!;

interface Api {
  allowed?: boolean;
  custody?: DeviceCustody | null | number;
  requests?: DeviceWipeRequest[] | number;
  caller?: { username: string; uid?: string } | number;
  create?: (body: unknown) => Response | Promise<Response>;
}

const json = (data: unknown, status = 200) => Response.json(status < 400 ? { data } : { error: typeof data === 'string' ? data : 'Failed' }, { status });

function stub(api: Api = {}) {
  const { allowed = true, custody = fixtureCustody(SERVER), requests = [], caller = { username: 'alice@example.com', uid: 'alice-uid' } } = api;
  const fetch = vi.fn(async (url: string, init: RequestInit = {}) => {
    if (url.includes('selfsubjectaccessreviews')) return json({ status: { allowed } });
    if (url.includes('selfsubjectreviews')) return typeof caller === 'number' ? json('Failed', caller) : json({ status: { userInfo: caller } });
    if (url.includes('/devicecustodies/')) return typeof custody === 'number' ? json('Failed', custody) : custody === null ? json('Not found', 404) : json(custody);
    if (url.includes('/devicewiperequests') && init.method === 'POST') return api.create ? api.create(JSON.parse(String(init.body))) : json({ ...JSON.parse(String(init.body)), metadata: { name: 'created', uid: 'created-uid' } }, 201);
    if (url.includes('/devicewiperequests')) return typeof requests === 'number' ? json('Failed', requests) : json({ items: requests });
    throw new Error(`Unexpected request ${url}`);
  });
  vi.stubGlobal('fetch', fetch);
  return fetch;
}

function show(device: Device) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return { ...render(<QueryClientProvider client={client}><DeviceWipeControl device={device} /></QueryClientProvider>), client };
}

const wipeButton = () => screen.findByRole('button', { name: 'Wipe' });
async function openDialog() {
  const button = await wipeButton();
  await waitFor(() => expect(button).toBeEnabled());
  fireEvent.click(button);
  return screen.getByRole('dialog');
}
const posts = (fetch: ReturnType<typeof stub>) => fetch.mock.calls.filter(([url, init]) => url.includes('/devicewiperequests') && init?.method === 'POST');
const reason = (value: string) => fireEvent.change(screen.getByRole('textbox', { name: 'Reason' }), { target: { value } });

beforeEach(() => vi.stubGlobal('confirm', vi.fn(() => true)));
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });

describe('Wipe control', () => {
  it('asks again naming the server, then sends the exact request once', async () => {
    const fetch = stub();
    const device = named(SERVER);
    show(device);
    await openDialog();
    reason('  Drive moved from another server  ');
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(posts(fetch)).toHaveLength(0);
    expect(screen.getByRole('alert')).toHaveTextContent(`Erase every drive of ${NAME}?`);
    fireEvent.click(screen.getByRole('button', { name: 'Back' }));
    expect(screen.queryByRole('alert')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    fireEvent.click(screen.getByRole('button', { name: `Wipe ${NAME}` }));
    await waitFor(() => expect(posts(fetch)).toHaveLength(1));
    const [url, init] = posts(fetch)[0];
    expect(url).toBe('/api/internal/apis/resourcemanager.miloapis.com/v1alpha1/projects/datum-cloud/control-plane/apis/fleet.datumapis.com/v1alpha1/namespaces/default/devicewiperequests');
    expect(JSON.parse(String(init!.body))).toEqual({
      apiVersion: 'fleet.datumapis.com/v1alpha1',
      kind: 'DeviceWipeRequest',
      metadata: { generateName: `${SERVER}-wipe-`, namespace: 'default', labels: { 'fleet.datumapis.com/device-uid': device.metadata.uid } },
      spec: {
        creator: { username: 'alice@example.com', uid: 'alice-uid' },
        deviceRef: { name: SERVER },
        authority: { serviceRequest: { reason: 'Drive moved from another server' } },
        expectedSystemUUID: device.spec.identity.systemUUID!.toLowerCase(),
      },
    });
    expect(await screen.findByRole('status')).toHaveTextContent('Wipe requested');
  });

  it('requires a reason and sends nothing without one', async () => {
    const fetch = stub();
    show(named(SERVER));
    await openDialog();
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('alert')).toHaveTextContent(/Reason/);
    expect(screen.queryByRole('button', { name: `Wipe ${NAME}` })).toBeNull();
    expect(posts(fetch)).toHaveLength(0);
  });

  it('is hidden without the wipe request operator permission', async () => {
    const fetch = stub({ allowed: false });
    show(named(SERVER));
    await waitFor(() => expect(fetch.mock.calls.some(([url]) => url.includes('selfsubjectaccessreviews'))).toBe(true));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 0)); });
    expect(screen.queryByRole('button', { name: 'Wipe' })).toBeNull();
    const review = JSON.parse(String(fetch.mock.calls.find(([url]) => url.includes('selfsubjectaccessreviews'))![1]!.body));
    expect(review.spec.resourceAttributes).toEqual({ group: 'fleet.datumapis.com', version: 'v1alpha1', resource: 'devicewiperequests', namespace: 'default', verb: 'create' });
    // Neither the caller nor the requests are read for a user who cannot create.
    expect(fetch.mock.calls.some(([url]) => url.includes('selfsubjectreviews') || url.includes('/devicewiperequests'))).toBe(false);
  });

  const custodyWith = (spec: Partial<DeviceCustody['spec']>) => ({ ...fixtureCustody(SERVER)!, spec: { ...fixtureCustody(SERVER)!.spec, ...spec } });
  it.each<[string, (device: Device) => void, Api]>([
    ['Allocated to a customer', () => undefined, { custody: custodyWith({ holder: { type: 'Allocation', allocationRef: { name: 'example-allocation' } } }) }],
    ['Held for a staff operation', () => undefined, { custody: custodyWith({ holder: { type: 'Service' } }) }],
    ['No custody record', () => undefined, { custody: null }],
    ['Custody unreadable', () => undefined, { custody: 403 }],
    ['No system UUID recorded', device => { device.spec.identity.systemUUID = undefined; }, {}],
    ['Retired', device => { device.spec.lifecycle = 'Retired'; }, {}],
    [`Wipe ${fixtureWipeRequests[0].metadata.name} is in progress`, () => undefined, { requests: [{ ...fixtureWipeRequests[0], status: { phase: 'Wiping' } }] }],
    ['Wipe requests unreadable', () => undefined, { requests: 403 }],
    ['Your username could not be read', () => undefined, { caller: 500 }],
  ])('is disabled with the reason as its tooltip: %s', async (text, change, api) => {
    const fetch = stub(api);
    const device = named(SERVER);
    change(device);
    show(device);
    const button = await wipeButton();
    await waitFor(() => expect(button).toHaveAccessibleDescription(text));
    expect(button).toBeDisabled();
    expect(button.closest('[title]')).toHaveAttribute('title', text);
    fireEvent.click(button);
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(posts(fetch)).toHaveLength(0);
  });

  it('keeps the control off after an unknown outcome, so a generated name is never posted twice', async () => {
    const fetch = stub({ create: () => json('Upstream timeout', 504) });
    const { client } = show(named(SERVER));
    await openDialog();
    reason('Resale');
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    fireEvent.click(screen.getByRole('button', { name: `Wipe ${NAME}` }));
    await waitFor(() => expect(screen.getAllByRole('status')[0]).toHaveTextContent('Outcome unknown. Check Operations before another request.'));
    await act(async () => { await client.refetchQueries(); });
    fireEvent.submit(screen.getByRole('button', { name: 'Continue' }).closest('form')!);
    expect(posts(fetch)).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(screen.getByRole('button', { name: 'Wipe' })).toHaveAccessibleDescription('Outcome unknown · check Operations, then reopen this server');
  });

  it('says Fleet’s refusal and that nothing was created', async () => {
    stub({ create: () => json('admission webhook "admission.example.test" denied the request: the creator is not the caller', 403) });
    show(named(SERVER));
    await openDialog();
    reason('Resale');
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    fireEvent.click(screen.getByRole('button', { name: `Wipe ${NAME}` }));
    await waitFor(() => expect(within(screen.getByRole('dialog')).getByRole('status')).toHaveTextContent('Fleet refused it: the creator is not the caller. Nothing was created.'));
  });

  it('shows the latest request’s outcome with its wipes as the tooltip', async () => {
    const finished = { ...fixtureWipeRequests[0], status: { ...fixtureWipeRequests[0].status, finishedAt: new Date(Date.now() - 60_000).toISOString() } };
    stub({ requests: [finished] });
    show(named(SERVER));
    const outcome = await screen.findByTestId('fleet-plugin-wipe-outcome');
    expect(outcome).toHaveTextContent(/^Wipe · Wiped/);
    expect(outcome.querySelector('[title]')).toHaveAttribute('title', 'Wipe 1 · Failed: StepFailed\nWipe 2 · Succeeded');
  });

  it('drops a request that ended over an hour ago', async () => {
    stub({ requests: [fixtureWipeRequests[0]] });
    show(named(SERVER));
    await waitFor(async () => expect(await wipeButton()).toBeEnabled());
    expect(screen.queryByTestId('fleet-plugin-wipe-outcome')).toBeNull();
  });
});
