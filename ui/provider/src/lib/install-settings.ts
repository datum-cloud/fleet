// Install settings: the disk and network port a customer's operating system
// install uses, spec.httpsInstall on a server's sale record. Admission lets
// attached capacity change or clear them at any time and checks neither
// value against the hardware; the allocator does, when it assigns the server
// (pinPhysicalTarget in internal/allocation/physical.go and Manifest in
// internal/cleaning/plan.go). The choices here follow the allocator's rules,
// so a setting that would only fail later is not offered.

import type { Device, DeviceCustody, HTTPSInstallTarget, ObservedDrive } from '../../../shared/fleet-api';
import { INSTALL_SETTINGS_WORDS as I } from '../../../shared/wording';
import { METAL_API, PLUGIN_ID, PROVIDER_PROJECT, USE_FIXTURES, ApiError, proxyFetch } from './api';
import { hostNics } from './device-discovery';
import { fetchCustody } from './device-power';
import { readFailure } from './failure';
import { canonicalMac, unusableMac } from './mac-address';
import { allocationRecords, fetchCapacity, withBinding } from './reservation';
import type { MachineCapacity } from '../types';
import { useMutation, useQueryClient, type UseMutationResult } from '@tanstack/react-query';

/** The CRD's pattern for targetDiskSerial. */
const SERIAL = /^[A-Za-z0-9][A-Za-z0-9._-]{0,55}$/;
/** httpsboot.DefaultMinDiskBytes. */
const MIN_DISK_BYTES = 8 * 1024 ** 3;
/** cleaning.MaxDrives. */
const MAX_DRIVES = 16;
/** cleaning.virtualMediaModels: the BMC's own USB media, which holds no data. */
const VIRTUAL_MEDIA = ['Virtual Cdrom Device', 'Virtual HDisk Device'];

export interface Choice {
  /** The value written; for one that cannot be chosen, something unique. */
  value: string;
  label: string;
  /** Why it cannot be chosen; absent when it can. */
  problem?: string;
}

/** The drives Fleet observed on the Device's own system, without empty bays and virtual media; undefined before storage is read. */
export function observedDrives(device: Device): ObservedDrive[] | undefined {
  const systems = device.status?.discovery?.inventory?.systems ?? [];
  const want = device.spec.identity.systemUUID?.toLowerCase();
  const own = want ? systems.filter((system) => system.uuid?.toLowerCase() === want) : systems;
  const drives = own.length === 1 ? own[0].storage?.drives : undefined;
  return drives?.filter((drive) => !(!drive.capacityBytes && (drive.absent || (drive.protocol === 'USB' && VIRTUAL_MEDIA.includes(drive.model ?? '')))));
}

const size = (bytes?: number) => (!bytes ? I.noSize : bytes >= 1e12 ? `${(bytes / 1e12).toFixed(2)} TB` : `${Math.round(bytes / 1e9)} GB`);

/** Why the drive stops the whole server from being wiped, and so from being assigned for installs. */
function wipeProblem(drive: ObservedDrive, drives: ObservedDrive[]): string | undefined {
  if (drive.inVolume) return I.diskIssue.inVolume;
  if (drive.absent) return I.diskIssue.absent;
  if (!drive.serialNumber) return I.diskIssue.noSerial;
  if (!drive.capacityBytes) return I.diskIssue.noSize;
  if (drives.filter((other) => other.serialNumber === drive.serialNumber).length > 1) return I.diskIssue.duplicate;
  return undefined;
}

export function diskChoices(device: Device): Choice[] {
  const drives = observedDrives(device) ?? [];
  return drives.map((drive, index) => {
    const problem = wipeProblem(drive, drives)
      ?? (!SERIAL.test(drive.serialNumber!) ? I.diskIssue.badSerial : drive.capacityBytes! < MIN_DISK_BYTES ? I.diskIssue.tooSmall : undefined);
    return {
      value: problem ? `unusable:${index}` : drive.serialNumber!,
      label: [drive.model?.trim() || I.unknownModel, size(drive.capacityBytes), drive.serialNumber || I.noSerial].join(' · '),
      ...(problem && { problem }),
    };
  });
}

/** A drive problem that keeps Fleet from assigning the server for installs, whichever disk is chosen. */
export function serverDiskProblem(device: Device): string | undefined {
  const drives = observedDrives(device) ?? [];
  if (drives.length > MAX_DRIVES) return I.serverDisks(I.tooManyDisks);
  for (const drive of drives) {
    const problem = wipeProblem(drive, drives);
    if (problem) return I.serverDisks(I.diskProblem([drive.model?.trim() || I.unknownModel, drive.serialNumber || drive.id].join(' '), problem));
  }
  return undefined;
}

