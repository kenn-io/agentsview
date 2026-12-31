import { defineConfig } from "@playwright/test";
import { AUTH_SERVER_TOKEN, authServerPort } from "./e2e/helpers/auth-server";

const isCI = process.env.CI === "true";
const isSelfHostedCI = isCI && process.env.RUNNER_ENVIRONMENT === "self-hosted";

function parseE2EPort(raw: string | undefined): number {
  if (raw === undefined || raw === "") {
    return 8090;
  }
  if (!/^[0-9]+$/.test(raw)) {
    throw new Error(
      `AGENTSVIEW_E2E_PORT must be an integer from 1 to 65535 (got ${JSON.stringify(raw)})`,
    );
  }
  const port = Number(raw);
  if (!Number.isSafeInteger(port) || port < 1 || port > 65535) {
    throw new Error(
      `AGENTSVIEW_E2E_PORT must be an integer from 1 to 65535 (got ${JSON.stringify(raw)})`,
    );
  }
  return port;
}

const e2ePort = parseE2EPort(process.env.AGENTSVIEW_E2E_PORT);

export default defineConfig({
  testDir: "e2e",
  timeout: isCI ? 45_000 : 20_000,
  expect: { timeout: isCI ? 15_000 : 5_000 },
  // The managed runner exposes more host CPUs than its pod can use, so keep
  // its worker count bounded. GitHub-hosted runners should retain Playwright's
  // adaptive default rather than overcommitting a smaller VM.
  workers: isSelfHostedCI ? 4 : undefined,
  // GitHub-hosted runners intermittently freeze the whole VM for up to a
  // minute (observed as goto timeouts on embedded static assets with both
  // workers idle and no server logs), which no per-test wait can absorb.
  // Retries keep those one-offs from failing the job while deterministic
  // failures still fail after every attempt; retried passes are reported
  // as "flaky" so they stay visible.
  retries: isCI ? 2 : 0,
  // CI keeps Playwright's default dot output and also writes a JSON report
  // for the CI flake monitor. Each CI step names its own report file with
  // PLAYWRIGHT_JSON_OUTPUT_FILE, which takes precedence over outputFile.
  reporter: isCI ? [["dot"], ["json", { outputFile: "test-results/playwright/e2e.json" }]] : "list",
  use: {
    baseURL: `http://127.0.0.1:${e2ePort}`,
    headless: true,
    // Wide enough that the kit-ui TopBar renders its expanded tab row (at
    // Playwright's 1280px default the eight tabs collapse into the nav
    // SelectDropdown), so navigation specs can drive the tabs directly.
    viewport: { width: 1600, height: 900 },
  },
  projects: [
    {
      name: "chromium",
      use: { browserName: "chromium" },
    },
    {
      name: "webkit",
      use: { browserName: "webkit" },
    },
  ],
  webServer: {
    command: "bash ../scripts/e2e-server.sh",
    env: {
      AGENTSVIEW_E2E_AUTH_PORT: String(authServerPort(e2ePort)),
      AGENTSVIEW_E2E_AUTH_TOKEN: AUTH_SERVER_TOKEN,
    },
    port: e2ePort,
    reuseExistingServer: false,
    timeout: 30_000,
    // Without this Playwright sends SIGKILL, so the script never removes its
    // temporary data dir.
    gracefulShutdown: { signal: "SIGTERM", timeout: 10_000 },
  },
});
