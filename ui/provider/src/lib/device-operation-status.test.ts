import { afterEach, describe, expect, it, vi } from 'vitest';
import { readDeviceOperationOutcome, readDeviceOperationSteps } from '../../../shared/machine-status';
import type { DeviceCustody } from '../../../shared/fleet-api';
import { fixtureDeviceOperations, type DeviceOperationFixture } from './operation-fixtures';
import { DEVICE_OPERATION_KINDS, OPERATION_KINDS, custodyOperation, deviceOperationStatus, fetchDeviceOperations, fetchOperations, operationRecord, operationView } from './operations';

const NOW = Date.parse('2026-12-10T12:00:00Z');
const fixtures = fixtureDeviceOperations(NOW);
const record = (key: DeviceOperationFixture) => operationRecord(fixtures[key].kind, fixtures[key].raw);
const status = (key: DeviceOperationFixture) => deviceOperationStatus(record(key));

const ENDED: [DeviceOperationFixture, string, string, string][] = [
  ['succeeded', 'Succeeded', 'Succeeded', 'success'],
  ['failed', 'Failed', 'Failed', 'danger'],
  ['refused', 'Refused', 'Refused', 'muted'],
  ['interrupted', 'Interrupted', 'Interrupted', 'muted'],
  ['unknown', 'Unknown', 'Result unknown', 'muted'],
  ['stopped', 'Stopped', 'Stopped', 'muted'],
  ['cancelled', 'Cancelled', 'Cancelled', 'muted'],
  ['bmcReset', 'Succeeded', 'Succeeded', 'success'],
];

describe('deviceOperationStatus: the record as the shared readers take it', () => {
  it.each(ENDED)('carries the %s outcome as the API wrote it', (key, result) => {
    const raw = fixtures[key].raw.status!;
    const out = status(key);
    expect(out.outcome).toEqual(raw.outcome);
    expect(out.outcome?.result).toBe(result);
    expect(out.phase).toBe(raw.phase);
    expect(out.finishedAt).toBe(raw.finishedAt);
    expect(out.deadline).toBe(raw.deadline);
    // Progress is dropped once an operation ends; the kept steps stay.
    expect(out.progress).toBeUndefined();
    expect(out.steps).toEqual(raw.steps);
  });

  it('carries the kept steps and how many were dropped', () => {
    const out = status('failed');
    expect(out.steps).toEqual(fixtures.failed.raw.status!.steps);
    expect(out.omittedSteps).toBe(2);
    expect(status('succeeded').omittedSteps).toBeUndefined();
  });

  it('carries a running step with its sentences, and keeps the drives on the record only', () => {
    const progress = fixtures.running.raw.status!.progress!;
    const read = record('running');
    expect(read.progress?.drives).toEqual(progress.drives);
    expect(read.progress).toMatchObject({ reportExpected: true, stalledMessage: progress.stalledMessage, overdueMessage: progress.overdueMessage });
    expect(deviceOperationStatus(read).progress).toEqual({
      step: 'Erasing', stepStartedAt: progress.stepStartedAt, lastReportAt: progress.lastReportAt, reportExpected: true,
      stalledMessage: "Check the server's console.", overdueMessage: 'Check the site.',
    });
  });

  it('carries why an operation has not started', () => {
    const out = status('waiting');
    expect(out.waiting).toEqual({ reason: 'WaitingForSite', since: fixtures.waiting.raw.status!.waiting!.since });
    expect(out.steps).toBeUndefined();
    expect(readDeviceOperationSteps(out, NOW)).toBeUndefined();
    expect(readDeviceOperationOutcome(out)).toBeUndefined();
  });

  it('gives a record read from custody alone no outcome or steps', () => {
    const custody = { metadata: { name: 'node7' }, spec: { deviceRef: { name: 'node7' }, activeOperation: { kind: 'DeviceWipe', name: 'node7-wipe-run1', phase: 'Dispatched', admittedAt: '2026-12-10T11:50:00Z', deadline: '2026-12-10T12:10:00Z', fence: 4 } } } as unknown as DeviceCustody;
    const out = deviceOperationStatus(custodyOperation(custody)!);
    expect(out).toEqual({ phase: 'Dispatched', deadline: '2026-12-10T12:10:00Z' });
    expect(readDeviceOperationOutcome(out)).toBeUndefined();
    expect(readDeviceOperationSteps(out, NOW)).toBeUndefined();
  });
});

