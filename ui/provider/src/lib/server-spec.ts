// What a site's Servers card reads about each server beyond Fleet's summary:
// what the hardware is in staff's terms (the processor, memory, storage and
// network, not the model's part number), whether it is powered on, the
// address of the Machine on it, and the one status worth showing. Pure
// functions over records the page already read, so every branch is tested.
//
// The hardware comes from the sale record's reported hardware (what the
// allocator matches, or what staff declared at adoption), else the Device's
// BMC discovery inventory, part by part, as hardwareSummary chooses.

import type { Device, Hardware, Machine, ObservedSystem } from '../../../shared/fleet-api';
import { NO_SUMMARY_REASONS } from './server-facets';
import { bytesText, memoryText, shortGpu } from './server-hardware';
import { quantityValue } from './profile-fit';

/** The hardware as the site's list reads it: what leads, then the rest, muted. */
export interface HardwareSpec {
  /** GPUs for a GPU server, else the processor model, else the socket count: "8× B200", "EPYC 9754". */
  lead?: string;
  /** Cores, memory, storage and network, in words: "128 cores", "1.1 TiB RAM", "2× 3.8 TB NVMe", "2× 100 GbE". */
  rest: string[];
  /** Every value at full length, one per line: the cell's tooltip. */
  title: string;
  /** The values for search. */
  search: string;
  /** The same values by part, for the hardware card: each list one line per value. */
  sections: HardwareSections;
}

/** A server's hardware by part: what the hardware card lays out row by row. */
export interface HardwareSections {
  gpus: string[];
  cpu: string[];
  memory: string[];
  storage: string[];
  network: string[];
}

/** Vendor words a processor model carries that do not tell two processors apart. */
const CPU_NOISE = [/\((?:R|TM)\)/gi, /\b(?:AMD|Intel|Ampere)\b/gi, /\bProcessor\b/gi, /\bCPU\b/gi, /@\s*[\d.]+\s*GHz/gi, /\b\d+-Core\b/gi];

/** A processor model as the line reads it: "AMD EPYC 9754 128-Core Processor" is "EPYC 9754". */
export function shortCpu(model: string): string {
  const short = CPU_NOISE.reduce((text, noise) => text.replace(noise, ' '), model).replace(/\s+/g, ' ').trim();
  return short || model.trim();
}

/** Bytes as a drive vendor counts them, in decimal units: "3.8 TB", "960 GB". */
export function driveBytesText(bytes: number | undefined): string | undefined {
  if (bytes === undefined || !Number.isFinite(bytes) || bytes <= 0) return undefined;
  const round = (value: number) => (value >= 100 ? Math.round(value) : Math.round(value * 10) / 10);
  // Choose the unit by the rounded figure, so 999.99 GB reads "1 TB", not "1000 GB".
  const gb = round(bytes / 1e9);
  return gb >= 1000 ? `${round(bytes / 1e12)} TB` : `${gb} GB`;
}

/** A link speed in megabits as the line reads it: 100000 is "100G", 1000 is "1G", 100 is "100M". */
export function linkSpeedText(mbps: number | undefined): string | undefined {
  if (!mbps || !Number.isFinite(mbps) || mbps <= 0) return undefined;
  return mbps >= 1000 ? `${Math.round((mbps / 1000) * 10) / 10}G` : `${mbps}M`;
}

/** A reported interface speed ("100G", "25Gbps", "100000") in megabits; undefined when it does not parse. */
export function speedMbps(speed: string | undefined): number | undefined {
  const match = speed?.trim().match(/^(\d+(?:\.\d+)?)\s*([GMT]?)(?:b(?:it)?(?:ps|\/s|e)?)?$/i);
  if (!match) return undefined;
  const scale = { '': 1, M: 1, G: 1000, T: 1_000_000 }[match[2].toUpperCase() as '' | 'M' | 'G' | 'T'];
  return Number(match[1]) * scale;
}

/** The Device's own system in its discovery inventory: the one its system UUID names, else the only one. */
export function deviceSystem(device: Pick<Device, 'spec' | 'status'> | undefined): ObservedSystem | undefined {
  const systems = device?.status?.discovery?.inventory?.systems ?? [];
  const uuid = device?.spec.identity.systemUUID?.toLowerCase();
  return (uuid && systems.find((system) => system.uuid?.toLowerCase() === uuid)) || (systems.length === 1 ? systems[0] : undefined);
}

