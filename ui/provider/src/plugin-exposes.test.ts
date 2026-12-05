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
});
