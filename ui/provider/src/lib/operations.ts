// Long-running operations (proposal slice P4): power operations,
// qualifications (DeviceCommissioning), wipes (DeviceWipe, from a release or
// a staff DeviceWipeRequest), wipe requests, installs (DeviceInstallation)
// and BMC resets (DeviceBMCReset).
// A wipe request is no operation custody admits: it has its own phases
// (Wiping while its wipes run) and no admission or deadline. Every kind carries the coordinator's
// OperationStatus: its phase, when it was admitted, the deadline the
// coordinator computed and recorded at admission (internal/custody, per
// kind and per operation) and when it finished. Custody names each Device's
// active operation with the same phase, admission and deadline.
//
// operationView is the one function the Servers list's row, the Server page
// and Servers › Operations call, so a server's operation reads the same
// everywhere. Elapsed time is counted from admission, never a guessed ETA.
// Past the recorded deadline it reads Needs action. Fleet records no
// expected duration apart from that deadline (a qualification's deadline is
// its burn-in plus the method's overhead, not an estimate), so nothing here
// says "taking longer than expected": that state waits for a recorded one.

import { keepPreviousData, skipToken, useQuery } from '@tanstack/react-query';
import { useMemo } from 'react';
import { LABEL_DEVICE_UID, type Device, type DeviceCustody, type ObjectMeta, type OperationPhase, type PowerAction } from '../../../shared/fleet-api';
import type { DeviceOperationStatus } from '../../../shared/machine-status';
import { OPERATION_RESULT_WORDS, OPERATIONS_WORDS as W, type OperationResultKey } from '../../../shared/wording';
import { useCustody } from './device-power';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, USE_FIXTURES, proxyFetch } from './api';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { wasAdmitted } from './operation-admission';

export type OperationKind = 'DevicePowerOperation' | 'DeviceCommissioning' | 'DeviceWipe' | 'DeviceWipeRequest' | 'DeviceInstallation' | 'DeviceBMCReset';
export const OPERATION_KINDS: OperationKind[] = ['DeviceCommissioning', 'DeviceInstallation', 'DeviceWipe', 'DeviceWipeRequest', 'DevicePowerOperation', 'DeviceBMCReset'];
/** A phase of any kind: the operation phases, and a wipe request's Wiping. */
export type RecordPhase = OperationPhase | 'Wiping';
const PLURAL: Record<OperationKind, string> = {
  DevicePowerOperation: 'devicepoweroperations',
  DeviceCommissioning: 'devicecommissionings',
  DeviceWipe: 'devicewipes',
  DeviceWipeRequest: 'devicewiperequests',
  DeviceInstallation: 'deviceinstallations',
  DeviceBMCReset: 'devicebmcresets',
};

// The status fields an ended or running operation carries for the shared
// readers (internal/api/operations/v1alpha1 types.go and outcome.go). Each
// closed set is as the API declares it; a value it adds later still reads,
// as its name.

/** status.outcome.result. */
export type OutcomeResult = 'Succeeded' | 'Failed' | 'Refused' | 'Interrupted' | 'Unknown' | 'Stopped' | 'Cancelled';
/** status.outcome.cause.side. */
export type CauseSide = 'Customer' | 'Datum' | 'Site' | 'Server';
/** status.outcome.diskEffect. */
export type DiskEffect = 'NothingSent' | 'Unchanged' | 'MayHaveChanged' | 'Written';
/** status.outcome.diskProof. */
export type DiskProof = 'NotAdmitted' | 'NotDelivered' | 'BootWindowNeverOpened' | 'InstallerConfigNeverTaken' | 'InstallerBeforeWrite' | 'InstallerWritten' | 'Erased' | 'None';
/** status.outcome.retry.safety. */
export type RetrySafety = 'Safe' | 'AfterFix' | 'Unsafe';
/** status.outcome.next. */
export type NextRequest = 'Retry' | 'ResetBMC' | 'Reinstall' | 'Wipe' | 'FixServer' | 'ChooseImage' | 'None';

/** How an operation ended, written once in the write that ends it. */
export interface OperationOutcomeStatus {
  result: OutcomeResult;
  /** The step it stopped in. */
  stoppedAt?: string;
  cause?: { reason: string; side?: CauseSide; message: string };
  diskEffect?: DiskEffect;
  diskProof?: DiskProof;
  retry?: { safety: RetrySafety; reason?: string };
  next: NextRequest;
  /** The staff sentence for what to do next. */
  nextMessage?: string;
}

