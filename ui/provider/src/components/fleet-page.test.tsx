import { FleetPage } from './fleet-page';
import { PLUGIN_ID, PROVIDER_PROJECT } from '../lib/api';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, expect, it, vi } from 'vitest';

const fetcher = vi.fn<typeof fetch>();
afterEach(() => { fetcher.mockReset(); vi.unstubAllGlobals(); });

function renderInventory(client?: QueryClient) {
  vi.stubGlobal('fetch', fetcher);
  const page = <MemoryRouter initialEntries={['/plugins/metal-datumapis-com/inventory']}><Routes><Route path="/plugins/:slug/inventory" element={<FleetPage testId="inventory"><p>Inventory</p></FleetPage>} /></Routes></MemoryRouter>;
  return render(client ? <QueryClientProvider client={client}>{page}</QueryClientProvider> : page);
}

it('shows cached counts on Inventory without reading any Bare Metal list', () => {
  const client = new QueryClient();
  client.setQueryData([PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], [{}, {}]);
  renderInventory(client);
  expect(screen.getByRole('tab', { name: /^Capacity/ })).toHaveTextContent('Capacity2');
  expect(screen.getByRole('tab', { name: /^Profiles/ })).toHaveTextContent(/^Profiles$/);
  expect(screen.getByRole('tab', { name: /^Machines/ })).toHaveTextContent(/^Machines$/);
  expect(screen.getByRole('tab', { name: /^Inventory/ })).toHaveAttribute('data-state', 'active');
  expect(screen.queryByRole('heading', { level: 1 })).toBeNull();
  expect(fetcher).not.toHaveBeenCalled();
});

it('shows the cached Machines count, marking unreadable projects, without reading any project', () => {
  const client = new QueryClient();
  client.setQueryData([PLUGIN_ID, 'consumer-machines'], [{ project: 'a', machines: [{}, {}] }, { project: 'b', error: { status: 403, message: 'forbidden' } }]);
  renderInventory(client);
  expect(screen.getByRole('tab', { name: /^Machines/ })).toHaveTextContent('Machines2+');
  expect(screen.getByRole('tab', { name: /^Machines/ }).closest('a')).toHaveAttribute('href', '/plugins/metal-datumapis-com/machines');
  expect(fetcher).not.toHaveBeenCalled();
});

it('renders the tabs without counts outside a QueryClient', () => {
  renderInventory();
  expect(screen.getAllByRole('tab').map((tab) => tab.textContent)).toEqual(['Capacity', 'Machines', 'Profiles', 'Offerings', 'Inventory', 'Catalog']);
  expect(fetcher).not.toHaveBeenCalled();
});

it('keeps the Machines count once read, the same on every tab, without a read of its own', async () => {
  vi.useFakeTimers();
  try {
    const client = new QueryClient();
    client.setQueryData([PLUGIN_ID, 'consumer-machines'], [{ project: 'a', machines: [{}, {}, {}] }]);
    const { unmount } = renderInventory(client);
    expect(screen.getByRole('tab', { name: /^Machines/ })).toHaveTextContent('Machines3');
    unmount();
    // Long after every tab has left it, the cache still holds it: never collected between tabs.
    await vi.advanceTimersByTimeAsync(60 * 60_000);
    renderLive(client);
    expect(screen.getByRole('tab', { name: /^Machines/ })).toHaveTextContent('Machines3');
    expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machines?'))).toBe(false);
  } finally {
    vi.useRealTimers();
  }
});

function renderLive(client: QueryClient) {
  vi.stubGlobal('fetch', fetcher);
  return render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/plugins/metal-datumapis-com/profiles']}><Routes><Route path="/plugins/:slug/profiles" element={<FleetPage live testId="profiles"><p>Profiles</p></FleetPage>} /></Routes></MemoryRouter></QueryClientProvider>);
}
