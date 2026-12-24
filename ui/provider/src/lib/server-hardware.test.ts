import { describe, expect, it } from 'vitest';
import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { bytesText, hardwareSummary, memoryText, shortGpu, sourceWords } from './server-hardware';

// Synthetic records only: invented models, sizes and names.
const type = (spec: Record<string, unknown>): PhysicalRecord => ({ apiVersion: 'fleet.datumapis.com/v1alpha1', kind: 'DeviceType', metadata: { name: 'example-gpu-8u' }, spec: { displayName: 'Example GPU chassis', ...spec } } as PhysicalRecord);
const model = { name: 'example-gpu-8u', label: 'EX-8000-GPU' };
const discovered = (processors?: { model?: string; sockets?: number; cores?: number; threads?: number }, memoryMiB?: number): Pick<Device, 'spec' | 'status'> => ({
  spec: { claimRef: { name: 'slot-a' }, identity: { model: 'EX-8000-GPU' } },
  status: { discovery: { inventory: { observedAt: '2026-01-01T00:00:00Z', endpoint: 'https://bmc.example.test', systems: [{ id: 'System.1', ...(processors && { processors }), ...(memoryMiB && { memoryMiB }) }] } } },
});
const gpuProfile = { cpu: { architecture: 'amd64', cores: 96 }, memory: { capacity: '2Ti' }, gpus: { count: { exact: 8 }, vendor: 'NVIDIA', models: ['NVIDIA B200'] } };
const cpuProfile = { cpu: { architecture: 'amd64', cores: 64 }, memory: { capacity: '512Gi' } };
const eightB200 = Array.from({ length: 8 }, (_, i) => ({ name: `GPU.Slot.${i}`, model: 'NVIDIA B200' }));

const shown = (summary: ReturnType<typeof hardwareSummary>) => summary.parts.map((part) => [part.text, part.source]);
const every = (summary: ReturnType<typeof hardwareSummary>) => summary.all.map((part) => [part.text, part.source]);

describe('hardware formatting', () => {
  it('shortens GPU models and sizes memory', () => {
    expect(shortGpu('NVIDIA B200')).toBe('B200');
    expect(shortGpu('NVIDIA Tesla V100')).toBe('V100');
    expect(shortGpu('Example X1')).toBe('Example X1');
    expect(memoryText('512Gi')).toBe('512 GiB');
    expect(memoryText('2Ti')).toBe('2 TiB');
    expect(memoryText('1536Gi')).toBe('1.5 TiB');
    expect(memoryText('lots')).toBe('lots');
    expect(memoryText(undefined)).toBeUndefined();
    expect(bytesText(0)).toBeUndefined();
    expect(bytesText(256 * 2 ** 30)).toBe('256 GiB');
  });

  it('names each source', () => {
    expect(sourceWords('reported')).toBe('Reported');
    expect(sourceWords('profile', 'gpu-large')).toBe('Expected from profile gpu-large');
    expect(sourceWords('model')).toBe('Declared for this model');
  });

  it('reads the model\'s declared summary through the DeviceType reader', () => {
    expect(hardwareSummary({ type: type({}) }).parts).toEqual([]);
    const summary = hardwareSummary({ type: type({ hardware: { family: 'Example HGX', cpuSockets: 2, gpus: { count: 8, model: 'NVIDIA B200' } } }) });
    expect(shown(summary)).toEqual([['8× B200', 'model'], ['2× CPU', 'model']]);
    expect(summary.title).toContain('Family Example HGX');
  });
});

