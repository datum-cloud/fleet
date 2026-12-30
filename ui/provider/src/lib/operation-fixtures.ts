// Synthetic operations for the fixture preview and tests (slice P4). Times are
// relative to when the fixture is read, so the preview always shows two
// qualifications on time, a wipe past Fleet's deadline (Needs action), a
// power operation running, and a few that ended today.

import { FIXTURE_NAMES } from './inventory-fixtures';
import type { DeviceCustody } from '../../../shared/fleet-api';
import { fixtureCommissionings, qualifyScenario } from './commissioning-fixtures';
import { operationRecord, runningFor, type OperationKind, type OperationRecord, type RawOperation } from './operations';
import { fixtureCustody, fixturePowerOperations, incarnation } from './power-fixtures';
import { fixtureWipeRequests } from './wipe-fixtures';

const MIN = 60_000;
/** One anchor per page load, as real admission times are fixed: every read of the fixtures agrees, and elapsed time grows. */
const ANCHOR = Date.now();
// Half a minute off the minute, so the whole minutes the pages show do not flip between two reads seconds apart.
const at = (now: number, minutesAgo: number) => new Date(now - (minutesAgo + 0.5) * MIN).toISOString();

function op(kind: OperationKind, name: string, device: string, now: number, { startedMinutesAgo, deadlineMinutes, endedMinutesAgo, phase, burnIn, reason, action }: {
  startedMinutesAgo: number; deadlineMinutes: number; endedMinutesAgo?: number; phase: NonNullable<RawOperation['status']>['phase']; burnIn?: string; reason?: string; action?: RawOperation['spec']['action'];
}): OperationRecord {
  return operationRecord(kind, {
    metadata: { name, namespace: 'default', creationTimestamp: at(now, startedMinutesAgo + 1) },
    spec: {
      deviceRef: { name: device },
      authority: reason ? { serviceRequest: { reason } } : { allocationRef: { name: 'example-allocation' } },
      ...(action && { action }),
      ...(burnIn && { plan: { name: 'example-plan', content: { burnIn: { duration: burnIn } } } }),
    },
    status: {
      phase,
      admittedAt: at(now, startedMinutesAgo),
      deadline: at(now, startedMinutesAgo - deadlineMinutes),
      ...(endedMinutesAgo !== undefined && { finishedAt: at(now, endedMinutesAgo) }),
    },
  });
}

/**
 * Qualification of a fixture server no customer holds: 2 h 10 min into a
 * 3 h plan burn-in, so it is still on time; its deadline (plan plus 1 h
 * overhead, as internal/custody sets it) is 4 h after admission.
 */
export const FIXTURE_QUALIFICATION = { device: FIXTURE_NAMES.registrableServer, startedMinutesAgo: 130, burnIn: '3h0m0s', deadlineMinutes: 240 };

export function fixtureOperations(now = ANCHOR): OperationRecord[] {
  const q = FIXTURE_QUALIFICATION;
  // A Qualify scenario starts from a server nothing runs on, plus what the scenario or this page requested.
  const scenario = qualifyScenario();
  const requested = fixtureCommissionings(now);
  return [
    ...requested.map((raw) => operationRecord('DeviceCommissioning', raw)),
    ...standardOperations(now, q).filter((record) => !scenario || record.device !== FIXTURE_NAMES.availableServer),
  ];
}

