import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { composingKeydowns } from "../../test/ime.js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";

import PrivacyStorageSettings from "./PrivacyStorageSettings.svelte";
import { MetadataService, SettingsService } from "../../api/generated/index";
import { settings } from "../../stores/settings.svelte.js";
import { sync } from "../../stores/sync.svelte.js";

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

type Saved = {
  archive_content: "full" | "transcripts" | "usage";
  result_content_blocked_categories: string[];
  sync_include_cwd_prefixes: string[];
};

const DEFAULTS: Saved = {
  archive_content: "full",
  result_content_blocked_categories: ["Read", "Glob"],
  sync_include_cwd_prefixes: [],
};

function response(saved: Saved, restartRequired: boolean) {
  return {
    ...saved,
    restart_required: restartRequired,
    restart_supported: true,
    agent_dirs: {},
    chart_palette: "agentsview",
    tool_result_images: "keep",
    github_configured: false,
    host: "127.0.0.1",
    port: 8080,
    read_only: false,
    require_auth: false,
    terminal: { mode: "auto" },
  };
}

function setSaved(saved: Partial<Saved>) {
  const s = { ...DEFAULTS, ...saved };
  settings.archiveContent = s.archive_content;
  settings.resultContentBlockedCategories = s.result_content_blocked_categories;
  settings.syncIncludeCwdPrefixes = s.sync_include_cwd_prefixes;
}

function pendingText(container: HTMLElement): string {
  return container.querySelector(".pending")?.textContent ?? "";
}

