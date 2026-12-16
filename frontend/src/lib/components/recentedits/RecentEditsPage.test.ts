// @vitest-environment jsdom
import { RecentEditsService } from "../../api/generated/index";
import { describe, it, expect, vi, beforeEach, afterEach } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { setLocale } from "../../i18n/index.js";

const mocks = vi.hoisted(() => ({
  getServerUrl: vi.fn(() => ""),
  scrollToOrdinal: vi.fn(),
  navigateToSession: vi.fn(),
  navigate: vi.fn(),
  setProjectFilter: vi.fn(),
  getApiV1RecentEdits: vi.fn(async () => ({
    files: [
      {
        project: "agentsview",
        file_path: "/a/b/config.go",
        edit_count: 3,
        last_edited_at: "2026-06-24T12:00:00Z",
        last_session_id: "s1",
        edits_truncated: true,
        edits: [
          {
            session_id: "s1",
            ordinal: 12,
            call_index: 0,
            tool_name: "Edit",
            category: "Edit",
            timestamp: "2026-06-24T12:00:00Z",
          },
        ],
      },
    ],
    has_more: false,
  })),
}));

vi.mock("../../api/generated/index", () => ({
  RecentEditsService: {
    getApiV1RecentEdits: mocks.getApiV1RecentEdits,
  },
}));

vi.mock("../../api/runtime.js", () => ({
  getServerUrl: mocks.getServerUrl,
  isAbortError: vi.fn(() => false),
}));

vi.mock("../../stores/ui.svelte.js", () => ({
  ui: { scrollToOrdinal: mocks.scrollToOrdinal },
}));

vi.mock("../../stores/router.svelte.js", () => ({
  router: {
    route: "recent-edits",
    navigate: mocks.navigate,
    navigateToSession: mocks.navigateToSession,
  },
}));

vi.mock("../../stores/sessions.svelte.js", () => ({
  sessions: {
    filters: { project: "" },
    projects: [],
    setProjectFilter: mocks.setProjectFilter,
  },
}));

// @ts-ignore
import RecentEditsPage from "./RecentEditsPage.svelte";

function responseForPath(filePath: string) {
  return {
    files: [
      {
        project: "agentsview",
        file_path: filePath,
        edit_count: 3,
        last_edited_at: "2026-06-24T12:00:00Z",
        last_session_id: "s1",
        edits_truncated: true,
        edits: [
          {
            session_id: "s1",
            ordinal: 12,
            call_index: 0,
            tool_name: "Edit",
            category: "Edit",
            timestamp: "2026-06-24T12:00:00Z",
          },
        ],
      },
    ],
    has_more: false,
  };
}

