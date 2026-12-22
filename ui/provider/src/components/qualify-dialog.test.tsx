// The Qualify dialog from both places it opens: the Server page's button and
// a Servers row's menu. Every request is stubbed; the write is one POST.
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { PLAN_WORDS as P, QUALIFY_WORDS as Q } from '../../../shared/wording';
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
const refusedByFleet = () => Response.json({ error: 'admission webhook "creator.example.test" denied the request: the server is not Active' }, { status: 403 });
interface Api { allowed?: boolean | 'error' | 'pending'; caller?: number; plans?: () => unknown[]; post?: () => Response | Promise<Response>; device?: Device; plansStatus?: number; custody?: object; capacities?: () => Response; digest?: string; postPlan?: (body: { metadata: object }) => Response | Promise<Response> }

function stub(api: Api = {}) {
  const fetch = vi.fn(async (url: string, init: RequestInit = {}) => {
    if (url.includes('selfsubjectaccessreviews')) return api.allowed === 'pending' ? new Promise<Response>(() => {}) : api.allowed === 'error' ? json(null, 500) : json({ status: { allowed: api.allowed ?? true } });
    if (url.includes('selfsubjectreviews')) return api.caller ? json(null, api.caller) : json({ status: { userInfo: vector.creator } });
    if (init.method === 'POST' && url.includes('/devicecommissionings')) return api.post ? api.post() : json({ ...vector.request, metadata: { ...vector.request.metadata, name: 'x', uid: 'created' } });
    if (init.method === 'POST' && url.includes('/devicecommissioningplans') && api.postPlan) return api.postPlan(JSON.parse(String(init.body)));
    if (init.method && init.method !== 'GET') throw new Error(`Unexpected write ${url}`);
    if (url.includes('/devicecommissioningplans')) return api.plansStatus ? json(null, api.plansStatus) : json({ items: api.plans?.() ?? [vector.plan] });
    if (url.includes('/serverstatuses/')) return api.digest !== undefined ? json({ metadata: { name: NAME }, status: { deviceRef: { name: NAME, uid: device.metadata.uid }, computedAt: new Date().toISOString(), ...(api.digest && { burnInImageDigest: api.digest }) } }) : json(null, 404);
    if (api.device && url.includes('/devices?')) return json({ items: [api.device] });
    if (url.includes(`/devices/${NAME}`)) return json(api.device ?? device);
    if (url.includes('/devicecustodies/')) return api.custody ? json(api.custody) : json(null, 404);
    if (api.capacities && url.includes('/machinecapacities')) return api.capacities();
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

  it('titles a server known only by its ID with its model, and asks for the ID alone', async () => {
    stub();
    wrap(<Row over={{ label: `EX-1U-C · ${NAME}`, typedName: NAME }} />);
    let item = await openMenu();
    await waitFor(() => { item = screen.getByRole('menuitem', { name: /Qualify/ }); expect(item).not.toHaveAttribute('aria-disabled'); });
    fireEvent.click(item);
    expect(await screen.findByText(Q.title(`EX-1U-C · ${NAME}`))).toBeInTheDocument();
    expect(await screen.findByText(Q.confirm(NAME))).toBeInTheDocument();
    await fill();
    await waitFor(() => expect(send()).toBeEnabled());
  });

  it('offers to send while Fleet would wait, and says so', async () => {
    stub({ device: { ...device, status: undefined } });
    await open();
    expect(await screen.findByTestId('fleet-plugin-qualify-waits')).toHaveTextContent(Q.waits.identity);
    await fill();
    await waitFor(() => expect(send()).toBeEnabled());
  });

  describe('on a server whose latest operation is a verified wipe', () => {
    const wipe = { kind: 'DeviceWipe', name: 'wipe-1', fence: 4, phase: 'Succeeded', finishedAt: '2026-01-01T00:00:00Z' };
    const custody = (over: object = {}) => ({ metadata: { name: NAME, namespace: 'default', labels: device.metadata.uid && { 'fleet.datumapis.com/device-uid': device.metadata.uid } }, spec: { deviceRef: { name: NAME }, holder: { type: 'None' }, fence: 4, held: { allocation: 'earlier' }, lastResult: wipe, ...over } });
    const capacity = (httpsInstall?: object) => json({ items: [{ metadata: { name: 'capacity-1', namespace: 'default' }, spec: { deviceRef: { name: NAME }, ...(httpsInstall && { httpsInstall }) } }] });
    const target = { bootInterface: 'primary', targetDiskSerial: 'SYNTH-DISK-1' };

    it('says install settings make Fleet stop assigning it, and needs a confirm', async () => {
      const fetch = stub({ custody: custody(), capacities: () => capacity(target) });
      await open(); await fill();
      expect(screen.getByTestId('fleet-plugin-qualify-wipe')).toHaveTextContent(Q.endsWipe);
      await waitFor(() => expect(send()).toHaveTextContent(Q.send));
      expect(send()).toBeDisabled();
      fireEvent.click(screen.getByTestId('fleet-plugin-qualify-wipe-confirm'));
      await sendWhenReady();
      await waitFor(() => expect(posts(fetch)).toHaveLength(1));
    });
    it.each([
      ['it has no install settings', custody(), undefined],
      ['another operation ran since', custody({ fence: 5 }), target],
      ['the wipe failed', custody({ lastResult: { ...wipe, phase: 'Failed' } }), target],
    ])('asks nothing more when %s', async (_, state, settings) => {
      stub({ custody: state, capacities: () => capacity(settings) });
      await open(); await fill();
      await waitFor(() => expect(send()).toBeEnabled());
      expect(screen.queryByTestId('fleet-plugin-qualify-wipe')).toBeNull();
    });
    it('sends nothing when the settings were added after the check', async () => {
      let reads = 0;
      const fetch = stub({ custody: custody(), capacities: () => capacity(reads++ ? target : undefined) });
      await open(); await fill(); await sendWhenReady();
      expect(await screen.findByTestId('fleet-plugin-qualify-failure')).toHaveTextContent(Q.outcome.changed);
      expect(screen.getByTestId('fleet-plugin-qualify-wipe')).toBeInTheDocument();
      expect(send()).toBeDisabled();
      expect(posts(fetch)).toEqual([]);
    });
    it('sends nothing when the sale record can no longer be read', async () => {
      let reads = 0;
      const fetch = stub({ custody: custody(), capacities: () => (reads++ ? json(null, 503) : capacity()) });
      await open(); await fill(); await sendWhenReady();
      expect(await screen.findByTestId('fleet-plugin-qualify-failure')).toHaveTextContent(Q.outcome.changed);
      expect(posts(fetch)).toEqual([]);
    });
    it('says so when the sale record cannot be read', async () => {
      stub({ custody: custody(), capacities: () => json(null, 503) });
      await open();
      expect(await screen.findByTestId('fleet-plugin-qualify-unread')).toHaveTextContent(Q.unread.installSettings);
    });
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

  it("gives Fleet's reason when admission refuses the request with a 403", async () => {
    stub({ post: () => refusedByFleet() });
    await open(); await fill(); await sendWhenReady();
    expect(await screen.findByTestId('fleet-plugin-qualify-failure')).toHaveTextContent('Fleet refused it: the server is not Active. Nothing was created.');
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

describe('Create plan', () => {
  const DIGEST = `sha256:${'1'.repeat(64)}`;
  const LABELS = { 'netbox.miloapis.com/source': 'example-source', 'netbox.miloapis.com/type': 'dcim.device', 'netbox.miloapis.com/id': '1013' };
  const system = { id: 'S', uuid: device.spec.identity.systemUUID, processors: { cores: 64 }, memoryMiB: 524_288, storage: { drives: [{ id: 'd', capacityBytes: 480e9 }] }, networkInterfaces: [{ id: 'n' }] };
  const imported = { ...device, metadata: { ...device.metadata, labels: LABELS }, status: { ...device.status, discovery: { ...device.status!.discovery, inventory: { endpoint: ENDPOINT, systems: [system] } } } } as unknown as Device;
  const openWhenOffered = async () => { await ENTRIES[0][1](); await waitFor(() => expect(screen.getByTestId('fleet-plugin-create-plan-open')).toBeEnabled()); fireEvent.click(screen.getByTestId('fleet-plugin-create-plan-open')); };
  const create = () => screen.getByTestId('fleet-plugin-create-plan-send');
  const confirm = () => screen.getByTestId('fleet-plugin-create-plan-confirm');
  const chooseArchitecture = async () => {
    fireEvent.keyDown(screen.getByRole('combobox', { name: P.fields.architecture }), { key: 'Enter' });
    fireEvent.click(await screen.findByRole('option', { name: 'amd64' }));
  };
  /** A stub whose plans include the ones it was sent. */
  const world = (postPlan?: Api['postPlan']) => {
    const stored: unknown[] = [];
    const fetch = stub({ device: imported, digest: DIGEST, plans: () => stored, postPlan: postPlan ?? (body => { const made = { ...body, metadata: { ...body.metadata, uid: 'new', generation: 1 } }; stored.push(made); return json(made); }) });
    return { stored, sent: () => fetch.mock.calls.filter(([url, init]) => init?.method === 'POST' && url.includes('/devicecommissioningplans')).map(([, init]) => JSON.parse(String(init!.body))), requests: () => posts(fetch) };
  };

  it('creates one plan from confirmed values, and requests no qualification', async () => {
    const { sent, requests } = world();
    await openWhenOffered();
    // Nothing has inspected this server, so staff choose the architecture before they can confirm.
    expect(confirm()).toBeDisabled();
    expect(screen.getByTestId('fleet-plugin-create-plan')).toHaveTextContent(`${P.current}${DIGEST}`);
    await chooseArchitecture();
    expect(create()).toBeDisabled();
    fireEvent.click(confirm());
    await waitFor(() => expect(create()).toBeEnabled());
    fireEvent.click(create()); fireEvent.click(create());
    expect(await screen.findByTestId('fleet-plugin-create-plan-done')).toHaveTextContent(P.created);
    expect(sent()).toHaveLength(1);
    expect(sent()[0].spec).toMatchObject({ creator: vector.creator, deviceSelector: { matchLabels: LABELS }, content: { inspection: { cpu: { architecture: 'amd64', cores: 64 }, memory: { capacity: '512Gi' }, disks: { count: 1, minCapacity: '447Gi' }, interfaces: { count: 1 } }, burnIn: { method: 'HTTPSBootBurnIn', image: { digest: DIGEST }, duration: '10m0s' } } });
    // The dialog goes on to Qualify under the new plan, which still needs its own reason and name.
    expect(await screen.findByTestId('fleet-plugin-qualify-send')).toBeDisabled();
    expect(requests()).toEqual([]);
  });

  it('asks for the confirmation again when a value changes', async () => {
    world();
    await openWhenOffered();
    await chooseArchitecture();
    fireEvent.click(confirm());
    await waitFor(() => expect(create()).toBeEnabled());
    fireEvent.change(screen.getByLabelText(P.fields.cores), { target: { value: '32' } });
    expect(create()).toBeDisabled();
    expect(confirm()).not.toBeChecked();
  });

  it('sends nothing when another plan arrived since the page opened', async () => {
    const { stored, sent } = world();
    await openWhenOffered();
    await chooseArchitecture();
    fireEvent.click(confirm());
    stored.push({ ...vector.plan, spec: { ...vector.plan.spec, deviceSelector: { matchLabels: LABELS } } });
    await waitFor(() => expect(create()).toBeEnabled());
    fireEvent.click(create());
    expect(await screen.findByTestId('fleet-plugin-create-plan-failure')).toHaveTextContent(P.outcome.changed);
    expect(sent()).toEqual([]);
  });

  it.each([['admission refuses', () => refusedByFleet(), 'Fleet refused it: the server is not Active. Nothing was created.'], ['the user may not', () => json(null, 403), P.outcome.denied]] as const)('says why no plan was created when %s', async (_, postPlan, text) => {
    world(postPlan);
    await openWhenOffered();
    await chooseArchitecture();
    fireEvent.click(confirm());
    await waitFor(() => expect(create()).toBeEnabled());
    fireEvent.click(create());
    expect(await screen.findByTestId('fleet-plugin-create-plan-failure')).toHaveTextContent(text);
  });

  it('tries again under the same name after a lost answer', async () => {
    const { sent } = world(() => Promise.reject(new TypeError('network')));
    await openWhenOffered();
    await chooseArchitecture();
    fireEvent.click(confirm());
    for (const count of [1, 2]) {
      await waitFor(() => expect(create()).toBeEnabled());
      fireEvent.click(create());
      await waitFor(() => expect(sent()).toHaveLength(count));
      expect(await screen.findByTestId('fleet-plugin-create-plan-failure')).toHaveTextContent(P.outcome.unknown);
    }
    expect(sent()[1]).toEqual(sent()[0]);
  });

  it.each([['the site reports no burn-in image', { digest: '', device: imported }, P.refused.noImage], ['the server has no importer labels', { digest: DIGEST, device: { ...imported, metadata: device.metadata } }, P.refused.noLabels]] as [string, Api, string][])('is disabled with the reason when %s', async (_, api, reason) => {
    stub({ ...api, plans: () => [] });
    await ENTRIES[0][1]();
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-create-plan-refused')).toHaveTextContent(reason));
    expect(screen.getByTestId('fleet-plugin-create-plan-open')).toBeDisabled();
  });
});
