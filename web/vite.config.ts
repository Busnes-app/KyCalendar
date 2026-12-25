/// <reference types="vitest/config" />
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';
import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { calendarWasm } from './calendar-wasm-build.ts';
import { hostedSRI } from './hosted-sri.ts';

// Only KY_BRAND=krotri (our private hosted build) selects Krotri; anything else is Ky (ky-ui
// README "Brand"). The choice is made once here: the alias swaps every import of ky-ui's
// brand.json and brand-build.json for the Krotri pair, so a build ships one profile only.
const profile = process.env.KY_BRAND === 'krotri' ? 'krotri' : 'ky';
const suffix = profile === 'krotri' ? '-krotri' : '';
// The page title and the install names come from the generated brand-build JSON at build,
// so a white-label sync (--brand-config) rebrands the static files too.
const brand = JSON.parse(readFileSync(new URL(`./src/ky-ui/brand-build${suffix}.json`, import.meta.url), 'utf8')).products.kycalendar;
const staticBrand = (): Plugin => ({
  name: 'ky-brand',
  transformIndexHtml: html => html.replace(/<title>[^<]*<\/title>/, `<title>${brand.title}</title>`),
  writeBundle({ dir = 'dist' }) {
    const path = join(dir, 'manifest.json');
    writeFileSync(path, JSON.stringify({ ...JSON.parse(readFileSync(path, 'utf8')), ...brand.manifest }, null, 2) + '\n');
  },
});

export default defineConfig({
  plugins: [react(), staticBrand(), calendarWasm(Boolean(suffix)), ...(suffix ? [hostedSRI()] : [])],
  define: { __KY_BRAND__: JSON.stringify(profile), __KY_HOSTED_WEB__: Boolean(suffix) },
  resolve: { alias: suffix ? [{ find: /^(.*\/ky-ui\/brand(?:-build)?)\.json$/, replacement: `$1${suffix}.json` }] : [] },
  server: {
    port: 5173,
    proxy: {
      '/api': 'http://localhost:8080',
      '/scim': 'http://localhost:8080',
      '/saml': 'http://localhost:8080',
    },
  },
  // The Krotri build is the hosted binary's web app (embed_hosted.go); `npm run build` makes both.
  build: {
    outDir: suffix ? 'hosted/dist' : 'dist',
    emptyOutDir: true,
    // SRI covers one hosted entry, including the calendar UI and Go runtime.
    ...(suffix ? { chunkSizeWarningLimit: 1000, rolldownOptions: { output: { codeSplitting: false } } } : {}),
  },
  test: {
    include: ['src/**/*.test.{ts,tsx}'],
    environment: 'jsdom',
    setupFiles: ['src/test-setup.ts'],
  },
});
