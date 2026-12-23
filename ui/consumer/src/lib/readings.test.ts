import { RANGES, sampleValues, useMachineReadings, type MachineReading } from './readings';
import { renderHook } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

const machine = { name: 'example', uid: 'uid-example' };

afterEach(() => vi.useRealTimers());

describe('the sample readings', () => {
  it('are the same on every load, and never random', () => {
    const random = vi.spyOn(Math, 'random');
    vi.useFakeTimers({ now: Date.parse('2026-12-22T12:00:00Z') });
    const read = () => renderHook(() => useMachineReadings(machine, '24h')).result.current;
    expect(read()).toEqual(read());
    expect(random).not.toHaveBeenCalled();
  });

  it('differ between power and fan, machines and ranges', () => {
    const series = [
      ...RANGES.map((range) => sampleValues('a', range, 'power')),
      sampleValues('b', '24h', 'power'),
      sampleValues('a', '24h', 'fan'),
    ].map((values) => values.slice(0, 50).join());
    expect(new Set(series).size).toBe(series.length);
  });

  it('stay believable for many machines', () => {
    for (let i = 0; i < 200; i++) {
      for (const range of RANGES) {
        for (const [key, low, high] of [['power', 250, 700], ['fan', 6_000, 11_500]] as const) {
          const values = sampleValues(`machine-${i}`, range, key);
          expect(Math.min(...values)).toBeGreaterThan(low);
          expect(Math.max(...values)).toBeLessThan(high);
        }
      }
    }
  });

  it('cover the chosen range and end now', () => {
    vi.useFakeTimers({ now: Date.parse('2026-12-22T12:00:00Z') });
    const hours = { '1h': 1, '24h': 24, '7d': 168 };
    for (const range of RANGES) {
      for (const { points, sample } of renderHook(() => useMachineReadings(machine, range)).result.current) {
        expect(sample).toBe(true);
        expect(points[points.length - 1].time).toBe(Date.now());
        expect((Date.now() - points[0].time) / 3_600_000).toBe(hours[range]);
      }
    }
  });

  it('can only be marked measured with points a metric gave', () => {
    const points = [{ time: 0, value: 1 }];
    // @ts-expect-error plain points are not Measured, so they can't lose the sample mark
    const wrong: MachineReading = { key: 'fan', unit: 'RPM', sample: false, points };
    // @ts-expect-error the mark can't be left out
    const missing: MachineReading = { key: 'fan', unit: 'RPM', points };
    expect([wrong, missing]).toHaveLength(2);
  });
});
