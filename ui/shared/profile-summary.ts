// Shared by ui/consumer and ui/provider. Keep this file free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either. Only the components in ui/shared/ui import packages.

import type { MachineProfile } from './fleet-api';

type Bounds<T> = { min?: T; max?: T; exact?: T };

// Renders a min/max/exact constraint; an empty one means "any".
export function formatConstraint<T extends string | number>(
  c: Bounds<T> | undefined,
  unit = ''
): string {
  const u = (v: T) => `${v}${unit}`;
  if (!c) return 'Any';
  if (c.exact !== undefined) return u(c.exact);
  if (c.min !== undefined && c.max !== undefined) return `${u(c.min)}–${u(c.max)}`;
  if (c.min !== undefined) return `≥ ${u(c.min)}`;
  if (c.max !== undefined) return `≤ ${u(c.max)}`;
  return 'Any';
}

// CPU and memory are exact requests. A stored object that predates the exact
// contract (for example `cores: {min: 16}`) is reported as invalid rather than
// guessed at.
export function formatCores(cores: unknown): string {
  return typeof cores === 'number' && Number.isInteger(cores) && cores > 0 ? `${cores} cores` : 'Invalid';
}

export function formatMemory(capacity: unknown): string {
  return typeof capacity === 'string' && capacity !== '' ? capacity : 'Invalid';
}

export interface ProfileSummary {
  /** e.g. "24 cores · amd64" */
  cpu: string;
  memory: string;
  /** Absent when the profile asks for no GPUs. */
  gpus?: string;
  disks: number;
  interfaces: number;
}

export function summarizeProfile(spec: MachineProfile['spec']): ProfileSummary {
  const { cpu, memory, gpus, disks, interfaces } = spec;
  const gpuWhat = gpus ? [gpus.vendor, gpus.models?.join(' / ')].filter(Boolean).join(' ') : '';
  return {
    cpu: `${formatCores(cpu?.cores)} · ${cpu?.architecture}`,
    memory: formatMemory(memory?.capacity),
    gpus: gpus && (gpuWhat ? `${formatConstraint(gpus.count)} × ${gpuWhat}` : formatConstraint(gpus.count)),
    disks: disks?.length ?? 0,
    interfaces: interfaces?.length ?? 0,
  };
}
