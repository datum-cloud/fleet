// The step checklist. Generic: the cloud portal passes an Installation's five
// customer steps, staff pass a kind's own steps. Each row has a mark, a label,
// an optional detail, and its duration.

import type { StepsView } from '../machine-status';
import { formatDuration } from '../time';
import { STEP_WORDS, type StepStateKey } from '../wording';
import { TipContent } from './tip';
import { When } from './when';
import { SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { CheckIcon, CircleIcon, CircleStopIcon, FlagIcon, MinusIcon, ServerIcon, TriangleAlertIcon, XIcon } from 'lucide-react';
import type { ReactNode } from 'react';

export interface OperationStep {
  label: string;
  state: StepStateKey;
  startedAt?: string;
  endedAt?: string;
  /** Taken from start and end when absent. */
  durationMs?: number;
  /** Beside the label: a result ("Installer fetched") or a note. */
  detail?: ReactNode;
}

const MARK: Record<StepStateKey, ReactNode> = {
  Done: <CheckIcon size={14} aria-hidden />,
  Running: <SpinnerIcon size="xs" aria-hidden />,
  Stopping: <SpinnerIcon size="xs" aria-hidden />,
  Stalled: <TriangleAlertIcon size={14} aria-hidden />,
  Pending: <CircleIcon size={12} aria-hidden />,
  Skipped: <MinusIcon size={14} aria-hidden />,
  Failed: <XIcon size={14} aria-hidden />,
  Cancelled: <MinusIcon size={14} aria-hidden />,
  // Stopped without a known result: a neutral mark, as red is for a failed step.
  Unknown: <CircleStopIcon size={14} aria-hidden />,
};

const duration = (step: OperationStep, now: number) => {
  if (step.durationMs !== undefined) return step.durationMs;
  const start = step.startedAt ? Date.parse(step.startedAt) : NaN;
  const end = step.endedAt ? Date.parse(step.endedAt) : step.state === 'Running' || step.state === 'Stalled' ? now : NaN;
  return end - start >= 0 ? end - start : undefined;
};

function Row({ step, now, stalledMessage }: { step: OperationStep; now: number; stalledMessage?: string }) {
  const ms = duration(step, now);
  const live = step.state === 'Running' || step.state === 'Stalled' || step.state === 'Stopping';
  const stalled =
    step.state === 'Stalled' ? (
      <Tooltip message={<TipContent title={STEP_WORDS.stalledTitle}>{stalledMessage}</TipContent>}>
        <span className="fleet-step-note cursor-default" tabIndex={0}>
          {STEP_WORDS.states.Stalled}
        </span>
      </Tooltip>
    ) : null;
  const times = step.startedAt && (
    <TipContent title={step.label}>
      <When at={step.startedAt} form="absolute" now={now} />
      {step.endedAt && (
        <>
          {' – '}
          <When at={step.endedAt} form="absolute" now={now} />
        </>
      )}
    </TipContent>
  );
  const time = ms === undefined ? '' : live ? STEP_WORDS.soFar(formatDuration(ms)) : formatDuration(ms);
  return (
    <li className="fleet-step" data-state={step.state} data-testid="fleet-step">
      <span className="fleet-step-mark">{MARK[step.state]}</span>
      <span className="fleet-step-name">
        <span>
          {step.label}
          <span className="sr-only">{`: ${STEP_WORDS.states[step.state]}`}</span>
        </span>
        {step.detail && <span className="fleet-step-note">{step.detail}</span>}
        {stalled}
      </span>
      {time && times ? (
        <Tooltip message={times}>
          <span className="fleet-step-time cursor-default" tabIndex={0}>
            {time}
          </span>
        </Tooltip>
      ) : (
        <span className="fleet-step-time">{time}</span>
      )}
    </li>
  );
}

export interface OperationStepsProps {
  steps: OperationStep[];
  /** For durations that tick and for the stalled marker's times. */
  now: number;
  /** Folds two or more leading done steps into one row ("3 steps · 4m 12s"). */
  fold?: boolean;
  /** Shows at most this many steps after the current one, then "n more". Off when absent. */
  tail?: number;
  lastReportAt?: string;
  /** The server is expected to report, so "No report yet" is said until it does. */
  reportExpected?: boolean;
  deadline?: string;
  stepDeadline?: string;
  stalled?: boolean;
  /** The API's sentence for a stalled step, as written. */
  stalledMessage?: string;
  overdue?: boolean;
  overdueMessage?: string;
  label?: string;
}

/** The props for a reader's StepsView. */
export const stepsProps = (view: StepsView): Omit<OperationStepsProps, 'now'> => ({
  steps: view.steps,
  lastReportAt: view.lastReportAt,
  reportExpected: view.reportExpected,
  deadline: view.deadline,
  stepDeadline: view.stepDeadline,
  stalled: view.stalled,
  stalledMessage: view.stalledMessage,
  overdue: view.overdue,
  overdueMessage: view.overdueMessage,
});

export function OperationSteps({
  steps,
  now,
  fold = true,
  tail,
  lastReportAt,
  reportExpected,
  deadline,
  stepDeadline,
  stalled,
  stalledMessage,
  overdue,
  overdueMessage,
  label = 'Steps',
}: OperationStepsProps) {
  let rows: OperationStep[] = steps;
  let done = 0;
  while (done < steps.length && steps[done].state === 'Done') done += 1;
  if (fold && done >= 2) {
    const total = steps.slice(0, done).reduce((sum, step) => sum + (duration(step, now) ?? 0), 0);
    rows = [
      {
        label: STEP_WORDS.folded(done),
        state: 'Done',
        durationMs: total,
        startedAt: steps[0].startedAt,
        endedAt: steps[done - 1].endedAt,
        detail: undefined,
      },
      ...steps.slice(done),
    ];
  }
  let hidden = 0;
  if (tail !== undefined) {
    const current = rows.findIndex((step) => step.state !== 'Done');
    const keep = (current < 0 ? rows.length : current + 1) + tail;
    hidden = Math.max(rows.length - keep, 0);
    rows = rows.slice(0, rows.length - hidden);
  }
  const live = steps.some((step) => step.state === 'Running' || step.state === 'Stalled');
  return (
    <div className="flex min-w-0 flex-col gap-2">
      <ol className="fleet-steps" aria-label={label} data-testid="fleet-steps">
        {rows.map((step, index) => (
          <Row key={`${index}-${step.label}`} step={step} now={now} stalledMessage={stalledMessage} />
        ))}
        {hidden > 0 && (
          <li className="fleet-step" data-state="Pending">
            <span className="fleet-step-mark" />
            <span className="fleet-step-name">{STEP_WORDS.more(hidden)}</span>
            <span />
          </li>
        )}
      </ol>
      {live && (lastReportAt || reportExpected || deadline || stepDeadline) && (
        <div className="fleet-step-meta" data-testid="fleet-steps-meta">
          {(lastReportAt || reportExpected) && (
            <span className={stalled ? 'fleet-warn' : undefined}>
              {stalled ? <TriangleAlertIcon size={12} aria-hidden /> : <ServerIcon size={12} aria-hidden />}
              {lastReportAt ? (
                <>
                  {STEP_WORDS.lastReport} <When at={lastReportAt} form="relative" now={now} />
                </>
              ) : (
                STEP_WORDS.noReport
              )}
            </span>
          )}
          {stepDeadline && (
            <span className={overdue ? 'fleet-warn' : undefined}>
              <FlagIcon size={12} aria-hidden />
              {STEP_WORDS.stepDeadline} <When at={stepDeadline} form="absolute" now={now} />
            </span>
          )}
          {deadline && (
            <span className={overdue ? 'fleet-warn' : undefined}>
              <FlagIcon size={12} aria-hidden />
              {STEP_WORDS.deadline} <When at={deadline} form="absolute" now={now} />
            </span>
          )}
          {overdue && overdueMessage && <span className="fleet-warn">{overdueMessage}</span>}
        </div>
      )}
    </div>
  );
}