describe('hardwareSummary', () => {
  it('leads with reported GPUs, then CPUs and height, with the part number last', () => {
    const summary = hardwareSummary({
      reported: { cpu: { sockets: 2, cores: 96, threads: 192, model: 'Example CPU 9000' }, memory: { capacity: '2Ti' }, gpus: eightB200 },
      type: type({ modelShape: { heightUnits: 8 } }),
      model,
    });
    expect(shown(summary)).toEqual([['8× B200', 'reported'], ['2× CPU', 'reported'], ['8U', 'model']]);
    expect(summary.parts.find((part) => part.height)?.text).toBe('8U');
    expect(summary.line).toBe('8× B200 · 2× CPU · 8U · EX-8000-GPU');
  });

  it('keeps a GPU server\'s cores and memory in the tooltip and search, not the line', () => {
    const summary = hardwareSummary({ reported: { cpu: { sockets: 2, cores: 96, threads: 192, model: 'Example CPU 9000' }, memory: { capacity: '2Ti' }, gpus: eightB200 } });
    expect(every(summary)).toEqual([['8× B200', 'reported'], ['2× CPU', 'reported'], ['96 cores', 'reported'], ['2 TiB', 'reported']]);
    expect(summary.line).toBe('8× B200 · 2× CPU');
    expect(summary.title).toBe('Reported: 8× B200 (NVIDIA B200) · 2× CPU (Example CPU 9000, 192 threads) · 96 cores · 2 TiB');
    expect(summary.search).toContain('96 cores');
    expect(summary.search).toContain('2 TiB');
  });

  it('shows cores and memory on the line for a server with no GPUs', () => {
    const summary = hardwareSummary({ reported: { cpu: { sockets: 2, cores: 64 }, memory: { capacity: '512Gi' } }, height: 1 });
    expect(summary.line).toBe('2× CPU · 64 cores · 512 GiB · 1U');
  });

  it('never names a GPU by its slot: a GPU with no model reads by its vendor, else as GPU', () => {
    expect(hardwareSummary({ reported: { gpus: [{ name: 'GPU.Slot.1', vendor: 'NVIDIA' }, { name: 'GPU.Slot.2', vendor: 'NVIDIA' }] } }).parts[0]).toEqual({ text: '2× NVIDIA GPU', source: 'reported' });
    const bare = hardwareSummary({ reported: { gpus: [{ name: 'GPU.Slot.1' }] } });
    expect(bare.parts[0].text).toBe('1× GPU');
    expect(bare.search).not.toContain('Slot');
    expect(bare.title).not.toContain('Slot');
  });

  it('names mixed GPUs by count alone, listing every model in the tooltip', () => {
    const summary = hardwareSummary({ reported: { gpus: [{ name: 'a', model: 'Example B' }, { name: 'b', model: 'Example A' }] } });
    expect(summary.parts[0]).toMatchObject({ text: '2× GPU', detail: 'Example A, Example B' });
  });

  it('says hardware declared at adoption is declared, not observed', () => {
    const summary = hardwareSummary({ reported: { cpu: { cores: 32 } }, adopted: true });
    expect(shown(summary)).toEqual([['32 cores', 'adopted']]);
    expect(summary.title).toBe('Declared at adoption: 32 cores');
  });

  it('falls back to the BMC discovery inventory when the sale record reports nothing', () => {
    const summary = hardwareSummary({ device: discovered({ sockets: 2, cores: 48, model: 'Example CPU 7000' }, 384 * 1024) });
    expect(shown(summary)).toEqual([['2× CPU', 'discovered'], ['48 cores', 'discovered'], ['384 GiB', 'discovered']]);
    expect(summary.title).toBe('Reported by the BMC: 2× CPU (Example CPU 7000) · 48 cores · 384 GiB');
  });

  it('marks GPUs the reported hardware does not list as expected or declared, never as reported', () => {
    const reported = { cpu: { architecture: 'amd64', sockets: 2, cores: 96 }, memory: { capacity: '2Ti' } };
    const byProfile = hardwareSummary({ reported, expected: { name: 'gpu-large', spec: gpuProfile } });
    expect(shown(byProfile)).toEqual([['8× B200', 'profile'], ['2× CPU', 'reported']]);
    const byModel = hardwareSummary({ reported, type: type({ hardware: { gpus: { count: 8, model: 'NVIDIA B200' } } }) });
    expect(shown(byModel)).toEqual([['8× B200', 'model'], ['2× CPU', 'reported']]);
  });

  it('lists each source on its own tooltip line when the parts come from different sources', () => {
    const summary = hardwareSummary({ device: discovered({ sockets: 2, cores: 96 }, 2 * 1024 * 1024), expected: { name: 'gpu-large', spec: gpuProfile }, type: type({ modelShape: { heightUnits: 8 } }), model });
    expect(shown(summary)).toEqual([['8× B200', 'profile'], ['2× CPU', 'discovered'], ['8U', 'model']]);
    expect(summary.line).toBe('gpu-large · 8× B200 · 2× CPU · 8U · EX-8000-GPU');
    expect(summary.title.split('\n')).toEqual([
      'Expected profile gpu-large',
      'Reported by the BMC: 2× CPU · 96 cores · 2 TiB',
      'Expected from profile gpu-large: 8× B200 (NVIDIA B200)',
      'Model EX-8000-GPU 8U',
    ]);
  });

  it('uses the expected profile when nothing is reported, and names it first', () => {
    const summary = hardwareSummary({ expected: { name: 'cpu-medium', spec: cpuProfile } });
    expect(summary.profile).toEqual({ name: 'cpu-medium', expected: true });
    expect(shown(summary)).toEqual([['64 cores', 'profile'], ['512 GiB', 'profile']]);
    expect(summary.line).toBe('cpu-medium · 64 cores · 512 GiB');
  });

  it('flags an expected profile the reported hardware does not fit, and not one it fits', () => {
    const misfit = hardwareSummary({ reported: { cpu: { architecture: 'amd64', cores: 32 }, memory: { capacity: '512Gi' } }, expected: { name: 'cpu-medium', spec: cpuProfile } });
    expect(misfit.profile).toEqual({ name: 'cpu-medium', expected: true, mismatch: 'The reported hardware does not fit profile cpu-medium.' });
    expect(misfit.title.split('\n').slice(0, 2)).toEqual(['Expected profile cpu-medium', 'The reported hardware does not fit profile cpu-medium.']);
    const fit = hardwareSummary({ reported: { cpu: { architecture: 'amd64', cores: 64 }, memory: { capacity: '512Gi' } }, expected: { name: 'cpu-medium', spec: cpuProfile } });
    expect(fit.profile).toEqual({ name: 'cpu-medium', expected: true });
    // Nothing reported: nothing to judge.
    expect(hardwareSummary({ expected: { name: 'cpu-medium', spec: cpuProfile } }).profile?.mismatch).toBeUndefined();
  });

  it('names an expected profile that is not read yet without guessing its hardware', () => {
    const summary = hardwareSummary({ expected: { name: 'cpu-medium' } });
    expect(summary.parts).toEqual([]);
    expect(summary.line).toBe('cpu-medium');
    expect(summary.title).toBe('Expected profile cpu-medium');
    expect(summary.group).toBeUndefined();
  });

  it('reads a profile asking for a GPU range, a vendor or several models', () => {
    expect(hardwareSummary({ expected: { name: 'p', spec: { ...cpuProfile, gpus: { count: { min: 4 }, vendor: 'Example' } } } }).parts[0].text).toBe('4+× Example GPU');
    expect(hardwareSummary({ expected: { name: 'p', spec: { ...cpuProfile, gpus: { count: { exact: 8 }, models: ['NVIDIA H200', 'NVIDIA B200'] } } } }).parts[0].text).toBe('8× B200 / H200');
    expect(hardwareSummary({ expected: { name: 'p', spec: { ...cpuProfile, gpus: { count: { exact: 0 } } } } }).parts[0].text).toBe('64 cores');
  });

  it('names a profile the reported hardware matches', () => {
    const summary = hardwareSummary({ reported: { cpu: { cores: 64 } }, matched: 'cpu-medium' });
    expect(summary.profile).toEqual({ name: 'cpu-medium', expected: false });
    expect(summary.title.split('\n')[0]).toBe('Matches profile cpu-medium');
  });

  it('says when the match is on the BMC\'s report', () => {
    const summary = hardwareSummary({ matched: 'cpu-medium', matchedByBmc: true });
    expect(summary.profile).toEqual({ name: 'cpu-medium', expected: false, bmc: true });
    expect(summary.title.split('\n')[0]).toBe('Matches profile cpu-medium per BMC');
  });

  it('warns of no misfit while the reported hardware says nothing', () => {
    const expected = { name: 'p', spec: { cpu: { architecture: 'amd64', cores: 64 }, memory: { capacity: '512Gi' } } };
    expect(hardwareSummary({ reported: { cpu: {}, memory: {} }, expected }).profile).toEqual({ name: 'p', expected: true });
    expect(hardwareSummary({ reported: { cpu: { cores: 32 }, memory: {} }, expected }).profile?.mismatch).toBe('The reported hardware does not fit profile p.');
  });

  it('falls back to the model\'s declared summary, and its height', () => {
    const summary = hardwareSummary({ type: type({ hardware: { family: 'Example HGX', cpuSockets: 2, gpus: { count: 8, model: 'NVIDIA B200' } }, modelShape: { heightUnits: 8 } }), model });
    expect(shown(summary)).toEqual([['8× B200', 'model'], ['2× CPU', 'model'], ['8U', 'model']]);
    expect(summary.title.split('\n')).toEqual(['Declared for this model: 8× B200 (NVIDIA B200) · 2× CPU', 'Model EX-8000-GPU 8U', 'Family Example HGX']);
    expect(summary.search).toContain('Example HGX');
  });

  it('leads with the family when the model declares nothing else', () => {
    const summary = hardwareSummary({ type: type({ hardware: { family: 'Example storage' } }) });
    expect(summary.line).toBe('Example storage');
    expect(summary.title).toBe('Declared for this model: Example storage');
  });

  it('prefers the placement\'s height, then the Device\'s own shape, then the model\'s', () => {
    const device = { ...discovered(), spec: { ...discovered().spec, modelShape: { heightUnits: 2 } } };
    expect(hardwareSummary({ height: 4, device, type: type({ modelShape: { heightUnits: 8 } }) }).line).toBe('4U');
    expect(hardwareSummary({ device, type: type({ modelShape: { heightUnits: 8 } }) }).line).toBe('2U');
    expect(hardwareSummary({ type: type({ modelShape: { heightUnits: 8 } }) }).line).toBe('8U');
    expect(hardwareSummary({ height: 0 }).line).toBe('');
  });

  it('has nothing to show when nothing is known', () => {
    expect(hardwareSummary({})).toEqual({ parts: [], all: [], line: '', title: '', search: '' });
  });

  it('shows the part number alone when only the model is known, and groups it under nothing', () => {
    const summary = hardwareSummary({ model });
    expect(summary.line).toBe('EX-8000-GPU');
    expect(summary.group).toBeUndefined();
  });

  it('searches values only, never the tooltip\'s words about sources', () => {
    const summaries = [
      hardwareSummary({ reported: { cpu: { sockets: 2, cores: 64 }, memory: { capacity: '512Gi' } }, model: { name: 'ex-1u', label: 'EX-1U' } }),
      hardwareSummary({ expected: { name: 'gpu-large', spec: gpuProfile }, type: type({ hardware: { family: 'Example HGX', cpuSockets: 2 } }) }),
      hardwareSummary({ reported: { cpu: { cores: 32 } }, adopted: true }),
    ];
    for (const { search } of summaries) for (const word of ['reported', 'declared', 'expected', 'model', 'matches', 'adoption']) expect(search.toLowerCase()).not.toContain(word);
    expect(summaries[1].search).toContain('gpu-large');
    expect(summaries[1].search).toContain('NVIDIA B200');
    expect(summaries[1].search).toContain('Example HGX');
    expect(summaries[0].search).toContain('512 GiB');
    expect(summaries[0].search).toContain('EX-1U');
  });
});

