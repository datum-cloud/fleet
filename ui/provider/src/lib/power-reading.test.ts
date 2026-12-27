import { describe, expect, it } from 'vitest';
import type { DeviceCustody } from '../../../shared/fleet-api';
import { knownPower, powerDoubt, type PowerRead } from './power-reading';
import vectors from './power-reading-vectors.json';

describe('knownPower', () => {
  // The same cases as TestPowerReadingVectors in internal/custody: null is a power the manager reports as Unknown.
  it.each(vectors.map(vector => [vector.name, vector] as const))('answers as the manager does for %s', (_, { read, lastResult, want }) => {
    const power = knownPower((read ?? {}) as PowerRead, (lastResult ?? undefined) as DeviceCustody['spec']['lastResult']);
    expect(power && !power.superseded ? { state: power.state, observedAt: power.observedAt } : null).toEqual(want);
  });

  it('keeps a superseded read and says an operation has run since, whatever its age', () => {
    const power = knownPower({ state: 'On', observedAt: '2026-01-01T00:10:00Z' }, { kind: 'DeviceWipe', name: 'w', fence: 1, phase: 'Succeeded', finishedAt: '2026-01-01T00:11:00Z' })!;
    expect(power).toMatchObject({ state: 'On', superseded: true });
    expect(powerDoubt(power, Date.parse('2026-01-01T00:12:00Z'))).toBe('An operation has run since this reading, so the power may have changed');
  });
});
