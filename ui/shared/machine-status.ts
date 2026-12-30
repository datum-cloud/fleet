// Shared by ui/consumer and ui/provider. Keep this file free of package
// imports: each plugin has its own node_modules.
//
// Readers for what Fleet reports of a Machine and its operations: the OS
// status, how an install or a device operation ended, its steps, the power
// reading and the drives. Each returns labels from wording.ts and the API's own
// sentences as written; none parses a message or keeps a list of reasons.
// The components in ./ui render what these return.

import { findCondition, type Condition } from './conditions';
import type { Hardware, MachineDrive, MachineOperatingSystem, MachineOSImage, Machine, NetworkInterfaceStatus, PowerState } from './fleet-api';
import type { Installation, InstallationProgress } from './installation-api';
import {
  CAUSE_SIDE_WORDS,
  DISK_EFFECT_WORDS,
  DRIVE_ERASE_WORDS,
  ERASE_STEP_WORDS,
  INSTALL_RESULT_WORDS,
  INSTALL_STEP_WORDS,
  NETWORK_ATTACH_STEPS,
  OPERATION_RESULT_WORDS,
  OS_STATE_WORDS,
  type DiskEffectKey,
  type EraseStepKey,
  type InstallResultKey,
  type InstallStepKey,
  type OperationResultKey,
  type OsStateKey,
  type StepStateKey,
} from './wording';

/** Who reads: each table in wording.ts has a staff and a customer word. */
export type Audience = 'staff' | 'customer';

const MINUTE = 60_000;

/** A power reading older than this is stale (Fleet's PowerReadingStaleAfter). */
export const POWER_READING_STALE_AFTER_MS = 10 * MINUTE;
/** A power setting not reached after this long reads amber. */
export const POWER_PENDING_SLOW_AFTER_MS = 10 * MINUTE;
/** A step that expects reports and had none for this long is stalled (Fleet's StallAfter). */
export const STEP_STALLED_AFTER_MS = 10 * MINUTE;

const time = (value: string | undefined) => (value ? Date.parse(value) : NaN);
const has = <K extends string>(table: Record<K, unknown>, key: string | undefined): key is K =>
  !!key && Object.prototype.hasOwnProperty.call(table, key);

// ---- Images ----

export interface OsImageView {
  /** The MachineImage's name: the exact image, for a tooltip or a command. */
  name: string;
  /** Such as "Debian 12": the catalog's display name, or the name without one. */
  label: string;
  /** Such as "15 Dec build"; absent for an image released without a build date. */
  build?: string;
  /** YYYY-MM-DD, as the catalog wrote it. */
  buildDate?: string;
}

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

/** "15 Dec build" from "2026-12-15". The date has no zone, so it is read as written. */
export function buildWords(buildDate: string | undefined): string | undefined {
  const match = buildDate && /^(\d{4})-(\d{2})-(\d{2})$/.exec(buildDate);
  if (!match) return undefined;
  const month = MONTHS[Number(match[2]) - 1];
  return month ? `${Number(match[3])} ${month} build` : undefined;
}

/** An image as an install recorded it. */
export function readImage(image: MachineOSImage | { name: string; displayName?: string; buildDate?: string } | undefined): OsImageView | undefined {
  if (!image?.name) return undefined;
  return { name: image.name, label: image.displayName || image.name, build: buildWords(image.buildDate), buildDate: image.buildDate || undefined };
}

// ---- OS status (Machine status.operatingSystem) ----

/**
 * How the OS status is drawn. `settled` is plain muted text (Installed, Not
 * installed, Existing system); `working` and `waiting` are work under way;
 * `attention` is a problem (OS unknown).
 */
export type OsTone = 'settled' | 'waiting' | 'working' | 'attention';

const OS_TONE: Record<OsStateKey, OsTone> = {
  NotInstalled: 'settled',
  ExistingSystem: 'settled',
  Installed: 'settled',
  Waiting: 'waiting',
  Installing: 'working',
  Reinstalling: 'working',
  Erasing: 'working',
  Unknown: 'attention',
};

export interface OsInstallRef {
  /** The Installation's name, to find it. Never shown. */
  installation: string;
  image?: OsImageView;
}

