import { describe, expect, it } from 'vitest';
import type { Hardware } from '../../../shared/fleet-api';
import { fitsAny, fitsProfile, quantityValue } from './profile-fit';

const HARDWARE: Hardware = {
  cpu: { architecture: 'amd64', sockets: 2, cores: 24, threads: 48 },
  memory: { capacity: '128Gi' },
  disks: [{ media: 'NVMe', interface: 'PCIe', capacity: '1920G' }, { media: 'NVMe', interface: 'PCIe', capacity: '1920G' }],
  interfaces: [{ type: 'Ethernet', speed: '25G' }],
} as Hardware;

const exact = { cpu: { architecture: 'amd64', cores: 24 }, memory: { capacity: '128Gi' } };

describe('quantityValue', () => {
  it('reads binary and decimal suffixes and exponents by value', () => {
    expect(quantityValue('128Gi')).toBe(137438953472);
    expect(quantityValue('137438953472')).toBe(137438953472);
    expect(quantityValue('1.5k')).toBe(1500);
    expect(quantityValue('1e3')).toBe(1000);
    expect(quantityValue('lots')).toBeUndefined();
  });
});

describe('fitsProfile', () => {
  it('matches CPU architecture, cores and memory exactly, as the allocator does', () => {
    expect(fitsProfile(exact, HARDWARE)).toBe(true);
    expect(fitsProfile({ ...exact, memory: { capacity: '137438953472' } }, HARDWARE)).toBe(true);
    expect(fitsProfile({ ...exact, cpu: { architecture: 'amd64', cores: 32 } }, HARDWARE)).toBe(false);
    expect(fitsProfile({ ...exact, cpu: { architecture: 'arm64', cores: 24 } }, HARDWARE)).toBe(false);
    expect(fitsProfile({ ...exact, memory: { capacity: '256Gi' } }, HARDWARE)).toBe(false);
  });

  it('fits nothing for an inexact profile or unobserved hardware', () => {
    expect(fitsProfile({ cpu: { architecture: 'amd64', cores: 0 }, memory: { capacity: '128Gi' } }, HARDWARE)).toBe(false);
    expect(fitsProfile(exact, undefined)).toBe(false);
  });

  it('counts disks and interfaces by their constraints, each used once', () => {
    const disk = (count: { exact?: number; min?: number }, capacity = {}) => ({ name: 'data', media: 'NVMe', count, capacity });
    expect(fitsProfile({ ...exact, disks: [disk({ exact: 2 })] }, HARDWARE)).toBe(true);
    expect(fitsProfile({ ...exact, disks: [disk({ exact: 3 })] }, HARDWARE)).toBe(false);
    expect(fitsProfile({ ...exact, disks: [disk({ min: 1 }, { min: '1T' })] }, HARDWARE)).toBe(true);
    expect(fitsProfile({ ...exact, interfaces: [{ name: 'uplink', type: 'Ethernet', speed: { min: '10G' } }] }, HARDWARE)).toBe(true);
    expect(fitsProfile({ ...exact, interfaces: [{ name: 'a', type: 'Ethernet' }, { name: 'b', type: 'Ethernet' }] }, HARDWARE)).toBe(false);
  });

  it('matches a commissioned server by drive media, interface and port type and speed', () => {
    const drive = { capacity: '30720G', media: 'SSD', interface: 'NVMe' };
    const port = { type: 'Ethernet', speed: '100000Mbps' };
    const commissioned = { ...HARDWARE, disks: Array.from({ length: 5 }, (_, i) => ({ name: `Disk.Bay.${i}`, ...drive })), interfaces: [{ name: 'NIC.1', ...port }, { name: 'NIC.2', ...port }] } as Hardware;
    const profile = {
      ...exact,
      disks: [{ name: 'data', count: { exact: 5 }, capacity: { min: '30T' }, media: 'SSD', interface: 'NVMe' }],
      interfaces: [{ name: 'uplink-a', type: 'Ethernet', speed: { exact: '100G' } }, { name: 'uplink-b', type: 'Ethernet', speed: { exact: '100G' } }],
    };
    expect(fitsProfile(profile, commissioned)).toBe(true);
    // A plain quantity still reads as before, and another speed does not match.
    expect(fitsProfile(profile, { ...commissioned, interfaces: [{ name: 'NIC.1', ...port, speed: '100G' }, { name: 'NIC.2', ...port }] } as Hardware)).toBe(true);
    expect(fitsProfile(profile, { ...commissioned, interfaces: [{ name: 'NIC.1', ...port, speed: '25000Mbps' }, { name: 'NIC.2', ...port }] } as Hardware)).toBe(false);
    // A server commissioned before the types were recorded does not match.
    expect(fitsProfile(profile, { ...commissioned, disks: commissioned.disks?.map((disk) => ({ name: disk.name, capacity: disk.capacity })) } as Hardware)).toBe(false);
  });

  it('requires the GPU count the profile names', () => {
    expect(fitsProfile({ ...exact, gpus: { count: { exact: 1 } } }, HARDWARE)).toBe(false);
    expect(fitsProfile({ ...exact, gpus: { count: { exact: 0 } } }, HARDWARE)).toBe(true);
  });
});

describe('fitsAny', () => {
  const profiles = new Map([['small', exact], ['big', { ...exact, cpu: { architecture: 'amd64', cores: 64 } }]]);

  it('is true when any named profile fits, false when none does', () => {
    expect(fitsAny(['big', 'small'], profiles, HARDWARE)).toBe(true);
    expect(fitsAny(['big'], profiles, HARDWARE)).toBe(false);
  });

  it('cannot tell for a profile it does not know, an unread list, or no profile', () => {
    expect(fitsAny(['big', 'customer-own'], profiles, HARDWARE)).toBeUndefined();
    expect(fitsAny(['small'], undefined, HARDWARE)).toBeUndefined();
    expect(fitsAny([], profiles, HARDWARE)).toBeUndefined();
  });
});
