import { describe, expect, it } from 'vitest';
import { FIXTURE_QUALIFICATION, fixtureOperations } from './operation-fixtures';
import type { DeviceCustody } from '../../../shared/fleet-api';
import { OPERATION_KINDS, custodyOperation, durationWords, goDurationMs, operationOutcome, operationRecord, operationView, recentOperations, runningFor, type OperationKind, type OperationOutcomeStatus, type RawOperation } from './operations';

const MIN = 60_000;

describe('operationView: one reading for the row, the Server page and Operations', () => {
  const now = Date.parse('2026-12-10T12:00:00Z');
  const qualification = runningFor(fixtureOperations(now), FIXTURE_QUALIFICATION.device)!;

  it('reads a running qualification as its kind, phase and time since admission', () => {
    const view = operationView(qualification, now);
    expect(view).toMatchObject({ running: true, kindLabel: 'Qualifying', phaseLabel: 'Sent to the site', elapsed: '2 h 10 min', timing: 'normal' });
    expect(view.line).toBe('Qualifying · Sent to the site · 2 h 10 min');
  });

  it('stays on time until Fleet\'s recorded deadline, then reads Needs action: no "taking longer" without a recorded expected duration', () => {
    // The deadline is 4 h after admission: past the 3 h burn-in it is still on time, as Fleet expects no shorter run.
    const late = operationView(qualification, now + 55 * MIN);
    expect([late.timing, late.timingLabel, late.elapsed]).toEqual(['normal', undefined, '3 h 5 min']);
    expect(qualification.expectedMs).toBeUndefined();
    const overdue = operationView(qualification, now + 111 * MIN);
    expect([overdue.timing, overdue.timingLabel]).toEqual(['overdue', 'Needs action']);
    expect(overdue.timingHint).toMatch(/deadline Fleet set/);
  });

  it('goes from on time to Needs action at the deadline for every kind', () => {
    const wipe = fixtureOperations(now).find((record) => record.kind === 'DeviceWipe')!;
    expect(wipe.expectedMs).toBeUndefined();
    expect(operationView(wipe, now).timing).toBe('overdue');
    expect(operationView(wipe, now - 13 * MIN).timing).toBe('normal');
  });

  it('counts an ended operation to its end and never flags it', () => {
    const power = fixtureOperations(now).find((record) => record.kind === 'DevicePowerOperation')!;
    const view = operationView(power, now);
    expect([view.running, view.kindLabel, view.phaseLabel, view.elapsed, view.timing]).toEqual([false, 'Power', 'Succeeded', '2 min', 'normal']);
    expect(power.requestId).toBe('r-0000a001');
  });

  it('lists running operations and those that ended in the last day, newest first', () => {
    const all = fixtureOperations(now);
    const recent = recentOperations(all, now);
    expect(recent.filter((record) => !record.finishedAt).length).toBe(all.filter((record) => !['Succeeded', 'Failed', 'Cancelled'].includes(record.phase ?? '')).length);
    expect(recent.every((record) => !record.finishedAt || Date.parse(record.finishedAt) >= now - 24 * 60 * MIN)).toBe(true);
    const starts = recent.map((record) => Date.parse(record.admittedAt ?? record.createdAt ?? '0'));
    expect(starts).toEqual([...starts].sort((a, b) => b - a));
  });
});

