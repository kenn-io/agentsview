import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: './tests',
  timeout: 60_000,
  retries: 0,
  // Every capture runs at once, each in its own tab of one shared browser.
  // Tests tagged @serial change server state and run alone after the rest.
  globalSetup: './global-setup.ts',
  fullyParallel: true,
  workers: Number(process.env.SCREENSHOT_WORKERS) || 16,
  outputDir: '/result/playwright-results',
  use: {
    baseURL: 'http://127.0.0.1:8090',
    viewport: { width: 1440, height: 900 },
    colorScheme: 'dark',
    locale: 'en-US',
    deviceScaleFactor: 1,
    reducedMotion: 'reduce',
    timezoneId: process.env.SCREENSHOT_TIMEZONE,
    // Workers start after global setup, which publishes the shared browser.
    connectOptions: process.env.SCREENSHOT_BROWSER
      ? { wsEndpoint: process.env.SCREENSHOT_BROWSER }
      : undefined,
  },
  projects: [
    {
      name: 'screenshots',
      grepInvert: /@serial/,
      use: { browserName: 'chromium' },
    },
    {
      name: 'serial',
      grep: /@serial/,
      dependencies: ['screenshots'],
      use: { browserName: 'chromium' },
    },
  ],
});
