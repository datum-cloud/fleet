// @vitest-environment node
//
// Fixture data must never reach a normal build (staging or production). The
// fixture modules are imported only behind the build-time VITE_FLEET_FIXTURES
// flag, which vite.config.ts compiles to false outside `--mode fixtures`. This
// builds both bundles into temporary directories and checks the strings only
// the fixtures contain: absent from the production build, present in the
// fixture build (so the check can fail).

import { mkdtemp, readdir, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { build } from 'vite';
import { afterEach, describe, expect, it, vi } from 'vitest';

const ROOT = resolve(import.meta.dirname, '../..');
// Strings that exist only in src/lib/fixtures.ts, then only in src/lib/install-fixtures.ts.
const FIXTURE_ONLY = ['uid-old-worker', 'The only synthetic machine is allocated', 'Operator text about device-example', 'alice@example.com'];
const directories: string[] = [];

afterEach(async () => {
  vi.unstubAllEnvs();
  await Promise.all(directories.splice(0).map((dir) => rm(dir, { recursive: true, force: true })));
});

/** Builds the plugin and returns the text of every script it wrote. */
async function bundle(mode: 'production' | 'fixtures', flag: string | undefined): Promise<string> {
  const outDir = await mkdtemp(join(tmpdir(), `fleet-consumer-bundle-${mode}-`));
  directories.push(outDir);
  vi.stubEnv('VITE_FLEET_FIXTURES', flag);
  // Module federation drops itself under vitest unless told not to; without it the federated pages are not built.
  vi.stubEnv('MFE_VITE_NO_TEST_ENV_CHECK', 'true');
  await build({ root: ROOT, configFile: resolve(ROOT, 'vite.config.ts'), mode, logLevel: 'silent', build: { outDir, emptyOutDir: true } });
  const scripts = (await readdir(outDir, { recursive: true })).filter((name) => /\.m?js$/.test(name));
  return (await Promise.all(scripts.map((name) => readFile(join(outDir, name), 'utf8')))).join('\n');
}

describe('fixture production guard', () => {
  it('leaves fixture data out of the production bundle, and the fixture bundle proves the check works', async () => {
    const production = await bundle('production', undefined);
    for (const text of FIXTURE_ONLY) expect(production.includes(text), text).toBe(false);
    // The production bundle still reads the API.
    expect(production).toContain('/apis/metal.datumapis.com/v1alpha1');

    const fixtures = await bundle('fixtures', 'true');
    for (const text of FIXTURE_ONLY) expect(fixtures.includes(text), text).toBe(true);
  }, 240_000);

  it('fails a production build that has fixture mode on', async () => {
    await expect(bundle('production', 'true')).rejects.toThrow('VITE_FLEET_FIXTURES=true is set for a "production" build');
  }, 240_000);
});
