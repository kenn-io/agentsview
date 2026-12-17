// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { flushSync, mount, unmount } from "svelte";
// @ts-ignore
import ToolImageCleanup from "./ToolImageCleanup.svelte";
import { DataService } from "../../api/generated/index";
import { ApiError, isRemoteConnection } from "../../api/runtime.js";

vi.mock("../../api/runtime.js", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/runtime.js")>();
  return {
    ...orig,
    isRemoteConnection: vi.fn(() => false),
  };
});

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...orig,
    DataService: {
      postApiV1DataStripImagesPreview: vi.fn(),
      postApiV1DataStripImages: vi.fn(),
      postApiV1DataMigrateImagesPreview: vi.fn(),
      postApiV1DataMigrateImages: vi.fn(),
      postApiV1DataCompact: vi.fn(),
    },
  };
});

const mockSettings = vi.hoisted(() => ({ readOnly: false }));
vi.mock("../../stores/settings.svelte.js", () => ({
  settings: mockSettings,
}));

const dataService = DataService as unknown as {
  postApiV1DataStripImagesPreview: ReturnType<typeof vi.fn>;
  postApiV1DataStripImages: ReturnType<typeof vi.fn>;
  postApiV1DataMigrateImagesPreview: ReturnType<typeof vi.fn>;
  postApiV1DataMigrateImages: ReturnType<typeof vi.fn>;
  postApiV1DataCompact: ReturnType<typeof vi.fn>;
};
const remoteConnection = isRemoteConnection as unknown as ReturnType<typeof vi.fn>;

// Action buttons, leaving out the segmented control's radio buttons whose
// "Remove" label matches the confirm dialog's action.
function buttons(root: ParentNode = document.body): HTMLButtonElement[] {
  return Array.from(root.querySelectorAll<HTMLButtonElement>("button:not([role=radio])"));
}

function findButton(text: string, root?: ParentNode): HTMLButtonElement | undefined {
  return buttons(root).find((b) => b.textContent?.trim() === text);
}

function clickPreview() {
  findButton("Preview")!.click();
}

function selectMode(label: "Move to files" | "Remove") {
  Array.from(document.body.querySelectorAll<HTMLButtonElement>("[role=radio]"))
    .find((b) => b.textContent?.trim() === label)!
    .click();
}

function dialog(): HTMLElement {
  return document.querySelector<HTMLElement>("[role=dialog], .kit-modal")!;
}

function emptyReport() {
  return {
    sessions: 0,
    changed: 0,
    payloads: 0,
    stored_bytes: 0,
    decoded_bytes: 0,
    projects: [],
  };
}

function reportWithPayloads() {
  return {
    sessions: 2,
    changed: 2,
    payloads: 3,
    stored_bytes: 4096,
    decoded_bytes: 2048,
    projects: [
      {
        project: "my-project",
        sessions: 2,
        changed: 2,
        payloads: 3,
        stored_bytes: 4096,
        decoded_bytes: 2048,
      },
    ],
  };
}

