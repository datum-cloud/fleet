// A Machine's power: On, Off or Unknown with the reading's age. A stale
// reading keeps its value, muted with a clock mark. A setting not reached yet
// reads Powering on or off with a spinner, amber after ten minutes.

import type { PowerView } from '../machine-status';
import { POWER_READING_WORDS, POWER_WORDS } from '../wording';
import { TipContent } from './tip';
import { When } from './when';
import { SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { ClockIcon, TriangleAlertIcon } from 'lucide-react';

const W = POWER_READING_WORDS;

/**
 * `inline` shows the value and its age ("On · 2 minutes ago"); `value` shows
 * only the value, with the age in its tooltip, for a table cell.
 */
export function PowerReading({ power, now, variant = 'inline', audience = 'customer' }: { power: PowerView; now: number; variant?: 'inline' | 'value'; audience?: 'staff' | 'customer' }) {
  const value = POWER_WORDS[power.state][audience];
  if (power.pending) {
    const { target, since, slow } = power.pending;
    const tip = (
      <TipContent title={slow ? W.slowTitle : W.pending[target]} time={since && <>{W.requested} <When at={since} form="absolute" now={now} /></>}>
        {power.request?.message}
      </TipContent>
    );
    return (
      <Tooltip message={tip}>
        <span
          className={`inline-flex cursor-default items-center gap-1.5 whitespace-nowrap ${slow ? 'fleet-warn' : ''}`}
          tabIndex={0}
          data-testid="fleet-power"
          data-state="pending"
          data-slow={slow || undefined}>
          {slow ? <TriangleAlertIcon size={12} aria-hidden /> : <SpinnerIcon size="xs" aria-hidden />}
          {W.pending[target]}
        </span>
      </Tooltip>
    );
  }
  if (!power.observedAt) {
    return (
      <span className="text-muted-foreground" data-testid="fleet-power" data-state={power.state}>
        {value}
      </span>
    );
  }
  const age = <When at={power.observedAt} form="relative" now={now} />;
  const tip = power.stale ? (
    <TipContent title={W.staleTitle} time={<>{W.lastRead} <When at={power.observedAt} form="absolute" now={now} /></>} />
  ) : (
    <TipContent title={value} time={<>{W.read} <When at={power.observedAt} form="absolute" now={now} /></>} />
  );
  if (variant === 'value') {
    return (
      <Tooltip message={tip}>
        <span
          className="text-muted-foreground inline-flex cursor-default items-center gap-1 whitespace-nowrap"
          tabIndex={0}
          data-testid="fleet-power"
          data-state={power.state}
          data-stale={power.stale || undefined}>
          {power.stale && <ClockIcon size={12} aria-label={W.staleTitle} />}
          {value}
        </span>
      </Tooltip>
    );
  }
  return (
    <span className="inline-flex flex-wrap items-center gap-x-1.5 whitespace-nowrap" data-testid="fleet-power" data-state={power.state} data-stale={power.stale || undefined}>
      <Tooltip message={tip}>
        <span className={`inline-flex cursor-default items-center gap-1 ${power.stale ? 'text-muted-foreground' : ''}`} tabIndex={0}>
          {power.stale && <ClockIcon size={12} aria-label={W.staleTitle} />}
          {value}
        </span>
      </Tooltip>
      <span className="text-muted-foreground text-xs">· {age}</span>
    </span>
  );
}
