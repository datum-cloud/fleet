import { describe, expect, it } from 'vitest';
import { placementLine } from './capacity-table';

// Synthetic placements only.
describe('the Where column', () => {
  it('reads site code, rack and unit on one line', () => {
    expect(placementLine({ facility: { name: 'example-yul3', label: 'YUL3' }, rack: { name: 'r', label: 'A02' }, position: 6 })).toBe('YUL3 · A02 · U6');
  });

  it('reads a facility recorded with no code by its site code, not its display name', () => {
    const title = 'Example YUL (YUL3 source premises)';
    expect(placementLine({ site: { name: 's', label: 'YUL3' }, facility: { name: 'f', label: title, title }, rack: { name: 'r', label: 'rk101' }, position: 1 })).toBe('YUL3 · rk101 · U1');
    // Without a site the display name is all there is.
    expect(placementLine({ facility: { name: 'f', label: title, title } })).toBe(title);
  });

  it('says nothing when neither a facility nor a rack is known', () => {
    expect(placementLine({})).toBeUndefined();
    expect(placementLine(undefined)).toBeUndefined();
  });
});
