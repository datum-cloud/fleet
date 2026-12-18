// The plugin's page list for the standalone preview harness only. In the
// portal, staff-portal nests these pages under the plugin's Infrastructure
// entry in its Operations rail, from the `items` of the manifest's
// `portal.nav/platform` entry; the harness has no host, so it draws the same
// items as one row of links above the page. Federated pages never import this.

import { useState, type ComponentType } from 'react';
import { Link, Outlet, useLocation, useOutletContext, useParams } from 'react-router';
import type { HostPageProps } from './components/context-totals';
import manifest from '../public/plugin-manifest.json';

type NavItem = { id: string; title: string; path: string };

/** The manifest's nav items, in rail order. */
export function previewPages(): NavItem[] {
  const nav = manifest.extensions.find(extension => extension.type === 'portal.nav/platform')?.properties as { items?: NavItem[] } | undefined;
  return (nav?.items ?? []).map(({ id, title, path }) => ({ id, title, path }));
}

/**
 * The page open at `pathname`, by the contract's rule: a page is open at its
 * path or below it, the longest matching path wins, and the mount root only
 * when no other page matches.
 */
export function activePreviewPage(pathname: string, base: string, paths: string[]): string {
  const rest = pathname.startsWith(base) ? pathname.slice(base.length).replace(/^\//, '') : '';
  const matches = paths.filter(path => path !== '' && (rest === path || rest.startsWith(`${path}/`)));
  return matches.sort((a, b) => b.length - a.length)[0] ?? '';
}

export function PreviewNav() {
  const { slug } = useParams();
  const { pathname } = useLocation();
  const base = `/plugins/${slug}`;
  const pages = previewPages();
  const active = activePreviewPage(pathname, base, pages.map(page => page.path));
  // staff-portal's breadcrumb row ends in an element it passes each page as contextBarSlot; the nav row stands in for it.
  const [slot, setSlot] = useState<HTMLElement | null>(null);
  return <>
    <nav className="fleet-preview-nav" aria-label="Plugin pages (preview only)">
      {pages.map(page => (
        <Link key={page.id} to={page.path ? `${base}/${page.path}` : base} aria-current={page.path === active ? 'page' : undefined}>
          {page.title}
        </Link>
      ))}
      <div ref={setSlot} className="fleet-preview-slot" />
    </nav>
    {/* staff-portal's <main>: white, a flex column filling the rest of the window; its plugin outlet is flex-1 too. */}
    <main className="fleet-preview-main"><Outlet context={slot} /></main>
  </>;
}

/** A page given the nav row's slot, as staff-portal gives it the breadcrumb row's. */
export function WithPreviewSlot({ page: Page }: { page: ComponentType<HostPageProps> }) {
  const slot = useOutletContext<HTMLElement | null>();
  return <Page contextBarSlot={slot} />;
}
