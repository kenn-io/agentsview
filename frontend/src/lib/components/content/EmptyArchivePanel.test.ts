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

const mocks = vi.hoisted(() => ({ copyToClipboard: vi.fn<(text: string) => Promise<boolean>>() }));
vi.mock("../../utils/clipboard.js", () => ({ copyToClipboard: mocks.copyToClipboard }));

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
      found_dirs: ["/sessions/claude"],
      scan_dirs: ["/sessions/claude"],
      scan_dirs_state: "default",
      homes: [],
      homes_supported: true,
    },
    {
      id: "codex",
      display_name: "Codex",
      dirs: ["/sessions/codex"],
      found_dirs: [],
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
  mocks.copyToClipboard.mockReset();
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

  const detectedText = () => document.querySelector(".empty-archive-detected")?.textContent ?? "";

  it("lists enabled agents whose session folders exist", async () => {
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(detectedText()).toContain("Claude Code");
    expect(detectedText()).toContain("/sessions/claude");
    expect(detectedText()).not.toContain("Codex");
    expect(document.body.textContent).not.toContain("No session folders found yet");
  });

  it("says no folders were found when no enabled agent has one", async () => {
    settings.disabledAgents = ["claude"];
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.querySelector(".empty-archive-detected")).toBeNull();
    expect(document.body.textContent).toContain("No session folders found yet");
  });

  const hiddenDetectionCases = [
    { name: "settings loading", loading: true },
    { name: "settings error", error: true },
    { name: "collection unknown", collectionOff: null },
    { name: "collection off", collectionOff: true },
    { name: "a server that does not report found folders", olderServer: true },
  ];
  it.each(hiddenDetectionCases)("hides detection for $name", async (scenario) => {
    if (scenario.loading) settings.loaded = false;
    if (scenario.error) settings.error = "Unavailable";
    if ("collectionOff" in scenario) sync.collectionOff = scenario.collectionOff!;
    if (scenario.olderServer) {
      for (const provider of settings.sessionProviders) {
        delete (provider as Partial<typeof provider>).found_dirs;
      }
    }
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).not.toContain("Detected on");
    expect(document.body.textContent).not.toContain("No session folders found yet");
    expect(document.body.textContent).toContain("Import a ChatGPT export");
  });

  it("opens session provider settings and starts a sync", async () => {
    const triggerSync = vi.spyOn(sync, "triggerSync").mockImplementation(() => {});
    const navigate = vi.spyOn(router, "navigate");
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    const button = (label: string) =>
      [...document.querySelectorAll("button")].find((item) => item.textContent?.trim() === label)!;
    button("Sync now").click();
    expect(triggerSync).toHaveBeenCalledTimes(1);
    button("Choose folders").click();
    expect(navigate).toHaveBeenCalledWith("settings", { panel: "agent-directories" });
  });

  it.each(["readOnly", "archiveOnly"] as const)("shows only the title in %s mode", async (mode) => {
    vi.spyOn(sync, mode, "get").mockReturnValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("No sessions yet");
    expect(document.body.textContent).not.toContain("Detected on");
    expect(document.body.textContent).not.toContain("Import a ChatGPT export");
    expect(document.body.textContent).not.toContain("Set up with your coding agent");
  });

  const promptButton = () =>
    [...document.querySelectorAll<HTMLButtonElement>(".empty-archive-prompt button")].find((item) =>
      ["Copy prompt", "Copied"].includes(item.textContent?.trim() ?? ""),
    )!;

  it("copies the setup prompt with its commands and confirms the copy", async () => {
    mocks.copyToClipboard.mockResolvedValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.querySelector(".empty-archive-prompt-text code")?.textContent).toBe(
      "agentsview agent setup",
    );
    promptButton().click();
    await vi.waitFor(() => expect(promptButton().textContent?.trim()).toBe("Copied"));
    const copied = mocks.copyToClipboard.mock.calls[0]![0];
    expect(copied).toContain("https://agentsview.io/llms.txt");
    expect(copied).toContain("`agentsview agent setup`");
  });

  it("keeps the copy label when the clipboard refuses", async () => {
    mocks.copyToClipboard.mockResolvedValue(false);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    promptButton().click();
    await vi.waitFor(() => expect(mocks.copyToClipboard).toHaveBeenCalledTimes(1));
    await tick();
    expect(promptButton().textContent?.trim()).toBe("Copy prompt");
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
