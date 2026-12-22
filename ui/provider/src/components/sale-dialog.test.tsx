import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { INSTALL_SETTINGS_WORDS as I, SALE_WORDS as S } from '../../../shared/wording';
import { CHANGE_REASON, takeOffImpact } from '../lib/sale-settings';
import { stateOf } from '../test/server-status';
import { toMachineCapacity, type MachineCapacity, type RawMachineCapacity } from '../types';
import { capacityMenu, type CapacityTableRow } from './capacity-table';
import { SaleDialog, useSalePermission } from './sale-dialog';
import { chooseValue } from '../test/field-select';

const POOL = 'fleet.datumapis.com/capacity-pool';

function raw(over: { enabled?: boolean; pool?: string; cleaning?: string; location?: string; version?: string } = {}): RawMachineCapacity {
  return {
    metadata: { name: 'device-uid-a02', namespace: 'default', resourceVersion: over.version ?? '41', labels: over.pool ? { [POOL]: over.pool } : {}, annotations: { 'fleet.datumapis.com/registration-device-uid': 'uid-a02' } },
    spec: { deviceClaimRef: { name: 'srv-a02-install' }, deviceRef: { name: 'srv-a02' }, allocationPolicy: over.enabled ? 'Enabled' : 'Disabled', cleaningPolicyRef: { name: over.cleaning ?? '' }, reclaimPolicy: 'Retain', ...(over.location && { locationRef: { name: over.location } }) },
  } as RawMachineCapacity;
}

interface Api {
  capacity?: RawMachineCapacity;
  pools?: string[];
  policies?: string[];
  offerings?: { name: string; pool: string }[];
  allowed?: boolean;
  /** Answers each PATCH; the default applies the patch's spec and returns the record. */
  patch?: (body: Record<string, any>, dryRun: boolean) => Response | Promise<Response>;
}

const json = (data: unknown, status = 200) => Response.json(status < 400 ? { data } : { error: typeof data === 'string' ? data : 'Failed' }, { status });

function stub(api: Api = {}) {
  const capacity = api.capacity ?? raw();
  const fetch = vi.fn(async (url: string, init: RequestInit = {}) => {
    if (url.includes('selfsubjectaccessreviews')) return json({ status: { allowed: api.allowed ?? true } });
    if (url.includes('/machinecapacities/') && init.method === 'PATCH') {
      const body = JSON.parse(String(init.body));
      const dryRun = url.includes('dryRun=All');
      if (api.patch) return api.patch(body, dryRun);
      return json({ ...capacity, metadata: { ...capacity.metadata, labels: { ...capacity.metadata.labels, ...body.metadata.labels }, resourceVersion: dryRun ? capacity.metadata.resourceVersion : '42' }, spec: { ...capacity.spec, ...body.spec } });
    }
    if (url.includes('/machinecapacities/')) return json(capacity);
    if (url.includes('/machinecapacities')) return json({ items: (api.pools ?? ['gpu-x1-exc1']).map((pool, index) => ({ ...raw({ pool }), metadata: { ...raw({ pool }).metadata, name: `other-${index}` } })) });
    if (url.includes('/cleaningpolicies')) return json({ items: (api.policies ?? ['tenant-reuse']).map(name => ({ metadata: { name } })) });
    if (url.includes('/locations')) return json({ items: [{ metadata: { name: 'exc1' } }] });
    if (url.includes('/machineofferings')) return json({ items: (api.offerings ?? [{ name: 'gpu-x1', pool: 'gpu-x1-exc1' }]).map(item => ({ metadata: { name: item.name }, spec: { capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { [POOL]: item.pool } } } } } })) });
    throw new Error(`Unexpected request ${url}`);
  });
  vi.stubGlobal('fetch', fetch);
  return fetch;
}

const patches = (fetch: ReturnType<typeof stub>) => fetch.mock.calls.filter(([, init]) => init?.method === 'PATCH').map(([url, init]) => ({ dryRun: String(url).includes('dryRun=All'), url: String(url), body: JSON.parse(String(init!.body)) }));