export interface OsStatusView {
  /** An unrecognised state reads as Unknown. */
  state: OsStateKey;
  /** The state's word. */
  label: string;
  tone: OsTone;
  /** The image the status names: the attempt's while one waits or runs, else the current one's. */
  image?: OsImageView;
  /** The last OS an install proved on the disk. */
  current?: OsInstallRef & { installedAt?: string };
  /** The install that waits or runs. */
  attempt?: OsInstallRef;
  /** The newest attempt since `current` that ended without success. A marker, never a state. */
  lastFailure?: OsInstallRef & { result: string; resultLabel: string; endedAt?: string };
}

/** The one OS status of a Machine, or undefined while it holds no server. */
export function readOsStatus(os: MachineOperatingSystem | undefined, audience: Audience = 'customer'): OsStatusView | undefined {
  if (!os) return undefined;
  const state: OsStateKey = has(OS_STATE_WORDS, os.state) ? os.state : 'Unknown';
  const current = os.current && { installation: os.current.installationRef.name, image: readImage(os.current.image), installedAt: os.current.installedAt };
  const attempt = os.attempt && { installation: os.attempt.installationRef.name, image: readImage(os.attempt.image) };
  const failure = os.lastFailure;
  const lastFailure = failure && {
    installation: failure.installationRef.name,
    image: readImage(failure.image),
    result: failure.outcome,
    resultLabel: installResultLabel(failure.outcome, audience),
    endedAt: failure.endedAt,
  };
  return {
    state,
    label: OS_STATE_WORDS[state][audience],
    tone: OS_TONE[state],
    image: (attempt ?? current)?.image,
    current,
    attempt,
    lastFailure,
  };
}

/** Whether the OS status says an install waits or runs. */
export const osInstalling = (os: OsStatusView | undefined) => os?.state === 'Installing' || os?.state === 'Reinstalling';

// ---- Outcomes ----

/** Only Failed is red. Every other ending that isn't a success is muted, whatever the phase. */
export type OutcomeTone = 'success' | 'danger' | 'muted';

export interface OutcomeView {
  result: string;
  label: string;
  tone: OutcomeTone;
  /** The step the operation stopped in, and its label. */
  stoppedAt?: string;
  stoppedAtLabel?: string;
  /** The cause's sentence, as the API wrote it. */
  cause?: string;
  /** The cause's code, for tests and staff detail; never shown to a customer. */
  causeReason?: string;
  /** Whose side the cause is on, as the API's code (NeedsYou, ProviderSide; Customer, Datum, Site, Server for staff). */
  side?: string;
  /** The side's label, for NeedsYou and ProviderSide. */
  sideLabel?: string;
  disk?: { effect: string; label: string; sentence: string };
  /** Offer the same request again only when safe; reason is the API's sentence for why not. */
  retry?: { safe: boolean; safety: string; reason?: string };
  next?: string;
  /** A device operation's staff sentence for what to do next. */
  nextMessage?: string;
  endedAt?: string;
  /** Only an install the phase Replaced: when the later install completed. */
  replacedAt?: string;
}

const outcomeTone = (result: string): OutcomeTone =>
  result === 'Installed' || result === 'Succeeded' ? 'success' : result === 'Failed' ? 'danger' : 'muted';

function installResultLabel(result: string, audience: Audience): string {
  return has(INSTALL_RESULT_WORDS, result) ? INSTALL_RESULT_WORDS[result as InstallResultKey][audience] : result;
}

function diskView(effect: string | undefined): OutcomeView['disk'] {
  if (!has(DISK_EFFECT_WORDS, effect)) return undefined;
  return { effect, ...DISK_EFFECT_WORDS[effect as DiskEffectKey] };
}

