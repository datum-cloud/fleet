import { describe, expect, it } from 'vitest';
import type { Device, DeviceCustody, ObservedDrive } from '../../../shared/fleet-api';
import { INSTALL_SETTINGS_WORDS as I } from '../../../shared/wording';
import type { MachineCapacity } from '../types';
import { clearRisk, diskChoices, installPatch, lacksInstall, observedDrives, portChoices, serverDiskProblem, targetProblem, wipeRisk } from './install-settings';

const UUID = '00000000-0000-4000-8000-0000000000aa';
const nvme = (serialNumber: string | undefined, over: Partial<ObservedDrive> = {}): ObservedDrive => ({ id: `bay-${serialNumber}`, serialNumber, model: 'Example NVMe', protocol: 'NVMe', capacityBytes: 960_197_124_096, ...over });
const device = (drives: ObservedDrive[] | undefined, interfaces: Device['spec']['interfaces'] = [{ name: 'eth0', macAddress: '00:00:5E:00:53:01' }], nics: { id: string; macAddress?: string; linkStatus?: string }[] = []) => ({
  metadata: { name: 'srv-1', uid: 'u' },
  spec: { identity: { systemUUID: UUID.toUpperCase() }, interfaces },
  status: { discovery: { inventory: { systems: [{ id: 'other', uuid: 'x', storage: { drives: [nvme('WRONG')] } }, { id: 'own', uuid: UUID, ...(drives && { storage: { drives } }), networkInterfaces: nics }] } } },
}) as unknown as Device;
const problems = (drives: ObservedDrive[]) => diskChoices(device(drives)).map((choice) => choice.problem);

describe('install disks', () => {
  it('reads the drives of the Device’s own system, without empty bays and the BMC’s virtual media', () => {
    const drives = [nvme('D1'), { id: 'bay-9', absent: true }, { id: 'usb', protocol: 'USB', model: 'Virtual HDisk Device', serialNumber: 'V' }] as ObservedDrive[];
    expect(diskChoices(device(drives))).toEqual([{ value: 'D1', label: 'Example NVMe · 960 GB · D1' }]);
    expect(observedDrives(device(undefined))).toBeUndefined();
  });

  it('says why the allocator would refuse a drive', () => {
    expect(problems([nvme('D1'), nvme(undefined), nvme('has space'), nvme(' D2'), nvme('D3', { capacityBytes: 8 * 1024 ** 3 - 1 }), nvme('D4', { capacityBytes: 8 * 1024 ** 3 }), nvme('D5', { inVolume: true }), nvme('D6', { capacityBytes: undefined }), nvme('D7', { absent: true })]))
      .toEqual([undefined, I.diskIssue.noSerial, I.diskIssue.badSerial, I.diskIssue.badSerial, I.diskIssue.tooSmall, undefined, I.diskIssue.inVolume, I.diskIssue.noSize, I.diskIssue.absent]);
    expect(problems([nvme('D1'), nvme('D1')])).toEqual([I.diskIssue.duplicate, I.diskIssue.duplicate]);
  });

  it('says when one drive keeps the whole server from being assigned for installs', () => {
    expect(serverDiskProblem(device([nvme('D1')]))).toBeUndefined();
    // Too small to install on, but it can be wiped.
    expect(serverDiskProblem(device([nvme('D1'), nvme('D2', { capacityBytes: 1e9 })]))).toBeUndefined();
    expect(serverDiskProblem(device([nvme('D1'), nvme('D2', { inVolume: true })]))).toContain(I.diskIssue.inVolume);
    expect(serverDiskProblem(device(Array.from({ length: 17 }, (_, n) => nvme(`D${n}`))))).toContain(I.tooManyDisks);
  });
});

describe('network ports', () => {
  it('offers the ports on the record by name', () => {
    const recorded = portChoices(device([], [{ name: 'primary', macAddress: '00-00-5E-00-53-01' }], [{ id: 'nic1', macAddress: '00:00:5e:00:53:01', linkStatus: 'LinkDown' }, { id: 'nic2', macAddress: '00:00:5e:00:53:02' }]));
    expect(recorded).toEqual([{ value: 'primary', label: `primary · 00:00:5e:00:53:01 · ${I.noLink}` }]);
  });

  it('says why the allocator would refuse a port', () => {
    const recorded = portChoices(device([], [
      { name: 'a' }, { name: 'b', macAddress: 'nonsense' }, { name: 'c', macAddress: '01:00:5e:00:53:01' }, { name: 'd', macAddress: '00:00:00:00:00:00' },
      { name: 'e', macAddress: '00:00:5e:00:53:05' }, { name: 'f', macAddress: '00-00-5E-00-53-05' },
      { name: 'g', macAddress: '00:00:5e:00:53:07' }, { name: 'g', macAddress: '00:00:5e:00:53:08' }, { name: 'h', macAddress: '00:00:5e:00:53:09' },
    ]));
    const p = I.portIssue;
    expect(recorded.map((choice) => choice.problem)).toEqual([p.noMac, p.badMac, p.badMac, p.badMac, p.duplicateMac, p.duplicateMac, p.duplicateName, p.duplicateName, undefined]);
  });
});

