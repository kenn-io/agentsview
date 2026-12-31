// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach, onTestFinished } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
const mocks = vi.hoisted(() => ({
  downloadExport: vi.fn().mockResolvedValue(undefined),
  getMarkdownExportUrl: vi.fn().mockReturnValue("/api/v1/sessions/sess-123/md"),
  copyToClipboard: vi.fn().mockResolvedValue(true),
  reportTelemetry: vi.fn(),
  syncBrowser: vi.fn(),
}));

vi.mock("../../utils/telemetry.js", () => ({ reportTelemetry: mocks.reportTelemetry }));

vi.mock("../../api/client.js", async (original) => ({
  relayHost: (await original<typeof import("../../api/client.js")>()).relayHost,
  downloadExport: mocks.downloadExport,
  getMarkdownExportUrl: mocks.getMarkdownExportUrl,
  syncBrowser: mocks.syncBrowser,
}));

vi.mock("../../utils/clipboard.js", () => ({
  copyToClipboard: mocks.copyToClipboard,
}));

import { sessions } from "../../stores/sessions.svelte.js";
import { sync } from "../../stores/sync.svelte.js";
import { settings } from "../../stores/settings.svelte.js";
import { ui } from "../../stores/ui.svelte.js";
import { router } from "../../stores/router.svelte.js";
import { browserSync } from "../../stores/browserSync.svelte.js";
import { setLocale } from "../../i18n/index.js";
import type { Session } from "../../api/types.js";
import { stubMatchMediaWidth } from "../../test/media.js";

// @ts-ignore
import AppHeader from "./AppHeader.svelte";

function testSession(overrides: Partial<Session> = {}): Session {
  return {
    compaction_count: 0,
    consecutive_failure_max: 0,
    edit_churn_count: 0,
    ended_with_role: "",
    final_failure_streak: 0,
    has_peak_context_tokens: false,
    has_total_output_tokens: false,
    mid_task_compaction_count: 0,
    outcome: "",
    outcome_confidence: "",
    secret_leak_count: 0,
    tool_failure_signal_count: 0,
    tool_retry_count: 0,
    id: "sess-123",
    project: "agentsview",
    machine: "test-machine",
    agent: "codex",
    first_message: "Synthetic test session",
    started_at: "2026-06-13T12:00:00Z",
    ended_at: "2026-06-13T12:05:00Z",
    message_count: 2,
    user_message_count: 1,
    total_output_tokens: 0,
    peak_context_tokens: 0,
    is_automated: false,
    created_at: "2026-06-13T12:00:00Z",
    ...overrides,
  };
}

function setHostOrigin(value: string | undefined): void {
  const w = window as { __EMBED_HOST_LOCAL_ORIGIN__?: string };
  if (value === undefined) delete w.__EMBED_HOST_LOCAL_ORIGIN__;
  else w.__EMBED_HOST_LOCAL_ORIGIN__ = value;
}

async function openMoreActions(): Promise<void> {
  document.querySelector<HTMLButtonElement>('button[aria-label="More actions"]')!.click();
  await tick();
}

function menuItem(text: string): HTMLButtonElement | undefined {
  return Array.from(document.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')).find(
    (item) => item.textContent?.includes(text),
  );
}

// jsdom has no layout, so TopBar's collapse measurement needs widths: a
// tab row narrower than the bar keeps the tabs, a wider one collapses them.
function stubTopBarWidths(tabRow: number, bar: number): () => void {
  const offsetWidth = vi
    .spyOn(HTMLElement.prototype, "offsetWidth", "get")
    .mockImplementation(function (this: HTMLElement) {
      return this.classList.contains("kit-top-bar__probe") ? tabRow : 0;
    });
  const clientWidth = vi
    .spyOn(HTMLElement.prototype, "clientWidth", "get")
    .mockImplementation(function (this: HTMLElement) {
      return this.classList.contains("kit-top-bar") ? bar : 0;
    });
  return () => {
    offsetWidth.mockRestore();
    clientWidth.mockRestore();
  };
}

const currentTabs = () =>
  Array.from(document.querySelectorAll('[aria-current="page"]'), (element) =>
    element.textContent?.trim(),
  );

