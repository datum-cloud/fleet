import { federation } from '@module-federation/vite';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';
import { defineConfig, loadEnv } from 'vite';
import { assertFixtureMode } from './scripts/fixture-mode';
import { sharedPackages } from '../shared/vite-shared-packages';

// The host (staff-portal) loads this remote and provides react / react-dom /
// react-router / @tanstack/react-query and datum-ui subpaths as shared
// singletons. staff-portal runs react-router 8 (^8.3.1), which the local
// harness matches. The plugin lists the datum-ui subpaths it uses from the
// host below; the rest (data-table, page-title, …) are bundled into it.
//
// Assets are fetched server-side by staff-portal's asset proxy and served
// under /api/plugins/<slug>/…, so the browser never contacts this origin.
//
// Fixture data is only honoured in `--mode fixtures`; see scripts/fixture-mode.ts.
export default defineConfig(({ command, mode, isPreview }) => {
  const fixtures = assertFixtureMode({ command, mode, isPreview, flag: loadEnv(mode, process.cwd(), 'VITE_').VITE_FLEET_FIXTURES });
  return {
    define: { 'import.meta.env.VITE_FLEET_FIXTURES': JSON.stringify(fixtures ? 'true' : 'false') },
    server: {
      port: 7781,
      strictPort: true,
      cors: true,
    },
    preview: {
      port: 7781,
      strictPort: true,
      cors: true,
    },
    build: {
      target: 'esnext',
      minify: false,
    },
    plugins: [
      sharedPackages(import.meta.dirname),
      tailwindcss(),
      react(),
      federation({
        // MUST equal the manifest `name`; the host keys the remote by this id.
        name: 'metal.staff-portal.datumapis.com',
        filename: 'remoteEntry.js',
        manifest: true,
        // No portal reads a plugin's types: both load it at run time only. They would
        // also publish the fixture modules' declarations, since dist/ is served whole.
        dts: false,
        // Keys map 1:1 to the manifest's `exposedModules` keys / $codeRefs.
        exposes: {
          './CapacityList': './src/pages/capacity-list.tsx',
          './MachineList': './src/pages/machine-list.tsx',
          './MachineProfileList': './src/pages/machine-profile-list.tsx',
          './MachineOfferingList': './src/pages/machine-offering-list.tsx',
          './DeviceInventoryList': './src/pages/device-inventory-list.tsx',
          './InventoryCreatePage': './src/pages/inventory-create.tsx',
          './HardwareCatalog': './src/pages/hardware-catalog.tsx',
          './ProjectMachines': './src/pages/project-machines.tsx',
          './ProjectMachineDetail': './src/pages/project-machine-detail.tsx',
        },
        // requiredVersion:false everywhere: the host's copy always wins, so a
        // patch or major drift between host and plugin cannot fail the load.
        // react/jsx-runtime and react-dom/client are listed so MF does not
        // auto-share them with a strict version check (see compute ui/provider).
        shared: {
          react: { singleton: true, requiredVersion: false },
          'react/jsx-runtime': { singleton: true, requiredVersion: false },
          'react-dom': { singleton: true, requiredVersion: false },
          'react-dom/client': { singleton: true, requiredVersion: false },
          'react-router': { singleton: true, requiredVersion: false },
          '@tanstack/react-query': { singleton: true, requiredVersion: false },
          // The datum-ui subpaths the host shares.
          // date-time, hooks and tooltip are for ui/shared/ui (When, …).
          '@datum-cloud/datum-ui/badge': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/button': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/card': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/date-time': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/hooks': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/icons': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/skeleton': { singleton: true, requiredVersion: false },
          '@datum-cloud/datum-ui/tooltip': { singleton: true, requiredVersion: false },
        },
      }),
    ],
  };
});
