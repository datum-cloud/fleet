// The Qualify dialog from both places it opens: the Server page's button and
// a Servers row's menu. Every request is stubbed; the write is one POST.
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { QUALIFY_WORDS as Q } from '../../../shared/wording';
import vectors from '../lib/commissioning-vectors.json';
import { stateOf } from '../test/server-status';
import type { ServerStateView } from '../lib/server-status';
import { capacityMenu, type CapacityTableRow } from './capacity-table';
import { forgetUnanswered, planFacts, QualifyControl } from './qualify-dialog';
import { RowMenu } from './row-menu';
import { useServerActions } from './server-actions';

const ENDPOINT = 'https://192.0.2.10:443';
const vector = vectors.cases[0];
const device = {
  ...vector.device,
  metadata: { ...vector.device.metadata, labels: { 'fleet.datumapis.com/hardware-model': 'example-r1' } },
  spec: { ...vector.device.spec, identity: { ...vector.device.spec.identity, serial: 'SYNTH-1' }, bmc: { endpoint: ENDPOINT } },
  status: { conditions: [{ type: 'IdentityMatched', status: 'True', observedGeneration: 3 }], discovery: { tls: { endpoint: ENDPOINT, publicKeySHA256: 'ab'.repeat(32) }, inventory: { endpoint: ENDPOINT } } },
} as unknown as Device;
const NAME = device.metadata.name;
const FREE = stateOf({ stage: 'Qualified', health: 'NeedsAction', reasons: [{ reason: 'NotCommissioned' }] });

const json = (data: unknown, status = 200) => Response.json(status < 400 ? { data } : { error: 'internal detail' }, { status });
interface Api { allowed?: boolean | 'error' | 'pending'; caller?: number; plans?: () => unknown[]; post?: () => Response | Promise<Response>; device?: Device; plansStatus?: number }

function stub(api: Api = {}) {
  const fetch = vi.fn(async (url: string, init: RequestInit = {}) => {
    if (url.includes('selfsubjectaccessreviews')) return api.allowed === 'pending' ? new Promise<Response>(() => {}) : api.allowed === 'error' ? json(null, 500) : json({ status: { allowed: api.allowed ?? true } });
    if (url.includes('selfsubjectreviews')) return api.caller ? json(null, api.caller) : json({ status: { userInfo: vector.creator } });
    if (init.method === 'POST' && url.includes('/devicecommissionings')) return api.post ? api.post() : json({ ...vector.request, metadata: { ...vector.request.metadata, name: 'x', uid: 'created' } });
    if (init.method && init.method !== 'GET') throw new Error(`Unexpected write ${url}`);
    if (url.includes('/devicecommissioningplans')) return api.plansStatus ? json(null, api.plansStatus) : json({ items: api.plans?.() ?? [vector.plan] });
    if (url.includes(`/devices/${NAME}`)) return json(api.device ?? device);
    if (url.includes('/devicecustodies/')) return json(null, 404);
    return json({ items: [] });
  });
  vi.stubGlobal('fetch', fetch);
  return fetch;
}
const posts = (fetch: ReturnType<typeof stub>) => fetch.mock.calls.filter(([url, init]) => init?.method === 'POST' && url.includes('/devicecommissionings')).map(([, init]) => JSON.parse(String(init!.body)));

const row = (over: Partial<CapacityTableRow> = {}) => ({ name: NAME, namespace: 'default', device: NAME, liveDeviceUID: device.metadata.uid, label: NAME, saleRecord: false, state: FREE, actions: {}, labels: {}, ...over }) as CapacityTableRow;
const shown = vi.fn();
const clear = () => {};
function Row({ over }: { over?: Partial<CapacityTableRow> }) {
  const actions = useServerActions({ show: shown, clear, qualify: true });
  return <><RowMenu label="Actions" actions={capacityMenu(row(over), undefined, undefined, undefined, undefined, undefined, undefined, undefined, { start: actions.startQualify!, blocked: actions.qualifyBlocked })} />{actions.dialogs}</>;
}
const wrap = (node: React.ReactNode) => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter>{node}</MemoryRouter></QueryClientProvider>);
const page = (state: ServerStateView = FREE, over: Partial<Device> = {}) => wrap(<QualifyControl device={{ ...device, ...over }} state={state} label="Qualify" />);
const openMenu = async () => { fireEvent.keyDown(await screen.findByTestId('fleet-plugin-row-menu'), { key: 'Enter' }); return screen.findByRole('menuitem', { name: /Qualify/ }); };
const ENTRIES: [string, () => Promise<void>][] = [
  ['the Server page', async () => { page(); fireEvent.click(await screen.findByRole('button', { name: 'Qualify' })); }],
  ['a row\'s menu', async () => { wrap(<Row />); let item = await openMenu(); await waitFor(() => { item = screen.getByRole('menuitem', { name: /Qualify/ }); expect(item).not.toHaveAttribute('aria-disabled'); }); fireEvent.click(item); }],
];

