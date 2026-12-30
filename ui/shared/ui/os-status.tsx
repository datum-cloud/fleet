// The OS status: plain muted text when settled, a chip only for work under way
// and problems, and the last attempt's marker beside either.

import type { OsStatusView } from '../machine-status';
import { LAST_INSTALL_WORDS } from '../wording';
import { Badge } from '@datum-cloud/datum-ui/badge';
import { SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { ClockIcon, TriangleAlertIcon, XIcon } from 'lucide-react';
import type { ReactNode } from 'react';

/** What the status says: "Debian 12 · Installing", "Debian 12", "Not installed". */
export function osStatusText(os: OsStatusView, withImage = true): string {
  const image = withImage ? os.image?.label : undefined;
  if (os.state === 'Installed') return image ?? os.label;
  if (os.state === 'Waiting' || os.state === 'Installing' || os.state === 'Reinstalling') return image ? `${image} · ${os.label}` : os.label;
  return os.label;
}

function Tip({ tip, children, className = 'inline-flex' }: { tip?: ReactNode; children: ReactNode; className?: string }) {
  if (!tip) return <>{children}</>;
  return (
    <Tooltip message={tip}>
      <span className={`${className} cursor-default`} tabIndex={0}>
        {children}
      </span>
    </Tooltip>
  );
}

/**
 * The customer OS status, the same on the list and the Machine page. `tip`
 * adds detail, never the only copy of it: the Machine page says what matters
 * as text too.
 */
export function OsStatus({ os, withImage = true, tip, prominent = false, truncate = false }: {
  os: OsStatusView;
  withImage?: boolean;
  tip?: ReactNode;
  /** A settled state as the card's heading, on a page about the one Machine; muted text in a list. */
  prominent?: boolean;
  /** A settled state ends in an ellipsis at its container's width, as in a list column. Keep the whole text in `tip`. */
  truncate?: boolean;
}) {
  const text = osStatusText(os, withImage);
  if (os.tone === 'settled') {
    const status = (
      <Tip tip={tip} className={truncate ? 'block' : undefined}>
        <span className={`${prominent ? 'text-base font-semibold' : 'text-muted-foreground text-sm'}${truncate ? ' block truncate' : ''}`} data-testid="fleet-os-status" data-state={os.state} data-tone={os.tone}>
          {text}
        </span>
      </Tip>
    );
    // The tooltip adds a wrapper of its own, so the cut is set on every box down to the text (FLEET_SHARED_CSS).
    return truncate ? <span className="fleet-os-cut">{status}</span> : status;
  }
  const mark =
    os.tone === 'attention' ? (
      <TriangleAlertIcon size={12} aria-hidden />
    ) : os.tone === 'waiting' ? (
      <ClockIcon size={12} aria-hidden />
    ) : (
      <SpinnerIcon size="xs" aria-hidden />
    );
  return (
    <Tip tip={tip}>
      <Badge
        type={os.tone === 'attention' ? 'warning' : os.tone === 'working' && os.state !== 'Erasing' ? 'primary' : 'muted'}
        theme="light"
        className="fleet-chip shrink-0 gap-1.5 rounded-full whitespace-nowrap"
        data-testid="fleet-os-status"
        data-state={os.state}
        data-tone={os.tone === 'working' && os.state === 'Erasing' ? 'quiet' : os.tone}>
        {mark}
        {text}
      </Badge>
    </Tip>
  );
}

/**
 * The marker beside the OS state for the last attempt that ended without
 * success, worded and coloured by its result: red only for Failed, muted for
 * Interrupted, Not confirmed and Not accepted, and none for Cancelled or a
 * result this table does not know. Its tooltip says why; the page says it as
 * text too.
 */
export function LastInstall({ result, tip, audience = 'customer' }: { result: string; tip?: ReactNode; audience?: 'staff' | 'customer' }) {
  if (!Object.prototype.hasOwnProperty.call(LAST_INSTALL_WORDS, result)) return null;
  const failed = result === 'Failed';
  return (
    <Tip tip={tip}>
      <span
        className={`inline-flex items-center gap-1 text-sm whitespace-nowrap ${failed ? 'fleet-bad' : 'text-muted-foreground'}`}
        data-testid="fleet-last-install"
        data-result={result}>
        {failed && <XIcon size={12} aria-hidden />}
        {LAST_INSTALL_WORDS[result as keyof typeof LAST_INSTALL_WORDS][audience]}
      </span>
    </Tip>
  );
}
