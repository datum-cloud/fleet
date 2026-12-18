// The page's totals in the portal's breadcrumb row. staff-portal passes a
// plugin page `contextBarSlot`, an element at the right of the row; the totals
// render into it as compact "Label: N" pairs. A host without the slot passes
// nothing, and the page keeps its own totals instead (the Sites page's Fleet
// totals card).

import { createPortal } from 'react-dom';
import { FLEET_OVERVIEW_WORDS as W } from '../../../shared/wording';
import './context-totals.css';

/** What staff-portal passes every plugin page component. */
export interface HostPageProps {
  /** The right-hand end of the breadcrumb row; absent on a host without it. */
  contextBarSlot?: HTMLElement | null;
}

export interface ContextTotal {
  key: string;
  label: string;
  count: number;
}

const fmt = (value: number) => value.toLocaleString('en-US');

/**
 * The counts for a page: Total Sites (on the Sites page only), Total Racks and
 * Total Servers. A count left undefined is unknown, because its collection is
 * still loading or could not be read, and is left out rather than shown as 0.
 * With none known there is nothing to show.
 */
export function contextTotals({ sites, racks, servers }: { sites?: number; racks?: number; servers?: number }): ContextTotal[] | undefined {
  const totals = [
    { key: 'sites', label: W.totalSites, count: sites },
    { key: 'racks', label: W.totalRacks, count: racks },
    { key: 'servers', label: W.totalServers, count: servers },
  ].flatMap((total) => (total.count === undefined ? [] : [{ ...total, count: total.count }]));
  return totals.length ? totals : undefined;
}

/** The totals, rendered into the host's breadcrumb slot. */
export function ContextTotals({ slot, totals }: { slot: HTMLElement; totals: ContextTotal[] }) {
  return createPortal(
    <dl className="fleet-context-totals" aria-label={W.inThisView} data-testid="fleet-plugin-context-totals">
      {totals.map((total) => (
        <div key={total.key} className="fleet-context-total" data-total={total.key} data-count={total.count}>
          <dt>{total.label}:</dt>
          <dd>{fmt(total.count)}</dd>
        </div>
      ))}
    </dl>,
    slot,
  );
}
