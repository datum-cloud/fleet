import { describe, expect, it } from 'vitest';
import type { Device, Machine } from '../../../shared/fleet-api';
import { cpuArchitecture, discoveredHardware, driveBytesText, hardwareSpec, linkSpeedText, powerOf, primaryAddress, shortCpu, siteStatusTone, speedMbps, splitProjectLabel } from './server-spec';

const UUID = '00000000-0000-4000-8000-000000000001';
const device = (systems: NonNullable<NonNullable<NonNullable<Device['status']>['discovery']>['inventory']>['systems'], uuid: string | null = UUID): Pick<Device, 'spec' | 'status'> => ({
  spec: { claimRef: { name: 'claim' }, identity: { model: 'EX-1', ...(uuid && { systemUUID: uuid }) } },
  status: { discovery: { inventory: { observedAt: '2026-12-01T00:00:00Z', endpoint: 'https://bmc.example.test', systems } } },
});

describe('shortCpu', () => {
  it('keeps the family and number, dropping vendor words, core counts and clock speeds', () => {
    expect(shortCpu('AMD EPYC 9754 128-Core Processor')).toBe('EPYC 9754');
    expect(shortCpu('Intel(R) Xeon(R) Platinum 8580 CPU @ 2.00GHz')).toBe('Xeon Platinum 8580');
    expect(shortCpu('Ampere Altra Q80-30')).toBe('Altra Q80-30');
  });

  it('keeps a model that is nothing but vendor words', () => {
    expect(shortCpu('AMD Processor')).toBe('AMD Processor');
  });
});

describe('units', () => {
  it('reads drives in decimal units and links by speed', () => {
    expect(driveBytesText(3.84e12)).toBe('3.8 TB');
    expect(driveBytesText(960e9)).toBe('960 GB');
    expect(driveBytesText(0)).toBeUndefined();
    // The unit follows the rounded figure: never "1000 GB".
    expect(driveBytesText(999.99e9)).toBe('1 TB');
    expect(driveBytesText(999.4e9)).toBe('999 GB');
    expect(linkSpeedText(100_000)).toBe('100G');
    expect(linkSpeedText(25_000)).toBe('25G');
    expect(linkSpeedText(100)).toBe('100M');
    expect(linkSpeedText(undefined)).toBeUndefined();
  });

  it('parses the speeds reported hardware writes', () => {
    expect(speedMbps('100G')).toBe(100_000);
    expect(speedMbps('25Gbps')).toBe(25_000);
    expect(speedMbps('10000')).toBe(10_000);
    expect(speedMbps('100GbE')).toBe(100_000);
    expect(speedMbps('fast')).toBeUndefined();
  });
});

