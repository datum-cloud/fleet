import { describe, expect, it } from 'vitest';
import { placementLine } from './capacity-table';

// Synthetic placements only.
describe('the Where column', () => {
  it('reads site code, rack and unit on one line', () => {
    expect(placementLine({ facility: { name: 'example-exc1', label: 'EXC1' }, rack: { name: 'r', label: 'A02' }, position: 6 })).toBe('EXC1 · A02 · U6');
  });

  it('reads a facility recorded with no code by its site code, not its display name', () => {
    const title = 'Example EXC (EXC1 main hall)';
    expect(placementLine({ site: { name: 's', label: 'EXC1' }, facility: { name: 'f', label: title, title }, rack: { name: 'r', label: 'rack1' }, position: 1 })).toBe('EXC1 · rack1 · U1');
    // Without a site the display name is all there is.
    expect(placementLine({ facility: { name: 'f', label: title, title } })).toBe(title);
  });

  it('says nothing when neither a facility nor a rack is known', () => {
    expect(placementLine({})).toBeUndefined();
    expect(placementLine(undefined)).toBeUndefined();
  });
});
