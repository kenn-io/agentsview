// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { dismissFlash } from "@kenn-io/kit-ui";
// @ts-ignore
import SettingsPage from "./SettingsPage.svelte";
import { SettingsService } from "../../api/generated/index";
import { settings } from "../../stores/settings.svelte.js";
import { sync } from "../../stores/sync.svelte.js";
import { router } from "../../stores/router.svelte.js";
import { remoteChange } from "../../stores/remoteChange.svelte.js";
import { stubPendingDesktopSave } from "../../test-support/desktop-save.js";
import { initI18n, LOCALE_STORAGE_KEY, setLocale } from "../../i18n/index.js";
import { ApiError } from "../../api/runtime.js";

vi.mock("../../api/runtime.js", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/runtime.js")>();
  return {
    ...orig,
    getAuthToken: vi.fn(() => ""),
    isRemoteConnection: vi.fn(() => false),
    setAuthToken: vi.fn(),
    setServerUrl: vi.fn(),
  };
});

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...orig,
    SettingsService: {
      getApiV1Settings: vi.fn(),
      putApiV1Settings: vi.fn(),
    },
  };
});

const settingsService = SettingsService as unknown as {
  getApiV1Settings: ReturnType<typeof vi.fn>;
  putApiV1Settings: ReturnType<typeof vi.fn>;
};

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  remoteChange.end();
  initI18n();
  settings.loading = false;
  settings.loaded = false;
  settings.needsAuth = false;
  settings.error = null;
  settings.saveError = null;
  settings.readOnly = false;
  settings.saving = false;
  router.params = {};
  dismissFlash();
});

afterEach(() => {
  dismissFlash();
  document.body.innerHTML = "";
});