describe('hardwareSpec', () => {
  it('leads with the processor, then cores, memory, storage per kind and ports by speed, from discovery', () => {
    const spec = hardwareSpec(undefined, device([{
      id: 'System.Embedded.1', uuid: UUID,
      processors: { model: 'AMD EPYC 9754 128-Core Processor', sockets: 1, cores: 128, threads: 256 },
      memoryMiB: 1152 * 1024,
      storage: { drives: [
        { id: 'nvme0', capacityBytes: 3.84e12, protocol: 'NVMe', mediaType: 'SSD' },
        { id: 'nvme1', capacityBytes: 3.84e12, protocol: 'NVMe', mediaType: 'SSD' },
        { id: 'bay2', absent: true },
      ] },
      networkInterfaces: [{ id: 'nic0', speedMbps: 100_000 }, { id: 'nic1', speedMbps: 100_000 }, { id: 'nic2' }],
    }]));
    expect(spec.lead).toBe('EPYC 9754');
    expect(spec.rest).toEqual(['128 cores', '1.1 TiB RAM', '2× 3.8 TB NVMe', '2× 100 GbE']);
    expect(spec.title).toBe('CPU: 1× AMD EPYC 9754 128-Core Processor, 128 cores, 256 threads\nMemory: 1.1 TiB\nStorage: 2× 3.8 TB NVMe\nNetwork: 2× 100 GbE');
    expect(spec.search).toContain('AMD EPYC 9754');
    expect(spec.sections).toEqual({ gpus: [], cpu: ['EPYC 9754', '128 cores · 256 threads'], memory: ['1.1 TiB'], storage: ['2× 3.8 TB NVMe'], network: ['2× 100 GbE'] });
  });

  it('takes each part from the reported hardware first, and names the sockets of a server with more than one', () => {
    const spec = hardwareSpec(
      { cpu: { model: 'Intel(R) Xeon(R) Platinum 8580', sockets: 2, cores: 120 }, memory: { capacity: '2Ti' }, disks: [{ name: 'sda', capacity: '960G', media: 'SSD' }], interfaces: [{ name: 'eth0', speed: '25G' }] },
      device([{ id: 'one', uuid: UUID, processors: { model: 'Other', cores: 8 }, memoryMiB: 1024 }]),
    );
    expect(spec.lead).toBe('2× Xeon Platinum 8580');
    expect(spec.rest).toEqual(['120 cores', '2 TiB RAM', '960 GB SSD', '25 GbE']);
  });

  it('falls back to discovery for drives and ports the reported hardware lists without a usable size or speed', () => {
    const spec = hardwareSpec(
      { disks: [{ name: 'sda' }], interfaces: [{ name: 'eth0', speed: 'fast' }] },
      device([{ id: 'one', uuid: UUID, storage: { drives: [{ id: 'nvme0', capacityBytes: 960e9, protocol: 'NVMe', mediaType: 'SSD' }] }, networkInterfaces: [{ id: 'nic0', speedMbps: 25_000 }] }]),
    );
    expect(spec.sections.storage).toEqual(['960 GB NVMe']);
    expect(spec.sections.network).toEqual(['25 GbE']);
  });

  it('leads a GPU server with its GPUs, its processor after them', () => {
    const spec = hardwareSpec({ gpus: Array.from({ length: 8 }, (_, i) => ({ name: `gpu${i}`, vendor: 'NVIDIA', model: 'NVIDIA B200' })), cpu: { model: 'Intel Xeon Platinum 8580', sockets: 2, cores: 120 } }, undefined);
    expect(spec.lead).toBe('8× B200');
    expect(spec.rest).toEqual(['2× Xeon Platinum 8580', '120 cores']);
    expect(spec.title.split('\n')[0]).toBe('GPUs: 8× NVIDIA B200');
  });

  it('says nothing it does not know', () => {
    expect(hardwareSpec(undefined, undefined)).toEqual({ rest: [], title: '', search: '', sections: { gpus: [], cpu: [], memory: [], storage: [], network: [] } });
    // Sockets alone still lead.
    expect(hardwareSpec({ cpu: { sockets: 2 } }, undefined).lead).toBe('2× CPU');
  });

  it('reads the system its UUID names, or the only one, never a guess among several', () => {
    const two = [{ id: 'a', uuid: 'other', processors: { model: 'A1' } }, { id: 'b', uuid: UUID, processors: { model: 'B1' } }];
    expect(hardwareSpec(undefined, device(two)).lead).toBe('B1');
    expect(hardwareSpec(undefined, device(two, null)).lead).toBeUndefined();
    expect(hardwareSpec(undefined, device([{ id: 'a', processors: { model: 'A1' } }], null)).lead).toBe('A1');
  });
});