/** How an Installation ended, or undefined while it waits or runs. Replaced reads as its own ending. */
export function readInstallationOutcome(installation: Installation, audience: Audience = 'customer'): OutcomeView | undefined {
  const status = installation.status;
  const outcome = status?.outcome;
  if (!outcome) return undefined;
  const replaced = status?.phase === 'Replaced';
  const stoppedAt = outcome.stoppedAt || undefined;
  return {
    result: replaced ? 'Replaced' : outcome.result,
    label: replaced ? INSTALL_RESULT_WORDS.Replaced[audience] : installResultLabel(outcome.result, audience),
    tone: replaced ? 'muted' : outcomeTone(outcome.result),
    stoppedAt,
    stoppedAtLabel: has(INSTALL_STEP_WORDS, stoppedAt) ? INSTALL_STEP_WORDS[stoppedAt as InstallStepKey][audience] : undefined,
    cause: outcome.cause?.message || undefined,
    causeReason: outcome.cause?.reason,
    side: outcome.cause?.side || undefined,
    sideLabel: has(CAUSE_SIDE_WORDS, outcome.cause?.side) ? CAUSE_SIDE_WORDS[outcome.cause!.side as 'NeedsYou'][audience] : undefined,
    disk: diskView(outcome.diskEffect),
    retry: outcome.retry && { safe: outcome.retry.safety === 'Safe', safety: outcome.retry.safety, reason: outcome.retry.reason || undefined },
    next: outcome.next,
    endedAt: status?.completedAt,
    replacedAt: replaced ? status?.replacedAt : undefined,
  };
}

/** A device operation's status.outcome (internal/api/operations/v1alpha1/outcome.go). */
export interface DeviceOperationOutcome {
  result: string;
  stoppedAt?: string;
  cause?: { reason: string; side?: string; message: string };
  diskEffect?: string;
  diskProof?: string;
  retry?: { safety: string; reason?: string };
  next: string;
  nextMessage?: string;
}

/** One kept step of a device operation (status.steps). */
export interface DeviceOperationStep {
  step: string;
  startedAt: string;
  endedAt?: string;
  state: string;
}

/** The status fields of DeviceInstallation, DeviceWipe, DeviceCommissioning and DeviceBMCReset these readers use. */
export interface DeviceOperationStatus {
  phase?: string;
  deadline?: string;
  finishedAt?: string;
  outcome?: DeviceOperationOutcome;
  progress?: {
    step: string;
    stepStartedAt: string;
    stepDeadline?: string;
    lastReportAt?: string;
    reportExpected?: boolean;
    stalledMessage?: string;
    overdueMessage?: string;
  };
  steps?: DeviceOperationStep[];
  omittedSteps?: number;
  waiting?: { reason: string; since: string };
}

/** How a device operation ended, in staff words, or undefined while it runs. `stepLabel` names its steps. */
export function readDeviceOperationOutcome(status: DeviceOperationStatus | undefined, stepLabel: (step: string) => string = (step) => step): OutcomeView | undefined {
  const outcome = status?.outcome;
  if (!outcome) return undefined;
  return {
    result: outcome.result,
    label: has(OPERATION_RESULT_WORDS, outcome.result) ? OPERATION_RESULT_WORDS[outcome.result as OperationResultKey].staff : outcome.result,
    tone: outcomeTone(outcome.result),
    stoppedAt: outcome.stoppedAt || undefined,
    stoppedAtLabel: outcome.stoppedAt ? stepLabel(outcome.stoppedAt) : undefined,
    cause: outcome.cause?.message || undefined,
    causeReason: outcome.cause?.reason,
    side: outcome.cause?.side || undefined,
    disk: diskView(outcome.diskEffect),
    retry: outcome.retry && { safe: outcome.retry.safety === 'Safe', safety: outcome.retry.safety, reason: outcome.retry.reason || undefined },
    next: outcome.next,
    nextMessage: outcome.nextMessage || undefined,
    endedAt: status?.finishedAt,
  };
}

// ---- Steps ----

export interface StepView {
  /** The API's step name. */
  name: string;
  label: string;
  /** The API's state, or Stalled for a running step that is. */
  state: StepStateKey;
  startedAt?: string;
  endedAt?: string;
  /** From start to end, or to now while it runs. */
  durationMs?: number;
}

export interface StepsView {
  steps: StepView[];
  /** The step that runs, or -1. */
  current: number;
  lastReportAt?: string;
  /** The server is expected to report in the current step. */
  reportExpected: boolean;
  stepDeadline?: string;
  deadline?: string;
  /** The current step expects reports and had none for STEP_STALLED_AFTER_MS. */
  stalled: boolean;
  /** A deadline passed before the result came. */
  overdue: boolean;
  /** The API's sentences for a stalled or overdue step (device operations only). */
  stalledMessage?: string;
  overdueMessage?: string;
  /** Kept steps the API dropped to stay within its bound. */
  omitted: number;
}