function standardOperations(now: number, q: typeof FIXTURE_QUALIFICATION): OperationRecord[] {
  return [
    op('DeviceCommissioning', `${q.device}-commission-p4fix`, q.device, now, { startedMinutesAgo: q.startedMinutesAgo, deadlineMinutes: q.deadlineMinutes, phase: 'Dispatched', burnIn: q.burnIn, reason: 'new delivery PO-0001' }),
    // Past its plan's 1 h burn-in, still inside its 2 h deadline: on time, as Fleet records no shorter expectation.
    op('DeviceCommissioning', `${FIXTURE_NAMES.availableServer}-commission-slow1`, FIXTURE_NAMES.availableServer, now, { startedMinutesAgo: 95, deadlineMinutes: 120, phase: 'Dispatched', burnIn: '1h0m0s', reason: 'new delivery PO-0001' }),
    // A wipe past its 40 min deadline: Needs action.
    op('DeviceWipe', 'example-allocation-wipe-1', FIXTURE_NAMES.reservedServer, now, { startedMinutesAgo: 52, deadlineMinutes: 40, phase: 'Dispatched' }),
    op('DevicePowerOperation', `${q.device}-power-done1`, q.device, now, { startedMinutesAgo: 300, deadlineMinutes: 8, endedMinutesAgo: 298, phase: 'Succeeded', action: 'PowerCycle', reason: 'PDU swap (request r-0000a001)' }),
    op('DeviceInstallation', 'example-install-1', 'example-srv-a01-02', now, { startedMinutesAgo: 420, deadlineMinutes: 40, endedMinutesAgo: 395, phase: 'Failed' }),
    // The Device page's power fixtures, so a power cycle running there is listed here too.
    ...fixturePowerOperations.map((raw) => operationRecord('DevicePowerOperation', raw as RawOperation)),
    // The Server page's wipe requests, likewise.
    ...fixtureWipeRequests.map((raw) => operationRecord('DeviceWipeRequest', raw as RawOperation)),
  ];
}

/**
 * The custody fixture with the running operation the fixtures above put on
 * the Device, as the coordinator would record it: what the Server page reads
 * to find a Device's operation.
 */
export function fixtureCustodyWithOperation(name: string, now = ANCHOR): DeviceCustody | null {
  const custody = fixtureCustody(name);
  if (custody?.spec.activeOperation) return custody;
  // Custody names operations only: a wipe request is not one.
  const running = runningFor(fixtureOperations(now).filter((record) => record.kind !== 'DeviceWipeRequest'), name);
  if (!running || running.phase === 'Wiping') return custody;
  // A new custody carries its Device's incarnation, as the coordinator writes it.
  const base = custody ?? { metadata: { name, namespace: 'default', uid: `synthetic-custody-${name}`, labels: incarnation(name) }, spec: { deviceRef: { name }, holder: { type: 'None' as const }, fence: 1 } };
  return {
    ...base,
    spec: {
      ...base.spec,
      holder: running.kind === 'DeviceWipe' ? { type: 'Release' } : { type: 'Service' },
      activeOperation: { kind: running.kind, name: running.name, fence: base.spec.fence, phase: running.phase ?? 'Pending', admittedAt: running.admittedAt!, deadline: running.deadline!, creator: { username: 'staff@example.com' } },
    },
  };
}

// ---- Status the shared readers take ----

/** The synthetic device operations below, by what each shows. */
export type DeviceOperationFixture = 'running' | 'stalled' | 'waiting' | 'succeeded' | 'failed' | 'refused' | 'interrupted' | 'unknown' | 'stopped' | 'cancelled' | 'bmcReset';

const STALLED = "Check the server's console.";
const OVERDUE = 'Check the site.';
const done = (now: number, step: string, startedMinutesAgo: number, endedMinutesAgo: number, state: 'Done' | 'Failed' | 'Skipped' | 'Cancelled' | 'Unknown' = 'Done') =>
  ({ step, startedAt: at(now, startedMinutesAgo), endedAt: at(now, endedMinutesAgo), state });
const raw = (name: string, device: string, now: number, startedMinutesAgo: number, status: NonNullable<RawOperation['status']>): RawOperation => ({
  metadata: { name, namespace: 'default', creationTimestamp: at(now, startedMinutesAgo + 1) },
  spec: { deviceRef: { name: device }, creator: { username: 'alice@example.com' }, authority: { serviceRequest: { reason: 'synthetic example' } } },
  status,
});

/**
 * One device operation per state the shared readers name: a run with kept
 * steps, a stalled one, one waiting for its site, one per ended result, and a
 * BMC reset, which declares no steps. Each is the raw object, as the API
 * writes it; operationRecord reads it. They are not in the preview's list.
 */
