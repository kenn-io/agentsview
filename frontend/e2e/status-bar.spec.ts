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
  await page.route("**/api/v1/version", async (route) => {
    const response = await route.fetch();
    await route.fulfill({
      response,
      json: {
        ...((await response.json()) as Record<string, unknown>),
        version: "v0.49.1-64-g3a7ba8d04d",
      },
    });
  });
  await page.goto("/");

  const trigger = page.locator(".remote-sync-trigger");
  await expect(trigger.locator(".sep")).toBeVisible();
  const overflow = await page
    .locator(".kit-status-bar__section--right")
    .evaluate((el) => el.scrollWidth - el.clientWidth);
  expect(overflow).toBeLessThanOrEqual(0);
});

test("the rebuilding warning reads from its start", async ({ page }) => {
  await page.route("**/api/v1/sync/status", (route) =>
    route.fulfill({
      json: {
        last_sync: "",
        progress: {
          phase: "syncing",
          detail: "Syncing sessions into rebuilt database",
          resync: true,
          projects_total: 1,
          projects_done: 0,
          sessions_total: 3001,
          sessions_done: 99,
          messages_indexed: 0,
        },
        sync_pending: false,
        archive_stale: true,
        upgrade_pending: false,
        writes_paused: false,
        startup_pending: false,
      },
    }),
  );
  const section = page.locator(".kit-status-bar__section--right");
  const warning = page.locator(".archive-warn");
  // How far the warning sticks out past each end of its section.
  const clipped = () =>
    warning.evaluate((el) => {
      const box = el.getBoundingClientRect();
      const bounds = el.parentElement!.getBoundingClientRect();
      return {
        start: Math.max(0, Math.round(bounds.left - box.left)),
        end: Math.max(0, Math.round(box.right - bounds.right)),
      };
    });

  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/");
  await expect(warning).toBeVisible();
  await expect.poll(clipped).toEqual({ start: 0, end: 0 });

  // A phone cannot fit the sentence: it starts in view and the rest scrolls.
  await page.setViewportSize({ width: 390, height: 900 });
  await expect.poll(async () => (await clipped()).start).toBe(0);
  await section.evaluate((el) => el.scrollTo({ left: el.scrollWidth }));
  await expect.poll(async () => (await clipped()).end).toBe(0);
});
