import { activePreviewPage, PreviewNav, previewPages } from './preview-nav';
import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { describe, expect, it } from 'vitest';

const BASE = '/plugins/metal-datumapis-com';
const PATHS = previewPages().map((page) => page.path);

// The standalone harness's stand-in for the host rail, drawn from the manifest.
describe('PreviewNav', () => {
  it("lists the manifest's pages as flat leaves, in rail order", () => {
    expect(previewPages().map((page) => [page.title, page.path])).toEqual([
      ['Sites', ''], ['All servers', 'servers'], ['Operations', 'operations'], ['Inventory', 'inventory'], ['Offerings', 'offerings'], ['Machines', 'machines'],
    ]);
  });

  it('lets the longest matching path win', () => {
    expect(activePreviewPage(`${BASE}/inventory/create/device`, BASE, ['', 'inventory', 'inventory/create'])).toBe('inventory/create');
    expect(activePreviewPage(`${BASE}/inventory`, BASE, ['', 'inventory', 'inventory/create'])).toBe('inventory');
  });

  it.each([
    [BASE, ''], [`${BASE}/`, ''], [`${BASE}/machines`, 'machines'], [`${BASE}/inventory/create/device`, 'inventory'],
    [`${BASE}/offerings`, 'offerings'], [`${BASE}/machinesx`, ''],
    // The old Catalog and Profiles paths are not rail items; they redirect, so no item is open while they do.
    [`${BASE}/catalog`, ''], [`${BASE}/profiles`, ''],
  ])('marks the page open at %s', (pathname, path) => {
    expect(activePreviewPage(pathname, BASE, PATHS)).toBe(path);
  });

  it('links every page under the mount and marks only the open one', () => {
    render(<MemoryRouter initialEntries={[`${BASE}/offerings`]}><Routes><Route path="/plugins/:slug" element={<PreviewNav />}><Route path="offerings" element={<p>Offerings page</p>} /></Route></Routes></MemoryRouter>);
    const links = screen.getAllByRole('link');
    expect(links.map((link) => link.getAttribute('href'))).toEqual([BASE, `${BASE}/servers`, `${BASE}/operations`, `${BASE}/inventory`, `${BASE}/offerings`, `${BASE}/machines`]);
    expect(links.filter((link) => link.getAttribute('aria-current') === 'page').map((link) => link.textContent)).toEqual(['Offerings']);
    expect(screen.getByText('Offerings page')).toBeInTheDocument();
  });
});
