import { describe, expect, it } from 'vitest';
import type { CableEndpoint } from '../../../shared/fleet-api';
import { laneSuffix, lanesOverlap, sameCableEnd } from './cable-ends';

// Synthetic records only.
const end = (breakoutLane?: number, extra: Partial<CableEndpoint> = {}): CableEndpoint => ({ deviceRef: { name: 'leaf-01' }, componentID: 'swp1', position: 1, ...(breakoutLane === undefined ? {} : { breakoutLane }), ...extra });

describe('cable ends', () => {
  it('lets distinct breakout lanes share a position and nothing else', () => {
    expect(sameCableEnd(end(1), end(2))).toBe(false);
    expect(sameCableEnd(end(2), end(2))).toBe(true);
    expect(sameCableEnd(end(), end(3))).toBe(true);
    expect(sameCableEnd(end(3), end())).toBe(true);
    expect(sameCableEnd(end(), end())).toBe(true);
  });

  it('never matches a different owner, component or position', () => {
    expect(sameCableEnd(end(1), end(1, { deviceRef: { name: 'leaf-02' } }))).toBe(false);
    expect(sameCableEnd(end(1), end(1, { deviceRef: undefined, powerFeedRef: { name: 'leaf-01' } }))).toBe(false);
    expect(sameCableEnd(end(1), end(1, { componentID: 'swp2' }))).toBe(false);
    expect(sameCableEnd(end(1), end(1, { position: 2 }))).toBe(false);
    expect(sameCableEnd(end(1, { deviceRef: undefined }), end(1, { deviceRef: undefined }))).toBe(false);
  });

  it('words a lane and says nothing for a whole position', () => {
    expect(lanesOverlap(undefined, 4)).toBe(true);
    expect(laneSuffix(end(4))).toBe(' · lane 4');
    expect(laneSuffix(end())).toBe('');
  });
});
