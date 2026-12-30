// How an install or a device operation ended. Coloured by its result, never by
// its phase: only Failed is red; Not confirmed, Interrupted, Refused and the
// rest are muted.

import type { OutcomeView } from '../machine-status';
import { Badge } from '@datum-cloud/datum-ui/badge';
import { XIcon } from 'lucide-react';

/** `text` (the default) for a sentence or a row; `pill` where a row needs one mark for attention. */
export function OperationOutcome({ outcome, variant = 'text', icon = false }: { outcome: Pick<OutcomeView, 'result' | 'label' | 'tone'>; variant?: 'text' | 'pill'; icon?: boolean }) {
  const { label, tone, result } = outcome;
  // Only Failed has a mark; a muted ending reads as words alone.
  const mark = icon && tone === 'danger' ? <XIcon size={12} aria-hidden /> : null;
  if (variant === 'pill') {
    return (
      <Badge
        type={tone === 'danger' ? 'danger' : 'muted'}
        theme="light"
        className="fleet-chip shrink-0 gap-1 rounded-full whitespace-nowrap"
        data-tone={tone === 'danger' ? 'danger' : 'quiet'}
        data-testid="fleet-outcome"
        data-result={result}>
        {mark}
        {label}
      </Badge>
    );
  }
  return (
    <span
      className={`inline-flex items-center gap-1 ${tone === 'danger' ? 'fleet-bad font-medium' : tone === 'muted' ? 'text-muted-foreground' : ''}`}
      data-testid="fleet-outcome"
      data-result={result}
      data-tone={tone}>
      {mark}
      {label}
    </span>
  );
}
