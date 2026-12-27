import { describe, expect, it } from 'vitest';
import type { Device, DeviceCustody, DeviceReleaseRecovery } from '../../../shared/fleet-api';
import { stateOf } from '../test/server-status';
import { ApiError } from './api';
import { recoveryOutcome, recoveryRequest, recoveryTarget, type RecoveryContext } from './device-recovery';
import { FIXTURE_NAMES, inventoryFixture } from './inventory-fixtures';
import { fixtureCustody } from './power-fixtures';
import type { AllocationRecord } from './reservation';
import { recoveryIsNext } from './server-status';

const SERVER = FIXTURE_NAMES.server;
const named = () => structuredClone(inventoryFixture.devices.find(device => device.metadata.name === SERVER)!) as Device;
const custody = (spec: Partial<DeviceCustody['spec']> = {}): DeviceCustody => ({ ...fixtureCustody(SERVER)!, spec: { ...fixtureCustody(SERVER)!.spec, holder: { type: 'Release', allocationRef: { name: 'alloc-a' } }, fence: 12, ...spec } });
const allocation = (name: string, phase: string, over: { uid?: string; device?: string; namespace?: string } = {}) => ({
  metadata: { name, namespace: over.namespace ?? 'default', uid: `${name}-uid`, labels: { 'fleet.datumapis.com/device-uid': over.uid ?? named().metadata.uid! } },
  spec: { consumerRef: { kind: 'Project', name: 'project-a' }, machineCapacityRef: { namespace: 'default', name: SERVER }, deviceRef: { name: over.device ?? SERVER }, machineRef: { namespace: 'default', name: 'machine-a' } },
  status: { phase },
}) as AllocationRecord;
const recovery = (status: DeviceReleaseRecovery['status']) => ({ metadata: { name: 'node7-recovery-1' }, spec: {}, status }) as DeviceReleaseRecovery;
const releasing = [allocation('alloc-a', 'Releasing')];

describe('recoveryIsNext', () => {
  const step = (next: string, over: Partial<Parameters<typeof stateOf>[0]> = {}) => recoveryIsNext(stateOf({ stage: 'Releasing', health: 'NeedsAction', next, ...over }));
  const CREATE = 'Create a DeviceReleaseRecovery to wipe and release it';

  it.each([CREATE, `${CREATE}, unless the server is bound allocation-only`, 'Read why recovery node7-recovery-1 failed, then create a new one', 'Make the project a customer again, or create a DeviceReleaseRecovery to wipe and release the server'])('is so for: %s', next => {
    expect(step(next)).toBe(true);
  });

  it.each([
    'Wait until DeviceWipe example-wipe has ended, then create a DeviceReleaseRecovery to wipe and release it',
    'Set a cleaning policy that exists, then create a DeviceReleaseRecovery',
    'Keep it out of use until the drive behind its RAID controller is in a bay that the host reaches directly, then create a DeviceReleaseRecovery',
    'Keep it out of use; no wipe cleans a server bound allocation-only',
    'Watch recovery node7-recovery-1',
    '',
  ])('is not so for: %s', next => {
    expect(step(next)).toBe(false);
  });

  it('is not so for a server in use, one with an old summary, or one with none', () => {
    expect(step('Make the project a customer again, or create a DeviceReleaseRecovery to wipe and release the server', { stage: 'InUse' })).toBe(false);
    expect(step(CREATE, { computedAt: '2026-01-01T00:00:00Z' })).toBe(false);
    expect(recoveryIsNext(undefined)).toBe(false);
  });
});

