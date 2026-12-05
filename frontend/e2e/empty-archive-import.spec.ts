import { expect, test } from "@playwright/test";
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as net from "node:net";
import * as os from "node:os";
import * as path from "node:path";

test("imports a ChatGPT export into an empty archive", async ({ page }) => {
  test.setTimeout(180_000);
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "agentsview-import-e2e-"));
  let server: ChildProcess | undefined;
  try {
    let binary = process.env.E2E_PREBUILT_SERVER;
    if (!binary) {
      binary = path.join(dir, "agentsview");
      const build = spawnSync("go", ["build", "-tags", "fts5", "-o", binary, "./cmd/agentsview"], {
        cwd: path.resolve(".."),
        encoding: "utf8",
        timeout: 120_000,
      });
      expect(build.status, build.stderr).toBe(0);
    }
    const port = await new Promise<number>((resolve, reject) => {
      const listener = net.createServer();
      listener.on("error", reject);
      listener.listen(0, "127.0.0.1", () => {
        const address = listener.address();
        if (!address || typeof address === "string") return reject(new Error("no port"));
        listener.close(() => resolve(address.port));
      });
    });
    const base = `http://127.0.0.1:${port}`;
    server = spawn(
      binary,
      [
        "serve",
        "--host=127.0.0.1",
        `--port=${port}`,
        "--no-sync",
        "--no-browser",
        "--no-update-check",
        "--require-auth=false",
      ],
      {
        env: {
          PATH: process.env.PATH,
          HOME: dir,
          XDG_CONFIG_HOME: path.join(dir, "config"),
          XDG_CACHE_HOME: path.join(dir, "cache"),
          XDG_STATE_HOME: path.join(dir, "state"),
          AGENTSVIEW_DATA_DIR: path.join(dir, "data"),
          AGENTSVIEW_TELEMETRY_ENABLED: "0",
          AGENTSVIEW_MODE: "serve",
          AGENTSVIEW_REQUIRE_AUTH: "false",
        },
        stdio: "ignore",
      },
    );
    async function ready() {
      try {
        return (await page.request.get(`${base}/api/ping`)).ok();
      } catch {
        return false;
      }
    }
    await expect.poll(ready, { timeout: 30_000 }).toBe(true);
    await page.goto(base);
    await page.getByRole("button", { name: "Import ChatGPT export" }).click();
    const exportFile = path.resolve("e2e/fixtures/chatgpt-export.zip");
    await page.locator('input[type="file"]').setInputFiles(exportFile);
    await page.getByRole("button", { name: "Import", exact: true }).click();
    await page.getByRole("button", { name: "Done" }).click();
    await expect(page.getByText("A synthetic conversation")).toBeVisible();
  } finally {
    if (server && server.exitCode === null && server.signalCode === null) {
      const exited = new Promise<void>((resolve, reject) => {
        const timer = setTimeout(() => reject(new Error("server did not stop")), 10_000);
        server!.once("exit", () => {
          clearTimeout(timer);
          resolve();
        });
      });
      server.kill("SIGTERM");
      await exited;
    }
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
