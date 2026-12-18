import { chromium } from '@playwright/test';

// Start one browser that every worker connects to, so all captures run as
// tabs of the same Chrome instead of one Chrome per worker.
export default async function globalSetup() {
  // Partial rasterization can produce different edge pixels after identical loads.
  const server = await chromium.launchServer({ args: ['--disable-partial-raster'] });
  process.env.SCREENSHOT_BROWSER = server.wsEndpoint();
  return async () => {
    await server.close();
  };
}
