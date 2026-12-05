import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';

const read = (path: string) => readFileSync(path, 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
const inventory = read('src/components/physical-inventory.css');
const capacity = read('src/components/capacity.css');

const rules = (styles: string, selector: string) =>
  [...styles.matchAll(/([^{}]+)\{([^}]*)\}/g)].filter(([, s]) => s.split(',').some((part) => part.trim() === selector)).map(([, , body]) => body);

describe('phone layout of a table name', () => {
  it('wraps the pinned name on a phone instead of truncating it', () => {
    const at = inventory.search(/@media \(max-width:640px\) \{\s*\.fleet-table th:first-child/);
    const phone = inventory.slice(inventory.indexOf('{', at) + 1);
    const body = rules(phone, '.fleet-table td:first-child')[0];
    expect(body).toContain('white-space:normal');
    // break-word, not anywhere: the column keeps room for whole words and breaks at hyphens.
    expect(body).toContain('overflow-wrap:break-word');
    expect(body).toContain('width:44vw');
    expect(body).not.toContain('ellipsis');
  });

  it('keeps the row menu beside a wrapped name', () => {
    const name = rules(capacity, '.fleet-name-cell > :first-child').join('');
    expect(name).toContain('overflow-wrap:break-word');
    expect(name).not.toContain('ellipsis');
    expect(rules(capacity, '.fleet-row-menu-trigger').join('')).toContain('flex:none');
  });
});
