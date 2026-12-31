// Whether a server's observed hardware fits a MachineProfile, by the
// allocator's own rule (internal/allocation/hardware.go, matches): CPU
// architecture, cores and installed memory exactly; GPUs, disk groups and
// interfaces by their constraints. Quantities compare by value, so "128Gi"
// equals "137438953472".

import type { Hardware, MachineProfile } from '../../../shared/fleet-api';

type ProfileSpec = MachineProfile['spec'];
type Count = { min?: number; max?: number; exact?: number };
type Quantity = { min?: string; max?: string; exact?: string };

const SUFFIX: Record<string, number> = {
  '': 1, m: 1e-3, k: 1e3, M: 1e6, G: 1e9, T: 1e12, P: 1e15, E: 1e18,
  Ki: 2 ** 10, Mi: 2 ** 20, Gi: 2 ** 30, Ti: 2 ** 40, Pi: 2 ** 50, Ei: 2 ** 60,
};

/** A Kubernetes quantity's value, or undefined when it does not parse. */
export function quantityValue(value: string | undefined): number | undefined {
  const match = value?.trim().match(/^([+-]?(?:\d+\.?\d*|\.\d+))(?:([eE][+-]?\d+)|(Ki|Mi|Gi|Ti|Pi|Ei|m|k|M|G|T|P|E)?)$/);
  if (!match) return undefined;
  const [, number, exponent, suffix = ''] = match;
  return exponent ? Number(`${number}${exponent}`) : Number(number) * SUFFIX[suffix];
}

function matchesQuantity(constraint: Quantity | undefined, value: string | undefined): boolean {
  if (!constraint || (!constraint.min && !constraint.max && !constraint.exact)) return true;
  const v = quantityValue(value);
  if (v === undefined) return false;
  if (constraint.exact) return quantityValue(constraint.exact) === v;
  const min = constraint.min ? quantityValue(constraint.min) : undefined;
  const max = constraint.max ? quantityValue(constraint.max) : undefined;
  if ((constraint.min && min === undefined) || (constraint.max && max === undefined)) return false;
  return (min === undefined || v >= min) && (max === undefined || v <= max);
}

/**
 * A recorded port speed as a quantity of bits per second. Commissioning
 * records "<n>Mbps", which is not a quantity, so "100000Mbps" reads as
 * "100000M" and equals a profile's "100G". Any other value is read as is.
 */
function speedQuantity(speed: string | undefined): string | undefined {
  const mbps = speed?.match(/^(\d+)Mbps$/);
  return mbps ? `${mbps[1]}M` : speed;
}

function matchesCount(constraint: Count | undefined, value: number): boolean {
  if (constraint?.exact !== undefined) return value === constraint.exact;
  return (constraint?.min === undefined || value >= constraint.min) && (constraint?.max === undefined || value <= constraint.max);
}

const requiredCount = (constraint: Count | undefined) => constraint?.exact ?? constraint?.min ?? 1;

/** Whether the hardware says anything a profile is matched on: an uncommissioned server's record carries empty `cpu` and `memory`. */
export const hasHardware = (hardware: Hardware | undefined): boolean => !!(hardware?.cpu?.cores || hardware?.memory?.capacity);

/** True when the hardware fits the profile. An inexact profile fits nothing, as in the allocator. */
export function fitsProfile(profile: ProfileSpec, hardware: Hardware | undefined): boolean {
  if (!hardware) return false;
  const cores = profile.cpu?.cores;
  const memory = quantityValue(profile.memory?.capacity);
  if (!profile.cpu?.architecture || !Number.isInteger(cores) || cores < 1 || memory === undefined || memory <= 0) return false;
  if (profile.cpu.architecture !== hardware.cpu?.architecture || cores !== hardware.cpu?.cores || memory !== quantityValue(hardware.memory?.capacity)) return false;
  if (profile.gpus) {
    const { vendor, models, memoryPerDevice, count } = profile.gpus;
    const matching = (hardware.gpus ?? []).filter((gpu) => (!vendor || vendor === gpu.vendor) && (!models?.length || models.includes(gpu.model ?? '')) && matchesQuantity(memoryPerDevice, gpu.memory));
    if (!matchesCount(count, matching.length)) return false;
  }
  const usedDisks = new Set<number>();
  for (const group of profile.disks ?? []) {
    const candidates = (hardware.disks ?? []).flatMap((disk, index) =>
      !usedDisks.has(index) && (!group.media || group.media === disk.media) && (!group.interface || group.interface === disk.interface) && matchesQuantity(group.capacity, disk.capacity) ? [index] : []
    );
    if (!matchesCount(group.count, candidates.length)) return false;
    const needed = requiredCount(group.count);
    if (needed < 0 || candidates.length < needed) return false;
    for (const index of candidates.slice(0, needed)) usedDisks.add(index);
  }
  const usedInterfaces = new Set<number>();
  for (const requirement of profile.interfaces ?? []) {
    const index = (hardware.interfaces ?? []).findIndex((iface, i) => !usedInterfaces.has(i) && (!requirement.type || requirement.type === iface.type) && matchesQuantity(requirement.speed, speedQuantity(iface.speed)));
    if (index < 0) return false;
    usedInterfaces.add(index);
  }
  return true;
}

/**
 * Whether the hardware fits any of the named profiles. Undefined when that
 * cannot be told: a profile is not known here (a customer's own, or the
 * profile list is unread), or none is named.
 */
export function fitsAny(names: string[], profiles: Map<string, ProfileSpec> | undefined, hardware: Hardware | undefined): boolean | undefined {
  if (!profiles || names.length === 0) return undefined;
  let unknown = false;
  for (const name of names) {
    const spec = profiles.get(name);
    if (!spec) unknown = true;
    else if (fitsProfile(spec, hardware)) return true;
  }
  return unknown ? undefined : false;
}
