// What hardware a server is, in one line for the Servers list: what sets its
// price first (GPUs, else CPUs, cores and memory), then its height, then the
// catalog model's part number. Each part comes from the best source that has
// it, and says which:
//
//   1. reported: the sale record's observed hardware, or the hardware staff
//      declared when adopting it (toMachineCapacity chooses), else the
//      Device's BMC discovery inventory;
//   2. expected: the MachineProfile the server is expected to satisfy;
//   3. declared: the hardware model's own summary (DeviceType spec.hardware).
//
// Height is physical shape, not a claim about the server, so it always comes
// from the placement or the model. Servers group by the hardware value alone,
// never by which source gave it. Pure functions, so every branch is tested.

import type { Device, Hardware, MachineProfile, PhysicalRecord } from '../../../shared/fleet-api';
import { fitsProfile, quantityValue } from './profile-fit';

/** A hardware model's declared summary, DeviceType `spec.hardware`. Read defensively: older records lack it. */
export interface DeclaredHardware {
  family?: string;
  cpuSockets?: number;
  gpus?: { count: number; model?: string };
}

/** Where a value came from. `adopted` is reported hardware staff declared at adoption. */
export type HardwareSource = 'reported' | 'adopted' | 'discovered' | 'profile' | 'model';

/** Sources a person reads as observed; the rest are what is expected or declared. */
export const OBSERVED_SOURCES: readonly HardwareSource[] = ['reported', 'adopted', 'discovered'];

export interface HardwarePart {
  /** What the line shows, such as "8× B200". */
  text: string;
  source: HardwareSource;
  /** What the tooltip adds, such as the full GPU model. */
  detail?: string;
  /** The height: physical shape, not a claim about what is inside, so it carries no source cue. */
  height?: true;
  /** Left off the line to keep it short (a GPU server's cores and memory); in the tooltip and search. */
  hidden?: true;
}

export interface HardwareInput {
  /** The sale record's hardware, as toMachineCapacity chose it. */
  reported?: Hardware;
  /** The reported hardware is what staff declared when adopting the server. */
  adopted?: boolean;
  /** The Device: its BMC discovery inventory, and its own model shape. */
  device?: Pick<Device, 'spec' | 'status'>;
  /** The profile the server is expected to satisfy, with its spec once read. */
  expected?: { name: string; spec?: MachineProfile['spec'] };
  /** The one profile, among those the server's offerings sell, that the reported hardware fits. Only when none is expected. */
  matched?: string;
  /** The hardware model (DeviceType), for its declared summary and height. */
  type?: Pick<PhysicalRecord, 'spec'>;
  /** The model's name as staff read it: the part number. */
  model?: { name: string; label: string };
  /** Units the placement says the server spans. */
  height?: number;
}

export interface HardwareSummary {
  /** The profile named first: expected, or the one the reported hardware matches. `mismatch` says why the reported hardware does not fit the expected one. */
  profile?: { name: string; expected: boolean; mismatch?: string };
  /** What the line shows: what sets the price, then the height, each with its source. */
  parts: HardwarePart[];
  /** Every value, the line's and the hidden ones, for the tooltip. */
  all: HardwarePart[];
  /** The part number, shown last and muted. */
  model?: string;
  /** The whole line as text: profile, parts and model. */
  line: string;
  /** The tooltip and accessible name: every value with where it came from, one line per source. */
  title: string;
  /** The values alone, for search: never the tooltip's wording about sources. */
  search: string;
  /** What the server groups and filters under: the hardware value alone. Absent when nothing is known. */
  group?: { key: string; label: string };
}

const SOURCE_WORDS: Record<Exclude<HardwareSource, 'profile'>, string> = {
  reported: 'Reported',
  adopted: 'Declared at adoption',
  discovered: 'Reported by the BMC',
  model: 'Declared for this model',
};

/** How the tooltip names a part's source. */
export function sourceWords(source: HardwareSource, profile?: string): string {
  return source === 'profile' ? `Expected from profile ${profile ?? ''}`.trim() : SOURCE_WORDS[source];
}

const GPU_VENDOR = /^(nvidia|amd|intel)\s+/i;

