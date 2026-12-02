import { expect, test, type Page } from "@playwright/test";

const previewPayload = {
  sessions: 3,
  changed: 3,
  payloads: 5,
  stored_bytes: 8192,
  decoded_bytes: 4096,
  projects: [
    {
      project: "my-project",
      sessions: 2,
      changed: 2,
      payloads: 4,
      stored_bytes: 6144,
      decoded_bytes: 3072,
    },
    {
      project: "other-project",
      sessions: 1,
      changed: 1,
      payloads: 1,
      stored_bytes: 2048,
      decoded_bytes: 1024,
    },
  ],
};

const applyPayload = {
  sessions: 3,
  changed: 3,
  payloads: 5,
  stored_bytes: 8192,
  decoded_bytes: 4096,
  projects: previewPayload.projects,
};

async function mockStripImageRoutes(page: Page) {
  await page.route("**/api/v1/data/strip-images/preview", async (route) => {
    await route.fulfill({ json: previewPayload });
  });
  await page.route("**/api/v1/data/strip-images", async (route) => {
    const body = route.request().postDataJSON() as { confirmed?: boolean };
    if (body?.confirmed === true) {
      await route.fulfill({ json: applyPayload });
    } else {
      await route.fulfill({
        status: 400,
        json: { title: "Bad Request", detail: "confirmed must be true" },
      });
    }
  });
}

async function mockMoveAndCompactRoutes(page: Page) {
  const calls = { move: [] as unknown[], compact: 0 };
  await page.route("**/api/v1/data/migrate-images/preview", async (route) => {
    await route.fulfill({ json: previewPayload });
  });
  await page.route("**/api/v1/data/migrate-images", async (route) => {
    calls.move.push(route.request().postDataJSON());
    await route.fulfill({ json: applyPayload });
  });
  await page.route("**/api/v1/data/compact", async (route) => {
    calls.compact++;
    await route.fulfill({ json: { reclaimed_bytes: 5 * 1024 * 1024 } });
  });
  return calls;
}

async function chooseMove(page: Page) {
  await page.getByRole("radio", { name: "Move to files", exact: true }).click();
}

async function openSettingsToolImages(page: Page) {
  await page.goto("/settings");
  // Wait for settings to load
  await expect(page.locator(".settings-loading")).toHaveCount(0, { timeout: 10_000 });
  // Click the Tool-result images category
  const nav = page.getByRole("navigation", { name: "Settings" });
  await nav.locator("button", { hasText: "Tool-result images" }).click();
  await expect(page.getByRole("heading", { name: "Tool-result images" })).toBeVisible();
}

