// Planned servers on the Servers page: a slot with no server is listed beside
// installed servers, marked as capacity, reserved with the same dialog as an
// installed server, and its arrived server attached in one confirm.
import CapacityList from './capacity-list';
import * as api from '../lib/api';
import { fixtureProfiles } from '../lib/fixtures';
import { PUBLICATION_WAIT } from '../lib/reserved-machine';
import { PLANNED_MACHINE } from '../components/reserve-capacity-dialog';
import { REGISTRATION_DEVICE_UID, REGISTRATION_DEVICE_VERSION } from '../lib/capacity-registration';
import { toMachineCapacity, toMachineProfile, type RawMachineCapacity } from '../types';
import type { Device, DeviceClaim, PhysicalRecord } from '../../../shared/fleet-api';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { chooseValue, openSelect, selectOptions } from '../test/field-select';

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return { ...actual, useMachineCapacities: vi.fn(), useMachineProfiles: vi.fn(), useMachineOfferings: vi.fn(), useDeleteMachineCapacity: vi.fn() };
});

// Synthetic records only.
const PROJECT = 'example-project-planned';
const POOL = 'example-gpu-metal';
const PROFILES = fixtureProfiles.list().map(toMachineProfile);
const PROFILE = PROFILES[0].name;

const claim = (position: number, type = 'example-ex-g1'): DeviceClaim => ({
  metadata: { name: `example-plan-u${position}`, namespace: 'default' },
  spec: { displayName: `GPU slot U${position}`, lifecycle: 'Installation', deviceTypeRef: { name: type }, placement: { scope: 'RackUnits', rackRef: { name: 'example-rack-z' }, position, height: 1, face: 'front' } },
});
const CLAIMS = [20, 21, 22, 23, 24].map((position) => claim(position));
const RACK: PhysicalRecord = { kind: 'Rack', metadata: { name: 'example-rack-z', namespace: 'default' }, spec: { displayName: 'Rack Z', facilityRef: { name: 'example-facility-z' } } };
const MODEL: PhysicalRecord = { kind: 'DeviceType', metadata: { name: 'example-ex-g1', namespace: 'default' }, spec: { displayName: 'Example EX-G1', manufacturerRef: { name: 'example' }, model: 'ex-g1', class: 'server' } };
const SITE: PhysicalRecord = { kind: 'Site', metadata: { name: 'example-site-z', namespace: 'default' }, spec: { displayName: 'Example site Z', code: 'EX9', facilityRefs: [{ name: 'example-facility-z' }] } };
// The rack names the facility: every slot here names only its rack. A second site has none of them.
const FACILITY: PhysicalRecord = { kind: 'Facility', metadata: { name: 'example-facility-z', namespace: 'default' }, spec: { displayName: 'Example facility Z', code: 'EXZ1' } };
const OTHER_FACILITY: PhysicalRecord = { kind: 'Facility', metadata: { name: 'example-facility-y', namespace: 'default' }, spec: { displayName: 'Example facility Y', code: 'EXY1' } };
const OTHER_SITE: PhysicalRecord = { kind: 'Site', metadata: { name: 'example-site-y', namespace: 'default' }, spec: { displayName: 'Example site Y', code: 'EX8', facilityRefs: [{ name: 'example-facility-y' }] } };
const INSTALLED: Device = {
  metadata: { name: 'example-installed-01', namespace: 'default', uid: 'uid-installed-01' },
  spec: { displayName: 'Installed GPU 01', claimRef: { name: 'example-installed-01-install' }, deviceTypeRef: { name: 'example-ex-g1' }, reportedPlacement: { scope: 'RackUnits', rackRef: { name: 'example-rack-z' }, position: 2 }, identity: { manufacturer: 'Example', model: 'EX-G1', serial: 'SYNTH-INSTALLED-01' } },
} as unknown as Device;
const ARRIVED: Device = {
  metadata: { name: 'example-arrived-01', namespace: 'default', uid: 'uid-arrived-01', resourceVersion: '5' },
  spec: { displayName: 'Arrived GPU 01', claimRef: { name: 'example-plan-u21' }, deviceTypeRef: { name: 'example-ex-g1' }, bmc: { endpoint: 'https://192.0.2.21:443' }, identity: { manufacturer: 'Example', model: 'EX-G1', serial: 'SYNTH-ARRIVED-01', systemUUID: '00000000-0000-4000-8000-000000000121' } },
};