describe("SettingsPage", () => {
  it.each(["language", "date-ranges", "terminal"])(
    "opens the destination for an old %s link",
    async (panel) => {
      router.params = { panel };
      settingsService.getApiV1Settings.mockResolvedValue({
        agent_dirs: {},
        chart_palette: "agentsview",
        github_configured: false,
        host: "127.0.0.1",
        port: 8080,
        read_only: false,
        require_auth: false,
        terminal: { mode: "auto" },
      });
      const component = mount(SettingsPage, { target: document.body });
      await tick();
      await tick();
      const visible = document.querySelector<HTMLElement>(".settings-panel:not([hidden])")!;
      expect(visible.textContent).toContain("Interface language");
      expect(visible.textContent).toContain("Link date ranges across pages");
      expect(visible.textContent).toContain("Launch mode");
      unmount(component);
    },
  );

  it("writes the selected panel while preserving other parameters", async () => {
    router.route = "settings";
    router.params = { source: "example" };
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, { target: document.body });
    try {
      await tick();
      await tick();
      const nav = document.querySelector(".kit-settings__nav")!;
      const button = [...nav.querySelectorAll("button")].find((item) =>
        item.textContent?.includes("Privacy & storage"),
      )!;
      button.click();
      await tick();
      expect(router.params).toMatchObject({ panel: "tool-result-images", source: "example" });
    } finally {
      unmount(component);
    }
  });

  it("follows browser navigation and shows image and cleanup controls", async () => {
    window.history.replaceState(null, "", "/settings?panel=appearance");
    window.dispatchEvent(new PopStateEvent("popstate"));
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      archive_content: "full",
      result_content_blocked_categories: ["Read", "Glob"],
      sync_include_cwd_prefixes: [],
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, { target: document.body });
    try {
      await tick();
      await tick();
      window.history.pushState(null, "", "/settings?panel=tool-result-images");
      window.dispatchEvent(new PopStateEvent("popstate"));
      await tick();
      expect(document.querySelector(".settings-panel:not([hidden])")?.textContent).toContain(
        "Session content",
      );
      const panel = document.querySelector<HTMLElement>(".settings-panel:not([hidden])")!;
      expect(panel.querySelector(".tool-image-cleanup")).not.toBeNull();
    } finally {
      unmount(component);
    }
  });

  it("opens Session Providers from the requested panel", async () => {
    router.params = { panel: "agent-directories" };
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, { target: document.body });
    try {
      await tick();
      await tick();
      expect(document.querySelector(".settings-panel:not([hidden])")?.textContent).toContain(
        "Session providers",
      );
    } finally {
      unmount(component);
    }
  });

  it("hides full resync for an archive-only database", async () => {
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    sync.serverVersion = { archive_only: true } as NonNullable<typeof sync.serverVersion>;
    const component = mount(SettingsPage, { target: document.body });
    try {
      await tick();
      await tick();
      expect(document.body.textContent).toContain("Settings");
      expect(document.querySelector('button[title="Full Resync"]')).toBeNull();
      expect(document.body.textContent).not.toContain("Full Resync");
    } finally {
      unmount(component);
      sync.serverVersion = null;
    }
  });

  it("renders browser-local settings without a worktree mappings panel", async () => {
    let resolveSettings!: (value: unknown) => void;
    settingsService.getApiV1Settings.mockReturnValue(
      new Promise((resolve) => {
        resolveSettings = resolve;
      }),
    );
    const component = mount(SettingsPage, {
      target: document.body,
    });
    await tick();

    expect(document.body.textContent).toContain("Loading settings");
    expect(document.body.textContent).not.toContain("Date ranges");

    resolveSettings({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: true,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    await tick();
    await tick();

    expect(document.body.textContent).toContain("General");
    expect(document.body.textContent).toContain("Link date ranges across pages");
    // Classification rules live on the Data page; Settings has no panel for them.
    const navLabels = Array.from(document.body.querySelectorAll(".kit-settings__nav button")).map(
      (button) => button.textContent ?? "",
    );
    expect(navLabels.some((label) => label.includes("General"))).toBe(true);
    expect(navLabels.some((label) => label.includes("Worktree mappings"))).toBe(false);
    expect(document.body.textContent).not.toContain("Open Data › Rules");
    expect(document.body.textContent).not.toContain("available in local mode only");

    unmount(component);
  });

  it("persists the selected interface language for reload", async () => {
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });

    const component = mount(SettingsPage, {
      target: document.body,
    });
    await tick();
    await tick();

    expect(document.body.querySelector('select[aria-label="Interface language"]')).toBeNull();
    expect(document.body.textContent).toContain("Settings");

    const trigger = document.body.querySelector(
      'button[title="Interface language"]',
    ) as HTMLButtonElement | null;
    expect(trigger).toBeTruthy();

    trigger!.click();
    await tick();

    const option = Array.from(document.body.querySelectorAll('[role="option"]')).find((el) =>
      el.textContent?.includes("日本語"),
    );
    expect(option).toBeTruthy();

    (option as HTMLElement).dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
    await tick();

    expect(localStorage.getItem(LOCALE_STORAGE_KEY)).toBe("ja");
    expect(document.body.textContent).toContain("Settings");

    unmount(component);
  });

  it("groups settings and switches the visible panel", async () => {
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, {
      target: document.body,
    });
    await tick();
    await tick();

    const nav = document.body.querySelector('nav[aria-label="Settings"]');
    expect(nav).not.toBeNull();
    const searchStatus = document.body.querySelector('[role="status"]');
    expect(searchStatus).not.toBeNull();
    expect(searchStatus?.textContent?.trim()).toBe("");
    expect(nav!.textContent).toContain("Preferences");
    expect(nav!.textContent).toContain("Data");
    expect(nav!.textContent).toContain("Connections");
    expect(nav!.textContent).toContain("Session providers");
    expect(nav!.textContent).not.toContain("Agent Directories");
    const dataGroup = Array.from(nav!.querySelectorAll<HTMLElement>(".kit-settings__nav-item")).map(
      (item) =>
        item.querySelector(".kit-settings__nav-label")?.textContent?.trim() ??
        item.textContent?.trim(),
    );
    const providers = dataGroup.findIndex((label) => label?.startsWith("Session providers"));
    expect(dataGroup[providers + 1]).toMatch(/^Sync/);

    // Categories are plain names, and panel cards carry a title only.
    expect(nav!.querySelectorAll(".kit-settings__nav-item")).toHaveLength(9);
    expect(nav!.querySelector(".kit-settings__nav-icon, .kit-settings__nav-summary")).toBeNull();
    expect(document.body.querySelector(".kit-settings-section__description")).toBeNull();

    const visiblePanel = () =>
      document.body.querySelector<HTMLElement>(".settings-panel:not([hidden])");
    expect(visiblePanel()?.textContent).toContain("Appearance");

    const scroller = document.body.querySelector<HTMLElement>(".kit-settings__scroll")!;
    scroller.scrollTop = 240;

    const terminal = Array.from(nav!.querySelectorAll("button")).find((button) =>
      button.textContent?.includes("General"),
    );
    expect(terminal).toBeTruthy();
    terminal!.click();
    await tick();

    expect(visiblePanel()?.textContent).toContain("Launch mode");
    expect(visiblePanel()?.textContent).not.toContain("Block visibility");
    expect(scroller.scrollTop).toBe(0);

    unmount(component);
  });

  it.each([
    ["en", "Activity", "General"],
    ["zh-TW", "語意嵌入", "依含義搜尋"],
  ] as const)(
    "finds the moved settings for the old %s query %s",
    async (locale, query, expected) => {
      setLocale(locale);
      settingsService.getApiV1Settings.mockResolvedValue({
        agent_dirs: {},
        chart_palette: "agentsview",
        github_configured: false,
        host: "127.0.0.1",
        port: 8080,
        read_only: false,
        require_auth: false,
        terminal: { mode: "auto" },
      });
      const component = mount(SettingsPage, { target: document.body });
      await tick();
      await tick();
      const search = document.querySelector<HTMLInputElement>('input[type="search"]')!;
      search.value = query;
      search.dispatchEvent(new Event("input", { bubbles: true }));
      await tick();
      const found = document.querySelectorAll(".kit-settings__nav button");
      expect(found).toHaveLength(1);
      expect(found[0]?.textContent).toContain(expected);
      expect(
        document.querySelector(".settings-page")?.classList.contains("settings-no-results"),
      ).toBe(false);
      unmount(component);
    },
  );

  it.each([
    { query: "Reading width", panel: "Appearance", content: null },
    { query: "message layout", panel: "Appearance", content: null },
    { query: "sync interval", panel: "Sync", content: "While open" },
    { query: "nobody is watching", panel: "Sync", content: "While open" },
  ])("finds $panel by $query", async ({ query, panel, content }) => {
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
      sync_interval: "5s",
      background_sync_interval: "10m0s",
      sync_idle_after: "30m0s",
    });
    const component = mount(SettingsPage, { target: document.body });
    await tick();
    await tick();

    const search = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="Search settings"]',
    )!;
    search.value = query;
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    const nav = document.body.querySelector('nav[aria-label="Settings"]')!;
    // With no match the nav still shows the active panel (Appearance by
    // default), so the no-results state is what tells a miss apart.
    expect(
      document.body.querySelector(".settings-page")?.classList.contains("settings-no-results"),
    ).toBe(false);
    const found = nav.querySelectorAll("button");
    expect(found).toHaveLength(1);
    expect(found[0]?.textContent).toContain(panel);
    if (content) {
      expect(
        document.body.querySelector<HTMLElement>(".settings-panel:not([hidden])")?.textContent,
      ).toContain(content);
    }

    unmount(component);
  });

  it("filters settings by keywords and restores the selected panel", async () => {
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, {
      target: document.body,
    });
    await tick();
    await tick();

    const nav = document.body.querySelector('nav[aria-label="Settings"]')!;
    const terminal = Array.from(nav.querySelectorAll("button")).find((button) =>
      button.textContent?.includes("General"),
    )!;
    terminal.click();
    await tick();

    const search = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="Search settings"]',
    );
    expect(search).not.toBeNull();

    search!.value = "embeddings";
    search!.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    expect(nav.querySelectorAll("button")).toHaveLength(1);
    expect(nav.textContent).toContain("Search by meaning");

    search!.value = "no such setting";
    search!.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    expect(document.body.textContent).toContain("No matching settings");
    expect(
      document.body.querySelector(".settings-page")?.classList.contains("settings-no-results"),
    ).toBe(true);

    settings.loading = true;
    await tick();
    settings.loading = false;
    settings.loaded = true;
    await tick();

    expect(
      document.body.querySelector(".settings-page")?.classList.contains("settings-no-results"),
    ).toBe(true);
    expect(document.body.querySelector(".kit-settings__panel")).not.toBeNull();

    const restoredSearch = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="Search settings"]',
    )!;
    const restoredNav = document.body.querySelector('nav[aria-label="Settings"]')!;
    restoredSearch.value = "";
    restoredSearch.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    expect(restoredNav.querySelectorAll("button")).toHaveLength(9);
    expect(
      document.body.querySelector(".settings-page")?.classList.contains("settings-no-results"),
    ).toBe(false);
    expect(restoredNav.querySelector('[aria-current="true"]')?.textContent).toContain("General");

    unmount(component);
  });

  it("finds Privacy & storage by its search keywords", async () => {
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
      tool_result_images: "keep",
    });
    const component = mount(SettingsPage, { target: document.body });
    await tick();
    await tick();

    // The words that found the image and archive settings find this panel.
    const nav = document.body.querySelector('nav[aria-label="Settings"]')!;
    const search = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="Search settings"]',
    )!;
    for (const word of ["archive", "retention", "placeholders", "images", "folders"]) {
      search.value = word;
      search.dispatchEvent(new Event("input", { bubbles: true }));
      await tick();
      const labels = Array.from(nav.querySelectorAll("button")).map((b) => b.textContent ?? "");
      expect(
        labels.some((label) => label.includes("Privacy & storage")),
        word,
      ).toBe(true);
    }

    unmount(component);
  });

  it("lists Recall after Search by meaning and finds it by keyword", async () => {
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
      tool_result_images: "keep",
    });
    const component = mount(SettingsPage, { target: document.body });
    await tick();
    await tick();

    const nav = document.body.querySelector('nav[aria-label="Settings"]')!;
    const labels = () =>
      Array.from(nav.querySelectorAll<HTMLElement>(".kit-settings__nav-item")).map(
        (item) =>
          item.querySelector(".kit-settings__nav-label")?.textContent?.trim() ??
          item.textContent?.trim() ??
          "",
      );
    const all = labels();
    const meaning = all.findIndex((label) => label.startsWith("Search by meaning"));
    expect(all[meaning + 1]).toMatch(/^Recall/);

    const search = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="Search settings"]',
    )!;
    search.value = "ollama";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();
    expect(labels().some((label) => label.startsWith("Recall"))).toBe(true);

    unmount(component);
  });

  it("preserves a terminal draft while switching panels", async () => {
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, {
      target: document.body,
    });
    await tick();
    await tick();

    const nav = document.body.querySelector('nav[aria-label="Settings"]')!;
    const terminal = Array.from(nav.querySelectorAll("button")).find((button) =>
      button.textContent?.includes("General"),
    )!;
    terminal.click();
    await tick();

    const customMode = Array.from(
      document.body.querySelectorAll<HTMLElement>('[role="radio"]'),
    ).find((control) => control.textContent?.includes("Custom"));
    expect(customMode).toBeTruthy();
    customMode!.click();
    await tick();

    const binary = document.body.querySelector<HTMLInputElement>("#terminal-bin")!;
    binary.value = "/usr/bin/kitty";
    binary.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    const search = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="Search settings"]',
    )!;
    search.value = "no such setting";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();
    expect(document.body.textContent).toContain("No matching settings");
    expect(
      document.body.querySelector(".settings-page")?.classList.contains("settings-no-results"),
    ).toBe(true);
    expect(document.body.querySelector("#terminal-bin")).toBe(binary);

    search.value = "";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    const appearance = Array.from(nav.querySelectorAll("button")).find((button) =>
      button.textContent?.includes("Appearance"),
    )!;
    appearance.click();
    await tick();
    terminal.click();
    await tick();

    expect(document.body.querySelector<HTMLInputElement>("#terminal-bin")?.value).toBe(
      "/usr/bin/kitty",
    );

    unmount(component);
  });

  it("searches localized keywords and localizes the clear control", async () => {
    setLocale("zh-CN");
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, {
      target: document.body,
    });
    await tick();
    await tick();

    const search = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="搜索设置"]',
    )!;
    search.value = "向量";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    const nav = document.body.querySelector('nav[aria-label="设置"]')!;
    expect(nav.querySelectorAll("button")).toHaveLength(1);
    expect(nav.textContent).toContain("按含义搜索");
    expect(document.body.querySelector('button[aria-label="清除搜索"]')).not.toBeNull();

    search.value = "vectors";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    expect(nav.querySelectorAll("button")).toHaveLength(1);
    expect(nav.textContent).toContain("按含义搜索");
    expect(document.body.querySelector('[role="status"]')?.textContent).toContain(
      "显示：按含义搜索",
    );

    unmount(component);
  });

  it("matches localized search terms without requiring accents", async () => {
    setLocale("fr");
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, {
      target: document.body,
    });
    await tick();
    await tick();

    const search = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="Rechercher dans les paramètres"]',
    )!;
    search.value = "parametres";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    const nav = document.body.querySelector('nav[aria-label="Paramètres"]')!;
    expect(nav.querySelectorAll("button")).toHaveLength(1);
    expect(nav.textContent).toContain("Général");

    unmount(component);
  });
});

