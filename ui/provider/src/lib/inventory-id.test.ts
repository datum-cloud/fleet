import { expect, it } from 'vitest';
import { isInventoryID, newInventoryID } from './inventory-id';

it('makes ten-character IDs that start with a letter and leave out i, l, o and u', () => {
  const ids = Array.from({ length: 2000 }, newInventoryID);
  for (const id of ids) expect(id).toMatch(/^[abcdefghjkmnpqrstvwxyz][0123456789abcdefghjkmnpqrstvwxyz]{9}$/);
  expect(new Set(ids).size).toBe(ids.length);
  expect(ids.every(isInventoryID)).toBe(true);
});

it('tells an inventory ID from other resource names', () => {
  expect(isInventoryID('k7m2x9q4ab')).toBe(true);
  for (const name of ['7k2m9xq4ab', 'k7m2x9q4a', 'k7m2x9q4abc', 'k7m2x9q4ai', 'K7M2X9Q4AB', 'compute-01', 'netbox-00000000000000000000295e', '']) expect(isInventoryID(name)).toBe(false);
});