describe('recoveryTarget', () => {
  it('names the allocation, its UID, the holder and the fence that custody shows', () => {
    expect(recoveryTarget(named(), { custody: custody(), allocations: releasing })).toEqual({ target: { allocation: 'alloc-a', allocationUID: 'alloc-a-uid', holder: 'Release', fence: 12 } });
  });

  it('names no UID for an allocation that is gone, or that could not be read', () => {
    const target = { allocation: 'alloc-a', holder: 'Release', fence: 12 };
    expect(recoveryTarget(named(), { custody: custody(), allocations: [] })).toEqual({ target });
    expect(recoveryTarget(named(), { custody: custody(), allocations: releasing, allocationsError: new ApiError(403, 'denied') })).toEqual({ target });
    expect(recoveryTarget(named(), { custody: custody(), allocations: [allocation('alloc-a', 'Releasing', { namespace: 'elsewhere' })] })).toEqual({ target });
  });

  it('names the one Active allocation of this Device incarnation when custody lost it', () => {
    const lost = custody({ holder: { type: 'None' } });
    const others = [allocation('old', 'Released'), allocation('earlier', 'Active', { uid: 'another-uid' }), allocation('other', 'Active', { device: 'another' })];
    expect(recoveryTarget(named(), { custody: lost, allocations: [...others, allocation('alloc-b', 'Active')] }).target).toEqual({ allocation: 'alloc-b', allocationUID: 'alloc-b-uid', holder: 'None', fence: 12 });
    expect(recoveryTarget(named(), { custody: lost, allocations: others })).toEqual({ block: 'No single allocation names the server' });
    expect(recoveryTarget(named(), { custody: lost, allocations: [allocation('alloc-b', 'Active'), allocation('alloc-c', 'Active')] })).toEqual({ block: 'No single allocation names the server' });
    expect(recoveryTarget(named(), { custody: lost, allocationsError: new ApiError(500, 'failed') })).toEqual({ block: 'Allocations unreadable' });
  });

  it.each<[string, (device: Device) => void, RecoveryContext]>([
    ['Runs a workload Fleet did not install', device => { device.spec.externalWorkload = { state: 'Running', revision: 1, reason: 'synthetic' }; }, { custody: custody(), allocations: releasing }],
    ['No system UUID recorded', device => { device.spec.identity.systemUUID = undefined; }, { custody: custody(), allocations: releasing }],
    ['Custody unreadable', () => undefined, { custodyError: new ApiError(403, 'denied') }],
    ['Custody could not be read', () => undefined, { custody: custody(), custodyError: new ApiError(500, 'failed') }],
    ['Checking custody…', () => undefined, {}],
    ['No custody record', () => undefined, { custody: null }],
    ['Retired', () => undefined, { custody: custody({ holder: { type: 'Retired' } }) }],
    ['Checking allocations…', () => undefined, { custody: custody() }],
    ['Recovery node7-recovery-1 is in progress', () => undefined, { custody: custody(), allocations: releasing, recoveries: [recovery({ phase: 'Wiping' })] }],
    ['Recovery node7-recovery-1 is in progress', () => undefined, { custody: custody(), allocations: releasing, recoveries: [recovery(undefined)] }],
    ['DeviceWipe example-wipe is running', () => undefined, { custody: custody({ activeOperation: { kind: 'DeviceWipe', name: 'example-wipe', fence: 12, phase: 'Dispatched', admittedAt: '', deadline: '', creator: { username: 'release' } } }), allocations: releasing }],
  ])('has no target: %s', (block, change, context) => {
    const device = named();
    change(device);
    expect(recoveryTarget(device, context)).toEqual({ block });
  });

  it('lets a recovery that failed stand', () => {
    expect(recoveryTarget(named(), { custody: custody(), allocations: releasing, recoveries: [recovery({ phase: 'Failed' })] }).target).toBeDefined();
  });
});

describe('recoveryRequest', () => {
  const target = { allocation: 'alloc-a', holder: 'Release', fence: 12 } as const;
  it('carries no allocation UID that was not read, and no caller UID that does not exist', () => {
    const body = recoveryRequest(named(), target, 'Drive replaced', { username: 'alice@example.com' });
    expect(body.metadata.labels).toEqual({ 'fleet.datumapis.com/device-uid': named().metadata.uid });
    expect(body.spec.creator).toEqual({ username: 'alice@example.com' });
  });

  it.each([[''], ['   '], ['x'.repeat(513)]])('refuses a reason that is empty or too long', reason => {
    expect(() => recoveryRequest(named(), target, reason, { username: 'alice@example.com' })).toThrow(/reason is required/);
  });
});

describe('recoveryOutcome', () => {
  it.each<[string, DeviceReleaseRecovery['status'], string | undefined]>([
    ['Pending', undefined, 'progress'],
    ['Accepted', { phase: 'Accepted' }, 'progress'],
    ['Releasing', { phase: 'Releasing' }, 'progress'],
    ['Recovered', { phase: 'Succeeded' }, undefined],
    ['Refused', { phase: 'Failed', reason: 'HolderChanged' }, 'danger'],
    ['Failed', { phase: 'Failed', reason: 'WipeFailed', acceptance: { at: '2026-01-02T03:04:05Z', fence: 12 } }, 'danger'],
    ['Expired', { phase: 'Cancelled', reason: 'Expired' }, 'warning'],
  ])('%s', (label, status, tone) => {
    expect(recoveryOutcome(recovery(status))).toMatchObject({ label, tone });
  });
});
