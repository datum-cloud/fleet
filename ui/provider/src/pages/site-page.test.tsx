// A site's page (sites/:site): the site's header, its equipment counted by
// function, All servers pinned to its facilities, and every other Device
// placed there. Against the synthetic fleet-scale fixture, with a few
// non-server Devices added.

import CapacityList from './capacity-list';
import * as api from '../lib/api';
import { fleetScaleFixture, fleetScaleServerStatuses, FLEET_SCALE_PROJECT_LABELS } from '../lib/fleet-scale-fixture';
import { toMachineCapacity, toMachineOffering } from '../types';
import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { selectOptions } from '../test/field-select';

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return { ...actual, useMachineCapacities: vi.fn(), useMachineProfiles: vi.fn(), useMachineOfferings: vi.fn(), useOfferingAssignments: vi.fn(), useDeleteMachineCapacity: vi.fn() };
});

const fixture = fleetScaleFixture();
const rackIn = (facility: string) => fixture.physical.find((record) => record.kind === 'Rack' && record.spec.facilityRef?.name === facility)!.metadata.name;
/** Equipment that is not a server, as an importer writes it: placed by a reported placement, classed by its Device or its model. */
const gear = (name: string, spec: Partial<Device['spec']>): Device => ({ metadata: { name, namespace: 'default', uid: `uid-${name}`, resourceVersion: '1' }, spec: { claimRef: { name: `claim-${name}` }, identity: { manufacturer: 'Example Maker', model: 'EX-1' }, displayName: name, ...spec } as Device['spec'] });
const placed = (facility: string, position?: number, face?: 'front' | 'rear') => ({ reportedPlacement: { revision: 1, observedAt: '2026-11-01T00:00:00Z', reason: 'Racked', reference: 'synthetic', facilityRef: { name: facility }, rackRef: { name: rackIn(facility) }, ...(position !== undefined && { position, height: 1 }), ...(face && { face }) } });
const extra: Device[] = [
  gear('tor-exb1-a', { function: 'network', ...placed('example-exb1', 41, 'rear') }),
  gear('pdu-exb2-a', { deviceTypeRef: { name: 'example-pdu' }, ...placed('example-exb2') }),
  gear('panel-exb1-a', { function: 'passive', ...placed('example-exb1', 40, 'front') }),
  gear('box-exb1-a', { ...placed('example-exb1', 39) }),
  // At the facility, in no rack.
  gear('kvm-exb1-a', { function: 'network', reportedPlacement: { revision: 1, observedAt: '2026-11-01T00:00:00Z', reason: 'On a shelf', reference: 'synthetic', facilityRef: { name: 'example-exb1' } } }),
  // Elsewhere, or placed by nothing but its name: never on the central site's page.
  gear('tor-exc1-a', { function: 'network', ...placed('example-exc1', 41) }),
  gear('spare-exb1-switch', { function: 'network' }),
];
const pduModel = { kind: 'DeviceType', metadata: { name: 'example-pdu', namespace: 'default' }, spec: { displayName: 'Example PDU', model: 'EX-PDU', class: 'power' } } as PhysicalRecord;
/** Servers the fixture places in a facility; a server with no recorded placement is in none. */
const inFacility = (name: string) => fixture.devices.filter((device) => device.spec.reportedPlacement?.facilityRef?.name === name).length;
const fetcher = vi.fn<typeof fetch>();

beforeEach(() => {
  vi.mocked(api.useMachineCapacities).mockReturnValue({ data: fixture.capacities.map(toMachineCapacity), isLoading: false, error: null, refetch: vi.fn() } as never);
  vi.mocked(api.useMachineOfferings).mockReturnValue({ data: fixture.offerings.map(toMachineOffering), error: null, isPending: false } as never);
  vi.mocked(api.useOfferingAssignments).mockReturnValue({ data: [], error: null, isPending: false } as never);
  vi.mocked(api.useMachineProfiles).mockReturnValue({ data: [], error: null } as never);
  vi.mocked(api.useDeleteMachineCapacity).mockReturnValue({ mutate: vi.fn(), reset: vi.fn(), isPending: false, error: null } as never);
  fetcher.mockReset();
  fetcher.mockImplementation(async (input) => {
    const url = String(input);
    const data = (body: unknown) => Response.json({ data: body });
    const physical = (kind: string) => data({ items: fixture.physical.filter((record) => record.kind === kind) });
    if (url.includes('/devices?')) return data({ items: [...fixture.devices, ...extra] });
    if (url.includes('/machineallocations?')) return data({ items: fixture.allocations });
    if (url.includes('/serverstatuses?')) return data({ items: fleetScaleServerStatuses() });
    if (url.includes('/deviceclaims?')) return data({ items: [] });
    // A Site whose one facility is not recorded: it has no servers and no equipment.
    if (url.includes('/sites?')) return data({ items: [...fixture.physical.filter((record) => record.kind === 'Site'), { kind: 'Site', metadata: { name: 'example-site-empty', namespace: 'default' }, spec: { code: 'zz-empty-1', facilityRefs: [{ name: 'example-missing' }] } }] });
    if (url.includes('/facilities?')) return physical('Facility');
    if (url.includes('/racks?')) return physical('Rack');
    if (url.includes('/devicetypes?')) return data({ items: [...fixture.physical.filter((record) => record.kind === 'DeviceType'), pduModel] });
    const project = url.match(/\/resourcemanager\.miloapis\.com\/v1alpha1\/projects\/([^/?]+)$/)?.[1];
    if (project && FLEET_SCALE_PROJECT_LABELS[project]) {
      const [organization, own] = FLEET_SCALE_PROJECT_LABELS[project].split(' / ');
      return data({ metadata: { name: project, annotations: { 'kubernetes.io/display-name': own } }, spec: { ownerRef: { kind: 'Organization', name: organization } } });
    }
    const organization = url.match(/\/organizations\/([^/?]+)$/)?.[1];
    if (organization) return data({ metadata: { name: decodeURIComponent(organization), annotations: { 'kubernetes.io/display-name': decodeURIComponent(organization) } } });
    return Response.json({ items: [] });
  });
  vi.stubGlobal('fetch', fetcher);
});

