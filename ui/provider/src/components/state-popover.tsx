// One control for every state the Bare Metal pages explain: a server's
// capacity state, a Machine's state, an offering's or assignment's status.
// The state is a button; a tap, a click, Enter or Space opens a popover with
// the reason in plain words, the next step (a link when it leads somewhere)
// and, folded behind a closed "Details" disclosure, the conditions as Fleet
// wrote them, without any line that only repeats the label or the reason.
// Nothing here lives only in a hover tooltip, so it is reachable by touch
// and keyboard.

import { Popover, PopoverContent, PopoverTrigger } from '@datum-cloud/datum-ui/popover';
import { Text } from '@datum-cloud/datum-ui/typography';
import { TriangleAlert } from 'lucide-react';
import type { ReactNode } from 'react';
import { Link } from 'react-router';
import { CAPACITY_TONE_BADGE, StatusBadge, type BadgeType } from './status-badge';
import { serverBadgeLabel, type ServerStateView } from '../lib/server-status';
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
  /** A warning mark after the label: the state stands, but something about it needs a look. */
  warning?: boolean;
  testId?: string;
  /** data-* attributes for tests and styling. */
  data?: Record<string, string | undefined>;
}

/** "Label: reason. Next: step", with one full stop between reason and step. */
function accessibleName(name: string, why: string, next?: string): string {
  const said = [name, why].filter(Boolean).join(': ');
  return next ? `${said.replace(/\.$/, '')}. Next: ${next}` : said;
}

const plainText = (text: string) => text.toLowerCase().replace(/[^a-z0-9]/g, '');

/**
 * The detail lines worth showing: a line's copy of the reason is cut out, and
 * a line that then says no more than the label or the reason is left out, so
 * "ReleaseUnproven: <the reason>" under "Release unproven" goes entirely.
 */
export function freshDetail(lines: string[] | undefined, label: string, reason: string): string[] {
  const seen = [plainText(label), plainText(reason)].filter(Boolean);
  return (lines ?? [])
    .map((line) => (reason && line.includes(reason) ? line.replace(reason, '').replace(/[\s:·(]+$/, '').replace(/^[\s:·)]+/, '') : line))
    .filter((line) => line.trim() && !seen.includes(plainText(line)));
}

export function StatePopover({ label, labelText, badge, attention, reason, reasonText, next, detail, extra, warning, testId, data = {} }: StatePopoverProps) {
  const name = labelText ?? (typeof label === 'string' ? label : '');
  const why = reasonText ?? (typeof reason === 'string' ? reason : '');
  const lines = freshDetail(detail, name, why);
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
          {warning && <TriangleAlert size={13} className="fleet-state-warning" aria-hidden="true" data-testid={testId ? `${testId}-warning` : undefined} />}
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
        {lines.length > 0 && (
          <details className="fleet-state-details">
            <summary>Details</summary>
            <ul className="fleet-state-raw" aria-label="As Fleet reports it">
              {lines.map((line, index) => <li key={index}>{line}</li>)}
            </ul>
          </details>
        )}
      </PopoverContent>
    </Popover>
  );
}

/**
 * A server's summary as a badge that opens Fleet's reason, the next step and
 * the reason codes as Fleet wrote them. `show` picks the badge text: the
 * stage with its health when it is not OK (the default, where one badge
 * stands for the server), or the health alone (beside a Stage column).
 * `nextTo` makes the next step a link.
 */
export function ServerStateBadge({ state, nextTo, testId, show = 'stage' }: { state: ServerStateView; nextTo?: string; testId?: string; show?: 'stage' | 'health' }) {
  const label = show === 'health' ? state.label : serverBadgeLabel(state);
  const extra = state.heldBy && state.heldBy !== 'None' ? <Text as="p">Held by: {state.heldBySummary ?? state.heldBy}</Text> : undefined;
  return (
    <StatePopover
      label={label}
      badge={CAPACITY_TONE_BADGE[state.tone]}
      reason={state.reason}
      extra={extra}
      next={state.next ? { text: state.next, to: nextTo } : undefined}
      detail={state.raw}
      testId={testId ?? 'fleet-plugin-capacity-state'}
      warning={state.warning}
      data={{ stage: state.stage, health: state.health, tone: state.tone }}
    />
  );
}
