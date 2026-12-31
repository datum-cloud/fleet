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
/** Whether the banner reads this operation's kind. */
export const isBannerKindRecord = (record: OperationRecord) => isBannerKind(record.kind);

export type BannerState = 'waiting' | 'starting' | 'running' | 'resuming' | 'stopping' | 'stalled' | 'overdue' | 'ended' | 'unreadable';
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
  /** Absent only for the unreadable banner. */
  record?: OperationRecord;
}

/** A staff step label: the step's word, or its API name. */
export const stepLabel = (step: string) => OPERATIONS_WORDS.steps[step] ?? step;

const time = (value?: string) => { const at = value ? Date.parse(value) : NaN; return Number.isFinite(at) ? at : undefined; };
const startOf = (record: OperationRecord) => time(record.admittedAt) ?? time(record.createdAt);
const endOf = (record: OperationRecord) => time(record.finishedAt) ?? startOf(record) ?? 0;

/** An ended operation's banner stands this long at most. */
export const ENDED_BANNER_MS = 7 * 24 * 3_600_000;

/**
 * The operation the banner reads for a Device. Custody is the authority on
 * what runs: its active operation, as the list read it when it can, when it
 * is a banner kind. When custody was read and names none (`active` null), a
 * listed record that still looks running is not shown as running; only one
 * custody has not admitted yet (Pending) can be. Else the newest that runs;
 * else the newest that ended, unless it ended more than ENDED_BANNER_MS ago.
 * A newer operation of any banner kind, running or ended, replaces an older
 * ending, so a Succeeded run after a failure clears the banner.
 */
export function bannerRecord(records: OperationRecord[] | undefined, device: string, active: OperationRecord | null | undefined, now: number): OperationRecord | undefined {
  const mine = (records ?? []).filter((record) => record.device === device && isBannerKind(record.kind));
  if (active && isBannerKind(active.kind)) return mine.find((record) => record.kind === active.kind && record.name === active.name) ?? active;
  // Custody names a power operation, or nothing: no admitted banner kind runs.
  const custodyRead = active !== undefined;
  const running = mine.filter((record) => isRunning(record) && (!custodyRead || record.phase === 'Pending')).sort((a, b) => (startOf(b) ?? 0) - (startOf(a) ?? 0))[0];
  if (running) return running;
  const ended = mine.filter((record) => !isRunning(record)).sort((a, b) => endOf(b) - endOf(a))[0];
  return ended && now - endOf(ended) <= ENDED_BANNER_MS ? ended : undefined;
}

/** The banner for a read that could not list every kind: never silence. */
export function unreadableBanner(): OperationBannerView {
  return { state: 'unreadable', tone: 'warning', lead: W.unreadable, details: [], tip: W.unreadableTip };
}

/**
 * Whether a running operation is past waiting: it reports a step, or it was
 * dispatched or is being verified. The banner reads it as under way from then
 * on, and the OS row reads Installing or Reinstalling only from then on.
 */
export const pastWaiting = (record: Pick<OperationRecord, 'progress' | 'phase'>) => !!record.progress || record.phase === 'Dispatched' || record.phase === 'Verifying';

/** What the installing lead names: the image's label, and whether it replaces an OS. */
export interface BannerContext { image?: string; reinstall?: boolean }

/** The banner for one operation, or undefined when it shows none. */
export function operationBanner(record: OperationRecord | undefined, now: number, context: BannerContext = {}): OperationBannerView | undefined {
  if (!record || !isBannerKind(record.kind)) return undefined;
  const words = W.kinds[record.kind];
  const status = deviceOperationStatus(record);
  if (!isRunning(record) || record.outcome) {
    const outcome = readDeviceOperationOutcome(status, stepLabel);
    // Failed with no recorded outcome: it failed, and nothing says what it did to the disk or what to do next.
    if (!outcome && record.phase === 'Failed') {
      return { state: 'ended', tone: 'danger', lead: `${words.noun} ${W.ended.Failed}`, details: record.finishedAt ? [{ at: record.finishedAt }] : [], ...(record.message && { tip: record.message }), record };
    }
    if (!outcome || outcome.result === 'Succeeded' || outcome.result === 'Cancelled') return undefined;
    const disk = outcome.disk && W.disk(outcome.disk.effect, outcome.disk.label);
    return {
      state: 'ended',
      tone: outcome.result === 'Failed' ? 'danger' : 'warning',
      lead: `${words.noun} ${W.endedByKind[record.kind]?.[outcome.result] ?? W.ended[outcome.result] ?? outcome.result.toLowerCase()}`,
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
  if (pastWaiting(record)) {
    const verb = context.reinstall ? words.rerun : words.running;
    const lead = record.kind === 'DeviceInstallation' && context.image ? `${verb} ${context.image}` : verb;
    // The lead names an image by its catalog label only; the raw image name is the tooltip.
    return { ...base, state: 'running', lead, details: [...step, ...soFar, ...due], ...(record.kind === 'DeviceInstallation' && record.image && { tip: record.image }) };
  }
  if (record.waiting || record.phase === 'Pending') {
    const reason = record.waiting && (W.waitingFor[record.waiting.reason] ?? record.waiting.reason);
    return { ...base, state: 'waiting', lead: W.waiting(words.noun), details: reason ? [{ text: reason }] : [] };
  }
  return { ...base, state: 'starting', lead: W.starting(words.noun), details: due };
}
