import CapacityList from './capacity-list';
import * as api from '../lib/api';
import * as serverStatus from '../lib/server-status';
import { fixtureServerStatuses } from '../lib/server-status-fixtures';
import { summary } from '../test/server-status';
import { ApiError } from '../lib/api';
import { FIXTURE_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from '../lib/fixtures';
import { PUBLICATION_WAIT, deliveredName } from '../lib/reserved-machine';
import { ALLOCATIONS_READ } from '../components/reserve-capacity-dialog';
import { toMachineCapacity, toMachineOffering, toMachineProfile } from '../types';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { createMemoryRouter, MemoryRouter, Outlet, Route, RouterProvider, Routes } from 'react-router';
import { SEARCH_DELAY_MS } from '../lib/use-search-draft';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { readFileSync } from 'node:fs';
import { chooseValue, openSelect, selectOptions } from '../test/field-select';
import { INSTALL_SETTINGS_WORDS, RESERVE_WORDS, SALE_WORDS, SERVER_PAGE } from '../../../shared/wording';

/** The release choice's switch: on takes the server back when the reservation ends. */
const TAKE_BACK_SWITCH = 'Take the server back when the reservation ends';

// Whether the staff user may change sale settings: allowed unless a test says otherwise.
const salePermission = vi.hoisted(() => ({ blocked: undefined as string | undefined }));
vi.mock('../components/sale-dialog', async () => ({
  ...(await vi.importActual<typeof import('../components/sale-dialog')>('../components/sale-dialog')),
  useSalePermission: () => salePermission.blocked,
  useSalePermissions: () => salePermission.blocked,
}));

// Whether they may qualify servers: allowed. Its own tests are in qualify-dialog.test.tsx.
vi.mock('../lib/commissioning', async () => ({
  ...(await vi.importActual<typeof import('../lib/commissioning')>('../lib/commissioning')),
  useQualifyDenied: () => undefined,
}));

// Whether they may change reservations: allowed unless a test says otherwise. The check itself is tested in reserve-permission.test.tsx.
const reservePermission = vi.hoisted(() => ({ blocked: undefined as string | undefined }));
vi.mock('../lib/reservation', async () => ({
  ...(await vi.importActual<typeof import('../lib/reservation')>('../lib/reservation')),
  useReserveDenied: () => reservePermission.blocked,
}));

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return { ...actual, useMachineCapacities: vi.fn(), useMachineProfiles: vi.fn(), useMachineOfferings: vi.fn(), useDeleteMachineCapacity: vi.fn() };
});

vi.mock('../lib/server-status', async () => {
  const actual = await vi.importActual<typeof serverStatus>('../lib/server-status');
  return { ...actual, useServerStatuses: vi.fn() };
});

const useCapacitiesMock = vi.mocked(api.useMachineCapacities);

/**
 * Fleet's summaries as the page reads them. Unless a test gives its own, a
 * listed server has the preview's summary, derived by the projector from the
 * same record, or a plain Offered and OK one when the test made the record up.
 */
let summaries: serverStatus.RawServerStatus[] | undefined;
let summariesError: unknown = null;
let listed: { name: string; namespace?: string; device?: string }[] = [];
function mockSummaries(data?: serverStatus.RawServerStatus[], error: unknown = null) {
  summaries = data;
  summariesError = error;
}
vi.mocked(serverStatus.useServerStatuses).mockImplementation(() => {
  if (summariesError) return { data: undefined, error: summariesError } as never;
  if (summaries) return { data: summaries, error: null } as never;
  const preview = fixtureServerStatuses();
  const found = (c: (typeof listed)[number]) => preview.find((s) => s.metadata.namespace === (c.namespace ?? '') && s.status?.machineCapacityRef?.name === c.name);
  return { data: listed.map((c) => found(c) ?? summary(c, { stage: 'Offered' })), error: null } as never;
});

const remove = vi.fn();

function mockDelete(hook: unknown, result: { error?: unknown } = {}) {
  vi.mocked(hook as () => unknown).mockReturnValue({
    mutateAsync: remove,
    reset: vi.fn(),
    error: null,
    isPending: false,
    ...result,
  } as never);
}

/** Opens a row's menu from the keyboard, as Enter on its trigger does. */
async function openMenu(name: string): Promise<HTMLElement> {
  const trigger = await screen.findByRole('button', { name: `Actions for ${name}` });
  fireEvent.keyDown(trigger, { key: 'Enter' });
  return screen.findByRole('menu');
}

/** Opens a row's menu and chooses one of its actions. */
async function rowAction(name: string, action: string) {
  const menu = await openMenu(name);
  fireEvent.click(within(menu).getByRole('menuitem', { name: new RegExp(`^${action.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`) }));
}

/** The actions a row's menu lists, a disabled one followed by "(disabled)"; the menu is closed again. */
async function menuActions(name: string): Promise<string[]> {
  const menu = await openMenu(name);
  // Put up for sale / Take off sale and Install settings lead every menu; their tests are in sale-dialog.test.tsx and below.
  const actions = within(menu).getAllByRole('menuitem').map((item) => `${item.firstElementChild?.textContent ?? ''}${item.getAttribute('aria-disabled') === 'true' ? ' (disabled)' : ''}`).filter((action) => !/^(Put up for sale|Take off sale|Install settings)…/.test(action));
  fireEvent.keyDown(menu, { key: 'Escape' });
  await waitFor(() => expect(screen.queryByRole('menu')).toBeNull());
  return actions;
}

async function confirmDelete(name: string, typed = name) {
  await rowAction(name, 'Delete…');
  const form = await screen.findByTestId('fleet-plugin-delete-form');
  fireEvent.change(form.querySelector('input[name="confirm"]') as HTMLInputElement, {
    target: { value: typed },
  });
  fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
  return form;
}


function mockResult(result: { data?: unknown; isLoading?: boolean; error?: unknown }) {
  listed = Array.isArray(result.data) ? (result.data as typeof listed) : [];
  useCapacitiesMock.mockReturnValue({
    data: undefined,
    isLoading: false,
    error: null,
    refetch: vi.fn(),
    ...result,
  } as never);
}

/** The All servers tab: Servers opens on Overview, so the list's tests ask for the list. */
function allServers(entry: string): string {
  const url = new URL(entry, 'http://host.invalid');
  if (!url.searchParams.has('tab')) url.searchParams.set('tab', 'all');
  return `${url.pathname}?${url.searchParams}`;
}

function renderPage(entry = '/plugins/metal-datumapis-com') {
  entry = allServers(entry);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const page = () => (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route path="/plugins/:slug" element={<CapacityList />} />
          <Route path="/plugins/:slug/servers" element={<CapacityList />} />
          <Route path="/plugins/:slug/operations" element={<CapacityList />} />
          <Route path="/plugins/:slug/inventory" element={<p>Inventory route</p>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
  const view = render(page());
  /** Renders the page again, so it shows the latest mockResult as a poll would. */
  return { ...view, reread: () => view.rerender(page()) };
}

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

function row(table: HTMLElement, name: string): HTMLElement {
  const tr = within(table).getByText(name).closest('tr');
  expect(tr).not.toBeNull();
  return tr as HTMLElement;
}

beforeEach(() => {
  mockSummaries();
  useCapacitiesMock.mockReset();
  remove.mockReset();
  mockDelete(api.useDeleteMachineCapacity);
  vi.mocked(api.useMachineProfiles).mockReturnValue({ data: [{ name: 'p' }], error: null } as never);
  vi.mocked(api.useMachineOfferings).mockReturnValue({ data: undefined, error: new ApiError(403, 'forbidden') } as never);
});

describe('CapacityList', () => {
  it('draws no visible page heading and no tab line on All servers', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    // The host's breadcrumb names the page; the heading stays for screen readers only.
    expect(screen.getByRole('heading', { level: 1, name: 'All servers' })).toHaveClass('sr-only');
    expect(screen.getByTestId('fleet-plugin-capacity-list').querySelector('.fleet-page-head')).toBeNull();
    expect(screen.queryByText(/Provider resources in/)).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-servers-head')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-servers-tabs')).toBeNull();
  });

  it('offers no Register server on the list in any state: a server is registered from its Device in Inventory', () => {
    for (const result of [{ data: [] }, { data: FIXTURE_CAPACITIES.map(toMachineCapacity) }, { isLoading: true }, { error: new ApiError(403, 'forbidden') }]) {
      mockResult(result);
      const view = renderPage();
      expect(screen.queryByRole('button', { name: 'Register server' })).toBeNull();
      view.unmount();
    }
  });

  it('draws no More menu: the host rail is the navigation; the only tabs are the built-in views', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    expect(screen.getAllByRole('tablist').map((list) => list.getAttribute('aria-label'))).toEqual(['Server views']);
    expect(screen.queryByTestId('fleet-plugin-more')).toBeNull();
  });

  it('searches and filters by facets and by the links other pages make, keeping the filters in the address', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).getAllByRole('row')).toHaveLength(18);
    // Search applies after the typing pause.
    fireEvent.change(screen.getByRole('searchbox', { name: 'Search servers' }), { target: { value: 'edge1' } });
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(4));
    fireEvent.change(screen.getByRole('searchbox', { name: 'Search servers' }), { target: { value: '' } });
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(18));
    chooseFacet('health', 'Needs action');
    expect(within(table).getAllByRole('row')).toHaveLength(5);
    // The Stage facet counts against the Health filter.
    expect(facetOptions('stage').map((o) => [o.value, o.count])).toEqual([['reachable', 1], ['qualified', 2], ['in-use', 1]]);
    chooseFacet('stage', 'Qualified');
    expect(within(table).getAllByRole('row')).toHaveLength(3);
    expect(within(table).getByText('central1-baremetal-05')).toBeInTheDocument();
    expect(within(table).getByText('central1-baremetal-13')).toBeInTheDocument();
    chooseFacet('stage', 'All');
    chooseFacet('health', 'All');
    chooseFacet('offering', 'edge-metal');
    expect(within(table).getAllByRole('row')).toHaveLength(4);
    // Clear filters beside the search, outside the Filter panel.
    fireEvent.click(within(screen.getByTestId('fleet-plugin-capacity-filter')).getByRole('button', { name: 'Clear filters' }));
    expect(within(table).getAllByRole('row')).toHaveLength(18);
  });

  it('puts the stage totals under the breadcrumb and every filter in one Filter panel beside the search', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const page = screen.getByTestId('fleet-plugin-capacity-list');
    const totals = screen.getByTestId('fleet-plugin-server-stage-totals');
    const button = screen.getByTestId('fleet-plugin-filter-button');
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    const follows = (a: Element, b: Element) => !!(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);
    // The totals line is the page's first visible element, as the overview's totals sit.
    expect(page.children[1]).toBe(totals);
    // One Filter button right after the search box, above a full-width table; no sidebar.
    expect(follows(screen.getByRole('searchbox', { name: 'Search servers' }), button)).toBe(true);
    expect(follows(button, table)).toBe(true);
    expect(screen.queryByRole('complementary')).toBeNull();
    expect(button).toHaveAccessibleName('Filter');
    // Its panel holds one labelled dropdown per facet that has options.
    openFilters();
    const panel = screen.getByRole('dialog', { name: 'Filter servers' });
    expect(within(panel).getAllByRole('button').flatMap((button) => (button.dataset.facet ? [button.dataset.facet] : []))).toEqual(['stage', 'health', 'reason', 'capacity', 'facility', 'rack', 'hardware', 'model', 'offering', 'held', 'customer', 'operation']);
    expect(within(panel).getByRole('button', { name: 'Clear filters' })).toBeDisabled();
    // The button says how many filters apply.
    chooseFacet('health', 'Needs action');
    expect(screen.getByTestId('fleet-plugin-filter-button')).toHaveAccessibleName('Filter, 1 active');
    expect(within(table).getAllByRole('row')).toHaveLength(5);
    // The panel's Clear filters clears the panel's fields and leaves the search.
    fireEvent.change(screen.getByRole('searchbox', { name: 'Search servers' }), { target: { value: 'central1' } });
    fireEvent.keyDown(screen.getByRole('searchbox', { name: 'Search servers' }), { key: 'Enter' });
    expect(within(table).getAllByRole('row')).toHaveLength(5);
    openFilters();
    fireEvent.click(within(screen.getByRole('dialog', { name: 'Filter servers' })).getByRole('button', { name: 'Clear filters' }));
    expect(screen.getByTestId('fleet-plugin-filter-button')).toHaveAccessibleName('Filter');
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toHaveValue('central1');
    expect(within(table).getAllByRole('row')).toHaveLength(15);
  });

  it('chooses several options of one facet, OR\'d, and counts the facet once', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage('/plugins/metal-datumapis-com?tab=all&stage=qualified&stage=reachable');
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).getAllByRole('row')).toHaveLength(6);
    expect(screen.getByTestId('fleet-plugin-filter-button')).toHaveAccessibleName('Filter, 1 active');
    // Both options show as chosen; turning one off leaves the other.
    expect(within(facet('stage')).getAllByRole('button', { name: /^Remove / }).map((b) => b.getAttribute('aria-label'))).toEqual(['Remove Reachable (2)', 'Remove Qualified (3)']);
    chooseFacet('stage', 'Reachable');
    expect(within(table).getAllByRole('row')).toHaveLength(4);
    // Two options of one facet are OR'd.
    chooseFacet('stage', 'In use');
    expect(within(table).getAllByRole('row')).toHaveLength(8);
  });

  it('keeps a project link from another page, matching its reservations when allocations are unreadable', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage('/plugins/metal-datumapis-com?project=example-project-bravo');
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).getAllByRole('row')).toHaveLength(3);
    expect(within(table).getByText('central1-baremetal-04')).toBeInTheDocument();
    expect(within(table).getByText('central1-baremetal-09')).toBeInTheDocument();
  });

  it('shows the loading state while fetching', () => {
    mockResult({ isLoading: true });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-loading')).toBeInTheDocument();
  });

  it('shows the restricted state on a 403', () => {
    mockResult({ error: new ApiError(403, 'forbidden') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-restricted')).toBeInTheDocument();
  });

  it('shows a retryable error on other failures', () => {
    mockResult({ error: new ApiError(500, 'boom') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-error')).toBeInTheDocument();
  });

  it('shows one line when no server is registered yet, and no Register server on the list', async () => {
    // No sale record and no server Device: the empty line waits for the Device list.
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ data: { items: [] } })));
    mockResult({ data: [] });
    renderPage();
    const empty = await screen.findByTestId('fleet-plugin-capacity-empty');
    vi.unstubAllGlobals();
    expect(empty.tagName).toBe('P');
    expect(empty).toHaveTextContent(/^No servers registered yet$/);
    expect(screen.getByTestId('fleet-plugin-capacity-list').querySelector('img')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Register server' })).toBeNull();
  });

  it('lists the fixture capacity with Fleet\'s summary of each: stage, health, reason and next step', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).queryByText('Namespace')).toBeNull();
    expect(within(table).queryByText('fleet-provider')).toBeNull();
    // The Device names the row, so it has no column of its own; allocation policy reads in the summary, not a column.
    // Server, Stage and Health lead: on a phone they fill the screen and the rest scroll; the row menu sits in the name cell.
    // The servers are in more than one Location (one in none) and no facility is known, so Location is a column.
    expect(within(table).getAllByRole('columnheader').map((th) => th.textContent)).toEqual(['', 'Server', 'Stage', 'Health', 'Where', 'Hardware', 'Operation', 'CustomerProject', 'Offering', 'Location', 'Next step']);
    expect(table).toHaveClass('fleet-phone-columns');
    const project = within(table).getAllByRole('columnheader')[7];
    expect(project.querySelector('.fleet-wide-only')).toHaveTextContent(/^Customer$/);
    expect(project.querySelector('.fleet-phone-only')).toHaveTextContent(/^Project$/);
    expect(within(table).queryByText('Enabled')).toBeNull();

    // The words are the projector's own (summaries.json, derived from these records), shown as written.
    const stage = (name: string) => within(row(table, name)).getByTestId('fleet-plugin-capacity-stage');
    const health = (name: string) => within(row(table, name)).getByTestId('fleet-plugin-capacity-state');
    const read = (name: string) => [stage(name).textContent, health(name).getAttribute('aria-label')];
    expect(read('central1-baremetal-01')).toEqual(['Offered', 'OK: Free for any project with an offering for its pool.']);
    expect(health('central1-baremetal-01')).toHaveAttribute('data-tone', 'positive');
    expect(read('central1-baremetal-02')).toEqual(['In use', 'OK: Used by app-01 in example-project-bravo.']);
    expect(health('central1-baremetal-02')).toHaveAttribute('data-tone', 'neutral');
    expect(read('central1-baremetal-03')).toEqual(['Reachable', 'Unknown: Fleet has not checked this server yet.']);
    expect(read('central1-baremetal-04')).toEqual(['Offered', 'OK: Only example-project-bravo can use this server.']);
    expect(health('central1-baremetal-04')).toHaveAttribute('data-tone', 'neutral');
    expect(read('central1-baremetal-05')).toEqual(['Qualified', 'Needs action: The last hardware read was 3 d ago; Fleet needs one from the last 2 h. Next: Retry discovery']);
    expect(health('central1-baremetal-05')).toHaveAttribute('data-tone', 'attention');
    expect(read('central1-baremetal-06')).toEqual(['Reachable', 'Needs action: The server has not been qualified. Next: Qualify the server']);
    expect(read('central1-baremetal-07')).toEqual(['Qualified', 'OK: The server is not for sale. Next: Put up for sale']);
    expect(read('central1-baremetal-08')).toEqual(['Releasing', 'OK: Released by example-project-alpha after old-01 was deleted.']);
    expect(read('central1-baremetal-13')).toEqual(['Qualified', 'Needs action: It has no Location, so no Machine can be given it. Next: Set its Location']);
    expect(within(row(table, 'central1-baremetal-14')).getByText('example-location-2')).toBeInTheDocument();
    expect(within(row(table, 'central1-baremetal-03')).getAllByText('—').length).toBeGreaterThan(0); // nothing observed
    expect(within(table).queryByText(/Prepared|Healthy (True|False)/)).toBeNull();
  });

  it('reads a server Unknown when its summary is missing, old or unreadable, never as it last was', () => {
    const now = Date.now();
    const capacities = FIXTURE_CAPACITIES.slice(0, 2).map(toMachineCapacity);
    mockResult({ data: capacities });
    mockSummaries([summary({ ...capacities[0], device: capacities[0].device }, { stage: 'Offered' }, now - 10 * 60_000)]);
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    const health = (name: string) => within(row(table, name)).getByTestId('fleet-plugin-capacity-state');
    expect(health('central1-baremetal-01')).toHaveAttribute('aria-label', 'Unknown: Fleet last summarised this server 10 min ago, so its state now is not known.');
    expect(within(row(table, 'central1-baremetal-01')).getByTestId('fleet-plugin-capacity-stage')).toHaveTextContent('Offered');
    expect(health('central1-baremetal-02')).toHaveAttribute('aria-label', 'Unknown: Fleet has not written a summary for this server yet.');
    // With no summary, the stage is the one its records imply, and says so; health stays Unknown.
    expect(within(row(table, 'central1-baremetal-02')).getByText(SERVER_PAGE.records.hint)).toBeInTheDocument();
  });

  it('turns a summary Unknown once it ages, even when the polled data does not change', () => {
    vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] });
    try {
      const capacities = FIXTURE_CAPACITIES.slice(0, 1).map(toMachineCapacity);
      mockResult({ data: capacities });
      mockSummaries([summary(capacities[0], { stage: 'Offered', summary: 'Free for any project with an offering for its pool.' })]);
      renderPage();
      const health = () => within(row(screen.getByTestId('fleet-plugin-capacity-table'), 'central1-baremetal-01')).getByTestId('fleet-plugin-capacity-state');
      expect(health()).toHaveTextContent('OK');
      act(() => { vi.advanceTimersByTime(3 * 60_000); });
      expect(health()).toHaveAttribute('aria-label', 'Unknown: Fleet last summarised this server 3 min ago, so its state now is not known.');
    } finally {
      vi.useRealTimers();
    }
  });

  it('reads every server Unknown when the summaries cannot be read, and offers no Reserve', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.slice(0, 1).map(toMachineCapacity) });
    mockSummaries(undefined, new ApiError(403, 'forbidden'));
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(row(table, 'central1-baremetal-01')).getByTestId('fleet-plugin-capacity-state')).toHaveAttribute('aria-label', 'Unknown: Fleet’s server summaries could not be read.');
    expect(await menuActions('central1-baremetal-01')).toContain('Reserve… (disabled)');
  });

  it('speaks of Servers, Projects and Pools in its own text, never capacity or Bound', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    // "Capacity" is the staff word for a count of servers (proposal §2): the facet that counts Free, Reserved, In use and Not ready, named in the Filter panel. A server is never "capacity".
    // Each facet's labels and options too, read from the Filter panel; the Capacity facet's label is the staff word.
    openFilters();
    const keys = screen.getAllByRole('button').flatMap((button) => (button.dataset.facet ? [button.dataset.facet] : []));
    const options = keys.map((key) => facetOptions(key).map((o) => o.text).join(' ')).join(' ');
    const panel = (screen.getByRole('dialog', { name: 'Filter servers' }).textContent ?? '').replace(/^(.*?)Capacity/, '$1');
    const text = `${screen.getByTestId('fleet-plugin-capacity-list').textContent ?? ''} ${options} ${panel}`;
    expect(text).not.toMatch(/\bBound\b|capacity|Class\b/i);
  });

  it('never colours a server in use or unknown as a warning, and never reads unknown as available', () => {
    const base = toMachineCapacity(FIXTURE_CAPACITIES[0]);
    const capacities = [{ ...base, name: 'busy' }, { ...base, name: 'sick' }, { ...base, name: 'unreported' }];
    mockResult({ data: capacities });
    mockSummaries([
      summary(capacities[0], { stage: 'InUse', heldBy: { type: 'Customer' } }),
      summary(capacities[1], { stage: 'Qualified', health: 'NeedsAction', summary: 'Its serial number, system UUID or management key no longer matches what qualification recorded.' }),
      summary(capacities[2], { stage: 'Reachable', health: 'Unknown', summary: 'Fleet has not finished checking this server.' }),
    ].map((s) => ({ ...s, metadata: { ...s.metadata, namespace: base.namespace } })));
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(row(table, 'busy')).getByTestId('fleet-plugin-capacity-state')).toHaveAttribute('data-tone', 'neutral');
    expect(within(row(table, 'sick')).getByTestId('fleet-plugin-capacity-state')).toHaveAttribute('data-tone', 'attention');
    expect(within(row(table, 'unreported')).getByTestId('fleet-plugin-capacity-state')).toHaveAttribute('data-tone', 'neutral');
    expect(within(row(table, 'unreported')).getByTestId('fleet-plugin-capacity-state')).not.toHaveAttribute('data-tone', 'positive');
  });

  it('opens a state by click or keyboard, with its reason, next step and the reason codes as Fleet wrote them', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const trigger = within(row(screen.getByTestId('fleet-plugin-capacity-table'), 'central1-baremetal-05')).getByTestId('fleet-plugin-capacity-state');
    expect(trigger.tagName).toBe('BUTTON');
    expect(trigger).not.toHaveAttribute('title');
    fireEvent.click(trigger);
    const popover = await screen.findByTestId('fleet-plugin-capacity-state-popover');
    expect(popover).toHaveTextContent('The last hardware read was 3 d ago; Fleet needs one from the last 2 h.');
    expect(popover).toHaveTextContent('Next: Retry discovery');
    expect(within(popover).getByRole('list', { name: 'As Fleet reports it' })).toHaveTextContent('DiscoveryStale');
  });

  it('links the name of capacity in the inventory namespace to its Device record', () => {
    const base = toMachineCapacity(FIXTURE_CAPACITIES[0]);
    mockResult({ data: [base, { ...base, name: 'device-uid-1', namespace: 'default', device: 'server-a' }, { ...base, name: 'unbacked', device: undefined }] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(row(table, 'device-uid-1')).getByRole('link', { name: 'device-uid-1' })).toHaveAttribute('href', '/plugins/metal-datumapis-com/inventory?kind=Device&record=server-a&namespace=default');
    // Inventory holds only the default namespace, so other capacity is named, not linked.
    expect(within(row(table, 'central1-baremetal-01')).queryByRole('link')).toBeNull();
    expect(within(row(table, 'unbacked')).queryByRole('link')).toBeNull();
  });

  it('filters to the pool an offering links to', () => {
    const base = toMachineCapacity(FIXTURE_CAPACITIES[0]);
    mockResult({ data: [...FIXTURE_CAPACITIES.slice(0, 3).map(toMachineCapacity), { ...base, name: 'other-pool', pool: 'edge-metal' }, { ...base, name: 'other-namespace', namespace: 'default' }] });
    renderPage('/plugins/metal-datumapis-com?namespace=fleet-provider&pool=central-metal');
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).getAllByRole('row')).toHaveLength(4);
    expect(within(table).queryByText('other-pool')).toBeNull();
    expect(within(table).queryByText('other-namespace')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }));
    expect(within(screen.getByTestId('fleet-plugin-capacity-table')).getAllByRole('row')).toHaveLength(6);
  });

  it('says a filtered namespace is empty rather than that no capacity exists, and filters that match nothing say so', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    const { unmount } = renderPage('/plugins/metal-datumapis-com?namespace=missing&pool=central-metal');
    expect(screen.getByTestId('fleet-plugin-capacity-empty')).toHaveTextContent('No servers in this pool');
    unmount();
    renderPage('/plugins/metal-datumapis-com?pool=missing');
    expect(screen.getByTestId('fleet-plugin-capacity-table')).toHaveTextContent('Nothing matches these filters.');
  });

  it('leads each row menu with Put up for sale or Take off sale, disabled with the reason when the role cannot patch', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const sale = async (name: string) => within(await openMenu(name)).getAllByRole('menuitem')[0];
    const allowed = await sale('central1-baremetal-03');
    expect(allowed).toHaveTextContent(/^(Put up for sale|Take off sale)…$/);
    expect(allowed).not.toHaveAttribute('aria-disabled', 'true');
    fireEvent.click(allowed);
    expect(await screen.findByTestId('fleet-plugin-sale-dialog')).toBeInTheDocument();
  });

  it('disables Put up for sale or Take off sale with the reason when the role cannot patch sale records', async () => {
    salePermission.blocked = SALE_WORDS.denied;
    try {
      mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
      renderPage();
      const [entry] = within(await openMenu('central1-baremetal-03')).getAllByRole('menuitem');
      expect(entry).toHaveAttribute('aria-disabled', 'true');
      expect(entry).toHaveTextContent(SALE_WORDS.denied);
    } finally {
      salePermission.blocked = undefined;
    }
  });

  it('lists the reservation actions disabled with the reason when the staff user may not reserve, and leaves the others as they are', async () => {
    reservePermission.blocked = RESERVE_WORDS.permission.denied;
    try {
      mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
      renderPage();
      const menu = within(await openMenu('central1-baremetal-03'));
      const entry = menu.getByRole('menuitem', { name: /^(Reserve|Edit reservation)…/ });
      expect(entry).toHaveAttribute('aria-disabled', 'true');
      expect(entry).toHaveTextContent(RESERVE_WORDS.permission.denied);
      expect(menu.getByRole('menuitem', { name: /^(Put up for sale|Take off sale)…/ })).not.toHaveTextContent(RESERVE_WORDS.permission.denied);
    } finally {
      reservePermission.blocked = undefined;
    }
  });

  it('deletes capacity once its name is typed, says what deleting does, and says it is done', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    remove.mockImplementation((_, options?: { onSuccess?: () => void }) => options?.onSuccess?.());
    renderPage();
    await rowAction('central1-baremetal-03', 'Delete…');
    expect(await screen.findByRole('dialog')).toHaveTextContent('The server stops being sellable; its Device stays in inventory.');
    fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' });
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const form = await confirmDelete('central1-baremetal-03');
    await waitFor(() => expect(remove).toHaveBeenCalled());
    expect(remove.mock.calls[0][0]).toMatchObject({
      name: 'central1-baremetal-03',
      namespace: 'fleet-provider',
    });
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Deleted the registration for central1-baremetal-03.');
    void form;
  });

  it('does not delete when the typed name is wrong', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const form = await confirmDelete('central1-baremetal-03', 'central1-baremetal-0');
    expect(await within(form).findByText('Type central1-baremetal-03 to confirm.')).toBeInTheDocument();
    expect(remove).not.toHaveBeenCalled();
  });

  it('offers no deletion of retained registrations, and shows no marker for it', async () => {
    mockResult({ data: [{ ...toMachineCapacity(FIXTURE_CAPACITIES[0]), registrationProtected: true }] });
    renderPage();
    expect(screen.queryByText('Retained registration')).toBeNull();
    expect(await menuActions(FIXTURE_CAPACITIES[0].metadata.name)).toEqual(['Reserve…']);
  });

  it('lists Reserve only for an available server, Edit and Release for any reserved one, and Delete disabled while in use', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    expect(await menuActions('central1-baremetal-01')).toEqual(['Reserve…', 'Delete…']);
    expect(await menuActions('central1-baremetal-02')).toEqual(['Reserve… (disabled)', 'Delete… (disabled)']);
    expect(await menuActions('central1-baremetal-04')).toEqual(['Edit reservation…', 'Release reservation…', 'Delete…']);
    expect(await menuActions('central1-baremetal-05')).toEqual(['Reserve… (disabled)', 'Delete…']);
    expect(await menuActions('central1-baremetal-07')).toEqual(['Reserve… (disabled)', 'Delete…']);
    expect(await menuActions('central1-baremetal-08')).toEqual(['Reserve… (disabled)', 'Delete… (disabled)']);
    // A reservation a Machine runs on can still be edited or released: the dialog says what happens to the Machine.
    expect(await menuActions('central1-baremetal-09')).toEqual(['Edit reservation…', 'Release reservation…', 'Delete… (disabled)']);
    // The menu holds every write, so no Reserve or Delete sits beside the row's reads.
    expect(screen.queryByRole('button', { name: /^(Reserve|Delete) / })).toBeNull();
  });

  it('shows why a menu action is disabled under it, and does nothing when it is chosen', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const trigger = await screen.findByRole('button', { name: 'Actions for central1-baremetal-02' });
    expect(trigger).toHaveAttribute('aria-haspopup', 'menu');
    const menu = await openMenu('central1-baremetal-02');
    const del = within(menu).getByRole('menuitem', { name: /^Delete…/ });
    // Only the clause that blocks it, not the whole state reason.
    expect(del).toHaveTextContent(/^Delete…A Machine uses it$/);
    fireEvent.click(del);
    expect(screen.queryByTestId('fleet-plugin-delete-form')).toBeNull();
    expect(remove).not.toHaveBeenCalled();
  });

  it('shows a failed delete in the dialog', async () => {
    mockDelete(api.useDeleteMachineCapacity, { error: new ApiError(403, 'machinecapacities "x" is forbidden') });
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    await rowAction('central1-baremetal-03', 'Delete…');
    const form = await screen.findByTestId('fleet-plugin-delete-form');
    expect(within(form).getByText('Permission denied (403)')).toBeInTheDocument();
    expect(within(form).queryByText(/is forbidden/)).toBeNull();
  });

  it('stays open and says to look again when the record changed since it was opened', async () => {
    mockDelete(api.useDeleteMachineCapacity, { error: new ApiError(409, 'the object has been modified') });
    remove.mockRejectedValue(new ApiError(409, 'the object has been modified'));
    const rows = (uid: string, resourceVersion: string) => FIXTURE_CAPACITIES.map((raw) => toMachineCapacity({ ...raw, metadata: { ...raw.metadata, uid, resourceVersion } }));
    mockResult({ data: rows('uid-a', '7') });
    const { reread } = renderPage();
    await rowAction('central1-baremetal-03', 'Delete…');
    const form = await screen.findByTestId('fleet-plugin-delete-form');
    // Recreated under the same name, and read by the list's poll, while the dialog is open.
    mockResult({ data: rows('uid-b', '9') });
    reread();
    expect(useCapacitiesMock.mock.results.at(-1)?.value.data[0]).toMatchObject({ uid: 'uid-b', resourceVersion: '9' });
    fireEvent.change(form.querySelector('input[name="confirm"]') as HTMLInputElement, { target: { value: 'central1-baremetal-03' } });
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(remove).toHaveBeenCalled());
    expect(remove.mock.calls[0][0]).toMatchObject({ name: 'central1-baremetal-03', uid: 'uid-a', resourceVersion: '7' });
    await new Promise((resolve) => setTimeout(resolve, 100));
    expect(within(form).getByText(/^This record changed since this list was read, so nothing was deleted\./)).toBeVisible();
    expect(screen.getByRole('dialog')).toContainElement(form);
  });
});

