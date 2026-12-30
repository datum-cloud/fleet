// The Server page's operation banner: one row under the header's facts line
// while an install, wipe, BMC reset or qualification runs, or after one ended
// in a way that needs action. It reads the operation's own status through
// the shared readers (deviceOperationStatus, readDeviceOperationSteps and
// readDeviceOperationOutcome), so the steps, stall, deadline and outcome are
// the API's. Its Next text is the API's sentence, as written. Succeeded and
// Cancelled show no banner. Words are OPERATION_BANNER_WORDS in
// ui/shared/wording.ts.

import { readDeviceOperationOutcome, readDeviceOperationSteps } from '../../../shared/machine-status';
import { formatDuration } from '../../../shared/time';
import { OPERATION_BANNER_WORDS as W, OPERATIONS_WORDS } from '../../../shared/wording';
import { deviceOperationStatus, isRunning, type OperationKind, type OperationRecord } from './operations';

export type BannerKind = keyof typeof W.kinds;
export const BANNER_KINDS = Object.keys(W.kinds) as BannerKind[];
const isBannerKind = (kind: OperationKind): kind is BannerKind => (BANNER_KINDS as string[]).includes(kind);

export type BannerState = 'waiting' | 'starting' | 'running' | 'resuming' | 'stopping' | 'stalled' | 'overdue' | 'ended';
/** Info while it runs, warning when it needs a look, danger only for Failed. */
export type BannerTone = 'info' | 'warning' | 'danger';
/** A muted detail: words, or words before an absolute time. */
export type BannerDetail = { text: string } | { prefix?: string; at: string };

export interface OperationBannerView {
  state: BannerState;
  tone: BannerTone;
  /** The bold lead. */
  lead: string;
  /** An ended lead's muted "at <step>". */
  at?: string;
  details: BannerDetail[];
  /** The API's sentence for what to do next, as written. */
  next?: string;
  /** Why it ended, as the API wrote it: the lead's tooltip. */
  tip?: string;
  record: OperationRecord;
}

/** A staff step label: the step's word, or its API name. */
export const stepLabel = (step: string) => OPERATIONS_WORDS.steps[step] ?? step;

const time = (value?: string) => { const at = value ? Date.parse(value) : NaN; return Number.isFinite(at) ? at : undefined; };
const startOf = (record: OperationRecord) => time(record.admittedAt) ?? time(record.createdAt);
const endOf = (record: OperationRecord) => time(record.finishedAt) ?? startOf(record) ?? 0;

/**
 * The operation the banner reads for a Device: custody's active one when it
 * is a banner kind (the authority on what runs), as the list read it when it
 * can; else the newest that runs; else the newest that ended.
 */
export function bannerRecord(records: OperationRecord[] | undefined, device: string, active?: OperationRecord): OperationRecord | undefined {
  const mine = (records ?? []).filter((record) => record.device === device && isBannerKind(record.kind));
  if (active && isBannerKind(active.kind)) return mine.find((record) => record.kind === active.kind && record.name === active.name) ?? active;
  const running = mine.filter(isRunning).sort((a, b) => (startOf(b) ?? 0) - (startOf(a) ?? 0))[0];
  if (running) return running;
  return mine.sort((a, b) => endOf(b) - endOf(a))[0];
}

/** What the installing lead names: the image's label, and whether it replaces an OS. */
export interface BannerContext { image?: string; reinstall?: boolean }

/** The banner for one operation, or undefined when it shows none. */
export function operationBanner(record: OperationRecord | undefined, now: number, context: BannerContext = {}): OperationBannerView | undefined {
  if (!record || !isBannerKind(record.kind)) return undefined;
  const words = W.kinds[record.kind];
  const status = deviceOperationStatus(record);
  if (!isRunning(record) || record.outcome) {
    const outcome = readDeviceOperationOutcome(status, stepLabel);
    if (!outcome || outcome.result === 'Succeeded' || outcome.result === 'Cancelled') return undefined;
    const disk = outcome.disk && W.disk[outcome.disk.effect];
    return {
      state: 'ended',
      tone: outcome.result === 'Failed' ? 'danger' : 'warning',
      lead: `${words.noun} ${W.ended[outcome.result] ?? outcome.result.toLowerCase()}`,
      ...(outcome.stoppedAtLabel && { at: W.at(outcome.stoppedAtLabel) }),
      details: [...(disk ? [{ text: disk }] : []), ...(outcome.endedAt ? [{ at: outcome.endedAt }] : [])],
      ...(outcome.nextMessage && { next: outcome.nextMessage }),
      ...(outcome.cause && { tip: outcome.cause }),
      record,
    };
  }
  const steps = readDeviceOperationSteps(status, now, stepLabel);
  const progress = record.progress;
  const step = progress ? [{ text: stepLabel(progress.step) }] : [];
  const start = startOf(record);
  const soFar = start !== undefined ? [{ text: W.soFar(formatDuration(now - start)) }] : [];
  const deadline = time(record.deadline);
  const due = record.deadline && deadline !== undefined ? [{ prefix: W.mustFinishBy, at: record.deadline }] : [];
  const base = { record, tone: 'info' as const };
  if (steps?.stalled) {
    const heard = Math.max(time(steps.lastReportAt) ?? 0, time(progress?.stepStartedAt) ?? 0);
    return { ...base, state: 'stalled', tone: 'warning', lead: W.stalled(words.noun), details: [...step, ...(heard ? [{ text: W.noReport(formatDuration(now - heard)) }] : [])], ...(steps.stalledMessage && { next: steps.stalledMessage }) };
  }
  if (steps?.overdue || (deadline !== undefined && deadline < now)) {
    const message = steps?.overdueMessage ?? progress?.overdueMessage;
    return { ...base, state: 'overdue', tone: 'warning', lead: W.overdue(words.noun), details: [...step, ...(record.deadline ? [{ prefix: W.wasDue, at: record.deadline }] : [])], ...(message && { next: message }) };
  }
  if (progress?.step === 'Undoing') return { ...base, state: 'stopping', lead: W.stopping(words.noun), details: [...soFar, ...due] };
  if (progress?.step === 'Resuming') return { ...base, state: 'resuming', lead: W.resuming(words.noun), details: [...soFar, ...due] };
  // A record read from custody alone carries no step: once dispatched it reads as running.
  if (progress || record.phase === 'Dispatched' || record.phase === 'Verifying') {
    const verb = context.reinstall ? words.rerun : words.running;
    const lead = record.kind === 'DeviceInstallation' && context.image ? `${verb} ${context.image}` : verb;
    return { ...base, state: 'running', lead, details: [...step, ...soFar, ...due] };
  }
  if (record.waiting || record.phase === 'Pending') {
    const reason = record.waiting && (W.waitingFor[record.waiting.reason] ?? record.waiting.reason);
    return { ...base, state: 'waiting', lead: W.waiting(words.noun), details: reason ? [{ text: reason }] : [] };
  }
  return { ...base, state: 'starting', lead: W.starting(words.noun), details: due };
}