const delivered = (reason: string, message: string) => [{ type: 'Delivered', status: 'False' as const, reason, message }];
function planned(position: number, conditions?: ReturnType<typeof delivered>, reservedFor?: string): RawMachineCapacity {
  const name = `example-plan-u${position}`;
  return {
    metadata: { name, namespace: 'default', resourceVersion: '9', labels: { 'fleet.datumapis.com/capacity-pool': POOL }, annotations: { 'fleet.datumapis.com/registration-operation': 'synthetic' } },
    spec: {
      deviceClaimRef: { name }, expectedMachineProfileRef: { name: PROFILE }, expectedDelivery: '2027-03-01', allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain', locationRef: { name: 'example-location' },
      ...(reservedFor && { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: reservedFor } }),
    },
    ...(conditions && { status: { conditions } }),
  };
}
const RAW = [
  planned(20, delivered('AwaitingDelivery', 'no identified Device is recorded at the slot')),
  planned(21, delivered('Arrived', 'one matching Device is recorded at the slot'), PROJECT),
  planned(22, delivered('Mismatch', 'the Device at the slot is model EX-OTHER, not EX-G1')),
  planned(23),
];

const fetcher = vi.fn<typeof fetch>();
const writes = (method: string) => fetcher.mock.calls.filter(([, init]) => init?.method === method);
const location = { metadata: { name: 'example-location' }, status: { conditions: [{ type: 'Ready', status: 'True' }] } };

function serve(devices: Device[] = [ARRIVED]) {
  fetcher.mockImplementation(async (input, init) => {
    const url = String(input);
    const data = (body: unknown) => Response.json({ data: body });
    if (url.includes('selfsubjectaccessreviews')) return data({ status: { allowed: true } });
    if (init?.method === 'POST') return data(JSON.parse(String(init.body)));
    if (init?.method === 'PATCH') return data({});
    const live = url.match(/\/machinecapacities\/([^/?]+)$/);
    if (live) return data(RAW.find((raw) => raw.metadata.name === live[1]));
    if (/\/devices\/example-arrived-01$/.test(url)) return data(ARRIVED);
    if (url.includes('/devices?')) return data({ items: devices });
    if (url.includes('/deviceclaims?')) return data({ items: CLAIMS });
    if (url.includes('/racks?')) return data({ items: [RACK] });
    if (url.includes('/sites?')) return data({ items: [SITE, OTHER_SITE] });
    if (url.includes('/facilities?')) return data({ items: [FACILITY, OTHER_FACILITY] });
    if (url.includes('/devicetypes?')) return data({ items: [MODEL] });
    if (url.includes('/locations?')) return data({ items: [location] });
    if (url.includes('/machineallocations?')) return data({ items: [] });
    if (url.includes('/machines?')) return data({ items: [] });
    if (url.includes('/serviceconsumers?')) {
      return data({ items: [{ metadata: { name: 'consumer', generation: 1 }, spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: PROJECT } }, status: { phase: 'Active', observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 1 }, { type: 'Suspended', status: 'False', observedGeneration: 1 }] } }] });
    }
    if (url.endsWith(`/projects/${PROJECT}`)) return data({ metadata: { name: PROJECT } });
    return Response.json({ error: 'not found' }, { status: 404 });
  });
}

