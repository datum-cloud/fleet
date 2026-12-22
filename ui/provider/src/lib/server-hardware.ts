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
// from the placement or the model. Pure functions, so every branch is tested.

import type { Device, Hardware, MachineProfile, PhysicalRecord } from '../../../shared/fleet-api';
import { quantityValue } from './profile-fit';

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
  /** A profile the reported hardware fits, when none is expected. */
  matched?: string;
  /** The hardware model (DeviceType), for its declared summary and height. */
  type?: Pick<PhysicalRecord, 'spec'>;
  /** The model's name as staff read it: the part number. */
  model?: { name: string; label: string };
  /** Units the placement says the server spans. */
  height?: number;
}

export interface HardwareSummary {
  /** The profile named first: expected, or the one the reported hardware matches. */
  profile?: { name: string; expected: boolean };
  /** What sets the price, then the height, each with its source. */
  parts: HardwarePart[];
  /** The part number, shown second and muted. */
  model?: string;
  /** The whole line as text: profile, parts and model. */
  line: string;
  /** The tooltip and accessible name: every value with where it came from. */
  title: string;
  /** What the server groups and filters under: its price-setting parts and its model. Absent when nothing is known. */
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

const countText = (count: { exact?: number; min?: number; max?: number }) =>
  count.exact !== undefined ? `${count.exact}` : count.min !== undefined ? `${count.min}+` : count.max !== undefined ? `≤${count.max}` : undefined;

function gpuPart(input: HardwareInput, declared: DeclaredHardware | undefined): HardwarePart | undefined {
  const gpus = input.reported?.gpus;
  if (gpus?.length) {
    const models = [...new Set(gpus.map((gpu) => (gpu.model ?? gpu.name).trim()).filter(Boolean))];
    const what = models.length === 1 ? shortGpu(models[0]) : 'GPU';
    return { text: `${gpus.length}× ${what}`, source: input.adopted ? 'adopted' : 'reported', detail: models.join(', ') || undefined };
  }
  const wanted = input.expected?.spec?.gpus;
  const wantedCount = wanted && countText(wanted.count);
  if (wanted && wantedCount && wantedCount !== '0') {
    const what = wanted.models?.length === 1 ? shortGpu(wanted.models[0]) : wanted.vendor ? `${wanted.vendor} GPU` : 'GPU';
    return { text: `${wantedCount}× ${what}`, source: 'profile', detail: wanted.models?.join(' / ') };
  }
  if (declared?.gpus) return { text: `${declared.gpus.count}× ${declared.gpus.model ? shortGpu(declared.gpus.model) : 'GPU'}`, source: 'model', detail: declared.gpus.model };
  return undefined;
}

/** CPU sockets (or cores when sockets are not known), and cores beside sockets for a server with no GPUs. */
function cpuParts(input: HardwareInput, declared: DeclaredHardware | undefined, withCores: boolean): HardwarePart[] {
  const reported = input.reported?.cpu;
  const processors = input.device?.status?.discovery?.inventory?.systems?.find((system) => system.processors)?.processors;
  const observed: { sockets?: number; cores?: number; threads?: number; model?: string; architecture?: string; source: HardwareSource } | undefined =
    reported && (reported.sockets || reported.cores) ? { ...reported, source: input.adopted ? 'adopted' : 'reported' }
      : processors && (processors.sockets || processors.cores) ? { ...processors, source: 'discovered' }
        : undefined;
  // The tooltip's detail repeats the cores only where the line does not show them.
  const detail = (cpu: { model?: string; cores?: number; threads?: number; architecture?: string }, cores: boolean) =>
    [cpu.model?.trim(), cores && cpu.cores && `${cpu.cores} cores`, cpu.threads && `${cpu.threads} threads`, cpu.architecture].filter(Boolean).join(', ') || undefined;
  if (observed) {
    const parts: HardwarePart[] = [];
    const coresShown = !!observed.cores && (withCores || !observed.sockets);
    if (observed.sockets) parts.push({ text: `${observed.sockets}× CPU`, source: observed.source, detail: detail(observed, !coresShown) });
    if (coresShown) parts.push({ text: `${observed.cores} cores`, source: observed.source, ...(!observed.sockets && { detail: detail(observed, false) }) });
    return parts;
  }
  const cores = input.expected?.spec?.cpu?.cores;
  const expected = typeof cores === 'number' && cores > 0 ? { text: `${cores} cores`, source: 'profile' as const, detail: input.expected?.spec?.cpu.architecture } : undefined;
  if (declared?.cpuSockets) return [{ text: `${declared.cpuSockets}× CPU`, source: 'model' }, ...(expected && withCores ? [expected] : [])];
  return expected ? [expected] : [];
}

function memoryPart(input: HardwareInput): HardwarePart | undefined {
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

/**
 * The server's hardware in one line, with where each value came from. A part
 * is taken from the best source that has it, so a server whose BMC reports
 * its CPUs but not its GPUs still shows the GPUs its profile or model says.
 */
export function hardwareSummary(input: HardwareInput): HardwareSummary {
  const declared = declaredHardware(input.type);
  const gpu = gpuPart(input, declared);
  const cpu = cpuParts(input, declared, !gpu);
  const memory = gpu ? undefined : memoryPart(input);
  const priced = [gpu, ...cpu, memory].filter((part): part is HardwarePart => !!part);
  // The family says what the model is only when nothing else does.
  if (!priced.length && declared?.family) priced.push({ text: declared.family, source: 'model' });
  const height = heightOf(input);
  const parts = [...priced, ...(height ? [{ text: `${height}U`, source: 'model' as const, height: true as const }] : [])];
  const profile = input.expected ? { name: input.expected.name, expected: true } : input.matched ? { name: input.matched, expected: false } : undefined;
  const model = input.model?.label || undefined;
  const line = [profile?.name, ...parts.map((part) => part.text), model].filter(Boolean).join(' · ');
  // The tooltip: one line per source, best first, then the model.
  const bySource = new Map<HardwareSource, string[]>();
  for (const part of priced) bySource.set(part.source, [...(bySource.get(part.source) ?? []), part.detail ? `${part.text} (${part.detail})` : part.text]);
  const order: HardwareSource[] = ['reported', 'adopted', 'discovered', 'profile', 'model'];
  const title = [
    profile && !profile.expected && `Matches profile ${profile.name}`,
    profile?.expected && !bySource.has('profile') && `Expected profile ${profile.name}`,
    ...order.flatMap((source) => (bySource.has(source) ? [`${sourceWords(source, profile?.name)}: ${bySource.get(source)!.join(' · ')}`] : [])),
    (model || height) && ['Model', model, height && `${height}U`].filter(Boolean).join(' '),
    declared?.family && priced[0]?.text !== declared.family && `Family ${declared.family}`,
  ].filter(Boolean).join('\n');
  const groupParts = gpu ? [gpu.text] : priced.map((part) => part.text);
  const groupLabel = [...groupParts, model].filter(Boolean).join(' · ');
  return {
    ...(profile && { profile }),
    parts,
    ...(model && { model }),
    line,
    title,
    ...(groupLabel && { group: { key: `${groupParts.join(' · ')}|${input.model?.name ?? ''}`, label: groupLabel } }),
  };
}