/** The architecture a processor model names: AMD and Intel server parts are amd64; Ampere, Grace and Neoverse are arm64. */
export function cpuArchitecture(model: string | undefined): 'amd64' | 'arm64' | undefined {
  if (!model) return undefined;
  if (/\b(?:Ampere|Altra|Grace|Neoverse|AArch64|ARM)\b/i.test(model)) return 'arm64';
  if (/\b(?:AMD|EPYC|Intel|Xeon)\b/i.test(model)) return 'amd64';
  return undefined;
}

/**
 * The server as its BMC's discovery reads it, in the allocator's hardware
 * shape: processor and memory only. A profile that also asks for GPUs, drives
 * or ports fits it only once commissioning reports those. The cores are the
 * BMC's total across sockets, as Redfish defines its processor summary; a BMC
 * that counts one socket's makes no match, and commissioning decides anyway.
 */
export function discoveredHardware(device: Pick<Device, 'spec' | 'status'> | undefined): Hardware | undefined {
  const system = deviceSystem(device);
  const cpu = system?.processors;
  const architecture = cpuArchitecture(cpu?.model);
  if (!architecture || !cpu?.cores || !system?.memoryMiB) return undefined;
  return {
    cpu: { architecture, cores: cpu.cores, ...(cpu.model && { model: cpu.model.trim() }), ...(cpu.sockets && { sockets: cpu.sockets }), ...(cpu.threads && { threads: cpu.threads }) },
    memory: { capacity: `${system.memoryMiB}Mi` },
  };
}

/** Whether the BMC last reported the server on or off; undefined when it reported neither or was never read. */
export function powerOf(device: Pick<Device, 'spec' | 'status'> | undefined): 'On' | 'Off' | undefined {
  const state = deviceSystem(device)?.powerState;
  return state === 'On' || state === 'Off' ? state : undefined;
}

/** Counts of equal values, in first-seen order: [["100G", 2]]. */
function tally(values: string[]): [string, number][] {
  const counts = new Map<string, number>();
  for (const value of values) counts.set(value, (counts.get(value) ?? 0) + 1);
  return [...counts];
}

const counted = ([value, count]: [string, number]) => (count > 1 ? `${count}× ${value}` : value);

/** A link speed as people say it: "25G" is "25 GbE", "100M" is "100 Mb". */
const ethernet = (speed: string) => speed.replace(/G$/, ' GbE').replace(/M$/, ' Mb');

interface Drive { bytes?: number; media?: string }

/** A drive's kind as the line names it: NVMe, SSD or HDD, from its protocol and media. */
function driveKind(media?: string, protocol?: string): string | undefined {
  if (protocol && /nvme/i.test(protocol)) return 'NVMe';
  if (media && /nvme/i.test(media)) return 'NVMe';
  if (media && /ssd/i.test(media)) return 'SSD';
  if (media && /hdd/i.test(media)) return 'HDD';
  return media?.trim() || undefined;
}

/**
 * The server's hardware for a site's list: processor, cores, memory, storage
 * and network. Each part is the reported hardware's when it has it, else what
 * BMC discovery read; storage is the total per kind of drive, network the
 * ports with a known speed, counted by speed.
 */