const send = () => screen.getByTestId('fleet-plugin-qualify-send');
async function fill(reason = vector.reason, name = NAME) {
  fireEvent.change(await screen.findByTestId('fleet-plugin-qualify-reason'), { target: { value: reason } });
  fireEvent.change(screen.getByTestId('fleet-plugin-qualify-confirm'), { target: { value: name } });
}
const sendWhenReady = async () => { await waitFor(() => expect(send()).toBeEnabled()); fireEvent.click(send()); };

beforeEach(() => { forgetUnanswered(); shown.mockClear(); });
afterEach(() => { vi.unstubAllGlobals(); });

describe.each(ENTRIES)('Qualify from %s', (_, open) => {
  it('sends one DeviceCommissioning, the body Go would print, however often Qualify is pressed', async () => {
    const fetch = stub();
    await open();
    await fill();
    await waitFor(() => expect(send()).toBeEnabled());
    fireEvent.click(send()); fireEvent.click(send());
    await waitFor(() => expect(screen.queryByTestId('fleet-plugin-qualify-dialog')).toBeNull());
    expect(posts(fetch)).toEqual([vector.request]);
  });

  it('names what blocks it and offers no way to send', async () => {
    const fetch = stub({ plans: () => [] });
    await open();
    expect(await screen.findByTestId('fleet-plugin-qualify-blockers')).toHaveTextContent(Q.blocked.noPlan);
    const facts = screen.getByTestId('fleet-plugin-qualify-facts');
    expect(facts).toHaveTextContent('SYNTH-1');
    // No label keys, and no pointer to the repository's docs.
    expect(facts).not.toHaveTextContent(/datumapis\.com|\.md/);
    expect(screen.queryByTestId('fleet-plugin-qualify-send')).toBeNull();
    expect(posts(fetch)).toEqual([]);
  });
});

describe('the dialog', () => {
  const open = ENTRIES[0][1];
  it('says what it does and needs a reason and the server\'s name', async () => {
    stub();
    await open();
    expect(await screen.findByText(Q.effect('10 min'))).toBeInTheDocument();
    await fill('', NAME); expect(send()).toBeDisabled();
    await fill('ready', 'another'); expect(send()).toBeDisabled();
    await fill('x'.repeat(513)); expect(send()).toBeDisabled();
    expect(screen.getByText(Q.reasonTooLong(513))).toBeInTheDocument();
    await fill('x'.repeat(512));
    await waitFor(() => expect(send()).toBeEnabled());
  });

  it('offers to send while Fleet would wait, and says so', async () => {
    stub({ device: { ...device, status: undefined } });
    await open();
    expect(await screen.findByTestId('fleet-plugin-qualify-waits')).toHaveTextContent(Q.waits.identity);
    await fill();
    await waitFor(() => expect(send()).toBeEnabled());
  });

  it('cannot send without the caller\'s name', async () => {
    const fetch = stub({ caller: 500 });
    await open();
    expect(await screen.findByText(Q.blocked.caller)).toBeInTheDocument();
    expect(posts(fetch)).toEqual([]);
  });

  it('sends nothing when the plan changed after the check', async () => {
    let reads = 0;
    const fetch = stub({ plans: () => [reads++ ? { ...vector.plan, metadata: { ...vector.plan.metadata, generation: 2 } } : vector.plan] });
    await open(); await fill(); await sendWhenReady();
    expect(await screen.findByTestId('fleet-plugin-qualify-failure')).toHaveTextContent(Q.outcome.changed);
    expect(posts(fetch)).toEqual([]);
  });

  it.each([[403, Q.outcome.denied], [422, Q.outcome.refused]])('says nothing was created on %i, and may be sent again', async (status, text) => {
    const fetch = stub({ post: () => json(null, status) });
    await open(); await fill(); await sendWhenReady();
    expect(await screen.findByTestId('fleet-plugin-qualify-failure')).toHaveTextContent(text);
    expect(screen.queryByText(/internal detail/)).toBeNull();
    await sendWhenReady();
    await waitFor(() => expect(posts(fetch)).toHaveLength(2));
  });

  it.each([['a lost reply', () => Promise.reject(new TypeError('network'))], ['a gateway error', () => json(null, 502)], ['a reply without a record', () => json({})]])('never sends again after %s, even when reopened', async (_, post) => {
    const fetch = stub({ post });
    await open(); await fill(); await sendWhenReady();
    expect(await screen.findByTestId('fleet-plugin-qualify-unanswered')).toHaveTextContent(Q.outcome.unknown);
    expect(screen.queryByTestId('fleet-plugin-qualify-send')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: Q.close }));
    fireEvent.click(await screen.findByRole('button', { name: 'Qualify' }));
    expect(await screen.findByTestId('fleet-plugin-qualify-unanswered')).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-qualify-send')).toBeNull();
    expect(posts(fetch)).toHaveLength(1);
  });
});