/** A GPU model as the line reads it: "NVIDIA B200" is "B200". */
export function shortGpu(model: string): string {
  return model.trim().replace(GPU_VENDOR, '').replace(/^tesla\s+/i, '');
}

/** Bytes as GiB, or TiB from 1 TiB, rounded to a whole number where it is one. */
export function bytesText(bytes: number | undefined): string | undefined {
  if (bytes === undefined || !Number.isFinite(bytes) || bytes <= 0) return undefined;
  const tib = bytes / 2 ** 40;
  const [value, unit] = tib >= 1 ? [tib, 'TiB'] : [bytes / 2 ** 30, 'GiB'];
  const rounded = Math.round(value * 10) / 10;
  return `${Number.isInteger(rounded) ? rounded : rounded.toFixed(1)} ${unit}`;
}

/** A Kubernetes quantity ("512Gi") as GiB or TiB; the quantity as written when it does not parse. */
export function memoryText(capacity: string | undefined): string | undefined {
  if (!capacity?.trim()) return undefined;
  return bytesText(quantityValue(capacity)) ?? capacity.trim();
}

/** The declared summary on a DeviceType, or undefined when it has none or it is malformed. */
export function declaredHardware(type: Pick<PhysicalRecord, 'spec'> | undefined): DeclaredHardware | undefined {
  const raw = (type?.spec as { hardware?: unknown } | undefined)?.hardware;
  if (!raw || typeof raw !== 'object') return undefined;
  const value = raw as Record<string, unknown>;
  const gpus = value.gpus && typeof value.gpus === 'object' ? value.gpus as Record<string, unknown> : undefined;
  const count = typeof gpus?.count === 'number' && gpus.count > 0 ? gpus.count : undefined;
  const declared: DeclaredHardware = {
    ...(typeof value.family === 'string' && value.family.trim() && { family: value.family.trim() }),
    ...(typeof value.cpuSockets === 'number' && value.cpuSockets > 0 && { cpuSockets: value.cpuSockets }),
    ...(count && { gpus: { count, ...(typeof gpus?.model === 'string' && gpus.model.trim() && { model: gpus.model.trim() }) } }),
  };
  return Object.keys(declared).length ? declared : undefined;
}

/** A GPU count as a number, and as the line reads it: a profile's range reads "8+" and keys as 8. */
function countOf(count: { exact?: number; min?: number; max?: number }): { value: number; text: string } | undefined {
  if (count.exact !== undefined) return { value: count.exact, text: `${count.exact}` };
  if (count.min !== undefined) return { value: count.min, text: `${count.min}+` };
  if (count.max !== undefined) return { value: count.max, text: `≤${count.max}` };
  return undefined;
}

interface GpuValue { part: HardwarePart; count: number; models: string[]; vendor?: string }

/** GPUs as one name: the model when they share one, the vendor's GPU, else "GPU". A slot name never names a GPU. */
function gpuWhat(models: string[], vendor?: string): string {
  return models.length === 1 ? models[0] : vendor?.trim() ? `${vendor.trim()} GPU` : 'GPU';
}

function gpuValue(input: HardwareInput, declared: DeclaredHardware | undefined): GpuValue | undefined {
  const gpus = input.reported?.gpus;
  if (gpus?.length) {
    const named = gpus.every((gpu) => gpu.model?.trim());
    const models = named ? [...new Set(gpus.map((gpu) => shortGpu(gpu.model!)))].sort() : [];
    const vendors = [...new Set(gpus.map((gpu) => gpu.vendor?.trim()).filter(Boolean))];
    const full = [...new Set(gpus.map((gpu) => gpu.model?.trim()).filter(Boolean))].sort();
    const vendor = vendors.length === 1 ? vendors[0] : undefined;
    return { count: gpus.length, models, ...(vendor && { vendor }), part: { text: `${gpus.length}× ${gpuWhat(models, vendor)}`, source: input.adopted ? 'adopted' : 'reported', ...(full.length && { detail: full.join(', ') }) } };
  }
  const wanted = input.expected?.spec?.gpus;
  const count = wanted && countOf(wanted.count);
  if (wanted && count && count.value > 0) {
    const models = [...new Set((wanted.models ?? []).map(shortGpu))].sort();
    return { count: count.value, models, ...(wanted.vendor?.trim() && { vendor: wanted.vendor.trim() }), part: { text: `${count.text}× ${models.length > 1 ? models.join(' / ') : gpuWhat(models, wanted.vendor)}`, source: 'profile', ...(wanted.models?.length && { detail: wanted.models.join(' / ') }) } };
  }
  if (declared?.gpus) {
    const models = declared.gpus.model ? [shortGpu(declared.gpus.model)] : [];
    return { count: declared.gpus.count, models, part: { text: `${declared.gpus.count}× ${gpuWhat(models)}`, source: 'model', ...(declared.gpus.model && { detail: declared.gpus.model }) } };
  }
  return undefined;
}