export function hardwareSpec(reported: Hardware | undefined, device: Pick<Device, 'spec' | 'status'> | undefined): HardwareSpec {
  const system = deviceSystem(device);
  const processors = system?.processors;
  const cpuModel = reported?.cpu?.model?.trim() || processors?.model?.trim();
  const sockets = reported?.cpu?.sockets ?? processors?.sockets;
  const cores = reported?.cpu?.cores ?? processors?.cores;
  const threads = reported?.cpu?.threads ?? processors?.threads;
  const memory = memoryText(reported?.memory?.capacity) ?? (system?.memoryMiB ? bytesText(system.memoryMiB * 2 ** 20) : undefined);

  const gpus = reported?.gpus ?? [];
  const gpuModels = [...new Set(gpus.map((gpu) => gpu.model?.trim()).filter((model): model is string => !!model))];
  const gpuLead = gpus.length ? `${gpus.length}× ${gpuModels.length === 1 ? shortGpu(gpuModels[0]) : 'GPU'}` : undefined;

  // The reported hardware when it says something usable, else discovery.
  const reportedDrives: Drive[] = (reported?.disks ?? []).map((disk) => ({ bytes: quantityValue(disk.capacity), media: driveKind(disk.media, disk.interface) }));
  const drives: Drive[] = reportedDrives.some((drive) => driveBytesText(drive.bytes))
    ? reportedDrives
    : (system?.storage?.drives ?? []).filter((drive) => !drive.absent).map((drive) => ({ bytes: drive.capacityBytes, media: driveKind(drive.mediaType, drive.protocol) }));
  // Drives counted by size and kind, as a spec sheet lists them: "12× 16 TB HDD".
  const storage = tally(drives.flatMap((drive) => {
    const size = driveBytesText(drive.bytes);
    return size ? [[size, drive.media].filter(Boolean).join(' ')] : [];
  })).map(counted);

  const reportedSpeeds = (reported?.interfaces ?? []).map((port) => linkSpeedText(speedMbps(port.speed)));
  const speeds = reportedSpeeds.some(Boolean)
    ? reportedSpeeds
    : (system?.networkInterfaces ?? []).map((port) => linkSpeedText(port.speedMbps));
  const network = tally(speeds.filter((speed): speed is string => !!speed));

  const cpuLead = cpuModel ? `${sockets && sockets > 1 ? `${sockets}× ` : ''}${shortCpu(cpuModel)}` : sockets ? `${sockets}× CPU` : undefined;
  const lead = gpuLead ?? cpuLead;
  const rest = [
    // A GPU server names its processor after the GPUs.
    gpuLead && cpuLead,
    cores && `${cores} cores`,
    memory && `${memory} RAM`,
    ...storage,
    ...network.map(([speed, count]) => counted([ethernet(speed), count])),
  ].filter((part): part is string => !!part);
  const title = [
    gpus.length > 0 && `GPUs: ${gpus.length}× ${gpuModels.join(', ') || 'GPU'}`,
    (cpuModel || sockets || cores) && `CPU: ${[sockets && `${sockets}×`, cpuModel].filter(Boolean).join(' ') || 'CPU'}${cores ? `, ${cores} cores` : ''}${threads ? `, ${threads} threads` : ''}`,
    memory && `Memory: ${memory}`,
    storage.length > 0 && `Storage: ${storage.join(', ')}`,
    network.length > 0 && `Network: ${network.map(([speed, count]) => `${count}× ${ethernet(speed)}`).join(', ')}`,
  ].filter(Boolean).join('\n');
  const sections: HardwareSections = {
    gpus: gpus.length ? [`${gpus.length}× ${gpuModels.join(' / ') || 'GPU'}`] : [],
    cpu: [
      cpuModel || sockets ? `${sockets && sockets > 1 ? `${sockets}× ` : ''}${cpuModel ? shortCpu(cpuModel) : 'CPU'}` : undefined,
      [cores && `${cores} cores`, threads && `${threads} threads`].filter(Boolean).join(' · ') || undefined,
    ].filter((line): line is string => !!line),
    memory: memory ? [memory] : [],
    storage,
    network: network.map(([speed, count]) => counted([ethernet(speed), count])),
  };
  return { ...(lead && { lead }), rest, title, search: [cpuModel, ...gpuModels, lead, ...rest].filter(Boolean).join(' '), sections };
}

/** The address the Machine is reached at: its primary one, else its first IPv4, else its first; without a prefix length. */
export function primaryAddress(machine: Pick<Machine, 'status'> | undefined): string | undefined {
  const addresses = (machine?.status?.network?.interfaces ?? []).flatMap((port) => [...(port.addresses ?? []), ...(port.externalAddresses ?? [])]);
  const chosen = addresses.find((address) => 'primary' in address && address.primary)
    ?? addresses.find((address) => address.family === 'IPv4')
    ?? addresses[0];
  return chosen?.address.split('/')[0] || undefined;
}

/** A project label ("Organization / Project") as its organization and its project; one without an organization is the project alone. */
export function splitProjectLabel(label: string): { organization?: string; project: string } {
  const at = label.indexOf(' / ');
  return at < 0 ? { project: label } : { organization: label.slice(0, at), project: label.slice(at + 3) };
}

/** How a status reads: a fault, something to look at, or work under way. */
export type SiteStatusTone = 'fault' | 'attention' | 'operation';

/**
 * How a site's row reads its status, or undefined when the server is healthy
 * and nothing runs on it: the cell is then blank. A running operation comes
 * first, as it explains the rest. Health that is not OK is a fault when the
 * summary's tone says so, else something to look at; Unknown health because
 * no current summary exists is never a fault.
 */
export function siteStatusTone(input: { health: 'ok' | 'needs-action' | 'unknown'; reason?: string; fault: boolean; operation: boolean }): SiteStatusTone | undefined {
  if (input.operation) return 'operation';
  if (input.health === 'ok') return undefined;
  if (input.reason && NO_SUMMARY_REASONS.includes(input.reason)) return 'attention';
  return input.fault ? 'fault' : 'attention';
}
