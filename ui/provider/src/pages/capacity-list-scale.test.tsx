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
import { chooseValue } from '../test/field-select';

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
  const router = createMemoryRouter([{ path: '/plugins/:slug', element: <CapacityList /> }], { initialEntries: [entry] });
  const view = render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
  return { ...view, router };
}

const BASE = '/plugins/metal-datumapis-com';
const total = () => Number(screen.getByTestId('fleet-plugin-server-total').textContent!.replace(/[^0-9]/g, ''));
const facet = (key: string) => screen.getAllByTestId('fleet-plugin-server-facet').find((section) => section.dataset.facet === key)!;
const options = (key: string) =>
  within(facet(key)).getAllByTestId('fleet-plugin-server-facet-count').map((count) => ({ value: count.dataset.value!, count: Number(count.textContent!.replace(/[^0-9]/g, '')) }));
const shownNames = () => within(screen.getByTestId('fleet-plugin-capacity-table')).getAllByTestId('fleet-plugin-capacity-name').map((cell) => cell.textContent);
const groupCounts = () => screen.getAllByTestId('fleet-plugin-server-group-meta').map((meta) => Number(meta.dataset.count));

/** Waits for every read the facets need: Devices, placement records and project labels. */
async function loaded(expected = 2000) {
  await waitFor(() => expect(total()).toBe(expected), { timeout: 5000 });
  await waitFor(() => expect(options('facility')).toHaveLength(5), { timeout: 5000 });
  await waitFor(() => expect(options('customer').map((o) => o.value)).toContain('Example Acme'), { timeout: 5000 });
}

/** Shows every option of a facet, past "Show more". */
function expand(key: string) {
  const more = within(facet(key)).queryByRole('button', { name: /^Show \d+ more$/ });
  if (more) fireEvent.click(more);
}

describe('Servers list at fleet scale', () => {
  it('lists the fixture: 2,000 servers over three sites and four facilities', async () => {
    renderAt(BASE);
    await loaded();
    expect(fixture.devices).toHaveLength(2000);
    expect(fixture.physical.filter((r) => r.kind === 'Site')).toHaveLength(3);
    expect(options('facility').map((o) => o.value).sort()).toEqual(['-', 'example-ams2', 'example-dfw3', 'example-dfw4', 'example-yul3']);
    // One page of the table at a time.
    expect(shownNames()).toHaveLength(50);
  }, 30_000);

  it('gives every facet option the number of servers it filters to, and each facet adds up to the list', async () => {
    renderAt(BASE);
    await loaded();
    for (const key of ['stage', 'health', 'reason', 'facility', 'model', 'offering', 'held', 'customer']) {
      expand(key);
      const listed = options(key);
      // Every server has one value under each facet but Reason, which only servers that need action or read Unknown carry.
      const sum = listed.reduce((acc, o) => acc + o.count, 0);
      if (key === 'reason') expect(sum).toBe(options('health').filter((o) => o.value !== 'ok').reduce((acc, o) => acc + o.count, 0));
      else expect(sum).toBe(2000);
      for (const option of listed) {
        const box = within(facet(key)).getAllByRole('checkbox').find((input) => input.dataset.value === option.value)!;
        act(() => fireEvent.click(box));
        expect(total(), `${key}=${option.value}`).toBe(option.count);
        act(() => fireEvent.click(box));
      }
    }
    expect(total()).toBe(2000);
  }, 120_000);

  it('counts each facet against every other filter, and the view tabs against the facets', async () => {
    const yul3 = inFacility('example-yul3');
    renderAt(`${BASE}?facility=example-yul3`);
    await loaded(yul3);
    // The facility facet still offers the other facilities, counted without its own filter.
    expect(options('facility').find((o) => o.value === 'example-dfw3')!.count).toBe(inFacility('example-dfw3'));
    // Stage counts are YUL3's alone.
    expect(options('stage').reduce((acc, o) => acc + o.count, 0)).toBe(yul3);
    const tabs = within(screen.getByTestId('fleet-plugin-server-views'));
    const viewCount = (view: string) => Number(tabs.getAllByRole('tab').find((tab) => tab.dataset.view === view)!.textContent!.replace(/[^0-9]/g, ''));
    expect(viewCount('all')).toBe(yul3);
    for (const view of ['needs-attention', 'for-sale', 'in-use', 'retiring']) {
      const expected = viewCount(view);
      act(() => fireEvent.click(tabs.getAllByRole('tab').find((tab) => tab.dataset.view === view)!));
      await waitFor(() => expect(total(), view).toBe(expected));
    }
  }, 60_000);

  it('groups by facility, rack, stage, offering and customer, with group counts that add up to the rows', async () => {
    for (const group of ['facility', 'rack', 'stage', 'offering', 'customer']) {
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
      if (group === 'rack') expect(screen.getAllByTestId('fleet-plugin-server-group-title').map((t) => t.textContent)).toContain('YUL3 › Rack A01');
      if (group === 'stage') expect(screen.getAllByTestId('fleet-plugin-server-group-title').map((t) => t.textContent)).toEqual(options('stage').map((o) => ({ received: 'Received', racked: 'Racked', reachable: 'Reachable', qualified: 'Qualified', offered: 'Offered', 'in-use': 'In use', releasing: 'Releasing', retired: 'Retired', planned: 'Planned', 'not-capacity': 'No sale record' } as Record<string, string>)[o.value]));
      // Group sizes match the facet counts for the same values.
      if (group === 'facility' || group === 'stage' || group === 'offering' || group === 'customer') {
        expand(group);
        expect([...counts].sort((a, b) => a - b)).toEqual(options(group).map((o) => o.count).sort((a, b) => a - b));
      }
      view.unmount();
    }
  }, 120_000);

  it('reproduces the same list from a copied address', async () => {
    const first = renderAt(BASE);
    await loaded();
    // Build a view by hand: a tab, two facets, a search and a grouping.
    act(() => fireEvent.click(within(screen.getByTestId('fleet-plugin-server-views')).getAllByRole('tab').find((tab) => tab.dataset.view === 'needs-attention')!));
    await waitFor(() => expect(first.router.state.location.search).toContain('view=needs-attention'));
    act(() => fireEvent.click(within(facet('facility')).getAllByRole('checkbox').find((box) => box.dataset.value === 'example-dfw3')!));
    act(() => fireEvent.click(within(facet('facility')).getAllByRole('checkbox').find((box) => box.dataset.value === 'example-ams2')!));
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
