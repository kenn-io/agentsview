// @vitest-environment jsdom
import { composingKeydowns } from "../../test/ime.js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { fireEvent, screen } from "@testing-library/svelte";
import { mount, tick, unmount } from "svelte";
import type { DbProjectInventoryRow } from "../../api/generated/index";
import ProjectWorkspace from "./ProjectWorkspace.svelte";
import { m } from "../../i18n/index.js";
import { data } from "../../stores/data.svelte.js";

const api = vi.hoisted(() => ({
  candidates: vi.fn(),
  listSessions: vi.fn(),
  listMessages: vi.fn(),
  preview: vi.fn(),
  apply: vi.fn(),
  assignSession: vi.fn(),
  clearSession: vi.fn(),
}));

vi.mock("../../api/generated/index", () => ({
  DataService: {
    getApiV1DataProjectReclassificationCandidates: api.candidates,
    getApiV1DataProjectsByProjectKeySessions: api.listSessions,
  },
  SessionsService: {
    getApiV1SessionsByIdMessages: api.listMessages,
  },
  SettingsService: {
    postApiV1SettingsWorktreeMappingsPreview: api.preview,
    postApiV1SettingsWorktreeMappingsReclassify: api.apply,
    putApiV1SettingsSessionProjectAssignmentsBySessionId: api.assignSession,
    deleteApiV1SettingsSessionProjectAssignmentsBySessionId: api.clearSession,
  },
}));
vi.mock("../../api/runtime.js", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../api/runtime.js")>();
  return {
    ...actual,
    isAbortError: vi.fn(() => false),
    isRemoteConnection: vi.fn(() => false),
  };
});

const candidate = {
  id: "candidate-1",
  machine: "remote.example",
  suggested_prefix: "/srv/worktrees/example/repo/branch",
  contributing_sessions: 3,
  distinct_cwds: 2,
  evidence_kind: "identity",
  evidence_root: "/srv/worktrees/example/repo/branch",
  examples: [],
  available: true,
};

function makeRow(overrides: Partial<DbProjectInventoryRow> = {}): DbProjectInventoryRow {
  return {
    agents: 2,
    distinct_cwds: 3,
    enabled_rules_targeting: 0,
    first_activity: "2026-01-05T10:00:00Z",
    label: "wrong-project",
    last_activity: "2026-03-09T18:30:00Z",
    machines: 2,
    project_key: "pl1:sha256:wrong",
    recorded_as_original: false,
    sessions: 9,
    ...overrides,
  };
}