describe("ToolImageCleanup", () => {
  beforeEach(() => {
    dataService.postApiV1DataStripImagesPreview.mockReset();
    dataService.postApiV1DataStripImages.mockReset();
    dataService.postApiV1DataMigrateImagesPreview.mockReset();
    dataService.postApiV1DataMigrateImages.mockReset();
    dataService.postApiV1DataCompact.mockReset();
    remoteConnection.mockReturnValue(false);
    mockSettings.readOnly = false;
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = "";
  });

  async function settle(ms = 0): Promise<void> {
    await vi.advanceTimersByTimeAsync(ms);
    flushSync();
  }

  it.each([
    ["Move to files", 403, "not through a proxy or forwarded port", "apply"],
    ["Remove", 501, "These actions run only against a local archive on this machine.", "apply"],
    ["Remove", 403, "not through a proxy or forwarded port", "preview"],
    ["Remove", 501, "These actions run only against a local archive on this machine.", "preview"],
  ] as const)("%s handles %s as unavailable", async (mode, status, message, stage) => {
    vi.useFakeTimers();
    const move = mode === "Move to files";
    const preview = move
      ? dataService.postApiV1DataMigrateImagesPreview
      : dataService.postApiV1DataStripImagesPreview;
    const apply = move
      ? dataService.postApiV1DataMigrateImages
      : dataService.postApiV1DataStripImages;
    if (stage === "preview") preview.mockRejectedValue(new ApiError(status, "request denied"));
    else preview.mockResolvedValue(reportWithPayloads());
    apply.mockRejectedValue(new ApiError(status, "request denied"));
    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    selectMode(mode);
    await settle();
    clickPreview();
    await settle();
    if (stage === "apply") {
      findButton(move ? "Move images" : "Remove image payloads")!.click();
      await settle();
      if (!move) {
        findButton("Remove", dialog())!.click();
        await settle();
      }
    }
    expect(findButton(move ? "Move images" : "Remove image payloads")).toBeUndefined();
    expect(document.body.textContent).toContain(message);
    if (status === 403)
      expect(document.body.textContent).not.toContain(
        "These actions run only against a local archive on this machine.",
      );
    expect(document.body.textContent).not.toContain("did not finish");
    expect(document.body.textContent).not.toContain("Some sessions may already have changed");
    unmount(component);
    vi.useRealTimers();
  });

  it.each([
    ["Move to files", new Error("failed")],
    ["Remove", new Error("socket closed")],
    ["Remove", new ApiError(500, "Internal server error")],
  ] as const)("%s failure asks for a fresh preview before retrying", async (mode, failure) => {
    vi.useFakeTimers();
    const move = mode === "Move to files";
    const preview = move
      ? dataService.postApiV1DataMigrateImagesPreview
      : dataService.postApiV1DataStripImagesPreview;
    const apply = move
      ? dataService.postApiV1DataMigrateImages
      : dataService.postApiV1DataStripImages;
    preview.mockResolvedValue(reportWithPayloads());
    apply.mockRejectedValue(failure);
    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    selectMode(mode);
    await settle();
    clickPreview();
    await settle();
    findButton(move ? "Move images" : "Remove image payloads")!.click();
    await settle();
    if (!move) {
      findButton("Remove", dialog())!.click();
      await settle();
    }
    const alert = document.body.querySelector("[role=alert]")?.textContent ?? "";
    if (failure instanceof ApiError) expect(alert).toContain(failure.message);
    expect(alert.split("did not finish")).toHaveLength(2);
    expect(alert).toContain("Preview again before retrying");
    const applyLabel = move ? "Move images" : "Remove image payloads";
    expect(findButton(applyLabel)).toBeUndefined();
    clickPreview();
    await settle();
    expect(findButton(applyLabel)?.disabled).toBe(false);
    unmount(component);
    vi.useRealTimers();
  });

  it("Move to files shows its empty preview", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataMigrateImagesPreview.mockResolvedValue(emptyReport());
    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    selectMode("Move to files");
    await settle();
    clickPreview();
    await settle();
    expect(document.body.textContent).toContain(
      "No PNG, JPEG, WebP, or GIF images to move in this selection.",
    );
    expect(findButton("Move images")).toBeUndefined();
    unmount(component);
    vi.useRealTimers();
  });

  it("Remove applies an empty preview so unused image files get deleted", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(emptyReport());
    dataService.postApiV1DataStripImages.mockResolvedValue(emptyReport());
    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    clickPreview();
    await settle();
    findButton("Remove image payloads")!.click();
    await settle();
    findButton("Remove", dialog())!.click();
    await settle();
    expect(dataService.postApiV1DataStripImages).toHaveBeenCalledWith(
      { project: "", before: "", confirmed: true },
      undefined,
    );
    unmount(component);
    vi.useRealTimers();
  });

  it.each(["filter", "action"] as const)(
    "changing the %s clears the preview",
    async (selection) => {
      vi.useFakeTimers();
      dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
      const component = mount(ToolImageCleanup, { target: document.body });
      await settle();
      clickPreview();
      await settle();
      if (selection === "filter") {
        const input = document.getElementById("tic-project") as HTMLInputElement;
        input.value = "new-filter";
        input.dispatchEvent(new Event("input", { bubbles: true }));
      } else {
        selectMode("Move to files");
      }
      await settle();
      expect(document.body.querySelector(".status-grid")).toBeNull();
      expect(findButton("Remove image payloads")).toBeUndefined();
      expect(findButton("Move images")).toBeUndefined();
      unmount(component);
      vi.useRealTimers();
    },
  );

  it("sorts preview projects by payloads and stored bytes", async () => {
    vi.useFakeTimers();
    const preview = reportWithPayloads();
    preview.projects.push({
      ...preview.projects[0]!,
      project: "other-project",
      payloads: 10,
      stored_bytes: 900,
    });
    preview.sessions = 4;
    preview.changed = 4;
    preview.payloads = 13;
    preview.stored_bytes = 4996;
    preview.decoded_bytes = 4096;
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(preview);
    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    clickPreview();
    await settle();

    const order = () =>
      Array.from(document.querySelectorAll("tbody td:first-child"), (cell) => cell.textContent);
    for (const [heading, expected] of [
      ["Payloads", ["other-project", "my-project"]],
      ["Stored", ["my-project", "other-project"]],
    ] as const) {
      Array.from(document.querySelectorAll<HTMLButtonElement>("thead button"))
        .find((button) => button.textContent?.trim() === heading)!
        .click();
      await settle();
      expect(order()).toEqual(expected);
    }

    unmount(component);
    vi.useRealTimers();
  });

  it("cancel issues no apply request; confirm sends exactly one request with frozen filter", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImages.mockResolvedValue(reportWithPayloads());
    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    const projectInput = document.getElementById("tic-project") as HTMLInputElement;
    projectInput.value = "alpha";
    projectInput.dispatchEvent(new Event("input", { bubbles: true }));
    const beforeInput = document.getElementById("tic-before") as HTMLInputElement;
    beforeInput.value = "2025-01-10";
    beforeInput.dispatchEvent(new Event("input", { bubbles: true }));
    await settle();
    clickPreview();
    await settle();

    // Open confirm dialog (requestApply).
    const removeBtn = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    removeBtn?.click();
    await settle();

    // No apply call yet.
    expect(dataService.postApiV1DataStripImages).not.toHaveBeenCalled();

    // Cancel (cancelConfirm).
    const cancelBtn = Array.from(document.body.querySelectorAll("button")).find(
      (b) => b.textContent?.trim() === "Cancel",
    );
    cancelBtn?.click();
    await settle();

    // Still no apply call after cancel.
    expect(dataService.postApiV1DataStripImages).not.toHaveBeenCalled();

    // Reopen modal and confirm (confirmApply).
    const removeBtn2 = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    removeBtn2?.click();
    await settle();

    const confirmBtn = findButton("Remove", dialog());
    confirmBtn?.click();
    await settle();

    // Exactly one call, carrying the frozen filter and confirmed: true.
    expect(dataService.postApiV1DataStripImages).toHaveBeenCalledTimes(1);
    expect(dataService.postApiV1DataStripImages).toHaveBeenCalledWith(
      { project: "alpha", before: "2025-01-10", confirmed: true },
      undefined,
    );

    unmount(component);
    vi.useRealTimers();
  });

  // Row 16: completion summary uses the apply response, not the preview. Exercises applyOk.
  it("applied summary shows apply response numbers, not preview numbers", async () => {
    vi.useFakeTimers();
    const previewReport = { ...reportWithPayloads(), sessions: 5, changed: 5 };
    const applyReport = { ...reportWithPayloads(), sessions: 3, changed: 3 };
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(previewReport);
    dataService.postApiV1DataStripImages.mockResolvedValue(applyReport);

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    // Preview.
    clickPreview();
    await settle();

    // Open modal, confirm apply.
    const removeBtn = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    removeBtn?.click();
    await settle();

    const confirmBtn = findButton("Remove", dialog());
    confirmBtn?.click();
    await settle();

    // The summary carries the apply response count (3), not the preview's (5),
    // and the preview totals it supersedes are gone from the panel.
    const appliedText = document.body.querySelector(".applied-text")?.textContent ?? "";
    expect(appliedText).toContain("Image removal completed.");
    expect(appliedText).toContain("3");
    expect(appliedText).not.toContain("5");
    expect(document.body.querySelector(".status-grid")).toBeNull();
    expect(document.body.querySelector(".project-table")).toBeNull();

    unmount(component);
    vi.useRealTimers();
  });

  // A preview still in flight must not become the accepted report for a
  // selection the user changed while it was running.
  it("a filter edit during previewing discards the in-flight preview", async () => {
    vi.useFakeTimers();
    let resolvePreview: ((value: unknown) => void) | undefined;
    dataService.postApiV1DataStripImagesPreview.mockReturnValue(
      new Promise((resolve) => {
        resolvePreview = resolve;
      }),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    clickPreview();
    await settle();

    const projectInput = document.getElementById("tic-project") as HTMLInputElement;
    projectInput.value = "alpha";
    projectInput.dispatchEvent(new Event("input", { bubbles: true }));
    await settle();

    resolvePreview?.(reportWithPayloads());
    await settle();

    expect(document.body.textContent).not.toContain("3 image payloads");
    const applyBtn = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    expect(applyBtn).toBeUndefined();

    unmount(component);
    vi.useRealTimers();
  });

  it.each([409, 503])("keeps the previewed filters when retrying after %s", async (status) => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    let rejectApply: ((reason: Error) => void) | undefined;
    dataService.postApiV1DataStripImages.mockReturnValueOnce(
      new Promise((_, reject) => {
        rejectApply = reject;
      }),
    );
    dataService.postApiV1DataStripImages.mockResolvedValue(reportWithPayloads());

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    const projectInput = document.getElementById("tic-project") as HTMLInputElement;
    const beforeInput = document.getElementById("tic-before") as HTMLInputElement;
    projectInput.value = "alpha";
    projectInput.dispatchEvent(new Event("input", { bubbles: true }));
    beforeInput.value = "2025-01-10";
    beforeInput.dispatchEvent(new Event("input", { bubbles: true }));
    await settle();
    clickPreview();
    await settle();
    expect(dataService.postApiV1DataStripImagesPreview).toHaveBeenCalledWith(
      { project: "alpha", before: "2025-01-10" },
      { signal: expect.any(AbortSignal) },
    );
    Array.from(document.body.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Remove image payloads"))
      ?.click();
    await settle();
    findButton("Remove", dialog())?.click();
    await settle();

    expect(projectInput.disabled).toBe(true);
    expect(beforeInput.disabled).toBe(true);

    expect(document.body.textContent).toContain("3 image payloads");
    expect(dataService.postApiV1DataStripImagesPreview).toHaveBeenCalledTimes(1);

    rejectApply?.(new ApiError(status, "Archive maintenance is busy"));
    await settle();
    expect(document.body.textContent).toContain(
      status === 409 ? "already running" : "Archive maintenance is busy",
    );
    expect(document.body.textContent).not.toContain("did not finish");
    expect(projectInput.disabled).toBe(false);
    expect(beforeInput.disabled).toBe(false);
    Array.from(document.body.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Remove image payloads"))
      ?.click();
    await settle();
    findButton("Remove", dialog())?.click();
    await settle();

    expect(dataService.postApiV1DataStripImages).toHaveBeenCalledTimes(2);
    await unmount(component);
    vi.useRealTimers();
  });

  // The confirmation dialog states the frozen selection, not just "these filters".
  it("the confirm dialog shows the frozen filter and the compact note", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    const projectInput = document.getElementById("tic-project") as HTMLInputElement;
    projectInput.value = "alpha";
    projectInput.dispatchEvent(new Event("input", { bubbles: true }));
    const beforeInput = document.getElementById("tic-before") as HTMLInputElement;
    beforeInput.value = "2025-01-10";
    beforeInput.dispatchEvent(new Event("input", { bubbles: true }));
    await settle();

    clickPreview();
    await settle();
    Array.from(document.body.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Remove image payloads"))
      ?.click();
    await settle();

    const dialog = document.querySelector("[role=dialog], .kit-modal");
    expect(dialog?.textContent).toContain("alpha");
    expect(dialog?.textContent).toContain("2025-01-10");
    expect(dialog?.textContent).toContain("keeps its size until you compact it");
    expect(dialog?.textContent).toContain("Unused image files are deleted");

    unmount(component);
    vi.useRealTimers();
  });

  it("Move previews and applies through the migrate routes without a modal", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataMigrateImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataMigrateImages.mockResolvedValue({
      ...reportWithPayloads(),
      changed: 1,
      payloads: 1,
    });

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    selectMode("Move to files");
    await settle();
    const projectInput = document.getElementById("tic-project") as HTMLInputElement;
    projectInput.value = "alpha";
    projectInput.dispatchEvent(new Event("input", { bubbles: true }));
    await settle();

    clickPreview();
    await settle();
    expect(dataService.postApiV1DataMigrateImagesPreview).toHaveBeenCalledWith(
      { project: "alpha", before: "" },
      { signal: expect.any(AbortSignal) },
    );
    expect(dataService.postApiV1DataStripImagesPreview).not.toHaveBeenCalled();
    expect(findButton("Remove image payloads")).toBeUndefined();

    findButton("Move images")!.click();
    await settle();

    expect(document.querySelector("[role=dialog], .kit-modal")).toBeNull();
    expect(dataService.postApiV1DataMigrateImages).toHaveBeenCalledExactlyOnceWith(
      { project: "alpha", before: "", confirmed: true },
      undefined,
    );
    expect(dataService.postApiV1DataStripImages).not.toHaveBeenCalled();
    expect(document.body.querySelector(".applied-text")?.textContent?.trim()).toBe(
      "Moved 1 image payload in 1 session",
    );

    unmount(component);
    vi.useRealTimers();
  });

  it.each([
    [3 * 1024 * 1024, "Reclaimed 3 MB of archive space."],
    [2, "Reclaimed 2 bytes of archive space."],
    [0, "No archive space to reclaim."],
  ] as const)("Compact reports reclaimed bytes: %s", async (bytes, message) => {
    vi.useFakeTimers();
    let resolveCompact: ((value: unknown) => void) | undefined;
    dataService.postApiV1DataCompact.mockReturnValue(
      new Promise((resolve) => {
        resolveCompact = resolve;
      }),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    findButton("Compact archive")!.click();
    await settle();

    expect(dataService.postApiV1DataCompact).toHaveBeenCalledExactlyOnceWith({});
    expect(findButton("Compacting…")?.disabled).toBe(true);
    expect(findButton("Preview")?.disabled).toBe(true);

    resolveCompact?.(Response.json({ reclaimed_bytes: bytes }));
    await settle();

    expect(document.body.querySelector("[role=status]")?.textContent?.trim()).toBe(message);
    expect(findButton("Preview")?.disabled).toBe(false);

    unmount(component);
    vi.useRealTimers();
  });

  it("a busy or failed compact keeps the button for a retry and the image result", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataMigrateImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataMigrateImages.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataCompact
      .mockRejectedValueOnce(new ApiError(409, "another archive maintenance operation"))
      .mockRejectedValueOnce(new ApiError(500, "compact: no space left on device"))
      .mockResolvedValueOnce(Response.json({ reclaimed_bytes: 2048 }));

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    selectMode("Move to files");
    await settle();
    clickPreview();
    await settle();
    findButton("Move images")!.click();
    await settle();

    findButton("Compact archive")!.click();
    await settle();
    expect(document.body.querySelector("[role=alert]")?.textContent).toContain("already running");
    expect(document.body.querySelector(".applied-text")?.textContent).toContain(
      "Moved 3 image payloads in 2 sessions",
    );

    findButton("Compact archive")!.click();
    await settle();
    expect(document.body.querySelector("[role=alert]")?.textContent).toContain(
      "no space left on device",
    );
    expect(document.body.querySelector(".applied-text")).not.toBeNull();

    findButton("Compact archive")!.click();
    await settle();
    expect(document.body.querySelector("[role=alert]")).toBeNull();
    expect(document.body.querySelector("[role=status]")?.textContent?.trim()).toBe(
      "Reclaimed 2 kB of archive space.",
    );
    expect(dataService.postApiV1DataCompact).toHaveBeenCalledTimes(3);

    unmount(component);
    vi.useRealTimers();
  });

  it("removing after a compact clears the earlier compact result", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImages.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataCompact.mockResolvedValue(
      Response.json({ reclaimed_bytes: 80 * 1024 * 1024 }),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    findButton("Compact archive")!.click();
    await settle();
    expect(document.body.querySelector("[role=status]")?.textContent?.trim()).toBe(
      "Reclaimed 80 MB of archive space.",
    );

    // A new rewrite makes the old reclaimed size stale.
    clickPreview();
    await settle();
    findButton("Remove image payloads")!.click();
    await settle();
    findButton("Remove", dialog())!.click();
    await settle();
    expect(document.body.querySelector(".applied-text")).not.toBeNull();
    expect(document.body.textContent).not.toContain("Reclaimed");

    unmount(component);
    vi.useRealTimers();
  });

  it.each([
    ["read-only", () => (mockSettings.readOnly = true)],
    ["remote", () => remoteConnection.mockReturnValue(true)],
  ])("a %s window shows one line and no actions or commands", async (_, setUp) => {
    setUp();
    const component = mount(ToolImageCleanup, { target: document.body });
    flushSync();

    expect(document.body.textContent?.trim()).toBe(
      "Moving, removing, and compacting need a local archive this window can write to.",
    );
    expect(document.body.querySelectorAll("button")).toHaveLength(0);

    unmount(component);
  });
});