function renderPage(entry = '/plugins/metal-datumapis-com?tab=all', contextBarSlot?: HTMLElement) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route path="/plugins/:slug" element={<CapacityList contextBarSlot={contextBarSlot} />} />
          <Route path="/plugins/:slug/sites/:site" element={<CapacityList contextBarSlot={contextBarSlot} />} />
          <Route path="/plugins/:slug/servers" element={<CapacityList />} />
          <Route path="/plugins/:slug/operations" element={<CapacityList />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

async function openMenu(name: string): Promise<HTMLElement> {
  fireEvent.keyDown(await screen.findByRole('button', { name: `Actions for ${name}` }), { key: 'Enter' });
  return screen.findByRole('menu');
}

async function menuActions(name: string): Promise<string[]> {
  const menu = await openMenu(name);
  const actions = within(menu).getAllByRole('menuitem').map((item) => `${item.firstElementChild?.textContent ?? ''}${item.getAttribute('aria-disabled') === 'true' ? ` (disabled: ${item.getAttribute('aria-description')})` : ''}`);
  fireEvent.keyDown(menu, { key: 'Escape' });
  await waitFor(() => expect(screen.queryByRole('menu')).toBeNull());
  return actions;
}

async function rowAction(name: string, action: string) {
  const menu = await openMenu(name);
  fireEvent.click(within(menu).getByRole('menuitem', { name: new RegExp(`^${action}`) }));
}

const row = (name: string) => within(screen.getByTestId('fleet-plugin-capacity-table')).getByText(name).closest('tr') as HTMLElement;

const wait = { ...PUBLICATION_WAIT };
beforeEach(() => {
  Object.assign(PUBLICATION_WAIT, { timeoutMs: 40, intervalMs: 10 });
  fetcher.mockReset();
  vi.stubGlobal('fetch', fetcher);
  serve();
  vi.mocked(api.useMachineCapacities).mockReturnValue({ data: RAW.map(toMachineCapacity), isLoading: false, error: null, refetch: vi.fn() } as never);
  vi.mocked(api.useMachineProfiles).mockReturnValue({ data: PROFILES, error: null, isPending: false } as never);
  vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [], error: null, isPending: false } as never);
  vi.mocked(api.useDeleteMachineCapacity).mockReturnValue({ mutate: vi.fn(), reset: vi.fn(), error: null, isPending: false } as never);
});
afterEach(() => {
  Object.assign(PUBLICATION_WAIT, wait);
  vi.unstubAllGlobals();
});

/** The planned-slot dropdown in the Filter panel, opening the panel when it is closed. */
function plannedFilter(): HTMLElement {
  const button = screen.getByTestId('fleet-plugin-filter-button');
  if (button.getAttribute('data-state') !== 'open') fireEvent.click(button);
  return screen.getByRole('combobox', { name: 'Filter by planned slot' });
}