describe('a running wipe\'s step', () => {
  const now = Date.parse('2026-12-10T12:00:00Z');
  const at = (minutesAgo: number) => new Date(now - minutesAgo * MIN).toISOString();
  const wipe = (progress: RawOperation['status'] extends infer S ? S extends { progress?: infer P } ? P : never : never, phase: 'Dispatched' | 'Succeeded' = 'Dispatched') => operationRecord('DeviceWipe', {
    metadata: { name: 'w-1', creationTimestamp: at(40) },
    spec: { deviceRef: { name: 'device-a' } },
    status: { phase, admittedAt: at(30), deadline: new Date(now + 60 * MIN).toISOString(), progress },
  } as RawOperation);

  it('reads the step in place of the phase, with the age of the server\'s last report', () => {
    const view = operationView(wipe({ step: 'Erasing', stepStartedAt: at(20), lastReportAt: at(2) }), now);
    expect([view.phaseLabel, view.timing]).toEqual(['Erasing', 'normal']);
    expect(view.line).toBe('Wiping · Erasing · 30 min · report 2 min ago');
    expect(view.stepHint).toMatch(/^Step since 11:40 UTC · last report 11:58 UTC$/);
  });

  it('flags a reporting step with no report for 10 minutes, and no other step', () => {
    const stalled = operationView(wipe({ step: 'Erasing', stepStartedAt: at(20), lastReportAt: at(11) }), now);
    expect([stalled.timing, stalled.timingLabel]).toEqual(['stalled', 'No report for 11 min']);
    expect(stalled.timingHint).toBeDefined();
    // Before the first report, silence counts from the step's start.
    expect(operationView(wipe({ step: 'InstallerRunning', stepStartedAt: at(12) }), now).timing).toBe('stalled');
    expect(operationView(wipe({ step: 'InstallerRunning', stepStartedAt: at(9) }), now).timing).toBe('normal');
    // Waiting for the installer is not silence: its deadline is the boot window's.
    expect(operationView(wipe({ step: 'AwaitingInstaller', stepStartedAt: at(25) }), now).timing).toBe('normal');
  });

  it('keeps Needs action ahead of a stall', () => {
    const view = operationView(wipe({ step: 'Erasing', stepStartedAt: at(20), lastReportAt: at(15) }), now + 61 * MIN);
    expect(view.timing).toBe('overdue');
  });

  it('drops the step once the wipe ends', () => {
    const record = wipe({ step: 'CheckingEvidence', stepStartedAt: at(1) }, 'Succeeded');
    expect(record.progress).toBeUndefined();
    expect(operationView(record, now).phaseLabel).toBe('Succeeded');
  });

  it('shows an unknown step by its name', () => {
    expect(operationView(wipe({ step: 'Later', stepStartedAt: at(1) }), now).phaseLabel).toBe('Later');
  });
});

describe('reading the records', () => {
  it('parses Go durations as metav1.Duration writes them, and nothing else', () => {
    expect([goDurationMs('3h0m0s'), goDurationMs('45m'), goDurationMs('90s'), goDurationMs('1h30m'), goDurationMs('soon'), goDurationMs(undefined)]).toEqual([3 * 3_600_000, 45 * MIN, 90_000, 90 * MIN, undefined, undefined]);
  });

  it('takes the bulk request ID from the reason, and invents no expected duration', () => {
    const record = operationRecord('DevicePowerOperation', { metadata: { name: 'p' }, spec: { deviceRef: { name: 'd' }, authority: { serviceRequest: { reason: 'PDU swap (request r-1234abcd)' } }, action: 'On' } });
    expect([record.requestId, record.expectedMs]).toEqual(['r-1234abcd', undefined]);
  });

  it('takes an install\'s image label from the install, not from a customer Machine', () => {
    const install = (annotations?: Record<string, string>) => operationRecord('DeviceInstallation', { metadata: { name: 'i', ...(annotations && { annotations }) }, spec: { deviceRef: { name: 'node7' }, image: { name: 'debian-12-20261215' } } });
    expect(install({ 'fleet.datumapis.com/image-display-name': 'Debian 12' })).toMatchObject({ image: 'debian-12-20261215', imageLabel: 'Debian 12' });
    expect(install({ 'fleet.datumapis.com/image-display-name': ' ' }).imageLabel).toBeUndefined();
    expect(install().imageLabel).toBeUndefined();
  });

  it('words elapsed time in whole units', () => {
    expect([durationWords(45_000), durationWords(12 * MIN), durationWords(130 * MIN), durationWords(120 * MIN)]).toEqual(['45 s', '12 min', '2 h 10 min', '2 h']);
  });
});

