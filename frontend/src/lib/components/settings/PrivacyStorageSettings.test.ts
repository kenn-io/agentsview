import { cleanup, fireEvent, render } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";

import PrivacyStorageSettings from "./PrivacyStorageSettings.svelte";
import { SettingsService } from "../../api/generated/index";
import { settings } from "../../stores/settings.svelte.js";

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...orig,
    SettingsService: {
      putApiV1Settings: vi.fn(),
    },
  };
});

const settingsService = SettingsService as unknown as {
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

  it("shows no pending changes until the draft differs", async () => {
    const { container, getByRole } = render(PrivacyStorageSettings);
    expect(container.querySelector(".pending")).toBeNull();

    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    expect(container.querySelector(".pending")).not.toBeNull();
    await fireEvent.click(getByRole("radio", { name: "Full" }));
    expect(container.querySelector(".pending")).toBeNull();
  });

  it("explains narrower and usage-only content before Save", async () => {
    const { container, getByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    expect(pendingText(container)).toContain("Full Resync removes what this setting excludes");
    expect(pendingText(container)).not.toContain("search no longer finds text");

    await fireEvent.click(getByRole("radio", { name: "Usage only" }));
    expect(pendingText(container)).toContain("Full Resync removes what this setting excludes");
    expect(pendingText(container)).toContain("search no longer finds text in stored sessions");
    expect(settingsService.putApiV1Settings).not.toHaveBeenCalled();
  });

  it("explains wider content before Save", async () => {
    setSaved({ archive_content: "usage" });
    const { container, getByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Full" }));
    expect(pendingText(container)).toContain(
      "Full Resync restores content only in sessions it reads again from source files.",
    );
  });

  it("explains blocked tool kinds added and removed", async () => {
    const { container, getByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("checkbox", { name: "Bash" }));
    expect(pendingText(container)).toContain(
      "Sessions it only copies, such as ones outside your chosen folders or with missing source files, keep them.",
    );
    expect(pendingText(container)).not.toContain("New results are kept.");

    await fireEvent.click(getByRole("checkbox", { name: "Read" }));
    expect(pendingText(container)).toContain(
      "Full Resync restores older ones only in sessions it reads again from source files.",
    );
  });

  it("explains retained results when Transcripts becomes Full with Bash blocked", async () => {
    setSaved({ archive_content: "transcripts" });
    settingsService.putApiV1Settings.mockResolvedValue(
      response(
        {
          ...DEFAULTS,
          result_content_blocked_categories: ["Read", "Glob", "Bash"],
        },
        true,
      ),
    );
    const { container, getByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Full" }));
    await fireEvent.click(getByRole("checkbox", { name: "Bash" }));
    expect(pendingText(container)).toContain(
      "Full Resync restores content only in sessions it reads again from source files.",
    );
    expect(pendingText(container)).toContain("Stored results stay until Full Resync");

    await fireEvent.click(getByRole("button", { name: "Save" }));
    expect(settingsService.putApiV1Settings).toHaveBeenCalledWith({
      archive_content: "full",
      result_content_blocked_categories: ["Read", "Glob", "Bash"],
    });
  });

  it("lists a saved category outside the known kinds, checked, by its normalized name", async () => {
    setSaved({ result_content_blocked_categories: ["Read", "mcp_custom"] });
    const { getByRole } = render(PrivacyStorageSettings);
    expect((getByRole("checkbox", { name: "Mcp_custom" }) as HTMLInputElement).checked).toBe(true);
  });

  it("shows a lowercase saved category as its one control and saves normalized names", async () => {
    setSaved({ result_content_blocked_categories: ["read", "Glob", "mcp_custom"] });
    settingsService.putApiV1Settings.mockResolvedValue(
      response({ ...DEFAULTS, result_content_blocked_categories: ["Glob", "Mcp_custom"] }, true),
    );
    const { getAllByRole, getByRole } = render(PrivacyStorageSettings);

    const matches = getAllByRole("checkbox", { name: /^read$/i });
    expect(matches).toHaveLength(1);
    const read = matches[0] as HTMLInputElement;
    expect(read.checked).toBe(true);

    await fireEvent.click(read);
    expect(read.checked).toBe(false);
    await fireEvent.click(getByRole("button", { name: "Save" }));
    expect(settingsService.putApiV1Settings).toHaveBeenCalledWith({
      result_content_blocked_categories: ["Glob", "Mcp_custom"],
    });
  });

  it("shows a saved MCP category as the checked MCP control and saves it as MCP", async () => {
    setSaved({ result_content_blocked_categories: ["MCP", "Read"] });
    settingsService.putApiV1Settings.mockResolvedValue(
      response({ ...DEFAULTS, result_content_blocked_categories: ["MCP"] }, true),
    );
    const { getAllByRole, getByRole } = render(PrivacyStorageSettings);

    const matches = getAllByRole("checkbox", { name: /^mcp$/i });
    expect(matches).toHaveLength(1);
    expect((matches[0] as HTMLInputElement).checked).toBe(true);
    expect(getByRole("checkbox", { name: "MCP" })).toBe(matches[0]);

    await fireEvent.click(getByRole("checkbox", { name: "Read" }));
    await fireEvent.click(getByRole("button", { name: "Save" }));
    expect(settingsService.putApiV1Settings).toHaveBeenCalledWith({
      result_content_blocked_categories: ["MCP"],
    });
  });

  it("explains what uploaded files retain under Full content", () => {
    const { getByRole, getByText } = render(PrivacyStorageSettings);
    expect(getByRole("radio", { name: "Full" }).getAttribute("aria-checked")).toBe("true");
    const note = getByText(
      "Session uploads need Full content. An uploaded file is kept as sent, including results left out above. Files uploaded earlier stay as they are.",
    );
    expect(note.closest("section")?.getAttribute("aria-labelledby")).toBe("privacy-stored-content");
  });

  it("notes that only structured results are left out under Full content", async () => {
    const hint = "agents may repeat their text.";
    const { container, getByRole } = render(PrivacyStorageSettings);
    expect(container.textContent).toContain(hint);

    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    expect(container.textContent).not.toContain(hint);
    await fireEvent.click(getByRole("radio", { name: "Usage only" }));
    expect(container.textContent).not.toContain(hint);
  });

  it("disables tool kinds when the content level stores no tool results", async () => {
    const { getByRole, getByText } = render(PrivacyStorageSettings);
    expect(getByRole("group", { name: "Leave out results from" })).toBeTruthy();
    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    expect((getByRole("checkbox", { name: "Bash" }) as HTMLInputElement).disabled).toBe(true);
    expect(getByText("This content setting stores no tool results.")).toBeTruthy();
  });

  it("explains changes to folders", async () => {
    setSaved({ sync_include_cwd_prefixes: ["/work/a"] });
    const { container, getByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "All folders" }));
    expect(pendingText(container)).toContain(
      "After restart, local sessions are collected from allowed folders",
    );

    await fireEvent.click(getByRole("radio", { name: "Chosen folders" }));
    expect(container.querySelector(".pending")).toBeNull();

    await fireEvent.click(getByRole("button", { name: "Remove /work/a" }));
    const add = getByRole("textbox", { name: "Folder to add" });
    await fireEvent.input(add, { target: { value: "/work/a/../b" } });
    expect(pendingText(container)).toContain(
      "Stored local sessions outside them stay but stop updating",
    );
  });

  it("blocks Save while Chosen folders has no folder", async () => {
    const { container, getByRole, getByText } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Chosen folders" }));
    expect(getByText("Add a folder, or collect from all folders.")).toBeTruthy();
    expect((getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);

    const add = getByRole("textbox", { name: "Folder to add" });
    await fireEvent.input(add, { target: { value: "/work/a" } });
    await fireEvent.click(getByRole("button", { name: "Add" }));
    expect(container.textContent).not.toContain("Add a folder, or collect from all folders.");
    expect((getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("sends only the changed fields and offers the restart after Save", async () => {
    const saved: Saved = { ...DEFAULTS, sync_include_cwd_prefixes: ["/work/a"] };
    settingsService.putApiV1Settings.mockResolvedValue(response(saved, true));
    const { container, getByRole, findByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Chosen folders" }));
    const add = getByRole("textbox", { name: "Folder to add" });
    await fireEvent.input(add, { target: { value: " /work/a " } });
    await fireEvent.click(getByRole("button", { name: "Save" }));

    expect(settingsService.putApiV1Settings).toHaveBeenCalledWith({
      sync_include_cwd_prefixes: ["/work/a"],
    });
    expect(await findByRole("button", { name: "Restart now" })).toBeTruthy();
    expect(getByRole("status").textContent).toContain(
      "Saved changes apply after AgentsView restarts.",
    );
    expect(container.querySelector(".pending")).toBeNull();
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
    expect(settings.restartRequired).toBe(false);
  });

  it("Discard returns every control to the saved values", async () => {
    const { container, getByRole } = render(PrivacyStorageSettings);

    await fireEvent.click(getByRole("radio", { name: "Transcripts" }));
    await fireEvent.click(getByRole("button", { name: "Discard" }));

    expect(getByRole("radio", { name: "Full" }).getAttribute("aria-checked")).toBe("true");
    expect(container.querySelector(".pending")).toBeNull();
    expect(settingsService.putApiV1Settings).not.toHaveBeenCalled();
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
});