const STEP_STATES = new Set<string>(['Pending', 'Running', 'Stopping', 'Done', 'Skipped', 'Failed', 'Cancelled', 'Unknown']);

function toStep(name: string, label: string, state: string, startedAt: string | undefined, endedAt: string | undefined, now: number): StepView {
  const start = time(startedAt);
  const end = endedAt ? time(endedAt) : state === 'Running' || state === 'Stopping' ? now : NaN;
  const ms = end - start;
  return {
    name,
    label,
    state: STEP_STATES.has(state) ? (state as StepStateKey) : 'Unknown',
    startedAt,
    endedAt,
    durationMs: Number.isFinite(ms) && ms >= 0 ? ms : undefined,
  };
}

function stallAndOverdue(view: Omit<StepsView, 'stalled' | 'overdue'>, now: number): StepsView {
  const step = view.steps[view.current];
  const since = Math.max(time(view.lastReportAt) || 0, time(step?.startedAt) || 0);
  const stalled = !!step && view.reportExpected && since > 0 && now - since > STEP_STALLED_AFTER_MS;
  const overdue = !!step && [view.stepDeadline, view.deadline].some((deadline) => time(deadline) < now);
  const steps = stalled ? view.steps.map((s, i) => (i === view.current ? { ...s, state: 'Stalled' as const } : s)) : view.steps;
  return { ...view, steps, stalled, overdue };
}

/** An Installation's five customer steps. */
export function readInstallationSteps(progress: InstallationProgress | undefined, now: number, audience: Audience = 'customer'): StepsView | undefined {
  if (!progress?.steps?.length) return undefined;
  const steps = progress.steps.map((s) =>
    toStep(s.name, has(INSTALL_STEP_WORDS, s.name) ? INSTALL_STEP_WORDS[s.name as InstallStepKey][audience] : s.name, s.state, s.startedAt, s.endedAt, now),
  );
  return stallAndOverdue(
    {
      steps,
      current: steps.findIndex((s) => s.state === 'Running'),
      lastReportAt: progress.lastReportAt,
      reportExpected: !!progress.reportExpected,
      stepDeadline: progress.stepDeadline,
      deadline: progress.deadline,
      omitted: 0,
    },
    now,
  );
}

/**
 * A device operation's kept steps, with its open step from status.progress.
 * Staff label their kind's steps with `stepLabel`; a customer view folds them
 * into customer steps with INSTALL_CUSTOMER_STEP first.
 */
export function readDeviceOperationSteps(status: DeviceOperationStatus | undefined, now: number, stepLabel: (step: string) => string = (step) => step): StepsView | undefined {
  const kept = status?.steps ?? [];
  const progress = status?.progress;
  if (!kept.length && !progress) return undefined;
  const steps = kept.map((s) => toStep(s.step, stepLabel(s.step), s.state, s.startedAt, s.endedAt, now));
  // The progress report can be newer than the kept list.
  if (progress && !kept.some((s) => s.step === progress.step && s.startedAt === progress.stepStartedAt)) {
    steps.push(toStep(progress.step, stepLabel(progress.step), 'Running', progress.stepStartedAt, undefined, now));
  }
  const running = steps.map((s) => s.state).lastIndexOf('Running');
  return stallAndOverdue(
    {
      steps,
      current: running,
      lastReportAt: progress?.lastReportAt,
      reportExpected: !!progress?.reportExpected,
      stepDeadline: progress?.stepDeadline,
      deadline: status?.finishedAt ? undefined : status?.deadline,
      stalledMessage: progress?.stalledMessage || undefined,
      overdueMessage: progress?.overdueMessage || undefined,
      omitted: status?.omittedSteps ?? 0,
    },
    now,
  );
}

/**
 * Which customer step each staff step of a DeviceInstallation falls in, as
 * Fleet maps them (internal/staging/installation_result.go customerSteps).
 * Resuming and Undoing stay in the customer step the run was in, so they are
 * not here; WaitingForSite holds no staff step.
 */
