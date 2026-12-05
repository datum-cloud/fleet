// One control for every state the Bare Metal pages explain: a server's
// capacity state, a Machine's state, an offering's or assignment's status.
// The state is a button; a tap, a click, Enter or Space opens a popover with
// the reason in plain words, the next step (a link when it leads somewhere)
// and, last and smaller, the conditions as Fleet wrote them. Nothing here
// lives only in a hover tooltip, so it is reachable by touch and keyboard.

import { Popover, PopoverContent, PopoverTrigger } from '@datum-cloud/datum-ui/popover';
import type { ReactNode } from 'react';
import { Link } from 'react-router';
import { CAPACITY_TONE_BADGE, StatusBadge, type BadgeType } from './status-badge';
import type { CapacityStateView } from '../lib/capacity-state';
import './capacity.css';

export interface StateNext {
  text: string;
  /** Where the step is done, when it is done on another page. */
  to?: string;
}

export interface StatePopoverProps {
  /** The short state: the badge or the coloured word. */
  label: ReactNode;
  /** The label as text, for the accessible name when `label` is not a string. */
  labelText?: string;
  /** A badge, or a word coloured by attention. */
  badge?: BadgeType;
  attention?: 'conflict' | 'unavailable';
  reason: ReactNode;
  /** The reason as text, for the accessible name when `reason` is not a string. */
  reasonText?: string;
  next?: StateNext;
  /** The raw conditions or reason codes, one per line: secondary detail. */
  detail?: string[];
  /** Extra content after the reason, such as when a value was observed. */
  extra?: ReactNode;
  testId?: string;
  /** data-* attributes for tests and styling. */
  data?: Record<string, string | undefined>;
}

/** "Label: reason. Next: step", with one full stop between reason and step. */
function accessibleName(name: string, why: string, next?: string): string {
  const said = [name, why].filter(Boolean).join(': ');
  return next ? `${said.replace(/\.$/, '')}. Next: ${next}` : said;
}

export function StatePopover({ label, labelText, badge, attention, reason, reasonText, next, detail, extra, testId, data = {} }: StatePopoverProps) {
  const name = labelText ?? (typeof label === 'string' ? label : '');
  const why = reasonText ?? (typeof reason === 'string' ? reason : '');
  const dataAttributes = Object.fromEntries(Object.entries(data).filter(([, value]) => value !== undefined).map(([key, value]) => [`data-${key}`, value]));
  return (
    <Popover>
      <PopoverTrigger asChild>
        <button
          type="button"
          className="fleet-state-trigger"
          aria-label={accessibleName(name, why, next?.text)}
          data-testid={testId}
          {...dataAttributes}>
          {badge ? <StatusBadge type={badge}>{label}</StatusBadge> : <span className="fleet-state" data-attention={attention}>{label}</span>}
        </button>
      </PopoverTrigger>
      <PopoverContent align="start" className="fleet-state-popover" aria-label={name || undefined} data-testid={testId ? `${testId}-popover` : undefined}>
        <p className="fleet-state-reason">{reason}</p>
        {extra}
        {next && (
          <p className="fleet-state-next">
            {next.to ? <Link className="fleet-link" to={next.to}>{next.text}</Link> : <>Next: {next.text}</>}
          </p>
        )}
        {detail && detail.length > 0 && (
          <ul className="fleet-state-raw" aria-label="As Fleet reports it">
            {detail.map((line, index) => <li key={index}>{line}</li>)}
          </ul>
        )}
      </PopoverContent>
    </Popover>
  );
}

/**
 * A server's state as a badge that opens its reason, the next step and the
 * conditions as Fleet wrote them. `nextTo` makes the next step a link.
 */
export function CapacityStateBadge({ state, nextTo, testId }: { state: CapacityStateView; nextTo?: string; testId?: string }) {
  return (
    <StatePopover
      label={state.label}
      badge={CAPACITY_TONE_BADGE[state.tone]}
      reason={state.reason}
      next={state.next ? { text: state.next, to: nextTo } : undefined}
      detail={[state.raw]}
      testId={testId ?? 'fleet-plugin-capacity-state'}
      data={{ state: state.key, tone: state.tone }}
    />
  );
}