it('counts the disks Fleet\'s inspection counts: present, with a capacity', () => {
  const disks = (drives: object[]) => {
    const reported = { ...device, status: { ...device.status, discovery: { ...device.status!.discovery, inventory: { endpoint: ENDPOINT, systems: [{ id: 'S', uuid: device.spec.identity.systemUUID, storage: { drives } }] } } } } as unknown as Device;
    return planFacts(reported, { value: [] }).find(row => row.label === Q.facts.disks)!.value;
  };
  const nvme = Array.from({ length: 6 }, (_, index) => ({ id: `nvme-${index}`, protocol: 'NVMe', capacityBytes: 960e9 }));
  const usb = Array.from({ length: 3 }, (_, index) => ({ id: `usb-${index}`, protocol: 'USB' }));
  expect(disks([...usb, ...nvme])).toBe(Q.facts.disk(6, '894Gi'));
  expect(disks([...nvme, { id: 'gone', absent: true, capacityBytes: 100e9 }])).toBe(Q.facts.disk(6, '894Gi'));
  expect(disks(usb)).not.toEqual(expect.stringContaining('3'));
});

describe('permission and state', () => {
  it('hides the page\'s button until the permission is known and granted', async () => {
    for (const allowed of [false, 'pending', 'error'] as const) {
      const fetch = stub({ allowed });
      const view = page();
      await waitFor(() => expect(fetch).toHaveBeenCalled());
      expect(screen.queryByTestId('fleet-plugin-qualify')).toBeNull();
      view.unmount();
    }
  });
  it.each([[false, Q.permission.denied], ['pending', Q.permission.checking], ['error', Q.permission.unknown]] as const)('lists the menu entry disabled with the reason (%s)', async (allowed, text) => {
    stub({ allowed });
    wrap(<Row />);
    await openMenu();
    await waitFor(() => expect(screen.getByRole('menuitem', { name: /Qualify/ })).toHaveTextContent(text));
    expect(screen.getByRole('menuitem', { name: /Qualify/ })).toHaveAttribute('aria-disabled', 'true');
  });
  it('disables the page\'s button with the reason for a server a customer holds', async () => {
    stub();
    page(stateOf({ stage: 'InUse', heldBy: { type: 'Customer' } }));
    expect(await screen.findByRole('button', { name: 'Qualify' })).toBeDisabled();
    expect(screen.getByTestId('fleet-plugin-qualify')).toHaveAttribute('title', Q.blocked.held);
  });
  it('leaves the entry out for held, planned and retired servers', () => {
    const entries = (over: Partial<CapacityTableRow>) => capacityMenu(row(over), undefined, undefined, undefined, undefined, undefined, undefined, undefined, { start: vi.fn() }).map(item => item.key);
    expect(entries({})).toEqual(['qualify']);
    expect(entries({ state: stateOf({ stage: 'InUse', heldBy: { type: 'Customer' } }) })).toEqual([]);
    expect(entries({ state: stateOf({ stage: 'Retired' }) })).toEqual([]);
    expect(entries({ planned: true })).toEqual([]);
    expect(entries({ device: undefined })).toEqual([]);
    expect(entries({ namespace: 'elsewhere' })).toEqual([]);
  });
});
