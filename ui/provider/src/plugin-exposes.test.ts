import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import manifest from '../public/plugin-manifest.json';

// The portal loads each page by the manifest's module name from the built
// container, so a page the build does not expose fails to render.
describe('plugin container', () => {
  const config = readFileSync(resolve(__dirname, '../vite.config.ts'), 'utf8');
  const exposed = Object.fromEntries(
    [...config.matchAll(/'\.\/(\w+)':\s*'(\.\/src\/[^']+)'/g)].map((match) => [match[1], match[2]]),
  );

  it('exposes every module the manifest names, at the same path', () => {
    expect(exposed).toEqual(manifest.exposedModules);
  });

  it('names an exposed module for every page', () => {
    const refs = JSON.stringify(manifest.extensions).match(/"\$codeRef":"(\w+)"/g) ?? [];
    for (const ref of refs) {
      expect(Object.keys(exposed)).toContain(ref.slice('"$codeRef":"'.length, -1));
    }
  });

  it("mounts the Machines pages on a customer project's page", () => {
    const pages = manifest.extensions.filter((extension) => extension.type === 'portal.page/project').map((extension) => extension.properties);
    expect(pages).toEqual([
      { id: 'metal-project-machines', path: '', label: 'Machines', icon: 'server', component: { $codeRef: 'ProjectMachines' } },
      { id: 'metal-project-machine-detail', path: ':namespace/:machineName', component: { $codeRef: 'ProjectMachineDetail' } },
    ]);
    expect(exposed.ProjectMachines).toBe('./src/pages/project-machines.tsx');
    expect(exposed.ProjectMachineDetail).toBe('./src/pages/project-machine-detail.tsx');
  });
});

// The plugin's nav contract with staff-portal: one Operations entry whose
// `items` nest under it in the Operations rail, as one level of children.
// Icons must be names the host's icon map resolves.
describe('Infrastructure nav entry', () => {
  type Item = { id: string; title: string; icon?: string; order?: number; path: string };
  const HOST_ICONS = ['server', 'cpu', 'boxes', 'layers', 'settings', 'package'];
  const navs = manifest.extensions.filter((extension) => extension.type === 'portal.nav/platform');
  const nav = navs[0]?.properties as { id: string; title: string; icon: string; path: string; items: Item[] };
  const pagePaths = manifest.extensions.filter((extension) => extension.type === 'portal.page/platform').map((extension) => extension.properties.path);

  it('is one entry, "Infrastructure", at the mount root', () => {
    expect(navs).toHaveLength(1);
    expect({ id: nav.id, title: nav.title, icon: nav.icon, path: nav.path }).toEqual({ id: 'infrastructure', title: 'Infrastructure', icon: 'server', path: '' });
  });

  it('lists the pages in rail order, as flat leaves', () => {
    expect(nav.items).toEqual([
      { id: 'servers', title: 'Servers', icon: 'server', path: '' },
      { id: 'machines', title: 'Machines', icon: 'cpu', path: 'machines' },
      { id: 'inventory', title: 'Inventory', icon: 'boxes', path: 'inventory' },
      { id: 'catalog', title: 'Catalog', icon: 'layers', path: 'catalog' },
      { id: 'profiles', title: 'Profiles', icon: 'settings', path: 'profiles' },
      { id: 'offerings', title: 'Offerings', icon: 'package', path: 'offerings' },
    ]);
  });

  it('follows the contract: unique ids, a path and no children, host icons, and pages that exist', () => {
    const ids = nav.items.map((item) => item.id);
    expect(new Set(ids).size).toBe(ids.length);
    expect(HOST_ICONS).toContain(nav.icon);
    for (const item of nav.items) {
      expect(item.id, JSON.stringify(item)).not.toBe('');
      expect(item.title, JSON.stringify(item)).not.toBe('');
      expect(item, item.id).not.toHaveProperty('children');
      expect(typeof item.path, item.id).toBe('string');
      expect(pagePaths, item.id).toContain(item.path);
      if (item.icon !== undefined) expect(HOST_ICONS, item.id).toContain(item.icon);
    }
  });
});