afterEach(() => vi.unstubAllGlobals());

function renderAt(entry: string, contextBarSlot?: HTMLElement) {
  const page = <CapacityList contextBarSlot={contextBarSlot} />;
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const router = createMemoryRouter([{ path: '/plugins/:slug', element: page }, { path: '/plugins/:slug/servers', element: page }, { path: '/plugins/:slug/operations', element: page }, { path: '/plugins/:slug/sites/:site', element: page }], { initialEntries: [entry] });
  const view = render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
  return { ...view, router };
}

const BASE = '/plugins/metal-datumapis-com';
const total = () => Number(screen.getByTestId('fleet-plugin-server-total').textContent!.replace(/[^0-9]/g, ''));
// The counts the cards carry: the Racks card's count, the servers listed, and each kind's tab in Other equipment (a kind with no tab, absent).
const summary = () => Object.fromEntries([
  ['racks', screen.queryByTestId('fleet-plugin-site-racks-section')?.querySelector('[data-testid="fleet-plugin-site-section-count"]')?.textContent],
  ['servers', String(total())],
  ...['network', 'power', 'passive', 'unclassified'].flatMap((fn) => { const tab = screen.queryByTestId(`fleet-plugin-site-tab-${fn}`); return tab ? [[fn, tab.getAttribute('data-count')]] : []; }),
].filter(([, value]) => value !== undefined && value !== null));
// Radix tabs switch on mouse down.
const openKind = (fn: string) => act(() => { fireEvent.mouseDown(screen.getByTestId(`fleet-plugin-site-tab-${fn}`), { button: 0 }); });
const slotTotals = (slot: HTMLElement) => Object.fromEntries([...slot.querySelectorAll('[data-total]')].map((item) => [item.getAttribute('data-total'), item.getAttribute('data-count')]));
const shownDevices = () => screen.queryAllByTestId('fleet-plugin-site-device').map((row) => row.getAttribute('data-device'));