describe('CapacityList names', () => {
  // Synthetic records: registered capacity named from an importer's slot, an
  // importer-named Device with a display name, and a project in an organization.
  const UID = '0a1b2c3d-0000-4000-8000-000000000001';
  const CAPACITY = 'importer-slot-0123456789abcdef0001';
  const DEVICE = 'importer-0123456789abcdef0123';
  const PROJECT = 'project-abc12';
  /** A second consumer project a reservation can move to. */
  const NEXT = 'project-next34';
  /** The nth name Deliver a machine tries for the server in a project. */
  const delivered = (project = PROJECT, n = 0) => deliveredName({ namespace: 'default', name: CAPACITY }, project, n);
  const base = toMachineCapacity(FIXTURE_CAPACITIES[0]);
  const registered = { ...base, name: CAPACITY, namespace: 'default', device: DEVICE, deviceUID: UID, reservedFor: PROJECT };
  const filler = Array.from({ length: 10 }, (_, i) => ({ ...base, name: `example-capacity-${i}` }));
  const fetcher = vi.fn<typeof fetch>();

  const allocation = {
    metadata: { name: 'allocation-1', labels: { 'fleet.datumapis.com/device-uid': UID } },
    spec: { consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, deviceRef: { name: DEVICE }, machineRef: { namespace: 'default', name: 'example-db' }, machineCapacityRef: { namespace: 'default', name: CAPACITY } },
    status: { phase: 'Active' },
  };

  /** The server hardware model the unsold server below names. */
  const SERVER_MODEL = { kind: 'DeviceType', metadata: { name: 'example-2u', namespace: 'default' }, spec: { displayName: 'Example 2U', manufacturerRef: { name: 'example-vendor' }, model: 'example-2u', class: 'server' } };
  const deviceRecord = (name: string, uid: string) => ({ metadata: { name, namespace: 'default', uid }, spec: { displayName: 'Example server 01', claimRef: { name: 'plan' }, identity: { model: 'example' } } });

  /** The capacity as the dialog reads it again: a raw record at a version. */
  const live = (reservedFor?: string, resourceVersion = '7') => ({
    ...FIXTURE_CAPACITIES[0],
    metadata: { ...FIXTURE_CAPACITIES[0].metadata, name: CAPACITY, namespace: 'default', resourceVersion, annotations: { 'fleet.datumapis.com/registration-device-uid': UID } },
    spec: { ...FIXTURE_CAPACITIES[0].spec, deviceRef: { name: DEVICE }, ...(reservedFor && { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: reservedFor } }) },
  });

  function respond({ models = [SERVER_MODEL], devices = 'ok', allocations = [], extraDevices = [], assignments, current = live(), patch, create, offering = publishedOffering(), machines = [], locations = [location('example-location')], providerLocations = [location('example-location')], machine }: { models?: unknown[] | 'denied'; devices?: 'ok' | 'denied'; allocations?: unknown[]; extraDevices?: unknown[]; assignments?: unknown[]; current?: unknown; patch?: () => Response; create?: () => Response; offering?: unknown; machines?: unknown[]; locations?: unknown[]; providerLocations?: unknown[]; machine?: () => Response } = {}) {
    // The reservation the last accepted write set: a project, null once released, undefined while none was written.
    let written: string | null | undefined;
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      const data = (body: unknown) => Response.json({ data: body });
      if (init?.method === 'POST' && /\/machines$/.test(url)) return machine ? machine() : data(JSON.parse(String(init.body)));
      if (init?.method === 'POST') return create ? create() : data(JSON.parse(String(init.body)));
      if (init?.method === 'PATCH' && url.includes('/machineofferings/')) return data({});
      if (init?.method === 'PATCH') {
        const answer = patch ? patch() : data({});
        const spec = JSON.parse(String(init.body)).spec;
        if (answer.ok && 'reservedFor' in spec) written = spec.reservedFor?.name ?? null;
        return answer;
      }
      if (/\/machineofferings\/[^/?]+$/.test(url)) return offering ? data(offering) : Response.json({ error: 'not found' }, { status: 404 });
      if (/\/machinecapacities\/[^/?]+$/.test(url)) return data(current);
      // The servers as the Machine step reads them: as the last reservation write left them.
      if (url.includes('/machinecapacities?')) return data({ items: [written === undefined ? current : live(written ?? undefined)] });
      // Both consumer projects read alike; the Machines given are the first project's, the second has none.
      for (const project of [PROJECT, NEXT]) {
        if (url.includes(`/projects/${project}/control-plane/apis/metal.datumapis.com/v1alpha1/machines?`)) return data({ items: project === PROJECT ? machines : [] });
        if (url.includes(`/projects/${project}/control-plane/apis/locations.miloapis.com/v1alpha1/locations?`)) return data({ items: locations });
      }
      if (url.includes('/projects/datum-cloud/control-plane/apis/locations.miloapis.com/v1alpha1/locations?')) return data({ items: providerLocations });
      if (url.includes('/devicetypes?')) return models === 'denied' ? Response.json({ error: 'forbidden' }, { status: 403 }) : data({ items: models });
      if (url.includes('/devices?')) {
        if (devices === 'denied') return Response.json({ error: 'forbidden' }, { status: 403 });
        return data({ items: [deviceRecord(DEVICE, UID), ...extraDevices] });
      }
      if (url.includes('/machineallocations?')) return data({ items: allocations });
      if (assignments && url.includes('/machineofferingassignments?')) return data({ items: assignments });
      if (url.includes('/serviceconsumers?')) {
        return data({ items: [PROJECT, NEXT].map((project) => ({ metadata: { name: `consumer-${project}`, generation: 1 }, spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: project } }, status: { phase: 'Active', observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 1 }, { type: 'Suspended', status: 'False', observedGeneration: 1 }] } })) });
      }
      if (url.endsWith(`/projects/${PROJECT}`)) return data({ metadata: { name: PROJECT, annotations: { 'kubernetes.io/display-name': 'Edge' } }, spec: { ownerRef: { kind: 'Organization', name: 'org-1' } } });
      if (url.endsWith(`/projects/${NEXT}`)) return data({ metadata: { name: NEXT, annotations: { 'kubernetes.io/display-name': 'Next' } }, spec: { ownerRef: { kind: 'Organization', name: 'org-1' } } });
      if (url.endsWith('/organizations/org-1')) return data({ metadata: { name: 'org-1', annotations: { 'kubernetes.io/display-name': 'Example Org' } } });
      return Response.json({ error: 'not found' }, { status: 404 });
    });
  }

  /** The provider's one profile, which the fixture hardware (24 cores, 128Gi) fits. */
  const PROFILES = fixtureProfiles.list().map(toMachineProfile);
  /** The reserved-only offering Reserve creates for the registered server's pool. */
  const RESERVED = 'central-metal-reserved';
  const reservedOffering = (overrides: Partial<ReturnType<typeof toMachineOffering>> = {}) => ({
    ...toMachineOffering({ metadata: { name: RESERVED, resourceVersion: '3' }, spec: { profilePolicy: { allowedProfiles: [{ name: PROFILES[0].name }] }, capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } }, reservedOnly: true } } }),
    ...overrides,
  });
  // A permission review is a POST that writes nothing.
  const writes = (method: string) => fetcher.mock.calls.filter(([url, init]) => init?.method === method && !String(url).includes('selfsubjectaccessreviews'));
  /** The reserved-only offering as Fleet's status writes it once the class is in the project. */
  function publishedOffering(published: 'True' | 'False' = 'True') {
    return {
      metadata: { name: RESERVED, resourceVersion: '1' },
      spec: { profilePolicy: { allowedProfiles: [{ name: PROFILES[0].name }] }, capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } }, reservedOnly: true } },
      status: { reservations: [{ project: PROJECT, published, reason: published === 'True' ? 'Published' : 'PublicationPending' }] },
    };
  }
  function location(name: string, display?: string) {
    return { metadata: { name, ...(display && { annotations: { 'kubernetes.io/display-name': display } }) }, status: { conditions: [{ type: 'Ready', status: 'True' }] } };
  }
  const machineWrites = () => writes('POST').filter(([url]) => /\/machines$/.test(String(url)));
  const machineBody = (index = 0) => JSON.parse(String(machineWrites()[index][1]!.body));

  const wait = { ...PUBLICATION_WAIT };
  beforeEach(() => {
    // The Machine step's wait for the class, shortened: a few reads, not half a minute.
    Object.assign(PUBLICATION_WAIT, { timeoutMs: 60, intervalMs: 20 });
    fetcher.mockReset();
    vi.stubGlobal('fetch', fetcher);
    respond();
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [], error: null, isPending: false } as never);
    vi.mocked(api.useMachineProfiles).mockReturnValue({ data: PROFILES, error: null, isPending: false } as never);
  });
  afterEach(() => {
    Object.assign(PUBLICATION_WAIT, wait);
    vi.unstubAllGlobals();
  });

  it('names registered capacity by its Device and links it to the Device record', async () => {
    mockResult({ data: [registered] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    const link = await within(table).findByRole('link', { name: 'Example server 01' });
    expect(link).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${DEVICE}&namespace=default`);
    expect(await within(table).findByText('Example Org / Edge')).toBeInTheDocument();
    expect(within(table).getByRole('link', { name: 'Example Org / Edge' })).toHaveAttribute('href', `/plugins/metal-datumapis-com/machines?project=${PROJECT}`);
    expect(within(table).queryByText(CAPACITY)).toBeNull();
    expect(within(table).queryByText(DEVICE)).toBeNull();
    expect(await menuActions('Example server 01')).toEqual(['Qualify…', 'Edit reservation…', 'Release reservation…', 'Delete…']);
    // One Device list and one read each for the project and its organization.
    const reads = fetcher.mock.calls.map(([url]) => String(url));
    expect(reads.filter((url) => url.includes('/devices?'))).toHaveLength(1);
    expect(reads.filter((url) => url.endsWith(`/projects/${PROJECT}`))).toHaveLength(1);
  });

  /** The summary Fleet writes for the registered server, holding project PROJECT's example-db. */
  const heldSummary = (status: Parameters<typeof summary>[1]) => summary({ ...registered }, { heldBy: { type: 'Customer', summary: PROJECT, project: PROJECT, machine: { namespace: 'default', name: 'example-db' }, allocationPhase: 'Active' }, ...status });

  it('shows a server in use needing action, the cause Fleet gives, and the next step on the Device page', async () => {
    respond({ allocations: [allocation] });
    mockResult({ data: [{ ...registered, reservedFor: undefined, healthy: { state: 'False', reason: 'DiscoveryNotCurrent' }, available: { state: 'False', reason: 'Held', message: 'the holder is Allocation' } }] });
    mockSummaries([heldSummary({ stage: 'InUse', health: 'NeedsAction', summary: `Used by example-db in ${PROJECT}; the Device records no BMC endpoint or system UUID.`, next: 'Record its BMC endpoint and system UUID' })]);
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByRole('link', { name: 'Example server 01' });
    const state = within(row(table, 'Example server 01')).getByTestId('fleet-plugin-capacity-state');
    await waitFor(() => expect(state).toHaveAccessibleName(/^Needs action: Used by example-db in Example Org \/ Edge; the Device records no BMC endpoint or system UUID\. Next: Record its BMC endpoint and system UUID$/));
    expect(state).toHaveTextContent(/^Needs action$/);
    expect(within(row(table, 'Example server 01')).getByTestId('fleet-plugin-capacity-stage')).toHaveTextContent('In use');
    fireEvent.click(state);
    const next = within(await screen.findByTestId('fleet-plugin-capacity-state-popover')).getByRole('link', { name: 'Record its BMC endpoint and system UUID' });
    expect(next).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${DEVICE}&namespace=default&tab=hardware`);
  });

  it('says why a capacity name is not a link', async () => {
    mockResult({ data: [{ ...base, name: 'unbacked', device: undefined }] });
    renderPage();
    fireEvent.click(within(row(screen.getByTestId('fleet-plugin-capacity-table'), 'unbacked')).getByRole('button', { name: /^No device record: / }));
    expect(await screen.findByTestId('fleet-plugin-capacity-no-device-popover')).toHaveTextContent('Its sale record names no Device.');
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
  });

  it('says plainly that capacity outside the inventory has no Device page', async () => {
    mockResult({ data: [{ ...base, name: 'elsewhere' }] });
    renderPage();
    fireEvent.click(within(row(screen.getByTestId('fleet-plugin-capacity-table'), 'elsewhere')).getByRole('button', { name: /^No device record: / }));
    expect(await screen.findByTestId('fleet-plugin-capacity-no-device-popover')).toHaveTextContent(/^Not in the site inventory\.$/);
  });

  it('names a bound Machine, with its project only when the reservation does not already say it', async () => {
    respond({ allocations: [allocation] });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    const { unmount } = renderPage();
    const machine = await screen.findByLabelText('example-db in Example Org / Edge');
    // Unreserved, the Customer cell names the Machine's project, and the Machine under it.
    expect(machine).toHaveTextContent(/^example-db$/);
    expect(screen.getByTestId('fleet-plugin-capacity-machine-project')).toHaveTextContent('Example Org / Edge');
    expect(within(machine).getByRole('link', { name: 'example-db' })).toHaveAttribute('href', `/plugins/metal-datumapis-com/machines?project=${PROJECT}&namespace=default&machine=example-db`);
    unmount();
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    expect(await screen.findByLabelText('example-db in Example Org / Edge')).toHaveTextContent(/^example-db$/);
  });

  it('keeps the resource name when the Device cannot be read', async () => {
    respond({ devices: 'denied' });
    mockResult({ data: [registered] });
    renderPage();
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/devices?'))).toBe(true));
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).getByRole('link', { name: CAPACITY })).toBeInTheDocument();
  });

  it('titles the Reserve dialog by the label, creates the reserved-only offering, then writes the reservation by resource names', async () => {
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Reserve Example server 01')).toBeInTheDocument();
    // The row already shows the server's state: the dialog does not repeat it.
    const trigger = within(dialog).getByRole('combobox');
    // Projects are listed only once their labels and the live capacity have answered.
    await waitFor(() => expect(trigger).not.toBeDisabled());
    // No install settings on this server: said before the reservation, and no block.
    expect(within(dialog).getByTestId('fleet-plugin-reserve-no-install')).toHaveTextContent(INSTALL_SETTINGS_WORDS.warning);
    // One sentence, with no class or offering name, and no line for what else the write adds.
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Only the chosen project can use this server, and gets a Machine on it\.$/);
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-writes')).toBeNull();
    expect(within(dialog).getByTestId('fleet-plugin-reserve-capacity-form')).not.toHaveTextContent(RESERVED);
    // Reserve stays off until a project is chosen.
    expect(within(dialog).getByRole('button', { name: 'Reserve' })).toBeDisabled();
    expect(within(openSelect(trigger)).getAllByRole('option').map((option) => option.textContent)).toEqual(['Example Org / Edge', 'Example Org / Next']);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Only Example Org \/ Edge can use this server, and gets a Machine on it\.$/);
    // A new reservation keeps its Machine running by default; the switch is for when the reservation ends, and nothing ends now.
    expect(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH })).not.toBeChecked();
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-no-offering')).toBeNull();
    // One Location: nothing to choose.
    expect(within(dialog).queryByText('Location')).toBeNull();
    await pressReserve(dialog);
    const result = await screen.findByTestId('fleet-plugin-result');
    expect(result).toHaveTextContent(`Reserved Example server 01 for Example Org / Edge and created Machine ${delivered()}.`);
    expect(result).not.toHaveAttribute('data-tone');
    // The offering first, then the reservation, then the Machine.
    const order = fetcher.mock.calls.filter(([url, init]) => (init?.method === 'POST' || init?.method === 'PATCH') && !String(url).includes('selfsubjectaccessreviews')).map(([url, init]) => `${init!.method} ${String(url).replace(/.*\//, '')}`);
    expect(order).toEqual(['POST machineofferings', `PATCH ${CAPACITY}`, 'POST machines']);
    // In the customer project, as the class, a profile the server fits and the project's Location.
    expect(String(machineWrites()[0][0])).toMatch(new RegExp(`/projects/${PROJECT}/control-plane/apis/metal\\.datumapis\\.com/v1alpha1/namespaces/default/machines$`));
    expect(machineBody()).toEqual({
      apiVersion: 'metal.datumapis.com/v1alpha1',
      kind: 'Machine',
      metadata: { name: delivered(), namespace: 'default' },
      spec: { machineClassRef: { name: RESERVED }, machineProfileRef: { name: 'general-purpose-24c-128g' }, locationRef: { name: 'example-location' } },
    });
    const [offeringUrl, offeringInit] = writes('POST')[0];
    expect(String(offeringUrl)).toMatch(/\/apis\/provider\.metal\.datumapis\.com\/v1alpha1\/machineofferings$/);
    expect(JSON.parse(String(offeringInit!.body))).toEqual({
      apiVersion: 'provider.metal.datumapis.com/v1alpha1',
      kind: 'MachineOffering',
      metadata: { name: RESERVED },
      spec: {
        profilePolicy: { allowedProfiles: [{ name: 'general-purpose-24c-128g' }], customProfiles: { enabled: false } },
        access: { consoleModes: [], powerControl: true },
        capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } }, reservedOnly: true },
      },
    });
    const [url, init] = writes('PATCH')[0];
    expect(String(url)).toMatch(new RegExp(`/namespaces/default/machinecapacities/${CAPACITY}$`));
    // Guarded by the version the dialog read when it opened, with the release choice in the same write.
    expect(JSON.parse(String(init!.body))).toEqual({ metadata: { resourceVersion: '7' }, spec: { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, reservationReleasePolicy: 'Retain' } });
  });

  it('writes "take the server back" with a new reservation when chosen', async () => {
    const dialog = await chooseProject();
    fireEvent.click(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH }));
    // Nothing runs on the server yet: the button stays the ordinary one.
    expect(within(dialog).getByRole('button', { name: 'Reserve' })).not.toHaveClass('bg-btn-danger');
    await pressReserve(dialog);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`and created Machine ${delivered()}.`);
    expect(writes('PATCH').map(([, init]) => JSON.parse(String(init!.body)).spec)).toEqual([{ reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, reservationReleasePolicy: 'Reclaim' }]);
  });

  it('writes only the reservation when a reserved-only offering already sells the server', async () => {
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [reservedOffering()], error: null, isPending: false } as never);
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-writes')).toBeNull();
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await pressReserve(dialog);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`and created Machine ${delivered()}.`);
    // No offering write: the reservation, then the Machine.
    expect(writes('POST')).toEqual(machineWrites());
    expect(machineWrites()).toHaveLength(1);
    expect(writes('PATCH')).toHaveLength(1);
  });

  it('adds the profiles the server fits to a reserved-only offering that lacks them, guarded by its version', async () => {
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [reservedOffering({ allowedProfiles: ['example-other-profile'] })], error: null, isPending: false } as never);
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    expect(within(dialog).getByTestId('fleet-plugin-reserve-capacity-form')).not.toHaveTextContent(RESERVED);
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await pressReserve(dialog);
    await screen.findByTestId('fleet-plugin-result');
    const [offeringUrl, offeringInit] = writes('PATCH')[0];
    expect(String(offeringUrl)).toMatch(new RegExp(`/machineofferings/${RESERVED}$`));
    expect(JSON.parse(String(offeringInit!.body))).toEqual({ metadata: { resourceVersion: '3' }, spec: { profilePolicy: { allowedProfiles: [{ name: 'example-other-profile' }, { name: 'general-purpose-24c-128g' }] } } });
    expect(writes('PATCH')).toHaveLength(2);
  });

  it('blocks Reserve when the server fits no profile, with a link to Profiles', async () => {
    vi.mocked(api.useMachineProfiles).mockReturnValue({ data: [{ ...PROFILES[0], name: 'example-large', spec: { cpu: { architecture: 'amd64', cores: 96 }, memory: { capacity: '1Ti' } } }], error: null, isPending: false } as never);
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const blocked = await within(dialog).findByTestId('fleet-plugin-reserve-blocked');
    expect(blocked).toHaveTextContent('The server fits no profile, so no Machine could use it.');
    expect(within(blocked).getByRole('link', { name: 'Add a hardware profile' })).toHaveAttribute('href', '/plugins/metal-datumapis-com/offerings?tab=profiles');
    expect(within(dialog).getByRole('button', { name: 'Reserve' })).toBeDisabled();
    expect(within(dialog).getByRole('combobox')).toBeDisabled();
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-effect')).toBeNull();
  });

  it('blocks Reserve while offerings cannot be read, saying so', async () => {
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: undefined, error: new ApiError(403, 'forbidden'), isPending: false } as never);
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-blocked')).toHaveTextContent('Offerings could not be read: Permission denied (403).');
    expect(within(dialog).getByRole('button', { name: 'Reserve' })).toBeDisabled();
  });

  it('reserves nothing when the offering cannot be created, and says so in one line', async () => {
    respond({ create: () => Response.json({ error: 'forbidden' }, { status: 403 }) });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await pressReserve(dialog);
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-blocked')).toHaveTextContent(`Could not create offering ${RESERVED}: Permission denied (403). Nothing was reserved.`);
    expect(writes('PATCH')).toHaveLength(0);
    expect(screen.queryByTestId('fleet-plugin-result')).toBeNull();
  });

  it('says the offering was created when the reservation then fails, and a retry writes the reservation', async () => {
    let failReservation = true;
    let created = false;
    respond({
      create: () => {
        if (created) return Response.json({ error: 'already exists' }, { status: 409 });
        created = true;
        return Response.json({ data: {} });
      },
      offering: publishedOffering(),
      patch: () => (failReservation ? Response.json({ error: 'unavailable' }, { status: 503 }) : Response.json({ data: {} })),
    });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await pressReserve(dialog);
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-blocked')).toHaveTextContent(`Created offering ${RESERVED}, but the reservation was not saved: Failed (503). Try again.`);
    expect(screen.queryByTestId('fleet-plugin-result')).toBeNull();
    // The offering list here does not refresh, so the retry creates again: "already exists" for this same offering is success.
    failReservation = false;
    await pressReserve(dialog);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Reserved Example server 01 for Example Org / Edge and created Machine ${delivered()}.`);
    expect(writes('POST')).toHaveLength(3);
    expect(machineWrites()).toHaveLength(1);
    expect(writes('PATCH')).toHaveLength(2);
  });

  it('refuses an offering of the same name that is not reserved-only for the pool', async () => {
    respond({
      create: () => Response.json({ error: 'already exists' }, { status: 409 }),
      offering: { metadata: { name: RESERVED }, spec: { profilePolicy: { allowedProfiles: [] }, capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } } } } },
    });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await pressReserve(dialog);
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-blocked')).toHaveTextContent(`Could not create offering ${RESERVED}: Conflict (409): it exists already or changed meanwhile. Nothing was reserved.`);
    expect(writes('PATCH')).toHaveLength(0);
  });

  it('opens the Reserve dialog on its choice, with no unnamed control', async () => {
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    // First focus lands on a named control in the dialog, never on a bare close icon.
    await waitFor(() => expect(dialog.contains(document.activeElement)).toBe(true));
    expect(document.activeElement).toHaveAccessibleName();
    expect(within(dialog).queryByRole('button', { name: 'Close' })).toBeNull();
    for (const button of within(dialog).getAllByRole('button')) expect(button).toHaveAccessibleName();
  });

  it('puts first focus on the Project field once it can be used, never on the state badge', async () => {
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(document.activeElement).toBe(trigger));
  });

  it('keeps Save off while the server is read again, and when that read fails, and never closes without a write', async () => {
    let answer: (response: Response) => void = () => {};
    const base = () => fetcher.getMockImplementation()!;
    respond();
    const others = base();
    fetcher.mockImplementation(async (input, init) => (/\/machinecapacities\/[^/?]+$/.test(String(input)) && init?.method !== 'PATCH' ? new Promise<Response>((resolve) => { answer = resolve; }) : others(input, init)));
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByRole('button', { name: 'Reading…' })).toBeDisabled();
    answer(Response.json({ error: 'forbidden' }, { status: 403 }));
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-blocked')).toHaveTextContent('Permission denied (403)');
    const save = within(dialog).getByRole('button', { name: 'Reserve' });
    expect(save).toBeDisabled();
    fireEvent.submit(save.closest('form')!);
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    expect(fetcher.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(false);
    expect(screen.queryByTestId('fleet-plugin-result')).toBeNull();
  });

  it('refuses to write when the server is read without a version', async () => {
    respond({ current: { ...live(), metadata: { ...live().metadata, resourceVersion: undefined } } });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-blocked')).toHaveTextContent('The server was read without a version, so a write cannot be guarded.');
    expect(within(dialog).getByRole('button', { name: 'Reserve' })).toBeDisabled();
  });

  it('turns Reserve into Edit, showing the holder, when someone reserved the server since the row was read', async () => {
    respond({ current: live('project-other', '9') });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByText('Edit reservation of Example server 01')).toBeInTheDocument();
    // The holder is said once, in the warning and the Project field; no line or badge repeats it.
    expect(within(dialog).getByTestId('fleet-plugin-reserve-moved')).toHaveTextContent('Changed since you opened it: now reserved for project-other.');
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-current')).toBeNull();
    expect(within(dialog).queryByText('Available')).toBeNull();
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    // The form starts from the newer holder, so nothing is overwritten until the person changes something.
    expect(trigger).toHaveTextContent('project-other');
    expect(within(dialog).getByRole('button', { name: 'Save' })).toBeDisabled();
    expect(fetcher.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(false);
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    // A move with nothing on the server offers no choice, just what it does.
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Only Example Org \/ Edge can use this server, and gets a Machine on it\.$/);
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    expect(within(dialog).queryByRole('switch')).toBeNull();
    const save = within(dialog).getByRole('button', { name: 'Move' });
    await waitFor(() => expect(save).not.toBeDisabled());
    fireEvent.click(save);
    await waitFor(() => expect(fetcher.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(true));
    const [, init] = fetcher.mock.calls.find(([, init]) => init?.method === 'PATCH')!;
    expect(JSON.parse(String(init!.body)).metadata).toEqual({ resourceVersion: '9' });
    // The server is free for the new project, so its Machine is created as on a new reservation.
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Reserved Example server 01 for Example Org / Edge and created Machine ${delivered()}.`);
  });

  it('keeps Reserve off until a project is chosen', async () => {
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    await within(dialog).findByTestId('fleet-plugin-reserve-consequence');
    const reserve = within(dialog).getByRole('button', { name: 'Reserve' });
    expect(reserve).toBeDisabled();
    fireEvent.submit(reserve.closest('form')!);
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(fetcher.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(false);
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await waitFor(() => expect(reserve).not.toBeDisabled());
  });

  it('says when someone else changed the server first, and shows it as it is now', async () => {
    let version = '7';
    respond({ get current() { return live(version === '8' ? 'project-other' : undefined, version); }, patch: () => { version = '8'; return Response.json({ error: 'the object has been modified' }, { status: 409 }); } } as never);
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      if (init?.method === 'POST') return Response.json({ data: {} });
      if (init?.method === 'PATCH') { version = '8'; return Response.json({ error: 'the object has been modified' }, { status: 409 }); }
      if (/\/machinecapacities\/[^/?]+$/.test(url)) return Response.json({ data: live(version === '8' ? 'project-other' : undefined, version) });
      if (url.includes('/devices?')) return Response.json({ data: { items: [deviceRecord(DEVICE, UID)] } });
      if (url.includes('/serviceconsumers?')) return Response.json({ data: { items: [{ metadata: { name: 'consumer', generation: 1 }, spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: PROJECT } }, status: { phase: 'Active', observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 1 }, { type: 'Suspended', status: 'False', observedGeneration: 1 }] } }] } });
      return Response.json({ error: 'not found' }, { status: 404 });
    });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: PROJECT }));
    await pressReserve(dialog);
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-changed')).toHaveTextContent('Changed by someone else. Reloaded.');
    // The offering written before the refused reservation is said once; it grants nothing by itself.
    expect(within(dialog).getByTestId('fleet-plugin-reserve-blocked')).toHaveTextContent(`Created offering ${RESERVED}; the reservation was not saved.`);
    // The Project field now shows the newer holder.
    await waitFor(() => expect(within(dialog).getByRole('combobox')).toHaveTextContent('project-other'));
    expect(screen.queryByTestId('fleet-plugin-result')).toBeNull();
  });

  it('releases a reservation explicitly', async () => {
    respond({ current: live(PROJECT) });
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    await rowAction('Example server 01', 'Release reservation…');
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Release reservation of Example server 01')).toBeInTheDocument();
    // The row already names the holder.
    expect(within(dialog).queryByText(/Reserved for/)).toBeNull();
    // Nothing runs on the server: one sentence, no choice and no switch.
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^No Machine is on this server, so it comes back now\.$/);
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-effect')).toBeNull();
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    expect(within(dialog).queryByRole('switch')).toBeNull();
    expect(within(dialog).queryByRole('combobox')).toBeNull();
    expect(within(dialog).getByRole('button', { name: 'Release' })).not.toHaveClass('bg-btn-danger');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Release' }));
    await waitFor(() => expect(fetcher.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(true));
    const [, init] = fetcher.mock.calls.find(([, init]) => init?.method === 'PATCH')!;
    expect(JSON.parse(String(init!.body))).toEqual({ metadata: { resourceVersion: '7' }, spec: { reservedFor: null, reservationReleasePolicy: 'Retain' } });
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Released the reservation of Example server 01.');
  });

  it('keeps Delete off for a server a Machine uses when Fleet\'s summaries cannot be read', async () => {
    respond({ allocations: [allocation] });
    mockResult({ data: [{ ...registered, registrationProtected: undefined, reservedFor: undefined, available: { state: 'False', reason: 'Held', message: 'the holder is Allocation' } }] });
    mockSummaries(undefined, new ApiError(403, 'forbidden'));
    renderPage();
    await screen.findByLabelText('example-db in Example Org / Edge');
    expect(await menuActions('Example server 01')).toEqual(['Reserve… (disabled)', 'Delete… (disabled)']);
    const menu = await openMenu('Example server 01');
    expect(within(menu).getByRole('menuitem', { name: /^Delete/ })).toHaveTextContent('A Machine uses it');
  });

  it('does not offer Reserve on a server a Machine uses, and says why', async () => {
    respond({ allocations: [allocation] });
    mockResult({ data: [{ ...registered, reservedFor: undefined, available: { state: 'False', reason: 'Held', message: 'the holder is Allocation' } }] });
    mockSummaries([heldSummary({ stage: 'InUse', summary: `Used by example-db in ${PROJECT}.` })]);
    renderPage();
    await screen.findByLabelText('example-db in Example Org / Edge');
    expect(await screen.findByRole('button', { name: /^OK: Used by example-db in Example Org \/ Edge\.$/ })).toHaveAttribute('data-tone', 'neutral');
    expect(await menuActions('Example server 01')).toEqual(['Reserve… (disabled)', 'Delete… (disabled)']);
  });

  it('reads a Releasing allocation as releasing, not in use', async () => {
    respond({ allocations: [{ ...allocation, status: { phase: 'Releasing' } }] });
    mockResult({ data: [{ ...registered, reservedFor: undefined, available: { state: 'False', reason: 'Held', message: 'the holder is Release' } }] });
    mockSummaries([heldSummary({ stage: 'Releasing', summary: `Released by ${PROJECT}, wiping after example-db was deleted.`, heldBy: { type: 'Release', summary: 'Release', project: PROJECT, allocationPhase: 'Releasing' } })]);
    renderPage();
    expect(await screen.findByRole('button', { name: /^OK: Released by Example Org \/ Edge, wiping after example-db was deleted\.$/ })).toHaveAttribute('data-stage', 'Releasing');
    // The Customer column says where the server comes from, not that the project holds it.
    const project = await screen.findByTestId('fleet-plugin-capacity-machine-project');
    expect(project.closest('td')).toHaveTextContent('Released by Example Org / Edge · example-db');
    expect(screen.getByLabelText('example-db, released by Example Org / Edge')).toBeInTheDocument();
    expect(await menuActions('Example server 01')).toContain('Delete… (disabled)');
  });

  it('counts a server under the customer that holds it, not under the one it is released from', async () => {
    const show = async (phase: string) => {
      respond({ allocations: [{ ...allocation, status: { phase } }] });
      mockResult({ data: [{ ...registered, reservedFor: undefined }] });
      mockSummaries([heldSummary(phase === 'Active' ? { stage: 'InUse' } : { stage: 'Releasing', heldBy: { type: 'Release', project: PROJECT, allocationPhase: phase } })]);
      const cell = phase === 'Active' ? 'example-db in Example Org / Edge' : 'example-db, released by Example Org / Edge';
      const grouped = renderPage('/plugins/metal?group=customer');
      await screen.findByLabelText(cell);
      const titles = screen.getAllByTestId('fleet-plugin-server-group-title').map((title) => title.textContent);
      const from = screen.queryAllByTestId('fleet-plugin-server-released-from').length;
      grouped.unmount();
      // Taking it off sale names only a customer who keeps running.
      const list = renderPage();
      await screen.findByLabelText(cell);
      fireEvent.click(screen.getAllByTestId('fleet-plugin-select-row')[0]);
      fireEvent.keyDown(screen.getByTestId('fleet-plugin-bulk-actions'), { key: 'Enter' });
      fireEvent.click(await screen.findByTestId('fleet-plugin-bulk-takeOff'));
      const change = (await screen.findByTestId('fleet-plugin-bulk-preflight-change')).dataset.count;
      const keeps = screen.queryAllByTestId('fleet-plugin-bulk-keep-running').length;
      list.unmount();
      return { grouped: titles.includes('Example Org'), from: from > 0, change, keeps: keeps > 0 };
    };
    expect(await show('Active')).toEqual({ grouped: true, from: false, change: '1', keeps: true });
    expect(await show('Releasing')).toEqual({ grouped: false, from: true, change: '1', keeps: false });
  });

  it('offers Open to project on a reservation no offering lets its project use, and creates the reserved-only offering', async () => {
    const offering = toMachineOffering({ ...FIXTURE_OFFERINGS[0], metadata: { ...FIXTURE_OFFERINGS[0].metadata, name: 'example-offering' }, spec: { ...FIXTURE_OFFERINGS[0].spec, capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } } } } });
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [offering], error: null } as never);
    respond({ assignments: [], current: live(PROJECT) });
    mockResult({ data: [registered] });
    renderPage();
    const action = await screen.findByTestId('fleet-plugin-make-usable');
    expect(action).toHaveTextContent('Open to project');
    expect(screen.queryByTestId('fleet-plugin-stranded')).toBeNull();
    fireEvent.click(action);
    await waitFor(() => expect(writes('POST').length).toBeGreaterThan(0));
    expect(JSON.parse(String(writes('POST')[0][1]!.body)).spec.capacity.reservedOnly).toBe(true);
    // Then the project's Machine, on its own: one Location, nothing to choose.
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-result')).toHaveTextContent(`Created Machine ${delivered()} for Example server 01 in Example Org / Edge.`));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(machineBody()).toMatchObject({ spec: { machineClassRef: { name: RESERVED }, machineProfileRef: { name: 'general-purpose-24c-128g' } } });
    // The reservation is already written: nothing else changes.
    expect(writes('PATCH')).toHaveLength(0);
  });

  it('says why Open to project failed, and keeps it to try again', async () => {
    respond({ assignments: [], create: () => Response.json({ error: 'forbidden' }, { status: 403 }) });
    mockResult({ data: [registered] });
    renderPage();
    fireEvent.click(await screen.findByTestId('fleet-plugin-make-usable'));
    const failed = await screen.findByTestId('fleet-plugin-make-usable-failed');
    expect(failed).toHaveAccessibleName(`Not made usable: Could not create offering ${RESERVED}: Permission denied (403).`);
    expect(screen.getByTestId('fleet-plugin-make-usable')).not.toBeDisabled();
    expect(screen.queryByTestId('fleet-plugin-result')).toBeNull();
  });

  it('shows no action on a reservation an assignment already serves or a reserved-only offering covers', async () => {
    const offering = toMachineOffering({ ...FIXTURE_OFFERINGS[0], metadata: { ...FIXTURE_OFFERINGS[0].metadata, name: 'example-offering' }, spec: { ...FIXTURE_OFFERINGS[0].spec, capacity: { machineCapacities: { namespace: 'default', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } } } } });
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [offering], error: null } as never);
    respond({ assignments: [{ metadata: { name: 'example-offering.all-consumers', generation: 1 }, spec: { machineOfferingRef: { name: 'example-offering' }, audience: { entitledProjects: { enabled: true } }, state: 'Active' } }] });
    mockResult({ data: [registered] });
    const { unmount } = renderPage();
    await screen.findByText('Example Org / Edge');
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machineofferingassignments?'))).toBe(true));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByTestId('fleet-plugin-make-usable')).toBeNull();
    unmount();
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [reservedOffering()], error: null } as never);
    respond({ assignments: [] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByTestId('fleet-plugin-make-usable')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-stranded')).toBeNull();
  });

  it('warns, with the reason and a link to Profiles, on a reservation nothing the UI writes would make usable', async () => {
    vi.mocked(api.useMachineProfiles).mockReturnValue({ data: [{ ...PROFILES[0], name: 'example-large', spec: { cpu: { architecture: 'amd64', cores: 96 }, memory: { capacity: '1Ti' } } }], error: null, isPending: false } as never);
    respond({ assignments: [] });
    mockResult({ data: [registered] });
    renderPage();
    fireEvent.click(await screen.findByRole('button', { name: /^Not usable: / }));
    const popover = await screen.findByTestId('fleet-plugin-stranded-popover');
    expect(popover).toHaveTextContent('Example Org / Edge cannot use this server. The server fits no profile, so no Machine could use it.');
    expect(within(popover).getByRole('link', { name: 'Add a hardware profile' })).toHaveAttribute('href', '/plugins/metal-datumapis-com/offerings?tab=profiles');
    expect(screen.queryByTestId('fleet-plugin-make-usable')).toBeNull();
  });

  const renderPageWith = (data: unknown[]) => {
    mockResult({ data });
    return renderPage();
  };

  /** Presses Reserve once it can be used: after the chosen project's Locations are read. */
  async function pressReserve(dialog: HTMLElement) {
    const button = within(dialog).getByRole('button', { name: 'Reserve' });
    await waitFor(() => expect(button).not.toBeDisabled());
    fireEvent.click(button);
  }

  /** Opens Reserve on the registered server, chooses the project and waits for the dialog to be ready. */
  async function chooseProject(): Promise<HTMLElement> {
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    return dialog;
  }

  /** A Machine in the project, unbound unless an allocation names it. */
  const projectMachine = (name: string, machineClass: string) => ({
    metadata: { name, namespace: 'default', creationTimestamp: '2026-12-01T00:00:00Z' },
    spec: { machineClassRef: { name: machineClass }, machineProfileRef: { name: 'general-purpose-24c-128g' }, locationRef: { name: 'example-location' } },
  });

  it('keeps the reservation when the class is not published in time, and offers Deliver a machine', async () => {
    respond({ offering: publishedOffering('False') });
    await pressReserve(await chooseProject());
    const result = await screen.findByTestId('fleet-plugin-result');
    expect(result).toHaveTextContent(`Reserved Example server 01 for Example Org / Edge, but no Machine was created: class ${RESERVED} was not published to the project in time.`);
    expect(result).toHaveAttribute('data-tone', 'failure');
    expect(within(result).getByRole('button', { name: 'Deliver a machine' })).toBeInTheDocument();
    expect(writes('PATCH')).toHaveLength(1);
    expect(machineWrites()).toHaveLength(0);
    // The offering was read a bounded number of times: once with the Machines, then at most timeout / interval + 1 while waiting.
    const offeringReads = fetcher.mock.calls.filter(([url, init]) => init?.method === 'GET' && String(url).endsWith(`/machineofferings/${RESERVED}`)).length;
    expect(offeringReads).toBeGreaterThan(1);
    expect(offeringReads).toBeLessThanOrEqual(5);
  });

  it('says a refused Machine in one line, keeps the reservation, and Deliver a machine tries again', async () => {
    let denied = true;
    respond({ machine: () => (denied ? Response.json({ error: 'machines is forbidden' }, { status: 403 }) : Response.json({ data: {} })) });
    await pressReserve(await chooseProject());
    const result = await screen.findByTestId('fleet-plugin-result');
    expect(result).toHaveTextContent(/^Reserved Example server 01 for Example Org \/ Edge, but no Machine was created: Permission denied \(403\)\.Deliver a machine/);
    expect(screen.queryByRole('dialog')).toBeNull();
    // Nothing is rolled back: the reservation was written once and never cleared.
    expect(writes('PATCH').map(([, init]) => JSON.parse(String(init!.body)).spec.reservedFor)).toEqual([{ apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }]);
    denied = false;
    fireEvent.click(within(result).getByRole('button', { name: 'Deliver a machine' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Deliver a machine to Example server 01')).toBeInTheDocument();
    expect(within(dialog).getByTestId('fleet-plugin-create-machine-effect')).toHaveTextContent(`Creates a Machine in Example Org / Edge from offering ${RESERVED}, in example-location.`);
    const create = await within(dialog).findByRole('button', { name: 'Deliver' });
    await waitFor(() => expect(create).not.toBeDisabled());
    fireEvent.click(create);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Created Machine ${delivered()} for Example server 01 in Example Org / Edge.`);
    expect(machineWrites()).toHaveLength(2);
    expect(writes('PATCH')).toHaveLength(1);
  });

  it('shows a refused Machine in the Deliver a machine dialog, which stays open', async () => {
    respond({ current: live(PROJECT), machine: () => Response.json({ error: 'machines is forbidden' }, { status: 403 }) });
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [reservedOffering()], error: null, isPending: false } as never);
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machines?'))).toBe(true));
    await waitFor(async () => expect(await menuActions('Example server 01')).toContain('Deliver a machine…'));
    await rowAction('Example server 01', 'Deliver a machine…');
    const dialog = await screen.findByRole('dialog');
    const create = await within(dialog).findByRole('button', { name: 'Deliver' });
    await waitFor(() => expect(create).not.toBeDisabled());
    fireEvent.click(create);
    expect(await within(dialog).findByTestId('fleet-plugin-create-machine-failed')).toHaveTextContent(/^Could not create the Machine: Permission denied \(403\)\.$/);
    expect(screen.queryByTestId('fleet-plugin-result')).toBeNull();
  });

  it('creates no second Machine when one of the class already waits in the project, and names around another of the same name', async () => {
    respond({ machines: [projectMachine(delivered(), RESERVED)] });
    await pressReserve(await chooseProject());
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Reserved Example server 01 for Example Org / Edge; Machine ${delivered()} was already there.`);
    expect(machineWrites()).toHaveLength(0);
  });

  it('takes the suffixed name when a Machine of another class has the plain one', async () => {
    respond({ machines: [projectMachine(delivered(), 'standard-metal')] });
    await pressReserve(await chooseProject());
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`and created Machine ${delivered(PROJECT, 1)}.`);
    expect(machineBody().metadata.name).toBe(delivered(PROJECT, 1));
  });

  it('counts a Machine of the same name that a race created first as already there', async () => {
    // Another flow creates the Machine for this server between our reads and our create.
    const machines: unknown[] = [];
    respond({ machines, machine: () => { machines.push(projectMachine(delivered(), RESERVED)); return Response.json({ error: 'already exists' }, { status: 409 }); } });
    await pressReserve(await chooseProject());
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Machine ${delivered()} was already there.`);
    expect(machineWrites()).toHaveLength(1);
  });

  it('reads the Machines again after the wait, and creates none when one appeared meanwhile', async () => {
    const machines: unknown[] = [];
    respond({ machines });
    const original = fetcher.getMockImplementation()!;
    let reads = 0;
    fetcher.mockImplementation(async (input, init) => {
      if (init?.method === 'GET' && String(input).endsWith(`/machineofferings/${RESERVED}`)) {
        reads += 1;
        // Not yet published at the wait's first read; meanwhile the customer creates a Machine of the class.
        if (reads === 2) {
          machines.push(projectMachine('example-customer', RESERVED));
          return Response.json({ data: publishedOffering('False') });
        }
      }
      return original(input, init);
    });
    await pressReserve(await chooseProject());
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Machine example-customer was already there.');
    expect(machineWrites()).toHaveLength(0);
  });

  it('never takes a same-name Machine of the class that is bound to another server: the name gets its suffix', async () => {
    const other = { ...allocation, metadata: { name: 'allocation-other' }, spec: { ...allocation.spec, machineRef: { namespace: 'default', name: delivered() }, machineCapacityRef: { namespace: 'default', name: 'example-other-capacity' }, deviceRef: { name: 'example-other-device' } } };
    respond({ allocations: [other], machines: [projectMachine(delivered(), RESERVED)] });
    await pressReserve(await chooseProject());
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`and created Machine ${delivered(PROJECT, 1)}.`);
    expect(machineWrites()).toHaveLength(1);
  });

  it('reports a Machine whose create timed out but was made as already there on retry, and creates no second one', async () => {
    const machines: unknown[] = [];
    let first = true;
    respond({
      machines,
      machine: () => {
        if (!first) return Response.json({ data: {} });
        first = false;
        // The create reached the API, but its answer did not.
        machines.push(projectMachine(delivered(), RESERVED));
        return Response.json({ error: 'timeout' }, { status: 504 });
      },
    });
    await pressReserve(await chooseProject());
    const result = await screen.findByTestId('fleet-plugin-result');
    expect(result).toHaveTextContent('but no Machine was created: Failed (504).');
    fireEvent.click(within(result).getByRole('button', { name: 'Deliver a machine' }));
    const dialog = await screen.findByRole('dialog');
    const create = await within(dialog).findByRole('button', { name: 'Deliver' });
    await waitFor(() => expect(create).not.toBeDisabled());
    fireEvent.click(create);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Machine ${delivered()} was already there for Example server 01 in Example Org / Edge.`);
    expect(machineWrites()).toHaveLength(1);
  });

  /** The Reserve dialog once the chosen project's Locations are read: blocked, or ready to write. */
  async function blocked(dialog: HTMLElement, text: RegExp) {
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-blocked')).toHaveTextContent(text);
    expect(within(dialog).getByRole('button', { name: 'Reserve' })).toBeDisabled();
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-consequence')).toBeNull();
    expect(writes('PATCH')).toHaveLength(0);
    expect(machineWrites()).toHaveLength(0);
  }

  it("blocks Reserve, saying so, when the project's Location of the server's name is not ready", async () => {
    respond({ locations: [{ ...location('example-location'), status: { conditions: [{ type: 'Ready', status: 'False' }] } }] });
    await blocked(await chooseProject(), /^Location example-location of Example Org \/ Edge is not ready\.$/);
  });

  it("reserves with no Location field and creates the Machine in the server's Location, even when the project has several", async () => {
    respond({ locations: [location('example-location-a', 'Example A'), location('example-location', 'Example'), location('example-location-b', 'Example B')] });
    const dialog = await chooseProject();
    expect(within(dialog).queryByText('Location')).toBeNull();
    expect(within(dialog).getAllByRole('combobox')).toHaveLength(1);
    await pressReserve(dialog);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`and created Machine ${delivered()}.`);
    expect(machineBody().spec.locationRef).toEqual({ name: 'example-location' });
  });

  it("blocks Reserve when the project has no Location of the server's name, and writes nothing", async () => {
    respond({ locations: [location('example-location-b')] });
    await blocked(await chooseProject(), /^Example Org \/ Edge has no Location example-location\.$/);
  });

  /** The registered server, unreserved and with no Location, as listed and as the dialog reads it again. */
  const unplaced = () => {
    const { locationRef: _, ...spec } = live().spec;
    return { ...live(), spec };
  };

  it('shows a server without a Location as Fleet reads it, never Offered, with Reserve unavailable and Set Location offered', async () => {
    respond({ current: unplaced() });
    mockResult({ data: [{ ...registered, reservedFor: undefined, location: undefined }] });
    mockSummaries([summary(registered, { stage: 'Qualified', health: 'NeedsAction', summary: 'It has no Location, so no Machine can be given it.', next: 'Set its Location' })]);
    renderPage();
    const state = await screen.findByTestId('fleet-plugin-capacity-state');
    expect(state).toHaveTextContent(/^Needs action$/);
    expect(state).toHaveAttribute('data-tone', 'attention');
    await waitFor(async () => expect(await menuActions('Example server 01')).toEqual(['Qualify…', 'Set Location…', 'Reserve… (disabled)', 'Delete…']));
  });

  it('sets the Location in one click when the provider has exactly one usable', async () => {
    respond({ current: unplaced(), providerLocations: [location('example-location', 'Example'), { ...location('example-location-x'), status: { conditions: [{ type: 'Ready', status: 'False' }] } }] });
    mockResult({ data: [{ ...registered, reservedFor: undefined, location: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Set Location…');
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Set Location of Example server 01')).toBeInTheDocument();
    expect(within(dialog).queryByRole('combobox')).toBeNull();
    expect(await within(dialog).findByTestId('fleet-plugin-set-location-effect')).toHaveTextContent(/^Example$/);
    const confirm = within(dialog).getByRole('button', { name: 'Set Location' });
    await waitFor(() => expect(confirm).toBeEnabled());
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Example server 01 is in Example.');
    const [, init] = writes('PATCH')[0];
    expect(JSON.parse(String(init!.body))).toEqual({ metadata: { resourceVersion: '7' }, spec: { locationRef: { name: 'example-location' } } });
  });

  it('asks which Location when the provider has several, and blocks in one line when it has none', async () => {
    respond({ current: unplaced(), providerLocations: [location('example-location', 'Example'), location('example-location-2', 'Example 2')] });
    mockResult({ data: [{ ...registered, reservedFor: undefined, location: undefined }] });
    const first = renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Set Location…');
    let dialog = await screen.findByRole('dialog');
    const select = await within(dialog).findByRole('combobox');
    expect(within(openSelect(select)).getAllByRole('option').map((option) => option.textContent)).toEqual(['Example', 'Example 2']);
    fireEvent.click(screen.getByRole('option', { name: 'Example 2' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Set Location' }));
    await screen.findByTestId('fleet-plugin-result');
    expect(JSON.parse(String(writes('PATCH')[0][1]!.body)).spec.locationRef).toEqual({ name: 'example-location-2' });
    first.unmount();

    fetcher.mockClear();
    respond({ current: unplaced(), providerLocations: [] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Set Location…');
    dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByTestId('fleet-plugin-set-location-blocked')).toHaveTextContent(/^No location is ready to place servers in\.$/);
    expect(within(dialog).getByRole('button', { name: 'Set Location' })).toBeDisabled();
    expect(writes('PATCH')).toHaveLength(0);
  });

  it('adds a Location column only when the listed servers span more than one Location, a server without one counting as its own', async () => {
    respond();
    const columns = () => within(screen.getByTestId('fleet-plugin-capacity-table')).getAllByRole('columnheader').map((th) => th.textContent);
    // The second server names a Device the inventory does not hold, so it is a row of its own.
    const first = renderPageWith([registered, { ...registered, name: 'example-capacity-b', device: 'example-missing-device' }]);
    await screen.findAllByRole('link', { name: /Example server 01/ });
    expect(columns()).not.toContain('Location');
    first.unmount();
    renderPageWith([registered, { ...registered, name: 'example-capacity-b', device: 'example-missing-device', location: undefined }]);
    await screen.findAllByRole('link', { name: /Example server 01/ });
    expect(columns()).toContain('Location');
  });

  it('offers Deliver a machine on a reserved server with no Machine, and hides it while one is bound or waiting', async () => {
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [reservedOffering()], error: null, isPending: false } as never);
    respond({ current: live(PROJECT) });
    mockResult({ data: [registered] });
    const first = renderPage();
    await screen.findByText('Example Org / Edge');
    await waitFor(async () => expect(await menuActions('Example server 01')).toEqual(['Qualify…', 'Deliver a machine…', 'Edit reservation…', 'Release reservation…', 'Delete…']));
    await rowAction('Example server 01', 'Deliver a machine…');
    const dialog = await screen.findByRole('dialog');
    const create = await within(dialog).findByRole('button', { name: 'Deliver' });
    await waitFor(() => expect(create).not.toBeDisabled());
    fireEvent.click(create);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Created Machine ${delivered()} for Example server 01 in Example Org / Edge.`);
    expect(machineBody()).toMatchObject({ metadata: { name: delivered() }, spec: { machineClassRef: { name: RESERVED }, locationRef: { name: 'example-location' } } });
    first.unmount();

    // A Machine of the class already waits in the project for it.
    respond({ current: live(PROJECT), machines: [projectMachine('example-waiting', RESERVED)] });
    const second = renderPage();
    await screen.findByText('Example Org / Edge');
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machines?'))).toBe(true));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(await menuActions('Example server 01')).toEqual(['Qualify…', 'Edit reservation…', 'Release reservation…', 'Delete…']);
    second.unmount();

    // A Machine is bound to it.
    respond({ current: live(PROJECT), allocations: [allocation] });
    renderPage();
    await screen.findByLabelText('example-db in Example Org / Edge');
    expect(await menuActions('Example server 01')).not.toContain('Deliver a machine…');
  });

  // ---- The release choice: what happens to the bound Machine when the reservation ends ----

  /** PROJECT's Machine bound through the reserved-only offering, which the release choice reaches. */
  const throughReservation = (status: { phase: string; conditions?: unknown[] } = { phase: 'Active' }) => ({ ...allocation, spec: { ...allocation.spec, reservedOnly: true }, status });
  /** The capacity as the dialog reads it, with its stored release choice. */
  const stored = (reservedFor: string | undefined, policy: 'Retain' | 'Reclaim') => ({ ...live(reservedFor), spec: { ...live(reservedFor).spec, reservationReleasePolicy: policy } });
  const inUse = { ...registered, available: { state: 'False' as const, reason: 'Held', message: 'the holder is Allocation' } };
  const patchBodies = () => writes('PATCH').map(([, init]) => JSON.parse(String(init!.body)));
  /** The reserved-only offering with its class published in both consumer projects. */
  const publishedToBoth = { ...publishedOffering(), status: { reservations: [PROJECT, NEXT].map((project) => ({ project, published: 'True', reason: 'Published' })) } };
  const reservedForNext = { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: NEXT };

  /** Opens a row's reservation dialog once its bound Machine shows, and waits until it says what the write does. */
  async function openReservation(action: 'Edit reservation…' | 'Release reservation…', shown = 'example-db in Example Org / Edge'): Promise<HTMLElement> {
    renderPage();
    await screen.findByLabelText(shown);
    await rowAction('Example server 01', action);
    const dialog = await screen.findByRole('dialog');
    await bindingRead(dialog);
    return dialog;
  }

  /** Waits until the dialog has read the binding: it says what the write does, or offers the choice. */
  async function bindingRead(dialog: HTMLElement) {
    await waitFor(() => expect(within(dialog).queryByTestId('fleet-plugin-reserve-consequence') ?? within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).not.toBeNull());
  }

  /** Chooses the project an Edit moves the reservation to. */
  async function moveTo(dialog: HTMLElement, name: string) {
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name }));
  }

  /** The two choices a release or a move offers while a Machine runs on the server. */
  const keepChoice = (dialog: HTMLElement) => within(dialog).getByRole('radio', { name: /^Keep the Machine running/ });
  const takeChoice = (dialog: HTMLElement) => within(dialog).getByRole('radio', { name: /^Take the server back/ });
  const keepSays = (dialog: HTMLElement) => within(dialog).getByTestId('fleet-plugin-reserve-choice-keep');
  const takeSays = (dialog: HTMLElement) => within(dialog).getByTestId('fleet-plugin-reserve-choice-take');

  it('saves the release choice alone from Edit, leaving the reservation as it is', async () => {
    respond({ current: stored(PROJECT, 'Retain') });
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    await rowAction('Example server 01', 'Edit reservation…');
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Edit reservation of Example server 01')).toBeInTheDocument();
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    // Pre-filled with the holder and the stored choice: nothing to save yet.
    expect(trigger).toHaveTextContent('Example Org / Edge');
    expect(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH })).not.toBeChecked();
    const save = within(dialog).getByRole('button', { name: 'Save' });
    expect(save).toBeDisabled();
    // The project stays, so the switch is for later and nothing happens now; there is no choice to make now.
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Nothing changes now\.$/);
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    // The label switches it too: the whole row is the target.
    fireEvent.click(within(dialog).getByText(TAKE_BACK_SWITCH));
    expect(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH })).toBeChecked();
    await waitFor(() => expect(save).not.toBeDisabled());
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Nothing changes now\.$/);
    expect(save).not.toHaveClass('bg-btn-danger');
    fireEvent.click(save);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Example server 01 is taken back when its reservation ends\.$/);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservationReleasePolicy: 'Reclaim' } }]);
    expect(writes('POST')).toHaveLength(0);
  });

  it('releases keeping the bound Machine running by default, with the two choices and what each does, in one write', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation()] });
    mockResult({ data: [inUse] });
    const dialog = await openReservation('Release reservation…');
    // Two explicit choices replace the switch; each says what it does, and no other line repeats it.
    expect(within(dialog).queryByRole('switch')).toBeNull();
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-consequence')).toBeNull();
    expect(keepChoice(dialog)).toBeChecked();
    expect(keepSays(dialog)).toHaveTextContent(/^example-db keeps running; the server comes back once it is released\.$/);
    expect(takeSays(dialog)).toHaveTextContent(/^example-db in Example Org \/ Edge loses this server now\.$/);
    expect(takeChoice(dialog).closest('label')).toHaveAttribute('data-tone', 'destructive');
    expect(within(dialog).getByRole('button', { name: 'Release' })).not.toHaveClass('bg-btn-danger');
    // The footer keeps Cancel first, then the confirm, side by side on a phone too (the plugin's .fleet-dialog CSS).
    expect(dialog).toHaveClass('fleet-dialog');
    expect([...dialog.querySelectorAll('[data-slot="dialog-footer"] button')].map((button) => button.textContent)).toEqual(['Cancel', 'Release']);
    // Taking it back turns the button destructive and names it; choosing again undoes it.
    fireEvent.click(takeChoice(dialog));
    expect(within(dialog).getByRole('button', { name: 'Release and take back' })).toHaveClass('bg-btn-danger');
    fireEvent.click(keepChoice(dialog));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Release' }));
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Released the reservation of Example server 01\.$/);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: null, reservationReleasePolicy: 'Retain' } }]);
  });

  it('starts a release from the stored choice: take back pre-selected when it is stored, with a destructive button', async () => {
    respond({ current: stored(PROJECT, 'Reclaim'), allocations: [throughReservation()] });
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    const dialog = await openReservation('Release reservation…');
    expect(takeChoice(dialog)).toBeChecked();
    expect(keepChoice(dialog)).not.toBeChecked();
    // Keeping it running is still one click away.
    fireEvent.click(keepChoice(dialog));
    expect(within(dialog).getByRole('button', { name: 'Release' })).not.toHaveClass('bg-btn-danger');
    fireEvent.click(takeChoice(dialog));
    const confirm = within(dialog).getByRole('button', { name: 'Release and take back' });
    expect(confirm).toHaveClass('bg-btn-danger');
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Released the reservation of Example server 01; taking it back from example-db\.$/);
    // One write: the cleared reservation and the choice together, guarded by the version read.
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: null, reservationReleasePolicy: 'Reclaim' } }]);
  });

  it('never takes back a Machine the reservation did not bind: one on an ordinary offering keeps running, with no choice offered', async () => {
    respond({ current: stored(PROJECT, 'Reclaim'), allocations: [allocation] });
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    const dialog = await openReservation('Release reservation…');
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^example-db keeps running; the server comes back once it is released\.$/);
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    expect(within(dialog).getByRole('button', { name: 'Release' })).not.toHaveClass('bg-btn-danger');
  });

  it('moves a reservation leaving the bound Machine running: the new project gets the server once it is released, and no Machine is created', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation()] });
    mockResult({ data: [inUse] });
    const dialog = await openReservation('Edit reservation…');
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Nothing changes now\.$/);
    await moveTo(dialog, 'Example Org / Next');
    // A move with a Machine running offers the choice in place of the switch.
    expect(within(dialog).queryByRole('switch')).toBeNull();
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-consequence')).toBeNull();
    expect(keepChoice(dialog)).toBeChecked();
    expect(keepSays(dialog)).toHaveTextContent(/^example-db keeps running; Example Org \/ Next gets the server once example-db is released\.$/);
    expect(takeSays(dialog)).toHaveTextContent(/^example-db in Example Org \/ Edge loses this server now, and Example Org \/ Next gets a Machine on it\.$/);
    const move = within(dialog).getByRole('button', { name: 'Move' });
    expect(move).not.toHaveClass('bg-btn-danger');
    await waitFor(() => expect(move).not.toBeDisabled());
    fireEvent.click(move);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Example server 01 is now reserved for Example Org \/ Next; it gets the server once example-db is released\.$/);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: reservedForNext, reservationReleasePolicy: 'Retain' } }]);
    expect(machineWrites()).toHaveLength(0);
  });

  it('moves a reservation taking the server back in one write, then creates the new project\'s Machine once the server is free', async () => {
    const allocations = [throughReservation()];
    respond({ current: stored(PROJECT, 'Reclaim'), allocations, offering: publishedToBoth });
    const original = fetcher.getMockImplementation()!;
    let reads = 0;
    fetcher.mockImplementation(async (input, init) => {
      // Fleet releases the old Machine's allocation a little after the move: the step's third read sees it.
      if (String(input).includes('/machineallocations?') && writes('PATCH').length && ++reads === 3) allocations[0] = throughReservation({ phase: 'Released', conditions: [{ type: 'Reclaimed', status: 'True', reason: 'ReservationReleased' }] });
      return original(input, init);
    });
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    const dialog = await openReservation('Edit reservation…');
    expect(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH })).toBeChecked();
    await moveTo(dialog, 'Example Org / Next');
    // Take back is stored, so the move starts from it.
    expect(takeChoice(dialog)).toBeChecked();
    const confirm = within(dialog).getByRole('button', { name: 'Move and take back' });
    expect(confirm).toHaveClass('bg-btn-danger');
    await waitFor(() => expect(confirm).not.toBeDisabled());
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Reserved Example server 01 for Example Org / Next and created Machine ${delivered(NEXT)}.`);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: reservedForNext, reservationReleasePolicy: 'Reclaim' } }]);
    expect(machineWrites()).toHaveLength(1);
    expect(String(machineWrites()[0][0])).toContain(`/projects/${NEXT}/`);
    expect(reads).toBeGreaterThanOrEqual(3);
  });

  it('says in one line when the server is not free in time after a move, keeping the move, with Deliver a machine to try again', async () => {
    respond({ current: stored(PROJECT, 'Reclaim'), allocations: [throughReservation()], offering: publishedToBoth });
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    const dialog = await openReservation('Edit reservation…');
    await moveTo(dialog, 'Example Org / Next');
    fireEvent.click(takeChoice(dialog));
    const confirm = within(dialog).getByRole('button', { name: 'Move and take back' });
    await waitFor(() => expect(confirm).not.toBeDisabled());
    const before = fetcher.mock.calls.length;
    fireEvent.click(confirm);
    const result = await screen.findByTestId('fleet-plugin-result');
    expect(result).toHaveTextContent(/^Reserved Example server 01 for Example Org \/ Next, but no Machine was created: the server was not free in time: Machine example-db still holds it\.Deliver a machine$/);
    expect(result).toHaveAttribute('data-tone', 'failure');
    expect(within(result).getByRole('button', { name: 'Deliver a machine' })).toBeInTheDocument();
    expect(machineWrites()).toHaveLength(0);
    expect(writes('PATCH')).toHaveLength(1);
    // The wait is bounded: a few reads, not a poll.
    const allocationReads = fetcher.mock.calls.slice(before).filter(([url]) => String(url).includes('/machineallocations?')).length;
    expect(allocationReads).toBeLessThanOrEqual(PUBLICATION_WAIT.timeoutMs / PUBLICATION_WAIT.intervalMs + 3);
  });

  // ---- Fleet's rule is level-based: with take-back after the write, a reserved-only Active Machine whose project the reservation does not name loses the server ----

  /** A project the reservation left earlier, whose Machine kept the server. */
  const OLD = 'project-old78';
  /** OLD's Machine, bound through the reserved-only offering and kept when the reservation moved on. */
  const oldMachine = (status: { phase: string; conditions?: unknown[] } = { phase: 'Active' }, reservedOnly = true) => ({
    ...allocation,
    metadata: { ...allocation.metadata, name: 'allocation-old' },
    spec: { ...allocation.spec, consumerRef: { ...allocation.spec.consumerRef, name: OLD }, machineRef: { namespace: 'default', name: 'example-old' }, ...(reservedOnly && { reservedOnly: true }) },
    status,
  });

  it('(a) an Edit that only switches to take-back names the Machine of a project the reservation left, and takes it back', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [oldMachine()] });
    mockResult({ data: [inUse] });
    const dialog = await openReservation('Edit reservation…', `example-old in ${OLD}`);
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Nothing changes now\.$/);
    fireEvent.click(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH }));
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(new RegExp(`^example-old in ${OLD} loses this server now\\.$`));
    const confirm = within(dialog).getByRole('button', { name: 'Save and take back' });
    expect(confirm).toHaveClass('bg-btn-danger');
    await waitFor(() => expect(confirm).not.toBeDisabled());
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Example server 01 is being taken back from example-old\.$/);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservationReleasePolicy: 'Reclaim' } }]);
    expect(machineWrites()).toHaveLength(0);
  });

  it('(b) a move taking the server back names the Machine of a project the reservation left, and still creates the new project\'s Machine once the server is free', async () => {
    const allocations = [oldMachine()];
    respond({ current: stored(PROJECT, 'Reclaim'), allocations, offering: publishedToBoth });
    const original = fetcher.getMockImplementation()!;
    let reads = 0;
    fetcher.mockImplementation(async (input, init) => {
      if (String(input).includes('/machineallocations?') && writes('PATCH').length && ++reads === 3) allocations[0] = oldMachine({ phase: 'Released' });
      return original(input, init);
    });
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    const dialog = await openReservation('Edit reservation…', `example-old in ${OLD}`);
    // Already due back under the stored choice, so the line says so before anything changes.
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(new RegExp(`^example-old in ${OLD} loses this server now\\.$`));
    await moveTo(dialog, 'Example Org / Next');
    expect(takeSays(dialog)).toHaveTextContent(new RegExp(`^example-old in ${OLD} loses this server now, and Example Org / Next gets a Machine on it\\.$`));
    fireEvent.click(takeChoice(dialog));
    const confirm = within(dialog).getByRole('button', { name: 'Move and take back' });
    expect(confirm).toHaveClass('bg-btn-danger');
    await waitFor(() => expect(confirm).not.toBeDisabled());
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Reserved Example server 01 for Example Org / Next and created Machine ${delivered(NEXT)}.`);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: reservedForNext, reservationReleasePolicy: 'Reclaim' } }]);
    expect(String(machineWrites()[0][0])).toContain(`/projects/${NEXT}/`);
  });

  it('(b) a release taking the server back names the Machine of a project the reservation left, with a destructive button', async () => {
    respond({ current: stored(PROJECT, 'Reclaim'), allocations: [oldMachine()] });
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    const dialog = await openReservation('Release reservation…', `example-old in ${OLD}`);
    expect(takeSays(dialog)).toHaveTextContent(new RegExp(`^example-old in ${OLD} loses this server now\\.$`));
    fireEvent.click(takeChoice(dialog));
    const confirm = within(dialog).getByRole('button', { name: 'Release and take back' });
    expect(confirm).toHaveClass('bg-btn-danger');
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Released the reservation of Example server 01; taking it back from example-old\.$/);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: null, reservationReleasePolicy: 'Reclaim' } }]);
  });

  it('(c) after a refused stale write, says the Machine now bound and what happens to it, and writes again only on a new click', async () => {
    const allocations: unknown[] = [throughReservation()];
    let version = '7';
    respond({
      current: stored(PROJECT, 'Reclaim'),
      allocations,
      patch: () => {
        if (version === '8') return Response.json({ data: {} });
        version = '8';
        // Meanwhile example-db went and another project's Machine was bound.
        allocations[0] = oldMachine();
        return Response.json({ error: 'the object has been modified' }, { status: 409 });
      },
    });
    const original = fetcher.getMockImplementation()!;
    // The server as read again, at the version the refused write moved past.
    fetcher.mockImplementation(async (input, init) => ((init?.method ?? 'GET') === 'GET' && new RegExp(`/machinecapacities/${CAPACITY}`).test(String(input)) ? Response.json({ data: { ...stored(PROJECT, 'Reclaim'), metadata: { ...stored(PROJECT, 'Reclaim').metadata, resourceVersion: version } } }) : original(input, init)));
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    const dialog = await openReservation('Release reservation…');
    expect(takeSays(dialog)).toHaveTextContent(/^example-db in Example Org \/ Edge loses this server now\.$/);
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-machine-changed')).toBeNull();
    fireEvent.click(takeChoice(dialog));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Release and take back' }));
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-changed')).toHaveTextContent('Changed by someone else. Reloaded.');
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-machine-changed')).toHaveTextContent(/^Changed since you opened it: example-old is on this server now\.$/);
    await waitFor(() => expect(takeSays(dialog)).toHaveTextContent(new RegExp(`^example-old in ${OLD} loses this server now\\.$`)));
    expect(within(dialog).getByRole('button', { name: 'Release and take back' })).toHaveClass('bg-btn-danger');
    expect(writes('PATCH')).toHaveLength(1);
    expect(screen.queryByTestId('fleet-plugin-result')).toBeNull();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Release and take back' }));
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/taking it back from example-old\.$/);
    expect(patchBodies().map((body) => body.metadata.resourceVersion)).toEqual(['7', '8']);
  });

  it('(d) waits for the bound Machine to be read, and when it cannot be read says so with Read again, keeping any Machine running, never destructive', async () => {
    let answer: (response: Response) => void = () => undefined;
    respond({ current: stored(PROJECT, 'Reclaim') });
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => (String(input).includes('/machineallocations?') ? new Promise<Response>((resolve) => { answer = resolve; }) : original(input, init)));
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    await rowAction('Example server 01', 'Release reservation…');
    const dialog = await screen.findByRole('dialog');
    await waitFor(() => expect(within(dialog).getByRole('button', { name: 'Reading…' })).toBeDisabled());
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-consequence')).toBeNull();
    answer(Response.json({ error: 'forbidden' }, { status: 403 }));
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-binding-error')).toHaveTextContent(/^Machines on this server: Permission denied \(403\)\. Read again$/);
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Could not read whether a Machine runs on this server; one that does keeps running\.$/);
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    const confirm = within(dialog).getByRole('button', { name: 'Release' });
    expect(confirm).not.toHaveClass('bg-btn-danger');
    expect(confirm).not.toBeDisabled();
    expect(writes('PATCH')).toHaveLength(0);
    // Read again reads them once more, and the dialog follows the answer.
    fireEvent.click(within(dialog).getByRole('button', { name: 'Read again' }));
    await waitFor(() => expect(within(dialog).getByRole('button', { name: 'Reading…' })).toBeDisabled());
    answer(Response.json({ data: { items: [throughReservation()] } }));
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-end-choice')).toBeInTheDocument();
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-binding-error')).toBeNull();
    // Once read, the stored take back is pre-selected; keeping the Machine running is chosen here.
    expect(takeChoice(dialog)).toBeChecked();
    fireEvent.click(keepChoice(dialog));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Release' }));
    await screen.findByTestId('fleet-plugin-result');
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: null, reservationReleasePolicy: 'Retain' } }]);
  });

  it('stops waiting for allocations that never answer, says so, and keeps the button off any destructive default', async () => {
    const timeout = ALLOCATIONS_READ.timeoutMs;
    ALLOCATIONS_READ.timeoutMs = 50;
    try {
      respond({ current: stored(PROJECT, 'Reclaim') });
      const original = fetcher.getMockImplementation()!;
      fetcher.mockImplementation(async (input, init) => (String(input).includes('/machineallocations?') ? new Promise<Response>(() => undefined) : original(input, init)));
      mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
      renderPage();
      await screen.findByText('Example Org / Edge');
      await rowAction('Example server 01', 'Release reservation…');
      const dialog = await screen.findByRole('dialog');
      expect(await within(dialog).findByTestId('fleet-plugin-reserve-binding-error')).toHaveTextContent(/^Machines on this server: no answer in time\. Read again$/);
      const confirm = within(dialog).getByRole('button', { name: 'Release' });
      expect(confirm).not.toHaveClass('bg-btn-danger');
      expect(confirm).not.toBeDisabled();
    } finally {
      ALLOCATIONS_READ.timeoutMs = timeout;
    }
  });

  it('reads the allocations again when the dialog opens, and counts only the answer that follows', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation()] });
    mockResult({ data: [inUse] });
    renderPage();
    await screen.findByLabelText('example-db in Example Org / Edge');
    const allocationReads = () => fetcher.mock.calls.filter(([url]) => String(url).includes('/machineallocations?')).length;
    const before = allocationReads();
    await rowAction('Example server 01', 'Release reservation…');
    const dialog = await screen.findByRole('dialog');
    await bindingRead(dialog);
    expect(allocationReads()).toBeGreaterThan(before);
  });

  it('(e) a Machine not bound through the reservation keeps the server under take-back, whoever holds the reservation, and a move offers no choice', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [oldMachine({ phase: 'Active' }, false)] });
    mockResult({ data: [inUse] });
    const dialog = await openReservation('Edit reservation…', `example-old in ${OLD}`);
    fireEvent.click(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH }));
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Nothing changes now\.$/);
    const save = within(dialog).getByRole('button', { name: 'Save' });
    expect(save).not.toHaveClass('bg-btn-danger');
    await moveTo(dialog, 'Example Org / Next');
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^example-old keeps running; Example Org \/ Next gets the server once example-old is released\.$/);
    expect(within(dialog).getByRole('button', { name: 'Move' })).not.toHaveClass('bg-btn-danger');
  });

  // ---- Pending and Releasing bindings, as Fleet's allocator treats them ----

  /** Opens a row's dialog and waits until it says what the write does to the bound Machine. */
  async function openOn(action: 'Reserve…' | 'Edit reservation…' | 'Release reservation…'): Promise<HTMLElement> {
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machineallocations?'))).toBe(true));
    await rowAction('Example server 01', action);
    const dialog = await screen.findByRole('dialog');
    await bindingRead(dialog);
    return dialog;
  }
  const consequence = (dialog: HTMLElement) => within(dialog).getByTestId('fleet-plugin-reserve-consequence');
  const PENDING = { phase: 'Pending' };
  const RELEASING = { phase: 'Releasing' };
  /** After the write, Fleet ends the binding: the step's reads find the server free. */
  const freedAfterWrite = (allocations: unknown[]) => {
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      if (String(input).includes('/machineallocations?') && writes('PATCH').length) allocations.length = 0;
      return original(input, init);
    });
  };

  it('Reserve: a Pending binding of another project found after a refused write is withdrawn, and the project\'s Machine follows once the server is free', async () => {
    const allocations: unknown[] = [];
    let refused = false;
    respond({ current: live(), allocations, patch: () => { if (refused) return Response.json({ data: {} }); refused = true; allocations.push(oldMachine(PENDING)); return Response.json({ error: 'the object has been modified' }, { status: 409 }); } });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    const dialog = await openOn('Reserve…');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await pressReserve(dialog);
    await waitFor(() => expect(consequence(dialog)).toHaveTextContent(new RegExp(`^example-old in ${OLD} is withdrawn before it starts, and Example Org / Edge gets a Machine on it\\.$`)));
    expect(within(dialog).getByTestId('fleet-plugin-reserve-machine-changed')).toHaveTextContent('Changed since you opened it: example-old is on this server now.');
    const confirm = within(dialog).getByRole('button', { name: 'Reserve and withdraw' });
    expect(confirm).toHaveClass('bg-btn-danger');
    expect(writes('PATCH')).toHaveLength(1);
    freedAfterWrite(allocations);
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`and created Machine ${delivered()}.`);
    expect(patchBodies()[1]).toEqual({ metadata: { resourceVersion: '7' }, spec: { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, reservationReleasePolicy: 'Retain' } });
  });

  it('Reserve: a Releasing binding found after a refused write is said as already going, with a plain button', async () => {
    const allocations: unknown[] = [];
    respond({ current: live(), allocations, patch: () => { allocations.push(oldMachine(RELEASING)); return Response.json({ error: 'the object has been modified' }, { status: 409 }); } });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    const dialog = await openOn('Reserve…');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await pressReserve(dialog);
    await waitFor(() => expect(consequence(dialog)).toHaveTextContent(/^example-old is already being released; then Example Org \/ Edge gets a Machine on it\.$/));
    expect(within(dialog).getByRole('button', { name: 'Reserve' })).not.toHaveClass('bg-btn-danger');
  });

  // ---- Reserve or move onto a server whose Machine already belongs to the project chosen ----

  /** NEXT's Machine, bound through the reserved-only offering. */
  const nextMachine = (status: { phase: string } = { phase: 'Active' }) => ({
    ...allocation,
    metadata: { ...allocation.metadata, name: 'allocation-next' },
    spec: { ...allocation.spec, consumerRef: { ...allocation.spec.consumerRef, name: NEXT }, machineRef: { namespace: 'default', name: 'example-next' }, reservedOnly: true },
    status,
  });

  for (const [phase, said] of [['Active', 'already runs on this server for'], ['Pending', 'already waits for this server in']] as const) {
    it(`Reserve: the project's own ${phase} Machine found on the server is said plainly, offers no choice, and no second Machine is created`, async () => {
      const allocations: unknown[] = [];
      let refused = false;
      respond({ current: live(), allocations, patch: () => { if (refused) return Response.json({ data: {} }); refused = true; allocations.push(throughReservation({ phase })); return Response.json({ error: 'the object has been modified' }, { status: 409 }); } });
      mockResult({ data: [{ ...registered, reservedFor: undefined }] });
      const dialog = await openOn('Reserve…');
      const trigger = within(dialog).getByRole('combobox');
      await waitFor(() => expect(trigger).not.toBeDisabled());
      openSelect(trigger);
      fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
      await pressReserve(dialog);
      await waitFor(() => expect(consequence(dialog)).toHaveTextContent(new RegExp(`^example-db ${said} Example Org / Edge\\.$`)));
      expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
      const confirm = within(dialog).getByRole('button', { name: 'Reserve' });
      expect(confirm).not.toHaveClass('bg-btn-danger');
      fireEvent.click(confirm);
      expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Reserved Example server 01 for Example Org \/ Edge; example-db is already on it\.$/);
      expect(machineWrites()).toHaveLength(0);
      expect(writes('PATCH')).toHaveLength(2);
    });

    it(`Move: onto the project whose ${phase} Machine is the bound one, said plainly, no choice, and no second Machine`, async () => {
      respond({ current: stored(PROJECT, 'Reclaim'), allocations: [nextMachine({ phase })], offering: publishedToBoth });
      mockResult({ data: [inUse] });
      const dialog = await openOn('Edit reservation…');
      await moveTo(dialog, 'Example Org / Next');
      expect(consequence(dialog)).toHaveTextContent(new RegExp(`^example-next ${said} Example Org / Next\\.$`));
      expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
      const move = within(dialog).getByRole('button', { name: 'Move' });
      expect(move).not.toHaveClass('bg-btn-danger');
      await waitFor(() => expect(move).not.toBeDisabled());
      fireEvent.click(move);
      expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Example server 01 is now reserved for Example Org \/ Next; example-next is already on it\.$/);
      expect(machineWrites()).toHaveLength(0);
      expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: reservedForNext, reservationReleasePolicy: 'Reclaim' } }]);
    });
  }

  it('Edit, choice alone: a Pending binding of a project the reservation does not name is withdrawn whatever the choice; its own project\'s keeps the server', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [oldMachine(PENDING)] });
    mockResult({ data: [inUse] });
    const dialog = await openOn('Edit reservation…');
    expect(consequence(dialog)).toHaveTextContent(new RegExp(`^example-old in ${OLD} is withdrawn before it starts\\.$`));
    // The withdrawal happens whatever the choice, so the edit is a plain Save, not a destructive one.
    expect(within(dialog).getByRole('button', { name: 'Save' })).toBeDisabled();
    fireEvent.click(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH }));
    expect(consequence(dialog)).toHaveTextContent(new RegExp(`^example-old in ${OLD} is withdrawn before it starts\\.$`));
    const confirm = within(dialog).getByRole('button', { name: 'Save' });
    expect(confirm).not.toHaveClass('bg-btn-danger');
    expect(within(dialog).queryByRole('button', { name: /withdraw/ })).toBeNull();
    await waitFor(() => expect(confirm).not.toBeDisabled());
    fireEvent.click(confirm);
    await screen.findByTestId('fleet-plugin-result');
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservationReleasePolicy: 'Reclaim' } }]);
  });

  it('Edit, choice alone: a Pending binding of the holder keeps the server', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation(PENDING)] });
    mockResult({ data: [inUse] });
    const dialog = await openOn('Edit reservation…');
    fireEvent.click(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH }));
    expect(consequence(dialog)).toHaveTextContent(/^Nothing changes now\.$/);
    expect(within(dialog).getByRole('button', { name: 'Save' })).not.toHaveClass('bg-btn-danger');
  });

  it('Edit, choice alone: a Releasing binding is already going', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation(RELEASING)] });
    mockResult({ data: [inUse] });
    const dialog = await openOn('Edit reservation…');
    fireEvent.click(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH }));
    expect(consequence(dialog)).toHaveTextContent(/^example-db is already being released\.$/);
    expect(within(dialog).getByRole('button', { name: 'Save' })).not.toHaveClass('bg-btn-danger');
  });

  it('Move: the holder\'s Pending binding is withdrawn, with no choice and a destructive button, and the new project\'s Machine follows', async () => {
    const allocations: unknown[] = [throughReservation(PENDING)];
    respond({ current: stored(PROJECT, 'Retain'), allocations, offering: publishedToBoth });
    mockResult({ data: [inUse] });
    const dialog = await openOn('Edit reservation…');
    expect(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH })).not.toBeChecked();
    await moveTo(dialog, 'Example Org / Next');
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    expect(consequence(dialog)).toHaveTextContent(/^example-db in Example Org \/ Edge is withdrawn before it starts, and Example Org \/ Next gets a Machine on it\.$/);
    const confirm = within(dialog).getByRole('button', { name: 'Move and withdraw' });
    expect(confirm).toHaveClass('bg-btn-danger');
    await waitFor(() => expect(confirm).not.toBeDisabled());
    freedAfterWrite(allocations);
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Reserved Example server 01 for Example Org / Next and created Machine ${delivered(NEXT)}.`);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: reservedForNext, reservationReleasePolicy: 'Retain' } }]);
    expect(String(machineWrites()[0][0])).toContain(`/projects/${NEXT}/`);
  });

  it('Move: a Releasing binding is already going, with a plain button, and the new project\'s Machine follows once it is released', async () => {
    const allocations: unknown[] = [throughReservation(RELEASING)];
    respond({ current: stored(PROJECT, 'Retain'), allocations, offering: publishedToBoth });
    mockResult({ data: [inUse] });
    const dialog = await openOn('Edit reservation…');
    await moveTo(dialog, 'Example Org / Next');
    expect(consequence(dialog)).toHaveTextContent(/^example-db is already being released; then Example Org \/ Next gets a Machine on it\.$/);
    const move = within(dialog).getByRole('button', { name: 'Move' });
    expect(move).not.toHaveClass('bg-btn-danger');
    await waitFor(() => expect(move).not.toBeDisabled());
    freedAfterWrite(allocations);
    fireEvent.click(move);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`and created Machine ${delivered(NEXT)}.`);
  });

  it('Release: a Pending reserved-only binding is withdrawn, with no choice', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation(PENDING)] });
    mockResult({ data: [inUse] });
    const dialog = await openOn('Release reservation…');
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    expect(consequence(dialog)).toHaveTextContent(/^example-db in Example Org \/ Edge is withdrawn before it starts\.$/);
    const confirm = within(dialog).getByRole('button', { name: 'Release and withdraw' });
    expect(confirm).toHaveClass('bg-btn-danger');
    fireEvent.click(confirm);
    await screen.findByTestId('fleet-plugin-result');
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: null, reservationReleasePolicy: 'Retain' } }]);
  });

  it('Release: a Releasing binding is already going, with a plain button and no choice', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation(RELEASING)] });
    mockResult({ data: [inUse] });
    const dialog = await openOn('Release reservation…');
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-end-choice')).toBeNull();
    expect(consequence(dialog)).toHaveTextContent(/^example-db is already being released\.$/);
    expect(within(dialog).getByRole('button', { name: 'Release' })).not.toHaveClass('bg-btn-danger');
  });

  it('treats a failed reread of the allocations after a refused write as unknown, never the older answer, and drops back to keeping any Machine running', async () => {
    let failing = false;
    respond({ current: stored(PROJECT, 'Reclaim'), allocations: [throughReservation()], patch: () => { failing = true; return Response.json({ error: 'the object has been modified' }, { status: 409 }); } });
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => (failing && String(input).includes('/machineallocations?') ? Response.json({ error: 'unavailable' }, { status: 500 }) : original(input, init)));
    mockResult({ data: [{ ...inUse, reclaimOnRelease: true }] });
    const dialog = await openReservation('Release reservation…');
    fireEvent.click(takeChoice(dialog));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Release and take back' }));
    await waitFor(() => expect(consequence(dialog)).toHaveTextContent(/^Could not read whether a Machine runs on this server; one that does keeps running\.$/));
    expect(within(dialog).getByTestId('fleet-plugin-reserve-binding-error')).toHaveTextContent(/^Machines on this server: Read failed \(500\)\. Read again$/);
    expect(within(dialog).getByRole('button', { name: 'Release' })).not.toHaveClass('bg-btn-danger');
    expect(writes('PATCH')).toHaveLength(1);
  });

  it('creates no Machine after a move while the binding cannot be read', async () => {
    respond({ current: stored(PROJECT, 'Retain'), offering: publishedToBoth });
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => (String(input).includes('/machineallocations?') ? Response.json({ error: 'forbidden' }, { status: 403 }) : original(input, init)));
    mockResult({ data: [inUse] });
    const dialog = await openOn('Edit reservation…');
    await moveTo(dialog, 'Example Org / Next');
    expect(consequence(dialog)).toHaveTextContent(/^Could not read whether a Machine runs on this server; Example Org \/ Next gets it once none does\.$/);
    const move = within(dialog).getByRole('button', { name: 'Move' });
    await waitFor(() => expect(move).not.toBeDisabled());
    fireEvent.click(move);
    await screen.findByTestId('fleet-plugin-result');
    expect(writes('PATCH')).toHaveLength(1);
    expect(machineWrites()).toHaveLength(0);
  });

  // ---- Take server back: an unreserved server still running a Machine a reservation bound ----

  /** Released earlier keeping the Machine running: unreserved, PROJECT's reserved-only Machine still on it. */
  const leftRunning = { ...inUse, reservedFor: undefined };

  async function openTakeBack(): Promise<HTMLElement> {
    renderPage();
    await screen.findByLabelText('example-db in Example Org / Edge');
    await rowAction('Example server 01', 'Take server back…');
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByTestId('fleet-plugin-reserve-consequence');
    return dialog;
  }

  it('takes a server back from a Machine left running after its reservation was released, in one write of the choice alone', async () => {
    respond({ current: stored(undefined, 'Retain'), allocations: [throughReservation()] });
    mockResult({ data: [leftRunning] });
    mockSummaries([heldSummary({ stage: 'InUse', summary: `Used by example-db in ${PROJECT}.` })]);
    renderPage();
    await screen.findByLabelText('example-db in Example Org / Edge');
    expect(await menuActions('Example server 01')).toEqual(['Reserve… (disabled)', 'Take server back…', 'Delete… (disabled)']);
    // Destructive like Delete: the plugin's own CSS colours it from this.
    const menu = await openMenu('Example server 01');
    expect(within(menu).getByRole('menuitem', { name: /^Take server back/ })).toHaveAttribute('data-variant', 'destructive');
    expect(within(menu).getByRole('menuitem', { name: /^Delete/ })).toHaveAttribute('data-variant', 'destructive');
    fireEvent.keyDown(menu, { key: 'Escape' });
    await waitFor(() => expect(screen.queryByRole('menu')).toBeNull());
    await rowAction('Example server 01', 'Take server back…');
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Take back Example server 01')).toBeInTheDocument();
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^example-db in Example Org \/ Edge loses this server now\.$/);
    // Nothing to choose: no project, no release choice.
    expect(within(dialog).queryByRole('switch')).toBeNull();
    expect(within(dialog).queryByRole('combobox')).toBeNull();
    const confirm = within(dialog).getByRole('button', { name: 'Take back' });
    expect(confirm).toHaveClass('bg-btn-danger');
    await waitFor(() => expect(confirm).not.toBeDisabled());
    fireEvent.click(confirm);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(/^Example server 01 is being taken back from example-db\.$/);
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservationReleasePolicy: 'Reclaim' } }]);
    expect(writes('POST')).toHaveLength(0);
  });

  // ---- Each reservation dialog: title, project and Location where they apply, the choice or switch, one sentence, the footer ----

  /** No state badge or holder line repeats the row, and the one sentence follows the choice or switch. */
  function expectPlainDialog(dialog: HTMLElement) {
    expect(within(dialog).queryByTestId('fleet-plugin-reserve-current')).toBeNull();
    expect(within(dialog).queryByTestId('fleet-plugin-capacity-state')).toBeNull();
    expect(within(dialog).queryByText(/^(Reserved for|Available|In use|Reserved)\b/)).toBeNull();
    const sentence = within(dialog).queryByTestId('fleet-plugin-reserve-consequence');
    const control = within(dialog).queryByTestId('fleet-plugin-reserve-release-choice') ?? within(dialog).queryByTestId('fleet-plugin-reserve-end-choice');
    expect(sentence ?? control).not.toBeNull();
    if (sentence && control) expect(control.compareDocumentPosition(sentence) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  }

  it('Reserve: no badge or holder line', async () => {
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByTestId('fleet-plugin-reserve-consequence');
    expectPlainDialog(dialog);
  });

  it('Edit: no badge or holder line, the switch then the sentence', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation()] });
    mockResult({ data: [inUse] });
    const dialog = await openReservation('Edit reservation…');
    expect(within(dialog).getByTestId('fleet-plugin-reserve-release-choice')).toBeInTheDocument();
    expectPlainDialog(dialog);
  });

  it('Release: no badge or holder line', async () => {
    respond({ current: stored(PROJECT, 'Retain'), allocations: [throughReservation()] });
    mockResult({ data: [inUse] });
    expectPlainDialog(await openReservation('Release reservation…'));
  });

  it('Take back: no badge or holder line', async () => {
    respond({ current: stored(undefined, 'Retain'), allocations: [throughReservation()] });
    mockResult({ data: [leftRunning] });
    expectPlainDialog(await openTakeBack());
  });

  it('after a refused write, reads the binding again and says nothing would be taken back once the Machine is no longer held, with confirm off', async () => {
    const allocations: unknown[] = [throughReservation()];
    respond({ current: stored(undefined, 'Retain'), allocations, patch: () => { allocations[0] = throughReservation({ phase: 'Releasing' }); return Response.json({ error: 'the object has been modified' }, { status: 409 }); } });
    mockResult({ data: [leftRunning] });
    const dialog = await openTakeBack();
    const confirm = within(dialog).getByRole('button', { name: 'Take back' });
    await waitFor(() => expect(confirm).not.toBeDisabled());
    fireEvent.click(confirm);
    expect(await within(dialog).findByTestId('fleet-plugin-reserve-changed')).toHaveTextContent('Changed by someone else. Reloaded.');
    await waitFor(() => expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Nothing would be taken back\.$/));
    expect(within(dialog).getByRole('button', { name: 'Take back' })).toBeDisabled();
    expect(writes('PATCH')).toHaveLength(1);
  });

  it('writes nothing to take back when the live read shows the Machine is not one a reservation bound', async () => {
    // The row was read while the Machine looked reserved-only; the live allocation says it came through an ordinary offering.
    respond({ current: stored(undefined, 'Retain'), allocations: [allocation] });
    mockResult({ data: [{ ...leftRunning, machine: 'example-db', machinePhase: 'Active', machineReservedOnly: true, machineConsumer: allocation.spec.consumerRef, machineProject: PROJECT }] });
    const dialog = await openTakeBack();
    expect(within(dialog).getByTestId('fleet-plugin-reserve-consequence')).toHaveTextContent(/^Nothing would be taken back\.$/);
    expect(within(dialog).getByTestId('fleet-plugin-reserve-machine-changed')).toHaveTextContent('Changed since you opened it: example-db is no longer as it was.');
    expect(within(dialog).getByRole('button', { name: 'Take back' })).toBeDisabled();
    expect(writes('PATCH')).toHaveLength(0);
  });

  it('starts a new reservation from keeping the Machine running, and writes that, even when take-back was left stored on the server', async () => {
    respond({ current: stored(undefined, 'Reclaim') });
    mockResult({ data: [{ ...registered, reservedFor: undefined, reclaimOnRelease: true }] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    await rowAction('Example server 01', 'Reserve…');
    const dialog = await screen.findByRole('dialog');
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(trigger).not.toBeDisabled());
    expect(within(dialog).getByRole('switch', { name: TAKE_BACK_SWITCH })).not.toBeChecked();
    openSelect(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    await pressReserve(dialog);
    await screen.findByTestId('fleet-plugin-result');
    expect(patchBodies()).toEqual([{ metadata: { resourceVersion: '7' }, spec: { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT }, reservationReleasePolicy: 'Retain' } }]);
  });

  it('names a third Machine apart from two the server was taken back from', async () => {
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [reservedOffering()], error: null, isPending: false } as never);
    const message = "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again.";
    const taken = (name: string) => ({ ...projectMachine(name, RESERVED), status: { phase: 'Pending', conditions: [{ type: 'Bound', status: 'False', reason: 'ReclaimedByProvider', message }, { type: 'Ready', status: 'False', reason: 'ReclaimedByProvider', message }] } });
    respond({ current: live(PROJECT), machines: [taken(delivered()), taken(delivered(PROJECT, 1))] });
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    await waitFor(async () => expect(await menuActions('Example server 01')).toContain('Deliver a machine…'));
    await rowAction('Example server 01', 'Deliver a machine…');
    const dialog = await screen.findByRole('dialog');
    const create = await within(dialog).findByRole('button', { name: 'Deliver' });
    await waitFor(() => expect(create).not.toBeDisabled());
    fireEvent.click(create);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Created Machine ${delivered(PROJECT, 2)} for Example server 01`);
    expect(machineBody().metadata.name).toBe(delivered(PROJECT, 2));
  });

  it('shows no take-back mark or hint on a server reserved for nobody, whatever release choice is stored on it', async () => {
    // Free, and with a Machine left running on it.
    for (const server of [{ ...registered, reservedFor: undefined }, leftRunning]) {
      mockResult({ data: [{ ...server, reclaimOnRelease: true }] });
      const page = renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      await within(table).findByRole('link', { name: 'Example server 01' });
      expect(within(table).queryByTestId('fleet-plugin-capacity-reclaim')).toBeNull();
      expect(table).not.toHaveTextContent(/taken back/i);
      expect(within(table).getByTestId('fleet-plugin-capacity-state')).not.toHaveAccessibleName(/taken back when/i);
      page.unmount();
    }
  });

  it('marks a reservation that takes the server back when it ends, with the reason in a popover, and leaves the default unmarked', async () => {
    mockResult({ data: [{ ...registered, reclaimOnRelease: true }, { ...base, name: 'example-capacity-kept', reservedFor: PROJECT }] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByRole('link', { name: 'Example server 01' });
    const marks = within(table).getAllByTestId('fleet-plugin-capacity-reclaim');
    expect(marks).toHaveLength(1);
    expect(row(table, 'Example server 01')).toContainElement(marks[0]);
    expect(marks[0]).toHaveAccessibleName(/^Taken back when the reservation ends: /);
    fireEvent.click(marks[0]);
    expect(await screen.findByTestId('fleet-plugin-capacity-reclaim-popover')).toHaveTextContent('When this reservation is released or moved, the server is taken back from the Machine using it.');
    // No column of its own.
    expect(within(table).getAllByRole('columnheader').map((h) => h.textContent?.trim())).toEqual(['', 'Server', 'Stage', 'Health', 'Where', 'Hardware', 'Operation', 'Customer', 'Offering', 'Next step'].map((name) => expect.stringMatching(new RegExp(`^${name}`))));
  });

  it('says in the state popover when taking the server back is under way, or was refused, as Fleet\'s summary says it', async () => {
    const refused = throughReservation({ phase: 'Active', conditions: [{ type: 'Reclaimed', status: 'False', reason: 'ReleaseUnproven' }] });
    respond({ allocations: [refused] });
    mockResult({ data: [{ ...inUse, reservedFor: undefined, reclaimOnRelease: true }] });
    mockSummaries([heldSummary({ stage: 'InUse', health: 'NeedsAction', summary: `Used by example-db in ${PROJECT}. Taking it back was refused: Fleet cannot show that nothing ran on it.` })]);
    const first = renderPage();
    let table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByRole('link', { name: 'Example server 01' });
    let state = within(row(table, 'Example server 01')).getByTestId('fleet-plugin-capacity-state');
    await waitFor(() => expect(state).toHaveAccessibleName('Needs action: Used by example-db in Example Org / Edge. Taking it back was refused: Fleet cannot show that nothing ran on it.'));
    first.unmount();
    respond({ allocations: [throughReservation({ phase: 'Releasing', conditions: [{ type: 'Reclaimed', status: 'True', reason: 'ReservationReleased' }] })] });
    mockSummaries([heldSummary({ stage: 'Releasing', summary: `Being taken back from example-db in ${PROJECT} because its reservation was removed.`, heldBy: { type: 'Release', project: PROJECT, allocationPhase: 'Releasing' } })]);
    renderPage();
    table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByRole('link', { name: 'Example server 01' });
    state = within(row(table, 'Example server 01')).getByTestId('fleet-plugin-capacity-state');
    await waitFor(() => expect(state).toHaveAccessibleName('OK: Being taken back from example-db in Example Org / Edge because its reservation was removed.'));
  });

  it('offers Deliver a machine on a reserved server whose project\'s only Machine was taken back, and names the new one apart from it', async () => {
    vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [reservedOffering()], error: null, isPending: false } as never);
    const message = "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again.";
    // It holds the name the server's Machine takes, and the class, but never binds again.
    const taken = { ...projectMachine(delivered(), RESERVED), status: { phase: 'Pending', conditions: [{ type: 'Bound', status: 'False', reason: 'ReclaimedByProvider', message }, { type: 'Ready', status: 'False', reason: 'ReclaimedByProvider', message }] } };
    respond({ current: live(PROJECT), machines: [taken] });
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machines?'))).toBe(true));
    await waitFor(async () => expect(await menuActions('Example server 01')).toContain('Deliver a machine…'));
    await rowAction('Example server 01', 'Deliver a machine…');
    const dialog = await screen.findByRole('dialog');
    const create = await within(dialog).findByRole('button', { name: 'Deliver' });
    await waitFor(() => expect(create).not.toBeDisabled());
    fireEvent.click(create);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Created Machine ${delivered(PROJECT, 1)} for Example server 01 in Example Org / Edge.`);
    expect(machineBody().metadata.name).toBe(delivered(PROJECT, 1));
  });

  it('finds rows by the names they show', async () => {
    mockResult({ data: [registered, ...filler] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('Example Org / Edge');
    const search = screen.getByPlaceholderText('Search servers…');
    for (const term of ['Example Org', 'example server', CAPACITY, PROJECT]) {
      fireEvent.change(search, { target: { value: term } });
      await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
      expect(within(table).getByRole('link', { name: 'Example server 01' })).toBeInTheDocument();
    }
  });

  /**
   * Renders the page under a data router whose parent route has a loader, as
   * staff-portal mounts plugins: there every search-param change runs the
   * host's loaders before the address changes. The loader can be held to stand
   * in for a slow host round trip.
   */
  function renderInHost() {
    let held = false;
    let release: (() => void) | undefined;
    const loader = vi.fn(async () => {
      if (held) await new Promise<void>((resolve) => { release = resolve; });
      return null;
    });
    const router = createMemoryRouter(
      [{ id: 'host', path: '/', loader, element: <Outlet />, children: [{ path: 'plugins/:slug', element: <CapacityList /> }, { path: 'plugins/:slug/servers', element: <CapacityList /> }, { path: 'plugins/:slug/operations', element: <CapacityList /> }] }],
      { initialEntries: [allServers('/plugins/metal-datumapis-com')] }
    );
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>);
    return {
      router,
      loader,
      query: () => new URLSearchParams(router.state.location.search).get('q'),
      hold: () => { held = true; release = undefined; },
      release: async () => { await waitFor(() => expect(release).toBeDefined()); held = false; await act(async () => release!()); },
    };
  }

  it('keeps every typed character and navigates once, after the typing pause', async () => {
    mockResult({ data: [registered, ...filler] });
    const host = renderInHost();
    const table = await screen.findByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('Example Org / Edge');
    const search = screen.getByRole('searchbox', { name: 'Search servers' });
    search.focus();
    const loads = host.loader.mock.calls.length;
    // A slow host: a navigation started now would not land while the reader types.
    host.hold();
    for (const value of ['E', 'Ex', 'Exa', 'Exam', 'Example Org']) {
      fireEvent.change(search, { target: { value } });
      expect(search).toHaveValue(value);
    }
    // No navigation, and so no host request, mid-typing.
    expect(host.loader).toHaveBeenCalledTimes(loads);
    expect(host.query()).toBeNull();
    await waitFor(() => expect(host.loader).toHaveBeenCalledTimes(loads + 1));
    await host.release();
    await waitFor(() => expect(host.query()).toBe('Example Org'));
    // One navigation for the whole query, replacing the entry rather than pushing one.
    expect(host.loader).toHaveBeenCalledTimes(loads + 1);
    expect(host.router.state.historyAction).toBe('REPLACE');
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toBe(search);
    expect(search).toHaveValue('Example Org');
    expect(search).toHaveFocus();
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
  });

  it('keeps characters typed while the host is still applying the previous search', async () => {
    mockResult({ data: [registered, ...filler] });
    const host = renderInHost();
    const table = await screen.findByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('Example Org / Edge');
    const search = screen.getByRole('searchbox', { name: 'Search servers' });
    const loads = host.loader.mock.calls.length;
    host.hold();
    fireEvent.change(search, { target: { value: 'Example' } });
    await waitFor(() => expect(host.loader).toHaveBeenCalledTimes(loads + 1));
    // The reader keeps typing while that navigation is pending; when it lands
    // with the shorter query, the box keeps what they typed since.
    fireEvent.change(search, { target: { value: 'Example Org' } });
    await host.release();
    expect(search).toHaveValue('Example Org');
    await waitFor(() => expect(host.query()).toBe('Example Org'));
    expect(search).toHaveValue('Example Org');
  });

  it('clears a pending search when Clear filters empties the address', async () => {
    mockResult({ data: [registered, ...filler] });
    const host = renderInHost();
    const table = await screen.findByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('Example Org / Edge');
    const search = screen.getByRole('searchbox', { name: 'Search servers' });
    fireEvent.change(search, { target: { value: 'Example Org' } });
    await waitFor(() => expect(host.query()).toBe('Example Org'));
    fireEvent.change(search, { target: { value: 'Example Org / E' } });
    fireEvent.click(screen.getAllByRole('button', { name: 'Clear filters' })[0]);
    await waitFor(() => expect(host.query()).toBeNull());
    // Clear remounts the search box, so read it again.
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toHaveValue('');
    // The keystroke typed before Clear does not come back after the pause.
    await new Promise((resolve) => setTimeout(resolve, SEARCH_DELAY_MS + 50));
    expect(host.query()).toBeNull();
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toHaveValue('');
  });

  it('empties the search box at Clear filters, before a slow host clears the address', async () => {
    mockResult({ data: [registered, ...filler] });
    const host = renderInHost();
    const table = await screen.findByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('Example Org / Edge');
    fireEvent.change(screen.getByRole('searchbox', { name: 'Search servers' }), { target: { value: 'Example Org' } });
    await waitFor(() => expect(host.query()).toBe('Example Org'));
    const clearButton = (await screen.findAllByRole('button', { name: 'Clear filters' }))[0];
    host.hold();
    fireEvent.click(clearButton);
    // The host is still loading, so the address keeps the old search; the box does not.
    expect(host.query()).toBe('Example Org');
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toHaveValue('');
    await host.release();
    await waitFor(() => expect(host.query()).toBeNull());
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toHaveValue('');
  });

  it('drops unapplied search text when Clear filters runs before the pause', async () => {
    mockResult({ data: [registered, ...filler] });
    const host = renderInHost();
    const table = await screen.findByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('Example Org / Edge');
    toggleFacet('stage', facetOptions('stage')[0]!.value);
    await waitFor(() => expect(new URLSearchParams(host.router.state.location.search).get('stage')).toBeTruthy());
    // The address holds no search yet; the typed text is still waiting for the pause.
    fireEvent.change(screen.getByRole('searchbox', { name: 'Search servers' }), { target: { value: 'Example' } });
    fireEvent.click(screen.getAllByRole('button', { name: 'Clear filters' })[0]);
    // Clear filters keeps the page: All servers stays open, with no filter.
    await waitFor(() => expect(host.router.state.location.search).toBe(''));
    expect(host.router.state.location.pathname).toMatch(/\/servers$/);
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toHaveValue('');
    await new Promise((resolve) => setTimeout(resolve, SEARCH_DELAY_MS + 50));
    expect(host.query()).toBeNull();
    expect(screen.getByRole('searchbox', { name: 'Search servers' })).toHaveValue('');
  });

  it('confirms deletion by the label and deletes by resource name', async () => {
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    const form = await confirmDelete('Example server 01');
    expect(screen.getByRole('dialog')).toHaveTextContent('Delete server registration Example server 01?');
    // The resource name appears once, as the record's identifier.
    expect(within(form).getByTestId('fleet-plugin-delete-identifier')).toHaveTextContent(new RegExp(`^${CAPACITY}$`));
    expect(form.textContent!.split(CAPACITY)).toHaveLength(2);
    await waitFor(() => expect(remove).toHaveBeenCalled());
    expect(remove.mock.calls[0][0]).toMatchObject({ name: CAPACITY, namespace: 'default' });
  });

  it('tells apart rows that share a label, and deletes the row that was clicked', async () => {
    // Two Devices with the same display name back two capacities.
    const UID2 = '0a1b2c3d-0000-4000-8000-000000000002';
    const CAPACITY2 = 'importer-slot-0123456789abcdef0002';
    const DEVICE2 = 'importer-0123456789abcdef4567';
    respond({ extraDevices: [deviceRecord(DEVICE2, UID2)] });
    mockResult({ data: [registered, { ...registered, name: CAPACITY2, device: DEVICE2, deviceUID: UID2 }, { ...base, name: 'example-capacity-0' }] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    const first = await within(table).findByRole('link', { name: `Example server 01 · ${CAPACITY}` });
    const second = within(table).getByRole('link', { name: `Example server 01 · ${CAPACITY2}` });
    expect(first).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${DEVICE}&namespace=default`);
    expect(second).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${DEVICE2}&namespace=default`);
    expect(screen.getByRole('button', { name: `Actions for Example server 01 · ${CAPACITY}` })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: `Actions for Example server 01 · ${CAPACITY2}` })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Actions for Example server 01' })).toBeNull();
    // A label no other row shares stays alone.
    expect(screen.getByRole('button', { name: 'Actions for example-capacity-0' })).toBeInTheDocument();

    const form = await confirmDelete(`Example server 01 · ${CAPACITY2}`, 'Example server 01');
    expect(screen.getByRole('dialog')).toHaveTextContent('Delete server registration Example server 01?');
    expect(within(form).getByTestId('fleet-plugin-delete-identifier')).toHaveTextContent(new RegExp(`^${CAPACITY2}$`));
    await waitFor(() => expect(remove).toHaveBeenCalledTimes(1));
    expect(remove.mock.calls[0][0]).toMatchObject({ name: CAPACITY2, namespace: 'default', device: DEVICE2 });
  });

  describe('one row per physical server', () => {
    // Synthetic fixture: a Device with a sale record, a server Device with
    // none (it records a BMC endpoint), a switch with neither, and a sale
    // record that names no Device.
    const UNSOLD = 'example-unsold-server';
    const unsold = { metadata: { name: UNSOLD, namespace: 'default', uid: '0a1b2c3d-0000-4000-8000-000000000003', resourceVersion: '4' }, spec: { displayName: 'Example server 02', claimRef: { name: 'plan-2' }, deviceTypeRef: { name: 'example-2u' }, identity: { model: 'example-2u', serial: 'EX-SN-0002', systemUUID: '0a1b2c3d-0000-4000-8000-0000000000aa' }, bmc: { endpoint: 'https://192.0.2.12' } } };
    const SWITCH = { metadata: { name: 'example-switch', namespace: 'default', uid: '0a1b2c3d-0000-4000-8000-000000000004' }, spec: { displayName: 'Example switch', claimRef: { name: 'plan-3' }, identity: { model: 'example-switch' } } };
    const orphan = { ...base, name: 'example-orphan-capacity', namespace: 'default', device: undefined };
    const servers = () => within(screen.getByTestId('fleet-plugin-capacity-table')).getAllByTestId('fleet-plugin-capacity-name').map((cell) => cell.textContent);

    it('lists each physical server once: with its sale record, without one, and a sale record with no Device flagged', async () => {
      respond({ extraDevices: [unsold, SWITCH] });
      mockResult({ data: [registered, orphan] });
      renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      await within(table).findByRole('link', { name: 'Example server 02' });
      expect(servers().sort()).toEqual(['Example server 01', 'Example server 02', 'example-orphan-capacity']);
      // The Device with a sale record is one row, named by its Device, with its sale actions.
      expect(within(table).getAllByText('Example server 01')).toHaveLength(1);
      expect(await menuActions('Example server 01')).toEqual(['Qualify…', 'Edit reservation…', 'Release reservation…', 'Delete…']);
      // The server Device with no sale record: health is the summary's like any server's (Unknown without one), the
      // missing sale record is a sale fact in the Offering column, registered from its Device page. Qualify, its next step, is its only row action.
      const unsoldRow = row(table, 'Example server 02');
      const state = within(unsoldRow).getByTestId('fleet-plugin-capacity-state');
      expect(state).not.toHaveTextContent(/No sale record/);
      expect(unsoldRow).toHaveTextContent('No sale record');
      expect(await menuActions('Example server 02')).toEqual(['Qualify…']);
      fireEvent.click(state);
      expect(within(await screen.findByTestId('fleet-plugin-capacity-state-popover')).getByRole('link', { name: 'Register server' })).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${UNSOLD}&namespace=default`);
      fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
      // The sale record with no Device says so on its row.
      expect(within(row(table, 'example-orphan-capacity')).getByRole('button', { name: /^No device record: Its sale record names no Device\.$/ })).toBeInTheDocument();
      // A switch is not a server.
      expect(within(table).queryByText('Example switch')).toBeNull();
    });

    it('shows a Device two sale records name once, as Fleet\'s summary reports it', async () => {
      mockResult({ data: [registered, { ...registered, name: 'example-capacity-dup' }] });
      // Fleet names no sale record on such a summary: it is found by its Device.
      const ambiguous = summary(registered, { stage: 'Reachable', health: 'Unknown', summary: `2 sale records name this Device: ${CAPACITY}, example-capacity-dup.` });
      delete ambiguous.status!.machineCapacityRef;
      mockSummaries([ambiguous]);
      renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      await within(table).findByRole('link', { name: 'Example server 01' });
      expect(servers()).toEqual(['Example server 01']);
      const state = within(row(table, 'Example server 01')).getByTestId('fleet-plugin-capacity-state');
      expect(state).toHaveAccessibleName(`Unknown: 2 sale records name this Device: ${CAPACITY}, example-capacity-dup.`);
    });

    it('lists sale records alone, and says so, when the Devices cannot be read', async () => {
      respond({ devices: 'denied', extraDevices: [unsold] });
      mockResult({ data: [registered, orphan] });
      renderPage();
      expect(await screen.findByTestId('fleet-plugin-capacity-devices-unread')).toHaveTextContent('Devices could not be read, so servers without a sale record are not listed.');
      expect(servers().sort()).toEqual([CAPACITY, 'example-orphan-capacity'].sort());
    });

    it('says the hardware models are unreadable instead of guessing which unsold Devices are servers', async () => {
      const ownFunction = { ...unsold, metadata: { ...unsold.metadata, name: 'example-own-function', uid: '0a1b2c3d-0000-4000-8000-000000000005' }, spec: { ...unsold.spec, displayName: 'Example server 03', function: 'server' } };
      respond({ models: 'denied', extraDevices: [unsold, ownFunction, SWITCH] });
      mockResult({ data: [registered] });
      renderPage();
      expect(await screen.findByTestId('fleet-plugin-capacity-models-unread')).toHaveTextContent('Hardware models could not be read, so planned slots and Devices without a sale record or a function are not listed.');
      await within(screen.getByTestId('fleet-plugin-capacity-table')).findByRole('link', { name: 'Example server 03' });
      // The sold server and the Device that says it is a server; never the unsold Device whose model decides.
      expect(servers().sort()).toEqual(['Example server 01', 'Example server 03']);
      expect(screen.queryByTestId('fleet-plugin-capacity-empty')).toBeNull();
    });

    it('narrows to one server from the address, as the Devices list links, and filters servers with no sale record by the Stage facet', async () => {
      respond({ extraDevices: [unsold] });
      mockResult({ data: [registered, orphan] });
      const { unmount } = renderPage(`/plugins/metal-datumapis-com?server=device:default/${UNSOLD}`);
      await screen.findByRole('link', { name: 'Example server 02' });
      expect(servers()).toEqual(['Example server 02']);
      unmount();
      renderPage(`/plugins/metal-datumapis-com?server=device:default/${DEVICE}`);
      await screen.findByRole('link', { name: 'Example server 01' });
      expect(servers()).toEqual(['Example server 01']);
      fireEvent.click(screen.getAllByRole('button', { name: 'Clear filters' })[0]);
      await screen.findByRole('link', { name: 'Example server 02' });
      expect(servers()).toHaveLength(3);
      chooseFacet('stage', 'No sale record');
      expect(servers()).toEqual(['Example server 02']);
    });

    it('opens only the Device a link names when a sale record with no Device has the same name', async () => {
      // Device default/node-a is a server with no sale record. A sale record
      // also called node-a names a Device the inventory does not hold.
      const nodeA = { ...unsold, metadata: { ...unsold.metadata, name: 'node-a', uid: '0a1b2c3d-0000-4000-8000-000000000005' }, spec: { ...unsold.spec, displayName: 'Example node A' } };
      const sameName = { ...base, name: 'node-a', namespace: 'default', device: 'example-other-device' };
      respond({ extraDevices: [nodeA] });
      mockResult({ data: [registered, sameName] });
      const { unmount } = renderPage('/plugins/metal-datumapis-com?server=device:default/node-a');
      await screen.findByRole('link', { name: 'Example node A' });
      expect(servers()).toEqual(['Example node A']);
      unmount();
      // The sale record keeps a link of its own, which never opens the Device.
      const second = renderPage('/plugins/metal-datumapis-com?server=capacity:default/node-a');
      await waitFor(() => expect(servers()).toEqual(['node-a']));
      // A bare name, as the first version of the link wrote it, opens neither.
      second.unmount();
      renderPage('/plugins/metal-datumapis-com?server=node-a');
      await waitFor(() => expect(screen.getByTestId('fleet-plugin-capacity-no-match')).toBeInTheDocument());
    });

    it('finds a server with no sale record by search, applied after the typing pause', async () => {
      respond({ extraDevices: [unsold] });
      mockResult({ data: [registered, orphan] });
      renderPage();
      await screen.findByRole('link', { name: 'Example server 02' });
      fireEvent.change(screen.getByRole('searchbox', { name: 'Search servers' }), { target: { value: 'server 02' } });
      expect(servers()).toHaveLength(3);
      await waitFor(() => expect(servers()).toHaveLength(1));
      expect(servers()).toEqual(['Example server 02']);
    });
  });

  it('names capacity that records no Device incarnation by its own name', async () => {
    // A second Device with the same display name; its sale record records no incarnation.
    const OTHER = 'importer-0123456789abcdef0456';
    respond({ extraDevices: [deviceRecord(OTHER, '0a1b2c3d-0000-4000-8000-000000000002')] });
    mockResult({ data: [registered, { ...registered, name: 'example-capacity-01', device: OTHER, deviceUID: undefined }] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByRole('link', { name: 'Example server 01' });
    expect(within(table).getByRole('link', { name: 'example-capacity-01' })).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${OTHER}&namespace=default`);
    expect(within(table).getAllByText('Example server 01')).toHaveLength(1);
  });

  describe('the Hardware column', () => {
    // Synthetic: a GPU model whose catalog entry declares its GPUs and height, and an unsold server of it.
    const GPU_MODEL = { kind: 'DeviceType', metadata: { name: 'example-gpu-8u', namespace: 'default' }, spec: { displayName: 'EX-8000-GPU', model: 'EX-8000-GPU', class: 'server', modelShape: { heightUnits: 8 }, hardware: { cpuSockets: 2, gpus: { count: 8, model: 'NVIDIA B200' } } } };
    const gpuServer = { metadata: { name: 'example-gpu-server', namespace: 'default', uid: '0a1b2c3d-0000-4000-8000-000000000006', resourceVersion: '4' }, spec: { displayName: 'Example GPU server', claimRef: { name: 'plan-6' }, deviceTypeRef: { name: 'example-gpu-8u' }, identity: { model: 'EX-8000-GPU', serial: 'EX-SN-0006', systemUUID: '0a1b2c3d-0000-4000-8000-0000000000bb' }, bmc: { endpoint: 'https://192.0.2.16' } } };
    const hardwareCell = (table: HTMLElement, name: string) => within(row(table, name)).getByTestId('fleet-plugin-server-hardware');
    const headers = (table: HTMLElement) => within(table).getAllByRole('columnheader').map((h) => h.textContent?.trim());

    const offerProfiles = (...allowed: string[]) => vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [reservedOffering({ allowedProfiles: allowed })], error: null, isPending: false } as never);
    const names = () => within(screen.getByTestId('fleet-plugin-capacity-table')).queryAllByTestId('fleet-plugin-capacity-name').map((cell) => cell.textContent);
    const search = (value: string) => fireEvent.change(screen.getByRole('searchbox', { name: 'Search servers' }), { target: { value } });

    it('says what each server is, from the best source, after Where, with each source in text a screen reader reads', async () => {
      offerProfiles(PROFILES[0].name);
      respond({ models: [SERVER_MODEL, GPU_MODEL], extraDevices: [gpuServer] });
      mockResult({ data: [registered] });
      renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      await within(table).findByRole('link', { name: 'Example GPU server' });
      expect(headers(table).indexOf('Hardware')).toBeGreaterThan(headers(table).indexOf('Where'));
      expect(headers(table)).not.toContain('Model');
      // Reported: the sale record's hardware, named by the one profile it fits that its offering sells.
      const reported = hardwareCell(table, 'Example server 01');
      expect(reported).toHaveTextContent(/^general-purpose-24c-128g \(matching profile\) · 2× CPU · 24 cores · 128 GiB/);
      expect(reported.querySelectorAll('[data-observed]')).toHaveLength(3);
      expect(reported).not.toHaveAttribute('aria-label');
      // Declared: what the catalog says the model is, in italics, each value saying so, with the part number last.
      const declared = await waitFor(() => { const cell = hardwareCell(table, 'Example GPU server'); expect(cell).toHaveTextContent(/8U · EX-8000-GPU$/); return cell; });
      expect(declared).toHaveTextContent('8× B200 (declared for this model) · 2× CPU (declared for this model) · 8U · EX-8000-GPU');
      expect([...declared.querySelectorAll('.sr-only')].map((hidden) => hidden.textContent)).toEqual([' (declared for this model)', ' (declared for this model)']);
      // Only the height reads plain: it is the model's shape, not a claim about what is inside.
      expect([...declared.querySelectorAll('[data-observed]')].map((part) => part.firstChild?.textContent)).toEqual(['8U']);
      expect([...declared.querySelectorAll('[data-source="model"]')].map((part) => part.firstChild?.textContent)).toEqual(['8× B200', '2× CPU']);
      // The tooltip, one line per source, opens from the keyboard.
      expect(declared).toHaveAttribute('tabindex', '0');
      act(() => declared.focus());
      expect((await screen.findAllByText(/Declared for this model: 8× B200 \(NVIDIA B200\) · 2× CPU/)).length).toBeGreaterThan(0);
    });

    it('names a server known only by its ID with its model, once, and shows its serial number beside its place', async () => {
      const bare = { ...gpuServer, metadata: { ...gpuServer.metadata, name: 'k7m2x9q4ab' }, spec: { ...gpuServer.spec, displayName: undefined } };
      respond({ models: [SERVER_MODEL, GPU_MODEL], extraDevices: [bare] });
      mockResult({ data: [registered] });
      renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      const shown = 'EX-8000-GPU · k7m2x9q4ab';
      await within(table).findByRole('link', { name: shown });
      expect(headers(table).indexOf('Serial')).toBe(headers(table).indexOf('Where') + 1);
      expect(within(row(table, shown)).getByTestId('fleet-plugin-server-serial')).toHaveTextContent('EX-SN-0006');
      // The model is in the name, so the Hardware cell leaves it out.
      await waitFor(() => expect(hardwareCell(table, shown)).toHaveTextContent(/8U$/));
      expect(screen.getByRole('button', { name: `Actions for ${shown}` })).toBeInTheDocument();
      search('ex-sn-0006');
      await waitFor(() => expect(names()).toEqual([shown]));
    });

    it('names a matching profile only from those the server\'s offering sells, and only when one fits', async () => {
      const twin = { ...PROFILES[0], name: 'example-twin-profile' };
      const cases: { allowed?: string[]; profiles?: typeof PROFILES; named?: string }[] = [
        { allowed: [PROFILES[0].name], named: PROFILES[0].name },
        // No offering sells it: no guess.
        { allowed: undefined },
        // The offering sells only a profile the hardware does not fit.
        { allowed: ['example-other-profile'] },
        // Two profiles fit: neither is named.
        { allowed: [PROFILES[0].name, twin.name], profiles: [...PROFILES, twin] },
      ];
      for (const { allowed, profiles, named } of cases) {
        if (allowed) offerProfiles(...allowed);
        else vi.mocked(api.useMachineOfferings).mockReturnValue({ data: [], error: null, isPending: false } as never);
        vi.mocked(api.useMachineProfiles).mockReturnValue({ data: profiles ?? PROFILES, error: null, isPending: false } as never);
        mockResult({ data: [registered] });
        const view = renderPage();
        const table = screen.getByTestId('fleet-plugin-capacity-table');
        await within(table).findByRole('link', { name: 'Example server 01' });
        const profile = within(hardwareCell(table, 'Example server 01')).queryByTestId('fleet-plugin-server-hardware-profile');
        if (named) expect(profile, String(allowed)).toHaveTextContent(named);
        else expect(profile, String(allowed)).toBeNull();
        view.unmount();
      }
    });

    it('names the profile the BMC\'s report fits while commissioning has reported no hardware, and says so', async () => {
      offerProfiles(PROFILES[0].name);
      // 24 cores and 128 GiB, as PROFILES[0] asks; the BMC reads no architecture, so the processor family names it.
      const bmcServer = { metadata: { name: 'example-bmc', namespace: 'default', uid: 'uid-bmc' }, spec: { displayName: 'Example BMC server', claimRef: { name: 'plan' }, identity: { model: 'example' } }, status: { discovery: { inventory: { systems: [{ id: 'Self', processors: { model: 'Intel Xeon Example 6430', sockets: 2, cores: 24 }, memoryMiB: 128 * 1024 }] } } } };
      respond({ extraDevices: [bmcServer] });
      mockResult({ data: [{ ...registered, name: 'example-bmc-capacity', device: 'example-bmc', deviceUID: 'uid-bmc', hardware: { cpu: {}, memory: {} } }] });
      renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      await within(table).findByRole('link', { name: 'Example BMC server' });
      const profile = await within(hardwareCell(table, 'Example BMC server')).findByTestId('fleet-plugin-server-hardware-profile');
      expect(profile).toHaveTextContent(`${PROFILES[0].name} (matching profile per BMC)`);
    });

    it('marks an expected profile the reported hardware does not fit', async () => {
      const bigger = { ...PROFILES[0], name: 'example-64c', spec: { ...PROFILES[0].spec, cpu: { architecture: 'amd64', cores: 64 } } };
      vi.mocked(api.useMachineProfiles).mockReturnValue({ data: [...PROFILES, bigger], error: null, isPending: false } as never);
      mockResult({ data: [{ ...registered, expectedProfile: 'example-64c' }, { ...registered, name: 'example-fits', device: undefined, expectedProfile: PROFILES[0].name }] });
      renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      await within(table).findByRole('link', { name: 'Example server 01' });
      const misfit = within(hardwareCell(table, 'Example server 01')).getByTestId('fleet-plugin-server-hardware-profile');
      expect(misfit).toHaveAttribute('data-mismatch');
      expect(misfit).toHaveTextContent('example-64c (The reported hardware does not fit profile example-64c.)');
      const fits = within(hardwareCell(table, 'example-fits')).getByTestId('fleet-plugin-server-hardware-profile');
      expect(fits).not.toHaveAttribute('data-mismatch');
      expect(fits).toHaveTextContent(`${PROFILES[0].name} (expected profile)`);
    });

    it('groups by the hardware value alone: GPUs and height, or sockets, cores, memory and height', async () => {
      respond({ models: [SERVER_MODEL, GPU_MODEL], extraDevices: [gpuServer] });
      mockResult({ data: [registered] });
      renderPage('/plugins/metal-datumapis-com?group=hardware');
      await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-server-group-title').map((title) => title.textContent).sort()).toEqual(['2× CPU · 24 cores · 128 GiB', '8× B200 · 8U']));
    });

    it('finds a server by its GPU model, never by the tooltip\'s words about sources', async () => {
      respond({ models: [SERVER_MODEL, GPU_MODEL], extraDevices: [gpuServer] });
      mockResult({ data: [registered] });
      renderPage();
      await screen.findByRole('link', { name: 'Example GPU server' });
      search('b200');
      await waitFor(() => expect(names()).toEqual(['Example GPU server']));
      for (const word of ['declared', 'reported']) {
        search(word);
        await waitFor(() => expect(screen.getByTestId('fleet-plugin-capacity-no-match')).toBeInTheDocument());
      }
    });

    it('names the expected profile in Offering when no offering sells the server, with the reason in its tooltip', async () => {
      mockResult({ data: [{ ...registered, pool: undefined, expectedProfile: 'gpu-large' }] });
      renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      await within(table).findByRole('link', { name: 'Example server 01' });
      expect(hardwareCell(table, 'Example server 01')).toHaveTextContent(/^gpu-large \(expected profile\) · /);
      const offering = within(row(table, 'Example server 01')).getByTestId('fleet-plugin-server-offering-profile');
      expect(offering).toHaveTextContent(/^gpu-large: No offering sells it\. Expected from profile gpu-large\.$/);
      expect(offering).toHaveAttribute('tabindex', '0');
    });

    it('leaves out Customer and Offering when no listed server has one', async () => {
      // No profile either: a profile the server is expected to fit, or fits, would read in Offering.
      vi.mocked(api.useMachineProfiles).mockReturnValue({ data: [], error: null } as never);
      respond({ extraDevices: [gpuServer], models: [SERVER_MODEL, GPU_MODEL] });
      mockResult({ data: [{ ...registered, reservedFor: undefined, reservedForRef: undefined, pool: undefined }] });
      renderPage();
      const table = screen.getByTestId('fleet-plugin-capacity-table');
      await within(table).findByRole('link', { name: 'Example GPU server' });
      expect(headers(table)).not.toContain('Offering');
      expect(headers(table).some((header) => header?.startsWith('Customer'))).toBe(false);
      expect(headers(table)).toContain('Hardware');
    });

    it('keeps the same columns while search and filters narrow the list', async () => {
      respond({ models: [SERVER_MODEL, GPU_MODEL], extraDevices: [gpuServer] });
      mockResult({ data: [registered] });
      renderPage();
      await screen.findByRole('link', { name: 'Example GPU server' });
      const before = headers(screen.getByTestId('fleet-plugin-capacity-table'));
      expect(before.some((header) => header?.startsWith('Customer'))).toBe(true);
      // Only the unsold GPU server is left, which has no customer and no offering: the columns stay.
      search('b200');
      await waitFor(() => expect(names()).toEqual(['Example GPU server']));
      expect(headers(screen.getByTestId('fleet-plugin-capacity-table'))).toEqual(before);
    });

    it('pins the checkbox and the Server name on the left, and Next step on the right, in the paged and the grouped table', async () => {
      respond({ models: [SERVER_MODEL, GPU_MODEL], extraDevices: [gpuServer] });
      mockResult({ data: [registered] });
      for (const entry of ['/plugins/metal-datumapis-com', '/plugins/metal-datumapis-com?group=hardware']) {
        const view = renderPage(entry);
        await screen.findByRole('link', { name: 'Example GPU server' });
        const table = screen.getByTestId('fleet-plugin-capacity-table');
        const frame = table.classList.contains('fleet-server-pins') ? table : table.querySelector('.fleet-server-pins');
        expect(frame, entry).not.toBeNull();
        expect(within(table).getByRole('columnheader', { name: 'Server' }).querySelector('[data-pin="name"]'), entry).not.toBeNull();
        expect(within(table).getByRole('columnheader', { name: 'Next step' }).querySelector('[data-pin="next"]'), entry).not.toBeNull();
        const tr = row(table, 'Example GPU server');
        expect(tr.querySelector('td [data-pin="name"]'), entry).not.toBeNull();
        expect(tr.querySelector('td [data-pin="next"]'), entry).not.toBeNull();
        expect(tr.querySelector('td [role="checkbox"]'), entry).not.toBeNull();
        view.unmount();
      }
      // The stylesheet pins by those marks, whatever column they land in.
      const css = readFileSync('src/components/server-list.css', 'utf8');
      for (const rule of [/td:has\(\[role="checkbox"\]\)[^{]*\{[^}]*position:sticky; left:0/, /td:has\(\[data-pin="name"\]\)[^{]*\{[^}]*position:sticky; left:0/, /td:has\(\[data-pin="next"\]\)[^{]*\{[^}]*position:sticky; right:0/]) expect(css).toMatch(rule);
      // Next step pins only once the table frame itself is wide enough, and only a table with Next step loses its edge fade.
      expect(css).toMatch(/@container fleet-servers \(min-width:900px\) \{\s*\.fleet-server-pins th:has\(\[data-pin="next"\]\)/);
      expect(css).not.toMatch(/@media[^{]*\{\s*[^}]*data-pin="next"/);
      expect(css).toMatch(/\.fleet-server-pins:has\(\[data-pin="next"\]\)\[data-scroll-more\]::after \{ display:none; \}/);
      expect(css).not.toMatch(/\.fleet-server-pins\[data-scroll-more\]::after/);
    });
  });
});

describe('bulk actions (slice P3)', () => {
  const bar = () => screen.getByTestId('fleet-plugin-bulk-bar');
  const actionsButton = () => within(bar()).getByTestId('fleet-plugin-bulk-actions');
  /** Opens the bar's Actions menu from the keyboard, as Enter on its trigger does. */
  const openActions = async () => {
    fireEvent.keyDown(actionsButton(), { key: 'Enter' });
    return screen.findByRole('menu', { name: /^Actions \(/ });
  };

  it('selects rows into one selection that the bar counts, keeps it across filters, and clears it', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    expect(bar()).toHaveAttribute('data-count', '0');
    // With nothing selected, no action can start.
    expect(actionsButton()).toBeDisabled();
    expect(actionsButton()).toHaveTextContent('Actions (0)');
    const boxes = screen.getAllByTestId('fleet-plugin-select-row');
    fireEvent.click(boxes[0]);
    fireEvent.click(boxes[1]);
    expect(bar()).toHaveAttribute('data-count', '2');
    expect(actionsButton()).toBeEnabled();
    expect(actionsButton()).toHaveTextContent('Actions (2)');
    // A filter that hides a selected row keeps it selected.
    chooseFacet('health', 'Needs action');
    expect(bar()).toHaveAttribute('data-count', '2');
    fireEvent.click(within(bar()).getByRole('button', { name: 'Clear' }));
    expect(bar()).toHaveAttribute('data-count', '0');
  });

  it('opens with every listed server selected from the rack page\'s link, and shows the slices not built yet as disabled with their reason', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage('/plugins/metal-datumapis-com?tab=all&stage=qualified&select=shown');
    const listed = within(screen.getByTestId('fleet-plugin-capacity-table')).getAllByRole('row').length - 1;
    await waitFor(() => expect(bar()).toHaveAttribute('data-count', String(listed)));
    expect(listed).toBeGreaterThan(0);
    const menu = await openActions();
    const qualify = within(menu).getByTestId('fleet-plugin-bulk-qualify');
    expect(qualify).toHaveAttribute('aria-disabled', 'true');
    expect(qualify).toHaveAccessibleDescription('Bulk qualification comes with slice 13.');
    expect(qualify).toHaveTextContent('Bulk qualification comes with slice 13.');
  });

  it('holds only the count, Clear and one Actions menu grouped Sale, Power and Lifecycle', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const boxes = screen.getAllByTestId('fleet-plugin-select-row');
    [0, 1, 2].forEach((index) => fireEvent.click(boxes[index]));
    expect(within(bar()).getAllByRole('button').map((button) => button.textContent)).toEqual(['Clear', 'Actions (3)']);
    const menu = await openActions();
    const groups = within(menu).getAllByRole('group').map((group) => ({
      name: group.getAttribute('aria-labelledby') && document.getElementById(group.getAttribute('aria-labelledby')!)?.textContent,
      items: within(group).getAllByRole('menuitem').map((item) => `${item.firstElementChild?.textContent ?? ''}${item.getAttribute('aria-disabled') === 'true' ? ' (disabled)' : ''}`),
    }));
    expect(groups).toEqual([
      { name: 'Sale', items: ['Put up for sale', 'Take off sale'] },
      { name: 'Power', items: ['On (disabled)', 'Force off (disabled)', 'Force restart (disabled)', 'Cycle (disabled)'] },
      { name: 'Lifecycle', items: ['Qualify (disabled)', 'Retry discovery (disabled)', 'Retire (disabled)'] },
    ]);
    // This role has no power operator permission: each power item is disabled with that reason, readable under it.
    const cycle = within(menu).getByTestId('fleet-plugin-bulk-power-PowerCycle');
    expect(cycle).toHaveAccessibleDescription(/^(Power operator permission is not available\.|Checking permission…)$/);
    expect(cycle.querySelector('.fleet-row-menu-reason')).toHaveTextContent(/permission/);
    // A sale item opens the bulk dialog for the selection.
    fireEvent.click(within(menu).getByTestId('fleet-plugin-bulk-takeOff'));
    expect(await screen.findByTestId('fleet-plugin-bulk-dialog')).toHaveAttribute('data-action', 'takeOff');
    expect(screen.getByRole('dialog', { name: 'Take off sale · 3 servers' })).toBeInTheDocument();
    const preflight = ['change', 'done', 'skip'].map((state) => Number(screen.getByTestId(`fleet-plugin-bulk-preflight-${state}`).dataset.count));
    expect(preflight.reduce((a, b) => a + b, 0)).toBe(3);
  });

  it('sorts the selection into will change, already done and skipped before any write', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    fireEvent.click(screen.getByTestId('fleet-plugin-select-all'));
    const count = Number(bar().dataset.count);
    expect(count).toBeGreaterThan(2);
    fireEvent.click(within(await openActions()).getByTestId('fleet-plugin-bulk-takeOff'));
    const dialog = await screen.findByTestId('fleet-plugin-bulk-dialog');
    const counts = ['change', 'done', 'skip'].map((state) => Number(within(dialog).getByTestId(`fleet-plugin-bulk-preflight-${state}`).dataset.count));
    expect(counts.reduce((a, b) => a + b, 0)).toBe(count);
    expect(counts[0]).toBeGreaterThan(0);
    // Nothing can run before the server-side check: only Check is offered, and it waits for a reason.
    expect(screen.queryByTestId('fleet-plugin-bulk-run')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-bulk-check')).toBeDisabled();
  });
});
