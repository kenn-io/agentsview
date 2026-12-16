import { createRequire } from "node:module";
import { mkdir } from "node:fs/promises";

const require = createRequire(new URL("../frontend/package.json", import.meta.url));
const { chromium, expect } = require("@playwright/test");
const [baseURL, shots] = process.argv.slice(2);
if (!baseURL || !shots) throw new Error("Usage: node regress/codex-desktop-opener.mjs <base-url> <shots-dir>");
await mkdir(shots, { recursive: true });
const browser = await chromium.launch({ headless: true });
try {
  for (const state of ["missing", "installed", "failed"]) {
    const page = await browser.newPage({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: 2, colorScheme: "dark" });
    const id = "codex:019a0000-0000-7000-8000-000000000001";
    const session = { id, project: "project", machine: "local", agent: "codex", first_message: "Example session", started_at: "2026-01-01T00:00:00Z", ended_at: "2026-01-01T00:00:00Z", created_at: "2026-01-01T00:00:00Z", message_count: 1, user_message_count: 1, file_path: "/tmp/session.json" };
    await page.route("**/api/v1/openers", (route) => state === "failed" ? route.abort() : route.fulfill({ json: { openers: [
      { id: "finder", name: "Finder", kind: "files", bin: "open" },
      { id: "vscode", name: "VS Code", kind: "editor", bin: "code" },
      { id: "terminal", name: "Terminal", kind: "terminal", bin: "open" },
      ...(state === "installed" ? [{ id: "codex-desktop", name: "Codex Desktop", kind: "action", bin: "/Applications/Codex.app" }] : []),
    ] } }));
    await page.route("**/api/v1/sessions/**", async (route) => {
      const path = new URL(route.request().url()).pathname;
      if (path.endsWith("/messages")) return route.fulfill({ json: { messages: [], total: 0 } });
      if (path.endsWith("/directory")) return route.fulfill({ json: { path: "" } });
      if (decodeURIComponent(path).endsWith(id)) return route.fulfill({ json: session });
      return route.fallback();
    });
    const openersRequest = page.waitForRequest("**/api/v1/openers");
    await page.goto(`${baseURL}/sessions/${encodeURIComponent(id)}`);
    await (await openersRequest).response().catch(() => null);
    await page.locator(".resume-btn").click();
    const menu = page.locator(".open-menu");
    await expect(menu).toBeVisible();
    const link = menu.getByTestId("codex-desktop-link");
    if (state !== "installed") {
      if (state === "missing") await page.screenshot({ path: `${shots}/menu.png` });
      await expect(link).toHaveCount(0);
      await expect(menu.getByRole("button", { name: "Copy command", exact: true })).toBeVisible();
    } else {
      await expect(link).toHaveAttribute("href", "codex://threads/019a0000-0000-7000-8000-000000000001");
    }
    await page.close();
  }
} finally {
  await browser.close();
}
