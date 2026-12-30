import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';
import { defineConfig } from 'vitest/config';
import { sharedPackages } from '../shared/vite-shared-packages';

// Separate from vite.config.ts on purpose: the Module Federation plugin there
// targets a real build/dev server and has no useful role in a unit-test
// process, so tests get their own minimal Vite config (React + jsdom) rather
// than trying to make MF cooperate with vitest.
export default defineConfig({
  plugins: [sharedPackages(import.meta.dirname), tailwindcss(), react()],
  // The shared wording test renders the customer plugin's components too.
  // Without this dedupe, those components load the consumer plugin's own
  // React and datum-ui copies, and hooks fail with two Reacts.
  resolve: {
    dedupe: [
      'react',
      'react-dom',
      'react-router',
      '@datum-cloud/datum-ui',
      'lucide-react',
    ],
  },
  test: {
    environment: 'jsdom',
    setupFiles: ['./src/test/setup.ts'],
    globals: true,
  },
});
