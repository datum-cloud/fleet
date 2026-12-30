// How an attempt ended, as rows that read on touch too: the ending once, with
// what it was and when, then the cause as the API wrote it and whose side it
// is on, the disk, and what to do next. The steps go under the rows.

import type { OutcomeView } from '../machine-status';
import { OUTCOME_FACT_WORDS } from '../wording';
import { OperationOutcome } from './operation-outcome';
import { When } from './when';
import type { ReactNode } from 'react';

const W = OUTCOME_FACT_WORDS;

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="fleet-fact">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-2">{children}</dd>
    </div>
  );
}

export function OutcomeFacts({ outcome, subject, now, next, steps, label }: {
  outcome: OutcomeView;
  /** Beside the ending: what was installed, such as the image. */
  subject?: ReactNode;
  now: number;
  /** The Next row: what can be done, such as a command or a disabled button. */
  next?: ReactNode;
  /** The attempt's steps, with the one it stopped at marked. */
  steps?: ReactNode;
  label?: string;
}) {
  return (
    <div className="fleet-outcome" role="group" aria-label={label} data-tone={outcome.tone} data-testid="fleet-outcome-facts">
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-sm">
        <OperationOutcome outcome={outcome} icon />
        {subject}
        {outcome.endedAt && (
          <span className="text-muted-foreground">
            <When at={outcome.endedAt} form="relative" now={now} />
          </span>
        )}
      </div>
      {(outcome.cause || outcome.disk || next) && (
        <dl className="fleet-facts">
          {outcome.cause && (
            <Fact label={W.cause}>
              <span>{outcome.cause}</span>
              {outcome.sideLabel && <span className="text-muted-foreground">{outcome.sideLabel}</span>}
            </Fact>
          )}
          {outcome.disk && <Fact label={W.disk}>{outcome.disk.label}</Fact>}
          {next && <Fact label={W.next}>{next}</Fact>}
        </dl>
      )}
      {steps}
    </div>
  );
}
