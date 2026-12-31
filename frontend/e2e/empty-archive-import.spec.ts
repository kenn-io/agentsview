import { expect, test } from "@playwright/test";
import * as path from "node:path";
import { withIsolatedDaemon } from "./helpers/isolated-daemon";

test("imports a ChatGPT export into an empty archive", async ({ page, browserName }) => {
  test.skip(browserName !== "chromium");
  test.setTimeout(180_000);
  await withIsolatedDaemon(page, async (base) => {
    await page.goto(base);
    await page.getByRole("button", { name: "Import a ChatGPT export" }).click();
    const exportFile = path.resolve("e2e/fixtures/chatgpt-export.zip");
    await page.locator('input[type="file"]').setInputFiles(exportFile);
    await page.getByRole("button", { name: "Import", exact: true }).click();
    await page.getByRole("button", { name: "Done" }).click();
    await expect(page.getByText("A synthetic conversation")).toBeVisible();
  });
});
