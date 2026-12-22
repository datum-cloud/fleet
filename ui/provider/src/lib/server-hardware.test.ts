import { describe, expect, it } from 'vitest';
import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import { bytesText, declaredHardware, hardwareSummary, memoryText, shortGpu, sourceWords } from './server-hardware';

// Synthetic records only: invented models, sizes and names.
const type = (spec: Record<string, unknown>): Pick<PhysicalRecord, 'spec'> => ({ spec: { displayName: 'Example GPU chassis', ...spec } as PhysicalRecord['spec'] });
const model = { name: 'example-gpu-8u', label: 'EX-8000-GPU' };
const discovered = (processors?: { model?: string; sockets?: number; cores?: number; threads?: number }, memoryMiB?: number): Pick<Device, 'spec' | 'status'> => ({
  spec: { claimRef: { name: 'slot-a' }, identity: { model: 'EX-8000-GPU' } },
  status: { discovery: { inventory: { observedAt: '2026-01-01T00:00:00Z', endpoint: 'https://bmc.example.test', systems: [{ id: 'System.1', ...(processors && { processors }), ...(memoryMiB && { memoryMiB }) }] } } },
});
const gpuProfile = { cpu: { architecture: 'amd64', cores: 96 }, memory: { capacity: '2Ti' }, gpus: { count: { exact: 8 }, vendor: 'NVIDIA', models: ['NVIDIA B200'] } };
const cpuProfile = { cpu: { architecture: 'amd64', cores: 64 }, memory: { capacity: '512Gi' } };

const texts = (summary: ReturnType<typeof hardwareSummary>) => summary.parts.map((part) => [part.text, part.source]);
const heights = (summary: ReturnType<typeof hardwareSummary>) => summary.parts.filter((part) => part.height).map((part) => part.text);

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

  it('reads a model\'s declared summary defensively', () => {
    expect(declaredHardware(undefined)).toBeUndefined();
    expect(declaredHardware(type({}))).toBeUndefined();
    expect(declaredHardware(type({ hardware: 'nonsense' }))).toBeUndefined();
    expect(declaredHardware(type({ hardware: { gpus: { count: 0 }, cpuSockets: -1, family: ' ' } }))).toBeUndefined();
    expect(declaredHardware(type({ hardware: { family: 'Example HGX', cpuSockets: 2, gpus: { count: 8, model: 'NVIDIA B200' } } }))).toEqual({ family: 'Example HGX', cpuSockets: 2, gpus: { count: 8, model: 'NVIDIA B200' } });
  });
});