test.describe("Settings: Tool-result images", () => {
  test("preview shows counts after clicking Preview", async ({ page }) => {
    await mockStripImageRoutes(page);
    await openSettingsToolImages(page);
    await expect(page.getByRole("radio", { name: "Remove", exact: true })).toBeChecked();
    await expect(page.getByRole("radio", { name: "Move to files", exact: true })).not.toBeChecked();

    const previewBtn = page.getByRole("button", { name: "Preview" });
    await previewBtn.click();

    await expect(page.getByText("5 image payloads", { exact: true })).toBeVisible();
    await expect(page.getByText("my-project")).toBeVisible();
  });

  test("cancel in confirm dialog goes back to previewed", async ({ page }) => {
    await mockStripImageRoutes(page);
    await openSettingsToolImages(page);

    await page.getByRole("button", { name: "Preview" }).click();
    await expect(page.getByText("my-project")).toBeVisible();

    await page.getByRole("button", { name: "Remove image payloads" }).click();
    await expect(page.getByText("Remove stored image payloads?")).toBeVisible();

    await page.getByRole("button", { name: "Cancel" }).click();
    await expect(page.getByText("Remove stored image payloads?")).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Remove image payloads" })).toBeVisible();
  });

  test("confirm sends confirmed:true and shows completion", async ({ page }) => {
    let confirmedValue: boolean | undefined;
    await page.route("**/api/v1/data/strip-images/preview", async (route) => {
      await route.fulfill({ json: previewPayload });
    });
    await page.route("**/api/v1/data/strip-images", async (route) => {
      const body = route.request().postDataJSON() as { confirmed?: boolean };
      confirmedValue = body?.confirmed;
      await route.fulfill({ json: applyPayload });
    });

    await openSettingsToolImages(page);
    await page.getByRole("button", { name: "Preview" }).click();
    await expect(page.getByText("my-project")).toBeVisible();

    await page.getByRole("button", { name: "Remove image payloads" }).click();
    await expect(page.getByText("Remove stored image payloads?")).toBeVisible();

    await page.getByRole("button", { name: "Remove", exact: true }).click();
    await expect(page.getByText("Image removal completed.")).toBeVisible();

    expect(confirmedValue).toBe(true);
  });

  test("move images, then compact the archive, with no terminal command", async ({ page }) => {
    const calls = await mockMoveAndCompactRoutes(page);
    await openSettingsToolImages(page);
    await expect(page.getByText("agentsview db")).toHaveCount(0);
    await chooseMove(page);

    await page.getByRole("button", { name: "Preview" }).click();
    await expect(page.getByText("5 image payloads", { exact: true })).toBeVisible();

    await page.getByRole("button", { name: "Move images" }).click();
    await expect(page.getByText("Moved 3 sessions")).toBeVisible();
    await expect(page.getByRole("dialog")).toHaveCount(0);
    expect(calls.move).toEqual([{ project: "", before: "", confirmed: true }]);

    await page.getByRole("button", { name: "Compact archive" }).click();
    await expect(page.getByRole("status").filter({ hasText: "Reclaimed 5 MB." })).toBeVisible();
    await expect(page.getByText("Moved 3 sessions")).toBeVisible();
    expect(calls.compact).toBe(1);
  });

  test("screenshots at 1280, 768, and 400 widths show no overflow", async ({ page }, testInfo) => {
    await mockMoveAndCompactRoutes(page);
    await openSettingsToolImages(page);
    await chooseMove(page);
    await page.getByRole("button", { name: "Preview" }).click();
    await expect(page.getByText("my-project")).toBeVisible();
    await page.getByRole("button", { name: "Compact archive" }).click();
    await expect(page.getByText("Reclaimed 5 MB.")).toBeVisible();

    for (const width of [1280, 768, 400]) {
      await page.setViewportSize({ width, height: 800 });
      await page.waitForTimeout(100);

      const noOverflow = await page.evaluate(
        () => document.documentElement.scrollWidth <= window.innerWidth,
      );
      expect(noOverflow, `overflow at width=${width}`).toBe(true);

      if (width === 400) {
        const fit = await page.evaluate(() => {
          const box = (sel: string) => document.querySelector(sel)!.getBoundingClientRect();
          const panel = box(".tool-image-cleanup");
          const grid = box(".status-grid");
          return {
            panelRight: panel.right,
            valueOffset: box(".status-grid .row-value").left - grid.left,
            gridWidth: grid.width,
            tableRight: box(".table-scroll").right,
            compactRight: box(".compact-row").right,
          };
        });
        // Summary values follow their short labels, not a 222px column.
        expect(fit.valueOffset).toBeLessThan(fit.gridWidth / 2);
        // The table scrolls inside its own box; the Compact row stays in.
        expect(fit.tableRight).toBeLessThanOrEqual(fit.panelRight + 0.5);
        expect(fit.compactRight).toBeLessThanOrEqual(fit.panelRight + 0.5);
      }

      // The settings panel scrolls on its own; bring the Compact row and
      // its result into the frame.
      await page.getByText("Reclaimed 5 MB.").scrollIntoViewIfNeeded();
      await page.screenshot({
        path: testInfo.outputPath(`settings-image-cleanup-${width}.png`),
      });
    }
  });
});
