import { afterEach, expect, it, vi } from "vite-plus/test";
import { tick } from "svelte";

function desktop(invoke: ReturnType<typeof vi.fn>) {
  vi.stubGlobal("__AGENTSVIEW_DESKTOP_SETTINGS__", true);
  vi.stubGlobal("__TAURI__", { core: { invoke } });
}

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  localStorage.clear();
  vi.resetModules();
});

it("restores the UI on a fresh port without depending on successful local storage writes", async () => {
  const prefs = {
    theme: "dark",
    themeName: "slate",
    highContrast: "true",
    sidebarWidth: "375",
    messageLayout: "compact",
    readingWidth: "full",
    readProgress: JSON.stringify({
      version: 2,
      sessions: { one: { token: "rev", ordinal: 7, touched_at: 1 } },
    }),
  };
  const invoke = vi
    .fn()
    .mockResolvedValueOnce({ ...prefs })
    .mockResolvedValue(undefined);
  desktop(invoke);
  localStorage.setItem("agentsview-auth-token", "local-only");
  vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
    throw new Error("quota");
  });
  const { flushDesktopPreferences } = await import("./desktopPreferences.js");
  const { ui } = await import("../stores/ui.svelte.js");
  const { readProgress } = await import("../stores/read-progress.svelte.js");
  await tick();
  expect(ui.themeMode).toBe("dark");
  expect(ui.highContrast).toBe(true);
  expect(document.documentElement.dataset.kitTheme).toBe("slate");
  expect(ui.sidebarWidth).toBe(375);
  expect(ui.messageLayout).toBe("compact");
  expect(ui.readingWidth).toBe("full");
  expect(readProgress.get("one")?.ordinal).toBe(7);
  vi.spyOn(Date, "now").mockReturnValue(42);
  ui.setSidebarWidth(390);
  readProgress.advanceOrdinal("one", 11);
  await tick();
  await flushDesktopPreferences();
  expect(invoke).toHaveBeenLastCalledWith("persist_desktop_preferences", {
    preferences: {
      ...prefs,
      sidebarWidth: "390",
      readProgress: JSON.stringify({
        version: 2,
        sessions: { one: { token: "rev", ordinal: 11, touched_at: 42 } },
      }),
    },
  });
});

it("restores sidebar grouping and saves the next choice with browser storage full", async () => {
  const invoke = vi
    .fn()
    .mockResolvedValueOnce({ groupMode: "agent" })
    .mockResolvedValue(undefined);
  desktop(invoke);
  const { mount, tick, unmount } = await import("svelte");
  const { default: SessionList } = await import("../components/sidebar/SessionList.svelte");
  const { flushDesktopPreferences } = await import("./desktopPreferences.js");
  const component = mount(SessionList, { target: document.body });
  try {
    await tick();
    document.querySelector<HTMLButtonElement>(".filter-btn")!.click();
    await tick();
    const group = [...document.querySelectorAll<HTMLButtonElement>(".filter-toggle")].find(
      (button) => button.textContent?.includes("Group by agent"),
    )!;
    expect(group.classList.contains("active")).toBe(true);
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("quota");
    });
    group.click();
    await tick();
    await flushDesktopPreferences();
    expect(invoke).toHaveBeenLastCalledWith("persist_desktop_preferences", {
      preferences: expect.objectContaining({ groupMode: "none" }),
    });
  } finally {
    await unmount(component);
  }
});

it("serializes writes and coalesces rapid changes while the first snapshot is pending", async () => {
  vi.useFakeTimers();
  const first = Promise.withResolvers<void>();
  const invoke = vi
    .fn()
    .mockResolvedValueOnce(null)
    .mockReturnValueOnce(first.promise)
    .mockResolvedValue(undefined);
  desktop(invoke);
  const { rememberPreference, flushDesktopPreferences } = await import("./desktopPreferences.js");
  rememberPreference("groupMode", "project");
  await vi.advanceTimersByTimeAsync(500);
  for (let width = 260; width <= 385; width++) rememberPreference("sidebarWidth", String(width));
  await vi.advanceTimersByTimeAsync(500);
  expect(invoke).toHaveBeenCalledTimes(2);
  first.resolve();
  await flushDesktopPreferences();
  expect(invoke).toHaveBeenCalledTimes(3);
  expect(invoke).toHaveBeenLastCalledWith("persist_desktop_preferences", {
    preferences: { groupMode: "project", sidebarWidth: "385" },
  });
});

it("does not replace unreadable preferences with defaults", async () => {
  vi.spyOn(console, "warn").mockImplementation(() => {});
  const invoke = vi.fn().mockRejectedValue(new Error("unreadable"));
  desktop(invoke);
  const { rememberPreference, flushDesktopPreferences } = await import("./desktopPreferences.js");
  rememberPreference("sidebarWidth", "280");
  await flushDesktopPreferences();
  expect(invoke).toHaveBeenCalledOnce();
});