describe('Planned servers on the Servers page', () => {
  it('lists each planned slot with its place, expected model and delivery state, and the arrived server on its slot row', async () => {
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('GPU slot U24');
    const state = (name: string) => within(row(name)).getByTestId('fleet-plugin-capacity-state');
    expect(state('GPU slot U20')).toHaveTextContent(/^Awaiting delivery$/);
    expect(state('GPU slot U21')).toHaveTextContent(/^Arrived$/);
    expect(state('GPU slot U22')).toHaveTextContent(/^Mismatch$/);
    // The condition's message is the reason, in the badge's popover.
    expect(state('GPU slot U22')).toHaveAccessibleName(/^Mismatch: the Device at the slot is model EX-OTHER, not EX-G1/);
    // Unknown never reads as arrived.
    expect(state('GPU slot U23')).toHaveTextContent(/^Unknown$/);
    expect(state('GPU slot U24')).toHaveTextContent(/^Planned$/);
    expect(within(row('GPU slot U24')).getByTestId('fleet-plugin-capacity-slot')).toHaveTextContent(/^· Example EX-G1$/);
    expect(within(row('GPU slot U24')).getByTestId('fleet-plugin-server-where')).toHaveTextContent('EXZ1 · Z · U24');
    // The arrived Device is its slot's candidate, never a row of its own, and a planned server has no "No device record" mark.
    expect(within(table).queryByText('Arrived GPU 01')).toBeNull();
    expect(within(table).queryByTestId('fleet-plugin-capacity-no-device')).toBeNull();
    // No quick-filter buttons count planned slots; the planned-slot filter in the filter row reaches each delivery state.
    expect(screen.queryByTestId('fleet-plugin-planned-counts')).toBeNull();
    expect(selectOptions(plannedFilter()).map((option) => option.text)).toEqual(['All planned slots', 'Mismatch', 'Arrived', 'Awaiting delivery', 'Planned', 'Unknown']);
    chooseValue(plannedFilter(), 'arrived');
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
  });

  it('filters planned slots in their own group, apart from the stage and health of servers', async () => {
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('GPU slot U24');
    // Planned slots are chosen by their delivery state; a stage or health a server has never selects one.
    chooseValue(plannedFilter(), 'mismatch');
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
    expect(within(row('GPU slot U22')).getByTestId('fleet-plugin-capacity-state')).toHaveTextContent(/^Mismatch$/);
    chooseValue(plannedFilter(), '');
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(6));
  });

  it('offers Mark as capacity on a slot, Attach server on an arrived one and never a sale control on a planned one', async () => {
    renderPage();
    await screen.findByText('GPU slot U24');
    expect(await menuActions('GPU slot U24')).toEqual(['Mark as capacity…']);
    expect(await menuActions('GPU slot U21')).toEqual(['Attach server…', 'Edit reservation…', 'Release reservation…']);
    expect(await menuActions('GPU slot U22')).toEqual(['Attach server… (disabled: the Device at the slot is model EX-OTHER, not EX-G1)', 'Reserve…']);
    expect(await menuActions('GPU slot U20')).toEqual(['Reserve…']);
  });

  it('marks a planned slot as Disabled capacity named after its claim, with the expected machine type and no Device', async () => {
    renderPage();
    await screen.findByText('GPU slot U24');
    await rowAction('GPU slot U24', 'Mark as capacity');
    const form = await screen.findByTestId('fleet-plugin-mark-capacity-form');
    // The only pool in use is chosen; the only usable Location is used without asking.
    await waitFor(() => expect(within(form).getByRole('combobox', { name: 'Machine type' })).toBeEnabled());
    chooseValue(within(form).getByRole('combobox', { name: 'Machine type' }), PROFILE);
    fireEvent.change(within(form).getByLabelText('Expected delivery'), { target: { value: '2027-04-15' } });
    const save = screen.getByRole('button', { name: 'Mark as capacity' });
    await waitFor(() => expect(save).toBeEnabled());
    fireEvent.click(save);
    const created = () => writes('POST').filter(([url]) => String(url).includes('/machinecapacities?'));
    await waitFor(() => expect(created()).toHaveLength(1));
    const [url, init] = created()[0];
    expect(String(url)).toContain('/namespaces/default/machinecapacities?');
    const body = JSON.parse(String(init!.body));
    expect(body).toEqual({
      apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'MachineCapacity',
      metadata: { name: 'example-plan-u24', namespace: 'default', labels: { 'fleet.datumapis.com/capacity-pool': POOL }, annotations: { 'fleet.datumapis.com/registration-operation': expect.any(String) } },
      spec: { deviceClaimRef: { name: 'example-plan-u24' }, expectedMachineProfileRef: { name: PROFILE }, expectedDelivery: '2027-04-15', allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain', locationRef: { name: 'example-location' } },
    });
  });

  it('attaches the arrived server in one confirm: its Device and the same pins registration sends, nothing re-entered', async () => {
    renderPage();
    await screen.findByText('GPU slot U21');
    await rowAction('GPU slot U21', 'Attach server');
    expect(await screen.findByTestId('fleet-plugin-attach-effect')).toHaveTextContent('Arrived GPU 01 → GPU slot U21');
    const attach = await screen.findByRole('button', { name: 'Attach' });
    await waitFor(() => expect(attach).toBeEnabled());
    fireEvent.click(attach);
    await waitFor(() => expect(writes('PATCH')).toHaveLength(1));
    const [url, init] = writes('PATCH')[0];
    expect(String(url)).toMatch(/\/namespaces\/default\/machinecapacities\/example-plan-u21$/);
    expect(JSON.parse(String(init!.body))).toEqual({
      metadata: { resourceVersion: '9', annotations: { [REGISTRATION_DEVICE_UID]: 'uid-arrived-01', [REGISTRATION_DEVICE_VERSION]: '5' } },
      spec: { deviceRef: { name: 'example-arrived-01' } },
    });
    expect(await screen.findByText('Attached Arrived GPU 01 to GPU slot U21.')).toBeInTheDocument();
  });

  it('reserves a planned server for a project with the dialog an installed server uses, and clears it the same way', async () => {
    renderPage();
    await screen.findByText('GPU slot U20');
    await rowAction('GPU slot U20', 'Reserve');
    const form = await screen.findByTestId('fleet-plugin-reserve-capacity-form');
    expect(screen.getByRole('dialog')).toHaveAccessibleName(/Reserve GPU slot U20/);
    const project = within(form).getByRole('combobox', { name: /Project/ });
    await waitFor(() => expect(project).toBeEnabled());
    // No server is there yet, so no install settings can be missing.
    expect(screen.queryByTestId('fleet-plugin-reserve-no-install')).toBeNull();
    openSelect(project);
    fireEvent.click(screen.getByRole('option', { name: PROJECT }));
    const reserve = screen.getByRole('button', { name: 'Reserve' });
    await waitFor(() => expect(reserve).toBeEnabled());
    // Reserving a planned server also creates the project's waiting Machine, which holds quota now: Reserve's tooltip says so.
    fireEvent.focus(reserve);
    expect(await screen.findByRole('tooltip')).toHaveTextContent(PLANNED_MACHINE);
    fireEvent.click(reserve);
    // The reserved-only offering sells the expected machine type, then the reservation: the same write as an installed server.
    await waitFor(() => expect(writes('PATCH').some(([url]) => /machinecapacities\/example-plan-u20$/.test(String(url)))).toBe(true));
    const offering = writes('POST').find(([url]) => /\/machineofferings$/.test(String(url)));
    expect(JSON.parse(String(offering![1]!.body)).spec.profilePolicy.allowedProfiles).toEqual([{ name: PROFILE }]);
    const patch = writes('PATCH').find(([url]) => /machinecapacities\/example-plan-u20$/.test(String(url)))!;
    expect(JSON.parse(String(patch[1]!.body))).toEqual({ metadata: { resourceVersion: '9' }, spec: { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, reservationReleasePolicy: 'Retain' } });
    await waitFor(() => expect(screen.queryByTestId('fleet-plugin-reserve-capacity-form')).toBeNull());

    fetcher.mockClear();
    await rowAction('GPU slot U21', 'Release reservation');
    const release = await screen.findByRole('button', { name: 'Release' });
    await waitFor(() => expect(release).toBeEnabled());
    fireEvent.click(release);
    await waitFor(() => expect(writes('PATCH')).toHaveLength(1));
    expect(JSON.parse(String(writes('PATCH')[0][1]!.body))).toEqual({ metadata: { resourceVersion: '9' }, spec: { reservedFor: null, reservationReleasePolicy: 'Retain' } });
  });
});