/**
 * The ports to choose from. The allocator reads the MAC address from the
 * Device record's interfaces, by name, so only those can be chosen. A port
 * only the BMC reports has to be added first (lib/record-port.ts).
 */
export function portChoices(device: Device): Choice[] {
  const ports = device.spec.interfaces ?? [];
  const nics = hostNics(device);
  const macs = ports.map((port) => port.macAddress && canonicalMac(port.macAddress));
  return ports.map((port, index): Choice => {
    const mac = macs[index];
    const problem = !port.macAddress ? I.portIssue.noMac
      : !mac || unusableMac(mac) ? I.portIssue.badMac
        : ports.filter((other) => other.name === port.name).length > 1 ? I.portIssue.duplicateName
          : macs.filter((other) => other === mac).length > 1 ? I.portIssue.duplicateMac
            : [...port.name].length > 63 ? I.portIssue.longName : undefined;
    const nic = mac && nics.find((item) => item.macAddress && canonicalMac(item.macAddress) === mac);
    return {
      value: problem ? `unusable:${index}` : port.name,
      label: [port.name, mac ?? port.macAddress ?? I.noMac, nic && nic.linkStatus === 'LinkDown' && I.noLink].filter(Boolean).join(' · '),
      ...(problem && { problem }),
    };
  });
}

const usable = (choices: Choice[], value: string) => choices.some((choice) => !choice.problem && choice.value === value);

/** Why an install with these settings would fail on the hardware as last read, or undefined. Unread storage is not a failure. */
export function targetProblem(target: HTTPSInstallTarget, device: Device): string | undefined {
  if (observedDrives(device) && !usable(diskChoices(device), target.targetDiskSerial)) return I.diskGone(target.targetDiskSerial);
  if (!usable(portChoices(device), target.bootInterface)) return I.portGone(target.bootInterface);
  return serverDiskProblem(device);
}

/** Whether customers get this server with no way to install an operating system: a planned server has no settings to miss yet. */
export const lacksInstall = (capacity: Pick<MachineCapacity, 'device' | 'planned' | 'installTarget'>) => !!capacity.device && !capacity.planned && !capacity.installTarget;

/** custody.CurrentResult is a successful DeviceWipe (`wiped` in internal/custody/capacity.go, which also needs each drive proved by serial number). */
export function wiped({ spec }: DeviceCustody): boolean {
  const { lastResult: last, lastBMCResult: bmc, fence } = spec;
  if (last?.kind !== 'DeviceWipe' || last.phase !== 'Succeeded') return false;
  return last.fence === fence || (!!bmc && bmc.fence > last.fence && (bmc.fence === fence || (bmc.phase === 'Failed' && bmc.fence + 1 === fence)));
}

export type WipeRisk = 'now' | 'afterRelease' | 'new' | 'unread';

/**
 * What setting an install target on a server without one does to its supply.
 * Fleet assigns a server for installs only after a verified wipe, and only a
 * release of an allocation made with a target runs one (cleanHandoff in
 * internal/allocation). The manager's --physical-unverified-handoff flag lets
 * a server nobody held go without; the UI cannot read it, so 'new' says so. `capacity` carries who holds it.
 */
export function wipeRisk(capacity: MachineCapacity, custody: DeviceCustody | null | undefined): WipeRisk | undefined {
  // An adopted server's release always wipes it.
  if (capacity.installTarget || capacity.adopted) return undefined;
  if (capacity.machine) return capacity.machineAllocationOnly ? 'afterRelease' : undefined;
  if (custody === undefined || capacity.bindingUnknown) return 'unread';
  if (custody && wiped(custody)) return undefined;
  return custody?.spec.held ? 'now' : 'new';
}

/**
 * Whether clearing the settings can hand the last holder's data to the next
 * one. Fleet assigns a server without settings as bare hardware, with no wipe
 * and no look for an earlier holder (Claim in internal/custody/results.go).
 * A verified wipe does not silence it: the page cannot tell who had the
 * server after that wipe.
 */
export function clearRisk(capacity: MachineCapacity, custody: DeviceCustody | null | undefined): 'held' | 'unread' | undefined {
  // Fleet never offers an adopted server as bare hardware.
  if (capacity.adopted) return undefined;
  if (capacity.machineAllocationOnly) return 'held';
  // The release of a machine assigned with settings wipes the server first. A
  // release already running may be stuck on a failed wipe, so it still warns.
  if (capacity.machinePhase === 'Active') return undefined;
  if (!custody) return 'unread';
  return custody.spec.held || custody.spec.holder.allocationRef ? 'held' : undefined;
}

