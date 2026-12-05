import { FleetPage } from './fleet-page';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';

const fetcher = vi.fn<typeof fetch>();
afterEach(() => { fetcher.mockReset(); vi.unstubAllGlobals(); });

const BASE = '/plugins/metal-datumapis-com';
const SETUP = [['Profiles', 'profiles'], ['Offerings', 'offerings'], ['Inventory', 'inventory'], ['Catalog', 'catalog']] as const;

// Every plugin route renders a page that names itself, so a link followed shows where it went.
function renderAt(path: string) {
  vi.stubGlobal('fetch', fetcher);
  const page = (name: string) => <FleetPage testId={name}><p>{name} page</p></FleetPage>;
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/plugins/:slug" element={page('Servers')} />
        <Route path="/plugins/:slug/machines" element={page('Machines')} />
        {SETUP.map(([name, route]) => <Route key={route} path={`/plugins/:slug/${route}`} element={page(name)} />)}
      </Routes>
    </MemoryRouter>
  );
}

const openMore = () => {
  const trigger = screen.getByTestId('fleet-plugin-more');
  fireEvent.keyDown(trigger, { key: 'Enter' });
  return screen.getByRole('menu');
};

describe('FleetPage tabs', () => {
  it('shows two tabs, Servers and Machines, without counts, and one More menu', () => {
    renderAt(BASE);
    expect(screen.getAllByRole('tab').map((tab) => tab.textContent)).toEqual(['Servers', 'Machines']);
    expect(screen.getByRole('tab', { name: 'Servers' })).toHaveAttribute('data-state', 'active');
    expect(screen.getByRole('tab', { name: 'Servers' }).closest('a')).toHaveAttribute('href', BASE);
    expect(screen.getByRole('tab', { name: 'Machines' }).closest('a')).toHaveAttribute('href', `${BASE}/machines`);
    expect(screen.getByTestId('fleet-plugin-more')).toHaveTextContent(/^More$/);
    expect(screen.getByTestId('fleet-plugin-more')).toHaveAccessibleName('More');
    expect(screen.getByTestId('fleet-plugin-more')).not.toHaveAttribute('data-active');
    expect(document.querySelector('.fleet-tab-count')).toBeNull();
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('marks Machines active on the Machines page', () => {
    renderAt(`${BASE}/machines?project=example-project-alpha`);
    expect(screen.getByRole('tab', { name: 'Machines' })).toHaveAttribute('data-state', 'active');
    expect(screen.getByRole('tab', { name: 'Servers' })).toHaveAttribute('data-state', 'inactive');
  });

  it.each(SETUP)('reaches %s from the More menu', (name, route) => {
    renderAt(BASE);
    const menu = openMore();
    expect(within(menu).getAllByRole('menuitem').map((item) => item.textContent)).toEqual(SETUP.map(([label]) => label));
    const item = within(menu).getByRole('menuitem', { name });
    expect(item).toHaveAttribute('href', `${BASE}/${route}`);
    fireEvent.click(item);
    expect(screen.getByText(`${name} page`)).toBeInTheDocument();
  });

  it.each(SETUP)('opens %s by deep link, named on the menu trigger, with no tab active', (name, route) => {
    renderAt(`${BASE}/${route}?kind=Device`);
    expect(screen.getByText(`${name} page`)).toBeInTheDocument();
    const trigger = screen.getByTestId('fleet-plugin-more');
    expect(trigger).toHaveTextContent(new RegExp(`^${name}$`));
    // Named as the menu it opens, with the page open now.
    expect(trigger).toHaveAccessibleName(`More: ${name}`);
    expect(trigger).toHaveAttribute('data-active', 'true');
    for (const tab of screen.getAllByRole('tab')) expect(tab).toHaveAttribute('data-state', 'inactive');
    expect(within(openMore()).getByRole('menuitem', { name })).toHaveAttribute('aria-current', 'page');
  });

  it('titles a page with no heading of its own, and leaves Inventory to title itself', () => {
    const { unmount } = render(<MemoryRouter initialEntries={[BASE]}><Routes><Route path="/plugins/:slug" element={<FleetPage heading testId="servers"><p /></FleetPage>} /></Routes></MemoryRouter>);
    expect(screen.getByRole('heading', { level: 1, name: 'Bare Metal' })).toBeInTheDocument();
    unmount();
    renderAt(`${BASE}/inventory`);
    expect(screen.queryByRole('heading', { level: 1 })).toBeNull();
  });
});
