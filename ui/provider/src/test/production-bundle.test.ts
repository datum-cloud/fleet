// @vitest-environment node
//
// Mock telemetry must never reach a normal build (staging or production). It
// is guarded like fixture data: the mock module is imported only behind the
// build-time VITE_FLEET_FIXTURES flag, which vite.config.ts compiles to false
// outside `--mode fixtures`. This builds both bundles into temporary
// directories and checks the strings only the mock contains: absent from the
// production build, present in the fixture build (so the check can fail).

import { mkdtemp, readdir, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { build } from 'vite';
import { afterAll, describe, expect, it } from 'vitest';

const ROOT = resolve(import.meta.dirname, '../..');
// Strings that exist only in src/lib/telemetry-mock.ts.
const MOCK_ONLY = ['fleet-synthetic-telemetry-preview-only', 'Synthetic preview telemetry', 'synthetic-pdu-collector', 'synthetic-bmc-collector'];
const TEXT = /\.(js|mjs|html|json|css|ts)$/;
const directories: string[] = [];

async function files(dir: string): Promise<string[]> {
  const entries = await readdir(dir, { withFileTypes: true });
  return (await Promise.all(entries.map(entry => entry.isDirectory() ? files(join(dir, entry.name)) : [join(dir, entry.name)]))).flat();
}

async function bundle(mode: 'production' | 'fixtures') {
  const outDir = await mkdtemp(join(tmpdir(), `fleet-bundle-${mode}-`));
  directories.push(outDir);
  const previous = process.env.VITE_FLEET_FIXTURES;
  if (mode === 'fixtures') process.env.VITE_FLEET_FIXTURES = 'true';
  else delete process.env.VITE_FLEET_FIXTURES;
  // Module federation drops itself under vitest unless told not to; without it the federated pages are not built.
  const federation = process.env.MFE_VITE_NO_TEST_ENV_CHECK;
  process.env.MFE_VITE_NO_TEST_ENV_CHECK = 'true';
  try {
    await build({ root: ROOT, configFile: resolve(ROOT, 'vite.config.ts'), mode, logLevel: 'silent', build: { outDir, emptyOutDir: true } });
  } finally {
    if (previous === undefined) delete process.env.VITE_FLEET_FIXTURES;
    else process.env.VITE_FLEET_FIXTURES = previous;
    if (federation === undefined) delete process.env.MFE_VITE_NO_TEST_ENV_CHECK;
    else process.env.MFE_VITE_NO_TEST_ENV_CHECK = federation;
  }
  const texts = await Promise.all((await files(outDir)).filter(file => TEXT.test(file)).map(async file => ({ file, text: await readFile(file, 'utf8') })));
  return Object.assign((needle: string) => texts.filter(item => item.text.includes(needle)).map(item => item.file.slice(outDir.length + 1)), { outDir });
}

// The production bundle is built once and shared by the checks below.
let production: ReturnType<typeof bundle> | undefined;
const productionBundle = () => (production ??= bundle('production'));

afterAll(async () => { await Promise.all(directories.map(dir => rm(dir, { recursive: true, force: true }))); });

describe('mock telemetry production guard', () => {
  it('leaves every mock-only string out of the production bundle, and the fixture bundle proves the check works', async () => {
    const found = await productionBundle();
    for (const needle of MOCK_ONLY) expect(found(needle), needle).toEqual([]);
    // The production bundle still ships the default source's words.
    expect(found('No telemetry source configured').length).toBeGreaterThan(0);

    const fixtures = await bundle('fixtures');
    expect(fixtures(MOCK_ONLY[0]).some(file => file.endsWith('.js'))).toBe(true);
  }, 240_000);
});

// The host ships only the Tailwind utilities it uses itself, and the harness's
// compiled Tailwind sheet is never loaded by federated pages. So a design-system
// control whose states are utilities must be styled by the CSS the exposed
// page itself ships, or its thumb never moves in the portal.
describe('federated page CSS', () => {
  it('ships the rules that move the release switch thumb with the Capacity page', async () => {
    const { outDir } = await productionBundle();
    // Exactly the stylesheets the host loads with the Capacity page, as the federation manifest lists them.
    const manifest = JSON.parse(await readFile(join(outDir, 'mf-manifest.json'), 'utf8')) as { exposes: { name: string; assets: { css: { sync: string[] } } }[] };
    const page = manifest.exposes.find(expose => expose.name === 'CapacityList');
    expect(page?.assets.css.sync.length).toBeGreaterThan(0);
    const css = (await Promise.all(page!.assets.css.sync.map(file => readFile(join(outDir, file), 'utf8')))).join('\n');
    // None of it is Tailwind: utilities come only from the host.
    expect(css).not.toContain('tailwindcss');
    expect(css).toMatch(/\.fleet-switch\[data-state="checked"\] \[data-slot="switch-thumb"\] \{[^}]*translate:calc\(100% \+ 2px\) 0/);
    expect(css).toMatch(/\.fleet-switch \[data-slot="switch-thumb"\] \{[^}]*translate:0 0/);
    // The icon for each state is chosen by the page's own CSS as well.
    expect(css).toContain('.fleet-switch[data-state="checked"] [data-slot="switch-thumb"] > svg:first-child { display:none; }');
  }, 240_000);

  it('ships the states of the release and move choices, the destructive menu item and the dialog footer with the Capacity page', async () => {
    const { outDir } = await productionBundle();
    const manifest = JSON.parse(await readFile(join(outDir, 'mf-manifest.json'), 'utf8')) as { exposes: { name: string; assets: { css: { sync: string[] } } }[] };
    const page = manifest.exposes.find(expose => expose.name === 'CapacityList');
    const css = (await Promise.all(page!.assets.css.sync.map(file => readFile(join(outDir, file), 'utf8')))).join('\n');
    // The chosen card, and the destructive one when chosen.
    expect(css).toMatch(/\.fleet-choice:has\(\[data-state="checked"\]\) \{[^}]*border-color:var\(--primary\)/);
    expect(css).toMatch(/\.fleet-choice\[data-tone="destructive"\]:has\(\[data-state="checked"\]\) \{[^}]*border-color:var\(--destructive\)/);
    expect(css).toMatch(/\.fleet-choice:has\(\.fleet-choice-radio:focus-visible\) \{[^}]*outline:2px solid var\(--ring\)/);
    // The radio's own ring and dot, which are utilities in the design system.
    expect(css).toMatch(/\.fleet-choice-radio\[data-state="checked"\] \{[^}]*border-color:currentColor/);
    expect(css).toMatch(/\.fleet-choice-radio \[data-slot="radio-group-indicator"\] > svg \{[^}]*fill:currentColor/);
    // Take server back and Delete read red, also where the host lacks the variant's utilities.
    expect(css).toMatch(/\.fleet-row-menu-item\[data-variant="destructive"\] \{[^}]*color:var\(--destructive\)/);
    // Cancel then the confirm, side by side at every width.
    expect(css).toMatch(/\.fleet-dialog \[data-slot="dialog-footer"\] \{[^}]*flex-direction:row/);
  }, 240_000);

  it('ships the setup menu trigger and its active mark with every tabbed page, and 36 px offering actions', async () => {
    const { outDir } = await productionBundle();
    const manifest = JSON.parse(await readFile(join(outDir, 'mf-manifest.json'), 'utf8')) as { exposes: { name: string; assets: { css: { sync: string[] } } }[] };
    const cssOf = async (name: string) => {
      const page = manifest.exposes.find(expose => expose.name === name);
      return (await Promise.all(page!.assets.css.sync.map(file => readFile(join(outDir, file), 'utf8')))).join('\n');
    };
    for (const name of ['CapacityList', 'MachineList', 'MachineProfileList', 'MachineOfferingList', 'DeviceInventoryList', 'InventoryCreatePage', 'HardwareCatalog']) {
      const css = await cssOf(name);
      expect(css, name).toMatch(/\.fleet-more-trigger \{[^}]*min-height:36px/);
      // Open and hovered read like a tab under the pointer; the focus ring is inset, so the scrolling tab nav cannot clip it.
      expect(css, name).toMatch(/\.fleet-tab-nav \.fleet-more-trigger:hover,\.fleet-tab-nav \.fleet-more-trigger\[data-state="open"\] \{[^}]*color:var\(--color-primary,var\(--primary\)\)/);
      // Its type comes from the tokens the host's line tab uses, never a fixed size, so it reads like the tabs at every width.
      const type = css.match(/\.fleet-tab-nav \.fleet-more-trigger \{([^}]*)\}/)?.[1] ?? '';
      expect(type, name).toMatch(/font-size:var\(--text-sm,0\.875rem\)/);
      expect(type, name).toMatch(/line-height:var\(--text-sm--line-height,/);
      expect(type, name).toMatch(/font-weight:var\(--font-weight-normal,400\)/);
      expect(type, name).toMatch(/color:var\(--color-foreground,var\(--foreground\)\)/);
      expect(css, name).not.toMatch(/\.fleet-more-trigger \{[^}]*font-size:\d/);
      expect(css, name).toMatch(/\.fleet-more-trigger:focus-visible \{[^}]*outline:2px solid var\(--ring\); outline-offset:-2px/);
      expect(css, name).toMatch(/\.fleet-more-item \{[^}]*min-height:36px/);
      expect(css, name).toMatch(/\.fleet-more-item\[aria-current="page"\] \{[^}]*font-weight:500/);
      expect(css, name).toMatch(/\.fleet-tab-nav \.fleet-more-trigger\[data-active="true"\] \{[^}]*color:var\(--color-primary,var\(--primary\)\); font-weight:var\(--font-weight-medium,500\)/);
      expect(css, name).toMatch(/\.fleet-more-trigger\[data-active="true"\]::after \{[^}]*background:var\(--primary\)/);
      expect(css, name).toMatch(/\.fleet-tab-nav \{[^}]*display:flex/);
    }
    expect(await cssOf('MachineOfferingList')).toMatch(/\.fleet-offering-actions > button \{[^}]*min-height:36px; min-width:36px/);
    const inventoryCss = await cssOf('DeviceInventoryList');
    expect(inventoryCss).toMatch(/\.inventory-traffic-chart \{[^}]*height:168px; aspect-ratio:auto/);
    expect(inventoryCss).toMatch(/\.inventory-traffic-tooltip \{[^}]*background:var\(--popover\)/);
  }, 240_000);

  it('ships the phone columns, the scroll fade, the touch targets and the Machine page disclosure with the Servers and Machines pages', async () => {
    const { outDir } = await productionBundle();
    const manifest = JSON.parse(await readFile(join(outDir, 'mf-manifest.json'), 'utf8')) as { exposes: { name: string; assets: { css: { sync: string[] } } }[] };
    const cssOf = async (name: string) => {
      const page = manifest.exposes.find(expose => expose.name === name);
      return (await Promise.all(page!.assets.css.sync.map(file => readFile(join(outDir, file), 'utf8')))).join('\n');
    };
    for (const name of ['CapacityList', 'MachineList', 'ProjectMachines', 'ProjectMachineDetail']) {
      const css = await cssOf(name);
      // Every column at phone width: the frame scrolls sideways by touch, never the page; the first three fill it,
      // the rest stay one line, the name is pinned on the card colour. The Project header and the using Machine's project show only there.
      expect(css, name).not.toMatch(/\.fleet-phone-columns t[dh]:nth-child\(n\+4\)/);
      expect(css, name).toMatch(/@media \(max-width:480px\) \{[^@]*\.fleet-table\.fleet-phone-columns \[data-slot="table-container"\] \{ overflow-x:auto; overscroll-behavior-x:contain; -webkit-overflow-scrolling:touch; \}/);
      expect(css, name).toMatch(/@media \(max-width:480px\) \{[^@]*\.fleet-table\.fleet-phone-columns table \{ width:max-content; min-width:100%; table-layout:auto; \}/);
      expect(css, name).toMatch(/@media \(max-width:480px\) \{[^@]*\.fleet-table\.fleet-phone-columns th,\.fleet-table\.fleet-phone-columns td \{ white-space:nowrap;/);
      expect(css, name).toMatch(/@media \(max-width:480px\) \{[^@]*\.fleet-table\.fleet-phone-columns td:first-child \{ position:sticky; left:0; z-index:1; background:var\(--card\);[^}]*width:calc\(var\(--fleet-phone-frame\) \* \.4\)/);
      expect(css, name).toMatch(/@media \(max-width:480px\) \{[^@]*\.fleet-phone-only \{ display:inline; \}/);
      expect(css, name).toContain('.fleet-phone-only { display:none; }');
      // The fade is drawn only on a marked frame, in the card colour.
      expect(css, name).toMatch(/\.fleet-table\[data-scroll-more\]::after[^{]*\{[^}]*linear-gradient\(to right, color-mix\(in oklab, var\(--card\) 0%, transparent\), var\(--card\)\)/);
      expect(css, name).not.toMatch(/\[data-slot="table-container"\][^{]*\{[^}]*gradient/);
      expect(css, name).toMatch(/\.fleet-row-menu-trigger \{[^}]*min-width:36px; min-height:36px/);
      expect(css, name).toMatch(/\.field-select-content \[data-slot="select-item"\] \{ min-height:36px; \}/);
    }
    for (const name of ['MachineList', 'ProjectMachines', 'ProjectMachineDetail']) {
      const css = await cssOf(name);
      expect(css, name).toMatch(/\.fleet-machines-portal \{[^}]*min-width:36px; min-height:36px/);
      expect(css, name).toMatch(/\.fleet-machines-disclosure > summary \{[^}]*min-height:36px/);
      expect(css, name).toMatch(/\.fleet-machines-menu \{[^}]*margin-left:auto/);
      // The Taken back row opens like the Machine page's disclosure: its chevron turns when open.
      expect(css, name).toMatch(/\.fleet-machines-disclosure\[open\] > summary > svg \{ rotate:90deg; \}/);
    }
    // An empty Servers tab is one line, and so is Register server with nothing to pick.
    const servers = await cssOf('CapacityList');
    expect(servers).toMatch(/\.fleet-empty-line \{[^}]*border:1px dashed var\(--border\)/);
    expect(servers).toMatch(/\.fleet-register-empty \{[^}]*margin:0/);
  }, 240_000);
});