describe('hardware groups', () => {
  const key = (input: Parameters<typeof hardwareSummary>[0]) => hardwareSummary(input).group;

  it('groups GPU servers by GPU count, models and height, whatever source gave them', () => {
    const reported = key({ reported: { gpus: eightB200, cpu: { sockets: 2, cores: 96 }, memory: { capacity: '2Ti' } }, height: 8, model });
    const expected = key({ expected: { name: 'gpu-large', spec: gpuProfile }, height: 8 });
    const declared = key({ type: type({ hardware: { gpus: { count: 8, model: 'NVIDIA B200' } }, modelShape: { heightUnits: 8 } }) });
    // A profile asking for at least 8 groups with exactly 8.
    const ranged = key({ expected: { name: 'gpu-any', spec: { ...gpuProfile, gpus: { count: { min: 8 }, models: ['NVIDIA B200'] } } }, height: 8 });
    expect(reported).toEqual({ key: 'gpu|8|b200|8', label: '8× B200 · 8U' });
    for (const other of [expected, declared, ranged]) expect(other).toEqual(reported);
    // The row itself still reads the floor, marked as expected.
    const rangedRow = hardwareSummary({ expected: { name: 'gpu-any', spec: { ...gpuProfile, gpus: { count: { min: 8 }, models: ['NVIDIA B200'] } } }, height: 8 });
    expect(shown(rangedRow)[0]).toEqual(['8+× B200', 'profile']);
    // Memory and CPU are not part of a GPU server's group.
    expect(key({ reported: { gpus: eightB200, cpu: { sockets: 1 }, memory: { capacity: '1Ti' } }, height: 8 })).toEqual(reported);
    expect(key({ reported: { gpus: eightB200 }, height: 4 })?.key).not.toBe(reported!.key);
  });

  it('groups mixed GPUs by their sorted models', () => {
    const one = key({ reported: { gpus: [{ name: 'a', model: 'Example B' }, { name: 'b', model: 'Example A' }] } });
    const other = key({ reported: { gpus: [{ name: 'a', model: 'Example A' }, { name: 'b', model: 'Example B' }] } });
    expect(one).toEqual({ key: 'gpu|2|example a,example b|', label: '2× Example A / Example B' });
    expect(other).toEqual(one);
  });

  it('groups unnamed GPUs by vendor, so one vendor never merges with another', () => {
    const nvidia = key({ reported: { gpus: [{ name: 'GPU.Slot.0', vendor: 'NVIDIA' }, { name: 'GPU.Slot.1', vendor: 'NVIDIA' }] }, height: 2 });
    const amd = key({ reported: { gpus: [{ name: 'GPU.Slot.0', vendor: 'AMD' }, { name: 'GPU.Slot.1', vendor: 'AMD' }] }, height: 2 });
    expect(nvidia).toEqual({ key: 'gpu|2|vendor:nvidia|2', label: '2× NVIDIA GPU · 2U' });
    expect(amd).toEqual({ key: 'gpu|2|vendor:amd|2', label: '2× AMD GPU · 2U' });
    // A profile naming the vendor but no model groups with the reported vendor.
    expect(key({ expected: { name: 'p', spec: { ...cpuProfile, gpus: { count: { exact: 2 }, vendor: 'NVIDIA' } } }, height: 2 })?.key).toBe(nvidia!.key);
    expect(key({ reported: { gpus: [{ name: 'GPU.Slot.0' }, { name: 'GPU.Slot.1' }] }, height: 2 })).toEqual({ key: 'gpu|2|vendor:|2', label: '2× GPU · 2U' });
  });

  it('groups CPU servers by sockets, cores, memory and height, whatever source gave them', () => {
    const reported = key({ reported: { cpu: { sockets: 2, cores: 64 }, memory: { capacity: '512Gi' } }, height: 1 });
    expect(reported).toEqual({ key: 'cpu|2|64|512 GiB|1', label: '2× CPU · 64 cores · 512 GiB · 1U' });
    expect(key({ device: discovered({ sockets: 2, cores: 64 }, 512 * 1024), height: 1 })).toEqual(reported);
    expect(key({ type: type({ hardware: { cpuSockets: 2 } }), expected: { name: 'cpu-medium', spec: cpuProfile }, height: 1 })).toEqual(reported);
    // Different cores, different group.
    expect(key({ reported: { cpu: { sockets: 2, cores: 32 }, memory: { capacity: '512Gi' } }, height: 1 })?.key).not.toBe(reported!.key);
    // Cores without sockets still name a CPU.
    expect(key({ reported: { cpu: { cores: 64 }, memory: { capacity: '512Gi' } } })).toEqual({ key: 'cpu||64|512 GiB|', label: '64 cores · 512 GiB' });
  });

  it('puts a server with memory and height but no CPU or GPU known under no group', () => {
    expect(key({ reported: { memory: { capacity: '512Gi' } }, height: 1 })).toBeUndefined();
    expect(key({ device: discovered(undefined, 512 * 1024), height: 1 })).toBeUndefined();
  });
});
