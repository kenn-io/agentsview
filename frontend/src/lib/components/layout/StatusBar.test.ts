// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
// @ts-ignore
import StatusBar from "./StatusBar.svelte";
import { sync } from "../../stores/sync.svelte.js";
import { formatTimestamp } from "../../utils/format.js";
import { ApiError, setServerUrl } from "../../api/runtime.js";

const { getCodexCloudStatus } = vi.hoisted(() => ({
  getCodexCloudStatus: vi.fn(),
}));

vi.mock("../../api/generated/index", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../api/generated/index")>()),
  CodexCloudService: { getApiV1CodexCloudStatus: getCodexCloudStatus },
}));

describe("StatusBar", () => {
  beforeEach(() => {
    getCodexCloudStatus.mockReset().mockResolvedValue([]);
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-04-08T05:00:00Z"));
    sync.remoteHosts = [];
    sync.archiveStale = false;
    sync.syncPending = false;
    sync.upgradePending = false;
    sync.writesPaused = false;
    sync.syncing = false;
    sync.progress = null;
    sync.lastSync = "2026-04-08T05:00:00Z";
    sync.stats = null;
    sync.serverVersion = null;
    sync.versionMismatch = false;
    sync.remoteUnreachable = false;
    sync.backendDegraded = false;
    sync.backendDegradedMessage = null;
  });

  afterEach(() => {
    document.body.innerHTML = "";
    vi.useRealTimers();
    sync.lastSync = null;
    sync.stats = null;
    sync.serverVersion = null;
    sync.versionMismatch = false;
    sync.remoteUnreachable = false;
    sync.backendDegraded = false;
    sync.backendDegradedMessage = null;
    sync.progress = null;
    sync.syncing = false;
    sync.archiveStale = false;
    sync.syncPending = false;
    sync.upgradePending = false;
    sync.writesPaused = false;
    sync.lastSyncError = null;
  });

  it("shows remote failures alongside local errors and clears them on recovery", async () => {
    sync.lastSyncError = "local failure";
    sync.remoteHosts = [
      { host: "alpha", last_error: "incompatible", last_sync: "2026-04-06T05:00:00Z" },
      { host: "beta", last_error: "timeout", last_sync: "" },
      { host: "gamma", last_error: "", last_sync: "2026-04-08T04:59:00Z" },
    ];
    const component = mount(StatusBar, { target: document.body });
    await tick();
    expect(document.querySelector('.sync-error[role="alert"]')?.textContent?.trim()).toBe(
      "Sync failed",
    );
    const lines = [...document.querySelectorAll(".remote-sync-error")];
    expect(lines.map((line) => line.textContent)).toEqual([
      "alpha: incompatible, last synced 2d ago",
      "beta: timeout, never synced",
    ]);
    // A clipped line opens in full on a tap or Enter and stays open.
    const trigger = lines[0]!.closest<HTMLButtonElement>("button");
    trigger!.click();
    await tick();
    expect(trigger!.getAttribute("aria-expanded")).toBe("true");
    expect(
      document.getElementById(trigger!.getAttribute("aria-controls")!)?.textContent?.trim(),
    ).toBe("alpha: incompatible, last synced 2d ago");
    // Opening another failure from the keyboard closes this one.
    const other = lines[1]!.closest<HTMLButtonElement>("button")!;
    other.click();
    await tick();
    expect(
      [...document.querySelectorAll(".remote-sync-detail")].map((panel) =>
        panel.textContent?.trim(),
      ),
    ).toEqual(["beta: timeout, never synced"]);
    expect(trigger!.getAttribute("aria-expanded")).toBe("false");
    trigger!.click();
    await tick();
    sync.remoteHosts = [{ host: "gamma", last_error: "", last_sync: "2026-04-08T04:59:00Z" }];
    await tick();
    expect(document.querySelector(".remote-sync-error")).toBeNull();
    sync.remoteHosts = [{ host: "alpha", last_error: "again", last_sync: "" }];
    await tick();
    expect(document.querySelector(".remote-sync-detail")).toBeNull();
    await unmount(component);
  });

  it("pauses Codex Cloud polling while hidden and resumes when visible", async () => {
    const visibility = vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    const component = mount(StatusBar, { target: document.body });
    try {
      await tick();
      await vi.advanceTimersByTimeAsync(20 * 60 * 1000);
      expect(getCodexCloudStatus).not.toHaveBeenCalled();
      visibility.mockReturnValue(false);
      await vi.advanceTimersByTimeAsync(10_000);
      expect(getCodexCloudStatus).toHaveBeenCalledOnce();
    } finally {
      visibility.mockRestore();
      await unmount(component);
    }
  });

  it("shows catch-up guidance until the archive is current", async () => {
    sync.syncPending = true;
    const component = mount(StatusBar, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("Some session results may be out of date.");
    expect(document.body.textContent).not.toContain("Changes are paused");
    expect(document.querySelector(".archive-rebuild")).toBeNull();
    sync.syncPending = false;
    await tick();
    expect(document.body.textContent).not.toContain("Some session results may be out of date.");
    await unmount(component);
  });

  it("keeps upgrade freshness separate from the writer pause", async () => {
    sync.upgradePending = true;
    sync.writesPaused = true;
    const component = mount(StatusBar, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain(
      "Some session results may be out of date after a parser upgrade.",
    );
    expect(document.body.textContent).toContain("Archive changes are paused.");

    sync.writesPaused = false;
    await tick();
    expect(document.body.textContent).toContain(
      "Some session results may be out of date after a parser upgrade.",
    );
    expect(document.body.textContent).not.toContain("Archive changes are paused.");

    sync.upgradePending = false;
    await tick();
    expect(document.body.textContent).not.toContain(
      "Some session results may be out of date after a parser upgrade.",
    );
    await unmount(component);
  });

  it("shows rebuild guidance until the archive is current", async () => {
    sync.archiveStale = true;
    const component = mount(StatusBar, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("Some session results may be out of date.");
    expect(document.body.textContent).not.toContain("Changes are paused");
    sync.syncing = true;
    sync.progress = {
      phase: "preparing_resync",
      resync: true,
      projects_total: 0,
      projects_done: 0,
      sessions_total: 0,
      sessions_done: 0,
      messages_indexed: 0,
    };
    await tick();
    expect(document.body.textContent).toContain(
      "Some session results may be out of date. Changes are paused until rebuilding finishes.",
    );
    sync.syncing = false;
    sync.progress = null;
    await tick();
    expect(document.body.textContent).toContain("Some session results may be out of date.");
    expect(document.body.textContent).not.toContain("Changes are paused");
    sync.archiveStale = false;
    await tick();
    expect(document.body.textContent).not.toContain("Some session results may be out of date.");
    await unmount(component);
  });

  it("offers to rebuild a stale archive from the status bar", async () => {
    sync.archiveStale = true;
    const triggerSync = vi.spyOn(sync, "triggerSync").mockImplementation(() => {});
    const component = mount(StatusBar, { target: document.body });
    await tick();
    const button = Array.from(document.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Click to rebuild."),
    );
    expect(button).toBeDefined();
    button!.click();
    expect(triggerSync).toHaveBeenCalledTimes(1);
    triggerSync.mockRestore();
    await unmount(component);
  });

  it("does not offer a rebuild on a read-only backend", async () => {
    sync.archiveStale = true;
    sync.serverVersion = {
      version: "dev",
      commit: "unknown",
      build_date: "",
      api_version: 10,
      data_version: 1,
      insight_generation_available: false,
      friction_available: false,
      friction_build_allowed: false,
      session_stats_available: false,
      kata_available: false,
      read_only: true,
    };
    const component = mount(StatusBar, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("Some session results may be out of date.");
    expect(document.body.textContent).not.toContain("Click to rebuild.");
    await unmount(component);
  });

  it("shows the last sync failure until the next sync starts", async () => {
    sync.lastSyncError = "the required archive rebuild did not complete";
    const component = mount(StatusBar, { target: document.body });
    await tick();
    const failure = document.querySelector('[role="alert"]');
    expect(failure?.textContent?.trim()).toBe("Sync failed");
    expect(failure?.getAttribute("title")).toBe(sync.lastSyncError);
    sync.syncing = true;
    await tick();
    expect(document.body.textContent).not.toContain("Sync failed");
    await unmount(component);
  });

  it("refreshes the sync label as time passes", async () => {
    const component = mount(StatusBar, {
      target: document.body,
    });

    await tick();
    const syncLabel = document.querySelector(".kit-status-bar__section--right span[title]");
    // Compute the expected title through the same i18n path the component
    // uses. toLocaleString(undefined, ...) resolves to the OS locale, which
    // diverges from the Paraglide app locale on non-English systems (#1195).
    const expectedTitle = formatTimestamp(sync.lastSync!);

    expect(document.body.textContent).toContain("synced just now");
    expect(syncLabel?.getAttribute("title")).toBe(expectedTitle);

    await vi.advanceTimersByTimeAsync(70_000);
    await tick();

    expect(document.body.textContent).toContain("synced 1m ago");

    void unmount(component);
  });

  it("shows a remote-unreachable indicator only when flagged", async () => {
    sync.remoteUnreachable = true;
    const component = mount(StatusBar, {
      target: document.body,
    });
    await tick();
    expect(document.body.textContent).toContain("remote server unreachable");

    sync.remoteUnreachable = false;
    await tick();
    expect(document.body.textContent).not.toContain("remote server unreachable");

    void unmount(component);
  });

  it("shows a sync-not-ready indicator when backend is degraded", async () => {
    sync.backendDegraded = true;
    sync.backendDegradedMessage = "Session data unavailable. Click to retry.";
    const component = mount(StatusBar, {
      target: document.body,
    });
    await tick();

    expect(document.body.textContent).toContain("Session data unavailable. Click to retry.");
    expect(document.querySelector(".backend-warn")?.getAttribute("title")).toBe(
      "Session data unavailable. Click to retry.",
    );

    sync.backendDegraded = false;
    await tick();
    expect(document.body.textContent).not.toContain("Session data unavailable. Click to retry.");

    void unmount(component);
  });

  it("renders detailed sync progress with a hint", async () => {
    sync.syncing = true;
    sync.progress = {
      phase: "rebuilding_search",
      detail: "Rebuilding search index",
      hint: "Rebuilding the search index may take a while on large archives.",
      resync: true,
      projects_total: 0,
      projects_done: 0,
      sessions_total: 0,
      sessions_done: 0,
      messages_indexed: 0,
    };

    const component = mount(StatusBar, {
      target: document.body,
    });
    await tick();

    const progress = document.querySelector(".sync-progress");
    expect(progress?.textContent).toContain("Rebuilding search index");
    expect(progress?.getAttribute("title")).toContain("may take a while");

    void unmount(component);
  });

  describe("codex-cloud status", () => {
    const upToDate = {
      key: "account-a",
      homes: ["/synthetic/codex-home"],
      state: "up_to_date",
      last_success: "2026-04-08T04:55:00Z",
      live: "Live tokens: listening in on 1 running chat.",
      plan_usage: "Plan usage: not checked yet",
    };

    async function mountWithRows(): Promise<ReturnType<typeof mount>> {
      const component = mount(StatusBar, { target: document.body });
      await vi.advanceTimersByTimeAsync(0);
      await tick();
      return component;
    }

    it("shows nothing when the source is not configured", async () => {
      const component = await mountWithRows();

      expect(getCodexCloudStatus).toHaveBeenCalled();
      expect(document.querySelector(".codex-cloud-status")).toBeNull();
      void unmount(component);
    });

    // Focus opens the tooltip at once, so keyboard users can read it.
    async function focusTooltip(line: Element | null): Promise<string | undefined> {
      const trigger = line?.closest<HTMLElement>(".kit-tooltip-trigger");
      expect(trigger?.tabIndex).toBe(0);
      trigger!.focus();
      await tick();
      return document.querySelector('[role="tooltip"]')?.textContent?.trim();
    }

    it("shows the state with each line in its tooltip", async () => {
      getCodexCloudStatus.mockResolvedValue([upToDate]);
      const component = await mountWithRows();

      const line = document.querySelector(".codex-cloud-status");
      expect(line?.textContent?.trim()).toBe(
        `Codex Cloud: up to date as of ${formatTimestamp("2026-04-08T04:55:00Z")}`,
      );
      expect(line?.classList.contains("codex-cloud-status--warn")).toBe(false);
      expect((await focusTooltip(line))?.split("\n")).toEqual([
        "Codex homes: /synthetic/codex-home",
        `Codex Cloud: up to date as of ${formatTimestamp("2026-04-08T04:55:00Z")}`,
        "Live tokens: listening in on 1 running chat.",
        "Plan usage: not checked yet",
      ]);
      void unmount(component);
    });

    it("marks the status when live capture needs the user while sync is fine", async () => {
      getCodexCloudStatus.mockResolvedValue([
        {
          ...upToDate,
          live: "Live tokens: listening in on 1 running chat. Token counts for 1 chat are not saved yet.",
          live_warn: true,
        },
      ]);
      const component = await mountWithRows();

      const line = document.querySelector(".codex-cloud-status");
      expect(line?.classList.contains("codex-cloud-status--warn")).toBe(true);
      // The warning is in words, not only in color.
      expect(line?.textContent?.trim()).toBe("Codex Cloud: live tokens need attention");
      void unmount(component);
    });

    it("summarizes the row that needs attention", async () => {
      // The server appends these sentences to a retrying row's message.
      const retrySentences =
        "AgentsView retries a failed chat for 7 days; a change to the chat in OpenAI restarts the 7 days. " +
        "The AgentsView log, debug.log in its data directory, lists each chat by its ID. Chats already imported are not affected.";
      getCodexCloudStatus.mockResolvedValue([
        upToDate,
        {
          key: "account-b",
          homes: ["/synthetic/other-home"],
          state: "retrying",
          retry_count: 2,
          oldest_failure: "2026-04-08T03:00:00Z",
          message: `Can't reach OpenAI. AgentsView retries automatically. ${retrySentences}`,
        },
      ]);
      const component = await mountWithRows();

      const line = document.querySelector(".codex-cloud-status");
      expect(line?.textContent?.trim()).toBe("Codex Cloud: 2 chats could not be imported");
      expect(line?.classList.contains("codex-cloud-status--warn")).toBe(true);
      const detail = await focusTooltip(line);
      expect(detail).toContain(
        "Codex homes: /synthetic/other-home\n" +
          "Codex Cloud: 2 chats could not be imported\n" +
          `Oldest failure: ${formatTimestamp("2026-04-08T03:00:00Z")}\n` +
          `Can't reach OpenAI. AgentsView retries automatically. ${retrySentences}`,
      );
      expect(detail?.split("retries a failed chat for 7 days")).toHaveLength(2);
      void unmount(component);
    });

    it("drops the previous server's status as soon as the server changes", async () => {
      getCodexCloudStatus.mockResolvedValue([upToDate]);
      const component = await mountWithRows();
      expect(document.querySelector(".codex-cloud-status")).not.toBeNull();

      let answer!: (rows: (typeof upToDate)[]) => void;
      getCodexCloudStatus.mockReturnValueOnce(
        new Promise((resolve) => {
          answer = resolve;
        }),
      );
      try {
        setServerUrl("http://other.example:8080");
        await tick();
        expect(document.querySelector(".codex-cloud-status")).toBeNull();

        answer([{ ...upToDate, state: "waiting" }]);
        await vi.advanceTimersByTimeAsync(0);
        expect(document.querySelector(".codex-cloud-status")?.textContent?.trim()).toBe(
          "Codex Cloud: waiting for first sync",
        );
      } finally {
        setServerUrl("");
        void unmount(component);
      }
    });

    // Keep this test last: the store remembers the 404 for the page's life.
    it("stops asking a server without the status route", async () => {
      getCodexCloudStatus.mockRejectedValue(new ApiError(404, "not found"));
      const component = await mountWithRows();
      const calls = getCodexCloudStatus.mock.calls.length;

      await vi.advanceTimersByTimeAsync(30_000);

      expect(getCodexCloudStatus.mock.calls.length).toBe(calls);
      expect(document.querySelector(".codex-cloud-status")).toBeNull();
      void unmount(component);
    });
  });
});