describe('how an operation with a recorded outcome ended', () => {
  const ended = (kind: OperationKind, status: RawOperation['status']) => operationRecord(kind, { metadata: { name: 'r' }, spec: { deviceRef: { name: 'd' } }, status: { admittedAt: '2026-12-10T10:00:00Z', ...status } });
  const outcome = (result: string, message?: string) => ({ result, next: 'None', ...(message && { cause: { reason: 'X', message } }) }) as OperationOutcomeStatus;

  it.each([
    ['Failed', 'Failed', 'fault'],
    ['Refused', 'Refused', 'attention'],
    ['Interrupted', 'Interrupted', 'attention'],
    ['Unknown', 'Result unknown', 'attention'],
    ['Stopped', 'Stopped', 'attention'],
    ['Cancelled', 'Cancelled', 'unknown'],
  ])('reads a BMC reset in phase Failed with result %s as %s', (result, label, tone) => {
    const record = ended('DeviceBMCReset', { phase: 'Failed', reason: 'StepFailed', outcome: outcome(result) });
    expect(operationOutcome(record)).toEqual({ label, tone, detail: 'StepFailed' });
    expect(operationView(record, 0).phaseLabel).toBe(label);
  });

  it('reads the outcome for every kind that records one, with its cause', () => {
    for (const kind of ['DeviceInstallation', 'DeviceWipe', 'DeviceCommissioning', 'DeviceBMCReset'] as const) {
      expect(operationOutcome(ended(kind, { phase: 'Failed', reason: 'StepFailed', outcome: outcome('Interrupted', 'The site restarted.') }))).toEqual({ label: 'Interrupted', tone: 'attention', detail: 'The site restarted.' });
      expect(operationOutcome(ended(kind, { phase: 'Failed', reason: 'DeadlineExceeded', outcome: outcome('Unknown') }))?.label).toBe('Result unknown');
    }
  });

  it('reads a missing or unexpected result as unknown, as Activity does', () => {
    for (const odd of [outcome('Later'), outcome('toString'), { next: 'None' } as OperationOutcomeStatus]) expect(operationOutcome(ended('DeviceWipe', { phase: 'Failed', outcome: odd }))?.label).toBe('Result unknown');
  });

  it('keeps what a qualification found, and reads its success as Passed', () => {
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Succeeded', evidence: { result: 'Passed' }, outcome: outcome('Succeeded') }))).toEqual({ label: 'Passed', tone: 'ok' });
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Succeeded', evidence: { result: 'Failed', failedPhase: 'BurnIn', mismatches: ['cpu'] }, outcome: outcome('Failed', 'The burn-in image ran and reported a failed verdict.') }))).toEqual({ label: 'Failed', tone: 'fault', detail: 'Failed the burn-in: cpu' });
  });

  it('falls back to the phase without an outcome', () => {
    expect(operationOutcome(ended('DeviceBMCReset', { phase: 'Failed', reason: 'StepFailed' }))).toEqual({ label: 'Failed', tone: 'fault', detail: 'StepFailed' });
    expect(operationOutcome(ended('DeviceBMCReset', { phase: 'Succeeded' }))?.label).toBe('Succeeded');
  });
});

