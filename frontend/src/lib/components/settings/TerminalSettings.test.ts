import { cleanup, fireEvent, render } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";

import TerminalSettings from "./TerminalSettings.svelte";
import { ConfigService } from "../../api/generated/index";
import { ApiError } from "../../api/runtime.js";
import { settings } from "../../stores/settings.svelte.js";

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...orig,
    ConfigService: {
      postApiV1ConfigTerminal: vi.fn(),
    },
  };
});

const configService = ConfigService as unknown as {
  postApiV1ConfigTerminal: ReturnType<typeof vi.fn>;
};

describe("TerminalSettings", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    history.replaceState(null, "");
    settings.terminal = { mode: "auto" };
    settings.saving = false;
  });

  afterEach(() => {
    cleanup();
  });

  it.each(["auto", "custom", "clipboard"])("hands off and restores a %s draft", async (mode) => {
    settings.terminal = { mode: mode === "auto" ? "custom" : "auto" };
    const first = render(TerminalSettings);
    const labels: Record<string, string> = {
      auto: "Auto-detect",
      custom: "Custom",
      clipboard: "Clipboard only",
    };
    await fireEvent.click(first.getByRole("radio", { name: labels[mode] }));
    first.component.handOffDraft();
    expect(history.state.terminalDraft).toMatchObject({ mode });
    first.unmount();
    const restored = render(TerminalSettings);
    expect(restored.getByRole("radio", { name: labels[mode] }).getAttribute("aria-checked")).toBe(
      "true",
    );
    expect(restored.getByRole("button", { name: "Save" })).toBeTruthy();
    expect(history.state).toBeNull();
  });

  it.each([
    { mode: "custom", bin: 4, args: "" },
    { mode: "other", bin: "x", args: "" },
    { mode: "custom", bin: "x" },
  ])("ignores invalid drafts", (value) => {
    history.replaceState({ terminalDraft: value, other: "kept" }, "");
    const view = render(TerminalSettings);
    expect(view.queryByRole("button", { name: "Save" })).toBeNull();
    expect(history.state).toEqual({ other: "kept" });
  });

  it("ignores a draft equal to saved settings", () => {
    history.replaceState({ terminalDraft: { mode: "auto", bin: "", args: "" } }, "");
    const view = render(TerminalSettings);
    expect(view.queryByRole("button", { name: "Save" })).toBeNull();
    expect(history.state).toBeNull();
  });

  it("clears the dirty state when edits are reverted", async () => {
    const view = render(TerminalSettings);
    await fireEvent.click(view.getByRole("radio", { name: "Clipboard only" }));
    expect(view.getByRole("button", { name: "Save" })).toBeTruthy();
    await fireEvent.click(view.getByRole("radio", { name: "Auto-detect" }));
    expect(view.queryByRole("button", { name: "Save" })).toBeNull();
    view.component.handOffDraft();
    expect(history.state).toBeNull();
  });

  it("shows why a refused save failed and keeps the edited choice", async () => {
    configService.postApiV1ConfigTerminal.mockRejectedValue(
      new ApiError(500, "save terminal config: config.toml is read-only"),
    );
    const load = vi.spyOn(settings, "load");
    const { getByRole, findByText } = render(TerminalSettings);

    await fireEvent.click(getByRole("radio", { name: "Clipboard only" }));
    await fireEvent.click(getByRole("button", { name: "Save" }));

    expect(await findByText("save terminal config: config.toml is read-only")).toBeTruthy();
    expect(getByRole("radio", { name: "Clipboard only" }).getAttribute("aria-checked")).toBe(
      "true",
    );
    expect(getByRole("button", { name: "Save" })).toBeTruthy();
    expect(load).not.toHaveBeenCalled();
  });
});