/** status.steps[].state: how a kept step ended, or Running for the open one. */
export type StepState = 'Running' | 'Done' | 'Failed' | 'Skipped' | 'Cancelled' | 'Unknown';
/** One step the operation took, kept after it ends. */
export interface OperationStep { step: string; startedAt: string; endedAt?: string; state: StepState }

/** status.waiting.reason: why an accepted operation has not started. */
export type WaitingReason = 'PredecessorInstalling' | 'ServerBusy' | 'ServerCheck' | 'SiteUnavailable' | 'AddressUnavailable' | 'WaitingForSite' | 'Delayed';
export interface OperationWaiting { reason: WaitingReason; since: string }

/** status.progress.drives[].state. */
export type DriveEraseState = 'Waiting' | 'Erasing' | 'Verifying' | 'Complete';
/** A wipe's planned drive, by the plan's name: progress, never proof. */
export interface DriveProgress {
  name: string;
  state: DriveEraseState;
  method?: string;
  erasedPercent: number;
  verifiedPercent: number;
  startedAt?: string;
  completedAt?: string;
}

/** What the page reads of any operation kind: the envelope and the coordinator's status. */
export interface RawOperation {
  kind?: string;
  metadata: ObjectMeta & { annotations?: Record<string, string> };
  spec: {
    deviceRef: { name: string };
    creator?: { username: string };
    authority?: { serviceRequest?: { reason: string }; allocationRef?: { name: string } };
    /** A free server's wipe: the DeviceWipeRequest it is for. */
    wipeRequest?: { name: string };
    action?: PowerAction;
    plan?: { name?: string; content?: { burnIn?: { method?: string; duration?: string } } };
    /** A DeviceInstallation's image, by its MachineImage name. */
    image?: { name?: string };
  };
  status?: { progress?: OperationProgress; fence?: number; phase?: RecordPhase; reason?: string; message?: string; acceptance?: { at?: string }; admission?: { fence: number }; admittedAt?: string; deadline?: string; finishedAt?: string; evidence?: { result?: string; failedPhase?: string; mismatches?: string[]; hardware?: { cpu?: { architecture?: string; cores?: number }; memory?: string }; burnIn?: { result?: string } };
    outcome?: OperationOutcomeStatus;
    steps?: OperationStep[];
    /** Entries dropped from steps to keep its bound. */
    omittedSteps?: number;
    waiting?: OperationWaiting;
  };
}

/** The site's latest report of a running operation's step: status, never evidence. */
export interface OperationProgress {
  step: string;
  stepStartedAt: string;
  stepDeadline?: string;
  lastReportAt?: string;
  /** The step expects the server to report: only then can it stall. */
  reportExpected?: boolean;
  /** The step's fixed staff sentences for a stalled step, and for one past a deadline. */
  stalledMessage?: string;
  overdueMessage?: string;
  /** A wipe's drives. */
  drives?: DriveProgress[];
}

/** The steps in which the installer posts: a wipe in one is stalled once its last report is older than STALL_MS. */
const REPORTING_STEPS = new Set(['InstallerRunning', 'Erasing', 'Verifying']);
/** The installer's 5-minute post lease, the site's one-minute write limit and the reads between, with margin. */
export const STALL_MS = 10 * 60_000;

/** One operation, by kind, with the times the page reads. */
export interface OperationRecord {
  kind: OperationKind;
  name: string;
  /** The Device it runs on. */
  device: string;
  phase?: RecordPhase;
  reason?: string;
  message?: string;
  createdAt?: string;
  admittedAt?: string;
  deadline?: string;
  finishedAt?: string;
  /** A power operation's action. */
  action?: PowerAction;
  /** A bulk batch's request ID, from the reason ("… (request r-1a2b3c4d)"). */
  requestId?: string;
  /**
   * Milliseconds the operation is expected to take, when Fleet records one.
   * None does today; "Taking longer than expected" appears only with it.
   */
  expectedMs?: number;
  /** Who asked: a staff member's reason, the allocation it serves, or the wipe request it is for. */
  why?: string;
  /** A wipe request's: whether the release controller recorded an acceptance, so a wipe may have run. */
  accepted?: boolean;
  /** Whether custody recorded an admission. It writes this just before admittedAt, so either one means it was not refused. */
  admission?: boolean;
  /** A running operation's step, as the site last reported it. */
  progress?: OperationProgress;
  /** The fence it was admitted at. A step read apart from custody is shown only for the same fence. */
  fence?: number;
  /** What a qualification found, from its evidence: the phase says only that it finished. */
  qualification?: { result: string; failedPhase?: string; mismatches?: string[]; /** A diagnostic's boot result; only a diagnostic that booted has it. */ diagnosticBoot?: string };
  /** How it ended, once it has. */
  outcome?: OperationOutcomeStatus;
  /** Every step it took, kept after it ends, and how many were dropped to keep the bound. */
  steps?: OperationStep[];
  omittedSteps?: number;
  /** Why it has not started yet. */
  waiting?: OperationWaiting;
  /** An install's image, by its MachineImage name. */
  image?: string;
  /** Its catalog label ("Debian 12"), as the install recorded it when it was admitted. */
  imageLabel?: string;
}