describe("PrivacyStorageSettings", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    setSaved({});
    settings.readOnly = false;
    settings.saving = false;
    settings.saveError = null;
    settings.restartSupported = true;
    settings.restartRequired = false;
  });

  afterEach(() => {
    cleanup();
  });

  it("keeps image controls available with an API 55 settings response", async () => {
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
    await settings.load();
    const { getByRole, getByText, queryByRole, queryByText } = render(PrivacyStorageSettings);
    expect(getByText("Tool-result images")).toBeTruthy();
    expect(getByRole("radiogroup", { name: "When saving" })).toBeTruthy();
    expect(queryByRole("radio", { name: "Full" })).toBeNull();
    expect(queryByText("Projects")).toBeNull();
    expect(queryByText("Pending changes")).toBeNull();
  });

  it("clears pending changes when reverted or discarded", async () => {
    const { container, getByRole } = render(PrivacyStorageSettings);
    expect(container.querySelector(".pending")).toBeNull();

    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    expect(container.querySelector(".pending")).not.toBeNull();
    await fireEvent.click(getByRole("radio", { name: "Full" }));
    expect(container.querySelector(".pending")).toBeNull();

    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    await fireEvent.click(getByRole("button", { name: "Discard" }));
    expect(getByRole("radio", { name: "Full" }).getAttribute("aria-checked")).toBe("true");
    expect(container.querySelector(".pending")).toBeNull();
    expect(settingsService.putApiV1Settings).not.toHaveBeenCalled();
  });

  it("explains pending content, category, and folder changes", async () => {
    const { container, getByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    expect(pendingText(container)).toContain("Full Resync removes what this setting excludes");
    expect(pendingText(container)).not.toContain("previously stored text");
    await fireEvent.click(getByRole("radio", { name: "Usage only" }));
    expect(pendingText(container)).toContain("Full Resync removes what this setting excludes");
    expect(pendingText(container)).toContain(
      "Search can still find previously stored text until a sync rewrites the session",
    );
    await fireEvent.click(getByRole("radio", { name: "Full" }));
    setSaved({ archive_content: "transcripts" });
    await fireEvent.click(getByRole("radio", { name: "Full" }));
    expect(pendingText(container)).toContain(
      "Full Resync restores content only in sessions it reads again from source files.",
    );
    await fireEvent.click(getByRole("checkbox", { name: "Bash" }));
    expect(pendingText(container)).toContain(
      "Stored results stay until a sync rewrites the session, which an ordinary sync can do. Full Resync removes them only from sessions it reads again.",
    );
    expect(pendingText(container)).toContain(
      "Sessions it only copies, such as ones outside your chosen folders or with missing source files, keep them.",
    );
    await fireEvent.click(getByRole("checkbox", { name: "Read" }));
    expect(pendingText(container)).toContain(
      "Full Resync restores older ones only in sessions it reads again from source files.",
    );
    await fireEvent.click(getByRole("radio", { name: "Chosen folders" }));
    await fireEvent.input(getByRole("textbox", { name: "Folder to add" }), {
      target: { value: "/work/a" },
    });
    expect(pendingText(container)).toContain(
      "After restart, local sessions are collected from allowed folders",
    );
    expect(pendingText(container)).toContain(
      "Stored local sessions outside them stay but stop updating",
    );
    expect(settingsService.putApiV1Settings).not.toHaveBeenCalled();
  });

  it("waits for the word before adding a typed folder", async () => {
    const { getByRole } = render(PrivacyStorageSettings);
    await fireEvent.click(getByRole("radio", { name: "Chosen folders" }));
    const input = getByRole("textbox", { name: "Folder to add" }) as HTMLInputElement;
    await fireEvent.input(input, { target: { value: "/work/a" } });

    for (const event of composingKeydowns("Enter")) await fireEvent(input, event);
    expect(input.value).toBe("/work/a");

    await fireEvent.keyDown(input, { key: "Enter" });
    expect((getByRole("textbox", { name: "Folder to add" }) as HTMLInputElement).value).toBe("");
  });

  it("shows a lowercase saved category as its one control and saves normalized names", async () => {
    setSaved({ result_content_blocked_categories: ["read", "mcp", "mcp_custom"] });
    settingsService.putApiV1Settings.mockResolvedValue(
      response({ ...DEFAULTS, result_content_blocked_categories: ["MCP", "Mcp_custom"] }, true),
    );
    const { getByRole } = render(PrivacyStorageSettings);

    const read = getByRole("checkbox", { name: "Read" }) as HTMLInputElement;
    expect(read.checked).toBe(true);
    expect((getByRole("checkbox", { name: "MCP" }) as HTMLInputElement).checked).toBe(true);

    await fireEvent.click(read);
    expect(read.checked).toBe(false);
    await fireEvent.click(getByRole("button", { name: "Save" }));
    expect(settingsService.putApiV1Settings).toHaveBeenCalledWith({
      result_content_blocked_categories: ["MCP", "Mcp_custom"],
    });
  });

  it("notes that only structured results are left out under Full content", async () => {
    const hint = "agents may repeat their text.";
    const { container, getByRole } = render(PrivacyStorageSettings);
    expect(container.textContent).toContain(hint);
    expect((getByRole("checkbox", { name: "Bash" }) as HTMLInputElement).disabled).toBe(false);

    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    expect(container.textContent).not.toContain(hint);
    expect((getByRole("checkbox", { name: "Bash" }) as HTMLInputElement).disabled).toBe(true);
    expect(container.textContent).toContain("including tool output an agent repeats in a message");
    expect(container.textContent).toContain("Structured tool inputs and results are left out.");
    expect(container.textContent).toContain(
      "This content setting stores no structured tool results.",
    );

    await fireEvent.click(getByRole("radio", { name: "Usage only" }));
    expect(container.textContent).toContain(
      "This content setting stores no structured tool results.",
    );
  });

  it("sends only the changed fields and offers the restart after Save", async () => {
    const saved: Saved = { ...DEFAULTS, sync_include_cwd_prefixes: ["/work/a"] };
    settingsService.putApiV1Settings.mockResolvedValue(response(saved, true));
    const { container, getByRole, findByRole, queryByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Chosen folders" }));
    expect(container.textContent).toContain("Imports, uploads, and remote pushes aren't limited.");
    expect(container.textContent).toContain(
      "Uploaded files stay stored as sent, including content excluded from the archive. Resync doesn't read them.",
    );
    expect(container.textContent).toContain("Add a folder, or collect from all folders.");
    expect((getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
    const add = getByRole("textbox", { name: "Folder to add" });
    await fireEvent.input(add, { target: { value: " /work/a " } });
    await fireEvent.click(getByRole("button", { name: "Add" }));
    expect(container.textContent).not.toContain("Add a folder, or collect from all folders.");
    expect((getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(false);
    await fireEvent.click(getByRole("button", { name: "Save" }));

    expect(settingsService.putApiV1Settings).toHaveBeenCalledWith({
      sync_include_cwd_prefixes: ["/work/a"],
    });
    expect(await findByRole("button", { name: "Restart now" })).toBeTruthy();
    expect(getByRole("status").textContent).toContain(
      "Saved changes apply after AgentsView restarts.",
    );
    expect(container.querySelector(".pending")).toBeNull();
    settingsService.putApiV1Settings.mockResolvedValue(response(DEFAULTS, false));
    await fireEvent.click(getByRole("radio", { name: "All folders" }));
    await fireEvent.click(getByRole("button", { name: "Save" }));
    expect(queryByRole("button", { name: "Restart now" })).toBeNull();
    expect(queryByRole("status")).toBeNull();
  });

  it("keeps the draft and reports the error when Save fails", async () => {
    settingsService.putApiV1Settings.mockRejectedValue(new Error("folder must be absolute"));
    const { container, getByRole, findByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Usage only" }));
    await fireEvent.click(getByRole("button", { name: "Save" }));

    expect(settingsService.putApiV1Settings).toHaveBeenCalledWith({ archive_content: "usage" });
    expect((await findByRole("alert")).textContent).toContain("folder must be absolute");
    expect(getByRole("radio", { name: "Usage only" }).getAttribute("aria-checked")).toBe("true");
    expect(container.querySelector(".pending")).not.toBeNull();
  });

  it("disables every control on a read-only server", () => {
    settings.readOnly = true;
    const { getByRole } = render(PrivacyStorageSettings);
    expect((getByRole("radio", { name: "Transcripts" }) as HTMLButtonElement).disabled).toBe(true);
    expect((getByRole("radio", { name: "Chosen folders" }) as HTMLButtonElement).disabled).toBe(
      true,
    );
    expect((getByRole("checkbox", { name: "Bash" }) as HTMLInputElement).disabled).toBe(true);
  });

  describe("update checks", () => {
    const name = "Check for updates automatically";
    const checkbox = () => screen.getByRole<HTMLInputElement>("checkbox", { name });

    const updateCheck = vi.spyOn(MetadataService, "getApiV1UpdateCheck");

    beforeEach(() => {
      sync.updateAvailable = false;
      updateCheck.mockReset().mockResolvedValue({
        update_available: true,
        current_version: "v1.0.0",
        latest_version: "v2.0.0",
      });
    });

    afterEach(() => {
      sync.updateAvailable = false;
      sync.latestVersion = null;
    });

    it("saves the choice at once, without a pending change", async () => {
      settings.disableUpdateCheck = false;
      settingsService.putApiV1Settings.mockImplementation(async (patch: object) => ({
        ...response(DEFAULTS, false),
        ...patch,
      }));
      const { container } = render(PrivacyStorageSettings);
      expect(checkbox().checked).toBe(true);

      await fireEvent.click(checkbox());
      await vi.waitFor(() => expect(settings.disableUpdateCheck).toBe(true));
      expect(settingsService.putApiV1Settings).toHaveBeenLastCalledWith({
        disable_update_check: true,
      });
      expect(checkbox().checked).toBe(false);
      expect(container.querySelector(".pending")).toBeNull();

      await vi.waitFor(() => expect(checkbox().disabled).toBe(false));
      await fireEvent.click(checkbox());
      await vi.waitFor(() => expect(settings.disableUpdateCheck).toBe(false));
      expect(checkbox().checked).toBe(true);
    });

    it("returns to the saved choice when saving fails", async () => {
      settings.disableUpdateCheck = false;
      settingsService.putApiV1Settings.mockRejectedValue(new Error("disk full"));
      render(PrivacyStorageSettings);

      await fireEvent.click(checkbox());
      await vi.waitFor(() => expect(settings.saveError).toBe("disk full"));
      await vi.waitFor(() => expect(checkbox().checked).toBe(true));
    });

    describe("in a page opened with checks off", () => {
      beforeEach(() => {
        settings.disableUpdateCheck = true;
        settingsService.putApiV1Settings.mockImplementation(async (patch: object) => ({
          ...response(DEFAULTS, false),
          ...patch,
        }));
      });

      async function toggle() {
        await fireEvent.click(checkbox());
        await vi.waitFor(() => expect(checkbox().disabled).toBe(false));
      }

      it("checks once checks are turned on, but not when turned off", async () => {
        render(PrivacyStorageSettings);

        await toggle();
        await vi.waitFor(() => expect(sync.updateAvailable).toBe(true));
        expect(sync.latestVersion).toBe("v2.0.0");
        expect(updateCheck).toHaveBeenCalledTimes(1);

        await toggle();
        expect(settings.disableUpdateCheck).toBe(true);
        expect(updateCheck).toHaveBeenCalledTimes(1);
      });

      it("does not check when saving fails", async () => {
        settingsService.putApiV1Settings.mockRejectedValue(new Error("disk full"));
        render(PrivacyStorageSettings);

        await toggle();
        expect(settings.saveError).toBe("disk full");
        expect(updateCheck).not.toHaveBeenCalled();
      });

      it("leaves the check to the native updater on desktop", async () => {
        const original = sync.isDesktop;
        Object.defineProperty(sync, "isDesktop", { value: true, configurable: true });
        try {
          render(PrivacyStorageSettings);
          await toggle();
          expect(settings.disableUpdateCheck).toBe(false);
          expect(updateCheck).not.toHaveBeenCalled();
        } finally {
          Object.defineProperty(sync, "isDesktop", { value: original, configurable: true });
        }
      });
    });

    it("says a remote server's setting leaves this computer unchanged", () => {
      settings.disableUpdateCheck = false;
      localStorage.setItem("agentsview-server-url", "https://viewer.example.test");
      try {
        render(PrivacyStorageSettings);
        const hint = document.getElementById(checkbox().getAttribute("aria-describedby")!);
        expect(hint?.textContent).toContain("changes the connected server only");
      } finally {
        localStorage.removeItem("agentsview-server-url");
      }
    });

    it("is locked in read-only mode and hidden for older servers", async () => {
      settings.disableUpdateCheck = true;
      settings.readOnly = true;
      render(PrivacyStorageSettings);
      expect(checkbox().disabled).toBe(true);
      expect(checkbox().checked).toBe(false);
      cleanup();

      settings.disableUpdateCheck = null;
      render(PrivacyStorageSettings);
      expect(screen.queryByRole("checkbox", { name })).toBeNull();
    });
  });
});
