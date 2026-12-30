// Lets the React components in ui/shared import packages. Each plugin has its
// own node_modules and ui/shared has none, so a bare import from here would
// resolve nowhere. This Vite plugin resolves it as if a file in the plugin's
// root imported it, and so through the plugin's other resolvers: the module
// federation plugin then sees the same specifier it sees from src/, and a
// package the host shares stays the host's copy.
//
// Type checking needs the same: each plugin's tsconfig.json maps the packages
// ui/shared may import (react, lucide-react and a few datum-ui subpaths) to its
// own node_modules. Importing any other package from ui/shared fails tsc.

import { dirname, join, sep } from 'node:path';
import { fileURLToPath } from 'node:url';

const SHARED = dirname(fileURLToPath(import.meta.url)) + sep;

interface ResolveContext {
  resolve(source: string, importer: string, options: Record<string, unknown>): Promise<{ id: string } | null>;
}

/** The Vite plugin for a plugin whose package root is `root`. */
export function sharedPackages(root: string) {
  const importer = join(root, 'package.json');
  return {
    name: 'fleet-shared-packages',
    enforce: 'pre' as const,
    resolveId(this: ResolveContext, source: string, from: string | undefined, options: Record<string, unknown>) {
      if (!from?.startsWith(SHARED) || /^[./\0]|^node:|^virtual:/.test(source)) return null;
      return this.resolve(source, importer, { ...options, skipSelf: true });
    },
  };
}