describe('how a qualification ended', () => {
  const ended = (kind: OperationKind, status: RawOperation['status']) => operationRecord(kind, { metadata: { name: 'q' }, spec: { deviceRef: { name: 'd' } }, status });
  const admittedAt = '2026-12-10T10:00:00Z';
  it('reads its result, not its phase', () => {
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Succeeded', admittedAt, evidence: { result: 'Passed' } }))).toEqual({ label: 'Passed', tone: 'ok' });
    const failed = ended('DeviceCommissioning', { phase: 'Succeeded', admittedAt, evidence: { result: 'Failed', failedPhase: 'BurnIn', mismatches: ['memory errors', 'cpu'] } });
    expect(operationOutcome(failed)).toEqual({ label: 'Failed', tone: 'fault', detail: 'Failed the burn-in: memory errors; cpu' });
    expect(operationView(failed, 0).line).toMatch(/^Qualification · Failed/);
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Succeeded', admittedAt }))?.label).toBe('No result');
  });
  it('never reads phase Failed as a failed burn-in', () => {
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Failed', message: 'no plan' }))).toEqual({ label: 'Refused', tone: 'attention', detail: 'no plan' });
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Failed', admittedAt }))?.label).toBe('No result');
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Cancelled' }))?.label).toBe('Cancelled');
  });
  it('tells a refusal after admission from a run Fleet cannot account for', () => {
    for (const reason of ['DeviceIdentityMismatch', 'PlanMismatch', 'TargetUnsupported', 'InputsUnreadable', 'MediaWindowRefused']) expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Failed', admittedAt, reason }))?.label).toBe('Refused');
    for (const reason of ['StepFailed', 'DeadlineExceeded', 'InvalidEvidence', 'UndeclaredReason']) expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Failed', admittedAt, reason }))?.label).toBe('No result');
  });
  it('reads a diagnostic as its boot, which Fleet always records as Failed', () => {
    const diagnostic = (boot?: string) => operationOutcome(operationRecord('DeviceCommissioning', { metadata: { name: 'q' }, spec: { deviceRef: { name: 'd' }, plan: { content: { burnIn: { method: 'HTTPSBootDiagnostic' } } } }, status: { phase: 'Succeeded', admittedAt, evidence: { result: 'Failed', failedPhase: boot ? 'BurnIn' : 'Inspect', mismatches: ['why'], ...(boot && { burnIn: { result: boot } }) } } }));
    expect(diagnostic('Passed')).toEqual({ label: 'Boot delivered', tone: 'ok', detail: 'why' });
    expect(diagnostic('Failed')).toEqual({ label: 'Boot not delivered', tone: 'fault', detail: 'why' });
    expect(diagnostic()).toMatchObject({ label: 'Failed', detail: 'Failed the hardware inspection: why' });
  });
  it('reads an operation refused at admission as Refused, and one the site refused later as Failed', () => {
    for (const kind of ['DeviceInstallation', 'DeviceWipe', 'DevicePowerOperation'] as const) {
      const refused = ended(kind, { phase: 'Failed', reason: 'HolderMismatch', message: 'the server is not free' });
      expect(operationOutcome(refused)).toEqual({ label: 'Refused', tone: 'attention', detail: 'the server is not free' });
      expect(operationView(refused, 0).phaseLabel).toBe('Refused');
      expect(operationOutcome(ended(kind, { phase: 'Failed', admittedAt, reason: 'MediaWindowRefused' }))).toMatchObject({ label: 'Failed', tone: 'fault' });
    }
  });
  it('never reads an operation custody admitted as Refused, even without the time', () => {
    const ran = ended('DeviceInstallation', { phase: 'Failed', admission: { fence: 3 }, reason: 'DeadlineExceeded' });
    expect(operationOutcome(ran)).toEqual({ label: 'Failed', tone: 'fault', detail: 'DeadlineExceeded' });
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Failed', admission: { fence: 3 }, reason: 'DeadlineExceeded' }))?.label).toBe('No result');
  });
  it('makes no record of a release recovery or a management session', () => {
    for (const kind of ['DeviceReleaseRecovery', 'DeviceManagementSession']) {
      expect(OPERATION_KINDS).not.toContain(kind);
      const custody = { metadata: { name: 'd' }, spec: { deviceRef: { name: 'd' }, activeOperation: { kind, name: 'x', phase: 'Dispatched' } } } as unknown as DeviceCustody;
      expect(custodyOperation(custody)).toBeUndefined();
    }
  });
  it('leaves other kinds and running operations as they were', () => {
    expect(operationOutcome(ended('DeviceWipe', { phase: 'Failed', admittedAt, reason: 'X' }))).toEqual({ label: 'Failed', tone: 'fault', detail: 'X' });
    expect(operationOutcome(ended('DeviceCommissioning', { phase: 'Dispatched' }))).toBeUndefined();
  });
});
