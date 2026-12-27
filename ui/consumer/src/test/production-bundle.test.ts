// @vitest-environment node
//
// Fixture data must never reach a normal build (staging or production). The
// fixture modules are imported only behind the build-time VITE_FLEET_FIXTURES
// flag, which vite.config.ts compiles to false outside `--mode fixtures`. This
// builds both bundles into temporary directories and checks the strings only
// the fixtures contain: absent from the production build, present in the
// fixture build (so the check can fail).

import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { build } from 'vite';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { bundleFiles, type BundleFile } from '../../../shared/bundle-files';

const ROOT = resolve(import.meta.dirname, '../..');
// Strings that exist only in src/lib/fixtures.ts, then only in src/lib/install-fixtures.ts (the last also in its type declarations).
const FIXTURE_ONLY = ['uid-old-worker', 'The only synthetic machine is allocated', 'Operator text about device-example', 'alice@example.com', 'no-images'];
const directories: string[] = [];

afterEach(async () => {
  vi.unstubAllEnvs();
  await Promise.all(directories.splice(0).map((dir) => rm(dir, { recursive: true, force: true })));
});

/** Builds the plugin and returns every file it wrote, whatever its kind, and what is inside an archive. */
async function bundle(mode: 'production' | 'fixtures', flag: string | undefined): Promise<BundleFile[]> {
  const outDir = await mkdtemp(join(tmpdir(), `fleet-consumer-bundle-${mode}-`));
  directories.push(outDir);
  vi.stubEnv('VITE_FLEET_FIXTURES', flag);
  // Module federation drops itself under vitest unless told not to; without it the federated pages are not built.
  vi.stubEnv('MFE_VITE_NO_TEST_ENV_CHECK', 'true');
  await build({ root: ROOT, configFile: resolve(ROOT, 'vite.config.ts'), mode, logLevel: 'silent', build: { outDir, emptyOutDir: true } });
  return bundleFiles(outDir);
}

const filesWith = (files: BundleFile[], text: string) => files.filter((item) => item.text.includes(text)).map((item) => item.file);

describe('fixture production guard', () => {
  it('leaves fixture data out of the production bundle, and the fixture bundle proves the check works', async () => {
    const production = await bundle('production', undefined);
    for (const text of FIXTURE_ONLY) expect(filesWith(production, text), text).toEqual([]);
    expect(production.map((item) => item.file).filter((file) => /fixture/i.test(file))).toEqual([]);
    // The production bundle still reads the API.
    expect(filesWith(production, '/apis/metal.datumapis.com/v1alpha1').length).toBeGreaterThan(0);

    const fixtures = await bundle('fixtures', 'true');
    for (const text of FIXTURE_ONLY) expect(filesWith(fixtures, text).length, text).toBeGreaterThan(0);
  }, 240_000);

  it('fails a production build that has fixture mode on', async () => {
    await expect(bundle('production', 'true')).rejects.toThrow('VITE_FLEET_FIXTURES=true is set for a "production" build');
  }, 240_000);
});