export function fixtureDeviceOperations(now = ANCHOR): Record<DeviceOperationFixture, { kind: OperationKind; raw: RawOperation }> {
  const admitted = (minutesAgo: number, deadlineMinutes: number) => ({ admission: { fence: 4 }, fence: 4, admittedAt: at(now, minutesAgo), deadline: at(now, minutesAgo - deadlineMinutes) });
  const ended = (minutesAgo: number, deadlineMinutes: number, endedMinutesAgo: number) => ({ ...admitted(minutesAgo, deadlineMinutes), finishedAt: at(now, endedMinutesAgo) });
  return {
    running: { kind: 'DeviceWipe', raw: raw('node7-wipe-run1', 'node7', now, 30, {
      ...admitted(30, 120), phase: 'Dispatched',
      steps: [done(now, 'PoweringOff', 30, 29), done(now, 'ArmingBoot', 29, 28), done(now, 'PoweringOn', 28, 27), done(now, 'AwaitingInstaller', 27, 24), done(now, 'InstallerRunning', 24, 20), { step: 'Erasing', startedAt: at(now, 20), state: 'Running' }],
      progress: { step: 'Erasing', stepStartedAt: at(now, 20), lastReportAt: at(now, 1), reportExpected: true, stalledMessage: STALLED, overdueMessage: OVERDUE, drives: [
        { name: 'nvme0', state: 'Complete', method: 'CryptographicErase', erasedPercent: 100, verifiedPercent: 100, startedAt: at(now, 20), completedAt: at(now, 12) },
        { name: 'nvme1', state: 'Erasing', method: 'Overwrite', erasedPercent: 40, verifiedPercent: 0, startedAt: at(now, 12) },
      ] },
    }) },
    stalled: { kind: 'DeviceInstallation', raw: raw('node7-install-stall1', 'node7', now, 50, {
      ...admitted(50, 90), phase: 'Dispatched',
      steps: [done(now, 'PoweringOff', 50, 49), done(now, 'ArmingBoot', 49, 48), done(now, 'PoweringOn', 48, 47), done(now, 'AwaitingInstaller', 47, 45), { step: 'InstallerRunning', startedAt: at(now, 45), state: 'Running' }],
      progress: { step: 'InstallerRunning', stepStartedAt: at(now, 45), lastReportAt: at(now, 25), reportExpected: true, stalledMessage: STALLED, overdueMessage: OVERDUE },
    }) },
    waiting: { kind: 'DeviceInstallation', raw: raw('node7-install-wait1', 'node7', now, 3, {
      ...admitted(3, 90), phase: 'Admitted', waiting: { reason: 'WaitingForSite', since: at(now, 3) },
    }) },
    succeeded: { kind: 'DeviceInstallation', raw: raw('node7-install-ok1', 'node7', now, 80, {
      ...ended(80, 90, 40), phase: 'Succeeded',
      steps: [done(now, 'PoweringOff', 80, 79), done(now, 'ArmingBoot', 79, 78), done(now, 'PoweringOn', 78, 77), done(now, 'AwaitingInstaller', 77, 75), done(now, 'InstallerRunning', 75, 73), done(now, 'WritingImage', 73, 55), done(now, 'WritingBootData', 55, 54), done(now, 'RestartingToDisk', 54, 50), done(now, 'AwaitingFirstBoot', 50, 42), done(now, 'CheckingEvidence', 42, 40)],
      outcome: { result: 'Succeeded', diskEffect: 'Written', diskProof: 'InstallerWritten', next: 'None' },
    }) },
    failed: { kind: 'DeviceInstallation', raw: raw('node7-install-fail1', 'node7', now, 200, {
      ...ended(200, 90, 150), phase: 'Failed', reason: 'StepFailed',
      // The first step, and the latest: two between were dropped to keep the bound.
      omittedSteps: 2,
      steps: [done(now, 'PoweringOff', 200, 199), done(now, 'AwaitingInstaller', 196, 192), done(now, 'InstallerRunning', 192, 190), done(now, 'WritingImage', 190, 160, 'Failed'), done(now, 'Undoing', 160, 150, 'Failed')],
      outcome: { result: 'Failed', stoppedAt: 'WritingImage', cause: { reason: 'DiskWriteFailed', side: 'Server', message: 'The installer could not write the image to the disk.' }, diskEffect: 'MayHaveChanged', diskProof: 'InstallerWritten', retry: { safety: 'Unsafe', reason: 'The disk may hold part of the image.' }, next: 'Wipe', nextMessage: 'Wipe the server, then install again.' },
    }) },
    refused: { kind: 'DeviceWipe', raw: raw('ex1-wipe-refuse1', 'ex1', now, 300, {
      phase: 'Failed', reason: 'ServerBusy', finishedAt: at(now, 299),
      outcome: { result: 'Refused', cause: { reason: 'ServerBusy', side: 'Datum', message: 'Another operation was running on the server.' }, diskEffect: 'NothingSent', diskProof: 'NotAdmitted', retry: { safety: 'Safe' }, next: 'Retry' },
    }) },
    interrupted: { kind: 'DeviceCommissioning', raw: raw('ex1-commission-int1', 'ex1', now, 400, {
      ...ended(400, 240, 380), phase: 'Failed', reason: 'StepFailed',
      steps: [done(now, 'Inspecting', 400, 398), done(now, 'PoweringOff', 398, 397), done(now, 'ArmingBoot', 397, 396), done(now, 'PoweringOn', 396, 380, 'Failed')],
      outcome: { result: 'Interrupted', stoppedAt: 'PoweringOn', cause: { reason: 'Interrupted', side: 'Site', message: 'The site restarted while the server powered on.' }, diskEffect: 'Unchanged', diskProof: 'NotDelivered', retry: { safety: 'Safe' }, next: 'Retry' },
    }) },
    unknown: { kind: 'DeviceInstallation', raw: raw('ex1-install-unk1', 'ex1', now, 500, {
      ...ended(500, 90, 410), phase: 'Failed', reason: 'DeadlineExceeded',
      steps: [done(now, 'PoweringOff', 500, 499), done(now, 'ArmingBoot', 499, 498), done(now, 'PoweringOn', 498, 497), done(now, 'AwaitingInstaller', 497, 495), done(now, 'InstallerRunning', 495, 490), done(now, 'WritingImage', 490, 410, 'Unknown')],
      outcome: { result: 'Unknown', stoppedAt: 'WritingImage', cause: { reason: 'TimedOut', side: 'Server', message: 'The installer stopped reporting before the deadline.' }, diskEffect: 'MayHaveChanged', diskProof: 'InstallerBeforeWrite', retry: { safety: 'Unsafe', reason: 'The disk may hold part of the image.' }, next: 'Wipe', nextMessage: 'Wipe the server, then install again.' },
    }) },
    stopped: { kind: 'DeviceWipe', raw: raw('ex1-wipe-stop1', 'ex1', now, 600, {
      ...ended(600, 120, 570), phase: 'Cancelled',
      steps: [done(now, 'PoweringOff', 600, 599), done(now, 'ArmingBoot', 599, 598), done(now, 'PoweringOn', 598, 597), done(now, 'AwaitingInstaller', 597, 595), done(now, 'InstallerRunning', 595, 590), done(now, 'Erasing', 590, 572, 'Cancelled'), done(now, 'Undoing', 572, 570)],
      outcome: { result: 'Stopped', stoppedAt: 'Erasing', cause: { reason: 'Stopped', side: 'Datum', message: 'Staff stopped the wipe.' }, diskEffect: 'MayHaveChanged', diskProof: 'None', retry: { safety: 'Safe' }, next: 'Wipe' },
    }) },
    cancelled: { kind: 'DeviceInstallation', raw: raw('ex1-install-cancel1', 'ex1', now, 700, {
      phase: 'Cancelled', finishedAt: at(now, 699),
      outcome: { result: 'Cancelled', cause: { reason: 'MachineGone', side: 'Customer', message: 'The machine was deleted before the install started.' }, diskEffect: 'NothingSent', diskProof: 'NotAdmitted', next: 'None' },
    }) },
    bmcReset: { kind: 'DeviceBMCReset', raw: raw('node7-bmcreset-1', 'node7', now, 15, {
      ...ended(15, 20, 10), phase: 'Succeeded',
      outcome: { result: 'Succeeded', next: 'None' },
    }) },
  };
}
