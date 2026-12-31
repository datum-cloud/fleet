import { describe, expect, it } from 'vitest';
import { fixtureDeviceOperations, type DeviceOperationFixture } from './operation-fixtures';
import { bannerRecord, ENDED_BANNER_MS, operationBanner, unreadableBanner, type BannerDetail } from './operation-banner';
import { operationRecord, type OperationRecord, type RawOperation } from './operations';

// Synthetic operations only (fixtureDeviceOperations), read at one fixed time.
const NOW = Date.parse('2026-12-10T12:00:00Z');
const MIN = 60_000;
const fixtures = fixtureDeviceOperations(NOW);
const ago = (minutes: number) => new Date(NOW - (minutes + 0.5) * MIN).toISOString();
const record = (key: DeviceOperationFixture) => operationRecord(fixtures[key].kind, fixtures[key].raw);
/** A fixture with its status changed. */
const variant = (key: DeviceOperationFixture, status: (raw: NonNullable<RawOperation['status']>) => NonNullable<RawOperation['status']>) =>
  operationRecord(fixtures[key].kind, { ...fixtures[key].raw, status: status(structuredClone(fixtures[key].raw.status!)) });
const text = (details: BannerDetail[]) => details.map((detail) => 'text' in detail ? detail.text : `${detail.prefix ?? ''}@${detail.at}`);

describe('operationBanner: live operations', () => {
  it('reads a running wipe as Wiping, with its step, time so far and deadline', () => {
    const view = operationBanner(record('running'), NOW)!;
    const raw = fixtures.running.raw.status!;
    expect(view).toMatchObject({ state: 'running', tone: 'info', lead: 'Wiping' });
    expect(text(view.details)).toEqual(['Erasing', '30m 30s so far', `Must finish by@${raw.deadline}`]);
    expect(view.next).toBeUndefined();
  });

  it('names the image an install writes, and a reinstall as one', () => {
    const running = variant('stalled', (status) => ({ ...status, progress: { ...status.progress!, lastReportAt: ago(1) } }));
    expect(operationBanner(running, NOW, { image: 'Debian 12' })).toMatchObject({ state: 'running', lead: 'Installing Debian 12' });
    expect(operationBanner(running, NOW, { image: 'Debian 12', reinstall: true })?.lead).toBe('Reinstalling Debian 12');
    expect(operationBanner(running, NOW)?.lead).toBe('Installing');
  });

  it('never puts the raw image name in the lead: with no recorded label it reads Installing, the name in the tooltip', () => {
    const running = { ...variant('stalled', (status) => ({ ...status, progress: { ...status.progress!, lastReportAt: ago(1) } })), image: 'debian-12-20261215' };
    const view = operationBanner(running, NOW)!;
    expect(view.lead).toBe('Installing');
    expect(view.tip).toBe('debian-12-20261215');
  });

  it('reads one waiting for its site as waiting to start, with why', () => {
    const view = operationBanner(record('waiting'), NOW)!;
    expect(view).toMatchObject({ state: 'waiting', tone: 'info', lead: 'Install waiting to start' });
    expect(text(view.details)).toEqual(['Waiting for the site']);
  });

  it('reads one admitted with no step and no wait as starting', () => {
    const view = operationBanner(variant('waiting', ({ waiting: _, ...status }) => status), NOW)!;
    expect(view).toMatchObject({ state: 'starting', tone: 'info', lead: 'Install starting' });
    expect(text(view.details)).toEqual([`Must finish by@${fixtures.waiting.raw.status!.deadline}`]);
  });

  it('reads a resuming and an undoing run as resuming and stopping', () => {
    const at = (step: string) => variant('running', (status) => ({ ...status, steps: [...status.steps!.slice(0, -1)], progress: { step, stepStartedAt: ago(0), lastReportAt: ago(0) } }));
    expect(operationBanner(at('Resuming'), NOW)).toMatchObject({ state: 'resuming', tone: 'info', lead: 'Wipe resuming' });
    expect(operationBanner(at('Undoing'), NOW)).toMatchObject({ state: 'stopping', tone: 'info', lead: 'Wipe stopping' });
  });

  it('reads a silent installer as stalled, with how long, and the API\'s Next as written', () => {
    const view = operationBanner(record('stalled'), NOW)!;
    expect(view).toMatchObject({ state: 'stalled', tone: 'warning', lead: 'Install stalled' });
    expect(text(view.details)).toEqual(['Installer running', 'No report for 25m 30s']);
    expect(view.next).toBe(fixtures.stalled.raw.status!.progress!.stalledMessage);
  });

  it('reads one past its deadline as overdue, with when it was due and the API\'s Next', () => {
    const deadline = ago(5);
    const view = operationBanner(variant('running', (status) => ({ ...status, deadline })), NOW)!;
    expect(view).toMatchObject({ state: 'overdue', tone: 'warning', lead: 'Wipe overdue', next: 'Check the site.' });
    expect(text(view.details)).toEqual(['Erasing', `Was due@${deadline}`]);
  });

  it('reads a BMC reset custody names, which reports no step, as running', () => {
    const custody: OperationRecord = { kind: 'DeviceBMCReset', name: 'node7-bmcreset-2', device: 'node7', phase: 'Dispatched', admittedAt: ago(2), deadline: ago(-20) };
    expect(operationBanner(custody, NOW)).toMatchObject({ state: 'running', lead: 'Resetting the BMC' });
  });

  it('shows nothing for a power operation or a wipe request', () => {
    expect(operationBanner({ kind: 'DevicePowerOperation', name: 'p', device: 'node7', phase: 'Dispatched' }, NOW)).toBeUndefined();
    expect(operationBanner({ kind: 'DeviceWipeRequest', name: 'w', device: 'node7', phase: 'Wiping' }, NOW)).toBeUndefined();
  });
});