it('says in the impact of Take off sale when a release has stopped', () => {
  const capacity = { ...toMachineCapacity(raw()), machine: 'example-db', machinePhase: 'Releasing' as const };
  const stopped = stateOf({ stage: 'Releasing', health: 'NeedsAction', reasons: [{ reason: 'WipeFailed' }] });
  expect(takeOffImpact({ ...capacity, state: stopped })).toEqual([S.releaseStopped]);
  expect(takeOffImpact({ ...capacity, state: stateOf({ stage: 'Releasing' }) })).toEqual([S.releasing]);
  expect(takeOffImpact(capacity)).toEqual([S.releasing]);
});

function show(capacity: MachineCapacity = toMachineCapacity(raw())) {
  const onDone = vi.fn();
  const onClose = vi.fn();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(<QueryClientProvider client={client}><SaleDialog target={{ capacity, label: 'srv-a02' }} onClose={onClose} onDone={onDone} /></QueryClientProvider>);
  return { onDone, onClose };
}

const dialog = () => screen.getByTestId('fleet-plugin-sale-dialog');
const checkButton = () => screen.getByTestId('fleet-plugin-sale-check');
async function giveReason(text = 'Qualified, rack A02 ready') {
  await waitFor(() => expect(within(dialog()).getByTestId('fleet-plugin-sale-reason')).toBeInTheDocument());
  fireEvent.change(screen.getByTestId('fleet-plugin-sale-reason'), { target: { value: text } });
}
async function check() {
  await waitFor(() => expect(checkButton()).toBeEnabled());
  fireEvent.click(checkButton());
}
async function confirmAndApply() {
  fireEvent.click(await screen.findByTestId('fleet-plugin-sale-confirm'));
  const apply = screen.getByTestId('fleet-plugin-sale-apply');
  await waitFor(() => expect(apply).toBeEnabled());
  fireEvent.click(apply);
}

afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });

describe('Put up for sale', () => {
  it('warns that nothing can be installed while the install settings are empty, and goes on', async () => {
    stub();
    show();
    expect(await screen.findByTestId('fleet-plugin-sale-no-install')).toHaveTextContent(`${I.warning} ${I.warningUnreserved}`);
    await giveReason();
    await check();
    await confirmAndApply();
  });

  it('says nothing when they are set', async () => {
    const capacity = raw();
    capacity.spec.httpsInstall = { bootInterface: 'eth0', targetDiskSerial: 'SYNTH-D1' };
    stub({ capacity });
    show();
    await waitFor(() => expect(checkButton()).not.toHaveTextContent(S.reading));
    expect(screen.queryByTestId('fleet-plugin-sale-no-install')).toBeNull();
  });

  it('checks with a server-side dry run, shows what will change, and writes only after the explicit confirm', async () => {
    const fetch = stub();
    const { onDone } = show();
    expect(dialog()).toHaveAttribute('data-verb', 'putUp');
    await giveReason();
    await check();
    const preflight = await screen.findByTestId('fleet-plugin-sale-preflight');
    expect(patches(fetch)).toHaveLength(1);
    const [dry] = patches(fetch);
    expect(dry.dryRun).toBe(true);
    expect(dry.url).toContain('fieldManager=fleet-sale-settings');
    expect(dry.body).toMatchObject({ metadata: { resourceVersion: '41', labels: { [POOL]: 'gpu-x1-exc1' } }, spec: { allocationPolicy: 'Enabled', cleaningPolicyRef: { name: 'tenant-reuse' }, locationRef: { name: 'exc1' } } });
    const requestId = screen.getByTestId('fleet-plugin-sale-request').textContent!.match(/r-[0-9a-f]{8}/)![0];
    expect(dry.body.metadata.annotations[CHANGE_REASON]).toBe(`Qualified, rack A02 ready (request ${requestId})`);
    const rows = within(preflight).getAllByRole('row').slice(1).map(row => row.getAttribute('data-key'));
    expect(rows).toEqual(['forSale', 'pool', 'location', 'cleaning']);
    expect(within(preflight).getByTestId('fleet-plugin-sale-impact')).toHaveTextContent(S.sells('gpu-x1'));
    // Nothing is written until the confirm box is ticked.
    expect(screen.getByTestId('fleet-plugin-sale-apply')).toBeDisabled();
    await confirmAndApply();
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(S.done('srv-a02', 'putUp', requestId)));
    const [, write] = patches(fetch);
    expect(write.dryRun).toBe(false);
    expect(write.body).toEqual(dry.body);
  });

  it('cannot be checked without a reason', async () => {
    stub();
    show();
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-sale-reason')).toBeInTheDocument());
    await waitFor(() => expect(checkButton()).toHaveTextContent(S.review));
    expect(checkButton()).toBeDisabled();
    fireEvent.change(screen.getByTestId('fleet-plugin-sale-reason'), { target: { value: '   ' } });
    expect(checkButton()).toBeDisabled();
  });

  it('asks for a new check when the form changes after one', async () => {
    const fetch = stub();
    show();
    await giveReason();
    await check();
    await screen.findByTestId('fleet-plugin-sale-apply');
    await giveReason('A different reason');
    expect(screen.getByTestId('fleet-plugin-sale-stale')).toHaveTextContent(S.reviewStale);
    expect(screen.queryByTestId('fleet-plugin-sale-apply')).not.toBeInTheDocument();
    expect(checkButton()).toHaveTextContent(S.reviewAgain);
    expect(patches(fetch).every(patch => patch.dryRun)).toBe(true);
  });

  it('warns that a new pool is sold by no offering', async () => {
    stub();
    show();
    await giveReason();
    await waitFor(() => expect(screen.getAllByRole('combobox')[0]).toBeEnabled());
    chooseValue(screen.getAllByRole('combobox')[0], '+new');
    fireEvent.change(await screen.findByTestId('fleet-plugin-sale-new-pool'), { target: { value: 'gpu-x1-exb1' } });
    expect(screen.getByTestId('fleet-plugin-sale-new-pool-warning')).toHaveTextContent(S.poolNewWarning('gpu-x1-exb1'));
    await check();
    expect(await screen.findByTestId('fleet-plugin-sale-impact')).toHaveTextContent(S.noOffering('gpu-x1-exb1'));
  });

  it('says an admission refusal in plain words and writes nothing', async () => {
    const fetch = stub({ patch: () => json('admission webhook "registration.fleet.datumapis.com" denied the request: capacity cannot leave Disabled: cleaning policy "tenant-reuse" does not resolve', 403) });
    show();
    await giveReason();
    await check();
    expect(await screen.findByTestId('fleet-plugin-sale-refusal')).toHaveTextContent(S.refusal.cleaningMissing('tenant-reuse'));
    expect(screen.queryByTestId('fleet-plugin-sale-preflight')).not.toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-sale-apply')).not.toBeInTheDocument();
    expect(patches(fetch).every(patch => patch.dryRun)).toBe(true);
  });

  it.each([
    ['Fleet’s own reason, when it has no plainer words', 403, 'admission webhook "admission.example.test" denied the request: the server is held', 'Fleet refused it: the server is held.'],
    ['a missing permission', 403, 'devices.example.test "srv-1" is forbidden: User "example-staff" cannot patch resource "devices"', S.refusal.denied],
    ['only the status of any other refusal', 422, 'secret internal detail', S.refusal.other(422)],
  ])('Put up and Take off sale say %s', async (_, status, message, text) => {
    stub({ patch: () => json(message, status) });
    for (const capacity of [toMachineCapacity(raw()), toMachineCapacity(raw({ enabled: true, pool: 'gpu-x1-exc1', cleaning: 'tenant-reuse', location: 'exc1' }))]) {
      show(capacity);
      await giveReason();
      await check();
      expect((await screen.findByTestId('fleet-plugin-sale-refusal')).textContent).toBe(text);
      cleanup();
    }
  });

  it('offers to apply without the reason when the API refuses the reason annotation', async () => {
    const fetch = stub({
      patch: (body, dryRun) => body.metadata.annotations[CHANGE_REASON]
        ? json('admission webhook "registration.fleet.datumapis.com" denied the request: registered capacity changes only its allocation policy, cleaning policy, pool label, reservation and reservation release policy; registration annotations cannot be added, changed or removed', 403)
        : json({ ...raw(), metadata: { ...raw().metadata, labels: body.metadata.labels, resourceVersion: dryRun ? '41' : '42' }, spec: { ...raw().spec, ...body.spec } }),
    });
    const { onDone } = show();
    await giveReason();
    await check();
    expect(await screen.findByTestId('fleet-plugin-sale-no-reason')).toHaveTextContent(S.reasonNotRecorded);
    expect(screen.getByTestId('fleet-plugin-sale-apply')).toHaveTextContent(S.applyWithoutReason);
    await confirmAndApply();
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    const sent = patches(fetch);
    expect(sent.map(patch => [patch.dryRun, patch.body.metadata.annotations[CHANGE_REASON] === null])).toEqual([[true, false], [true, true], [false, true]]);
  });

  it('reads the record again when someone changed it first, and asks for a new check', async () => {
    let writes = 0;
    const fetch = stub({ patch: (body, dryRun) => (dryRun ? json({ ...raw(), spec: { ...raw().spec, ...body.spec } }) : (writes++, json('the object has been modified', 409))) });
    const { onDone } = show();
    await giveReason();
    await check();
    await confirmAndApply();
    expect(await screen.findByTestId('fleet-plugin-sale-refusal')).toHaveTextContent(S.changed);
    expect(screen.getByTestId('fleet-plugin-sale-refusal')).toHaveAttribute('data-kind', 'conflict');
    expect(onDone).not.toHaveBeenCalled();
    expect(writes).toBe(1);
    await waitFor(() => expect(fetch.mock.calls.filter(([url, init]) => String(url).includes('/machinecapacities/device-uid-a02') && init?.method === 'GET').length).toBeGreaterThan(1));
  });

  it('says Unknown, not failed, when the write gets no answer', async () => {
    stub({ patch: (body, dryRun) => (dryRun ? json({ ...raw(), spec: { ...raw().spec, ...body.spec } }) : Promise.reject(new TypeError('network'))) });
    show();
    await giveReason();
    await check();
    await confirmAndApply();
    const refusal = await screen.findByTestId('fleet-plugin-sale-refusal');
    expect(refusal).toHaveAttribute('data-kind', 'unknown');
    expect(refusal.textContent).toMatch(/^Not confirmed/);
  });

  it('treats a check that came back with a new version as Unknown and offers no apply', async () => {
    stub({ patch: (body) => json({ ...raw({ version: '99' }), spec: { ...raw().spec, ...body.spec } }) });
    show();
    await giveReason();
    await check();
    expect(await screen.findByTestId('fleet-plugin-sale-refusal')).toHaveAttribute('data-kind', 'unknown');
    expect(screen.queryByTestId('fleet-plugin-sale-apply')).not.toBeInTheDocument();
  });

  it('does not default to a cleaning policy that no longer exists', async () => {
    const fetch = stub({ capacity: raw({ cleaning: 'retired-policy' }), policies: ['tenant-reuse', 'tenant-purge'] });
    show(toMachineCapacity(raw({ cleaning: 'retired-policy' })));
    await giveReason();
    await waitFor(() => expect(screen.getAllByRole('combobox')).toHaveLength(3));
    await waitFor(() => expect(checkButton()).toHaveAttribute('title', S.choose(S.cleaning)));
    expect(checkButton()).toBeDisabled();
    chooseValue(screen.getAllByRole('combobox')[2], 'tenant-purge');
    await check();
    await screen.findByTestId('fleet-plugin-sale-preflight');
    expect(patches(fetch)[0].body.spec.cleaningPolicyRef).toEqual({ name: 'tenant-purge' });
  });

  it('blocks with one line when no cleaning policy exists', async () => {
    stub({ policies: [] });
    show();
    expect(await screen.findByTestId('fleet-plugin-sale-blocked')).toHaveTextContent(S.noCleaning);
  });
});