async function flush() {
  await tick();
  await Promise.resolve();
  await tick();
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe("ProjectWorkspace", () => {
  let component: ReturnType<typeof mount> | undefined;

  beforeEach(() => {
    data.includeAutomatedPreviews = false;
    api.candidates.mockReset();
    api.listSessions.mockReset();
    api.listMessages.mockReset();
    api.preview.mockReset();
    api.apply.mockReset();
    api.assignSession.mockReset();
    api.clearSession.mockReset();
    api.candidates.mockResolvedValue({ candidates: [] });
    api.listSessions.mockResolvedValue({
      sessions: [
        {
          id: "session-1",
          project: "wrong-project",
          cwd: "/srv/worktrees/example/repo",
          display_name: "Fix project mapping",
          first_message: "Work out which project this session belongs to",
          agent: "codex",
          started_at: "2026-03-09T18:30:00Z",
          is_automated: false,
        },
        {
          id: "session-2",
          project: "wrong-project",
          cwd: "/srv/worktrees/example/repo",
          display_name: "Investigate folders",
          first_message: "Identify the repository",
          agent: "codex",
          started_at: "2026-03-09T18:29:00Z",
          is_automated: false,
        },
      ],
      total: 2,
    });
    api.listMessages.mockResolvedValue({
      count: 2,
      messages: [
        {
          has_context_tokens: false,
          has_output_tokens: false,
          id: 1,
          session_id: "session-1",
          ordinal: 0,
          role: "user",
          content: "Work out which project this session belongs to",
          timestamp: "2026-03-09T18:30:00Z",
          has_thinking: false,
          thinking_text: "",
          has_tool_use: false,
          content_length: 47,
          model: "",
          context_tokens: 0,
          output_tokens: 0,
          is_system: false,
        },
        {
          has_context_tokens: false,
          has_output_tokens: false,
          id: 2,
          session_id: "session-1",
          ordinal: 1,
          role: "assistant",
          content: "The repository layout shows this belongs to project A.",
          timestamp: "2026-03-09T18:31:00Z",
          has_thinking: false,
          thinking_text: "",
          has_tool_use: false,
          content_length: 53,
          model: "codex",
          context_tokens: 0,
          output_tokens: 0,
          is_system: false,
        },
      ],
    });
    api.assignSession.mockResolvedValue({
      session_id: "session-1",
      project: "target-project",
      created_at: "2026-03-09T18:35:00Z",
      updated_at: "2026-03-09T18:35:00Z",
    });
    api.clearSession.mockResolvedValue({
      session_id: "session-1",
      project: "wrong-project",
    });
  });

  afterEach(() => {
    if (component) void unmount(component);
    component = undefined;
    document.body.innerHTML = "";
  });

  function render(overrides: Record<string, unknown> = {}) {
    component = mount(ProjectWorkspace, {
      target: document.body,
      props: {
        row: makeRow(),
        projects: [{ name: "target-project", session_count: 12 }],
        readOnly: false,
        onClose: vi.fn(),
        onRefresh: vi.fn().mockResolvedValue(true),
        onComplete: vi.fn(),
        onOpenRules: vi.fn(),
        ...overrides,
      },
    });
  }

  it("renders the compact project context with counts, suggestions, and active rules", async () => {
    api.candidates.mockResolvedValue({ candidates: [candidate] });
    render({ row: makeRow({ enabled_rules_targeting: 2, recorded_as_original: true }) });
    await flush();

    expect(screen.getByRole("heading", { name: "wrong-project" })).toBeTruthy();
    const text = document.body.textContent ?? "";
    expect(text).toContain(m.data_summary_sessions({ count: 9 }));
    expect(text).toContain(m.data_summary_machines({ count: 2 }));
    expect(text).toContain(m.data_summary_folder_suggestions({ count: 1 }));
    expect(text).toContain(m.data_rules_targeting({ count: 2 }));
  });

  it("falls back to the localized unknown label for an empty project label", async () => {
    render({ row: makeRow({ label: "" }) });
    await flush();

    expect(screen.getByRole("heading", { name: m.shared_unknown() })).toBeTruthy();
    const section = document.querySelector("section.workspace");
    expect(section?.getAttribute("aria-label")).toBe(m.shared_unknown());
    // The editor must still receive the raw empty label; it feeds
    // original_project and API calls, not display copy.
    expect(api.candidates.mock.lastCall?.[0]).toEqual({
      project_label: "",
      project_key: "pl1:sha256:wrong",
    });
  });

  it("presents the unknown sentinel as unclassified without changing API identity", async () => {
    render({ row: makeRow({ label: "unknown" }) });
    await flush();

    expect(screen.getByRole("heading", { name: m.data_project_unclassified() })).toBeTruthy();
    expect(api.candidates.mock.lastCall?.[0]).toEqual({
      project_label: "unknown",
      project_key: "pl1:sha256:wrong",
    });
  });

  it("mounts the editor for the row's label and key", async () => {
    render();
    await flush();

    expect(api.candidates.mock.lastCall?.[0]).toEqual({
      project_label: "wrong-project",
      project_key: "pl1:sha256:wrong",
    });
  });

  it("stays open when Escape dismisses a composing word", async () => {
    const onClose = vi.fn();
    render({ onClose });
    await flush();
    const section = document.querySelector("section.workspace")!;

    for (const event of composingKeydowns("Escape")) section.dispatchEvent(event);
    expect(onClose).not.toHaveBeenCalled();

    await fireEvent.keyDown(section, { key: "Escape" });
    expect(onClose).toHaveBeenCalledOnce();
  });

  it("requests non-automated sessions before loading the selected transcript", async () => {
    render();
    await flush();
    await flush();

    expect(api.listSessions.mock.lastCall?.[0]).toEqual({
      projectKey: "pl1:sha256:wrong",
    });
    expect(api.listSessions.mock.lastCall?.[1]).toEqual({
      cursor: undefined,
      limit: 20,
      include_automated: false,
    });
    expect(api.listMessages).toHaveBeenCalledWith(
      {
        id: "session-1",
      },
      {
        limit: 12,
        direction: "asc",
        roles: "user,assistant",
      },
      { signal: expect.any(AbortSignal) },
    );
    expect(screen.getByText("The repository layout shows this belongs to project A.")).toBeTruthy();
    expect(screen.queryByTitle(m.message_content_pin_message())).toBeNull();
  });

  it("keeps cached transcript content when a session left behind fails", async () => {
    const secondMessages = deferred<never>();
    api.listMessages.mockImplementation(({ id }: { id: string }) => {
      if (id === "session-2") return secondMessages.promise;
      return Promise.resolve({
        count: 1,
        messages: [
          {
            has_context_tokens: false,
            has_output_tokens: false,
            id: 1,
            session_id: "session-1",
            ordinal: 0,
            role: "user",
            content: "Cached mapping context",
            timestamp: "2026-03-09T18:30:00Z",
            has_thinking: false,
            thinking_text: "",
            has_tool_use: false,
            content_length: 22,
            model: "",
            context_tokens: 0,
            output_tokens: 0,
            is_system: false,
          },
        ],
      });
    });
    render();
    await flush();
    await flush();
    await fireEvent.click(
      screen.getByRole("button", { name: m.data_reclassify_session_preview_next() }),
    );
    await fireEvent.click(
      screen.getByRole("button", { name: m.data_reclassify_session_preview_previous() }),
    );
    secondMessages.reject(new Error("late failure"));
    await flush();

    expect(screen.getByText("Cached mapping context")).toBeTruthy();
    expect(screen.queryByText(m.data_reclassify_session_preview_failed())).toBeNull();
  });

  it("fetches the next session page only when navigation reaches its boundary", async () => {
    api.listSessions.mockImplementation((_path, params) => {
      if (!params.cursor)
        return Promise.resolve({
          sessions: [{ id: "session-1" }, { id: "session-2" }],
          total: 3,
          next_cursor: "next-page",
        });
      expect(params.cursor).toBe("next-page");
      return Promise.resolve({ sessions: [{ id: "session-3" }], total: 3 });
    });
    render();
    await flush();
    expect(api.listSessions).toHaveBeenCalledTimes(1);
    expect(api.listMessages).toHaveBeenCalledTimes(1);
    expect(screen.getByText("1 of 3")).toBeTruthy();
    await fireEvent.click(
      screen.getByRole("button", { name: m.data_reclassify_session_preview_next() }),
    );
    await flush();
    expect(api.listSessions).toHaveBeenCalledTimes(1);
    expect(screen.getByText("2 of 3")).toBeTruthy();
    await fireEvent.click(
      screen.getByRole("button", { name: m.data_reclassify_session_preview_next() }),
    );
    await flush();
    expect(api.listSessions).toHaveBeenCalledTimes(2);
    expect(api.listSessions.mock.lastCall?.[1]).toEqual({
      cursor: "next-page",
      limit: 20,
      include_automated: false,
    });
    expect(api.listMessages.mock.lastCall?.[0]).toEqual({ id: "session-3" });
    expect(screen.getByText("3 of 3")).toBeTruthy();
    await fireEvent.click(
      screen.getByRole("button", { name: m.data_reclassify_session_preview_previous() }),
    );
    await flush();
    expect(api.listSessions).toHaveBeenCalledTimes(2);
    expect(screen.getByText("2 of 3")).toBeTruthy();
  });

  it("can include automated sessions when the non-automated selection is empty", async () => {
    api.listSessions.mockImplementation((_path, params) =>
      Promise.resolve(
        params.include_automated
          ? { sessions: [{ id: "automated-session", is_automated: true }], total: 1 }
          : { sessions: [], total: 0 },
      ),
    );
    render();
    await flush();
    const filter = screen.getByRole("button", { name: m.sidebar_filters_include_automated() });
    expect(filter.getAttribute("aria-pressed")).toBe("false");
    expect(screen.getByText(m.data_reclassify_session_preview_filtered_empty())).toBeTruthy();
    expect(api.listMessages).not.toHaveBeenCalled();
    await fireEvent.click(filter);
    await flush();
    expect(api.listSessions.mock.lastCall?.[1].include_automated).toBe(true);
    expect(api.listMessages.mock.lastCall?.[0]).toEqual({ id: "automated-session" });
    expect(screen.getByText("1 of 1")).toBeTruthy();
    expect(filter.getAttribute("aria-pressed")).toBe("true");
    expect(screen.queryByText(m.data_reclassify_session_preview_filtered_empty())).toBeNull();
  });

  it("retries a failed next page without moving the user", async () => {
    let failNext = true;
    api.listSessions.mockImplementation((_path, params) => {
      if (!params.cursor)
        return Promise.resolve({
          sessions: [{ id: "session-1" }, { id: "session-2" }],
          total: 3,
          next_cursor: "next-page",
        });
      if (failNext) return Promise.reject(new Error("down"));
      return Promise.resolve({ sessions: [{ id: "session-3" }], total: 3 });
    });
    render();
    await flush();
    const press = async (name: string) => {
      await fireEvent.click(screen.getByRole("button", { name }));
      await flush();
    };
    const next = m.data_reclassify_session_preview_next();
    await press(next);
    await press(next);
    expect(screen.getByText(m.data_reclassify_session_preview_failed())).toBeTruthy();
    expect(screen.getByText("2 of 3")).toBeTruthy();

    await press(m.data_reclassify_session_preview_previous());
    failNext = false;
    await press(m.shared_retry());
    expect(api.listSessions.mock.lastCall?.[1]).toMatchObject({ cursor: "next-page" });
    expect(screen.queryByText(m.data_reclassify_session_preview_failed())).toBeNull();
    expect(screen.getByText("1 of 3")).toBeTruthy();

    await press(next);
    await press(next);
    expect(screen.getByText("3 of 3")).toBeTruthy();
  });

  it("hides the next-page Retry while a filter reload runs", async () => {
    const reload = deferred<unknown>();
    api.listSessions.mockImplementation((_path, params) => {
      if (params.cursor) return Promise.reject(new Error("down"));
      if (params.include_automated) return reload.promise;
      return Promise.resolve({
        sessions: [{ id: "session-1" }, { id: "session-2" }],
        total: 9,
        next_cursor: "old-cursor",
      });
    });
    render();
    await flush();
    const press = async (name: string) => {
      await fireEvent.click(screen.getByRole("button", { name }));
      await flush();
    };
    await press(m.data_reclassify_session_preview_next());
    await press(m.data_reclassify_session_preview_next());
    expect(screen.getByRole("button", { name: m.shared_retry() })).toBeTruthy();

    await press(m.sidebar_filters_include_automated());
    expect(screen.queryByRole("button", { name: m.shared_retry() })).toBeNull();

    reload.resolve({ sessions: [{ id: "automated-session" }], total: 1 });
    await flush();
    expect(screen.getByText("1 of 1")).toBeTruthy();
  });

  it("reloads the session list on Retry", async () => {
    api.listSessions.mockRejectedValueOnce(new Error("down"));
    render();
    await flush();
    expect(screen.getByText(m.data_reclassify_session_preview_failed())).toBeTruthy();

    await fireEvent.click(screen.getByRole("button", { name: m.shared_retry() }));
    await flush();
    expect(screen.queryByText(m.data_reclassify_session_preview_failed())).toBeNull();
    expect(screen.getByText("1 of 2")).toBeTruthy();
  });

  it("keeps the session list error and Retry while the retry runs", async () => {
    api.listSessions.mockRejectedValueOnce(new Error("down"));
    api.listSessions.mockReturnValue(new Promise(() => {}));
    render();
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: m.shared_retry() }));
    await flush();
    expect(screen.getByText(m.data_reclassify_session_preview_failed())).toBeTruthy();
    expect(screen.getByRole("button", { name: m.shared_retry() })).toBeTruthy();
  });

  it("reloads the transcript on Retry", async () => {
    api.listMessages.mockRejectedValueOnce(new Error("down"));
    render();
    await flush();
    await flush();
    expect(screen.getByText(m.data_reclassify_session_preview_failed())).toBeTruthy();

    await fireEvent.click(screen.getByRole("button", { name: m.shared_retry() }));
    await flush();
    expect(screen.queryByText(m.data_reclassify_session_preview_failed())).toBeNull();
    expect(screen.getByText("The repository layout shows this belongs to project A.")).toBeTruthy();
  });

  it("keeps a session without messages available for mapping", async () => {
    api.listSessions.mockResolvedValue({
      sessions: [{ id: "empty-session", message_count: 0, cwd: "/tmp/example" }],
      total: 1,
    });
    api.listMessages.mockResolvedValue({ messages: [] });
    render();
    await flush();
    expect(screen.getByText("1 of 1")).toBeTruthy();
    expect(screen.getByText(m.data_reclassify_session_preview_no_message())).toBeTruthy();
    expect(screen.getByText(m.data_session_assignment_heading())).toBeTruthy();
  });

  it("assigns only the active session to a selected project", async () => {
    const onRefresh = vi.fn().mockResolvedValue(true);
    render({ onRefresh });
    await flush();
    await flush();

    api.listSessions.mockResolvedValueOnce({
      sessions: [
        {
          id: "session-automated",
          project: "wrong-project",
          cwd: "/srv/worktrees/example/repo",
          display_name: "Automated review",
          first_message: "Review the changes",
          agent: "codex",
          started_at: "2026-03-09T18:32:00Z",
          is_automated: true,
        },
      ],
      total: 1,
    });

    await fireEvent.click(screen.getByTitle(m.data_session_assignment_target()));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "target-project 12" }));
    await flush();
    await fireEvent.click(screen.getByRole("button", { name: m.data_session_assignment_save() }));
    await flush();

    expect(api.assignSession).toHaveBeenCalledWith(
      {
        sessionId: "session-1",
      },
      { project: "target-project" },
    );
    expect(onRefresh).toHaveBeenCalledWith("pl1:sha256:wrong", "target-project");
    expect(api.listMessages).toHaveBeenLastCalledWith(
      {
        id: "session-automated",
      },
      {
        limit: 12,
        direction: "asc",
        roles: "user,assistant",
      },
      { signal: expect.any(AbortSignal) },
    );
  });

  it("disables carousel navigation while an assignment is pending", async () => {
    const assignment = deferred<{
      session_id: string;
      project: string;
      created_at: string;
      updated_at: string;
    }>();
    api.assignSession.mockReturnValueOnce(assignment.promise);
    render();
    await flush();
    await flush();

    await fireEvent.click(screen.getByTitle(m.data_session_assignment_target()));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "target-project 12" }));
    await flush();
    await fireEvent.click(screen.getByRole("button", { name: m.data_session_assignment_save() }));
    await flush();

    expect(
      screen
        .getByRole("button", { name: m.data_reclassify_session_preview_previous() })
        .getAttribute("disabled"),
    ).not.toBeNull();
    expect(
      screen
        .getByRole("button", { name: m.data_reclassify_session_preview_next() })
        .getAttribute("disabled"),
    ).not.toBeNull();

    assignment.resolve({
      session_id: "session-1",
      project: "target-project",
      created_at: "2026-03-09T18:35:00Z",
      updated_at: "2026-03-09T18:35:00Z",
    });
    await flush();
  });

  it("reports when an assignment is saved but inventory refresh fails", async () => {
    render({ onRefresh: vi.fn().mockResolvedValue(false) });
    await flush();
    await flush();

    await fireEvent.click(screen.getByTitle(m.data_session_assignment_target()));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "target-project 12" }));
    await flush();
    await fireEvent.click(screen.getByRole("button", { name: m.data_session_assignment_save() }));
    await flush();

    expect(api.assignSession).toHaveBeenCalledTimes(1);
    expect(api.listSessions).toHaveBeenCalledTimes(2);
    expect(screen.getByText(m.data_session_assignment_refresh_failed())).toBeTruthy();
  });

  it("keeps the refresh warning visible when reassignment empties the preview", async () => {
    render({ onRefresh: vi.fn().mockResolvedValue(false) });
    await flush();
    await flush();
    api.listSessions.mockResolvedValueOnce({ sessions: [], total: 0 });

    await fireEvent.click(screen.getByTitle(m.data_session_assignment_target()));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "target-project 12" }));
    await flush();
    await fireEvent.click(screen.getByRole("button", { name: m.data_session_assignment_save() }));
    await flush();

    expect(screen.getByText(m.data_session_assignment_refresh_failed())).toBeTruthy();
  });

  it("shows assignment provenance and restores automatic classification", async () => {
    api.listSessions.mockResolvedValueOnce({
      sessions: [
        {
          id: "session-1",
          project: "manual-project",
          project_assigned: true,
          cwd: "/srv/worktrees/example/repo",
          display_name: "Fix project mapping",
          first_message: "Work out which project this session belongs to",
          agent: "codex",
          started_at: "2026-03-09T18:30:00Z",
          is_automated: false,
        },
      ],
      total: 1,
    });
    render();
    await flush();
    await flush();

    expect(screen.getByText(m.data_session_assignment_manual())).toBeTruthy();
    await fireEvent.click(
      screen.getByRole("button", {
        name: m.data_session_assignment_use_automatic(),
      }),
    );
    await flush();

    expect(api.clearSession).toHaveBeenCalledWith({ sessionId: "session-1" });
  });

  it("lets users pin a session to its currently inferred project", async () => {
    const onRefresh = vi.fn().mockResolvedValue(true);
    api.assignSession.mockResolvedValue({
      session_id: "session-1",
      project: "wrong-project",
      created_at: "2026-03-09T18:35:00Z",
      updated_at: "2026-03-09T18:35:00Z",
    });
    render({
      projects: [{ name: "wrong-project", session_count: 9 }],
      onRefresh,
    });
    await flush();
    await flush();

    await fireEvent.click(screen.getByTitle(m.data_session_assignment_target()));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "wrong-project 9" }));
    await flush();
    const assignButton = screen.getByRole("button", {
      name: m.data_session_assignment_save(),
    });
    expect(assignButton.getAttribute("disabled")).toBeNull();
    await fireEvent.click(assignButton);
    await flush();

    expect(api.assignSession).toHaveBeenCalledWith(
      {
        sessionId: "session-1",
      },
      { project: "wrong-project" },
    );
    expect(onRefresh).toHaveBeenCalledWith("pl1:sha256:wrong", "wrong-project");
    expect(api.listMessages).toHaveBeenLastCalledWith(
      {
        id: "session-1",
      },
      {
        limit: 12,
        direction: "asc",
        roles: "user,assistant",
      },
      { signal: expect.any(AbortSignal) },
    );
  });

  it("opens the existing all-folders correction for one selected project", async () => {
    api.candidates.mockResolvedValue({ candidates: [candidate] });
    render();
    await flush();

    await fireEvent.click(
      screen.getByRole("radio", { name: m.data_workspace_map_whole_project() }),
    );
    await flush();

    expect(screen.getByRole("heading", { name: m.data_batch_correction_heading() })).toBeTruthy();
    expect(screen.getByRole("radio", { name: m.data_workspace_correct_one_folder() })).toBeTruthy();
    expect(api.candidates.mock.lastCall?.[0]).toEqual({
      project_label: "wrong-project",
      project_key: "pl1:sha256:wrong",
    });
  });

  it("invokes onClose from the close button and from Escape inside the panel", async () => {
    const onClose = vi.fn();
    render({ onClose });
    await flush();

    const closeButton = screen.getByRole("button", { name: m.data_workspace_close() });
    await fireEvent.click(closeButton);
    expect(onClose).toHaveBeenCalledTimes(1);

    await fireEvent.keyDown(closeButton, { key: "Escape" });
    expect(onClose).toHaveBeenCalledTimes(2);
  });

  it("closes only the target-project dropdown on Escape, without calling onClose", async () => {
    const onClose = vi.fn();
    api.candidates.mockResolvedValue({ candidates: [candidate] });
    render({ onClose });
    await flush();

    await fireEvent.click(screen.getByTitle("Project"));
    await fireEvent.keyDown(screen.getByRole("combobox"), { key: "Escape" });

    expect(onClose).not.toHaveBeenCalled();
  });

  it("passes readOnly through to the editor", async () => {
    render({ readOnly: true });
    await flush();

    expect(screen.getByRole("note").textContent).toContain(m.data_reclassify_read_only());
  });
});
