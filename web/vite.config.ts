/// <reference types="vitest/config" />
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';
import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import brandBuild from './src/ky-ui/brand-build.json' with { type: 'json' };

// The page title and the install names come from ky-ui's generated brand-build.json at build,
// so a white-label sync (--brand-config) rebrands the static files too.
const brand = brandBuild.products.kycalendar;
const staticBrand = (): Plugin => ({
  name: 'ky-brand',
  transformIndexHtml: html => html.replace(/<title>[^<]*<\/title>/, `<title>${brand.title}</title>`),
  writeBundle({ dir = 'dist' }) {
    const path = join(dir, 'manifest.json');
    writeFileSync(path, JSON.stringify({ ...JSON.parse(readFileSync(path, 'utf8')), ...brand.manifest }, null, 2) + '\n');
  },
});

export default defineConfig({
  plugins: [react(), staticBrand()],
  server: {
    port: 5173,
    proxy: {
      '/api': 'http://localhost:8080',
      '/scim': 'http://localhost:8080',
      '/saml': 'http://localhost:8080',
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
  },
  test: {
    include: ['src/**/*.test.{ts,tsx}'],
    environment: 'jsdom',
    setupFiles: ['src/test-setup.ts'],
  },
});
