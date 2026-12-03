import { expect, test } from "@playwright/test";

test("a remote sync failure fits a phone-width status bar", async ({ page }) => {
  const reason = "HTTP remote sync failed: collector and remote daemon are incompatible";
  await page.setViewportSize({ width: 390, height: 900 });
  await page.route("**/api/v1/sync/status", (route) =>
    route.fulfill({
      json: {
        last_sync: new Date(Date.now() - 180_000).toISOString(),
        remote_hosts: [{ host: "laptop", last_error: reason, last_sync: "" }],
        stats: { total_sessions: 0, synced: 0, skipped: 0, failed: 0 },
        sync_pending: false,
        archive_stale: false,
        upgrade_pending: false,
        writes_paused: false,
        startup_pending: false,
      },
    }),
  );
  await page.route("**/api/v1/version", (route) =>
    route.fulfill({
      json: {
        version: "v0.49.1-64-g3a7ba8d04d",
        commit: "3a7ba8d04d",
        build_date: "",
        api_version: 40,
        data_version: 202,
        insight_generation_available: false,
        session_stats_available: false,
        friction_available: false,
        friction_build_allowed: false,
        kata_available: false,
      },
    }),
  );
  await page.goto("/");

  const trigger = page.locator(".remote-sync-trigger");
  await expect(trigger.locator(".sep")).toBeVisible();
  const overflow = await page
    .locator(".kit-status-bar__section--right")
    .evaluate((el) => el.scrollWidth - el.clientWidth);
  expect(overflow).toBeLessThanOrEqual(0);
});
