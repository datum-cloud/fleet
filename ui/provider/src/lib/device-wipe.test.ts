import { describe, expect, it } from 'vitest';
import type { Device, DeviceCustody, DeviceWipeRequest } from '../../../shared/fleet-api';
import { ApiError } from './api';
import { wipeBlock, wipeOutcome, wipeRequest } from './device-wipe';
import { FIXTURE_NAMES, inventoryFixture } from './inventory-fixtures';
import { fixtureCustody } from './power-fixtures';
import { operationOutcome, operationRecord, operationView, type RawOperation } from './operations';
import { fixtureWipeRequests } from './wipe-fixtures';

const SERVER = FIXTURE_NAMES.server;
const named = (name: string) => structuredClone(inventoryFixture.devices.find(device => device.metadata.name === name)!) as Device;
const free = fixtureCustody(SERVER)!;
const custodyWith = (spec: Partial<DeviceCustody['spec']>): DeviceCustody => ({ ...free, spec: { ...free.spec, ...spec } });
const request = (status: DeviceWipeRequest['status']): DeviceWipeRequest => ({ ...fixtureWipeRequests[0], status });

describe('wipeBlock', () => {
  it('offers Wipe for a free, Active server with nothing running', () => {
    expect(wipeBlock(named(SERVER), { custody: free, requests: [] })).toBeUndefined();
  });

  it.each<[string, (device: Device) => void, Parameters<typeof wipeBlock>[1]]>([
    ['Retired', device => { device.spec.lifecycle = 'Retired'; }, { custody: free }],
    ['Decommissioning, not Active', device => { device.spec.lifecycle = 'Decommissioning'; }, { custody: free }],
    ['Runs a workload Fleet did not install', device => { device.spec.externalWorkload = { state: 'Running', revision: 1, reason: 'synthetic' }; }, { custody: free }],
    ['No system UUID recorded', device => { device.spec.identity.systemUUID = undefined; }, { custody: free }],
    ['Custody unreadable', () => undefined, { custodyError: new ApiError(403, 'denied') }],
    ['Custody could not be read', () => undefined, { custodyError: new ApiError(500, 'failed') }],
    ['Checking custody…', () => undefined, {}],
    ['No custody record', () => undefined, { custody: null }],
    ['Allocated to a customer', () => undefined, { custody: custodyWith({ holder: { type: 'Allocation', allocationRef: { name: 'example-allocation' } } }) }],
    ['Allocated to a customer', () => undefined, { custody: custodyWith({ holder: { type: 'Release', allocationRef: { name: 'example-allocation' } } }) }],
    ['Retired', () => undefined, { custody: custodyWith({ holder: { type: 'Retired' } }) }],
    ['DeviceWipe node7-wipe-1 is running', () => undefined, { custody: custodyWith({ activeOperation: { kind: 'DeviceWipe', name: 'node7-wipe-1', fence: 5, phase: 'Dispatched', admittedAt: '', deadline: '', creator: { username: 'release' } } }) }],
    ['Held for a staff operation', () => undefined, { custody: custodyWith({ holder: { type: 'Service' } }) }],
    [`Wipe ${fixtureWipeRequests[0].metadata.name} is in progress`, () => undefined, { custody: free, requests: [request({ phase: 'Wiping' })] }],
    [`Wipe ${fixtureWipeRequests[0].metadata.name} is in progress`, () => undefined, { custody: free, requests: [request(undefined)] }],
  ])('%s', (reason, change, context) => {
    const device = named(SERVER);
    change(device);
    expect(wipeBlock(device, context)).toBe(reason);
  });

  it('lets an ended request stand', () => {
    expect(wipeBlock(named(SERVER), { custody: free, requests: [request({ phase: 'Failed', reason: 'NotFree' })] })).toBeUndefined();
  });
});