interface CpuValue { parts: HardwarePart[]; sockets?: number; cores?: number }

/** CPU sockets, and cores; a GPU server keeps its cores off the line. */
function cpuValue(input: HardwareInput, declared: DeclaredHardware | undefined, gpu: boolean): CpuValue {
  const reported = input.reported?.cpu;
  const processors = input.device?.status?.discovery?.inventory?.systems?.find((system) => system.processors)?.processors;
  const observed: { sockets?: number; cores?: number; threads?: number; model?: string; architecture?: string; source: HardwareSource } | undefined =
    reported && (reported.sockets || reported.cores) ? { ...reported, source: input.adopted ? 'adopted' : 'reported' }
      : processors && (processors.sockets || processors.cores) ? { ...processors, source: 'discovered' }
        : undefined;
  const detail = (cpu: { model?: string; threads?: number; architecture?: string }) =>
    [cpu.model?.trim(), cpu.threads && `${cpu.threads} threads`, cpu.architecture].filter(Boolean).join(', ') || undefined;
  if (observed) {
    const parts: HardwarePart[] = [];
    const extra = detail(observed);
    if (observed.sockets) parts.push({ text: `${observed.sockets}× CPU`, source: observed.source, ...(extra && { detail: extra }) });
    if (observed.cores) parts.push({ text: `${observed.cores} cores`, source: observed.source, ...(!observed.sockets && extra && { detail: extra }), ...(gpu && observed.sockets && { hidden: true as const }) });
    return { parts, ...(observed.sockets && { sockets: observed.sockets }), ...(observed.cores && { cores: observed.cores }) };
  }
  const cores = input.expected?.spec?.cpu?.cores;
  const architecture = input.expected?.spec?.cpu?.architecture;
  const expected: HardwarePart | undefined = typeof cores === 'number' && cores > 0 ? { text: `${cores} cores`, source: 'profile', ...(architecture && { detail: architecture }) } : undefined;
  const known = expected ? { cores: cores as number } : {};
  if (declared?.cpuSockets) return { sockets: declared.cpuSockets, ...known, parts: [{ text: `${declared.cpuSockets}× CPU`, source: 'model' }, ...(expected ? [{ ...expected, ...(gpu && { hidden: true as const }) }] : [])] };
  return { parts: expected ? [expected] : [], ...known };
}

/** Installed memory as text and bytes; a GPU server keeps it off the line. */
function memoryValue(input: HardwareInput): HardwarePart | undefined {
  const reported = memoryText(input.reported?.memory?.capacity);
  if (reported) return { text: reported, source: input.adopted ? 'adopted' : 'reported' };
  const mib = input.device?.status?.discovery?.inventory?.systems?.find((system) => system.memoryMiB)?.memoryMiB;
  const discovered = mib ? bytesText(mib * 2 ** 20) : undefined;
  if (discovered) return { text: discovered, source: 'discovered' };
  const expected = memoryText(input.expected?.spec?.memory?.capacity);
  return expected ? { text: expected, source: 'profile' } : undefined;
}

/** Units the server spans: its placement's, else its own model shape's, else its model's. */
function heightOf(input: HardwareInput): number | undefined {
  const height = input.height ?? input.device?.spec.modelShape?.heightUnits ?? input.type?.spec.modelShape?.heightUnits;
  return height && height > 0 ? height : undefined;
}

const SOURCE_ORDER: HardwareSource[] = ['reported', 'adopted', 'discovered', 'profile', 'model'];

