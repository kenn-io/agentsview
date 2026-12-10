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

let component: ReturnType<typeof mount> | null = null;
const originalLocation = window.location;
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
  if (component) unmount(component);
  component = null;
  vi.useRealTimers();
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
  vi.unstubAllGlobals();
  mocks.copyToClipboard.mockReset();
  router.route = "sessions";
  router.params = {};
  Object.defineProperty(window, "location", {
    value: originalLocation,
    configurable: true,
    writable: true,
  });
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
    expect(document.body.textContent).not.toContain("No folders found for enabled providers");
  });

  it("clarifies enabled providers and Settings when only a disabled agent has a folder", async () => {
    settings.disabledAgents = ["claude"];
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.querySelector(".empty-archive-detected")).toBeNull();
    expect(document.body.textContent).toContain("No folders found for enabled providers");
    expect(document.body.textContent).toContain("Settings > Session providers");
  });

  it("lists only enabled agents' folders under the folders AgentsView checks", async () => {
    settings.disabledAgents = ["codex"];
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    const folders = document.querySelector(".empty-archive-folders")?.textContent ?? "";
    expect(folders).toContain("/sessions/claude");
    expect(folders).not.toContain("/sessions/codex");
  });

  const hiddenDetectionCases = [
    { name: "settings loading", loading: true },
    { name: "settings error", error: true },
    { name: "collection unknown", collectionOff: null },
    { name: "collection off", collectionOff: true },
    { name: "a server that does not report found folders", olderServer: true },
    { name: "a server that reports no providers", noProviders: true },
    { name: "a provider with null found folders", nullFound: true },
    { name: "every provider turned off", allDisabled: true },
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
    if (scenario.noProviders) settings.sessionProviders = [];
    if (scenario.nullFound) {
      (settings.sessionProviders[1] as { found_dirs: string[] | null }).found_dirs = null;
    }
    if (scenario.allDisabled) settings.disabledAgents = ["claude", "codex"];
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.querySelector("#empty-archive-detected")).toBeNull();
    expect(document.body.textContent).not.toContain("Detected agents");
    expect(document.body.textContent).not.toContain("No folders found for enabled providers");
    expect(document.body.textContent).toContain("Import a ChatGPT export");
  });

  it("opens session provider settings, and rereads found folders once a sync finishes", async () => {
    let finishSync: (() => void) | undefined;
    const triggerSync = vi.spyOn(sync, "triggerSync").mockImplementation((onComplete) => {
      finishSync = onComplete;
    });
    const refresh = vi.spyOn(settings, "refreshSessionProviders").mockResolvedValue();
    const navigate = vi.spyOn(router, "navigate");
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    const button = (label: string) =>
      [...document.querySelectorAll("button")].find((item) => item.textContent?.trim() === label)!;
    button("Sync now").click();
    expect(triggerSync).toHaveBeenCalledTimes(1);
    expect(refresh).not.toHaveBeenCalled();
    finishSync?.();
    expect(refresh).toHaveBeenCalledTimes(1);
    button("Choose folders").click();
    expect(navigate).toHaveBeenCalledWith("settings", { panel: "agent-directories" });
  });

  it.each(["readOnly", "archiveOnly"] as const)("shows only the title in %s mode", async (mode) => {
    vi.spyOn(sync, mode, "get").mockReturnValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.body.textContent).toContain("No sessions yet");
    expect(document.querySelector("#empty-archive-detected")).toBeNull();
    expect(document.body.textContent).not.toContain("Import a ChatGPT export");
    expect(document.body.textContent).not.toContain("Set up with your coding agent");
  });

  const promptButton = () =>
    [...document.querySelectorAll<HTMLButtonElement>(".empty-archive-prompt button")].find((item) =>
      ["Copy prompt", "Copied"].includes(item.textContent?.trim() ?? ""),
    )!;

  const copyStatus = () =>
    document.querySelector<HTMLElement>(".empty-archive-prompt [role='status']")!;

  it("copies the setup prompt, announces it, and resets the label", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    mocks.copyToClipboard.mockResolvedValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.querySelector(".empty-archive-prompt")?.textContent).toContain(
      "Run this in a coding agent on the computer running AgentsView.",
    );
    expect(document.querySelector(".empty-archive-prompt-text code")?.textContent).toBe(
      "agentsview agent setup",
    );
    promptButton().click();
    await vi.waitFor(() => expect(promptButton().textContent?.trim()).toBe("Copied"));
    expect(copyStatus().textContent?.trim()).toBe("Prompt copied");
    const copied = mocks.copyToClipboard.mock.calls[0]![0];
    expect(copied).toContain("on the computer running it");
    expect(copied).not.toContain("this computer");
    expect(copied).toContain("https://agentsview.io/llms.txt");
    expect(copied).toContain("`agentsview agent setup`");
    vi.advanceTimersByTime(1500);
    await tick();
    expect(promptButton().textContent?.trim()).toBe("Copy prompt");
    expect(copyStatus().textContent?.trim()).toBe("");
  });

  it("shows and announces a failed copy", async () => {
    mocks.copyToClipboard.mockResolvedValue(false);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    promptButton().click();
    await vi.waitFor(() =>
      expect(copyStatus().textContent?.trim()).toBe(
        "Couldn't copy. Select the prompt and copy it.",
      ),
    );
    expect(copyStatus().classList.contains("kit-sr-only")).toBe(false);
    expect(promptButton().textContent?.trim()).toBe("Copy prompt");
  });

  it("schedules no label reset when the copy finishes after the page closes", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    let finishCopy!: (ok: boolean) => void;
    mocks.copyToClipboard.mockReturnValue(new Promise((resolve) => (finishCopy = resolve)));
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    promptButton().click();
    unmount(component);
    component = null;
    const timersAfterUnmount = vi.getTimerCount();
    finishCopy(true);
    await Promise.resolve();
    await Promise.resolve();
    expect(vi.getTimerCount()).toBe(timersAfterUnmount);
  });

  it("names the server and leaves out the local setup prompt on a remote connection", async () => {
    vi.spyOn(runtime, "isRemoteConnection").mockReturnValue(true);
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
    expect(document.querySelector("#empty-archive-detected")?.textContent?.trim()).toBe(
      "Detected on the server",
    );
    expect(document.body.textContent).not.toContain("Set up with your coding agent");
  });

  it.each(["192.0.2.10", "agentsview.example.com", ""])(
    "treats direct same-origin access at %j as remote when no Remote URL is saved",
    async (hostname) => {
      Object.defineProperty(window, "location", {
        value: { ...originalLocation, hostname },
        configurable: true,
        writable: true,
      });
      expect(runtime.isRemoteConnection()).toBe(false);
      component = mount(EmptyArchivePanel, { target: document.body });
      await tick();
      expect(document.querySelector("#empty-archive-detected")?.textContent?.trim()).toBe(
        "Detected on the server",
      );
      expect(document.body.textContent).not.toContain("Set up with your coding agent");
    },
  );

  it.each(["127.0.0.1", "[::1]", "tauri.localhost"])(
    "uses machine-neutral wording and shows host-directed setup guidance on loopback origin %s",
    async (hostname) => {
      Object.defineProperty(window, "location", {
        value: { ...originalLocation, hostname },
        configurable: true,
        writable: true,
      });
      expect(runtime.isRemoteConnection()).toBe(false);
      component = mount(EmptyArchivePanel, { target: document.body });
      await tick();
      expect(document.querySelector("#empty-archive-detected")?.textContent?.trim()).toBe(
        "Detected agents",
      );
      expect(document.body.textContent).not.toContain("this computer");
      expect(document.body.textContent).toContain(
        "Run this in a coding agent on the computer running AgentsView.",
      );
    },
  );

  function setHostname(hostname: string): void {
    Object.defineProperty(window, "location", {
      value: { ...originalLocation, hostname },
      configurable: true,
      writable: true,
    });
  }

  async function mountPanel(): Promise<void> {
    component = mount(EmptyArchivePanel, { target: document.body });
    await tick();
  }

  function detectedHeading(): string | undefined {
    return document.querySelector("#empty-archive-detected")?.textContent?.trim();
  }

  it("shows the setup prompt in a host app tab of its own local server", async () => {
    vi.stubGlobal("__KIT_UI_HOST_LOCAL_APP__", true);
    setHostname("app.example.invalid");
    await mountPanel();
    expect(detectedHeading()).toBe("Detected agents");
    expect(document.body.textContent).toContain("Set up with your coding agent");
    expect(document.body.textContent).not.toContain("on the server");
  });

  it("lets a saved Remote URL override the host app's local signal", async () => {
    vi.stubGlobal("__KIT_UI_HOST_LOCAL_APP__", true);
    setHostname("app.example.invalid");
    vi.spyOn(runtime, "isRemoteConnection").mockReturnValue(true);
    await mountPanel();
    expect(detectedHeading()).toBe("Detected on the server");
    expect(document.body.textContent).not.toContain("Set up with your coding agent");
  });

  it.each(["app.example.invalid", "viewer.example.invalid"])(
    "treats private origin %s as remote without the host app's local signal",
    async (hostname) => {
      setHostname(hostname);
      await mountPanel();
      expect(detectedHeading()).toBe("Detected on the server");
      expect(document.body.textContent).not.toContain("Set up with your coding agent");
    },
  );

  it.each(["127.0.0.1", "127.0.1.1", "localhost."])(
    "keeps the prompt at loopback origin %s without a host signal, since a forward there looks the same",
    async (hostname) => {
      setHostname(hostname);
      await mountPanel();
      expect(detectedHeading()).toBe("Detected agents");
      expect(document.body.textContent).toContain("Set up with your coding agent");
    },
  );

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
