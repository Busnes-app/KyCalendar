import { defineConfig } from '@playwright/test';

// Where the machine's zone is UTC or hidden, the app asks whether the time is right (src/components/ZoneNotice.tsx).
// Abidjan has UTC's times and a name of its own.
const timezoneId = 'Africa/Abidjan';

export default defineConfig({
  testDir: './browser',
  testMatch: '*.spec.mjs',
  globalSetup: './browser/setup.mjs',
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: 0,
  timeout: 45000,
  use: { baseURL: 'http://127.0.0.1:5391', timezoneId, trace: 'retain-on-failure', screenshot: 'only-on-failure' },
  projects: ['light', 'dark'].flatMap(colorScheme => [390, 1280].map(width => ({
    name: `${colorScheme}-${width}`,
    use: { browserName: 'chromium', colorScheme, viewport: { width, height: 900 } },
  }))),
  webServer: {
    command: process.env.KY_BROWSER_BRAND === 'krotri' ? 'node browser/hosted-server.mjs' : 'node browser/server.mjs',
    url: 'http://127.0.0.1:5391',
    reuseExistingServer: false,
    gracefulShutdown: { signal: 'SIGTERM', timeout: 10000 },
  },
});