const ENDED = new Set<RecordPhase | undefined>(['Succeeded', 'Failed', 'Cancelled']);
const isKind = (kind: string): kind is OperationKind => (OPERATION_KINDS as string[]).includes(kind);

/** A Go duration as metav1.Duration writes it ("2h0m0s", "45m", "90s"), in milliseconds. */
export function goDurationMs(text: string | undefined): number | undefined {
  if (!text) return undefined;
  const units: Record<string, number> = { h: 3_600_000, m: 60_000, s: 1_000, ms: 1, us: 0.001, µs: 0.001, ns: 0.000001 };
  let total = 0;
  let matched = '';
  for (const part of text.matchAll(/(\d+(?:\.\d+)?)(ms|us|µs|ns|h|m|s)/g)) { total += Number(part[1]) * units[part[2]]; matched += part[0]; }
  return matched === text && total > 0 ? total : undefined;
}

// The label of the image an install writes, which Fleet records on the install when it admits it (AnnotationImageDisplayName).
const IMAGE_LABEL = 'fleet.datumapis.com/image-display-name';

const REQUEST = /\(request (r-[0-9a-f]{8})\)/;

export function operationRecord(kind: OperationKind, raw: RawOperation): OperationRecord {
  const reason = raw.spec.authority?.serviceRequest?.reason;
  const annotated = raw.metadata.annotations?.['fleet.datumapis.com/change-reason'];
  const requestId = (reason && REQUEST.exec(reason)?.[1]) ?? (annotated && REQUEST.exec(annotated)?.[1]) ?? undefined;
  return {
    kind,
    name: raw.metadata.name,
    device: raw.spec.deviceRef.name,
    ...(raw.status?.phase && { phase: raw.status.phase }),
    ...(raw.status?.reason && { reason: raw.status.reason }),
    ...(raw.status?.message && { message: raw.status.message }),
    ...(raw.metadata.creationTimestamp && { createdAt: raw.metadata.creationTimestamp }),
    ...(raw.status?.admittedAt && { admittedAt: raw.status.admittedAt }),
    ...(raw.status?.admission && { admission: true }),
    ...(kind === 'DeviceWipeRequest' && raw.status?.acceptance && { accepted: true }),
    ...(raw.status?.deadline && { deadline: raw.status.deadline }),
    ...(raw.status?.fence !== undefined && { fence: raw.status.fence }),
    ...(raw.status?.progress?.step && !ENDED.has(raw.status.phase) && { progress: progressOf(raw.status.progress) }),
    ...(raw.status?.finishedAt && { finishedAt: raw.status.finishedAt }),
    ...(raw.status?.outcome && { outcome: raw.status.outcome }),
    ...(raw.status?.steps?.length && { steps: raw.status.steps }),
    ...(raw.status?.omittedSteps && { omittedSteps: raw.status.omittedSteps }),
    ...(raw.status?.waiting && { waiting: raw.status.waiting }),
    ...(raw.spec.action && { action: raw.spec.action }),
    ...(kind === 'DeviceInstallation' && raw.spec.image?.name && { image: raw.spec.image.name }),
    ...(kind === 'DeviceInstallation' && raw.metadata.annotations?.[IMAGE_LABEL]?.trim() && { imageLabel: raw.metadata.annotations[IMAGE_LABEL].trim() }),
    ...(requestId && { requestId }),
    ...(kind === 'DeviceCommissioning' && raw.status?.evidence?.result && { qualification: { result: raw.status.evidence.result, failedPhase: raw.status.evidence.failedPhase, mismatches: raw.status.evidence.mismatches, ...(raw.spec.plan?.content?.burnIn?.method === 'HTTPSBootDiagnostic' && raw.status.evidence.burnIn?.result && { diagnosticBoot: raw.status.evidence.burnIn.result }) } }),
    ...((reason ?? raw.spec.authority?.allocationRef?.name ?? raw.spec.wipeRequest?.name) && { why: reason ?? raw.spec.authority?.allocationRef?.name ?? raw.spec.wipeRequest?.name }),
  };
}

