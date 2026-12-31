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
  // How far an item sticks out past each end of the section.
  const clipped = (item = warning) =>
    item.evaluate((el) => {
      const box = el.getBoundingClientRect();
      const bounds = el.closest(".kit-status-bar__section")!.getBoundingClientRect();
      return {
        start: Math.max(0, Math.round(bounds.left - box.left)),
        end: Math.max(0, Math.round(box.right - bounds.right)),
      };
    });

  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/");
  await expect(warning).toBeVisible();
  await expect.poll(() => clipped()).toEqual({ start: 0, end: 0 });

  // A phone cannot fit the sentence: it starts in view and the rest scrolls.
  await page.setViewportSize({ width: 390, height: 900 });
  await expect.poll(async () => (await clipped()).start).toBe(0);
  // Wheel input moves only a box the user can scroll; scrollTo moves any.
  await section.hover();
  await page.mouse.wheel(2000, 0);
  await expect.poll(async () => (await clipped()).end).toBe(0);

  // The progress text is whole, and scrolling brings all of it into view.
  const progress = page.getByText("Syncing sessions into rebuilt database:");
  await expect.poll(() => progress.evaluate((el) => el.scrollWidth - el.clientWidth)).toBe(0);
  await page.mouse.wheel(-(await clipped(progress)).start, 0);
  await expect.poll(() => clipped(progress)).toEqual({ start: 0, end: 0 });
});

test.describe("on a phone", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true });

  test("sync progress is readable from start to end", async ({ page }) => {
    const detail = "Syncing changed session paths while the search index updates";
    await page.route("**/api/v1/sync/status", (route) =>
      route.fulfill({
        json: {
          last_sync: "",
          progress: {
            phase: "syncing",
            detail,
            projects_total: 0,
            projects_done: 0,
            sessions_total: 12,
            sessions_done: 0,
            messages_indexed: 0,
          },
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

    const progress = page.getByText(`${detail}: 0% (0/12)`);
    await expect(progress).toBeVisible();
    await expect(page.getByText("v0.49.1-64-g3a7ba8d04d")).toBeVisible();
    // The text stays inside its group and the bar stays on screen.
    const outside = () =>
      progress.evaluate((el) => {
        const box = el.getBoundingClientRect();
        const section = el.closest(".kit-status-bar__section")!.getBoundingClientRect();
        const bar = el.closest(".kit-status-bar")!.getBoundingClientRect();
        return Math.max(
          section.left - box.left,
          box.right - section.right,
          bar.top - box.top,
          box.bottom - bar.bottom,
          bar.bottom - window.innerHeight,
          el.scrollWidth - el.clientWidth,
        );
      });
    await expect.poll(outside).toBeLessThanOrEqual(0.5);
  });
});