export const INSTALL_CUSTOMER_STEP: Readonly<Record<string, InstallStepKey>> = {
  PoweringOff: 'PreparingServer',
  ArmingBoot: 'PreparingServer',
  PoweringOn: 'PreparingServer',
  AwaitingInstaller: 'StartingInstaller',
  InstallerRunning: 'StartingInstaller',
  WritingImage: 'WritingDisk',
  WritingBootData: 'WritingDisk',
  RestartingToDisk: 'FirstBoot',
  AwaitingFirstBoot: 'FirstBoot',
  CheckingEvidence: 'FirstBoot',
};

/**
 * Which customer erase step each staff step of a release DeviceWipe falls in,
 * as Fleet maps them (internal/allocation/erase.go customerSteps). Resuming
 * and Undoing stay in the step before them, so they are not here.
 */
export const ERASE_CUSTOMER_STEP: Readonly<Record<string, 'Preparing' | 'StartingEraser' | 'Erasing' | 'Verifying'>> = {
  PoweringOff: 'Preparing',
  ArmingBoot: 'Preparing',
  PoweringOn: 'Preparing',
  AwaitingInstaller: 'StartingEraser',
  InstallerRunning: 'StartingEraser',
  BMCErasing: 'Erasing',
  Erasing: 'Erasing',
  Verifying: 'Verifying',
  CheckingEvidence: 'Verifying',
};

// ---- Waiting installs ----

/** The Ready reasons of an install that waits (operations WaitingReasons), each with a fixed sentence from the API. */
export const INSTALL_WAITING_REASONS: ReadonlySet<string> = new Set([
  'PredecessorInstalling',
  'ServerBusy',
  'ServerCheck',
  'SiteUnavailable',
  'AddressUnavailable',
  'WaitingForSite',
  'Delayed',
]);

/**
 * Why an install waits: the reason and the API's sentence on its Ready
 * condition. Only a waiting reason's message counts; any other is not a
 * sentence written for this.
 */
export function readInstallationWaiting(installation: Installation | undefined): { reason: string; message?: string; since?: string } | undefined {
  const ready = findCondition(installation?.status?.conditions ?? [], 'Ready');
  if (!ready || ready.status === 'True' || !INSTALL_WAITING_REASONS.has(ready.reason ?? '')) return undefined;
  return { reason: ready.reason!, message: ready.message || undefined, since: ready.lastTransitionTime };
}

// ---- Power (Machine status.power and spec.powerState) ----

export interface PowerView {
  /** The newest reading that counts, whatever its age. */
  state: PowerState | 'Unknown';
  observedAt?: string;
  ageMs?: number;
  /** Older than POWER_READING_STALE_AFTER_MS: show it muted with its age, never as current. */
  stale: boolean;
  /** The lasting setting (spec.powerState); absent when power is unmanaged. */
  setting?: PowerState;
  /** The setting is not reached yet. `slow` once it has waited POWER_PENDING_SLOW_AFTER_MS. */
  pending?: { target: PowerState; since?: string; slow: boolean };
  /** PowerRequestFulfilled while it is not True: the API's reason and sentence. */
  request?: { reason?: string; message?: string; status: Condition['status'] };
}

/** The current power, or Unknown when the reading is stale. For decisions such as a lit drawing or Running. */
export const currentPower = (power: PowerView | undefined) => (!power ? undefined : power.stale ? 'Unknown' : power.state);

/** What readPower reads of a Machine: its power reading and setting. */
export interface PowerSource {
  spec: { powerState?: PowerState };
  status?: { power?: NonNullable<Machine['status']>['power']; conditions?: Condition[] };
}

/** The part of a Machine readPower reads: its setting, its power, and PowerRequestFulfilled. */
export const powerSource = (machine: PowerSource): PowerSource => ({
  spec: { powerState: machine.spec.powerState },
  status: {
    power: machine.status?.power,
    conditions: (machine.status?.conditions ?? []).filter((c) => c.type === 'PowerRequestFulfilled'),
  },
});