describe('hardwareSummary', () => {
  it('leads with reported GPUs, then CPUs and height, with the part number last', () => {
    const summary = hardwareSummary({
      reported: { cpu: { sockets: 2, cores: 96, threads: 192, model: 'Example CPU 9000' }, memory: { capacity: '2Ti' }, gpus: Array.from({ length: 8 }, (_, i) => ({ name: `gpu${i}`, model: 'NVIDIA B200' })) },
      type: type({ modelShape: { heightUnits: 8 } }),
      model,
    });
    expect(texts(summary)).toEqual([['8× B200', 'reported'], ['2× CPU', 'reported'], ['8U', 'model']]);
    expect(summary.line).toBe('8× B200 · 2× CPU · 8U · EX-8000-GPU');
    expect(heights(summary)).toEqual(['8U']);
    expect(summary.title).toContain('Reported: 8× B200 (NVIDIA B200) · 2× CPU (Example CPU 9000, 96 cores, 192 threads)');
    expect(summary.title).toContain('Model EX-8000-GPU 8U');
    expect(summary.group).toEqual({ key: '8× B200|example-gpu-8u', label: '8× B200 · EX-8000-GPU' });
  });

  it('shows cores and memory for a server with no GPUs', () => {
    const summary = hardwareSummary({ reported: { cpu: { sockets: 2, cores: 64 }, memory: { capacity: '512Gi' } }, height: 1 });
    expect(summary.line).toBe('2× CPU · 64 cores · 512 GiB · 1U');
    expect(summary.group).toEqual({ key: '2× CPU · 64 cores · 512 GiB|', label: '2× CPU · 64 cores · 512 GiB' });
  });

  it('names mixed GPUs by count alone', () => {
    const summary = hardwareSummary({ reported: { gpus: [{ name: 'a', model: 'Example A' }, { name: 'b', model: 'Example B' }] } });
    expect(summary.parts[0]).toMatchObject({ text: '2× GPU', detail: 'Example A, Example B' });
  });

  it('says hardware declared at adoption is declared, not observed', () => {
    const summary = hardwareSummary({ reported: { cpu: { cores: 32 } }, adopted: true });
    expect(texts(summary)).toEqual([['32 cores', 'adopted']]);
    expect(summary.title).toBe('Declared at adoption: 32 cores');
  });

  it('falls back to the BMC discovery inventory when the sale record reports nothing', () => {
    const summary = hardwareSummary({ device: discovered({ sockets: 2, cores: 48, model: 'Example CPU 7000' }, 384 * 1024) });
    expect(texts(summary)).toEqual([['2× CPU', 'discovered'], ['48 cores', 'discovered'], ['384 GiB', 'discovered']]);
    expect(summary.title).toContain('Reported by the BMC: ');
  });

  it('takes each part from the best source that has it', () => {
    // The BMC reports CPUs and memory but no GPUs; the expected profile says the GPUs.
    const summary = hardwareSummary({ device: discovered({ sockets: 2, cores: 96 }, 2 * 1024 * 1024), expected: { name: 'gpu-large', spec: gpuProfile }, model });
    expect(texts(summary)).toEqual([['8× B200', 'profile'], ['2× CPU', 'discovered']]);
    expect(summary.line).toBe('gpu-large · 8× B200 · 2× CPU · EX-8000-GPU');
    expect(summary.title.split('\n')).toEqual(['Reported by the BMC: 2× CPU (96 cores)', 'Expected from profile gpu-large: 8× B200 (NVIDIA B200)', 'Model EX-8000-GPU']);
  });

  it('uses the expected profile when nothing is reported, and names it first', () => {
    const summary = hardwareSummary({ expected: { name: 'cpu-medium', spec: cpuProfile } });
    expect(summary.profile).toEqual({ name: 'cpu-medium', expected: true });
    expect(texts(summary)).toEqual([['64 cores', 'profile'], ['512 GiB', 'profile']]);
    expect(summary.line).toBe('cpu-medium · 64 cores · 512 GiB');
  });

  it('names an expected profile that is not read yet without guessing its hardware', () => {
    const summary = hardwareSummary({ expected: { name: 'cpu-medium' } });
    expect(summary.parts).toEqual([]);
    expect(summary.line).toBe('cpu-medium');
    expect(summary.title).toBe('Expected profile cpu-medium');
    expect(summary.group).toBeUndefined();
  });

  it('reads a profile asking for a GPU range or vendor', () => {
    expect(hardwareSummary({ expected: { name: 'p', spec: { ...cpuProfile, gpus: { count: { min: 4 }, vendor: 'Example' } } } }).parts[0].text).toBe('4+× Example GPU');
    expect(hardwareSummary({ expected: { name: 'p', spec: { ...cpuProfile, gpus: { count: { exact: 0 } } } } }).parts[0].text).toBe('64 cores');
  });

  it('names a profile the reported hardware matches', () => {
    const summary = hardwareSummary({ reported: { cpu: { cores: 64 } }, matched: 'cpu-medium' });
    expect(summary.profile).toEqual({ name: 'cpu-medium', expected: false });
    expect(summary.title.split('\n')[0]).toBe('Matches profile cpu-medium');
  });

  it('falls back to the model\'s declared summary, and its height', () => {
    const summary = hardwareSummary({ type: type({ hardware: { family: 'Example HGX', cpuSockets: 2, gpus: { count: 8, model: 'NVIDIA B200' } }, modelShape: { heightUnits: 8 } }), model });
    expect(texts(summary)).toEqual([['8× B200', 'model'], ['2× CPU', 'model'], ['8U', 'model']]);
    expect(summary.title.split('\n')).toEqual(['Declared for this model: 8× B200 (NVIDIA B200) · 2× CPU', 'Model EX-8000-GPU 8U', 'Family Example HGX']);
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
    const summary = hardwareSummary({});
    expect(summary).toEqual({ parts: [], line: '', title: '' });
  });

  it('shows the part number alone when only the model is known', () => {
    const summary = hardwareSummary({ model });
    expect(summary.line).toBe('EX-8000-GPU');
    expect(summary.group).toEqual({ key: '|example-gpu-8u', label: 'EX-8000-GPU' });
  });
});
