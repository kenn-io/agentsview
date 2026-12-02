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

  it("403 names the proxy, not the remote-backend case", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockRejectedValue(
      new ApiError(403, "tool-result image removal is only permitted from localhost"),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    clickPreview();
    await settle();

    expect(document.body.textContent).toContain("not through a proxy or forwarded port");
    expect(document.body.textContent).not.toContain(
      "These actions run only against a local archive on this machine.",
    );

    unmount(component);
    vi.useRealTimers();
  });

  it("apply button is disabled when no payloads", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(emptyReport());

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    clickPreview();
    await settle();

    // After preview with zero payloads, the empty message appears and no apply button is active
    expect(document.body.textContent).toContain(
      "No stored tool result in this selection holds an inline image payload.",
    );

    unmount(component);
    vi.useRealTimers();
  });

  // Row 14: apply disabled in idle, enabled only after preview with payloads > 0,
  // disabled again after editFilter (states previewed/idle, events previewOk/editFilter).
  it("apply button is disabled in idle and enabled only after preview with payloads", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    // In idle: no apply button exists yet (preview not yet done).
    const applyBefore = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    expect(applyBefore).toBeUndefined();

    // After preview with payloads: apply button must be enabled.
    clickPreview();
    await settle();

    const applyBtn = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    ) as HTMLButtonElement | undefined;
    expect(applyBtn).toBeTruthy();
    expect(applyBtn?.disabled).toBe(false);

    // Editing the project filter must drop back to idle and remove the apply button.
    const projectInput = document.body.querySelector("#tic-project") as HTMLInputElement | null;
    if (projectInput) {
      projectInput.value = "new-filter";
      projectInput.dispatchEvent(new Event("input", { bubbles: true }));
      flushSync();
    }
    await settle();

    const applyAfterEdit = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    expect(applyAfterEdit).toBeUndefined();

    unmount(component);
    vi.useRealTimers();
  });

  // Row 15: zero apply calls after requestApply and after cancelConfirm; exactly
  // one after confirmApply, carrying confirmed: true and the frozen filter.
  it("cancel issues no apply request; confirm sends exactly one request with frozen filter", async () => {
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
    dataService.postApiV1DataStripImages.mockResolvedValue(reportWithPayloads());

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    // A non-empty selection, so the asserted body proves the frozen filter
    // travels with the apply rather than passing on two empty strings.
    const projectInput = document.getElementById("tic-project") as HTMLInputElement;
    projectInput.value = "alpha";
    projectInput.dispatchEvent(new Event("input", { bubbles: true }));
    const beforeInput = document.getElementById("tic-before") as HTMLInputElement;
    beforeInput.value = "2025-01-10";
    beforeInput.dispatchEvent(new Event("input", { bubbles: true }));
    await settle();

    // Preview.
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

  // Row 17: 409 returns to previewed state and shows busy text. Exercises applyBusy(409).
  it("409 apply shows busy text and returns to previewed", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImages.mockRejectedValue(
      new ApiError(
        409,
        "Another archive maintenance operation is already running. Try again once it finishes.",
      ),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    // Preview.
    clickPreview();
    await settle();

    // Open modal, confirm.
    const removeBtn = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    removeBtn?.click();
    await settle();

    const confirmBtn = findButton("Remove", dialog());
    confirmBtn?.click();
    await settle();

    // Busy text must appear and apply button must be re-enabled.
    expect(document.body.textContent).toContain("already running");
    const applyBtnAfter = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    ) as HTMLButtonElement | undefined;
    expect(applyBtnAfter).toBeTruthy();
    expect(applyBtnAfter?.disabled).toBe(false);

    unmount(component);
    vi.useRealTimers();
  });

  it.each([
    [403, "not through a proxy or forwarded port"],
    [501, "These actions run only against a local archive on this machine."],
  ])("shows the availability message when apply returns %s", async (status, message) => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImages.mockRejectedValue(new ApiError(status, "denied"));
    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    clickPreview();
    await settle();
    findButton("Remove image payloads")?.click();
    await settle();
    findButton("Remove", dialog())?.click();
    await settle();
    expect(document.body.textContent).toContain(message);
    expect(document.body.textContent).not.toContain("did not finish");
    unmount(component);
    vi.useRealTimers();
  });

  // Row 18: failed apply renders partial-completion warning and requires a new preview.
  // Exercises applyFail from state applying.
  it("failed apply shows partial-completion warning and disables apply", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImages.mockRejectedValue(
      new ApiError(500, "Internal server error"),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    // Preview.
    clickPreview();
    await settle();

    // Open modal, confirm.
    const removeBtn = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    removeBtn?.click();
    await settle();

    const confirmBtn = findButton("Remove", dialog());
    confirmBtn?.click();
    await settle();

    // Partial-completion warning must be present.
    expect(document.body.textContent).toContain("did not finish");
    // Apply button must be absent (failed state; requires new preview).
    const applyBtnAfter = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    expect(applyBtnAfter).toBeUndefined();

    unmount(component);
    vi.useRealTimers();
  });

  // Row 19: 501 preview renders unavailable text and hides controls (same path as 403).
  // Exercises deny(501) from previewing → idle with unavailableReason set.
  it("501 preview shows unavailable text and hides apply button", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockRejectedValue(
      new ApiError(501, "not available in remote mode"),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    // Trigger preview.
    clickPreview();
    await settle();

    // Unavailable paragraph must appear.
    expect(document.body.textContent).toContain(
      "These actions run only against a local archive on this machine.",
    );
    // No apply button.
    const applyBtn = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    expect(applyBtn).toBeUndefined();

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
    expect(projectInput.disabled).toBe(false);
    expect(beforeInput.disabled).toBe(false);
    Array.from(document.body.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Remove image payloads"))
      ?.click();
    await settle();
    findButton("Remove", dialog())?.click();
    await settle();

    expect(dataService.postApiV1DataStripImages).toHaveBeenCalledTimes(2);
    expect(dataService.postApiV1DataStripImages).toHaveBeenNthCalledWith(
      2,
      { project: "alpha", before: "2025-01-10", confirmed: true },
      undefined,
    );
    await unmount(component);
    vi.useRealTimers();
  });

  // 503 is the transient writer-closed response; it carries its own message and
  // must not claim a partial rewrite.
  it("503 apply shows the server message and keeps the preview", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImages.mockRejectedValue(
      new ApiError(503, "archive writer is closed, retry shortly"),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    clickPreview();
    await settle();
    Array.from(document.body.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Remove image payloads"))
      ?.click();
    await settle();
    findButton("Remove", dialog())?.click();
    await settle();

    expect(document.body.textContent).toContain("archive writer is closed, retry shortly");
    expect(document.body.textContent).not.toContain("did not finish");
    const applyBtnAfter = Array.from(document.body.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Remove image payloads"),
    );
    expect(applyBtnAfter).toBeDefined();

    unmount(component);
    vi.useRealTimers();
  });

  // The partial-completion warning renders once, not once from the handler and
  // again from the template.
  it("a failed apply renders the partial-completion warning exactly once", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImages.mockRejectedValue(new Error("socket closed"));

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    clickPreview();
    await settle();
    Array.from(document.body.querySelectorAll("button"))
      .find((b) => b.textContent?.includes("Remove image payloads"))
      ?.click();
    await settle();
    findButton("Remove", dialog())?.click();
    await settle();

    const occurrences = (document.body.textContent ?? "").split("did not finish").length - 1;
    expect(occurrences).toBe(1);

    unmount(component);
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
    expect(dialog?.textContent).not.toContain("agentsview db");

    unmount(component);
    vi.useRealTimers();
  });

  // Remove stays the initial action, and it still asks before rewriting.
  it("starts on Remove, which previews through strip-images and asks first", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();

    const checked = Array.from(
      document.body.querySelectorAll<HTMLButtonElement>("[role=radio]"),
    ).filter((b) => b.getAttribute("aria-checked") === "true");
    expect(checked.map((b) => b.textContent?.trim())).toEqual(["Remove"]);

    clickPreview();
    await settle();
    expect(dataService.postApiV1DataStripImagesPreview).toHaveBeenCalledTimes(1);
    expect(dataService.postApiV1DataMigrateImagesPreview).not.toHaveBeenCalled();

    findButton("Remove image payloads")!.click();
    await settle();
    expect(dialog().textContent).toContain("Remove stored image payloads?");
    expect(dataService.postApiV1DataStripImages).not.toHaveBeenCalled();

    unmount(component);
    vi.useRealTimers();
  });

  it("Move previews and applies through the migrate routes without a modal", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataMigrateImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataMigrateImages.mockResolvedValue({
      ...reportWithPayloads(),
      changed: 2,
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
      "Moved 2 sessions",
    );

    unmount(component);
    vi.useRealTimers();
  });

  it("a Move preview with only unsupported formats names the formats that move", async () => {
    vi.useFakeTimers();
    // The migrate preview counts only PNG, JPEG, WebP, and GIF, so a
    // selection holding only SVG or BMP images reports zero payloads.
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
    expect(document.body.textContent).not.toContain("holds an inline image payload");
    expect(findButton("Move images")).toBeUndefined();

    unmount(component);
    vi.useRealTimers();
  });

  it("changing the action clears the preview", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    clickPreview();
    await settle();
    expect(findButton("Remove image payloads")).toBeDefined();

    selectMode("Move to files");
    await settle();

    expect(document.body.querySelector(".status-grid")).toBeNull();
    expect(findButton("Move images")).toBeUndefined();
    expect(findButton("Remove image payloads")).toBeUndefined();

    unmount(component);
    vi.useRealTimers();
  });

  it("a failed move drops the preview and asks for a fresh one", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataMigrateImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataMigrateImages.mockRejectedValue(
      new ApiError(500, "write asset: disk full"),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    selectMode("Move to files");
    await settle();
    clickPreview();
    await settle();
    findButton("Move images")!.click();
    await settle();

    const alert = document.body.querySelector("[role=alert]")?.textContent ?? "";
    expect(alert).toContain("write asset: disk full");
    expect(alert).toContain("Images not yet moved stay in the archive");
    expect(alert).toContain("Preview again");
    expect(findButton("Move images")).toBeUndefined();

    dataService.postApiV1DataMigrateImagesPreview.mockResolvedValue(reportWithPayloads());
    clickPreview();
    await settle();
    expect(findButton("Move images")?.disabled).toBe(false);

    unmount(component);
    vi.useRealTimers();
  });

  it.each([500, 503, 504])("a partial move after %s shows the changed count", async (status) => {
    vi.useFakeTimers();
    dataService.postApiV1DataMigrateImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataMigrateImages.mockRejectedValue(
      new ApiError(status, "server detail", undefined, 3),
    );

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    selectMode("Move to files");
    await settle();
    clickPreview();
    await settle();
    findButton("Move images")!.click();
    await settle();

    const alert = document.body.querySelector("[role=alert]")?.textContent ?? "";
    expect(alert).toContain("3 image payloads changed before the failure.");
    expect(alert).toContain("Images not yet moved stay in the archive");
    expect(alert).toContain("Preview again");
    expect(document.body.textContent).not.toContain("server detail");
    expect(findButton("Move images")).toBeUndefined();

    unmount(component);
    vi.useRealTimers();
  });

  it("Compact shows running, then the reclaimed size", async () => {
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
    // Image actions wait while the archive file is being rewritten.
    expect(findButton("Preview")?.disabled).toBe(true);

    resolveCompact?.({ reclaimed_bytes: 3 * 1024 * 1024 });
    await settle();

    expect(document.body.querySelector("[role=status]")?.textContent?.trim()).toBe(
      "Reclaimed 3 MB.",
    );
    expect(findButton("Preview")?.disabled).toBe(false);

    unmount(component);
    vi.useRealTimers();
  });

  it("Compact with nothing to reclaim says so", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataCompact.mockResolvedValue({ reclaimed_bytes: 0 });

    const component = mount(ToolImageCleanup, { target: document.body });
    await settle();
    findButton("Compact archive")!.click();
    await settle();

    expect(document.body.querySelector("[role=status]")?.textContent?.trim()).toBe(
      "No space to reclaim.",
    );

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
      .mockResolvedValueOnce({ reclaimed_bytes: 2048 });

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
    expect(document.body.querySelector(".applied-text")?.textContent).toContain("Moved 2 sessions");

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
      "Reclaimed 2 kB.",
    );
    expect(dataService.postApiV1DataCompact).toHaveBeenCalledTimes(3);

    unmount(component);
    vi.useRealTimers();
  });

  it("moving or removing clears the previous compact result and error", async () => {
    vi.useFakeTimers();
    dataService.postApiV1DataMigrateImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataMigrateImages.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImagesPreview.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataStripImages.mockResolvedValue(reportWithPayloads());
    dataService.postApiV1DataCompact
      .mockResolvedValueOnce({ reclaimed_bytes: 80 * 1024 * 1024 })
      .mockRejectedValueOnce(new ApiError(500, "compact: no space left on device"));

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
    expect(document.body.querySelector("[role=status]")?.textContent?.trim()).toBe(
      "Reclaimed 80 MB.",
    );

    // Removing from another project starts a new rewrite; the old reclaimed
    // size must not read as if it covers it.
    selectMode("Remove");
    await settle();
    clickPreview();
    await settle();
    findButton("Remove image payloads")!.click();
    await settle();
    findButton("Remove", dialog())!.click();
    await settle();
    expect(document.body.querySelector(".applied-text")).not.toBeNull();
    expect(document.body.textContent).not.toContain("Reclaimed");

    findButton("Compact archive")!.click();
    await settle();
    expect(document.body.querySelector("[role=alert]")?.textContent).toContain(
      "no space left on device",
    );

    selectMode("Move to files");
    await settle();
    clickPreview();
    await settle();
    findButton("Move images")!.click();
    await settle();
    expect(document.body.querySelector("[role=alert]")).toBeNull();
    expect(document.body.querySelector("[role=status]")).toBeNull();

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
    expect(document.body.textContent).not.toContain("agentsview db");

    unmount(component);
  });
});
