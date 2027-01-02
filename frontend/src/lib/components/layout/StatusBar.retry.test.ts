// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
// @ts-ignore
import StatusBar from "./StatusBar.svelte";
import { ApiError } from "../../api/runtime.js";
import { sync } from "../../stores/sync.svelte.js";

describe("StatusBar degraded backend retry", () => {
  beforeEach(() => {
    sync.backendDegraded = true;
    sync.backendDegradedMessage = "Session data unavailable. Click to retry.";
    sync.lastSync = "2026-04-08T05:00:00Z";
    sync.remoteUnreachable = false;
  });

  afterEach(() => {
    document.body.innerHTML = "";
    vi.restoreAllMocks();
    sync.backendDegraded = false;
    sync.backendDegradedMessage = null;
    sync.lastSync = null;
    sync.remoteUnreachable = false;
  });

  it("retries stats when sync-not-ready indicator is clicked", async () => {
    const loadStats = vi.spyOn(sync, "loadStats").mockResolvedValue(undefined);
    const component = mount(StatusBar, {
      target: document.body,
    });
    await tick();

    document.querySelector<HTMLButtonElement>(".backend-warn")?.click();

    expect(loadStats).toHaveBeenCalledOnce();

    unmount(component);
  });
});

describe("StatusBar failed status reads", () => {
  afterEach(() => {
    document.body.innerHTML = "";
    vi.restoreAllMocks();
    sync.lastSync = null;
  });

  it("reports a failed local status read and clears it after Retry succeeds", async () => {
    const { MetadataService, SyncService } = await import("../../api/generated/index");
    const status = vi
      .spyOn(SyncService, "getApiV1SyncStatus")
      .mockRejectedValueOnce(new TypeError("Failed to fetch"));
    vi.spyOn(MetadataService, "getApiV1Version").mockResolvedValue({
      version: "test",
      commit: "test",
    } as Awaited<ReturnType<typeof MetadataService.getApiV1Version>>);
    vi.spyOn(MetadataService, "getApiV1Stats").mockResolvedValue(
      {} as Awaited<ReturnType<typeof MetadataService.getApiV1Stats>>,
    );
    await sync.loadStatus();

    const component = mount(StatusBar, { target: document.body });
    await tick();
    const indicator = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "status unavailable",
    );
    expect(indicator?.title).toBe("Failed to fetch");

    status.mockResolvedValueOnce({ last_sync: "2026-04-08T05:00:00Z" } as Awaited<
      ReturnType<typeof SyncService.getApiV1SyncStatus>
    >);
    indicator!.click();
    await vi.waitFor(() => expect(document.body.textContent).not.toContain("status unavailable"));
    expect(sync.statusError).toBeNull();

    unmount(component);
  });

  it("keeps reporting a failed stats read after a status read succeeds", async () => {
    const { MetadataService, SyncService } = await import("../../api/generated/index");
    vi.spyOn(SyncService, "getApiV1SyncStatus").mockResolvedValue({
      last_sync: "2026-04-08T05:00:00Z",
    } as Awaited<ReturnType<typeof SyncService.getApiV1SyncStatus>>);
    vi.spyOn(MetadataService, "getApiV1Version").mockResolvedValue({
      version: "test",
      commit: "test",
    } as Awaited<ReturnType<typeof MetadataService.getApiV1Version>>);
    const stats = vi
      .spyOn(MetadataService, "getApiV1Stats")
      .mockRejectedValue(new TypeError("stats unavailable"));

    await sync.loadStats();
    await sync.loadStatus();
    expect(sync.statusError).toBe("stats unavailable");

    stats.mockResolvedValue({} as Awaited<ReturnType<typeof MetadataService.getApiV1Stats>>);
    await sync.retryStatus();
    expect(sync.statusError).toBeNull();
  });
});