describe("SettingsPage in Spanish", () => {
  it("renders the settings chrome and language picker in Spanish", async () => {
    setLocale("es");
    settingsService.getApiV1Settings.mockResolvedValue({
      agent_dirs: {},
      chart_palette: "agentsview",
      github_configured: false,
      host: "127.0.0.1",
      port: 8080,
      read_only: false,
      require_auth: false,
      terminal: { mode: "auto" },
    });
    const component = mount(SettingsPage, {
      target: document.body,
    });
    await tick();
    await tick();

    expect(document.body.textContent).toContain("Configuración");
    expect(document.body.querySelector('nav[aria-label="Configuración"]')).not.toBeNull();
    const trigger = document.body.querySelector<HTMLButtonElement>(
      'button[title="Idioma de la interfaz"]',
    );
    expect(trigger).not.toBeNull();
    expect(trigger!.textContent).toContain("Español");

    const search = document.body.querySelector<HTMLInputElement>(
      'input[type="search"][aria-label="Buscar en la configuración"]',
    )!;
    search.value = "idioma";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();

    const nav = document.body.querySelector('nav[aria-label="Configuración"]')!;
    expect(nav.querySelectorAll("button")).toHaveLength(1);
    expect(nav.textContent).toContain("General");

    unmount(component);
  });
});

