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

beforeEach(() => {
  localStorage.clear();
  initI18n();
  settings.loaded = true;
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
  vi.restoreAllMocks();
  router.route = "sessions";
  router.params = {};
  window.history.replaceState(null, "", "/");
});

describe("EmptyArchivePanel", () => {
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

  it.each(["readOnly", "archiveOnly"] as const)("hides the note in %s mode", async (mode) => {
    vi.spyOn(sync, mode, "get").mockReturnValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("No sessions yet");
    expect(document.body.textContent).not.toContain("Bring in your AI conversations");
    expect(document.body.textContent).not.toContain("sessions in watched folders");
  });

  it("explains browser sync on a remote connection", async () => {
    vi.spyOn(runtime, "isRemoteConnection").mockReturnValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("Browser sync is available on the local instance.");
  });
});
