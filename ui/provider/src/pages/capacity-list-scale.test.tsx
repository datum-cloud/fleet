// The Servers list at fleet scale (asset-clarity slice P1), against the
// synthetic 2,000-server fixture over three sites: every facet count and
// every group matches the rows it filters to, and an address copied from the
// page reproduces the same list.

import CapacityList from './capacity-list';
import * as api from '../lib/api';
import { fleetScaleFixture, fleetScaleServerStatuses, FLEET_SCALE_PROJECT_LABELS } from '../lib/fleet-scale-fixture';
import { toMachineCapacity, toMachineOffering } from '../types';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { chooseValue, selectOptions } from '../test/field-select';

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return { ...actual, useMachineCapacities: vi.fn(), useMachineProfiles: vi.fn(), useMachineOfferings: vi.fn(), useOfferingAssignments: vi.fn(), useDeleteMachineCapacity: vi.fn() };
});

const fixture = fleetScaleFixture();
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
    if (url.includes('/devices?')) return data({ items: fixture.devices });
    if (url.includes('/machineallocations?')) return data({ items: fixture.allocations });
    if (url.includes('/serverstatuses?')) return data({ items: fleetScaleServerStatuses() });
    if (url.includes('/sites?')) return physical('Site');
    if (url.includes('/facilities?')) return physical('Facility');
    if (url.includes('/racks?')) return physical('Rack');
    if (url.includes('/devicetypes?')) return physical('DeviceType');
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

function renderAt(entry: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const router = createMemoryRouter([{ path: '/plugins/:slug', element: <CapacityList /> }, { path: '/plugins/:slug/servers', element: <CapacityList /> }, { path: '/plugins/:slug/operations', element: <CapacityList /> }], { initialEntries: [entry] });
  const view = render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
  return { ...view, router };
}