describe("AppHeader export actions", () => {
  let component: ReturnType<typeof mount> | undefined;
  let restoreWidths: (() => void) | undefined;

  beforeEach(() => {
    vi.clearAllMocks();
    sessions.activeSessionId = "sess-123";
    sessions.sessions = [testSession()];
    sync.serverVersion = null;
    settings.loaded = true;
    settings.readOnly = false;
    settings.error = null;
    ui.isMobileViewport = false;
    ui.sidebarOpen = true;
    ui.followLatest = false;
    router.route = "sessions";
    setLocale("en");
  });

  afterEach(() => {
    if (component) {
      unmount(component);
      component = undefined;
    }
    restoreWidths?.();
    restoreWidths = undefined;
    setHostOrigin(undefined);
    mocks.getMarkdownExportUrl.mockReturnValue("/api/v1/sessions/sess-123/md");
    document.body.innerHTML = "";
    ui.isMobileViewport = false;
    ui.sidebarOpen = true;
    ui.importOpen = false;
    ui.importProvider = null;
    router.route = "sessions";
    settings.loaded = false;
    settings.readOnly = false;
    settings.error = null;
  });

  it.each([
    {
      archive_only: false,
      read_only: false,
      importLabel: "Import conversations",
      importDisabled: false,
      syncLabel: "Sync sessions",
    },
    {
      archive_only: false,
      read_only: true,
      importLabel: "Import unavailable in read-only mode",
      importDisabled: true,
      syncLabel: "Refresh data",
    },
    {
      archive_only: true,
      read_only: false,
      importLabel: "Import unavailable in archive-only mode",
      importDisabled: true,
      syncLabel: null,
    },
  ])(
    "offers the available actions for archive_only=$archive_only read_only=$read_only",
    async ({ archive_only, read_only, importLabel, importDisabled, syncLabel }) => {
      sync.serverVersion = { archive_only, read_only } as NonNullable<typeof sync.serverVersion>;
      component = mount(AppHeader, { target: document.body });
      await tick();

      const syncButton = document.querySelector<HTMLButtonElement>(".sync-btn");
      if (syncLabel) expect(syncButton?.getAttribute("aria-label")).toBe(syncLabel);
      else expect(syncButton).toBeNull();

      await openMoreActions();
      expect(menuItem("Download HTML export")).toBeDefined();
      const importItem = menuItem(importLabel)!;
      expect(importItem).toBeDefined();
      expect(importItem.getAttribute("aria-disabled") === "true").toBe(importDisabled);
      importItem.click();
      await tick();
      expect(document.querySelector('[role="dialog"]') !== null).toBe(!importDisabled);
    },
  );

  it("consumes the requested export provider after opening import", async () => {
    component = mount(AppHeader, { target: document.body });
    ui.openImport("chatgpt");
    await tick();
    expect(ui.importProvider).toBeNull();
    const buttons = [...document.querySelectorAll("button")];
    const chatgpt = buttons.find((button) => button.textContent?.trim() === "ChatGPT");
    expect(chatgpt?.classList.contains("selected")).toBe(true);
  });

  it.each([
    ["claude-ai", "Claude.ai"],
    ["chatgpt", "ChatGPT"],
  ] as const)(
    "shows a visible Import button only while %s Sync runs",
    async (platform, service) => {
      mocks.syncBrowser.mockReturnValue(new Promise(() => {}));
      component = mount(AppHeader, { target: document.body });
      await tick();
      expect(document.querySelector(".import-btn")).toBeNull();
      void browserSync.start(platform, undefined, () => {});
      await tick();
      const importButton = document.querySelector<HTMLButtonElement>(".import-btn")!;
      expect(importButton.getAttribute("aria-label")).toBe(
        `${service} Sync is running. Open Import to see progress or stop it.`,
      );
      expect(importButton.querySelector(".sync-spinner")).not.toBeNull();
      browserSync.stop();
      await tick();
      expect(document.querySelector(".import-btn")).toBeNull();
    },
  );

  it.each([
    [false, true],
    [true, false],
  ])("shows the logo and name only without a host app (hosted: %s)", async (hosted, shown) => {
    document.documentElement.toggleAttribute("data-kit-host", hosted);
    onTestFinished(() => document.documentElement.removeAttribute("data-kit-host"));
    component = mount(AppHeader, { target: document.body });
    await tick();
    expect(document.querySelector(".header-home") !== null).toBe(shown);
  });

  it.each([false, true])(
    "leaves the transcript controls to the session header when mobile=%s",
    async (mobile) => {
      ui.isMobileViewport = mobile;
      component = mount(AppHeader, { target: document.body });
      await tick();
      expect(document.querySelector(".view-trigger")).toBeNull();
      expect(document.querySelector('button[aria-label="Follow latest messages"]')).toBeNull();
      expect(document.querySelector('button[aria-label^="Toggle sort order"]')).toBeNull();
    },
  );

  it("copies markdown export link from the actions menu", async () => {
    component = mount(AppHeader, { target: document.body });
    await tick();

    await openMoreActions();
    menuItem("Copy markdown export link")!.click();
    await tick();

    expect(mocks.getMarkdownExportUrl).toHaveBeenCalledWith("sess-123");
    expect(mocks.copyToClipboard).toHaveBeenCalledWith(
      "http://localhost:3000/api/v1/sessions/sess-123/md",
    );
    await vi.waitFor(() =>
      expect(mocks.reportTelemetry).toHaveBeenCalledWith("export_run", { format: "markdown_link" }),
    );
  });

  it.each([false, true])("copies a visible-blocks link with hidden blocks=%s", async (filtered) => {
    if (filtered) {
      ui.setBlockVisible("tool", false);
      ui.setBlockVisible("thinking", false);
      onTestFinished(() => ui.showAllBlocks());
    }
    component = mount(AppHeader, { target: document.body });
    await tick();
    const path = filtered
      ? "/api/v1/sessions/sess-123/md?hide=thinking&hide=tool&visible=true"
      : "/api/v1/sessions/sess-123/md?visible=true";
    mocks.getMarkdownExportUrl.mockReturnValue(path);
    await openMoreActions();
    menuItem("Copy markdown link with block filters")!.click();
    await tick();
    expect(mocks.getMarkdownExportUrl).toHaveBeenCalledWith(
      "sess-123",
      undefined,
      filtered ? ["thinking", "tool"] : [],
      true,
    );
    expect(mocks.copyToClipboard).toHaveBeenCalledWith(`http://localhost:3000${path}`);
  });

  it("keeps the page's link when the host app reports no local origin, as for an SSH-forwarded server", async () => {
    vi.stubGlobal("location", new URL("https://agentsview.example.invalid/"));
    onTestFinished(() => {
      vi.unstubAllGlobals();
      settings.host = "";
      settings.port = 0;
    });
    // The forwarded daemon listens on 8080 on the other computer; here that port is another service.
    settings.host = "127.0.0.1";
    settings.port = 8080;
    component = mount(AppHeader, { target: document.body });
    await tick();

    await openMoreActions();
    menuItem("Copy markdown export link")!.click();
    await tick();

    expect(mocks.copyToClipboard).toHaveBeenCalledWith(
      "https://agentsview.example.invalid/api/v1/sessions/sess-123/md",
    );
  });

  it.each([
    {
      name: "puts a relative link on the host app's local origin",
      url: "/api/v1/sessions/sess-123/md",
      want: "http://127.0.0.1:8080/api/v1/sessions/sess-123/md",
    },
    {
      name: "keeps a remote server's absolute link",
      url: "https://remote.example/api/v1/sessions/sess-123/md",
      want: "https://remote.example/api/v1/sessions/sess-123/md",
    },
  ])("when the host app sets a local origin, $name", async ({ url, want }) => {
    setHostOrigin("http://127.0.0.1:8080");
    mocks.getMarkdownExportUrl.mockReturnValue(url);
    component = mount(AppHeader, { target: document.body });
    await tick();

    await openMoreActions();
    menuItem("Copy markdown export link")!.click();
    await tick();

    expect(mocks.copyToClipboard).toHaveBeenCalledWith(want);
  });

  it("copies active session source path from the actions menu", async () => {
    sessions.sessions = [
      testSession({
        file_path: "/tmp/agentsview/sessions/session-123.jsonl",
      }),
    ];

    component = mount(AppHeader, { target: document.body });
    await tick();

    await openMoreActions();
    menuItem("Copy source file path")!.click();
    await tick();

    expect(mocks.copyToClipboard).toHaveBeenCalledWith(
      "/tmp/agentsview/sessions/session-123.jsonl",
    );
  });

  it("keeps the sidebar toggle out of the desktop title bar", async () => {
    component = mount(AppHeader, { target: document.body });
    await tick();

    const sidebarButton = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Toggle sidebar"]',
    );
    const shortcutsButton = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Keyboard shortcuts"]',
    );

    expect(sidebarButton).toBeNull();
    expect(shortcutsButton).not.toBeNull();
    expect(shortcutsButton?.title).toBe("Keyboard shortcuts (?)");
  });

  it("keeps the mobile hamburger and its drawer behavior", async () => {
    ui.isMobileViewport = true;
    ui.sidebarOpen = true;

    component = mount(AppHeader, { target: document.body });
    await tick();

    const sidebarButton = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Toggle sidebar"]',
    );
    expect(sidebarButton).not.toBeNull();
    expect(sidebarButton?.title).toBe("Toggle sidebar (b)");

    sidebarButton!.click();
    await tick();

    expect(ui.sidebarOpen).toBe(false);
  });

  it("opens the sessions drawer from another mobile route", async () => {
    ui.isMobileViewport = true;
    ui.sidebarOpen = false;
    router.route = "usage";

    component = mount(AppHeader, { target: document.body });
    await tick();

    const sidebarButton = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Toggle sidebar"]',
    );

    expect(sidebarButton).not.toBeNull();
    expect(sidebarButton?.getAttribute("aria-controls")).toBe("session-sidebar");
    expect(sidebarButton?.getAttribute("aria-expanded")).toBe("false");

    sidebarButton!.click();
    await tick();

    expect(router.route).toBe("sessions");
    expect(ui.sidebarOpen).toBe(true);
  });

  it("renders every route as a primary-nav tab", async () => {
    sync.serverVersion = {
      api_version: 1,
      data_version: 1,
      insight_generation_available: false,
      friction_available: true,
      friction_build_allowed: true,
      friction_readable: true,
      session_stats_available: false,
      kata_available: false,
      version: "dev",
      commit: "unknown",
      build_date: "",
      read_only: false,
    };
    component = mount(AppHeader, { target: document.body });
    await tick();

    const nav = document.querySelector('nav[aria-label="Primary navigation"]');
    expect(nav).not.toBeNull();
    // jsdom measures every width as 0, so TopBar renders the collapsed
    // dropdown; the measurement probe always carries the full tab row.
    const labels = Array.from(
      nav!.querySelectorAll<HTMLElement>(".kit-top-bar__probe .kit-top-bar__tab"),
    ).map((b) => b.textContent?.trim());
    for (const expected of [
      "Sessions",
      "Usage",
      "Activity",
      "Recall",
      "Pinned",
      "Quality",
      "Friction Log",
      "Trash",
      "Recent Edits",
      "Data",
    ]) {
      expect(labels).toContain(expected);
    }
    expect(labels).not.toContain("Token Usage");
  });

  it("shows the Friction Log tab on a server that reads digests but cannot build them", async () => {
    sync.serverVersion = {
      api_version: 1,
      data_version: 1,
      insight_generation_available: false,
      friction_available: false,
      friction_build_allowed: false,
      friction_readable: true,
      session_stats_available: false,
      version: "dev",
      commit: "unknown",
      build_date: "",
      read_only: true,
    } as never;
    component = mount(AppHeader, { target: document.body });
    await tick();
    const labels = Array.from(
      document.querySelectorAll<HTMLElement>(".kit-top-bar__probe .kit-top-bar__tab"),
    ).map((b) => b.textContent?.trim());
    expect(labels).toContain("Friction Log");
  });

  it("hides the Friction Log tab when the server does not store digests", async () => {
    sync.serverVersion = {
      api_version: 1,
      data_version: 1,
      insight_generation_available: false,
      friction_available: false,
      friction_build_allowed: false,
      session_stats_available: false,
      kata_available: false,
      version: "dev",
      commit: "unknown",
      build_date: "",
      read_only: true,
    };
    component = mount(AppHeader, { target: document.body });
    await tick();

    const labels = Array.from(
      document.querySelectorAll<HTMLElement>(".kit-top-bar__probe .kit-top-bar__tab"),
    ).map((b) => b.textContent?.trim());
    expect(labels).toContain("Quality");
    expect(labels).not.toContain("Friction Log");
  });

  for (const readable of [false, true]) {
    it(`marks ${readable ? "the Friction tab" : "no tab"} current on /friction when its tab is ${readable ? "shown" : "hidden"}`, async () => {
      sync.serverVersion = {
        api_version: 1,
        data_version: 1,
        insight_generation_available: false,
        friction_available: false,
        friction_build_allowed: false,
        friction_readable: readable,
        session_stats_available: false,
        kata_available: false,
        version: "dev",
        commit: "unknown",
        build_date: "",
        read_only: true,
      };
      router.route = "friction";
      restoreWidths = stubTopBarWidths(600, 2000);
      component = mount(AppHeader, { target: document.body });
      await tick();

      expect(document.querySelector(".kit-top-bar__tabs")).not.toBeNull();
      expect(currentTabs()).toEqual(readable ? ["Friction Log"] : []);
    });
  }

  it("marks no tab current on Settings and the routed tab again after it", async () => {
    router.route = "settings";
    restoreWidths = stubTopBarWidths(600, 2000);
    component = mount(AppHeader, { target: document.body });
    await tick();

    expect(document.querySelector(".kit-top-bar__tabs")).not.toBeNull();
    expect(currentTabs()).toEqual([]);

    // Sessions is the tab the bar falls back to, so returning to it is the
    // case where nothing re-renders the attribute by itself.
    router.route = "sessions";
    await tick();
    expect(currentTabs()).toEqual(["Sessions"]);

    router.route = "settings";
    await tick();
    expect(currentTabs()).toEqual([]);

    router.route = "usage";
    await tick();
    expect(currentTabs()).toEqual(["Usage"]);
  });

  it("shows a neutral collapsed menu on Settings and the routed tab after it", async () => {
    router.route = "settings";
    restoreWidths = stubTopBarWidths(2000, 600);
    component = mount(AppHeader, { target: document.body });
    await tick();

    const trigger = () =>
      document.querySelector<HTMLElement>(
        ".kit-top-bar__nav-select .kit-select-dropdown__trigger",
      )!;
    const shown = () => ({
      text: trigger().querySelector(".kit-select-dropdown__value")?.textContent,
      label: trigger().getAttribute("aria-label"),
    });
    expect(shown()).toEqual({ text: "—", label: "Primary navigation: —" });

    router.route = "sessions";
    await tick();
    expect(shown()).toEqual({ text: "Sessions", label: "Primary navigation: Sessions" });

    router.route = "settings";
    await tick();
    expect(shown()).toEqual({ text: "—", label: "Primary navigation: —" });

    router.route = "usage";
    await tick();
    expect(shown()).toEqual({ text: "Usage", label: "Primary navigation: Usage" });
  });

  it("selects no destination in the open collapsed menu on Settings", async () => {
    // jsdom has no scrollIntoView; the menu scrolls its highlight into view.
    Element.prototype.scrollIntoView = vi.fn();
    onTestFinished(() => {
      delete (Element.prototype as Partial<Element>).scrollIntoView;
    });
    router.route = "settings";
    restoreWidths = stubTopBarWidths(2000, 600);
    component = mount(AppHeader, { target: document.body });
    await tick();

    const trigger = () =>
      document.querySelector<HTMLElement>(
        ".kit-top-bar__nav-select .kit-select-dropdown__trigger",
      )!;
    // Opens the menu, reads which options claim to be selected, closes it.
    const selectedOptions = async () => {
      trigger().click();
      await tick();
      const options = [...document.querySelectorAll('.kit-top-bar__nav-select [role="option"]')];
      expect(options.length).toBeGreaterThan(0);
      // With no current tab, kit-ui adds a disabled "—" placeholder row
      // that holds the selection; no destination is selected.
      const names = options
        .filter((option) => !option.matches(":disabled"))
        .filter((option) => option.getAttribute("aria-selected") === "true")
        .map((option) => option.textContent?.trim());
      trigger().click();
      await tick();
      expect(document.querySelector('.kit-top-bar__nav-select [role="option"]')).toBeNull();
      return names;
    };

    expect(await selectedOptions()).toEqual([]);

    router.route = "sessions";
    await tick();
    expect(await selectedOptions()).toEqual(["Sessions"]);

    router.route = "settings";
    await tick();
    expect(await selectedOptions()).toEqual([]);
  });

  it("distinguishes global sync from page refresh controls", async () => {
    component = mount(AppHeader, { target: document.body });
    await tick();

    const syncButton = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Sync sessions"]',
    );

    expect(syncButton).not.toBeNull();
    expect(syncButton?.textContent?.trim()).toBe("Sync");
    expect(syncButton?.querySelector("svg.lucide-database-backup")).not.toBeNull();
  });

  it("labels read-only global refresh with the refresh action", async () => {
    sync.serverVersion = {
      api_version: 1,
      data_version: 1,
      session_stats_available: false,
      friction_available: false,
      friction_build_allowed: false,
      insight_generation_available: false,
      kata_available: false,
      version: "dev",
      commit: "unknown",
      build_date: "",
      read_only: true,
    };

    component = mount(AppHeader, { target: document.body });
    await tick();

    const refreshButton = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Refresh data"]',
    );

    expect(refreshButton).not.toBeNull();
    expect(refreshButton?.textContent?.trim()).toBe("Refresh");
    // Same glyph as the page refresh controls: both mean "refresh data".
    expect(refreshButton?.querySelector("svg.lucide-refresh-cw")).not.toBeNull();
    expect(refreshButton?.querySelector("svg.lucide-database-backup")).toBeNull();
    expect(document.body.textContent).toContain("Recall");
  });

  it("keeps Recall available when settings report a read-only backend", async () => {
    sync.serverVersion = {
      api_version: 1,
      data_version: 1,
      session_stats_available: false,
      friction_available: false,
      friction_build_allowed: false,
      insight_generation_available: false,
      kata_available: false,
      version: "dev",
      commit: "unknown",
      build_date: "",
      read_only: false,
    };
    settings.readOnly = true;

    component = mount(AppHeader, { target: document.body });
    await tick();

    expect(document.body.textContent).toContain("Sessions");
    expect(document.body.textContent).toContain("Recall");
  });

  it("cycles the theme button through light, dark, and match device", async () => {
    const mode = ui.themeMode;
    onTestFinished(() => {
      ui.themeMode = mode;
    });
    ui.themeMode = "light";
    component = mount(AppHeader, { target: document.body });
    await tick();
    const toggle = () => document.querySelector<HTMLButtonElement>(".theme-btn")!;

    for (const [next, label] of [
      ["dark", "Dark"],
      ["system", "Match device"],
      ["light", "Light"],
    ] as const) {
      toggle().click();
      await tick();
      expect(ui.themeMode).toBe(next);
      expect(toggle().getAttribute("aria-label")).toBe(`Change theme (current: ${label})`);
      expect(localStorage.getItem("theme")).toBe(next);
    }
  });

  describe("at phone width", () => {
    const original = window.matchMedia;

    beforeEach(() => {
      sessions.activeSessionId = null;
    });

    afterEach(() => {
      window.matchMedia = original;
    });

    const button = (label: string) =>
      document.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);

    const menuOnly = ["Settings", "Keyboard shortcuts"];

    // Both widths are under 760px, where the app sets the mobile viewport.
    it.each([390, 700])("offers every header action at %ipx", async (width) => {
      const phone = width <= 640;
      stubMatchMediaWidth(width);
      ui.isMobileViewport = true;
      component = mount(AppHeader, { target: document.body });
      await tick();

      // On a phone, these move from the bar into More actions.
      for (const label of menuOnly) expect(button(label) === null).toBe(phone);
      expect(document.querySelector(".theme-btn") === null).toBe(phone);
      expect(button("Sync sessions")).not.toBeNull();

      onTestFinished(() => {
        ui.activeModal = null;
      });
      button("Search sessions...")!.click();
      await tick();
      expect(ui.activeModal).toBe("commandPalette");

      await openMoreActions();
      for (const label of [...menuOnly, "Theme", "Home"]) {
        expect(menuItem(label) !== undefined).toBe(phone);
      }
      if (!phone) return;

      menuItem("Keyboard shortcuts")!.click();
      await tick();
      expect(ui.activeModal).toBe("shortcuts");

      router.navigate("usage");
      await openMoreActions();
      menuItem("Home")!.click();
      await tick();
      expect(router.route).toBe("sessions");

      const mode = ui.themeMode;
      onTestFinished(() => {
        ui.themeMode = mode;
      });
      ui.themeMode = "dark";
      const choice = () => menuItem("Theme")!.querySelector(".current")?.textContent;
      await openMoreActions();
      expect(choice()).toBe("Dark");
      menuItem("Theme")!.click();
      await tick();
      expect(ui.themeMode).toBe("system");
      await openMoreActions();
      expect(choice()).toBe("Match device");
      menuItem("Theme")!.click();
      await tick();

      await openMoreActions();
      menuItem("Settings")!.click();
      await tick();
      expect(router.route).toBe("settings");
    });
  });

  it("renders translated shell navigation when locale is Simplified Chinese", async () => {
    setLocale("zh-CN");

    component = mount(AppHeader, { target: document.body });
    await tick();

    expect(
      document.querySelector<HTMLButtonElement>('button[aria-label="同步会话"]'),
    ).not.toBeNull();
    expect(document.body.textContent).toContain("会话");
    expect(document.body.textContent).toContain("用量");
    expect(document.body.textContent).toContain("活动");
  });
});
