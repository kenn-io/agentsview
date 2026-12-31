import { expect, type Page } from "@playwright/test";
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as net from "node:net";
import * as os from "node:os";
import * as path from "node:path";

// Each caller needs a separate archive and server; other E2E workers share the default server.
export async function withIsolatedDaemon(page: Page, run: (base: string) => Promise<void>) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "agentsview-isolated-e2e-"));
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
          USERPROFILE: dir,
          XDG_CONFIG_HOME: path.join(dir, "config"),
          XDG_CACHE_HOME: path.join(dir, "cache"),
          XDG_STATE_HOME: path.join(dir, "state"),
          AGENTSVIEW_DATA_DIR: path.join(dir, "data"),
          AGENTSVIEW_TELEMETRY_ENABLED: "0",
          KENN_NO_PROMO: "1",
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
    await run(base);
  } finally {
    try {
      if (server && server.exitCode === null && server.signalCode === null) {
        const exited = new Promise<void>((resolve) => server!.once("exit", () => resolve()));
        server.kill("SIGTERM");
        let timer: NodeJS.Timeout | undefined;
        const stopped = await Promise.race([
          exited.then(() => true),
          new Promise<boolean>((resolve) => {
            timer = setTimeout(() => resolve(false), 10_000);
          }),
        ]);
        clearTimeout(timer);
        // Soft, so a test failure that came first is still the one reported.
        expect.soft(stopped, "server did not stop within 10s of SIGTERM").toBe(true);
        if (!stopped) {
          // Wait for the kill to finish so the server's files are closed before rmSync.
          server.kill("SIGKILL");
          await exited;
        }
      }
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  }
}