const BASE = '/plugins/metal-datumapis-com';
const total = () => Number(screen.getByTestId('fleet-plugin-server-total').textContent!.replace(/[^0-9]/g, ''));
/** Opens the Filter panel when it is closed. */
function openFilters() {
  const button = screen.getByTestId('fleet-plugin-filter-button');
  if (button.getAttribute('data-state') !== 'open') act(() => fireEvent.click(button));
}
/** A facet's multi-select trigger in the Filter panel, by its key. */
function facet(key: string): HTMLElement {
  openFilters();
  // By attribute, not role: a dialog an earlier test opened can leave the page marked hidden to role queries.
  return document.querySelector<HTMLElement>(`button[data-facet="${key}"]`)!;
}
/** Runs `read` with a facet's option list open, then closes the list. */
function withFacetOpen<T>(key: string, read: () => T): T {
  // Found outside act: the Filter panel it opens renders only when that act ends.
  const trigger = facet(key);
  act(() => fireEvent.click(trigger));
  const result = read();
  // Escape closes only the topmost layer, the option list; the Filter panel stays open.
  act(() => { fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' }); });
  return result;
}
/** A facet's options, with the count each label carries: "Offered (2)". */
function facetOptions(key: string) {
  return withFacetOpen(key, () => screen.getAllByRole('option').map((o) => ({ value: o.dataset.value!, text: o.textContent ?? '', label: (o.textContent ?? '').replace(/ \([\d,]+\)$/, ''), count: Number(/\(([\d,]+)\)$/.exec(o.textContent ?? '')![1]!.replace(/,/g, '')) })));
}
/** Turns one of a facet's options on or off, by its value. */
function toggleFacet(key: string, value: string) {
  withFacetOpen(key, () => act(() => fireEvent.click(screen.getAllByRole('option').find((o) => o.dataset.value === value)!)));
}
/** Turns a facet's option on or off by its label without the count; All clears the facet. */
function chooseFacet(key: string, label: string) {
  if (label === 'All') withFacetOpen(key, () => act(() => fireEvent.click(screen.getAllByRole('button', { name: 'Clear' }).at(-1)!)));
  else toggleFacet(key, facetOptions(key).find((o) => o.label === label)!.value);
}
const options = facetOptions;
const shownNames = () => within(screen.getByTestId('fleet-plugin-capacity-table')).getAllByTestId('fleet-plugin-capacity-name').map((cell) => cell.textContent);
const groupCounts = () => screen.getAllByTestId('fleet-plugin-server-group-meta').map((meta) => Number(meta.dataset.count));

/** Waits for every read the facets need: Devices, placement records and project labels. */
async function loaded(expected = 2000) {
  await waitFor(() => expect(total()).toBe(expected), { timeout: 5000 });
  await waitFor(() => expect(options('facility')).toHaveLength(5), { timeout: 5000 });
  await waitFor(() => expect(options('customer').map((o) => o.value)).toContain('Example Acme'), { timeout: 5000 });
}

describe('Servers list at fleet scale', () => {
  it('lists the fixture: 2,000 servers over three sites and four facilities', async () => {
    renderAt(`${BASE}?tab=all`);
    await loaded();
    expect(fixture.devices).toHaveLength(2000);
    expect(fixture.physical.filter((r) => r.kind === 'Site')).toHaveLength(3);
    expect(options('facility').map((o) => o.value).sort()).toEqual(['-', 'example-exa1', 'example-exb1', 'example-exb2', 'example-exc1']);
    // One page of the table at a time.
    expect(shownNames()).toHaveLength(50);
  }, 30_000);

  it('gives every facet option the number of servers it filters to, and each facet adds up to the list', async () => {
    renderAt(`${BASE}?tab=all`);
    await loaded();
    for (const key of ['stage', 'health', 'reason', 'facility', 'hardware', 'model', 'offering', 'held', 'customer']) {
      const listed = options(key);
      // Every server has one value under each facet but Reason, which only servers that need action or read Unknown carry.
      const sum = listed.reduce((acc, o) => acc + o.count, 0);
      if (key === 'reason') expect(sum).toBe(options('health').filter((o) => o.value !== 'ok').reduce((acc, o) => acc + o.count, 0));
      else expect(sum).toBe(2000);
      for (const option of listed) {
        toggleFacet(key, option.value);
        expect(total(), `${key}=${option.value}`).toBe(option.count);
        toggleFacet(key, option.value);
      }
    }
    expect(total()).toBe(2000);
  }, 120_000);

  it('counts each facet against every other filter, and the view tabs against the facets', async () => {
    const exc1 = inFacility('example-exc1');
    renderAt(`${BASE}?facility=example-exc1`);
    await loaded(exc1);
    // The facility facet still offers the other facilities, counted without its own filter.
    expect(options('facility').find((o) => o.value === 'example-exb1')!.count).toBe(inFacility('example-exb1'));
    // Stage counts are EXC1's alone.
    expect(options('stage').reduce((acc, o) => acc + o.count, 0)).toBe(exc1);
    const tabs = within(screen.getByTestId('fleet-plugin-server-views'));
    const viewCount = (view: string) => Number(tabs.getAllByRole('tab').find((tab) => tab.dataset.view === view)!.textContent!.replace(/[^0-9]/g, ''));
    expect(viewCount('all')).toBe(exc1);
    for (const view of ['needs-attention', 'for-sale', 'in-use', 'retiring']) {
      const expected = viewCount(view);
      act(() => fireEvent.click(tabs.getAllByRole('tab').find((tab) => tab.dataset.view === view)!));
      await waitFor(() => expect(total(), view).toBe(expected));
    }
  }, 60_000);

  // One case per grouping. Closed groups draw no rows, so each stays a few seconds at 2,000 servers.
  it.each(['facility', 'rack', 'hardware', 'stage', 'offering', 'customer'])('groups by %s, with group counts that add up to the rows', async (group) => {
    const view = renderAt(`${BASE}?group=${group}`);
    await loaded();
    const counts = groupCounts();
    expect(counts.reduce((acc, n) => acc + n, 0), group).toBe(2000);
    // Each group's stage breakdown adds up to its count.
    for (const meta of screen.getAllByTestId('fleet-plugin-server-group-meta')) {
      const parts = meta.textContent!.split(' · ').slice(1).map((part) => Number(part.replace(/,/g, '').match(/^\d+/)![0]));
      expect(parts.reduce((acc, n) => acc + n, 0)).toBe(Number(meta.dataset.count));
    }
    if (group === 'facility') expect(counts).toHaveLength(5);
    if (group === 'rack') expect(screen.getAllByTestId('fleet-plugin-server-group-title').map((t) => t.textContent)).toContain('EXC1 › Rack A01');
    if (group === 'stage') expect(screen.getAllByTestId('fleet-plugin-server-group-title').map((t) => t.textContent)).toEqual(options('stage').map((o) => ({ received: 'Received', racked: 'Racked', reachable: 'Reachable', qualified: 'Qualified', offered: 'Offered', 'in-use': 'In use', releasing: 'Releasing', retired: 'Retired', planned: 'Planned', 'not-capacity': 'No sale record' } as Record<string, string>)[o.value]));
    // Group sizes match the facet counts for the same values.
    if (group === 'facility' || group === 'hardware' || group === 'stage' || group === 'offering' || group === 'customer') {
      expect([...counts].sort((a, b) => a - b)).toEqual(options(group).map((o) => o.count).sort((a, b) => a - b));
    }
    view.unmount();
  }, 30_000);

  it('draws only the rows of open groups, and Select all takes only those', async () => {
    renderAt(`${BASE}?group=facility`);
    await loaded();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    const sections = () => [...table.querySelectorAll<HTMLElement>('[data-slot="grouped-table-group"]')];
    const drawn = () => table.querySelectorAll('[data-slot="grouped-table-group"] tbody tr').length;
    const countOf = (section: HTMLElement) => Number(within(section).getByTestId('fleet-plugin-server-group-meta').dataset.count);
    const isOpen = (section: HTMLElement) => section.dataset.state === 'open';
    const openRows = () => sections().filter(isOpen).reduce((sum, section) => sum + countOf(section), 0);
    // 2,000 servers grouped draw no more rows than the open groups hold.
    expect(drawn()).toBeLessThanOrEqual(Math.max(openRows(), 1));
    expect(drawn()).toBeLessThan(2000);
    const closed = sections().filter((section) => !isOpen(section)).sort((a, b) => countOf(a) - countOf(b))[0]!;
    const before = openRows();
    act(() => fireEvent.click(within(closed).getAllByRole('button')[0]!));
    await waitFor(() => expect(isOpen(closed)).toBe(true));
    expect(openRows()).toBe(before + countOf(closed));
    expect(drawn()).toBe(openRows());
    act(() => fireEvent.click(within(table).getAllByRole('checkbox', { name: 'Select all' })[0]!));
    await waitFor(() => expect(Number(screen.getByTestId('fleet-plugin-bulk-bar').dataset.count)).toBe(openRows()));
  }, 30_000);

  it('reproduces the same list from a copied address', async () => {
    const first = renderAt(`${BASE}?tab=all`);
    await loaded();
    // Build a view by hand: a tab, two facets, a search and a grouping.
    act(() => fireEvent.click(within(screen.getByTestId('fleet-plugin-server-views')).getAllByRole('tab').find((tab) => tab.dataset.view === 'needs-attention')!));
    await waitFor(() => expect(first.router.state.location.search).toContain('view=needs-attention'));
    toggleFacet('facility', 'example-exb1');
    toggleFacet('facility', 'example-exa1');
    chooseValue(screen.getByRole('combobox', { name: 'Group by' }), 'stage');
    fireEvent.change(screen.getByRole('searchbox', { name: 'Search servers' }), { target: { value: 'a0' } });
    fireEvent.keyDown(screen.getByRole('searchbox', { name: 'Search servers' }), { key: 'Enter' });
    await waitFor(() => expect(new URLSearchParams(first.router.state.location.search).get('q')).toBe('a0'));
    const copied = `${first.router.state.location.pathname}${first.router.state.location.search}`;
    const before = { total: total(), groups: groupCounts(), titles: screen.getAllByTestId('fleet-plugin-server-group-title').map((t) => t.textContent), names: shownNames() };
    expect(before.total).toBeGreaterThan(0);
    expect(before.total).toBeLessThan(2000);
    first.unmount();

    renderAt(copied);
    await waitFor(() => expect(total()).toBe(before.total), { timeout: 5000 });
    await waitFor(() => expect(groupCounts()).toEqual(before.groups));
    expect(screen.getAllByTestId('fleet-plugin-server-group-title').map((t) => t.textContent)).toEqual(before.titles);
    expect(shownNames()).toEqual(before.names);
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toHaveValue('a0');
  }, 60_000);
});

describe('Servers › Overview at fleet scale', () => {
  /** Every number on the overview, as the link it is and the count it shows. */
  function overviewNumbers(): { href: string; count: number }[] {
    const out = new Map<string, number>();
    const links = [screen.getByTestId('fleet-plugin-overview-totals'), screen.getByTestId('fleet-plugin-overview')].flatMap((part) => [...part.querySelectorAll('a')]);
    for (const link of links) {
      const marked = link.matches('[data-count]') ? link : link.querySelector('[data-count]');
      // A site card's rows and chips open its site's page, not a filtered list.
      if (!marked || link.getAttribute('href')!.includes('/sites/')) continue;
      out.set(link.getAttribute('href')!, Number(marked.getAttribute('data-count')));
    }
    return [...out.entries()].map(([href, count]) => ({ href, count }));
  }

  it('opens on Overview: every total and Unplaced number opens All servers filtered to exactly that many rows, and a site card\'s rows open its site', async () => {
    const view = renderAt(BASE);
    // Four facilities, then the servers still on the dock that nothing places.
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-card').map((card) => card.dataset.facility)).toEqual(['example-exa1', 'example-exb1', 'example-exb2', 'example-exc1', '-']), { timeout: 5000 });
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-overview-totals')).toHaveTextContent('Servers: 2,000'), { timeout: 5000 });
    // No placeholders and no footnotes under the cards.
    expect(screen.queryAllByTestId('fleet-plugin-future')).toHaveLength(0);
    expect(screen.queryAllByTestId('fleet-plugin-not-tracked')).toHaveLength(0);
    expect(screen.queryAllByTestId('fleet-plugin-facility-empty')).toHaveLength(0);
    // Each facility card's rows and chips all open that site's page, the title too; the foot keeps its own links.
    for (const card of screen.getAllByTestId('fleet-plugin-facility-card').slice(0, -1)) {
      const site = card.querySelector('[data-testid="fleet-plugin-facility-site-link"]')!.getAttribute('href');
      expect(site).toMatch(/\/sites\//);
      const body = [...card.querySelectorAll('.fleet-card-body a')].map((link) => link.getAttribute('href'));
      expect(body.length).toBeGreaterThan(3);
      expect(new Set(body)).toEqual(new Set([site]));
    }
    const numbers = overviewNumbers();
    // The totals, and the Unplaced card's servers, stages, models, offerings and running chips.
    expect(numbers.length).toBeGreaterThan(10);
    for (const { href, count } of numbers) {
      await act(() => view.router.navigate(href));
      await waitFor(() => expect(total(), href).toBe(count), { timeout: 5000 });
      await act(() => view.router.navigate(BASE));
      await waitFor(() => expect(screen.getByTestId('fleet-plugin-overview')).toBeInTheDocument());
    }
  }, 240_000);

  it('puts the totals first, draws no Needs attention or Lifecycle panel, and lays the site cards out under one control row', async () => {
    renderAt(BASE);
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-card')).toHaveLength(5), { timeout: 5000 });
    const page = screen.getByTestId('fleet-plugin-capacity-list');
    // Sites is the totals card and the site cards: no tab line and no Register server; in-page links open All servers.
    const totals = screen.getByTestId('fleet-plugin-overview-totals');
    expect(page.contains(totals)).toBe(true);
    expect(screen.queryByTestId('fleet-plugin-servers-head')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Register server' })).toBeNull();
    expect(page.querySelector('[data-testid="fleet-plugin-overview-attention"], [data-testid="fleet-plugin-overview-lifecycle"]')).toBeNull();
    const controls = screen.getByTestId('fleet-plugin-overview-controls');
    expect(within(controls).getAllByRole('combobox').map((box) => box.getAttribute('aria-label'))).toEqual(['View', 'Sort', 'Status']);
    expect(within(controls).getByRole('searchbox', { name: 'Search sites' })).toBeInTheDocument();
    // A card: header with its status, a power line, rows of facts, footer links.
    const card = screen.getAllByTestId('fleet-plugin-facility-card')[0];
    const rows = [...card.querySelectorAll('[data-row]')].map((row) => row.getAttribute('data-row'));
    expect(rows).toEqual(expect.arrayContaining(['Servers', 'Models', 'Racks']));
    // Physical first: Racks, then Servers, Models and Offerings.
    expect(rows.filter((row) => ['Racks', 'Servers', 'Models', 'Offerings'].includes(row!))).toEqual(rows.includes('Offerings') ? ['Racks', 'Servers', 'Models', 'Offerings'] : ['Racks', 'Servers', 'Models']);
    // Health is the head's pill alone, and the card has no Sale or Placed by row.
    for (const gone of ['Sale', 'Health', 'Placed by']) expect(rows).not.toContain(gone);
    expect(within(card).getByText('Status:')).toBeInTheDocument();
    expect(within(card).getByText('Power:')).toBeInTheDocument();
    expect(within(card).getByRole('link', { name: 'Elevations' })).toBeInTheDocument();
  }, 60_000);

  it('sorts, filters by status and searches the site cards from the address', async () => {
    const view = renderAt(`${BASE}?site=exc`);
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-card').map((card) => card.dataset.facility)).toEqual(['example-exc1']), { timeout: 5000 });
    expect(screen.getByRole('searchbox', { name: 'Search sites' })).toHaveValue('exc');
    // Most servers first; Unplaced stays last.
    await act(() => view.router.navigate(`${BASE}?sort=servers`));
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-card').at(-1)!.dataset.facility).toBe('-'), { timeout: 5000 });
    const sizes = screen.getAllByTestId('fleet-plugin-facility-card').slice(0, -1).map((card) => Number(card.querySelector('[data-row="Servers"] [data-count]')!.getAttribute('data-count')));
    expect(sizes).toEqual([...sizes].sort((a, b) => b - a));
    // Each status keeps only the cards whose status pill says it; together they cover every card.
    const pills: Record<string, RegExp> = { 'needs-action': /need action$/, ok: /^OK$/, unknown: /^Unknown$/ };
    let seen = 0;
    for (const [status, pill] of Object.entries(pills)) {
      await act(() => view.router.navigate(`${BASE}?status=${status}`));
      await waitFor(() => expect(screen.queryByTestId('fleet-plugin-facility-none') ?? screen.queryByTestId('fleet-plugin-facility-cards')).not.toBeNull(), { timeout: 5000 });
      const shown = screen.queryAllByTestId('fleet-plugin-facility-health').map((p) => p.textContent ?? '');
      for (const text of shown) expect(text).toMatch(pill);
      seen += shown.length;
      // The pill's tooltip keeps the old Health row's counts; a Needs action pill opens exactly those servers.
      for (const detail of screen.queryAllByTestId('fleet-plugin-facility-health-detail')) {
        expect(detail.getAttribute('aria-description')).toMatch(status === 'needs-action' ? /\d+ Needs action/ : status === 'ok' ? /^\d+ OK$/ : /\d+ Unknown/);
        if (status === 'needs-action') expect(detail.getAttribute('href')).toMatch(/health=needs-action/);
      }
    }
    expect(seen).toBe(5);
    // The controls' parameters never open All servers.
    expect(screen.getByTestId('fleet-plugin-overview')).toBeInTheDocument();
  }, 60_000);

  it('lists capacity by site, model and offering in a table, every cell a link to its rows', async () => {
    const view = renderAt(`${BASE}?overview=table&by=model`);
    await waitFor(() => expect(within(screen.getByTestId('fleet-plugin-overview-capacity')).getAllByRole('row').length).toBeGreaterThan(3), { timeout: 5000 });
    const cells = [...screen.getByTestId('fleet-plugin-overview-capacity').querySelectorAll('a[data-count]')].map((a) => ({ href: a.getAttribute('href')!, count: Number(a.getAttribute('data-count')) }));
    expect(cells.length).toBeGreaterThan(10);
    for (const { href, count } of cells.slice(0, 12)) {
      await act(() => view.router.navigate(href));
      await waitFor(() => expect(total(), href).toBe(count), { timeout: 5000 });
    }
  }, 120_000);

  it('gives a facility with no servers a card only in a spare slot of the last row, before Unplaced', async () => {
    const base = fetcher.getMockImplementation()!;
    const empty = (name: string, code: string) => ({ kind: 'Facility', metadata: { name, namespace: 'default' }, spec: { displayName: `Empty ${code}`, identifiers: [{ provider: 'example-colo', type: 'PremisesCode', value: code }] } });
    fetcher.mockImplementation(async (input, init) => {
      if (!String(input).includes('/facilities?')) return base(input, init);
      const { data } = await (await base(input, init)).json();
      return Response.json({ data: { items: [...data.items, empty('example-zz9', 'ZZ9'), empty('example-aa0', 'AA0')] } });
    });
    const view = renderAt(BASE);
    // Five cards leave one slot in the second row of three: the first empty facility by code takes it.
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-card').map((card) => card.dataset.facility)).toEqual(['example-exa1', 'example-exb1', 'example-exb2', 'example-exc1', 'example-aa0', '-']), { timeout: 5000 });
    const card = screen.getAllByTestId('fleet-plugin-facility-card').find((c) => c.dataset.facility === 'example-aa0')!;
    expect(card).toHaveAttribute('data-empty', 'true');
    // No status, no links to an empty list.
    expect(within(card).queryByTestId('fleet-plugin-facility-health')).toBeNull();
    expect(within(card).queryAllByTestId('fleet-plugin-overview-number')).toHaveLength(0);
    expect(within(card).queryByRole('link', { name: 'All servers' })).toBeNull();
    // A status filter leaves empty facilities out; a search can still find one.
    await act(() => view.router.navigate(`${BASE}?status=unknown`));
    await waitFor(() => expect(screen.queryAllByTestId('fleet-plugin-facility-card').filter((c) => c.dataset.empty)).toHaveLength(0));
    await act(() => view.router.navigate(`${BASE}?site=zz9`));
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-card').map((c) => c.dataset.facility)).toEqual(['example-zz9']));
  }, 60_000);

  it('never reads as a wall of Unknown without summaries: stages come from records, and the status pill says why', async () => {
    const base = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => (String(input).includes('/serverstatuses?') ? Response.json({ error: 'not found' }, { status: 404 }) : base(input, init)));
    renderAt(BASE);
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-card')).toHaveLength(5), { timeout: 5000 });
    // Stages the records prove (Offered, In use…) on the cards' Servers rows, never only Unknown.
    const stageChips = () => [...screen.getByTestId('fleet-plugin-facility-cards').querySelectorAll('[data-row="Servers"] [data-testid="fleet-plugin-count-chip"]')].map((c) => c.getAttribute('data-key'));
    await waitFor(() => expect(stageChips()).toContain('in-use'), { timeout: 5000 });
    expect(stageChips()).toContain('offered');
    // The caveat is in each card's status pill tooltip, not page text.
    expect(screen.queryByTestId('fleet-plugin-overview-from-records')).toBeNull();
    const details = screen.getAllByTestId('fleet-plugin-facility-health-detail');
    expect(details).toHaveLength(5);
    for (const detail of details) expect(detail.getAttribute('aria-description')).toMatch(/\d+ Unknown\. .*no current Fleet summary, so the stage comes from records/);
    // Health counted from servers whose health is unknown reads Unknown, never OK.
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-facility-health').map((pill) => pill.textContent)).toEqual(Array(5).fill('Unknown')), { timeout: 5000 });
  }, 60_000);
});
