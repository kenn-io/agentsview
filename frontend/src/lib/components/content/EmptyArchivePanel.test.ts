// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import EmptyArchivePanel from "./EmptyArchivePanel.svelte";
import SidebarToggleButton from "../layout/SidebarToggleButton.svelte";
import { initI18n } from "../../i18n/index.js";
import { router } from "../../stores/router.svelte.js";
import { settings } from "../../stores/settings.svelte.js";
import { ui } from "../../stores/ui.svelte.js";
import { sync } from "../../stores/sync.svelte.js";
import * as runtime from "../../api/runtime.js";
import { SyncService } from "../../api/generated/index.js";

let component: ReturnType<typeof mount>;
const writableVersion = {} as NonNullable<typeof sync.serverVersion>;

beforeEach(() => {
  localStorage.clear();
  initI18n();
  settings.loaded = true;
  sync.serverVersion = writableVersion;
  sync.collectionOff = false;
  settings.sessionProviders = [
    { id: "claude", display_name: "Claude Code", dirs: ["/sessions/claude"] },
    { id: "codex", display_name: "Codex", dirs: ["/sessions/codex"] },
  ] as typeof settings.sessionProviders;
});

afterEach(() => {
  unmount(component);
  document.body.innerHTML = "";
  settings.loaded = false;
  settings.error = null;
  settings.sessionProviders = [];
  settings.disabledAgents = [];
  ui.sidebarOpen = true;
  ui.isMobileViewport = false;
  ui.importOpen = false;
  ui.importProvider = null;
  sync.serverVersion = null;
  sync.collectionOff = null;
  vi.restoreAllMocks();
  router.route = "sessions";
  router.params = {};
  window.history.replaceState(null, "", "/");
});

describe("EmptyArchivePanel", () => {
  it("waits for server metadata before offering import actions", async () => {
    sync.serverVersion = null;
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).not.toContain("Import ChatGPT export");
    expect(document.body.textContent).not.toContain("Import Claude.ai export");
    expect(document.body.textContent).not.toContain("Sync from browser");
    sync.serverVersion = writableVersion;
    await tick();
    expect(document.body.textContent).toContain("Import ChatGPT export");
    expect(document.body.textContent).toContain("Import Claude.ai export");
    expect(document.body.textContent).toContain("Sync from browser");
  });

  it("restores the desktop sidebar and transfers focus between toggles", async () => {
    ui.sidebarOpen = true;
    ui.isMobileViewport = false;
    component = mount(EmptyArchivePanel, { target: document.body });
    const sidebarToggle = mount(SidebarToggleButton, {
      target: document.body,
      props: { placement: "sidebar" },
    });
    try {
      const close = document.querySelector<HTMLButtonElement>(".sidebar-panel-control--sidebar")!;
      close.focus();
      close.click();
      await tick();
      expect(ui.sidebarOpen).toBe(false);
      const open = document.querySelector<HTMLButtonElement>(
        ".empty-archive-panel .sidebar-panel-control--content",
      );
      expect(open).not.toBeNull();
      await vi.waitFor(() => expect(document.activeElement).toBe(open));
      open!.click();
      await tick();
      expect(ui.sidebarOpen).toBe(true);
      await vi.waitFor(() => expect(document.activeElement).toBe(close));
    } finally {
      unmount(sidebarToggle);
    }
  });

  it("opens the shared import dialog for each choice", async () => {
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("Bring in your AI conversations");
    const autoSessions = "Claude Code and Codex sessions in watched folders appear automatically";
    expect(document.body.textContent).toContain(autoSessions);
    for (const [label, provider] of [
      ["Import ChatGPT export", "chatgpt"],
      ["Import Claude.ai export", "claude-ai"],
      ["Sync from browser", null],
    ] as const) {
      ui.importOpen = false;
      const buttons = [...document.querySelectorAll("button")];
      const button = buttons.find((item) => item.textContent?.trim() === label);
      expect(button).toBeDefined();
      button!.click();
      await tick();
      expect(ui.importOpen).toBe(true);
      expect(ui.importProvider).toBe(provider);
    }
  });

  const providers = [
    ["claude", "Codex"],
    ["codex", "Claude Code"],
  ];
  it.each(providers)("shows the provider when %s is disabled", async (disabled, enabled) => {
    settings.disabledAgents = [disabled];
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain(`${enabled} sessions in watched folders`);
  });

  it("hides the note when both providers are disabled", async () => {
    settings.disabledAgents = ["claude", "codex"];
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).not.toContain("sessions in watched folders");
  });

  it.each(["loading", "error", "unknown"])("hides the note while %s", async (state) => {
    if (state === "loading") settings.loaded = false;
    if (state === "error") settings.error = "Unavailable";
    if (state === "unknown") sync.collectionOff = null;
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).not.toContain("sessions in watched folders");
  });

  it("only promises automatic collection for providers with a watched folder", async () => {
    settings.sessionProviders[0]!.dirs = [];
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("Codex sessions in watched folders");
    expect(document.body.textContent).not.toContain("Claude Code and Codex sessions");
  });

  it("does not promise automatic collection when the server reports collection off", async () => {
    const statusRead = vi.spyOn(SyncService, "getApiV1SyncStatus");
    const stats = { synced: 0, skipped: 0, failed: 0, total_sessions: 0 };
    const status = {
      collection_off: true,
      archive_stale: false,
      last_sync: "",
      remote_hosts: [],
      startup_pending: false,
      stats,
      sync_pending: false,
      upgrade_pending: false,
      writes_paused: false,
    };
    statusRead.mockResolvedValue(status);
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    await sync.loadStatus();
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).not.toContain("sessions in watched folders");
    expect(document.body.textContent).toContain("Import ChatGPT export");
    statusRead.mockResolvedValue({ ...status, collection_off: false });
    await sync.loadStatus();
    await tick();
    expect(document.body.textContent).toContain("sessions in watched folders");
  });

  it.each(["readOnly", "archiveOnly"] as const)("hides the note in %s mode", async (mode) => {
    vi.spyOn(sync, mode, "get").mockReturnValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("No sessions yet");
    expect(document.body.textContent).not.toContain("Bring in your AI conversations");
    expect(document.body.textContent).not.toContain("sessions in watched folders");
    expect(document.body.textContent).not.toContain("Import ChatGPT export");
  });

  it("explains browser sync on a remote connection", async () => {
    vi.spyOn(runtime, "isRemoteConnection").mockReturnValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    const notice = "Browser sync is available on the local instance.";
    expect(document.body.textContent).toContain(notice);
    ui.openImport();
    await tick();
    expect(document.body.textContent).not.toContain(notice);
    ui.importOpen = false;
    await tick();
    expect(document.body.textContent).toContain(notice);
  });
});