describe('Take off sale', () => {
  const held = () => ({ ...toMachineCapacity(raw({ enabled: true, pool: 'gpu-x1-exc1', cleaning: 'tenant-reuse', location: 'exc1' })), machine: 'web-1', machineProject: 'acme', machinePhase: 'Active' as const, reservedFor: 'acme' });

  it('changes For sale alone and explains that the machine keeps running and the reservation stays', async () => {
    const fetch = stub({ capacity: raw({ enabled: true, pool: 'gpu-x1-exc1', cleaning: 'tenant-reuse', location: 'exc1' }) });
    show(held());
    await waitFor(() => expect(dialog()).toHaveAttribute('data-verb', 'takeOff'));
    expect(screen.queryAllByRole('combobox')).toHaveLength(0);
    await giveReason('PDU swap in rack A02');
    await check();
    const impact = await screen.findByTestId('fleet-plugin-sale-impact');
    expect(impact).toHaveTextContent(S.inUse('web-1', 'acme'));
    expect(impact).toHaveTextContent(S.reserved('acme'));
    expect(impact).toHaveTextContent(S.stopsSelling('gpu-x1'));
    expect(within(screen.getByTestId('fleet-plugin-sale-changes')).getAllByRole('row').slice(1).map(row => row.getAttribute('data-key'))).toEqual(['forSale']);
    const [dry] = patches(fetch);
    expect(dry.body.spec).toEqual({ allocationPolicy: 'Disabled' });
    expect(dry.body.metadata.labels).toBeUndefined();
  });
});

