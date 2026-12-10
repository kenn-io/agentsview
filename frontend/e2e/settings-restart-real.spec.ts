import { expect, test, type Route } from "@playwright/test";
import { withIsolatedDaemon } from "./helpers/isolated-daemon";
import { actAndWait } from "./helpers/settle";

// Other E2E workers share a server, so restart a separate isolated instance.
test("retries a lost restart request against the real daemon", async ({
  page,
  browserName,
}, testInfo) => {
  test.skip(browserName !== "chromium");
  test.setTimeout(180_000);
  await withIsolatedDaemon(page, async (base) => {
    const before = await (await page.request.get(`${base}/api/ping`)).json();
    const { auth_token: token } = await (await page.request.get(`${base}/api/v1/settings`)).json();
    expect(token).toBeTruthy();
    await page.goto(`${base}/settings`);
    await page
      .getByRole("navigation", { name: "Settings" })
      .getByRole("button", { name: /Remote access/ })
      .click();
    await actAndWait(
      page,
      (response) =>
        new URL(response.url()).pathname === "/api/v1/settings" &&
        response.request().method() === "PUT" &&
        response.ok(),
      () => page.getByRole("switch", { name: "Require auth token" }).click(),
    );
    // The switch changes immediately, but stays disabled until the save finishes.
    await expect(page.getByRole("switch", { name: "Require auth token" })).toBeEnabled();
    await expect(page.getByRole("switch", { name: "Require auth token" })).toBeChecked();
    expect((await page.request.get(`${base}/api/ping`)).status()).toBe(401);
    await page
      .getByRole("navigation", { name: "Settings" })
      .getByRole("button", { name: /Privacy & storage/ })
      .click();
    await expect(page).toHaveURL(/panel=tool-result-images/);
    await expect(page.getByRole("heading", { name: "Privacy & storage" })).toBeVisible();
    await page.getByRole("radio", { name: "Drop" }).click();
    await expect(page.getByRole("button", { name: "Restart now" })).toBeVisible();
    const abort = async (route: Route) => route.abort("failed");
    await page.route("**/api/v1/daemon/restart", abort);
    await page.getByRole("button", { name: "Restart now" }).click();
    await expect(page.getByRole("button", { name: "Check connection" })).toBeVisible({
      timeout: 35_000,
    });
    await expect(page.getByRole("button", { name: "Restart now" })).toBeVisible();
    const retry = await page.getByRole("button", { name: "Restart now" }).boundingBox();
    const check = await page.getByRole("button", { name: "Check connection" }).boundingBox();
    expect(retry).not.toBeNull();
    expect(check).not.toBeNull();
    expect(check!.y).toBe(retry!.y);
    expect(check!.x).toBeGreaterThan(retry!.x + retry!.width);
    await page.screenshot({ path: testInfo.outputPath("restart-retry.png") });
    await page.unroute("**/api/v1/daemon/restart", abort);
    const reloaded = page.waitForEvent("load", { timeout: 35_000 });
    await page.getByRole("button", { name: "Restart now" }).click();
    await reloaded;
    await expect(page.getByRole("heading", { name: "Privacy & storage" })).toBeVisible();
    await expect(page).toHaveURL(/panel=tool-result-images/);
    await expect(page.getByRole("radio", { name: "Drop" })).toHaveAttribute("aria-checked", "true");
    expect((await page.request.get(`${base}/api/ping`)).status()).toBe(401);
    const after = await (
      await page.request.get(`${base}/api/ping`, { headers: { Authorization: `Bearer ${token}` } })
    ).json();
    expect(after.instance_id).not.toBe(before.instance_id);
  });
});
