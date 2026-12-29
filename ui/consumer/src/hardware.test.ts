import { cpuName, driveSummary, formatDrive, formatMemorySize, parseBytes, totalStorage, toServerHardware } from './hardware';
import { describe, expect, it } from 'vitest';

const SMALL = '937692504Ki';
const LARGE = '3750738264Ki';
const disks = (sizes: string[]) =>
  sizes.map((capacity, index) => ({ name: `disk-${index}`, sizeBytes: parseBytes(capacity), type: 'NVMe' as const }));
const SIX = disks([SMALL, SMALL, LARGE, LARGE, LARGE, LARGE]);

describe('sizes', () => {
  it('reads quantities, and nothing from what is not one', () => {
    expect(parseBytes('1Ki')).toBe(1024);
    expect(parseBytes('1.5T')).toBe(1.5e12);
    expect(parseBytes('960197124096')).toBe(960197124096);
    for (const bad of [undefined, '', '0', '-1Gi', 'big', '1 GB']) expect(parseBytes(bad)).toBeUndefined();
  });

  it('shows drives in decimal units, as they are sold', () => {
    expect([SMALL, LARGE].map((size) => formatDrive(parseBytes(size) ?? 0))).toEqual(['960 GB', '3.84 TB']);
    expect([999.4e9, 999.6e9, 1e12, 7.68e12].map((bytes) => formatDrive(bytes))).toEqual(['999 GB', '1 TB', '1 TB', '7.68 TB']);
  });

  it('shows memory in GiB, and an unreadable value as it is', () => {
    expect(['1152Gi', '1.5Ti', '512Mi', 'lots'].map(formatMemorySize)).toEqual(['1,152 GiB', '1,536 GiB', '0.5 GiB', 'lots']);
    expect(formatMemorySize(undefined)).toBeUndefined();
  });

  it('adds up and groups the drives, but gives no total when one has no size', () => {
    const { drives } = toServerHardware({}, SIX)!;
    expect(totalStorage(drives)).toBe('17.3 TB');
    expect(driveSummary(drives, '?')).toBe('2 × 960 GB, 4 × 3.84 TB');
    expect(totalStorage([])).toBeUndefined();
    expect(totalStorage([...drives, {}])).toBeUndefined();
    expect(driveSummary([{ bytes: 960e9, type: 'SSD' }, {}], 'Size not reported')).toBe('1 × 960 GB SSD, 1 × Size not reported');
  });
});

describe('the processor name', () => {
  it.each([
    ['AMD EPYC 9745 128-Core Processor                ', 'AMD EPYC 9745'],
    ['Intel(R) Xeon(R) Gold 6430 CPU @ 2.10GHz', 'Intel Xeon Gold 6430'],
    ['Example 1', 'Example 1'],
    ['   ', undefined],
    [undefined, undefined],
  ])('reads %s', (model, name) => expect(cpuName(model)).toBe(name));
});

describe('NVMe', () => {
  const nvme = (list: Parameters<typeof toServerHardware>[1]) => toServerHardware({}, list)?.nvme;
  it('is said only when every drive is of type NVMe', () => {
    expect(nvme(SIX)).toBe(true);
    expect(nvme([...SIX, { name: 'disk-6', type: 'SSD' }])).toBe(false);
    expect(nvme([{ name: 'disk-0' }])).toBe(false);
    expect(nvme([])).toBeUndefined();
  });
});

describe('Machine drives', () => {
  it('read the type as the interface or the media, and keep the boot mark', () => {
    expect(toServerHardware({}, [
      { name: 'disk-0', sizeBytes: 960197124096, type: 'NVMe', boot: true },
      { name: 'disk-1', sizeBytes: 0, type: 'HDD' },
      { name: 'disk-2', type: 'SSD' },
    ])?.drives).toEqual([
      { bytes: 960197124096, type: 'NVMe', boot: true },
      { bytes: undefined, type: 'HDD' },
      { bytes: undefined, type: 'SSD' },
    ]);
    expect(toServerHardware({ disks: [{ name: 'disk-0', capacity: '1Ti' }] })).toBeUndefined();
  });
});

describe('ports', () => {
  it('are counted', () => {
    expect(toServerHardware({ interfaces: [{ name: 'port-1' }, { name: 'port-2', speed: '25G' }] })?.ports).toBe(2);
  });
});