/**
 * The server's hardware in one line, with where each value came from. A part
 * is taken from the best source that has it, so a server whose BMC reports
 * its CPUs but not its GPUs still shows the GPUs its profile or model says,
 * marked as expected or declared, never as reported.
 */
export function hardwareSummary(input: HardwareInput): HardwareSummary {
  const declared = declaredHardware(input.type);
  const gpu = gpuValue(input, declared);
  const cpu = cpuValue(input, declared, !!gpu);
  const memoryPart = memoryValue(input);
  const memory = memoryPart && (gpu ? { ...memoryPart, hidden: true as const } : memoryPart);
  const priced = [gpu?.part, ...cpu.parts, memory].filter((part): part is HardwarePart => !!part);
  // The family says what the model is only when nothing else does.
  const familyLeads = !priced.length && !!declared?.family;
  if (familyLeads) priced.push({ text: declared!.family!, source: 'model' });
  const height = heightOf(input);
  const heightPart: HardwarePart | undefined = height ? { text: `${height}U`, source: 'model', height: true } : undefined;
  const all = [...priced, ...(heightPart ? [heightPart] : [])];
  const parts = all.filter((part) => !part.hidden);
  // The reported hardware is what the allocator matches against the expected profile: say when it does not fit.
  const mismatch = input.expected?.spec && input.reported && (input.reported.cpu || input.reported.memory) && !fitsProfile(input.expected.spec, input.reported)
    ? `The ${input.adopted ? 'declared' : 'reported'} hardware does not fit profile ${input.expected.name}.` : undefined;
  const profile = input.expected ? { name: input.expected.name, expected: true, ...(mismatch && { mismatch }) } : input.matched ? { name: input.matched, expected: false } : undefined;
  const model = input.model?.label || undefined;
  const line = [profile?.name, ...parts.map((part) => part.text), model].filter(Boolean).join(' · ');
  // The tooltip: the profile, one line per source with every value it gave, best first, then the model.
  const bySource = new Map<HardwareSource, string[]>();
  for (const part of priced) bySource.set(part.source, [...(bySource.get(part.source) ?? []), part.detail ? `${part.text} (${part.detail})` : part.text]);
  const title = [
    profile && (profile.expected ? `Expected profile ${profile.name}` : `Matches profile ${profile.name}`),
    profile?.mismatch,
    ...SOURCE_ORDER.flatMap((source) => (bySource.has(source) ? [`${sourceWords(source, profile?.name)}: ${bySource.get(source)!.join(' · ')}`] : [])),
    (model || height) && ['Model', model, height && `${height}U`].filter(Boolean).join(' '),
    declared?.family && !familyLeads && `Family ${declared.family}`,
  ].filter(Boolean).join('\n');
  const search = [profile?.name, ...all.flatMap((part) => [part.text, part.detail]), model, declared?.family].filter(Boolean).join(' ');
  // The group is the hardware value alone: GPU count, models (else vendor) and height for a GPU server; sockets,
  // cores, memory and height otherwise. A server with no GPU and no CPU known has no group, whatever else is known.
  const groupParts = gpu
    ? [`${gpu.count}× ${gpu.models.length ? gpu.models.join(' / ') : gpuWhat([], gpu.vendor)}`, heightPart?.text]
    : [cpu.sockets && `${cpu.sockets}× CPU`, cpu.cores && `${cpu.cores} cores`, memory?.text, heightPart?.text];
  const shown = groupParts.filter((part): part is string => !!part);
  const keyed = gpu || cpu.sockets || cpu.cores;
  const key = gpu
    ? `gpu|${gpu.count}|${gpu.models.length ? gpu.models.join(',').toLowerCase() : `vendor:${gpu.vendor?.toLowerCase() ?? ''}`}|${height ?? ''}`
    : `cpu|${cpu.sockets ?? ''}|${cpu.cores ?? ''}|${memory?.text ?? ''}|${height ?? ''}`;
  return {
    ...(profile && { profile }),
    parts,
    all,
    ...(model && { model }),
    line,
    title,
    search,
    ...(keyed && { group: { key, label: shown.join(' · ') } }),
  };
}
