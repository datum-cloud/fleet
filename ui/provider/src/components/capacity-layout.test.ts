import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';

const read = (path: string) => readFileSync(path, 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
const inventory = read('src/components/physical-inventory.css');
const capacity = read('src/components/capacity.css');
const machines = read('src/components/machines.css');
/** The rules inside the first `@media (max-width:480px)` block whose first selector starts with `start`. */
const phoneBlock = (styles: string, start: string) => {
  const at = styles.search(new RegExp(`@media \\(max-width:480px\\) \\{\\s*${start.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`));
  expect(at).toBeGreaterThan(-1);
  const open = styles.indexOf('{', at) + 1;
  let depth = 1;
  let end = open;
  while (depth && end < styles.length) { if (styles[end] === '{') depth++; if (styles[end] === '}') depth--; end++; }
  return styles.slice(open, end - 1);
};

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

describe('phone layout of the Servers and Machines tables', () => {
  it('keeps every column at 480 px and below, scrolling sideways inside the frame, with the first three filling it', () => {
    const phone = phoneBlock(capacity, '.fleet-phone-only');
    // No column is hidden any more.
    expect(phone).not.toMatch(/nth-child\(n\+4\)/);
    for (const selector of ['.fleet-table.fleet-phone-columns td', '.fleet-table.fleet-phone-columns th']) expect(rules(phone, selector).join(''), selector).not.toContain('display:none');
    // The frame scrolls, by touch, and never hands the sideways scroll to the page.
    const scroller = rules(phone, '.fleet-table.fleet-phone-columns [data-slot="table-container"]').join('');
    expect(scroller).toContain('overflow-x:auto');
    expect(scroller).toContain('overscroll-behavior-x:contain');
    expect(scroller).toContain('-webkit-overflow-scrolling:touch');
    expect(rules(phone, '.fleet-table.fleet-phone-columns table').join('')).toMatch(/width:max-content; min-width:100%/);
    // The scrolled columns stay one line; the first three wrap within their share of the frame (40, 26 and 34%).
    expect(rules(phone, '.fleet-table.fleet-phone-columns td').join('')).toContain('white-space:nowrap');
    expect(rules(phone, '.fleet-table.fleet-phone-columns td:nth-child(-n+3)').join('')).toContain('white-space:normal');
    expect(rules(phone, '.fleet-table.fleet-phone-columns').join('')).toContain('--fleet-phone-frame:calc(100vw - 34px)');
    const shares = [['.fleet-table.fleet-phone-columns td:first-child', '.4'], ['.fleet-table.fleet-phone-columns td:nth-child(2)', '.26'], ['.fleet-table.fleet-phone-columns td:nth-child(3)', '.34']];
    for (const [selector, share] of shares) expect(rules(phone, selector).join(''), selector).toContain(`width:calc(var(--fleet-phone-frame) * ${share})`);
    // The name stays pinned on the left on the opaque card colour.
    const name = rules(phone, '.fleet-table.fleet-phone-columns td:first-child').join('');
    expect(name).toContain('position:sticky; left:0');
    expect(name).toContain('background:var(--card)');
    expect(rules(phone, '.fleet-phone-only').join('')).toContain('display:inline');
    expect(rules(phone, '.fleet-wide-only').join('')).toContain('display:none');
    expect(rules(capacity, '.fleet-phone-only').join('')).toContain('display:none');
  });

  it('fades the scrolling edge into the card only while the frame is marked, and draws nothing on the scroller', () => {
    const fade = rules(capacity, '.fleet-table[data-scroll-more]::after').join('');
    expect(fade).toContain('var(--card)');
    expect(fade).toContain('pointer-events:none');
    // No always-on gradient on the table container or the tab list: that drew a block in the host's dark theme.
    expect(inventory).not.toMatch(/\[data-slot="table-container"\][^{]*\{[^}]*gradient/);
    expect(inventory).not.toMatch(/\[role="tablist"\][^{]*\{[^}]*gradient/);
  });

  it('gives the row menu, state marks, select options and icon links touch-sized targets', () => {
    expect(rules(capacity, '.fleet-row-menu-trigger').join('')).toMatch(/min-width:36px; min-height:36px/);
    expect(rules(capacity, '.field-select-content [data-slot="select-item"]').join('')).toContain('min-height:36px');
    expect(rules(capacity, '.fleet-name-cell .fleet-state-trigger').join('')).toContain('min-height:36px');
    expect(rules(machines, '.fleet-machines-portal').join('')).toMatch(/min-width:36px; min-height:36px/);
    expect(rules(machines, '.fleet-machines-disclosure > summary').join('')).toContain('min-height:36px');
  });
});
