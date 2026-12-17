import type { ReactNode } from 'react';
import './physical-inventory.css';
import './fleet-page.css';

/** Lists shorter than this are scanned by eye, so they show no search box. */
export const SEARCH_MIN_ROWS = 10;

// The frame every provider page shares. The host's left rail carries the
// plugin's navigation (the `items` of its `portal.nav/platform` entry), so the
// page draws no tabs of its own: a page with a title shows it as its heading,
// with the page's action at the right end of the same row. Inventory titles
// itself below its category switcher, so it passes no title. staff-portal adds no padding around plugin pages, so this pads
// itself like the host's pages (p-6).
export function FleetPage({
  testId,
  title,
  actions,
  className,
  children,
}: {
  testId: string;
  /** Extra classes on the page's frame, such as a surface behind its cards. */
  className?: string;
  /** The page's visible heading, named like its item in the host rail. */
  title?: string;
  actions?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div data-testid={testId} className={['fleet-page-surface flex min-w-0 flex-col gap-3 p-4', className].filter(Boolean).join(' ')}>
      {(title || actions) && (
        <div className="fleet-page-head">
          {title && <h1>{title}</h1>}
          {actions && <div className="fleet-page-actions">{actions}</div>}
        </div>
      )}
      {children}
    </div>
  );
}