/**
 * Whether the server runs a workload: staff adopted it with one, or a machine
 * has it. Not read counts as running. `capacity` carries who holds it.
 */
export function runsWorkload(capacity: MachineCapacity, custody: DeviceCustody | null | undefined): 'machine' | 'bare' | 'adopted' | 'pending' | 'unread' | undefined {
  // Only a machine that has the server is sure to keep its disk: Fleet can make a pending assignment again.
  if (capacity.machinePhase === 'Active' || capacity.machinePhase === 'Releasing') return capacity.machineAllocationOnly ? 'bare' : 'machine';
  if (capacity.adopted) return 'adopted';
  if (capacity.machinePhase === 'Pending') return 'pending';
  if (capacity.machine || custody?.spec.holder.allocationRef) return 'unread';
  return capacity.bindingUnknown || custody === undefined ? 'unread' : undefined;
}

/** A check that failed when staff saved. Nothing was written, and its text is for them. */
export class InstallCheckError extends Error {}

/**
 * Reads the server again just before the write, and throws unless the disk
 * and port can still be used. A new disk on a server that runs a workload
 * also needs `accepted`, the confirm that names the disk.
 */
export async function checkTarget(capacity: MachineCapacity, target: HTTPSInstallTarget, accepted: boolean): Promise<void> {
  const failed = (error: unknown) => new InstallCheckError(I.recheckFailed(readFailure(error).reason));
  const [current, device, allocations] = await Promise.all([
    fetchCapacity(capacity).catch((error) => { throw failed(error); }),
    fetchInstallDevice(capacity).catch((error) => { throw failed(error); }),
    allocationRecords().catch(() => undefined),
  ]);
  // Another write came first: the version guard would refuse this one too.
  if (current.resourceVersion !== capacity.resourceVersion || current.device !== capacity.device) throw new ApiError(409, 'The sale record changed.');
  if (!usable(diskChoices(device), target.targetDiskSerial)) throw new InstallCheckError(I.choiceGone(I.diskNamed(target.targetDiskSerial)));
  if (!usable(portChoices(device), target.bootInterface)) throw new InstallCheckError(I.choiceGone(I.portNamed(target.bootInterface)));
  if (accepted || target.targetDiskSerial === current.installTarget?.targetDiskSerial) return;
  const custody = await fetchCustody(device).catch(() => undefined);
  if (runsWorkload(withBinding(current, allocations), custody)) throw new InstallCheckError(I.nowRuns);
}

/** The Device a sale record names, as it is now. */
export async function fetchInstallDevice(capacity: Pick<MachineCapacity, 'namespace' | 'device'>): Promise<Device> {
  if (USE_FIXTURES) {
    const found = (await import('./inventory-fixtures')).inventoryFixture.devices.find((device) => device.metadata.name === capacity.device);
    if (!found) throw new ApiError(404, 'device not found');
    return found;
  }
  return proxyFetch<Device>(PROVIDER_PROJECT, `/apis/fleet.datumapis.com/v1alpha1/namespaces/${encodeURIComponent(capacity.namespace ?? '')}/devices/${encodeURIComponent(capacity.device ?? '')}`);
}

/** The merge patch, guarded by the version read; no target clears the settings. */
export const installPatch = (capacity: Pick<MachineCapacity, 'resourceVersion'>, target: HTTPSInstallTarget | undefined) => ({
  metadata: { resourceVersion: capacity.resourceVersion },
  spec: { httpsInstall: target ? { bootInterface: target.bootInterface, targetDiskSerial: target.targetDiskSerial } : null },
});

async function writeInstallSettings({ capacity, target, accepted }: { capacity: MachineCapacity; target?: HTTPSInstallTarget; accepted?: boolean }): Promise<void> {
  if (target) await checkTarget(capacity, target, !!accepted);
  const patch = installPatch(capacity, target);
  if (USE_FIXTURES) {
    (await import('./fixtures')).fixtureCapacities.patch(capacity.namespace ?? '', capacity.name, patch);
    return;
  }
  await proxyFetch<unknown>(PROVIDER_PROJECT, `${METAL_API}/namespaces/${encodeURIComponent(capacity.namespace ?? '')}/machinecapacities/${encodeURIComponent(capacity.name)}`, {
    method: 'PATCH', contentType: 'application/merge-patch+json', body: patch,
  });
}

/** Writes or clears the settings; every read of the sale record refreshes after it, also after a failure. */
export function useWriteInstallSettings(): UseMutationResult<void, ApiError, Parameters<typeof writeInstallSettings>[0]> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: writeInstallSettings,
    onSettled: () => Promise.all([
      queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT] }),
      queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacity'] }),
    ]),
  });
}
