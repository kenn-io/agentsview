// @vitest-environment jsdom
import { RecentFileActivityService, type DbFileActivity } from "../../api/generated/index";
import { toolCallFingerprint } from "../../utils/tool-call-fingerprint.js";
import { describe, it, expect, vi, beforeEach, afterEach } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { setLocale } from "../../i18n/index.js";

const mocks = vi.hoisted(() => ({
  scrollToOrdinal: vi.fn(),
  navigateToSession: vi.fn(),
  navigate: vi.fn(),
  getMessages: vi.fn(),
  setProjectFilter: vi.fn(),
  getApiV1RecentEdits: vi.fn(async () => responseForPath("/a/b/config.go")),
}));

vi.mock("../../api/generated/index", () => ({
  RecentFileActivityService: {
    getApiV1RecentEdits: mocks.getApiV1RecentEdits,
  },
  SessionsService: {
    getApiV1SessionsByIdMessages: mocks.getMessages,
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
            call_fingerprint: "00000000",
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
    expect(document.querySelector(".re-edit .re-outcome")?.textContent?.trim()).toBe("Failed");
    unmount(component);
    mocks.getApiV1RecentEdits.mockResolvedValueOnce(responseForPath("ticket.txt", "errored"));
    component = mount(RecentEditsPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".re-path")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".re-path")!.click();
    await tick();
    expect(document.querySelector(".re-completion")?.textContent?.trim()).toBe(
      "No completed edit recorded",
    );
  });

  it.each([
    ["unknown", "No outcome"],
    ["completed", ""],
  ] as const)("shows the recorded %s outcome", async (outcome, label) => {
    mocks.getApiV1RecentEdits.mockResolvedValueOnce(responseForPath("ticket.txt", outcome));
    component = mount(RecentEditsPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".re-path")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".re-path")!.click();
    await tick();
    expect(document.querySelector(".re-edit .re-outcome")?.textContent?.trim() ?? "").toBe(label);
    if (outcome === "completed") {
      expect(document.querySelector(".re-completion")).toBeNull();
    } else {
      expect(document.querySelector(".re-completion")?.textContent?.trim()).toBe(
        "No completed edit recorded",
      );
    }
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

  describe("opening an edit", () => {
    const EDIT_INPUT = '{"file_path":"/a/b/config.go","new_string":"x"}';
    const OTHER_INPUT = '{"file_path":"/a/b/config.go","new_string":"y"}';
    const FP = toolCallFingerprint("Edit", EDIT_INPUT);

    function savedEdit(over: Record<string, unknown> = {}) {
      return {
        session_id: "s1",
        ordinal: 1,
        call_index: 0,
        tool_name: "Edit",
        category: "Edit",
        tool_use_id: "tu1",
        call_fingerprint: FP,
        outcome: "completed" as const,
        timestamp: "2026-06-24T12:00:00Z",
        ...over,
      };
    }

    function list(calls: ReturnType<typeof savedEdit>[]) {
      return {
        files: [
          {
            project: "agentsview",
            file_path: "/a/b/config.go",
            call_count: calls.length,
            session_count: 1,
            last_activity_at: "2026-06-24T12:00:00Z",
            last_session_id: "s1",
            last_outcome: "completed" as const,
            calls_truncated: false,
            calls,
          },
        ],
        has_more: false,
      };
    }

    function toolCall(over: Record<string, unknown> = {}) {
      return {
        tool_name: "Edit",
        input_json: EDIT_INPUT,
        tool_use_id: "tu1",
        call_index: 0,
        ...over,
      };
    }

    function message(ordinal: number, toolCalls: Record<string, unknown>[] = []) {
      return { messages: [{ ordinal, tool_calls: toolCalls }], count: 1 };
    }

    async function mountAndExpand(calls: ReturnType<typeof savedEdit>[]) {
      mocks.getApiV1RecentEdits.mockResolvedValueOnce(list(calls));
      component = mount(RecentEditsPage, { target: document.body });
      await tick();
      await tick();
      document.querySelector<HTMLButtonElement>(".re-file-row")!.click();
      await tick();
    }

    async function settle() {
      for (let i = 0; i < 4; i++) await tick();
    }

    async function clickEdit(index = 0) {
      document.querySelectorAll<HTMLButtonElement>(".re-edit")[index]!.click();
      await settle();
    }

    const changedNotice = () =>
      [...document.querySelectorAll(".re-changed")].map((el) => el.textContent ?? "");

    function reloadButton() {
      return document.querySelector<HTMLButtonElement>(".re-changed button")!;
    }

    it("opens the third of three parallel edits on its own call", async () => {
      const inputs = ["a", "b", "c"].map(
        (v) => `{"file_path":"/a/b/config.go","new_string":"${v}"}`,
      );
      const calls = inputs.map((input, i) =>
        savedEdit({
          call_index: i,
          tool_use_id: `tu${i}`,
          call_fingerprint: toolCallFingerprint("Edit", input),
        }),
      );
      mocks.getMessages.mockResolvedValueOnce(
        message(
          1,
          inputs.map((input, i) =>
            toolCall({ input_json: input, tool_use_id: `tu${i}`, call_index: i }),
          ),
        ),
      );
      await mountAndExpand(calls);
      await clickEdit(2);

      expect(mocks.getMessages).toHaveBeenCalledWith(
        { id: "s1" },
        { from: 1, limit: 1, direction: "asc" },
        { signal: expect.any(AbortSignal) as AbortSignal },
      );
      expect(mocks.scrollToOrdinal).toHaveBeenCalledWith(1, "s1", {
        index: 2,
        toolUseId: "tu2",
        fingerprint: toolCallFingerprint("Edit", inputs[2]!),
      });
      expect(mocks.navigateToSession).toHaveBeenCalledWith("s1");
    });

    it("shows a notice instead of selecting the plain text that replaced the edit, then jumps from the reloaded list", async () => {
      mocks.getMessages
        .mockResolvedValueOnce(message(1))
        .mockResolvedValueOnce(message(3, [toolCall()]));
      await mountAndExpand([savedEdit()]);
      await clickEdit();

      expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
      expect(mocks.navigateToSession).not.toHaveBeenCalled();
      expect(changedNotice()).toHaveLength(1);
      expect(changedNotice()[0]).toContain("This edit has changed.");
      // The notice sits right below the clicked edit.
      const edit = document.querySelector(".re-edit")!;
      expect(edit.nextElementSibling?.classList.contains("re-changed")).toBe(true);

      mocks.getApiV1RecentEdits.mockResolvedValueOnce(list([savedEdit({ ordinal: 3 })]));
      reloadButton().click();
      await settle();
      expect(changedNotice()).toEqual([]);

      await clickEdit();
      expect(mocks.scrollToOrdinal).toHaveBeenCalledWith(3, "s1", {
        index: 0,
        toolUseId: "tu1",
        fingerprint: FP,
      });
      expect(mocks.navigateToSession).toHaveBeenCalledWith("s1");
    });

    it.each([
      [
        "a reused tool ID holds a different input",
        () => message(1, [toolCall({ input_json: OTHER_INPUT })]),
      ],
      ["the tool ID differs", () => message(1, [toolCall({ tool_use_id: "other" })])],
      ["the saved ordinal is gone", () => message(2, [toolCall()])],
    ])("shows the notice when %s", async (_description, response) => {
      mocks.getMessages.mockResolvedValueOnce(response());
      await mountAndExpand([savedEdit()]);
      await clickEdit();

      expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
      expect(mocks.navigateToSession).not.toHaveBeenCalled();
      expect(changedNotice()).toHaveLength(1);
    });

    it("opens the session anyway when the read fails", async () => {
      mocks.getMessages.mockRejectedValueOnce(new Error("offline"));
      await mountAndExpand([savedEdit()]);
      await clickEdit();

      expect(mocks.scrollToOrdinal).toHaveBeenCalledWith(1, "s1", {
        index: 0,
        toolUseId: "tu1",
        fingerprint: FP,
      });
      expect(mocks.navigateToSession).toHaveBeenCalledWith("s1");
      expect(changedNotice()).toEqual([]);
    });

    describe("while the check is still reading", () => {
      let finish: (value: unknown) => void;

      async function startPendingJump() {
        mocks.getMessages.mockImplementationOnce(
          () => new Promise((resolve) => (finish = resolve)),
        );
        await mountAndExpand([savedEdit()]);
        await clickEdit();
      }

      async function finishRead() {
        finish(message(1, [toolCall()]));
        await settle();
      }

      it("does not jump after Reload list", async () => {
        await startPendingJump();
        const signal = (mocks.getMessages.mock.calls[0]![2] as { signal: AbortSignal }).signal;
        mocks.getApiV1RecentEdits.mockResolvedValueOnce(list([savedEdit()]));
        document.querySelector<HTMLButtonElement>(".re-refresh")!.click();
        await settle();
        await finishRead();

        expect(signal.aborted).toBe(true);
        expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
        expect(mocks.navigateToSession).not.toHaveBeenCalled();
      });

      it("still opens the session after the edits are collapsed", async () => {
        await startPendingJump();
        document.querySelector<HTMLButtonElement>(".re-file-row")!.click();
        await settle();
        await finishRead();

        expect(mocks.scrollToOrdinal).toHaveBeenCalledWith(1, "s1", {
          index: 0,
          toolUseId: "tu1",
          fingerprint: FP,
        });
        expect(mocks.navigateToSession).toHaveBeenCalledWith("s1");
      });

      it("does not jump after the search changes", async () => {
        vi.useFakeTimers();
        try {
          await startPendingJump();
          const input = document.querySelector<HTMLInputElement>(".re-search input")!;
          input.value = "config";
          input.dispatchEvent(new Event("input", { bubbles: true }));
          await finishRead();

          expect(mocks.scrollToOrdinal).not.toHaveBeenCalled();
          expect(mocks.navigateToSession).not.toHaveBeenCalled();
        } finally {
          vi.useRealTimers();
        }
      });

      it("does not jump after the page unmounts", async () => {
        await startPendingJump();
        const signal = (mocks.getMessages.mock.calls[0]![2] as { signal: AbortSignal }).signal;
        unmount(component!);
        component = undefined;
        await finishRead();

        expect(signal.aborted).toBe(true);
        expect(mocks.navigateToSession).not.toHaveBeenCalled();
      });
    });

    it("hides the notice while the edits are collapsed and shows it again on expand", async () => {
      mocks.getMessages.mockResolvedValueOnce(message(1));
      await mountAndExpand([savedEdit()]);
      await clickEdit();
      expect(changedNotice()).toHaveLength(1);

      document.querySelector<HTMLButtonElement>(".re-file-row")!.click();
      await settle();
      expect(changedNotice()).toEqual([]);
      document.querySelector<HTMLButtonElement>(".re-file-row")!.click();
      await settle();
      expect(changedNotice()).toHaveLength(1);
    });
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