describe("StatusBar unreachable remote server", () => {
  afterEach(() => {
    document.body.innerHTML = "";
    vi.restoreAllMocks();
    sync.remoteUnreachable = false;
  });

  it("rechecks the server on Retry", async () => {
    sync.remoteUnreachable = true;
    const retry = vi.spyOn(sync, "retryStatus").mockResolvedValue(undefined);
    const component = mount(StatusBar, { target: document.body });
    await tick();

    document.querySelector<HTMLButtonElement>(".remote-retry")!.click();

    expect(retry).toHaveBeenCalledOnce();
    unmount(component);
  });
});

describe("StatusBar while the daemon starts", () => {
  afterEach(() => {
    document.body.innerHTML = "";
    vi.restoreAllMocks();
    sync.lastSync = null;
  });

  it("names the startup step, then reloads the page's data once the daemon answers", async () => {
    const { MetadataService, SyncService } = await import("../../api/generated/index");
    const starting = new ApiError(
      503,
      "AgentsView is starting: Updating database indexes",
      "daemon_starting",
    );
    const status = vi.spyOn(SyncService, "getApiV1SyncStatus").mockRejectedValueOnce(starting);
    const stats = vi.spyOn(MetadataService, "getApiV1Stats").mockRejectedValueOnce(starting);
    vi.spyOn(MetadataService, "getApiV1Version").mockResolvedValue({
      version: "test",
      commit: "test",
    } as Awaited<ReturnType<typeof MetadataService.getApiV1Version>>);
    const reloaded = vi.fn();
    sync.onSyncComplete(reloaded);
    const component = mount(StatusBar, { target: document.body });

    await sync.loadStatus();
    await sync.loadStats();
    await tick();
    expect(document.body.textContent).toContain(
      "AgentsView is starting: Updating database indexes",
    );
    expect(document.body.textContent).not.toContain("Session data unavailable");
    expect(reloaded).not.toHaveBeenCalled();

    status.mockResolvedValueOnce({ last_sync: "" } as Awaited<
      ReturnType<typeof SyncService.getApiV1SyncStatus>
    >);
    stats.mockResolvedValueOnce({} as Awaited<ReturnType<typeof MetadataService.getApiV1Stats>>);
    await sync.loadStatus();
    await tick();
    expect(document.body.textContent).not.toContain("AgentsView is starting");
    expect(reloaded).toHaveBeenCalledOnce();

    unmount(component);
  });

  it("drops the step when the daemon exits mid-start, then reloads after the next start", async () => {
    const { MetadataService, SyncService } = await import("../../api/generated/index");
    const status = vi.spyOn(SyncService, "getApiV1SyncStatus");
    vi.spyOn(MetadataService, "getApiV1Stats").mockResolvedValue(
      {} as Awaited<ReturnType<typeof MetadataService.getApiV1Stats>>,
    );
    const version = vi.spyOn(MetadataService, "getApiV1Version");
    const answer = (name: string) =>
      version.mockResolvedValue({ version: name, commit: name } as Awaited<
        ReturnType<typeof MetadataService.getApiV1Version>
      >);
    answer("before");
    await sync.loadVersion();
    const reloaded = vi.fn();
    sync.onSyncComplete(reloaded);
    const component = mount(StatusBar, { target: document.body });

    status.mockRejectedValueOnce(
      new ApiError(503, "AgentsView is starting: Opening database", "daemon_starting"),
    );
    await sync.loadStatus();
    await tick();
    expect(document.body.textContent).toContain("AgentsView is starting: Opening database");

    status.mockRejectedValueOnce(new TypeError("Failed to fetch"));
    await sync.loadStatus();
    await tick();
    expect(document.body.textContent).not.toContain("AgentsView is starting");

    answer("after");
    status.mockResolvedValueOnce({ last_sync: "" } as Awaited<
      ReturnType<typeof SyncService.getApiV1SyncStatus>
    >);
    await sync.loadStatus();
    expect(reloaded).toHaveBeenCalledOnce();
    expect(sync.serverVersion?.version).toBe("after");

    unmount(component);
  });
});