describe('Who may change sale settings', () => {
  function Probe() {
    return <span data-testid="probe">{useSalePermission() ?? 'allowed'}</span>;
  }
  const probe = () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(<QueryClientProvider client={client}><Probe /></QueryClientProvider>);
  };

  it('asks the API whether the staff user may patch sale records', async () => {
    const fetch = stub({ allowed: false });
    probe();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent(S.denied));
    const review = JSON.parse(String(fetch.mock.calls.find(([url]) => String(url).includes('selfsubjectaccessreviews'))![1]!.body));
    expect(review.spec.resourceAttributes).toEqual({ group: 'metal.datumapis.com', version: 'v1alpha1', resource: 'machinecapacities', namespace: 'default', verb: 'patch' });
  });

  it('allows when the review allows', async () => {
    stub({ allowed: true });
    probe();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('allowed'));
  });

  it('offers Install settings beside it, by the same permission, and not for a planned server', () => {
    const row = { ...toMachineCapacity(raw()), label: 'srv-a02', actions: {} } as unknown as CapacityTableRow;
    const install = vi.fn();
    const menu = (over: Partial<CapacityTableRow> = {}, blocked?: string) => capacityMenu({ ...row, ...over }, undefined, undefined, undefined, undefined, { start: vi.fn(), install, blocked }).find((entry) => entry.key === 'install');
    expect(menu()).toMatchObject({ label: `${I.action}…`, disabledReason: undefined });
    menu()!.onSelect();
    expect(install).toHaveBeenCalledWith(expect.objectContaining({ name: 'device-uid-a02', label: 'srv-a02' }));
    expect(menu({}, S.denied)).toMatchObject({ disabledReason: S.denied });
    expect(menu({ deleting: true })).toMatchObject({ disabledReason: S.deleting });
    expect(menu({ planned: true })).toBeUndefined();
    expect(menu({ saleRecord: false })).toBeUndefined();
  });

  it('disables the row entry with the reason, and leaves it out for a server without a sale record', () => {
    const row = { ...toMachineCapacity(raw()), label: 'srv-a02', actions: {} } as unknown as CapacityTableRow;
    const start = vi.fn();
    const [denied] = capacityMenu(row, undefined, undefined, undefined, undefined, { start, blocked: S.denied });
    expect(denied).toMatchObject({ key: 'sale', label: `${S.putUp}…`, disabledReason: S.denied });
    expect(capacityMenu({ ...row, saleRecord: false }, undefined, undefined, undefined, undefined, { start })).toEqual([]);
    const [enabled] = capacityMenu({ ...row, allocationPolicy: 'Enabled' }, undefined, undefined, undefined, undefined, { start });
    expect(enabled).toMatchObject({ label: `${S.takeOff}…`, disabledReason: undefined });
    enabled.onSelect();
    expect(start).toHaveBeenCalledWith({ capacity: expect.objectContaining({ name: 'device-uid-a02' }), label: 'srv-a02' });
  });
});
