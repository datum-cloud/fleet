import { federation } from '@module-federation/vite';
import react from '@vitejs/plugin-react';
import { defineConfig, loadEnv } from 'vite';
import { assertFixtureMode } from './scripts/fixture-mode';
import { sharedPackages } from '../shared/vite-shared-packages';

// The host (cloud-portal) loads this remote via @module-federation/runtime and
// provides react / react-dom / react-router / @tanstack/react-query and the
// datum-ui subpaths as shared singletons, so the plugin renders with the
// host's exact React, router, and query client.
//
// Assets are fetched server-side by the portal's asset proxy and served under
// /api/plugins/<slug>/…, so plain http://localhost during dev is fine and the
// browser never contacts this origin directly.
//
// Fixture data is only honoured in `--mode fixtures`; see scripts/fixture-mode.ts.
export default defineConfig(({ command, mode, isPreview }) => {
  const fixtures = assertFixtureMode({ command, mode, isPreview, flag: loadEnv(mode, process.cwd(), 'VITE_').VITE_FLEET_FIXTURES });
  return {
    define: { 'import.meta.env.VITE_FLEET_FIXTURES': JSON.stringify(fixtures ? 'true' : 'false') },
    server: {
      port: 7780,
      strictPort: true,
      cors: true,
    },
    preview: {
      port: 7780,
      strictPort: true,
      cors: true,
    },
    build: {
      target: 'esnext',
      minify: false,
    },
    plugins: [
      sharedPackages(import.meta.dirname),
      react(),
      federation({
        // MUST equal the manifest `name`; the host keys the remote by this id.
        name: 'metal.datumapis.com',
        filename: 'remoteEntry.js',
        manifest: true,
      // No portal reads a plugin's types: both load it at run time only. They would
      // also publish the fixture modules' declarations, since dist/ is served whole.
      dts: false,
        // Keys map 1:1 to the manifest's `exposedModules` keys / $codeRefs.
        exposes: {
          './MachineList': './src/pages/machine-list.tsx',
          './MachineDetail': './src/pages/machine-detail.tsx',
        },
        // requiredVersion:false everywhere: the host's copy always wins, so a
        // host major bump cannot reject the plugin.
        shared: {
          react: { singleton: true, requiredVersion: false },
          'react-dom': { singleton: true, requiredVersion: false },
          'react-router': { singleton: true, requiredVersion: false },
          '@tanstack/react-query': { singleton: true, requiredVersion: false },
          // Only subpaths this plugin imports that the host shares
          // (cloud-portal's federation-host.ts DATUM_UI_SHARED).
          '@datum-cloud/datum-ui/badge': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/breadcrumb': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/button': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/card': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/data-table': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/date-time': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/dialog': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/dropdown': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/empty-content': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/hooks': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/icons': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/input': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/label': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/page-title': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/skeleton': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/toast': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/tooltip': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/typography': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/utils': { singleton: true, requiredVersion: false },
          // The host shares the Activity feed lazily (DATUM_UI_SHARED_LAZY): it
          // loads the first time a plugin imports it, and is still the host's copy.
          '@datum-cloud/datum-ui/activity': { singleton: true, requiredVersion: false },
        },
      }),
    ],
  };
});