describe('operationBanner: ended operations', () => {
  const ENDED: [DeviceOperationFixture, string, string | undefined, string[], 'warning' | 'danger'][] = [
    ['failed', 'Install failed', 'at Writing image', ['Disk may have changed'], 'danger'],
    ['refused', 'Wipe refused', undefined, ['Nothing sent'], 'warning'],
    ['interrupted', 'Qualification interrupted', 'at Powering on', ['Disk unchanged'], 'warning'],
    ['unknown', 'Install not confirmed', 'at Writing image', ['Disk may have changed'], 'warning'],
    ['stopped', 'Wipe stopped', 'at Erasing', ['Disk may have changed'], 'warning'],
  ];
  it.each(ENDED)('reads %s as "%s", the step it stopped at, the disk and the end', (key, lead, at, disk, tone) => {
    const view = operationBanner(record(key), NOW)!;
    const raw = fixtures[key].raw.status!;
    expect(view).toMatchObject({ state: 'ended', tone, lead, tip: raw.outcome!.cause!.message });
    expect(view.at).toBe(at);
    expect(text(view.details)).toEqual([...disk, `@${raw.finishedAt}`]);
    // Next is the API's sentence as written, or none.
    expect(view.next).toBe(raw.outcome!.nextMessage);
  });

  it('keeps "result unknown" for a kind with no result table, such as a wipe', () => {
    const unknown = record('unknown');
    expect(operationBanner({ ...unknown, kind: 'DeviceWipe' }, NOW)).toMatchObject({ lead: 'Wipe result unknown' });
  });

  it.each(['succeeded', 'cancelled', 'bmcReset'] as const)('shows no banner for %s', (key) => {
    expect(operationBanner(record(key), NOW)).toBeUndefined();
  });

  it('reads a Failed operation with no outcome as failed, with no disk, step or Next', () => {
    const view = operationBanner({ kind: 'DeviceInstallation', name: 'old', device: 'node7', phase: 'Failed', finishedAt: ago(10) }, NOW)!;
    expect(view).toMatchObject({ state: 'ended', tone: 'danger', lead: 'Install failed' });
    expect(view.at).toBeUndefined();
    expect(view.next).toBeUndefined();
    expect(text(view.details)).toEqual([`@${ago(10)}`]);
    expect(operationBanner({ kind: 'DeviceWipe', name: 'ok', device: 'node7', phase: 'Succeeded', finishedAt: ago(10) }, NOW)).toBeUndefined();
    expect(operationBanner({ kind: 'DeviceWipe', name: 'gone', device: 'node7', phase: 'Cancelled', finishedAt: ago(10) }, NOW)).toBeUndefined();
  });

  it('reads a list it could not read as such, never as silence', () => {
    expect(unreadableBanner()).toMatchObject({ state: 'unreadable', tone: 'warning', lead: 'Operations could not be read' });
    expect(unreadableBanner().tip).toBeTruthy();
  });
});

describe('bannerRecord: one operation per server', () => {
  const on = (key: DeviceOperationFixture, device = 'node7') => ({ ...record(key), device });
  it('takes custody\'s active operation as the list read it, else custody\'s own', () => {
    const records = [on('failed'), on('stalled')];
    const active: OperationRecord = { kind: 'DeviceInstallation', name: 'node7-install-stall1', device: 'node7', phase: 'Dispatched' };
    expect(bannerRecord(records, 'node7', active, NOW)).toBe(records[1]);
    expect(bannerRecord([], 'node7', active, NOW)).toBe(active);
  });

  it('prefers what runs to what ended, and the newest end otherwise', () => {
    expect(bannerRecord([on('failed'), on('waiting')], 'node7', undefined, NOW)?.name).toBe('node7-install-wait1');
    expect(bannerRecord([on('failed'), on('succeeded')], 'node7', undefined, NOW)?.name).toBe('node7-install-ok1');
    expect(bannerRecord([on('failed'), on('succeeded', 'ex1')], 'node7', undefined, NOW)?.name).toBe('node7-install-fail1');
  });

  it('does not show a listed run as running once custody was read and names none, except one not admitted yet', () => {
    expect(bannerRecord([on('failed'), on('stalled')], 'node7', null, NOW)?.name).toBe('node7-install-fail1');
    const pending: OperationRecord = { kind: 'DeviceWipe', name: 'pending', device: 'node7', phase: 'Pending', createdAt: ago(1) };
    expect(bannerRecord([on('failed'), pending], 'node7', null, NOW)).toBe(pending);
  });

  it('clears an ended banner after seven days', () => {
    const failed = on('failed');
    const ended = Date.parse(failed.finishedAt!);
    expect(bannerRecord([failed], 'node7', null, ended + ENDED_BANNER_MS)).toBe(failed);
    expect(bannerRecord([failed], 'node7', null, ended + ENDED_BANNER_MS + 1)).toBeUndefined();
  });

  it('ignores power operations, whatever custody says', () => {
    const power: OperationRecord = { kind: 'DevicePowerOperation', name: 'p', device: 'node7', phase: 'Dispatched' };
    expect(bannerRecord([on('failed'), power], 'node7', power, NOW)?.name).toBe('node7-install-fail1');
  });
});