describe('discoveredHardware', () => {
  it('reads the BMC\'s processor and memory in the allocator\'s shape, with the architecture its model names', () => {
    expect(discoveredHardware(device([{ id: 'a', uuid: UUID, processors: { model: 'AMD EPYC 9745 128-Core Processor   ', sockets: 1, cores: 128 }, memoryMiB: 1152 * 1024 }]))).toEqual({
      cpu: { architecture: 'amd64', cores: 128, model: 'AMD EPYC 9745 128-Core Processor', sockets: 1 },
      memory: { capacity: '1179648Mi' },
    });
    expect(discoveredHardware(device([{ id: 'a', uuid: UUID, processors: { model: 'Ampere Altra Max', cores: 128 }, memoryMiB: 1024 }]))?.cpu?.architecture).toBe('arm64');
  });

  it('is nothing when the architecture, cores or memory is unknown', () => {
    expect(discoveredHardware(device([{ id: 'a', uuid: UUID, processors: { model: 'Example EX-7313', cores: 32 }, memoryMiB: 1024 }]))).toBeUndefined();
    expect(discoveredHardware(device([{ id: 'a', uuid: UUID, processors: { model: 'Intel Xeon Gold 6430' }, memoryMiB: 1024 }]))).toBeUndefined();
    expect(discoveredHardware(device([{ id: 'a', uuid: UUID, processors: { model: 'Intel Xeon Gold 6430', cores: 32 } }]))).toBeUndefined();
    expect(discoveredHardware(undefined)).toBeUndefined();
  });

  it('names architectures only from processor families it knows', () => {
    expect(cpuArchitecture('Intel(R) Xeon(R) Platinum 8480+')).toBe('amd64');
    expect(cpuArchitecture('NVIDIA Grace CPU')).toBe('arm64');
    expect(cpuArchitecture('Example EX-7313')).toBeUndefined();
    expect(cpuArchitecture(undefined)).toBeUndefined();
  });
});

describe('powerOf', () => {
  it('is the power state the BMC last reported, and nothing else', () => {
    expect(powerOf(device([{ id: 'a', uuid: UUID, powerState: 'On' }]))).toBe('On');
    expect(powerOf(device([{ id: 'a', uuid: UUID, powerState: 'Off' }]))).toBe('Off');
    expect(powerOf(device([{ id: 'a', uuid: UUID, powerState: 'PoweringOn' }]))).toBeUndefined();
    expect(powerOf(undefined)).toBeUndefined();
  });
});

describe('primaryAddress', () => {
  const machine = (interfaces: NonNullable<NonNullable<Machine['status']>['network']>['interfaces']): Pick<Machine, 'status'> => ({ status: { network: { interfaces } } });
  const network = { kind: 'Network', name: 'n' } as never;

  it('is the primary address, else the first IPv4, else the first, without its prefix length', () => {
    expect(primaryAddress(machine([{ name: 'eth0', network, addresses: [{ address: '2001:db8::5/64', family: 'IPv6' }, { address: '192.0.2.14/24', family: 'IPv4', primary: true }] }]))).toBe('192.0.2.14');
    expect(primaryAddress(machine([{ name: 'eth0', network, addresses: [{ address: '2001:db8::5', family: 'IPv6' }, { address: '198.51.100.7', family: 'IPv4' }] }]))).toBe('198.51.100.7');
    expect(primaryAddress(machine([{ name: 'eth0', network, addresses: [{ address: '2001:db8::5', family: 'IPv6' }] }]))).toBe('2001:db8::5');
    expect(primaryAddress(machine([{ name: 'eth0', network, externalAddresses: [{ address: '203.0.113.20', family: 'IPv4', classRef: { name: 'public' } }] }]))).toBe('203.0.113.20');
    expect(primaryAddress(machine([]))).toBeUndefined();
    expect(primaryAddress(undefined)).toBeUndefined();
  });
});

describe('splitProjectLabel', () => {
  it('splits at the first separator only', () => {
    expect(splitProjectLabel('Example Org / project-a')).toEqual({ organization: 'Example Org', project: 'project-a' });
    expect(splitProjectLabel('Example Org / a / b')).toEqual({ organization: 'Example Org', project: 'a / b' });
    expect(splitProjectLabel('project-a')).toEqual({ project: 'project-a' });
  });
});

describe('siteStatusTone', () => {
  it('is blank for a healthy server with nothing running, and puts a running operation first', () => {
    expect(siteStatusTone({ health: 'ok', fault: false, operation: false })).toBeUndefined();
    expect(siteStatusTone({ health: 'needs-action', fault: true, operation: true })).toBe('operation');
  });

  it('is a fault only when the summary says so, and never for a missing summary', () => {
    expect(siteStatusTone({ health: 'needs-action', reason: 'BMCUnreachable', fault: true, operation: false })).toBe('fault');
    expect(siteStatusTone({ health: 'needs-action', reason: 'NotPrepared', fault: false, operation: false })).toBe('attention');
    expect(siteStatusTone({ health: 'unknown', reason: 'SummaryMissing', fault: true, operation: false })).toBe('attention');
  });
});