describe('wipeRequest', () => {
  it('is the generated name, device-uid label, caller, Device, reason and lowercase system UUID', () => {
    const device = named(SERVER);
    device.spec.identity.systemUUID = device.spec.identity.systemUUID!.toUpperCase();
    expect(wipeRequest(device, '  Drive moved from another server  ', { username: 'alice@example.com', uid: 'alice-uid' })).toEqual({
      apiVersion: 'fleet.datumapis.com/v1alpha1',
      kind: 'DeviceWipeRequest',
      metadata: { generateName: `${SERVER}-wipe-`, namespace: 'default', labels: { 'fleet.datumapis.com/device-uid': device.metadata.uid } },
      spec: {
        creator: { username: 'alice@example.com', uid: 'alice-uid' },
        deviceRef: { name: SERVER },
        authority: { serviceRequest: { reason: 'Drive moved from another server' } },
        expectedSystemUUID: device.spec.identity.systemUUID!.toLowerCase(),
      },
    });
  });

  it('names no uid for a username-only caller', () => {
    expect(wipeRequest(named(SERVER), 'Resale', { username: 'alice@example.com' }).spec.creator).toEqual({ username: 'alice@example.com' });
  });

  it.each([['', 'empty'], ['   ', 'blank'], ['x'.repeat(513), 'too long']])('refuses a reason that is %s', reason => {
    expect(() => wipeRequest(named(SERVER), reason, { username: 'alice@example.com' })).toThrow(/reason is required/);
  });

  it('counts characters, not UTF-16 units', () => {
    expect(() => wipeRequest(named(SERVER), '🧹'.repeat(512), { username: 'alice@example.com' })).not.toThrow();
  });

  it('refuses a Device without a UID or system UUID', () => {
    const device = named(SERVER);
    device.metadata.uid = undefined;
    expect(() => wipeRequest(device, 'Resale', { username: 'alice@example.com' })).toThrow(ApiError);
  });
});

describe('wipeOutcome', () => {
  it.each<[string, DeviceWipeRequest['status'], string, string | undefined]>([
    ['Pending', { phase: 'Pending' }, 'Pending', 'progress'],
    ['Wiping', { phase: 'Wiping' }, 'Wiping', 'progress'],
    ['Succeeded', { phase: 'Succeeded' }, 'Wiped', undefined],
    ['refused before acceptance', { phase: 'Failed', reason: 'NotFree' }, 'Refused', 'danger'],
    ['failed after acceptance', { phase: 'Failed', reason: 'WipeFailed', acceptance: { at: '2026-01-02T03:04:05Z', inputDigest: 'sha256:0', fence: 4, pin: {} } }, 'Failed', 'danger'],
    ['Expired', { phase: 'Cancelled', reason: 'Expired' }, 'Expired', 'warning'],
  ])('%s', (_, status, label, tone) => {
    const outcome = wipeOutcome(request(status));
    expect(outcome.label).toBe(label);
    expect(outcome.tone).toBe(tone);
  });

  it('lists each wipe in the reason', () => {
    expect(wipeOutcome(fixtureWipeRequests[0]).reason).toBe('Wipe 1 · Failed: StepFailed\nWipe 2 · Succeeded');
  });
});

describe('operations list', () => {
  const raw = (status: DeviceWipeRequest['status']) => request(status) as unknown as RawOperation;

  it('reads a wipe request as its own kind, with its reason and phase', () => {
    const record = operationRecord('DeviceWipeRequest', raw({ phase: 'Wiping' }));
    expect(record).toMatchObject({ kind: 'DeviceWipeRequest', device: SERVER, phase: 'Wiping', why: 'Drive moved from another customer server' });
    expect(operationView(record, Date.parse(record.createdAt!) + 120_000).line).toBe('Wipe request · Wiping · 2 min');
    expect(operationOutcome(record)).toBeUndefined();
  });

  it('reads a refused wipe request as refused, and one that ran and failed as failed', () => {
    expect(operationOutcome(operationRecord('DeviceWipeRequest', raw({ phase: 'Failed', reason: 'NotFree' })))).toMatchObject({ label: 'Refused', tone: 'attention' });
    expect(operationOutcome(operationRecord('DeviceWipeRequest', raw({ phase: 'Failed', reason: 'WipeFailed', acceptance: { at: '2026-01-02T03:04:05Z', inputDigest: 'sha256:0', fence: 4, pin: {} } })))).toMatchObject({ label: 'Failed', tone: 'fault' });
  });

  it('names the wipe request a requested DeviceWipe is for when it carries no reason', () => {
    const record = operationRecord('DeviceWipe', { metadata: { name: 'node7-wipe-abcde-wipe-1' }, spec: { deviceRef: { name: 'node7' }, wipeRequest: { name: 'node7-wipe-abcde' } }, status: { phase: 'Dispatched' } });
    expect(record.why).toBe('node7-wipe-abcde');
  });
});