describe("RecentEditsPage", () => {
  let component: ReturnType<typeof mount> | undefined;

  beforeEach(() => {
    vi.clearAllMocks();
    mocks.getServerUrl.mockReturnValue("");
    setLocale("en");
  });

  it("aborts the visible page read when unmounted", async () => {
    mocks.getApiV1RecentEdits.mockImplementationOnce(() => new Promise(() => {}));
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    const signal = vi.mocked(RecentEditsService.getApiV1RecentEdits).mock.calls[0]?.[1]?.signal;

    unmount(component);
    component = undefined;

    expect(signal?.aborted).toBe(true);
  });

  afterEach(() => {
    if (component) {
      unmount(component);
      component = undefined;
    }
    document.body.innerHTML = "";
  });

  it("renders a file row with project and shortened path", async () => {
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick(); // allow async load to settle

    expect(document.body.textContent).toContain("agentsview");
    expect(document.body.textContent).toContain("b/config.go");
  });

  it("shortens a Windows path to its last two segments and keeps the full path in the title", async () => {
    const fullPath = "C:\\work\\shop\\cart\\total.ts";
    mocks.getApiV1RecentEdits.mockResolvedValueOnce(responseForPath(fullPath));
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const path = document.querySelector<HTMLButtonElement>(".re-path");
    expect(path?.textContent?.trim()).toBe("cart\\total.ts");
    expect(path?.title).toBe(fullPath);
  });

  it("keeps backslashes in a Unix path label", async () => {
    const fullPath = "/src/a\\b\\config.go";
    mocks.getApiV1RecentEdits.mockResolvedValueOnce(responseForPath(fullPath));
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const path = document.querySelector<HTMLButtonElement>(".re-path");
    expect(path?.textContent?.trim()).toBe("src/a\\b\\config.go");
  });

  it("keeps a Unix name with a colon but no drive backslash whole", async () => {
    const fullPath = "a:b\\cart\\total.ts";
    mocks.getApiV1RecentEdits.mockResolvedValueOnce(responseForPath(fullPath));
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const path = document.querySelector<HTMLButtonElement>(".re-path");
    expect(path?.textContent?.trim()).toBe(fullPath);
  });

  it("labels the columns above the file rows", async () => {
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const head = document.querySelectorAll(".re-list thead th");
    expect(Array.from(head, (cell) => cell.textContent?.trim())).toEqual([
      "Project",
      "File",
      "Edits",
      "Last edit",
    ]);
  });

  it("shows truncation hint when edits_truncated is true", async () => {
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const fileRowBtn = document.querySelector<HTMLButtonElement>(".re-file-row");
    fileRowBtn!.click();
    await tick();

    const truncated = document.querySelector(".re-truncated");
    expect(truncated).not.toBeNull();
  });

  async function openEdit() {
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const fileRowBtn = document.querySelector<HTMLButtonElement>(".re-file-row");
    fileRowBtn!.click();
    await tick();

    const editBtn = document.querySelector<HTMLButtonElement>(".re-edit");
    expect(editBtn).not.toBeNull();
    return editBtn!;
  }

  it("guards even an edit without a tool ID by its call index", async () => {
    const edit = await openEdit();
    edit.click();
    await vi.waitFor(() => expect(mocks.navigateToSession).toHaveBeenCalledWith("s1"));
    expect(mocks.scrollToOrdinal).toHaveBeenCalledWith(12, "s1", { index: 0, toolUseId: "" });
  });

  it("keeps the list open when a rescan moved the edit, then jumps after reload", async () => {
    const page = (ordinal: number) => {
      const response = responseForPath("/a/b/config.go");
      const file = response.files[0]!;
      file.edits = ["first", "second", "third"].map((id, index) => ({
        ...file.edits[0]!,
        ordinal,
        call_index: index,
        tool_use_id: id,
      }));
      return response;
    };
    mocks.getApiV1RecentEdits
      .mockResolvedValueOnce(page(1))
      .mockResolvedValueOnce(page(3))
      .mockResolvedValueOnce(page(3))
      .mockResolvedValueOnce(page(3));
    await openEdit();
    document.querySelectorAll<HTMLButtonElement>(".re-edit")[2]!.click();

    await vi.waitFor(() => expect(document.body.textContent).toContain("This edit has changed."));
    expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
    expect(mocks.navigateToSession).not.toHaveBeenCalled();

    const reload = document.querySelector<HTMLButtonElement>(".re-edits [role=status] button");
    reload!.click();
    await tick();
    await vi.waitFor(() => expect(document.querySelectorAll(".re-edit")).toHaveLength(3));
    document.querySelectorAll<HTMLButtonElement>(".re-edit")[2]!.click();
    await vi.waitFor(() => expect(mocks.navigateToSession).toHaveBeenCalledWith("s1"));
    expect(mocks.scrollToOrdinal).toHaveBeenCalledWith(3, "s1", { index: 2, toolUseId: "third" });
  });

  it("offers another check instead of jumping when the read fails", async () => {
    const edit = await openEdit();
    mocks.getApiV1RecentEdits.mockRejectedValueOnce(new Error("connection reset"));
    edit.click();
    await vi.waitFor(() => expect(document.body.textContent).toContain("connection reset"));
    expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
    expect(mocks.navigateToSession).not.toHaveBeenCalled();
    document.querySelector<HTMLButtonElement>(".re-edits [role=alert] button")!.click();
    await vi.waitFor(() => expect(mocks.navigateToSession).toHaveBeenCalledWith("s1"));
  });

  it("does not recheck a saved edit against another server", async () => {
    const edit = await openEdit();
    mocks.getServerUrl.mockReturnValue("https://other.invalid");
    edit.click();
    await tick();
    expect(mocks.getApiV1RecentEdits).toHaveBeenCalledTimes(1);
    expect(document.body.textContent).toContain("This edit has changed.");
    expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
    expect(mocks.navigateToSession).not.toHaveBeenCalled();
  });

  it("does not jump if the server changed during the check", async () => {
    const edit = await openEdit();
    const page = responseForPath("/a/b/config.go");
    const pending = Promise.withResolvers<typeof page>();
    mocks.getApiV1RecentEdits.mockReturnValueOnce(pending.promise);
    edit.click();
    mocks.getServerUrl.mockReturnValue("https://other.invalid");
    pending.resolve(page);
    await vi.waitFor(() => expect(document.body.textContent).toContain("This edit has changed."));
    expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
    expect(mocks.navigateToSession).not.toHaveBeenCalled();
  });

  it("ignores a late check after the user reloads the list", async () => {
    const edit = await openEdit();
    const page = responseForPath("/a/b/config.go");
    const pending = Promise.withResolvers<typeof page>();
    mocks.getApiV1RecentEdits.mockReturnValueOnce(pending.promise);
    edit.click();
    const calls = vi.mocked(RecentEditsService.getApiV1RecentEdits).mock.calls;
    const signal = calls[1]?.[1]?.signal;
    document.querySelector<HTMLButtonElement>(".re-refresh")!.click();
    expect(signal?.aborted).toBe(true);
    pending.resolve(page);
    await tick();
    expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
    expect(mocks.navigateToSession).not.toHaveBeenCalled();
  });

  it("derives the load-more offset from the loaded file count", async () => {
    const fileAt = (path: string, ts: string, sid: string) => ({
      project: "p",
      file_path: path,
      edit_count: 1,
      last_edited_at: ts,
      last_session_id: sid,
      edits_truncated: false,
      edits: [],
    });
    mocks.getApiV1RecentEdits
      .mockResolvedValueOnce({
        files: [
          fileAt("/x/a.go", "2026-06-24T12:00:00Z", "s1"),
          fileAt("/x/b.go", "2026-06-24T11:00:00Z", "s2"),
        ],
        has_more: true,
      })
      .mockResolvedValueOnce({
        files: [fileAt("/x/c.go", "2026-06-24T10:00:00Z", "s3")],
        has_more: false,
      });

    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const loadMoreBtn = document.querySelector<HTMLButtonElement>(".re-load-more");
    expect(loadMoreBtn).not.toBeNull();
    loadMoreBtn!.click();
    await tick();
    await tick();

    // The second request must start at the loaded file count (2), not a
    // blindly pre-incremented offset, so a failed page can't skip rows.
    const calls = mocks.getApiV1RecentEdits.mock.calls as unknown as Array<[{ offset: number }]>;
    expect(calls).toHaveLength(2);
    expect(calls[0]![0].offset).toBe(0);
    expect(calls[1]![0].offset).toBe(2);
  });

  it("shows a failed first page with Retry instead of the empty state", async () => {
    mocks.getApiV1RecentEdits.mockRejectedValueOnce(new Error("database is locked"));

    component = mount(RecentEditsPage, { target: document.body });
    const alert = await vi.waitFor(() => {
      const el = document.querySelector('[role="alert"]');
      expect(el).not.toBeNull();
      return el!;
    });

    expect(alert.textContent).toContain("Failed to load");
    expect(alert.textContent).toContain("database is locked");
    expect(document.body.textContent).not.toContain("No file edits found yet.");

    alert.querySelector<HTMLButtonElement>("button")!.click();
    await vi.waitFor(() => expect(document.body.textContent).toContain("b/config.go"));
    expect(document.querySelector('[role="alert"]')).toBeNull();
  });

  it("keeps loaded rows and retries the next page after it fails", async () => {
    const fileAt = (path: string) => ({
      project: "p",
      file_path: path,
      edit_count: 1,
      last_edited_at: "2026-06-24T12:00:00Z",
      last_session_id: "s1",
      edits_truncated: false,
      edits: [],
    });
    mocks.getApiV1RecentEdits
      .mockResolvedValueOnce({ files: [fileAt("/x/a.go")], has_more: true })
      .mockRejectedValueOnce(new Error("connection reset"))
      .mockResolvedValueOnce({ files: [fileAt("/x/c.go")], has_more: false });

    component = mount(RecentEditsPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".re-load-more")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".re-load-more")!.click();

    const alert = await vi.waitFor(() => {
      const el = document.querySelector('[role="alert"]');
      expect(el).not.toBeNull();
      return el!;
    });
    expect(alert.textContent).toContain("connection reset");
    expect(document.body.textContent).toContain("x/a.go");

    alert.querySelector<HTMLButtonElement>("button")!.click();
    await vi.waitFor(() => expect(document.body.textContent).toContain("x/c.go"));
    const calls = mocks.getApiV1RecentEdits.mock.calls as unknown as Array<[{ offset: number }]>;
    expect(calls.map((call) => call[0].offset)).toEqual([0, 1, 1]);
    expect(document.querySelector('[role="alert"]')).toBeNull();
  });

  it("debounces the search box and sends the term as a reset request", async () => {
    vi.useFakeTimers();
    try {
      component = mount(RecentEditsPage, { target: document.body });
      await tick();
      await tick(); // initial load (call #1, no search)

      const searchInput = document.querySelector<HTMLInputElement>(
        'input[aria-label="Filter by file path"]',
      );
      expect(searchInput).not.toBeNull();
      searchInput!.value = "config";
      searchInput!.dispatchEvent(new Event("input", { bubbles: true }));

      // Within the debounce window, no extra request fires.
      const before = mocks.getApiV1RecentEdits.mock.calls.length;
      vi.advanceTimersByTime(200);
      expect(mocks.getApiV1RecentEdits.mock.calls.length).toBe(before);

      // After the window elapses, exactly one request fires with the trimmed
      // term and a reset offset (0), so paging restarts from the top.
      vi.advanceTimersByTime(60);
      await tick();
      await tick();
      const calls = mocks.getApiV1RecentEdits.mock.calls as unknown as Array<
        [{ offset: number; search?: string }]
      >;
      expect(calls.length).toBe(before + 1);
      const last = calls[calls.length - 1]![0];
      expect(last.search).toBe("config");
      expect(last.offset).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });
});