/** "45 s", "12 min", "2 h 10 min": elapsed time, whole units. */
export function durationWords(ms: number): string {
  const seconds = Math.max(0, Math.floor(ms / 1000));
  if (seconds < 90) return `${seconds} s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 90) return `${minutes} min`;
  const hours = Math.floor(minutes / 60);
  const rest = minutes % 60;
  return rest ? `${hours} h ${rest} min` : `${hours} h`;
}

const progressOf = (progress: OperationProgress): OperationProgress => ({
  step: progress.step,
  stepStartedAt: progress.stepStartedAt,
  ...(progress.stepDeadline && { stepDeadline: progress.stepDeadline }),
  ...(progress.lastReportAt && { lastReportAt: progress.lastReportAt }),
  ...(progress.reportExpected && { reportExpected: true }),
  ...(progress.stalledMessage && { stalledMessage: progress.stalledMessage }),
  ...(progress.overdueMessage && { overdueMessage: progress.overdueMessage }),
  ...(progress.drives?.length && { drives: progress.drives }),
});

/**
 * The record as the shared readers take it (ui/shared/machine-status.ts
 * readDeviceOperationOutcome and readDeviceOperationSteps): the phase, the
 * deadline and end, the outcome, the kept steps and the open one. A record
 * read from custody alone has no outcome or steps, so the readers find none.
 */
export function deviceOperationStatus(record: OperationRecord): DeviceOperationStatus {
  const progress = record.progress;
  return {
    ...(record.phase && { phase: record.phase }),
    ...(record.deadline && { deadline: record.deadline }),
    ...(record.finishedAt && { finishedAt: record.finishedAt }),
    ...(record.outcome && { outcome: record.outcome }),
    ...(progress && {
      progress: {
        step: progress.step,
        stepStartedAt: progress.stepStartedAt,
        ...(progress.stepDeadline && { stepDeadline: progress.stepDeadline }),
        ...(progress.lastReportAt && { lastReportAt: progress.lastReportAt }),
        ...(progress.reportExpected && { reportExpected: true }),
        ...(progress.stalledMessage && { stalledMessage: progress.stalledMessage }),
        ...(progress.overdueMessage && { overdueMessage: progress.overdueMessage }),
      },
    }),
    ...(record.steps && { steps: record.steps }),
    ...(record.omittedSteps && { omittedSteps: record.omittedSteps }),
    ...(record.waiting && { waiting: record.waiting }),
  };
}

export type OperationTiming = 'normal' | 'slow' | 'stalled' | 'overdue';

/** How one operation reads, everywhere. */
export interface OperationView {
  running: boolean;
  /** "Qualifying" while running, "Qualification" once ended; a power operation names its action. */
  kindLabel: string;
  phaseLabel: string;
  elapsedMs?: number;
  elapsed?: string;
  /** Past the plan's expected duration (slow), no report from the installer for STALL_MS (stalled) or past Fleet's deadline (overdue: Needs action). Running only. */
  timing: OperationTiming;
  timingLabel?: string;
  timingHint?: string;
  /** A running operation's step tooltip: since when, its deadline and the server's last report. */
  stepHint?: string;
  /** "Qualifying · Sent to the site · 2 h 10 min", or "Wiping · Erasing · 2 h 10 min · report 1 min ago". */
  line: string;
}

export type OutcomeTone = 'ok' | 'fault' | 'attention' | 'unknown';

/** How an operation ended, or undefined while it runs. */
export interface OperationOutcome {
  label: string;
  tone: OutcomeTone;
  /** Why, when Fleet recorded it. */
  detail?: string;
}

/** The reasons an admitted operation ends Failed without proof that nothing ran (custody.Unproven); the site's other reasons are refusals. */
const UNPROVEN = new Set(['StepFailed', 'DeadlineExceeded', 'InvalidEvidence', 'UndeclaredReason']);

const OUTCOME_TONE: Partial<Record<RecordPhase, OutcomeTone>> = { Succeeded: 'ok', Failed: 'fault', Cancelled: 'unknown' };

const RESULT_TONE: Record<OperationResultKey, OutcomeTone> = {
  Succeeded: 'ok', Failed: 'fault', Refused: 'attention', Interrupted: 'attention', Unknown: 'attention', Stopped: 'attention', Cancelled: 'unknown',
};

/**
 * How a recorded outcome reads, in the words staff Activity uses
 * (hack/activity-policies/policies.py): a missing or unexpected result reads
 * as unknown, and a qualification that succeeded reads Passed.
 */
function recordedOutcome(record: OperationRecord, outcome: OperationOutcomeStatus): OperationOutcome {
  const result = Object.hasOwn(OPERATION_RESULT_WORDS, outcome.result ?? '') ? outcome.result : 'Unknown';
  if (result === 'Succeeded') return { label: record.kind === 'DeviceCommissioning' ? W.qualification.passed : OPERATION_RESULT_WORDS.Succeeded.staff, tone: 'ok' };
  const detail = (result !== 'Cancelled' && outcome.cause?.message) || (record.message ?? record.reason);
  return { label: OPERATION_RESULT_WORDS[result].staff, tone: RESULT_TONE[result], ...(detail && { detail }) };
}

/**
 * How an operation ended: its recorded outcome, or for one that ended before
 * Fleet recorded outcomes, and for the kinds without one, its phase. The
 * evidence of a qualification whose server failed says more than its outcome
 * does, so that is read first.
 *
 * By phase, a refusal at admission reads Refused. After that,
 * every kind reads its phase, except a qualification: its phase Succeeded
 * means the run finished, and the evidence says whether the server passed.
 * Its phase Failed is a refusal or a run whose result Fleet never got, so it
 * never reads as a failed burn-in.
 * A diagnostic that booted reads as its boot, not as a qualification.
 */
export function operationOutcome(record: OperationRecord): OperationOutcome | undefined {
  const { phase, outcome } = record;
  if (!phase || !ENDED.has(phase)) return undefined;
  const evidenced = phase === 'Succeeded' && outcome?.result === 'Failed' && record.qualification?.result === 'Failed';
  if (outcome && !evidenced) return recordedOutcome(record, outcome);
  const detail = record.message ?? record.reason;
  // A wipe request refused before it recorded an acceptance never ran a wipe.
  // Any other kind that failed without an admission was refused, and nothing ran.
  const taken = record.kind === 'DeviceWipeRequest' ? record.accepted : wasAdmitted(record);
  if (phase === 'Failed' && !taken) return { label: W.qualification.refused, tone: 'attention', ...(detail && { detail }) };
  if (record.kind !== 'DeviceCommissioning' || phase === 'Cancelled') return { label: W.phases[phase], tone: OUTCOME_TONE[phase]!, ...(detail && { detail }) };
  const words = W.qualification;
  if (phase === 'Failed') return { label: !record.reason || UNPROVEN.has(record.reason) ? words.noResult : words.refused, tone: 'attention', ...(detail && { detail }) };
  const found = record.qualification;
  if (found?.result === 'Passed') return { label: words.passed, tone: 'ok' };
  if (found?.result !== 'Failed') return { label: words.noResult, tone: 'attention', ...(detail && { detail }) };
  if (found.diagnosticBoot) {
    const delivered = found.diagnosticBoot === 'Passed';
    const said = found.mismatches?.join('; ');
    return { label: delivered ? words.diagnostic.delivered : words.diagnostic.notDelivered, tone: delivered ? 'ok' : 'fault', ...(said && { detail: said }) };
  }
  const where = (found.failedPhase && words.failedAt[found.failedPhase]) ?? words.failedSomewhere;
  return { label: words.failed, tone: 'fault', detail: [where, found.mismatches?.join('; ')].filter(Boolean).join(': ') };
}

const time = (value?: string) => { const at = value ? Date.parse(value) : NaN; return Number.isFinite(at) ? at : undefined; };

/**
 * The one reading of an operation: its phase, the time since Fleet admitted
 * it (to its end once ended), and whether it is past the plan's expected
 * duration or past Fleet's own deadline.
 */
export function operationView(record: OperationRecord, now: number): OperationView {
  const running = !ENDED.has(record.phase);
  const words = W.kinds[record.kind];
  // The kind's word only: custody, which the rows and the Server page read, does not record a power operation's action.
  const kindLabel = running ? words.running : words.ended;
  const progress = running ? record.progress : undefined;
  const phaseLabel = operationOutcome(record)?.label ?? (progress ? W.steps[progress.step] ?? progress.step : record.phase ? W.phases[record.phase] : W.phases.unknown);
  const start = time(record.admittedAt) ?? time(record.createdAt);
  const end = running ? now : time(record.finishedAt);
  const elapsedMs = start !== undefined && end !== undefined ? Math.max(0, end - start) : undefined;
  const deadline = time(record.deadline);
  const lastReport = time(progress?.lastReportAt);
  // Silence counts from the last report, or from the step's start before the first one.
  const heard = lastReport ?? time(progress?.stepStartedAt);
  const silentMs = progress && REPORTING_STEPS.has(progress.step) && heard !== undefined ? now - heard : undefined;
  const timing: OperationTiming = !running ? 'normal'
    : deadline !== undefined && now > deadline ? 'overdue'
      : silentMs !== undefined && silentMs > STALL_MS ? 'stalled'
        : record.expectedMs && elapsedMs !== undefined && elapsedMs > record.expectedMs ? 'slow' : 'normal';
  const elapsed = elapsedMs !== undefined ? durationWords(elapsedMs) : undefined;
  const reported = progress && lastReport !== undefined ? W.reported(durationWords(now - lastReport)) : undefined;
  const clock = (value?: string) => { const at = time(value); return at === undefined ? undefined : new Date(at).toISOString().slice(11, 16) + ' UTC'; };
  return {
    running,
    kindLabel,
    phaseLabel,
    ...(elapsedMs !== undefined && { elapsedMs, elapsed }),
    timing,
    ...(timing === 'stalled' && { timingLabel: W.timing.stalled(durationWords(silentMs!)), timingHint: W.timing.stalledHint }),
    ...(progress && { stepHint: W.stepHint(clock(progress.stepStartedAt) ?? '—', clock(progress.stepDeadline), clock(progress.lastReportAt)) }),
    ...(timing === 'slow' && { timingLabel: W.timing.slow, timingHint: W.timing.slowHint(durationWords(record.expectedMs!)) }),
    ...(timing === 'overdue' && { timingLabel: W.timing.overdue, timingHint: W.timing.overdueHint(new Date(deadline!).toISOString().replace('T', ' ').slice(0, 16) + ' UTC') }),
    line: [kindLabel, phaseLabel, elapsed, reported].filter(Boolean).join(' · '),
  };
}

// ---- Reading ----

export interface OperationsRead {
  records: OperationRecord[];
  /** Kinds that could not be read: listed as unknown, never as none running. */
  unreadable: OperationKind[];
}

async function listKind(kind: OperationKind, selector = ''): Promise<OperationRecord[]> {
  const items: RawOperation[] = [];
  const seen = new Set<string>();
  let continuation = '';
  do {
    const page = await proxyFetch<{ items?: RawOperation[]; metadata?: { continue?: string } }>(PROVIDER_PROJECT, `/apis/fleet.datumapis.com/v1alpha1/namespaces/${INVENTORY_NAMESPACE}/${PLURAL[kind]}?limit=500${selector}${continuation ? `&continue=${encodeURIComponent(continuation)}` : ''}`);
    items.push(...(page.items ?? []));
    continuation = page.metadata?.continue ?? '';
    if (continuation && seen.has(continuation)) throw new ApiError(502, 'Operation pagination repeated');
    seen.add(continuation);
  } while (continuation);
  return items.map((raw) => operationRecord(kind, raw));
}

/** Every operation of the six kinds; a kind that cannot be read is named, never shown as empty. */
export async function fetchOperations(): Promise<OperationsRead> {
  if (USE_FIXTURES) return { records: (await import('./operation-fixtures')).fixtureOperations(), unreadable: [] };
  const results = await Promise.allSettled(OPERATION_KINDS.map((kind) => listKind(kind)));
  return {
    records: results.flatMap((result) => (result.status === 'fulfilled' ? result.value : [])),
    unreadable: OPERATION_KINDS.filter((_, index) => results[index].status === 'rejected'),
  };
}

export const OPERATIONS_QUERY_KEY = [PLUGIN_ID, 'operations', PROVIDER_PROJECT, INVENTORY_NAMESPACE] as const;

/** The kinds a Server page reads for its operation banner: the ones custody admits on a server. */
export const DEVICE_OPERATION_KINDS: OperationKind[] = ['DeviceInstallation', 'DeviceWipe', 'DeviceBMCReset', 'DeviceCommissioning'];

/**
 * One Device incarnation's operations of DEVICE_OPERATION_KINDS, by the
 * device-uid label custody requires before it admits any operation
 * (internal/custody coordinator.go), so the read is the size of this
 * server's history. An operation created without the label is refused as
 * another Device's, and is not this incarnation's.
 */
export async function fetchDeviceOperations(device: { name: string; uid: string }): Promise<OperationsRead> {
  if (USE_FIXTURES) return { records: (await import('./operation-fixtures')).fixtureOperations().filter((record) => record.device === device.name && DEVICE_OPERATION_KINDS.includes(record.kind)), unreadable: [] };
  const selector = `&labelSelector=${encodeURIComponent(`${LABEL_DEVICE_UID}=${device.uid}`)}`;
  const results = await Promise.allSettled(DEVICE_OPERATION_KINDS.map((kind) => listKind(kind, selector)));
  return {
    records: results.flatMap((result) => (result.status === 'fulfilled' ? result.value.filter((record) => record.device === device.name) : [])),
    unreadable: DEVICE_OPERATION_KINDS.filter((_, index) => results[index].status === 'rejected'),
  };
}

export const deviceOperationsKey = (device: { metadata: { name: string; uid?: string } } | undefined) => [...OPERATIONS_QUERY_KEY, 'device', device?.metadata.name ?? '', device?.metadata.uid ?? ''] as const;

/**
 * This Device's operations, every 10 s; a failed read names every kind
 * unreadable. A stored Device always has a UID, so the skipped read without
 * one covers only an unsaved Device, which has no operations.
 */
export function useDeviceOperations(device: Device | undefined) {
  const uid = device?.metadata.uid;
  const read = useQuery({
    queryKey: deviceOperationsKey(device),
    queryFn: device && uid ? () => fetchDeviceOperations({ name: device.metadata.name, uid }) : skipToken,
    refetchInterval: 10_000,
    retry: false,
  });
  return read;
}

/**
 * Every operation of the six kinds, for Servers › Operations only: it is
 * the whole history of six collections, so it is read while that tab is
 * open, not for the rows.
 */
export function useOperations(enabled = true) {
  return useQuery({ queryKey: OPERATIONS_QUERY_KEY, queryFn: fetchOperations, enabled, refetchInterval: 10_000, retry: false });
}

/** A running operation as custody names it: the same phase, admission and deadline the operation's status carries. */
export function custodyOperation(custody: DeviceCustody): OperationRecord | undefined {
  const active = custody.spec.activeOperation;
  if (!active || !isKind(active.kind)) return undefined;
  return { kind: active.kind, name: active.name, device: custody.spec.deviceRef.name, phase: active.phase, admittedAt: active.admittedAt, deadline: active.deadline, fence: active.fence };
}

/** What runs on each Device, from the custody collection: one record per Device, so the read stays the size of the fleet. */
export interface RunningRead {
  byDevice: Map<string, OperationRecord>;
  /** True when custody could not be read: what runs is unknown, never "nothing". */
  failed: boolean;
}

async function fetchCustodies(): Promise<DeviceCustody[]> {
  if (USE_FIXTURES) {
    const { fixtureCustodyWithOperation, fixtureOperations } = await import('./operation-fixtures');
    return [...new Set(fixtureOperations().map((record) => record.device))].flatMap((name) => { const custody = fixtureCustodyWithOperation(name); return custody ? [custody] : []; });
  }
  const items: DeviceCustody[] = [];
  const seen = new Set<string>();
  let continuation = '';
  do {
    const page = await proxyFetch<{ items?: DeviceCustody[]; metadata?: { continue?: string } }>(PROVIDER_PROJECT, `/apis/fleet.datumapis.com/v1alpha1/namespaces/${INVENTORY_NAMESPACE}/devicecustodies?limit=500${continuation ? `&continue=${encodeURIComponent(continuation)}` : ''}`);
    items.push(...(page.items ?? []));
    continuation = page.metadata?.continue ?? '';
    if (continuation && seen.has(continuation)) throw new ApiError(502, 'Custody pagination repeated');
    seen.add(continuation);
  } while (continuation);
  return items;
}

/**
 * The running operation of every Device, for the Servers rows and the
 * Operations tab's count. `uidOf` gives a listed Device's UID: a custody whose
 * device-uid label names another incarnation is not this Device's.
 */
export function useRunningOperations(enabled: boolean, uidOf: (device: string) => string | undefined): RunningRead {
  const read = useQuery({ queryKey: [...OPERATIONS_QUERY_KEY, 'custodies'], queryFn: fetchCustodies, enabled, refetchInterval: 10_000, retry: false });
  const byDevice = useMemo(() => {
    const out = new Map<string, OperationRecord>();
    for (const custody of read.data ?? []) {
      // As the Server page's custody read does: only a custody that names the listed Device's incarnation counts.
      const uid = uidOf(custody.spec.deviceRef.name);
      if (!uid || custody.metadata.labels?.[LABEL_DEVICE_UID] !== uid) continue;
      const record = custodyOperation(custody);
      if (record) out.set(record.device, record);
    }
    return out;
  }, [read.data, uidOf]);
  // Custody does not carry a wipe's step: read each running wipe's status by name, so the read stays the size of what runs.
  const wipes = useMemo(() => [...byDevice.values()].filter((record) => record.kind === 'DeviceWipe' && !ENDED.has(record.phase)).map((record) => record.name).sort(), [byDevice]);
  const progress = useQuery({ queryKey: [...OPERATIONS_QUERY_KEY, 'progress', ...wipes], queryFn: () => fetchProgress(wipes), enabled: enabled && wipes.length > 0, refetchInterval: 10_000, retry: false, placeholderData: keepPreviousData });
  // The previous read stands in while a new set of wipes is read, so a wipe that starts or ends does not blank the others' steps; a name it lacks shows its phase.
  const merged = useMemo(() => {
    if (!progress.data?.size) return byDevice;
    const out = new Map(byDevice);
    for (const [device, record] of byDevice) {
      const step = record.kind === 'DeviceWipe' ? progress.data.get(record.name) : undefined;
      // Custody and the wipe are read apart, so a step can be from a fence custody has left.
      if (step && step.fence === record.fence) out.set(device, { ...record, progress: step.progress });
    }
    return out;
  }, [byDevice, progress.data]);
  return { byDevice: merged, failed: read.isError };
}

/** Each named DeviceWipe's step and the fence it is from, when it has one; a wipe that cannot be read shows its phase alone. */
async function fetchProgress(names: string[]): Promise<Map<string, { fence?: number; progress: OperationProgress }>> {
  const out = new Map<string, { fence?: number; progress: OperationProgress }>();
  if (USE_FIXTURES) return out;
  const reads = await Promise.allSettled(names.map((name) => proxyFetch<RawOperation>(PROVIDER_PROJECT, `/apis/fleet.datumapis.com/v1alpha1/namespaces/${INVENTORY_NAMESPACE}/${PLURAL.DeviceWipe}/${encodeURIComponent(name)}`)));
  reads.forEach((read, i) => {
    if (read.status !== 'fulfilled') return;
    const { fence, progress } = operationRecord('DeviceWipe', read.value);
    if (progress) out.set(names[i], { fence, progress });
  });
  return out;
}

const startedAt = (record: OperationRecord) => time(record.admittedAt) ?? time(record.createdAt) ?? 0;

/** A Device's running operation, newest first when records disagree; undefined when none runs. */
export function runningFor(records: OperationRecord[] | undefined, device: string): OperationRecord | undefined {
  return records?.filter((record) => record.device === device && !ENDED.has(record.phase)).sort((a, b) => startedAt(b) - startedAt(a))[0];
}

/** Running operations, and those that ended within `windowMs` of now, newest first. */
export function recentOperations(records: OperationRecord[], now: number, windowMs = 24 * 3_600_000): OperationRecord[] {
  return records.filter((record) => !ENDED.has(record.phase) || (time(record.finishedAt) ?? 0) >= now - windowMs).sort((a, b) => startedAt(b) - startedAt(a));
}

export const isRunning = (record: OperationRecord) => !ENDED.has(record.phase);

// ---- One Device's running operation, for the Server page ----

/**
 * The Device's running operation, as custody names it: the same record the
 * Servers rows read from the custody collection, so operationView reads it
 * the same. Custody is the authority on what runs on a Device and is already
 * read for the Server page's power, so this adds no read.
 */
export function useDeviceOperation(device: Device | undefined): OperationRecord | undefined {
  const custody = useCustody(device);
  return custody.data ? custodyOperation(custody.data) : undefined;
}