export function readPower(machine: PowerSource, now: number): PowerView | undefined {
  const power = machine.status?.power;
  const setting = machine.spec.powerState;
  if (!power && !setting) return undefined;
  // A state this reader does not know reads Unknown, as the OS status does.
  const state: PowerView['state'] = power?.state === 'On' || power?.state === 'Off' ? power.state : 'Unknown';
  const observed = time(power?.observedAt);
  const ageMs = Number.isFinite(observed) ? Math.max(now - observed, 0) : undefined;
  const stale = state !== 'Unknown' && (ageMs === undefined || ageMs > POWER_READING_STALE_AFTER_MS);
  const pendingSince = time(power?.pendingSince);
  // Only Fleet's pendingSince says the setting waits: while other work holds
  // the server, such as an install, a reading that differs is not pending.
  const pending =
    setting && power?.pendingSince
      ? { target: setting, since: power.pendingSince, slow: Number.isFinite(pendingSince) && now - pendingSince > POWER_PENDING_SLOW_AFTER_MS }
      : undefined;
  const condition = findCondition(machine.status?.conditions ?? [], 'PowerRequestFulfilled');
  return {
    state,
    observedAt: power?.observedAt,
    ageMs,
    stale,
    setting,
    pending,
    request: condition && condition.status !== 'True' ? { reason: condition.reason, message: condition.message || undefined, status: condition.status } : undefined,
  };
}

// ---- Drives (Machine status.storage.drives) ----

export interface DriveView {
  /** disk-0, disk-1: the API's name. Not for a customer. */
  name: string;
  /** Such as "960 GB"; absent when not reported. */
  size?: string;
  type?: string;
  boot: boolean;
  erase?: { state: string; label: string; percent?: number; startedAt?: string; erasedAt?: string };
}

/** Decimal units, as drives are sold: "960 GB", "3.84 TB". 999.5 GB and more rounds to 1 TB. */
export function driveSize(bytes: number | undefined): string | undefined {
  if (!bytes || bytes <= 0 || !Number.isFinite(bytes)) return undefined;
  const plain = (value: number, digits: number) => value.toLocaleString('en-US', { maximumFractionDigits: digits });
  return bytes >= 999.5e9 ? `${plain(bytes / 1e12, 2)} TB` : `${plain(bytes / 1e9, 0)} GB`;
}

export function readDrive(drive: MachineDrive, audience: Audience = 'customer'): DriveView {
  const erase = drive.erase;
  return {
    name: drive.name,
    size: driveSize(drive.sizeBytes),
    type: drive.type || undefined,
    boot: !!drive.boot,
    erase: erase && {
      state: erase.state,
      label: has(DRIVE_ERASE_WORDS, erase.state) ? DRIVE_ERASE_WORDS[erase.state][audience] : erase.state,
      percent: erase.state === 'Erasing' ? erase.percent : undefined,
      startedAt: erase.startedAt,
      erasedAt: erase.erasedAt,
    },
  };
}

// ---- Release erase (Machine status.release.erase and each drive's erase) ----

/** The four customer steps of a release erase, in order. */
export const ERASE_STEPS: readonly EraseStepKey[] = ['Preparing', 'StartingEraser', 'Erasing', 'Verifying'];

export interface EraseView {
  /** The four customer steps: those before the reported one done, it running, the rest pending. All done once proven. */
  steps: StepsView;
  /**
   * The wipe's checked result proved the erase: the step is gone and every
   * drive reads Erased. Per-drive progress alone never proves it.
   */
  proven: boolean;
}

/**
 * A release erase as its customer steps. Undefined until the erase reports a
 * step, and after one that ended without proof. Fleet reports only the
 * current step, so the steps carry no times.
 */
export function readErase(machine: Pick<Machine, 'status'>, audience: Audience = 'customer'): EraseView | undefined {
  const step = machine.status?.release?.erase?.step;
  const drives = machine.status?.storage?.drives ?? [];
  const proven = !step && drives.length > 0 && drives.every((drive) => drive.erase?.state === 'Erased');
  const at = has(ERASE_STEP_WORDS, step) ? ERASE_STEPS.indexOf(step) : -1;
  if (!proven && at < 0) return undefined;
  const steps = ERASE_STEPS.map((name, index) => ({
    name,
    label: ERASE_STEP_WORDS[name][audience],
    state: (proven || index < at ? 'Done' : index === at ? 'Running' : 'Pending') as StepStateKey,
  }));
  return { steps: { steps, current: proven ? -1 : at, reportExpected: false, stalled: false, overdue: false, omitted: 0 }, proven };
}

// ---- Network ports (allocated hardware interfaces and Machine status.network) ----

