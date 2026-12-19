// @vitest-environment jsdom
import { RecentFileActivityService, type DbFileActivity } from "../../api/generated/index";
import { describe, it, expect, vi, beforeEach, afterEach } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { setLocale } from "../../i18n/index.js";

const mocks = vi.hoisted(() => ({
  scrollToOrdinal: vi.fn(),
  navigateToSession: vi.fn(),
  navigate: vi.fn(),
  setProjectFilter: vi.fn(),
  getApiV1RecentEdits: vi.fn(async () => responseForPath("/a/b/config.go")),
}));

vi.mock("../../api/generated/index", () => ({
  RecentFileActivityService: {
    getApiV1RecentEdits: mocks.getApiV1RecentEdits,
  },
}));

vi.mock("../../api/runtime.js", () => ({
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

function responseForPath(
  filePath: string,
  outcome: DbFileActivity["last_outcome"] = "completed",
  completion?: Pick<DbFileActivity, "last_completed_at" | "last_completed_session_id">,
) {
  return {
    files: [
      {
        project: "agentsview",
        file_path: filePath,
        call_count: 3,
        session_count: 1,
        last_activity_at: "2026-06-24T12:00:00Z",
        last_session_id: "s1",
        last_outcome: outcome,
        ...completion,
        calls_truncated: true,
        calls: [
          {
            session_id: "s1",
            ordinal: 12,
            call_index: 0,
            tool_name: "Edit",
            category: "Edit",
            outcome,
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
    setLocale("en");
  });

  it("aborts the visible page read when unmounted", async () => {
    mocks.getApiV1RecentEdits.mockImplementationOnce(() => new Promise(() => {}));
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    const signal = vi.mocked(RecentFileActivityService.getApiV1RecentEdits).mock.calls[0]?.[1]
      ?.signal;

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
      "Attempts",
      "Last edit",
    ]);
  });

  it("shows truncation hint when calls_truncated is true", async () => {
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const fileRowBtn = document.querySelector<HTMLButtonElement>(".re-file-row");
    fileRowBtn!.click();
    await tick();

    const truncated = document.querySelector(".re-truncated");
    expect(truncated).not.toBeNull();
  });

  it("marks the latest failure and shows a completed edit outside the visible calls", async () => {
    mocks.getApiV1RecentEdits.mockResolvedValueOnce(
      responseForPath("ticket.txt", "errored", {
        last_completed_session_id: "earlier",
        last_completed_at: "2026-06-24T10:00:00Z",
      }),
    );
    component = mount(RecentEditsPage, { target: document.body });
    const marker = await vi.waitFor(() => {
      const el = document.querySelector<HTMLElement>('.re-file-row [role="img"]');
      expect(el?.title).toContain("Latest attempt failed · Last completed edit");
      return el!;
    });
    expect(marker.getAttribute("aria-label")).toBe(marker.title);
    document.querySelector<HTMLButtonElement>(".re-path")!.click();
    await tick();
    const summary = document.querySelector(".re-completion")?.textContent;
    expect(summary).toContain("Last completed edit");
    expect(summary).toContain("earlier");
  });

  it.each([
    ["errored", "Failed"],
    ["unknown", "No outcome"],
    ["completed", ""],
  ] as const)("shows the recorded %s outcome", async (outcome, label) => {
    mocks.getApiV1RecentEdits.mockResolvedValueOnce(responseForPath("ticket.txt", outcome));
    component = mount(RecentEditsPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".re-path")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".re-path")!.click();
    await tick();
    expect(document.querySelector(".re-edit .re-outcome")?.textContent?.trim() ?? "").toBe(label);
    expect(document.querySelector(".re-completion")?.textContent?.trim()).toBe(
      outcome === "completed" ? undefined : "No completed edit recorded",
    );
    const marker = document.querySelector<HTMLElement>(".re-file-row [role=img]");
    expect(marker !== null).toBe(outcome !== "completed");
    if (outcome === "unknown") {
      expect(marker?.textContent?.trim()).toBe("?");
      expect(marker?.title).toBe("No outcome");
      expect(marker?.getAttribute("aria-label")).toBe(marker?.title);
    }
  });

  it("labels the last completed session when its time is missing", async () => {
    mocks.getApiV1RecentEdits.mockResolvedValueOnce(
      responseForPath("ticket.txt", "errored", {
        last_completed_session_id: "earlier",
      }),
    );
    component = mount(RecentEditsPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".re-path")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".re-path")!.click();
    await tick();
    expect(document.querySelector(".re-completion")?.textContent?.trim()).toBe(
      "Last completed edit earlier",
    );
  });

  it("calls scrollToOrdinal and navigateToSession on edit click", async () => {
    component = mount(RecentEditsPage, { target: document.body });
    await tick();
    await tick();

    const fileRowBtn = document.querySelector<HTMLButtonElement>(".re-file-row");
    fileRowBtn!.click();
    await tick();

    const editBtn = document.querySelector<HTMLButtonElement>(".re-edit");
    expect(editBtn).not.toBeNull();
    editBtn!.click();
    await tick();

    expect(mocks.scrollToOrdinal).toHaveBeenCalledWith(12, "s1");
    expect(mocks.navigateToSession).toHaveBeenCalledWith("s1");
  });

  it("derives the load-more offset from the loaded file count", async () => {
    const fileAt = (path: string, ts: string, sid: string) => ({
      project: "p",
      file_path: path,
      call_count: 1,
      session_count: 1,
      last_activity_at: ts,
      last_session_id: sid,
      last_outcome: "unknown" as const,
      calls_truncated: false,
      calls: [],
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
      call_count: 1,
      session_count: 1,
      last_activity_at: "2026-06-24T12:00:00Z",
      last_session_id: "s1",
      last_outcome: "unknown" as const,
      calls_truncated: false,
      calls: [],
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
