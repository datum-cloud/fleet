// The power and cooling readings of a machine. THIS FILE MAKES THEM UP for now,
// and is the only one that changes when real readings come:
//
// - Fan speed: datum_metal_hardware_fan_speed_rpm. The name is provisional, and
//   no customer can query it yet. See
//   docs/enhancements/hardware-telemetry/consumer-integration.md.
// - Power draw: no customer metric exists yet.
//
// Points made here can't pass as measured: only `measured` makes a Measured
// value, and a reading that is not `sample` needs one.

import { useMemo } from 'react';
import type { MachineDetail } from '../types';
import { useNow } from './use-now';

export const RANGES = ['1h', '24h', '7d'] as const;
export type Range = (typeof RANGES)[number];

export interface Point {
  /** Milliseconds since 1970. */
  time: number;
  value: number;
}

declare const isMeasured: unique symbol;
/** Points read from a metric. */
export type Measured = readonly Point[] & { readonly [isMeasured]: true };
export const measured = (points: readonly Point[]) => points as Measured;

export type MachineReading = { key: 'power' | 'fan'; unit: 'W' | 'RPM' } & (
  | { sample: true; points: readonly Point[] }
  | { sample: false; points: Measured }
);

const MINUTE = 60_000;
// One point more than steps, so that the first is exactly the range ago.
const SHAPE: Record<Range, { step: number; count: number; day: number }> = {
  '1h': { step: MINUTE, count: 61, day: 24 * 60 },
  '24h': { step: 15 * MINUTE, count: 97, day: 96 },
  '7d': { step: 60 * MINUTE, count: 169, day: 24 },
};

const LEVEL = {
  power: { unit: 'W', base: 400, spread: 60, day: 34, noise: 9, load: 38, lag: 0.55 },
  // Fans follow the heat, so they move later and more smoothly than the power.
  fan: { unit: 'RPM', base: 7_900, spread: 900, day: 420, noise: 70, load: 520, lag: 0.18 },
} as const;

/** Numbers from 0 to 1, always the same for the same text (FNV-1a into mulberry32). */
function random(text: string): () => number {
  let state = 2166136261;
  for (const char of text) state = Math.imul(state ^ (char.codePointAt(0) ?? 0), 16777619);
  return () => {
    state = (state + 0x6d2b79f5) | 0;
    let t = Math.imul(state ^ (state >>> 15), 1 | state);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

/** The sample values of one reading: a level, a daily wave, busy spells and noise. */
export function sampleValues(machine: string, range: Range, key: 'power' | 'fan'): number[] {
  const { base, spread, day, noise, load, lag } = LEVEL[key];
  const shape = SHAPE[range];
  // The level belongs to the machine, so the ranges agree with each other.
  const level = base + random(`${machine}/${key}`)() * spread;
  const next = random(`${machine}/${range}/${key}`);
  const phase = next() * 2 * Math.PI;
  let busy = 0;
  let value: number | undefined;
  return Array.from({ length: shape.count }, (_, i) => {
    if (next() < 0.07) busy = next() < 0.5 ? 0 : (next() * 2 - 0.8) * load;
    const target = level + Math.sin(phase + (2 * Math.PI * i) / shape.day) * day + busy + (next() * 2 - 1) * noise;
    value = value === undefined ? target : value + (target - value) * lag;
    return Math.round(value);
  });
}

/** The readings of a machine over a range, oldest point first. */
export function useMachineReadings(machine: Pick<MachineDetail, 'name' | 'uid'>, range: Range): MachineReading[] {
  const { step } = SHAPE[range];
  const now = Math.floor(useNow() / step) * step;
  const id = machine.uid ?? machine.name;
  return useMemo(
    () =>
      (['power', 'fan'] as const).map((key) => {
        const values = sampleValues(id, range, key);
        return {
          key,
          unit: LEVEL[key].unit,
          sample: true,
          points: values.map((value, i) => ({ time: now - (values.length - 1 - i) * step, value })),
        };
      }),
    [id, range, now, step]
  );
}