/** Where a port stands: attached and ready, attaching, failed to attach, or with nothing attached. */
export type PortState = 'connected' | 'waiting' | 'failing' | 'none';

export interface PortAddressView {
  address: string;
  family?: string;
  /** An external address: reachable from the internet. */
  public: boolean;
  primary: boolean;
}

export interface PortView {
  /** The interface name, the same on the hardware and the network. */
  name: string;
  /** The link speed as a rate, such as 25 Gb/s; absent when not reported. */
  speed?: string;
  /** The attached network's name. Absent when nothing is attached. */
  network?: string;
  addresses: PortAddressView[];
  mac?: string;
  mtu?: number;
  gateways: string[];
  routes: { destination: string; gateway?: string }[];
  dns: string[];
  searchDomains: string[];
  state: PortState;
  /** The first attach step that is not done, while waiting or failing, and since when. */
  step?: { type: string; since?: string };
}

const unique = (values: (string | undefined)[]) => [...new Set(values.filter((value): value is string => !!value))];

function attachState(status: NetworkInterfaceStatus): Pick<PortView, 'state' | 'step'> {
  const conditions = status.conditions ?? [];
  // Fleet copies the network's three attach conditions; a missing one is not reported yet.
  const steps = NETWORK_ATTACH_STEPS.map((type) => ({ type, condition: findCondition(conditions, type) }));
  const failed = steps.find(({ condition }) => condition?.status === 'False');
  const open = failed ?? steps.find(({ condition }) => condition?.status !== 'True');
  if (!open) return { state: 'connected' };
  return { state: failed ? 'failing' : 'waiting', step: { type: open.type, since: open.condition?.lastTransitionTime } };
}

/**
 * A link speed as a rate: the hardware's "25G" reads "25 Gb/s". A value of
 * another shape is shown as reported.
 */
export function portSpeed(speed: string | undefined): string | undefined {
  const value = speed?.trim();
  if (!value) return undefined;
  const match = /^(\d+(?:\.\d+)?)\s*([kMGT])(?:b(?:it)?(?:ps|\/s)?)?(?:E)?$/i.exec(value);
  if (!match) return value;
  const unit = match[2].toLowerCase() === 'k' ? 'k' : match[2].toUpperCase();
  return `${match[1]} ${unit}b/s`;
}

function toPort(name: string, speed: string | undefined, status: NetworkInterfaceStatus | undefined): PortView {
  const addresses: PortAddressView[] = [
    ...(status?.externalAddresses ?? []).map((a) => ({ address: a.address, family: a.family, public: true, primary: false })),
    ...(status?.addresses ?? []).map((a) => ({ address: a.address, family: a.family, public: false, primary: !!a.primary })),
  ].filter((a) => !!a.address);
  return {
    name,
    speed: portSpeed(speed),
    network: status?.network?.name || undefined,
    addresses,
    mac: status?.macAddress || undefined,
    mtu: status?.mtu || undefined,
    gateways: unique((status?.addresses ?? []).map((a) => a.gateway)),
    routes: (status?.routes ?? []).filter((r) => !!r.destination),
    dns: unique(status?.dns?.servers ?? []),
    searchDomains: unique(status?.dns?.searchDomains ?? []),
    ...(status ? attachState(status) : { state: 'none' as const }),
  };
}

/**
 * Each port of the server, in the order its controller reported them, with
 * the network attached to it by the same name. A port with no attachment is
 * `none`; an attachment on a port the hardware did not report comes last.
 */
export function readPorts(machine: { status?: { allocatedHardware?: { hardware?: Hardware }; network?: { interfaces?: NetworkInterfaceStatus[] } } }): PortView[] {
  const reported = machine.status?.allocatedHardware?.hardware?.interfaces ?? [];
  const attached = machine.status?.network?.interfaces ?? [];
  const byName = new Map(attached.filter((i) => !!i.name).map((i) => [i.name, i]));
  const ports = reported.filter((i) => !!i.name).map((i) => toPort(i.name, i.speed, byName.get(i.name)));
  const known = new Set(ports.map((p) => p.name));
  return [...ports, ...attached.filter((i) => !!i.name && !known.has(i.name)).map((i) => toPort(i.name, undefined, i))];
}
