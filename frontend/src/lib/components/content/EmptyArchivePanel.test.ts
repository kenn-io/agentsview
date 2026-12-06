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

let component: ReturnType<typeof mount>;
const writableVersion = {
  api_version: 1,
  build_date: "",
  commit: "",
  data_version: 1,
  friction_available: false,
  friction_build_allowed: false,
  insight_generation_available: false,
  kata_available: false,
  session_stats_available: false,
  version: "dev",
};

beforeEach(() => {
  localStorage.clear();
  initI18n();
  settings.loaded = true;
  sync.serverVersion = writableVersion;
  sync.collectionOff = false;
  settings.sessionProviders = [
    {
      id: "claude",
      display_name: "Claude Code",
      dirs: ["/sessions/claude"],
      scan_dirs: ["/sessions/claude"],
      scan_dirs_state: "default",
      homes: [],
      homes_supported: true,
    },
    {
      id: "codex",
      display_name: "Codex",
      dirs: ["/sessions/codex"],
      scan_dirs: ["/sessions/codex"],
      scan_dirs_state: "default",
      homes: [],
      homes_supported: true,
    },
  ];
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
    expect(document.body.textContent).not.toContain("Import a ChatGPT export");
    sync.serverVersion = writableVersion;
    await tick();
    expect(document.body.textContent).toContain("Import a ChatGPT export");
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
    const openImport = vi.spyOn(ui, "openImport");
    for (const [label, provider] of [
      ["Import a ChatGPT export", "chatgpt"],
      ["Import a Claude.ai export", "claude-ai"],
      ["Sync ChatGPT or Claude.ai from your browser", null],
    ] as const) {
      ui.importOpen = false;
      const buttons = [...document.querySelectorAll("button")];
      const button = buttons.find((item) => item.getAttribute("aria-label") === label);
      expect(button).toBeDefined();
      button!.click();
      await tick();
      if (provider === null) expect(openImport).toHaveBeenLastCalledWith();
      else expect(openImport).toHaveBeenLastCalledWith(provider);
    }
  });

  const noteCases = [
    { name: "both enabled", expected: "Claude Code and Codex" },
    { name: "claude disabled", disabled: ["claude"], expected: "Codex" },
    { name: "codex disabled", disabled: ["codex"], expected: "Claude Code" },
    { name: "both disabled", disabled: ["claude", "codex"] },
    { name: "claude without folders", noClaudeDirs: true, expected: "Codex" },
    { name: "settings loading", loading: true },
    { name: "settings error", error: true },
    { name: "collection unknown", collectionOff: null },
    { name: "collection off", collectionOff: true },
  ];
  it.each(noteCases)("shows the automatic collection note for $name", async (scenario) => {
    settings.disabledAgents = scenario.disabled ?? [];
    if (scenario.noClaudeDirs) settings.sessionProviders[0]!.dirs = [];
    if (scenario.loading) settings.loaded = false;
    if (scenario.error) settings.error = "Unavailable";
    if ("collectionOff" in scenario) sync.collectionOff = scenario.collectionOff!;
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    const note = document.body.textContent ?? "";
    if (scenario.expected) {
      const expected = `Sessions from ${scenario.expected} and most other agents appear here on their own once you use them.`;
      expect(note).toContain(expected);
    } else {
      expect(note).not.toContain("appear here on their own");
    }
  });

  it.each(["readOnly", "archiveOnly"] as const)("hides the note in %s mode", async (mode) => {
    vi.spyOn(sync, mode, "get").mockReturnValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("No sessions yet");
    expect(document.body.textContent).not.toContain("Bring in your AI conversations");
    expect(document.body.textContent).not.toContain("appear here on their own");
    expect(document.body.textContent).not.toContain("Import a ChatGPT export");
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