describe("SettingsPage authentication prompt", () => {
  it("saves a remote server's new auth token before reloading", async () => {
    const runtime = await import("../../api/runtime.js");
    vi.mocked(runtime.isRemoteConnection).mockReturnValue(true);
    localStorage.setItem("agentsview-server-url", "https://remote.example.test");
    settingsService.getApiV1Settings.mockRejectedValue(new ApiError(401, "unauthorized"));
    const setAuthToken = vi.mocked(runtime.setAuthToken);
    const { invoke, reload, finishSave } = stubPendingDesktopSave();
    const component = mount(SettingsPage, { target: document.body });
    try {
      await vi.waitFor(() => expect(document.querySelector(".auth-btn")).not.toBeNull());
      const input = document.querySelector<HTMLInputElement>(".auth-field input")!;
      input.value = "fresh-token";
      input.dispatchEvent(new Event("input", { bubbles: true }));
      await tick();
      document.querySelector<HTMLButtonElement>(".auth-btn")!.click();

      await vi.waitFor(() => expect(invoke).toHaveBeenCalledOnce());
      expect(invoke).toHaveBeenCalledWith("persist_remote_selection", {
        selection: { serverUrl: "https://remote.example.test", token: "fresh-token" },
      });
      await tick();
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(reload).not.toHaveBeenCalled();
      expect(setAuthToken).not.toHaveBeenCalled();
      const disconnect = document.querySelector<HTMLButtonElement>(".auth-disconnect")!;
      expect(document.querySelector<HTMLButtonElement>(".auth-btn")!.disabled).toBe(true);
      expect(disconnect.disabled).toBe(true);
      disconnect.click();
      input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
      await tick();
      expect(invoke).toHaveBeenCalledOnce();

      finishSave();
      await vi.waitFor(() => expect(reload).toHaveBeenCalledOnce());
      expect(setAuthToken).toHaveBeenCalledWith("fresh-token");
    } finally {
      unmount(component);
      vi.mocked(runtime.isRemoteConnection).mockReturnValue(false);
    }
  });

  it("ignores authentication while a disconnect is saving", async () => {
    const runtime = await import("../../api/runtime.js");
    vi.mocked(runtime.isRemoteConnection).mockReturnValue(true);
    localStorage.setItem("agentsview-server-url", "https://remote.example.test");
    settingsService.getApiV1Settings.mockRejectedValue(new ApiError(401, "unauthorized"));
    const { invoke, reload, finishSave } = stubPendingDesktopSave();
    const component = mount(SettingsPage, { target: document.body });
    try {
      await vi.waitFor(() => expect(document.querySelector(".auth-btn")).not.toBeNull());
      const input = document.querySelector<HTMLInputElement>(".auth-field input")!;
      input.value = "fresh-token";
      input.dispatchEvent(new Event("input", { bubbles: true }));
      await tick();
      document.querySelector<HTMLButtonElement>(".auth-disconnect")!.click();
      await tick();

      const authenticate = document.querySelector<HTMLButtonElement>(".auth-btn")!;
      expect(authenticate.disabled).toBe(true);
      authenticate.click();
      input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
      await tick();
      expect(invoke).toHaveBeenCalledOnce();
      expect(invoke).toHaveBeenCalledWith("persist_remote_selection", {
        selection: { serverUrl: "", token: "" },
      });

      finishSave();
      await vi.waitFor(() => expect(settingsService.getApiV1Settings).toHaveBeenCalledTimes(2));
      expect(invoke).toHaveBeenCalledOnce();
      expect(reload).not.toHaveBeenCalled();
    } finally {
      unmount(component);
      vi.mocked(runtime.isRemoteConnection).mockReturnValue(false);
    }
  });
});
