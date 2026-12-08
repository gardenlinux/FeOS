// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { cpSync, existsSync, writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// The build goes into the backend's tree, where internal/admin/ui embeds
// it (//go:embed all:dist). Only dist/.keep is committed there, so that
// the Go module builds without npm; emptyOutDir removes it with the rest,
// and keepPlaceholder writes it back.
const outDir = fileURLToPath(new URL('../internal/admin/ui/dist', import.meta.url));

function keepPlaceholder() {
  let dir = '';
  return {
    name: 'feos-admin-keep-placeholder',
    apply: 'build',
    configResolved(config) { dir = resolve(config.root, config.build.outDir); },
    closeBundle() { if (dir && existsSync(dir)) writeFileSync(join(dir, '.keep'), ''); },
  };
}

// copyDocs puts the architecture's pages (docs/architecture, their one
// source) into the build at /docs/, which the backend serves to everyone:
// they hold no secret. FEOS_ADMIN_DOCS names another directory.
function copyDocs() {
  let dir = '';
  const from = process.env.FEOS_ADMIN_DOCS || fileURLToPath(new URL('../docs/architecture', import.meta.url));
  return {
    name: 'feos-admin-docs',
    apply: 'build',
    configResolved(config) { dir = resolve(config.root, config.build.outDir); },
    closeBundle() {
      if (dir && existsSync(join(from, 'index.html'))) cpSync(from, join(dir, 'docs'), { recursive: true });
    },
  };
}

// The dev server (npm run dev) serves the UI on :5173 and passes the API
// and the sign-in through to a feos-admin on :8090.
const backend = 'http://127.0.0.1:8090';

export default defineConfig({
  plugins: [react(), keepPlaceholder(), copyDocs()],
  server: { proxy: { '/api': backend, '/auth': backend } },
  build: { outDir, emptyOutDir: true },
  test: { environment: 'node' },
});
