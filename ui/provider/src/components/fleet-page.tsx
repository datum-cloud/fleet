import { machinesHref, offeringHref, profilesHref } from '../lib/links';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@datum-cloud/datum-ui/dropdown';
import { Tabs, TabsLinkTrigger, TabsList } from '@datum-cloud/datum-ui/tabs';
import { ChevronDown } from 'lucide-react';
import type { ReactNode } from 'react';
import { Link, useLocation, useParams } from 'react-router';
import './physical-inventory.css';

/** Lists shorter than this are scanned by eye, so they show no search box. */
export const SEARCH_MIN_ROWS = 10;

type Page = { label: string; href: string };

/** The two pages staff work in, as tabs. */
export function primaryPages(base: string): Page[] {
  return [
    { label: 'Servers', href: base },
    { label: 'Machines', href: machinesHref(base) },
  ];
}

/** The setup pages, behind one menu at the end of the tab row; each keeps its own address. */
export function setupPages(base: string): Page[] {
  return [
    { label: 'Profiles', href: profilesHref(base) },
    { label: 'Offerings', href: offeringHref(base) },
    { label: 'Inventory', href: `${base}/inventory` },
    { label: 'Catalog', href: `${base}/catalog` },
  ];
}

// The menu's trigger reads "More", or the setup page open now, marked like an active tab and named "More: <page>".
function SetupMenu({ pages, current }: { pages: Page[]; current?: Page }) {
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>
        <button type="button" className="fleet-more-trigger" aria-label={current ? `More: ${current.label}` : undefined} data-active={current ? 'true' : undefined} data-testid="fleet-plugin-more">
          {current?.label ?? 'More'}
          <ChevronDown size={14} aria-hidden="true" />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="fleet-more-menu">
        {pages.map((page) => (
          <DropdownMenuItem key={page.href} asChild className="fleet-more-item">
            <Link to={page.href} aria-current={page === current ? 'page' : undefined}>{page.label}</Link>
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// One "Bare Metal" nav item with two tabs, Servers and Machines, and the
// setup pages behind one menu, so neither the Operations menu nor the tab row
// grows with every page. Every page shares this header: the tab row sits
// first, with the page's action at its right end, so switching pages never
// moves it. staff-portal adds no padding around plugin pages, so this pads
// itself like the host's pages (p-6).
export function FleetPage({
  testId,
  heading = false,
  actions,
  children,
}: {
  testId: string;
  /** Pages with no title of their own carry a hidden "Bare Metal" heading. */
  heading?: boolean;
  actions?: ReactNode;
  children: ReactNode;
}) {
  const { slug } = useParams();
  const { pathname } = useLocation();
  const base = `/plugins/${slug}`;
  // Servers is the plugin root, where the nav item points, so staff-portal
  // keeps the Operations sidebar for every page under it.
  const tabs = primaryPages(base);
  const setup = setupPages(base);
  const current = setup.find((page) => pathname.startsWith(page.href));
  const active = current ? '' : (tabs.slice(1).find((t) => pathname.startsWith(t.href))?.href ?? base);

  return (
    <div data-testid={testId} className="flex min-w-0 flex-col gap-6 p-4 sm:p-6">
      {/* Inventory pages title themselves below the tabs. */}
      {heading && <h1 className="sr-only">Bare Metal</h1>}
      <div className="fleet-tab-row">
        <div className="fleet-tab-nav">
          <Tabs value={active} className="gap-0">
            <TabsList variant="line">
              {tabs.map((tab) => (
                <TabsLinkTrigger key={tab.href} value={tab.href} href={tab.href} linkComponent={Link} className="md:py-2">
                  {tab.label}
                </TabsLinkTrigger>
              ))}
            </TabsList>
          </Tabs>
          <SetupMenu pages={setup} current={current} />
        </div>
        {actions && <div className="fleet-tab-actions">{actions}</div>}
      </div>
      {children}
    </div>
  );
}