describe('a site page', () => {
  it('covers every facility of a Site: header, counts by function, its servers and its other equipment', async () => {
    renderAt(`${BASE}/sites/example-site-central`);
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-site-tab-unclassified')).toBeInTheDocument(), { timeout: 10_000 });
    const header = screen.getByTestId('fleet-plugin-site-header');
    expect(within(header).getByRole('heading', { level: 1 })).toHaveTextContent('us-central-1');
    // One header: the facts sit on the secondary line under the name, with no separate card of facts.
    expect(screen.getByTestId('fleet-plugin-site-facilities')).toHaveTextContent(/^Facilities:.*EXB1.*\(\d+ racks?\).*EXB2.*\(\d+ racks?\)/);
    expect(screen.getByTestId('fleet-plugin-site-facilities').querySelectorAll('li[data-facility]')).toHaveLength(2);
    expect(header.querySelector('dl')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-site-inventory')).toHaveAttribute('href', `${BASE}/inventory?kind=Site&record=example-site-central&namespace=default`);
    expect(screen.getByTestId('fleet-plugin-site-racks')).toHaveTextContent(/^Racks: \d+ racks(, \d+U)?$/);
    // Several racks: Elevations opens Inventory's racks.
    expect(screen.getByTestId('fleet-plugin-site-elevations')).toHaveAttribute('href', `${BASE}/inventory?kind=Rack`);
    // The servers are All servers pinned to both facilities; the pin is not a filter the panel can clear.
    await waitFor(() => expect(total()).toBe(inFacility('example-exb1') + inFacility('example-exb2')), { timeout: 10_000 });
    expect(screen.queryByTestId('fleet-plugin-servers-tabs')).toBeNull();
    expect(document.querySelector('button[data-facet="facility"]')).toBeNull();
    // Each function's count, Unclassified only because one Device has none; the switch elsewhere and the one placed by its name alone are left out.
    expect(summary()).toEqual({ racks: String(fixture.physical.filter((r) => r.kind === 'Rack' && ['example-exb1', 'example-exb2'].includes(r.spec.facilityRef?.name ?? '')).length), servers: String(total()), network: '2', power: '1', passive: '1', unclassified: '1' });
    // One table at a time: the first kind with devices opens, and each tab shows only its own.
    expect(screen.getByTestId('fleet-plugin-site-tab-network')).toHaveAttribute('aria-selected', 'true');
    expect(shownDevices().sort()).toEqual(['kvm-exb1-a', 'tor-exb1-a']);
    // Rack, unit and face where a placement records them; a unit that is not recorded says so.
    const tor = screen.getAllByTestId('fleet-plugin-site-device').find((row) => row.getAttribute('data-device') === 'tor-exb1-a')!;
    expect(tor).toHaveTextContent(/U41.*rear/);
    expect(within(screen.getByTestId('fleet-plugin-site-network')).getByRole('link', { name: 'Open tor-exb1-a' })).toHaveAttribute('href', `${BASE}/inventory?kind=Device&record=tor-exb1-a&namespace=default`);
    const byKind: Record<string, (string | null)[]> = {};
    for (const fn of ['network', 'power', 'passive', 'unclassified']) { openKind(fn); byKind[fn] = shownDevices().sort(); }
    expect(byKind).toEqual({ network: ['kvm-exb1-a', 'tor-exb1-a'], power: ['pdu-exb2-a'], passive: ['panel-exb1-a'], unclassified: ['box-exb1-a'] });
    // Unclassified says why it is.
    expect(screen.getByTestId('fleet-plugin-site-unclassified')).toHaveTextContent('No function recorded');
    openKind('power');
    const pdu = screen.getAllByTestId('fleet-plugin-site-device').find((row) => row.getAttribute('data-device') === 'pdu-exb2-a')!;
    expect(pdu).toHaveTextContent('Not recorded');
    // With two facilities, each row names its facility.
    expect(pdu).toHaveTextContent('EXB2');
  }, 60_000);

  it('reads Site > Facility > Rack > Device: racks per facility, units, devices by function, top first, and Unracked', async () => {
    renderAt(`${BASE}/sites/example-site-central`);
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-site-facility-racks')).toHaveLength(2), { timeout: 10_000 });
    const [exb1] = screen.getAllByTestId('fleet-plugin-site-facility-racks');
    expect(exb1).toHaveTextContent(/^EXB1/);
    const rack = within(exb1).getAllByTestId('fleet-plugin-site-rack').find((row) => row.getAttribute('data-rack') === rackIn('example-exb1'))!;
    // Its devices by kind as small badges; a kind with none has no badge.
    const chip = (row: HTMLElement, fn: string) => row.querySelector(`[data-testid="fleet-plugin-count-chip"][data-key="${fn}"]`);
    expect(chip(rack, 'network')).toHaveAttribute('data-count', '1');
    expect(chip(rack, 'passive')).toHaveAttribute('data-count', '1');
    expect(chip(rack, 'unclassified')).toHaveAttribute('data-count', '1');
    expect(chip(rack, 'power')).toBeNull();
    // Its units as a bar, used then planned, never free, with the same counts in words for a screen reader.
    const bar = within(rack).getByRole('img');
    expect(bar.getAttribute('aria-label')).toMatch(/^\S+: \d+U used, \d+U planned, \d+U not recorded, of 42U$/);
    expect(bar.querySelector('[data-part="used"]')).not.toBeNull();
    expect(rack).not.toHaveTextContent(/free/i);
    // Used counts the recorded units, the Rack page's own count; its elevation is the Rack page.
    expect(rack.querySelector('[data-units="used"]')!.textContent).toMatch(/^\d+U$/);
    // Without a recorded height or readable placements a rack's units read "?" or "Height not recorded", never 0U.
    expect(rack.querySelector('[data-units="unrecorded"]')!.textContent).toMatch(/^\d+U$/);
    expect(within(rack).getByRole('link', { name: /^Elevation of/ })).toHaveAttribute('href', `${BASE}/inventory?kind=Rack&record=${rackIn('example-exb1')}&namespace=default`);
    act(() => within(rack).getByRole('button', { name: /^Show devices in/ }).click());
    const devices = screen.getAllByTestId('fleet-plugin-site-rack-device');
    // Top of the rack first: units never rise down the list, and the rack's own gear sits among its servers by unit.
    const unitsDown = devices.map((row) => Number(row.textContent!.match(/^U(\d+)/)?.[1] ?? -1));
    expect(unitsDown).toEqual([...unitsDown].sort((a, b) => b - a));
    const order = devices.map((row) => row.getAttribute('data-device')).filter((name) => /-exb1-a$/.test(name!));
    expect(order).toEqual(['tor-exb1-a', 'panel-exb1-a', 'box-exb1-a']);
    expect(devices[0]).toHaveTextContent(/^U41\s*rear/i);
    // The Device at the facility in no rack is the last row, Unracked.
    const unracked = within(exb1).getAllByTestId('fleet-plugin-site-rack').at(-1)!;
    expect(unracked).toHaveAttribute('data-rack', 'unracked');
    expect(chip(unracked, 'network')).toHaveAttribute('data-count', '1');
    expect(within(unracked).queryByRole('img')).toBeNull();
  }, 60_000);

  it('lists nothing for a Site none of whose facilities is recorded, never the whole fleet', async () => {
    renderAt(`${BASE}/sites/example-site-empty`);
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-site-header')).toBeInTheDocument(), { timeout: 10_000 });
    // No stat strip: the cards carry the counts.
    expect(screen.queryByTestId('fleet-plugin-site-summary')).toBeNull();
    await waitFor(() => expect(total()).toBe(0), { timeout: 10_000 });
    expect(summary().servers).toBe('0');
    expect(screen.getByTestId('fleet-plugin-site-header').querySelector('h1')).toHaveTextContent('zz-empty-1');
    // No racks: no Elevations to open, and the line says so.
    expect(screen.queryByTestId('fleet-plugin-site-elevations')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-site-racks')).toHaveTextContent('No racks recorded');
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-site-equipment')).toBeInTheDocument());
    expect(shownDevices()).toEqual([]);
    // No devices: every kind's tab is there at 0 and cannot be chosen; Unclassified has none.
    for (const fn of ['network', 'power', 'passive']) expect(screen.getByTestId(`fleet-plugin-site-tab-${fn}`)).toBeDisabled();
    expect(screen.queryByTestId('fleet-plugin-site-tab-unclassified')).toBeNull();
  }, 60_000);

  it('opens from a facility card, and a facility the address names reads as its Site', async () => {
    const view = renderAt(BASE);
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-site-link').length).toBeGreaterThan(0), { timeout: 10_000 });
    const card = screen.getAllByTestId('fleet-plugin-facility-card').find((c) => c.dataset.facility === 'example-exc1')!;
    expect(within(card).getByTestId('fleet-plugin-facility-site-link')).toHaveAttribute('href', `${BASE}/sites/example-site-east`);
    await act(() => view.router.navigate(`${BASE}/sites/example-exc1`));
    await waitFor(() => expect(total()).toBe(inFacility('example-exc1')), { timeout: 10_000 });
    expect(screen.getByTestId('fleet-plugin-site-facilities')).toHaveTextContent(/^Facility:.*EXC1/);
    await waitFor(() => expect(shownDevices()).toEqual(['tor-exc1-a']));
  }, 60_000);

  it('lists the site\'s servers without view tabs or bulk actions, and ignores a view in the address', async () => {
    renderAt(`${BASE}/sites/example-site-central?view=for-sale`);
    await waitFor(() => expect(total()).toBe(inFacility('example-exb1') + inFacility('example-exb2')), { timeout: 10_000 });
    expect(screen.queryByTestId('fleet-plugin-server-views')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-bulk-bar')).toBeNull();
    expect(screen.queryAllByTestId('fleet-plugin-select-row')).toHaveLength(0);
    expect(screen.queryByTestId('fleet-plugin-select-all')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-capacity-table')).not.toHaveAttribute('data-select');
    // No Register server or Copy link, and no grouping by facility on a page scoped to a site, even one with two facilities.
    expect(screen.queryByRole('button', { name: 'Register server' })).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-server-copy-link')).toBeNull();
    expect(selectOptions(screen.getByRole('combobox', { name: 'Group by' })).map((option) => option.value)).not.toContain('facility');
  }, 60_000);

  it('lists a site\'s servers ungrouped when the address asks to group them by facility', async () => {
    renderAt(`${BASE}/sites/example-site-central?group=facility`);
    await waitFor(() => expect(total()).toBe(inFacility('example-exb1') + inFacility('example-exb2')), { timeout: 10_000 });
    expect(screen.queryAllByTestId('fleet-plugin-server-group-title')).toHaveLength(0);
  }, 60_000);

  it('leaves select=shown alone on a site page, which has no selection to fill', async () => {
    const view = renderAt(`${BASE}/sites/example-site-central?select=shown`);
    await waitFor(() => expect(total()).toBe(inFacility('example-exb1') + inFacility('example-exb2')), { timeout: 10_000 });
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-site-device').length).toBeGreaterThan(0), { timeout: 10_000 });
    // All servers applies select=shown once and drops it from the address; here nothing reads it.
    expect(view.router.state.location.search).toBe('?select=shown');
  }, 60_000);

  it('puts Racks, Servers and Other equipment each on its own card, in that order', async () => {
    renderAt(`${BASE}/sites/example-site-central`);
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-site-device').length).toBeGreaterThan(0), { timeout: 10_000 });
    const cards = ['Racks', 'Servers', 'Other equipment'].map((name) => screen.getByRole('region', { name }));
    expect(cards.map((card) => card.getAttribute('data-testid'))).toEqual(['fleet-plugin-site-racks-section', 'fleet-plugin-site-servers', 'fleet-plugin-site-equipment']);
    for (let i = 1; i < cards.length; i++) expect(cards[i - 1].compareDocumentPosition(cards[i]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    // Each card holds its own section: the servers table and its toolbar are inside Servers, the network devices inside Other equipment.
    expect(within(cards[1]).getByTestId('fleet-plugin-capacity-table')).toBeInTheDocument();
    expect(within(cards[1]).getByTestId('fleet-plugin-capacity-filter')).toBeInTheDocument();
    expect(within(cards[1]).getByTestId('fleet-plugin-server-total')).toHaveTextContent(String(total()));
    expect(within(cards[2]).getByTestId('fleet-plugin-site-network')).toBeInTheDocument();
    expect(within(cards[0]).getAllByTestId('fleet-plugin-site-facility-racks')).toHaveLength(2);
    // The summary's counts still reach each card by its anchor.
    expect(cards[1]).toHaveAttribute('id', 'fleet-site-servers');
    // Search, Filter and Group by sit in the Servers card's heading row, beside its title; no stage strip, no Racks hint.
    const heading = within(cards[1]).getByRole('heading', { name: 'Servers' });
    expect(heading.parentElement!.contains(within(cards[1]).getByRole('searchbox', { name: 'Search servers' }))).toBe(true);
    expect(heading.parentElement!.contains(within(cards[1]).getByTestId('fleet-plugin-filter-button'))).toBe(true);
    expect(heading.parentElement!.contains(within(cards[1]).getByRole('combobox', { name: 'Group by' }))).toBe(true);
    expect(screen.queryByTestId('fleet-plugin-server-stage-totals')).toBeNull();
    expect(cards[0]).not.toHaveTextContent('top of the rack first');
    // A site's page has its own columns: who holds each server and its status, with no Stage, Health, Serial, Operation or Next step.
    for (const name of [/^Stage$/i, /^Health$/i, /^Serial$/i, /^Operation$/i, /^Offering$/i, /^Next step$/i]) expect(within(cards[1]).queryByRole('columnheader', { name })).toBeNull();
    for (const name of [/^Where$/i, /^Hardware$/i, /^Customer$/i, /^Machine$/i, /^Status$/i]) expect(within(cards[1]).getByRole('columnheader', { name })).toBeInTheDocument();
    // Hardware comes before Where.
    const headers = within(cards[1]).getAllByRole('columnheader').map((header) => header.textContent?.trim().toLowerCase());
    expect(headers.indexOf('hardware')).toBeLessThan(headers.indexOf('where'));
    // With no checkbox column, the Server name is the pinned first column.
    const siteTable = within(cards[1]).getByTestId('fleet-plugin-capacity-table');
    expect(siteTable).toHaveClass('fleet-server-pins');
    expect(siteTable.querySelector('[role="checkbox"]')).toBeNull();
    expect(within(siteTable).getByRole('columnheader', { name: 'Server' }).querySelector('[data-pin="name"]')).not.toBeNull();
    expect(siteTable.querySelectorAll('tbody td [data-pin="name"]').length).toBeGreaterThan(0);
    // Other equipment carries no hint sentence.
    expect(cards[2]).not.toHaveTextContent('placed here by a reported placement');
    // Nor the footnote for the Stage column it no longer has.
    expect(within(cards[1]).queryByTestId('fleet-plugin-from-records-note')).toBeNull();
  }, 60_000);

  it('says where each server is with a link to its slot, what it is, who holds it, and only the status that needs a look', async () => {
    renderAt(`${BASE}/sites/example-site-central`);
    const card = await screen.findByRole('region', { name: 'Servers' }, { timeout: 10_000 });
    await waitFor(() => expect(within(card).getAllByTestId('fleet-plugin-server-where').length).toBeGreaterThan(0), { timeout: 10_000 });
    const rows = within(card).getAllByRole('row').filter((row) => row.querySelector('[data-testid="fleet-plugin-capacity-name"]'));
    // Where is the rack and unit, linked to the rack's Elevation with this server selected.
    const where = within(card).getAllByTestId('fleet-plugin-server-where')[0] as HTMLAnchorElement;
    expect(where.textContent).toMatch(/ · U\d+$/);
    expect(where.getAttribute('href')).toMatch(/\/inventory\?kind=Rack&record=[^&]+&namespace=default&tab=elevation&selectedKind=Device&selected=[^&]+$/);
    // Hardware names the server's hardware profile.
    const profiles = within(card).getAllByTestId('fleet-plugin-server-spec-profile').map((cell) => cell.textContent);
    expect(profiles).toContain('general-purpose-32c-256g');
    // A server with no profile names its processor instead.
    const unprofiled = within(card).getAllByTestId('fleet-plugin-server-spec').filter((cell) => !cell.hasAttribute('data-profile') && cell.hasAttribute('data-discovered'));
    expect(unprofiled.length).toBeGreaterThan(0);
    expect(unprofiled[0].textContent).toMatch(/^2× Example EX-\d+$/);
    // The name opens a card with the hardware part by part: processor, memory, drives and ports.
    const compute = within(card).getAllByTestId('fleet-plugin-server-spec').find((cell) => cell.textContent === 'general-purpose-32c-256g')!;
    fireEvent.click(compute);
    const hardwareCard = await screen.findByTestId('fleet-plugin-hardware-card');
    const part = (key: string) => Array.from(hardwareCard.querySelectorAll(`[data-part="${key}"] .fleet-hwcard-line`)).map((line) => line.textContent);
    expect(within(hardwareCard).getByText('general-purpose-32c-256g')).toBeInTheDocument();
    expect(part('cpu')).toEqual(['2× Example EX-7313', '32 cores · 64 threads']);
    expect(part('memory')).toEqual(['256 GiB']);
    expect(part('storage')).toEqual(['2× 960 GB NVMe']);
    expect(part('network')).toEqual(['2× 25 GbE']);
    expect(hardwareCard.querySelector('[data-part="gpus"]')).toBeNull();
    // One card at a time: opening another row's card closes this one.
    const storage = within(card).getAllByTestId('fleet-plugin-server-spec').find((cell) => cell.textContent === 'storage-dense-192tb')!;
    fireEvent.click(storage);
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-hardware-card')).toHaveLength(1));
    expect(within(screen.getByTestId('fleet-plugin-hardware-card')).getByText('storage-dense-192tb')).toBeInTheDocument();
    fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' });
    await waitFor(() => expect(screen.queryByTestId('fleet-plugin-hardware-card')).toBeNull());
    // A held server names its organization and project; an unheld one reads Available or Not for sale.
    const customers = within(card).getAllByTestId('fleet-plugin-server-customer');
    expect(customers.length).toBeGreaterThan(0);
    expect(customers[0].querySelector('.fleet-site-org')).not.toBeNull();
    // The tooltip leads with the whole display name, as the cell may cut it short, then the project's resource name.
    const org = customers[0].querySelector('.fleet-site-org')!.textContent;
    const own = customers[0].querySelector('.fleet-site-project')!.textContent;
    fireEvent.focus(customers[0]);
    const tip = await screen.findByRole('tooltip');
    expect(tip.textContent?.split('\n').slice(0, 2)).toEqual([`${org} / ${own}`, expect.stringMatching(/^Project /)]);
    fireEvent.blur(customers[0]);
    // One being released says so before the project it comes from, and no other server does.
    const from = within(card).queryAllByTestId('fleet-plugin-server-released-from').map((cell) => cell.closest('tr'));
    const releasing = rows.filter((item) => within(item).queryByLabelText(/, released by /));
    expect(from.length).toBeGreaterThan(0);
    expect(from).toEqual(releasing);
    const unheld = within(card).getAllByTestId('fleet-plugin-server-unheld').map((cell) => cell.textContent);
    expect(unheld.length).toBeGreaterThan(0);
    for (const text of unheld) expect(['Available', 'Not for sale']).toContain(text);
    // Status is blank for a healthy server with nothing running; a server that needs a look carries its tone.
    const statuses = within(card).queryAllByTestId('fleet-plugin-server-status');
    expect(statuses.length).toBeGreaterThan(0);
    expect(statuses.length).toBeLessThan(rows.length);
    for (const status of statuses) expect(['fault', 'attention', 'operation', 'planned']).toContain(status.getAttribute('data-tone'));
    // Every row leads with its power state.
    expect(within(card).getAllByTestId('fleet-plugin-server-power')).toHaveLength(rows.length);
  }, 60_000);

  it('marks a power dot whose reading is old or that an operation has run since, from the custodies the list already reads', async () => {
    const ago = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
    const shown = fixture.devices.filter((device) => device.status?.discovery?.inventory && device.spec.reportedPlacement?.facilityRef?.name === 'example-exb1');
    const [fresh, old, since, proven] = shown.map((device) => device.metadata.name);
    const minutes: Record<string, number> = { [fresh]: 20, [old]: 190, [since]: 20, [proven]: 20 };
    const read = (device: Device): Device => {
      if (!(device.metadata.name in minutes)) return device;
      const copy = structuredClone(device);
      copy.status!.discovery!.inventory!.observedAt = ago(minutes[device.metadata.name]);
      copy.status!.discovery!.inventory!.systems![0].powerState = 'On';
      return copy;
    };
    const custody = (name: string, kind: string, evidence?: object) => ({ metadata: { name, labels: { 'fleet.datumapis.com/device-uid': fixture.devices.find((device) => device.metadata.name === name)!.metadata.uid } }, spec: { deviceRef: { name }, holder: { type: 'None' }, fence: 1, lastResult: { kind, name: 'last', fence: 1, phase: 'Succeeded', finishedAt: ago(5), evidence } } });
    const other = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes('/devices?')) return Response.json({ data: { items: [...fixture.devices.map(read), ...extra] } });
      if (url.includes('/devicecustodies?')) return Response.json({ data: { items: [custody(since, 'DeviceWipe'), custody(proven, 'DevicePowerOperation', { power: { after: { state: 'Off', observedAt: ago(6) } } })] } });
      return other(input, init);
    });
    renderAt(`${BASE}/sites/example-site-central?pageSize=100`);
    const card = await screen.findByRole('region', { name: 'Servers' }, { timeout: 10_000 });
    const dot = (name: string) => within([...card.querySelectorAll<HTMLElement>('tbody tr')].find((row) => row.querySelector(`a[href*="record=${name}&"], a[href$="record=${name}"]`))!).getByTestId('fleet-plugin-server-power');
    await waitFor(() => expect(dot(since)).toHaveAccessibleName('Powered on when last read. An operation has run since this reading, so the power may have changed'), { timeout: 10_000 });
    expect(dot(since)).toHaveAttribute('data-power', 'stale');
    expect(dot(old)).toHaveAttribute('data-power', 'stale');
    expect(dot(old)).toHaveAccessibleName('Powered on when last read. Power was last read 3 h ago, over the 2 h limit, so it may have changed');
    expect(dot(fresh)).toHaveAccessibleName('Powered on');
    expect(dot(proven)).toHaveAccessibleName('Powered off');
    // No row reads custody by name, and the list is read once.
    expect(fetcher.mock.calls.map(([url]) => String(url)).filter((url) => url.includes('/devicecustodies'))).toEqual([expect.stringMatching(/\/devicecustodies\?limit=500$/)]);
  }, 60_000);

  it('leaves the Hardware column out when the site\'s servers are grouped by hardware', async () => {
    renderAt(`${BASE}/sites/example-site-central?group=hardware`);
    const card = await screen.findByRole('region', { name: 'Servers' }, { timeout: 10_000 });
    await waitFor(() => expect(within(card).getAllByTestId('fleet-plugin-server-group-title').length).toBeGreaterThan(0), { timeout: 10_000 });
    // Each group draws its own header row: none names Hardware.
    expect(within(card).queryAllByRole('columnheader', { name: /^Hardware$/i })).toHaveLength(0);
    expect(within(card).getAllByRole('columnheader', { name: /^Customer$/i }).length).toBeGreaterThan(0);
  }, 60_000);

  it('puts the site\'s totals in the host\'s breadcrumb slot when the host passes one', async () => {
    const slot = document.body.appendChild(document.createElement('div'));
    renderAt(`${BASE}/sites/example-site-central`, slot);
    await waitFor(() => expect(within(slot).getByTestId('fleet-plugin-context-totals')).toBeInTheDocument(), { timeout: 10_000 });
    await waitFor(() => expect(total()).toBe(inFacility('example-exb1') + inFacility('example-exb2')), { timeout: 10_000 });
    const totals = slotTotals(slot);
    // The same counts the page's own sections show.
    const { racks, servers } = summary();
    expect(totals).toEqual({ racks, servers });
    expect(within(slot).getByTestId('fleet-plugin-context-totals')).toHaveTextContent(/^Total Racks:\d+Total Servers:\d+$/);
    slot.remove();
  }, 60_000);

  it('rolls the fleet up in the breadcrumb slot on the Sites page, in place of the Fleet totals card', async () => {
    const slot = document.body.appendChild(document.createElement('div'));
    renderAt(BASE, slot);
    await waitFor(() => expect(within(slot).getByTestId('fleet-plugin-context-totals')).toBeInTheDocument(), { timeout: 10_000 });
    expect(screen.queryByTestId('fleet-plugin-overview-totals')).toBeNull();
    const totals = slotTotals(slot);
    expect(Object.keys(totals)).toEqual(['sites', 'racks', 'servers']);
    expect(within(slot).getByTestId('fleet-plugin-context-totals')).toHaveTextContent(/^Total Sites:\d+Total Racks:\d+Total Servers:[\d,]+$/);
    // A Site counts once for all its facilities, a facility no Site groups counts on its own, and a Site none of whose facilities is recorded not at all.
    const facilities = fixture.physical.filter((r) => r.kind === 'Facility').map((r) => r.metadata.name);
    const sites = fixture.physical.filter((r) => r.kind === 'Site');
    const siteOf = (facility: string) => sites.find((site) => site.spec.facilityRefs?.some((ref) => ref.name === facility))?.metadata.name ?? facility;
    expect(totals.sites).toBe(String(new Set(facilities.map(siteOf)).size));
    expect(totals.racks).toBe(String(fixture.physical.filter((r) => r.kind === 'Rack').length));
    expect(Number(totals.servers)).toBeGreaterThan(0);
    slot.remove();
  }, 60_000);

  /** Answers the named collections with 403, or holds them unanswered until `release` is called. */
  function withReads({ deny = [], hold = [] }: { deny?: string[]; hold?: string[] }) {
    const answer = fetcher.getMockImplementation()!;
    const held: (() => void)[] = [];
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      if (deny.some((plural) => url.includes(`/${plural}?`))) return Response.json({ error: 'forbidden' }, { status: 403 });
      if (hold.some((plural) => url.includes(`/${plural}?`))) await new Promise<void>((resolve) => held.push(resolve));
      return answer(input, init);
    });
    return { release: () => held.splice(0).forEach((resolve) => resolve()) };
  }
  const fleetSites = () => {
    const sites = fixture.physical.filter((r) => r.kind === 'Site');
    return new Set(fixture.physical.filter((r) => r.kind === 'Facility').map((r) => sites.find((site) => site.spec.facilityRefs?.some((ref) => ref.name === r.metadata.name))?.metadata.name ?? r.metadata.name)).size;
  };
  const fleetRacks = () => fixture.physical.filter((r) => r.kind === 'Rack').length;

  it('leaves Total Sites and Total Racks out of the breadcrumb while the racks are loading, rather than showing 0', async () => {
    const reads = withReads({ hold: ['racks'] });
    const slot = document.body.appendChild(document.createElement('div'));
    renderAt(BASE, slot);
    // The servers are listed, but the planned slots read racks too, so no count is known yet and none is shown.
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-overview')).toBeInTheDocument(), { timeout: 10_000 });
    expect(within(slot).queryByTestId('fleet-plugin-context-totals')).toBeNull();
    reads.release();
    await waitFor(() => expect(slotTotals(slot)).toEqual({ sites: String(fleetSites()), racks: String(fleetRacks()), servers: String(fixture.devices.length) }), { timeout: 10_000 });
    slot.remove();
  }, 60_000);

  it('leaves Total Sites and Total Racks out of the breadcrumb when sites, facilities and racks are denied', async () => {
    withReads({ deny: ['sites', 'facilities', 'racks'] });
    const slot = document.body.appendChild(document.createElement('div'));
    renderAt(BASE, slot);
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-server-placement-unread')).toBeInTheDocument(), { timeout: 10_000 });
    await waitFor(() => expect(slotTotals(slot)).toHaveProperty('servers'), { timeout: 10_000 });
    expect(Object.keys(slotTotals(slot))).toEqual(['servers']);
    expect(slot).not.toHaveTextContent(/Total (Sites|Racks)/);
    slot.remove();
  }, 60_000);

  it('keeps Total Sites but leaves Total Racks out when only racks are denied, and a site\'s page shows no rack or server total', async () => {
    withReads({ deny: ['racks'] });
    const slot = document.body.appendChild(document.createElement('div'));
    renderAt(BASE, slot);
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-server-placement-unread')).toBeInTheDocument(), { timeout: 10_000 });
    await waitFor(() => expect(slotTotals(slot)).toHaveProperty('servers'), { timeout: 10_000 });
    expect(slotTotals(slot)).toEqual({ sites: String(fleetSites()), servers: String(fixture.devices.length) });
    slot.remove();
    cleanup();
    // A site's servers are pinned to it through its racks, so without them neither count is known.
    const siteSlot = document.body.appendChild(document.createElement('div'));
    renderAt(`${BASE}/sites/example-site-central`, siteSlot);
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-server-placement-unread')).toBeInTheDocument(), { timeout: 10_000 });
    expect(within(siteSlot).queryByTestId('fleet-plugin-context-totals')).toBeNull();
    siteSlot.remove();
  }, 60_000);

  it('leaves Total Servers out of the breadcrumb when the Devices are denied', async () => {
    withReads({ deny: ['devices'] });
    const slot = document.body.appendChild(document.createElement('div'));
    renderAt(BASE, slot);
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-capacity-devices-unread')).toBeInTheDocument(), { timeout: 10_000 });
    await waitFor(() => expect(slotTotals(slot)).toHaveProperty('racks'), { timeout: 10_000 });
    expect(Object.keys(slotTotals(slot))).toEqual(['sites', 'racks']);
    slot.remove();
  }, 60_000);

  it('opens Operations as its own page, where an old ?tab=operations address lands, and Sites has no tab line', async () => {
    const view = renderAt(`${BASE}?tab=operations`);
    await waitFor(() => expect(view.router.state.location.pathname).toBe(`${BASE}/operations`));
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-operations')).toBeInTheDocument(), { timeout: 10_000 });
    expect(screen.getByRole('heading', { level: 1, name: 'Operations' })).toHaveClass('sr-only');
    await act(() => view.router.navigate(BASE));
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-overview-totals')).toBeInTheDocument(), { timeout: 10_000 });
    expect(screen.getByRole('heading', { level: 1, name: 'Sites' })).toHaveClass('sr-only');
    expect(screen.queryByTestId('fleet-plugin-servers-tabs')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-operations')).toBeNull();
  }, 60_000);

  it('keeps view tabs and bulk actions on All servers, its own page, where an old ?tab=all address lands', async () => {
    const view = renderAt(`${BASE}?tab=all`);
    await waitFor(() => expect(view.router.state.location.pathname).toBe(`${BASE}/servers`));
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-server-views')).toBeInTheDocument(), { timeout: 10_000 });
    expect(screen.getByTestId('fleet-plugin-bulk-bar')).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-capacity-table')).toHaveAttribute('data-select');
    // Register server is gone from the lists; a server is registered from its Device in Inventory.
    expect(screen.queryByRole('button', { name: 'Register server' })).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-site-servers')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-server-stage-totals')).toBeInTheDocument();
    for (const name of [/^Hardware$/i, /^Operation$/i, /^Next step$/i]) expect(screen.getByRole('columnheader', { name })).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-server-copy-link')).toBeInTheDocument();
    expect(selectOptions(screen.getByRole('combobox', { name: 'Group by' })).map((option) => option.value)).toContain('facility');
  }, 60_000);

  it('keeps a facet chosen on the site out of the pin, and says when the address names nothing', async () => {
    const view = renderAt(`${BASE}/sites/example-site-central?stage=offered`);
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-server-total')).toBeInTheDocument(), { timeout: 10_000 });
    expect(view.router.state.location.search).toBe('?stage=offered');
    await act(() => view.router.navigate(`${BASE}/sites/nowhere`));
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-site-not-found')).toBeInTheDocument(), { timeout: 10_000 });
    expect(screen.queryByTestId('fleet-plugin-server-total')).toBeNull();
  }, 60_000);
});
