import { cleanup, fireEvent, render, within } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";

import SyncSettings from "./SyncSettings.svelte";
import { settings } from "../../stores/settings.svelte.js";
import { initI18n } from "../../i18n/index.js";

function group(name: string): HTMLElement {
  return document.body.querySelector<HTMLElement>(`[role="radiogroup"][aria-label="${name}"]`)!;
}

function options(name: string): string[] {
  return within(group(name))
    .getAllByRole("radio")
    .map((radio) => radio.textContent?.trim() ?? "");
}

describe("SyncSettings", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    initI18n();
    settings.syncInterval = "5s";
    settings.backgroundSyncInterval = "10m0s";
    settings.syncIdleAfter = "30m0s";
    settings.readOnly = false;
    settings.saving = false;
    settings.saveError = null;
  });

  afterEach(() => {
    cleanup();
  });

  it("offers fixed choices and explains when background syncing stops", async () => {
    render(SyncSettings);

    expect(options("While open")).toEqual(["1 sec", "5 sec", "30 sec", "1 min"]);
    expect(options("When nobody is watching")).toEqual([
      "Same as open",
      "1 min",
      "5 min",
      "10 min",
    ]);
    expect(
      within(group("While open"))
        .getByRole("radio", { name: "5 sec" })
        .getAttribute("aria-checked"),
    ).toBe("true");
    expect(document.body.textContent).toContain(
      "Background syncing stops after 30 minutes without use.",
    );
    settings.syncIdleAfter = "0s";
    await Promise.resolve();
    expect(document.body.textContent).not.toContain("Background syncing stops");
  });

  it.each([
    { pause: "1m0s", expected: ["Same as open", "1 min"] },
    { pause: "5m0s", expected: ["Same as open", "1 min", "5 min"] },
    { pause: "10m0s", expected: ["Same as open", "1 min", "5 min", "10 min"] },
    { pause: "0s", expected: ["Same as open", "1 min", "5 min", "10 min"] },
  ])("limits background choices with inactivity pause $pause", ({ pause, expected }) => {
    settings.syncIdleAfter = pause;
    settings.backgroundSyncInterval = "0s";
    render(SyncSettings);

    expect(options("When nobody is watching")).toEqual(expected);
  });

  it("saves each row's choice as duration text", async () => {
    const save = vi.spyOn(settings, "save").mockImplementation(async (patch) => {
      if (patch.background_sync_interval)
        settings.backgroundSyncInterval = patch.background_sync_interval;
      return true;
    });
    render(SyncSettings);

    await fireEvent.click(within(group("While open")).getByRole("radio", { name: "30 sec" }));
    expect(save).toHaveBeenLastCalledWith({ sync_interval: "30s" });

    await fireEvent.click(
      within(group("When nobody is watching")).getByRole("radio", { name: "Same as open" }),
    );
    expect(save).toHaveBeenLastCalledWith({ background_sync_interval: "0s" });
    await fireEvent.click(
      within(group("When nobody is watching")).getByRole("radio", { name: "1 min" }),
    );
    expect(save).toHaveBeenLastCalledWith({ background_sync_interval: "1m0s" });
    await fireEvent.click(
      within(group("When nobody is watching")).getByRole("radio", { name: "10 min" }),
    );
    expect(save).toHaveBeenLastCalledWith({ background_sync_interval: "10m0s" });
  });

  it("shows a saved value outside the choices as its own option", () => {
    settings.syncInterval = "2s";
    render(SyncSettings);

    const extra = within(group("While open")).getByRole("radio", { name: "2s" });
    expect(extra.getAttribute("aria-checked")).toBe("true");
  });

  it("keeps a saved background interval visible when the pause caps choices", () => {
    settings.syncIdleAfter = "5m0s";
    settings.backgroundSyncInterval = "10m0s";
    render(SyncSettings);

    expect(options("When nobody is watching")).toEqual(["Same as open", "1 min", "5 min", "10m0s"]);
    expect(
      within(group("When nobody is watching"))
        .getByRole("radio", { name: "10m0s" })
        .getAttribute("aria-checked"),
    ).toBe("true");
  });

  it("shows the server's reason under the row that failed", async () => {
    vi.spyOn(settings, "save").mockImplementation(async () => {
      settings.saveError = "sync_interval must not be negative";
      return false;
    });
    render(SyncSettings);

    await fireEvent.click(within(group("While open")).getByRole("radio", { name: "1 sec" }));

    const alert = document.body.querySelector('[role="alert"]');
    expect(alert?.textContent).toBe("sync_interval must not be negative");
    expect(group("While open").parentElement?.contains(alert)).toBe(true);
  });

  it("disables both rows on a read-only server", () => {
    settings.readOnly = true;
    render(SyncSettings);

    for (const radio of document.body.querySelectorAll<HTMLButtonElement>('[role="radio"]')) {
      expect(radio.disabled).toBe(true);
    }
  });
});