describe('settings already on the record', () => {
  const target = { bootInterface: 'eth0', targetDiskSerial: 'D1' };
  it('are usable only while the hardware still has them', () => {
    expect(targetProblem(target, device([nvme('D1')]))).toBeUndefined();
    expect(targetProblem(target, device([nvme('D2')]))).toBe(I.diskGone('D1'));
    expect(targetProblem(target, device([nvme('D1')], []))).toBe(I.portGone('eth0'));
    // Storage nobody read yet is not a missing disk.
    expect(targetProblem(target, device(undefined))).toBeUndefined();
  });
  it('are missing only on a server that is here', () => {
    expect(lacksInstall({ device: 'srv-1' })).toBe(true);
    expect(lacksInstall({ device: 'srv-1', installTarget: target })).toBe(false);
    expect(lacksInstall({ planned: true })).toBe(false);
  });
  it('are written under the version read, and cleared with null', () => {
    expect(installPatch({ resourceVersion: '7' }, target)).toEqual({ metadata: { resourceVersion: '7' }, spec: { httpsInstall: target } });
    expect(installPatch({ resourceVersion: '7' }, undefined)).toEqual({ metadata: { resourceVersion: '7' }, spec: { httpsInstall: null } });
  });
});

describe('what setting it does to a used server', () => {
  const server = { name: 'c', device: 'srv-1' } as MachineCapacity;
  const custody = (over: Partial<DeviceCustody['spec']>) => ({ metadata: { name: 'srv-1' }, spec: { deviceRef: { name: 'srv-1' }, holder: { type: 'None' }, fence: 5, ...over } }) as DeviceCustody;
  const held = { allocation: 'a' };
  const wipe = { kind: 'DeviceWipe', name: 'w', phase: 'Succeeded' as const, fence: 5, finishedAt: '' };
  it('may take a server nobody had out of use, as only a manager flag lets it go unwiped', () => {
    expect(wipeRisk(server, null)).toBe('new');
    expect(wipeRisk(server, custody({}))).toBe('new');
    expect(wipeRisk(server, custody({ lastResult: { ...wipe, kind: 'DeviceCommissioning' } }))).toBe('new');
  });
  it('nothing when a wipe is its latest result', () => {
    expect(wipeRisk(server, custody({ held, lastResult: wipe }))).toBeUndefined();
    // A BMC operation since leaves the wipe standing.
    expect(wipeRisk(server, custody({ held, lastResult: { ...wipe, fence: 4 }, lastBMCResult: { ...wipe, kind: 'DeviceBMCReset' } }))).toBeUndefined();
  });
  it('takes it out of use when no wipe followed', () => {
    expect(wipeRisk(server, custody({ held }))).toBe('now');
    expect(wipeRisk(server, custody({ held, lastResult: { ...wipe, kind: 'DevicePowerOperation' } }))).toBe('now');
    expect(wipeRisk(server, custody({ held, lastResult: { ...wipe, phase: 'Failed' } }))).toBe('now');
    expect(wipeRisk(server, custody({ held, lastResult: { ...wipe, fence: 4 } }))).toBe('now');
  });
  it('clearing warns whenever a customer had it, also after a wipe or during a release', () => {
    expect(clearRisk(server, custody({ held }))).toBe('held');
    expect(clearRisk(server, custody({ held, lastResult: wipe }))).toBe('held');
    expect(clearRisk({ ...server, bindingUnknown: true }, custody({ held }))).toBe('held');
    expect(clearRisk({ ...server, machine: 'm', machinePhase: 'Active', machineAllocationOnly: true }, custody({ held }))).toBe('held');
    expect(clearRisk({ ...server, machine: 'm', machinePhase: 'Pending' }, custody({ held }))).toBe('held');
    expect(clearRisk({ ...server, machine: 'm', machinePhase: 'Releasing' }, custody({ held }))).toBe('held');
  });
  it('clearing says when nobody can tell, and nothing where no data can pass on', () => {
    expect(clearRisk(server, undefined)).toBe('unread');
    expect(clearRisk(server, null)).toBe('unread');
    expect(clearRisk(server, custody({}))).toBeUndefined();
    expect(clearRisk({ ...server, machine: 'm', machinePhase: 'Active' }, custody({ held }))).toBeUndefined();
    expect(clearRisk({ ...server, adopted: true }, custody({ held }))).toBeUndefined();
  });
  it('takes it out of use after the release of a machine assigned without installs', () => {
    expect(wipeRisk({ ...server, machine: 'm', machineAllocationOnly: true }, custody({ held }))).toBe('afterRelease');
    expect(wipeRisk({ ...server, machine: 'm' }, custody({ held }))).toBeUndefined();
  });
  it('is unknown when custody or the holder is unread, and nothing new when settings exist or the server was adopted', () => {
    expect(wipeRisk(server, undefined)).toBe('unread');
    expect(wipeRisk({ ...server, bindingUnknown: true }, custody({}))).toBe('unread');
    expect(wipeRisk({ ...server, installTarget: { bootInterface: 'eth0', targetDiskSerial: 'D1' } }, custody({ held }))).toBeUndefined();
    expect(wipeRisk({ ...server, adopted: true }, custody({ held }))).toBeUndefined();
  });
});