describe('Planned servers on their site', () => {
  const BASE = '/plugins/metal-datumapis-com';
  const count = (element: Element | null | undefined) => element?.getAttribute('data-count');
  const totalIn = (slot: HTMLElement, key: string) => count(slot.querySelector(`[data-total="${key}"]`));
  const breadcrumb = () => document.body.appendChild(document.createElement('div'));

  it('lists a planned capacity and an unmarked slot, placed by their rack, with their state and menu, and counts them once', async () => {
    serve([INSTALLED]);
    const slot = breadcrumb();
    renderPage(`${BASE}/sites/example-site-z`, slot);
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-server-total')).toHaveTextContent('6'));
    // A site's list says a planned slot's delivery state in its Status column, and its rack and unit in Where.
    expect(within(row('GPU slot U20')).getByTestId('fleet-plugin-server-status')).toHaveTextContent(/^Awaiting delivery$/);
    expect(within(row('GPU slot U24')).getByTestId('fleet-plugin-server-status')).toHaveTextContent(/^Planned$/);
    expect(within(row('GPU slot U24')).getByTestId('fleet-plugin-server-where')).toHaveTextContent(/^Z · U24$/);
    // Nothing is discovered on a planned slot: its Hardware cell is one short line, never the profile's sources.
    for (const name of ['GPU slot U20', 'GPU slot U24']) {
      const spec = within(row(name)).getByTestId('fleet-plugin-server-spec');
      expect(spec).not.toHaveAttribute('data-discovered');
      expect(spec.textContent).not.toMatch(/expected|profile/i);
    }
    expect(await menuActions('GPU slot U20')).toContain('Reserve…');
    expect(await menuActions('GPU slot U24')).toContain('Mark as capacity…');
    // The breadcrumb counts what the list shows.
    await waitFor(() => expect(totalIn(slot, 'servers')).toBe('6'));
    slot.remove();
  });

  it('leaves them off another site', async () => {
    serve([INSTALLED]);
    const slot = breadcrumb();
    renderPage(`${BASE}/sites/example-site-y`, slot);
    await waitFor(() => expect(totalIn(slot, 'servers')).toBe('0'));
    expect(screen.queryByText('GPU slot U20')).toBeNull();
    expect(screen.queryByText('GPU slot U24')).toBeNull();
    slot.remove();
  });

  it('counts them on the site’s card, in no rack with servers, and never as for sale, running or in need of anything', async () => {
    serve([INSTALLED]);
    renderPage(BASE);
    const card = await waitFor(() => {
      const found = document.querySelector<HTMLElement>('[data-testid="fleet-plugin-facility-card"][data-facility="example-facility-z"]');
      expect(count(found?.querySelector('[data-count="6"]'))).toBe('6');
      return found!;
    });
    // Nothing is left unplaced, so the cards add up to the fleet.
    expect(document.querySelector('[data-testid="fleet-plugin-facility-card"][data-facility="-"]')).toBeNull();
    const chip = (key: string) => count(card.querySelector(`[data-testid="fleet-plugin-count-chip"][data-key="${key}"]`));
    // Four planned capacities; the slot nobody marked and the installed server have no sale record.
    expect([chip('planned'), chip('not-capacity')]).toEqual(['4', '2']);
    expect(chip('with-servers')).toBe('1');
    const totals = screen.getByTestId('fleet-plugin-overview-totals');
    for (const words of ['Servers: 6', 'In use: 0', 'Free: 0', 'Needs action: 0', 'Running: 0']) expect(totals).toHaveTextContent(words);
  });

  it('puts no server in a rack that has only planned slots', async () => {
    serve([]);
    renderPage(BASE);
    const card = await waitFor(() => { const found = document.querySelector<HTMLElement>('[data-testid="fleet-plugin-facility-card"][data-facility="example-facility-z"]'); expect(count(found?.querySelector('[data-count="5"]'))).toBe('5'); return found!; });
    expect(card.querySelector('[data-testid="fleet-plugin-count-chip"][data-key="with-servers"]')).toBeNull();
  });

  it('needs attention only once a server arrived or does not match', async () => {
    renderPage(`${BASE}/servers?view=needs-attention`);
    const table = await screen.findByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('GPU slot U22');
    expect(within(table).getByText('GPU slot U21')).toBeInTheDocument();
    expect(within(table).queryByText('GPU slot U20')).toBeNull();
    await waitFor(() => expect(within(table).queryByText('GPU slot U24')).toBeNull());
  });
});
