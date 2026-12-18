import { FleetPage } from './fleet-page';
import { render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, expect, it } from 'vitest';

// The host's left rail is the plugin's navigation, so the page frame draws a
// heading and the page's action, never tabs or a menu of other pages.
describe('FleetPage', () => {
  it('heads the page with its title, the action at the right end of the same row', () => {
    render(<MemoryRouter><FleetPage title="Servers" testId="servers" actions={<span>Register server</span>}><p>body</p></FleetPage></MemoryRouter>);
    const heading = screen.getByRole('heading', { level: 1, name: 'Servers' });
    expect(heading).toBeVisible();
    expect(heading).not.toHaveClass('sr-only');
    const row = heading.closest('.fleet-page-head') as HTMLElement;
    expect(row.querySelector('.fleet-page-actions')).toHaveTextContent('Register server');
  });

  it('draws no tabs, no menu of other pages, and no links', () => {
    render(<MemoryRouter><FleetPage title="Machines" testId="machines"><p>body</p></FleetPage></MemoryRouter>);
    expect(screen.queryByRole('tablist')).toBeNull();
    expect(screen.queryByRole('tab')).toBeNull();
    expect(screen.queryByRole('navigation')).toBeNull();
    expect(screen.queryByRole('button', { name: /More/ })).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-more')).toBeNull();
    expect(screen.queryAllByRole('link')).toHaveLength(0);
  });

  it('leaves a page with no title to head itself, as Inventory and Catalog do', () => {
    render(<MemoryRouter><FleetPage testId="inventory"><h1 className="sr-only">Devices</h1></FleetPage></MemoryRouter>);
    expect(screen.getAllByRole('heading', { level: 1 }).map(heading => heading.textContent)).toEqual(['Devices']);
    expect(document.querySelector('.fleet-page-head')).toBeNull();
  });

  it('puts every page on the muted surface, and adds a page\'s own classes to it', () => {
    render(<MemoryRouter><FleetPage testId="site" className="fleet-site-surface"><p>body</p></FleetPage></MemoryRouter>);
    expect(screen.getByTestId('site')).toHaveClass('fleet-page-surface', 'fleet-site-surface');
  });
});