describe('the shared readers on the adapter', () => {
  it.each(ENDED)('reads %s as its staff label, red only for Failed', (key, _result, label, tone) => {
    expect(readDeviceOperationOutcome(status(key))).toMatchObject({ label, tone });
  });

  it('reads the stop, the cause, the disk and the next step of a failed install', () => {
    expect(readDeviceOperationOutcome(status('failed'), (step) => `step ${step}`)).toMatchObject({
      stoppedAt: 'WritingImage', stoppedAtLabel: 'step WritingImage', causeReason: 'DiskWriteFailed', side: 'Server',
      disk: { effect: 'MayHaveChanged' }, retry: { safe: false, safety: 'Unsafe' }, next: 'Wipe', nextMessage: 'Wipe the server, then install again.',
      endedAt: fixtures.failed.raw.status!.finishedAt,
    });
    expect(readDeviceOperationOutcome(status('refused'))?.retry).toEqual({ safe: true, safety: 'Safe', reason: undefined });
  });

  it('reads a running wipe\'s kept steps with the open one current, on time', () => {
    const steps = readDeviceOperationSteps(status('running'), NOW)!;
    expect(steps.steps.map((s) => [s.name, s.state])).toEqual([['PoweringOff', 'Done'], ['ArmingBoot', 'Done'], ['PoweringOn', 'Done'], ['AwaitingInstaller', 'Done'], ['InstallerRunning', 'Done'], ['Erasing', 'Running']]);
    expect(steps).toMatchObject({ current: 5, reportExpected: true, stalled: false, overdue: false, omitted: 0 });
  });

  it('reads a silent installer as stalled, with the API\'s sentence', () => {
    const steps = readDeviceOperationSteps(status('stalled'), NOW)!;
    expect(steps).toMatchObject({ stalled: true, overdue: false, stalledMessage: "Check the server's console.", overdueMessage: 'Check the site.' });
    expect(steps.steps[steps.current]).toMatchObject({ name: 'InstallerRunning', state: 'Stalled' });
  });

  it('reads an ended run\'s steps with none current, and the dropped count', () => {
    const steps = readDeviceOperationSteps(status('failed'), NOW)!;
    expect(steps).toMatchObject({ current: -1, omitted: 2, stalled: false, overdue: false, deadline: undefined });
    expect(steps.steps.map((s) => s.state)).toEqual(['Done', 'Done', 'Done', 'Failed', 'Failed']);
    expect(readDeviceOperationSteps(status('unknown'), NOW)!.steps.at(-1)?.state).toBe('Unknown');
  });

  it('reads a BMC reset, which declares no steps, by its outcome alone', () => {
    expect(readDeviceOperationSteps(status('bmcReset'), NOW)).toBeUndefined();
  });
});

describe('DeviceBMCReset', () => {
  it('is an operation kind, read and named like the others', () => {
    expect(OPERATION_KINDS).toContain('DeviceBMCReset');
    const view = operationView(record('bmcReset'), NOW);
    expect(view).toMatchObject({ running: false, kindLabel: 'BMC reset', phaseLabel: 'Succeeded' });
    const custody = { metadata: { name: 'node7' }, spec: { deviceRef: { name: 'node7' }, activeOperation: { kind: 'DeviceBMCReset', name: 'node7-bmcreset-2', phase: 'Dispatched' } } } as unknown as DeviceCustody;
    expect(operationView(custodyOperation(custody)!, NOW).kindLabel).toBe('Resetting BMC');
  });

  afterEach(() => vi.unstubAllGlobals());

  it('marks only BMC resets unreadable when their list is denied', async () => {
    vi.stubGlobal('fetch', vi.fn(async (url: string) => url.includes('/devicebmcresets')
      ? Response.json({ error: 'Permission denied' }, { status: 403 })
      : Response.json({ data: { items: url.includes('/devicewipes?') ? [fixtures.running.raw] : [] } })));
    const read = await fetchOperations();
    expect(read.unreadable).toEqual(['DeviceBMCReset']);
    expect(read.records.map((r) => r.name)).toEqual(['node7-wipe-run1']);
  });
});

describe('fetchDeviceOperations: one Device incarnation\'s operations', () => {
  afterEach(() => vi.unstubAllGlobals());

  it('lists each of the four banner kinds by the device-uid label, and no other kind', async () => {
    const fetch = vi.fn(async (url: string) => Response.json({ data: { items: url.includes('/devicewipes?') ? [fixtures.running.raw] : [] } }));
    vi.stubGlobal('fetch', fetch);
    const read = await fetchDeviceOperations({ name: 'node7', uid: 'uid-node7' });
    expect(DEVICE_OPERATION_KINDS).toEqual(['DeviceInstallation', 'DeviceWipe', 'DeviceBMCReset', 'DeviceCommissioning']);
    const urls = fetch.mock.calls.map(([url]) => String(url));
    const plural = urls.map((url) => /\/namespaces\/[^/]+\/([a-z]+)\?/.exec(url)?.[1]);
    expect(plural.sort()).toEqual(['devicebmcresets', 'devicecommissionings', 'deviceinstallations', 'devicewipes']);
    for (const url of urls) expect(url).toContain('labelSelector=fleet.datumapis.com%2Fdevice-uid%3Duid-node7');
    expect(read).toEqual({ records: [expect.objectContaining({ name: 'node7-wipe-run1' })], unreadable: [] });
  });
});
