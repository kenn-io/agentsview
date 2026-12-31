import { flushSync } from "svelte";
import { toStore } from "svelte/store";
import { describe, it, expect, vi, beforeEach, afterEach } from "vite-plus/test";
import { createSessionsStore } from "./sessions.svelte.js";
import { buildSessionGroups, orderSessionGroups } from "./sessionGroups.js";
import { getSessionStatus, recencyKey } from "./sessionStatus.svelte.js";
import {
  parseFiltersFromParams,
  filtersToParams,
  splitExcludeProjectParam,
} from "./sessionFilters.js";
import { SessionsService, SettingsService, type DbSession } from "../api/generated/index";
import { starred } from "./starred.svelte.js";
import { yokedDates } from "./yokedDates.svelte.js";
import type { Filters } from "./sessionFilters.js";
import type { Session } from "../api/types.js";
import { router } from "./router.svelte.js";
import { events } from "./events.svelte.js";
import { ApiError } from "../api/runtime.js";
import { rollingRange } from "../utils/dates.js";
import { dismissFlash, getFlashMessage } from "@kenn-io/kit-ui";

const api = vi.hoisted(() => ({
  listSessions: vi.fn(),
  getSidebarSessionIndex: vi.fn(),
  getDataProjects: vi.fn().mockResolvedValue({ total_sessions: 0 }),
  getSession: vi.fn(),
  getProjects: vi.fn(),
  getAgents: vi.fn(),
  getMachines: vi.fn(),
  getBranches: vi.fn(),
  deleteSession: vi.fn(),
  batchDeleteSessions: vi.fn(),
  restoreSession: vi.fn(),
  getVisibleStars: vi.fn().mockResolvedValue({ session_ids: [] }),
  unstarSession: vi.fn().mockResolvedValue(undefined),
  renameSession: vi.fn(),
  getStats: vi.fn().mockResolvedValue({
    session_count: 0,
    message_count: 0,
    project_count: 0,
    machine_count: 0,
    earliest_session: null,
  }),
  watchEvents: vi.fn((_onEvent: (event: { scope: string }) => void) => ({ close: () => {} })),
}));

type SidebarIndexParams = Parameters<typeof api.getSidebarSessionIndex>[0];

// Install a minimal localStorage mock for the test environment.
const storageData = new Map<string, string>();
Object.defineProperty(globalThis, "localStorage", {
  value: {
    getItem: (key: string) => storageData.get(key) ?? null,
    setItem: (key: string, value: string) => {
      storageData.set(key, value);
    },
    removeItem: (key: string) => {
      storageData.delete(key);
    },
    clear: () => {
      storageData.clear();
    },
  },
  configurable: true,
  writable: true,
});

vi.mock("../api/client.js", () => ({
  watchEvents: api.watchEvents,
}));

vi.mock("../api/runtime.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api/runtime.js")>()),

  isAbortError: vi.fn(
    (error: unknown) => error instanceof DOMException && error.name === "AbortError",
  ),
}));

vi.mock("../api/generated/index", () => ({
  DataService: { getApiV1DataProjects: api.getDataProjects },
  SessionsService: {
    getApiV1SessionIdsResolve: vi.fn(),
    getApiV1Sessions: vi.fn((params) => api.listSessions(params)),
    getApiV1SessionsSidebarIndex: vi.fn((params) => api.getSidebarSessionIndex(params)),
    getApiV1SessionsById: vi.fn(({ id }) => api.getSession(id)),
    deleteApiV1SessionsById: vi.fn(({ id }) => api.deleteSession(id)),
    postApiV1SessionsBatchDelete: vi.fn((body) => api.batchDeleteSessions(body.session_ids)),
    postApiV1SessionsByIdRestore: vi.fn(({ id }) => api.restoreSession(id)),
    patchApiV1SessionsByIdRename: vi.fn(({ id }, body) => api.renameSession(id, body.display_name)),
    getApiV1SessionsByIdChildren: vi.fn().mockResolvedValue([]),
  },
  StarredService: {
    getApiV1Starred: api.getVisibleStars,
    deleteApiV1SessionsByIdStar: api.unstarSession,
  },
  SettingsService: {
    putApiV1SettingsSessionProjectAssignmentsBySessionId: vi.fn(),
    deleteApiV1SettingsSessionProjectAssignmentsBySessionId: vi.fn(),
  },
  MetadataService: {
    getApiV1Projects: vi.fn((params) => api.getProjects(params)),
    getApiV1Agents: vi.fn((params) => api.getAgents(params)),
    getApiV1Machines: vi.fn((params) => api.getMachines(params)),
    getApiV1Branches: vi.fn((params) => api.getBranches(params)),
    getApiV1Stats: vi.fn((params) => api.getStats(params)),
  },
}));

function mockSidebarPage(overrides?: Partial<{ next_cursor: string }>) {
  vi.mocked(api.getSidebarSessionIndex).mockResolvedValue({
    sessions: [],
    total: 0,
    ...overrides,
  });
}

function rejectGeneratedRequestOnAbort(
  request: () => Promise<unknown>,
  signal?: AbortSignal,
): Promise<unknown> {
  const result = request();
  if (!signal) return result;
  return new Promise((resolve, reject) => {
    signal.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")), {
      once: true,
    });
    void result.then(resolve, reject);
  });
}

type SkinnySessionRow = {
  id: string;
  parent_session_id?: string | null;
  relationship_type?: string | null;
  project: string;
  project_assigned?: boolean;
  machine: string;
  source_machines?: string[];
  agent: string;
  agent_label?: string | null;
  entrypoint?: string | null;
  display_name?: string | null;
  started_at: string | null;
  ended_at: string | null;
  created_at: string;
  termination_status?: string | null;
  message_count: number;
  user_message_count: number;
  is_automated: boolean;
  is_teammate?: boolean;
};

function makeSkinnyRow(overrides: Partial<SkinnySessionRow> & { id: string }): SkinnySessionRow {
  return {
    project: "proj",
    machine: "local",
    agent: "claude",
    agent_label: null,
    entrypoint: null,
    display_name: null,
    started_at: null,
    ended_at: null,
    created_at: "2024-01-01T00:00:00Z",
    termination_status: null,
    message_count: 1,
    user_message_count: 1,
    is_automated: false,
    is_teammate: false,
    ...overrides,
  };
}

function mockSidebarIndex(sessions: SkinnySessionRow[] = []) {
  vi.mocked(api.getSidebarSessionIndex).mockResolvedValue({
    sessions,
    total: sessions.length,
    next_cursor: null,
  });
}

function mockGetProjects() {
  vi.mocked(api.getProjects).mockResolvedValue({
    projects: [{ name: "proj", session_count: 1 }],
  });
}

function expectSidebarIndexCalledWith(expected: Partial<SidebarIndexParams>) {
  expect(api.getSidebarSessionIndex).toHaveBeenLastCalledWith(
    expect.objectContaining(generatedParams(expected)),
  );
}

function expectPaginatedSidebarIndexCalledWith(expected: Partial<SidebarIndexParams>) {
  expect(api.getSidebarSessionIndex).toHaveBeenLastCalledWith(
    expect.objectContaining(generatedParams(expected)),
  );
}

function generatedParams(params: Partial<Record<string, unknown>>): Record<string, unknown> {
  const names: Record<string, string> = {
    activeSince: "active_since",
    dateFrom: "date_from",
    dateTo: "date_to",
    excludeProject: "exclude_project",
    healthGrade: "health_grade",
    includeAutomated: "include_automated",
    includeChildren: "include_children",
    includeOneShot: "include_one_shot",
    maxMessages: "max_messages",
    minMessages: "min_messages",
    minToolFailures: "min_tool_failures",
    minUserMessages: "min_user_messages",
  };
  return Object.fromEntries(
    Object.entries(params).map(([key, value]) => [names[key] ?? key, value]),
  );
}

beforeEach(() => {
  events.setAvailable(false);
  vi.mocked(SessionsService.getApiV1SessionIdsResolve).mockReset().mockResolvedValue({ ids: [] });
});

describe("SessionsStore", () => {
  let sessions: ReturnType<typeof createSessionsStore>;

  it.each(["single", "batch"])("shows a failed %s delete and keeps the selection", async (kind) => {
    const store = createSessionsStore();
    store.selectedIds = new Set(["saved"]);
    const error = new ApiError(503, "archive is read-only; retry after maintenance");
    if (kind === "single") api.deleteSession.mockRejectedValueOnce(error);
    else api.batchDeleteSessions.mockRejectedValueOnce(error);
    try {
      await expect(
        kind === "single" ? store.deleteSession("saved") : store.batchDeleteSessions(["saved"]),
      ).rejects.toBe(error);
      expect(getFlashMessage()).toContain("archive is read-only; retry after maintenance");
      expect(store.selectedIds.has("saved")).toBe(true);
      expect(store.recentlyDeleted).toHaveLength(0);
      expect(api.getVisibleStars).not.toHaveBeenCalled();
    } finally {
      dismissFlash();
    }
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    vi.clearAllMocks();
    const resolvedOptions = Intl.DateTimeFormat().resolvedOptions();
    vi.spyOn(Intl.DateTimeFormat.prototype, "resolvedOptions").mockReturnValue({
      ...resolvedOptions,
      timeZone: "America/New_York",
    });

    storageData.clear();
    mockSidebarPage();
    mockSidebarIndex();
    api.getDataProjects.mockResolvedValue({ total_sessions: 0 });
    vi.mocked(SessionsService.getApiV1SessionsSidebarIndex).mockImplementation((params) =>
      api.getSidebarSessionIndex(params),
    );
    vi.mocked(SessionsService.getApiV1SessionsById).mockImplementation(({ id }) =>
      api.getSession(id),
    );
    starred.filterOnly = false;
    starred.ids = new Set();
    yokedDates.setEnabled(false);
    sessions = createSessionsStore();
  });

  describe("archive emptiness", () => {
    it.each([false, true])(
      "clears the panel after an import, hidden by filter %s",
      async (hidden) => {
        vi.useFakeTimers();
        let notify!: (event: { scope: string }) => void;
        const subscribe = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
          notify = fn as (event: { scope: string }) => void;
          return () => {};
        });
        sessions.filters.date = hidden ? "2024-01-01" : "";
        const detach = sessions.attachSidebar();
        try {
          await sessions.load();
          await vi.waitFor(() => expect(sessions.archiveEmpty).toBe(true));
          if (!hidden) mockSidebarIndex([makeSkinnyRow({ id: "imported" })]);
          api.getDataProjects.mockResolvedValue({ total_sessions: 1 });
          notify({ scope: "sessions" });
          await vi.advanceTimersByTimeAsync(300);
          await vi.waitFor(() => expect(sessions.archiveEmpty).toBe(false));
        } finally {
          detach();
          subscribe.mockRestore();
          vi.useRealTimers();
        }
      },
    );

    it.each([
      [3, false, false],
      [0, false, true],
      [3, true, false],
    ] as const)("checks archive emptiness for fixture %#", async (total, visible, empty) => {
      sessions.filters.date = "2024-01-01";
      sessions.archiveEmpty = !empty;
      if (visible) mockSidebarIndex([makeSkinnyRow({ id: "present" })]);
      api.getDataProjects.mockResolvedValue({ total_sessions: total });
      await sessions.load();
      await vi.waitFor(() => expect(sessions.archiveEmpty).toBe(empty));
      if (visible) expect(api.getDataProjects).not.toHaveBeenCalled();
      else expect(api.getDataProjects).toHaveBeenCalledExactlyOnceWith();
    });

    it("discards inventory after a newer sidebar load", async () => {
      let resolveOlder!: (value: { total_sessions: number }) => void;
      api.getDataProjects.mockReturnValueOnce(
        new Promise((resolve) => {
          resolveOlder = resolve;
        }),
      );
      await sessions.load();
      await sessions.load();
      expect(sessions.archiveEmpty).toBe(true);
      resolveOlder({ total_sessions: 3 });
      await Promise.resolve();
      expect(sessions.archiveEmpty).toBe(true);
    });
  });

  it("preserves explicit automated exclusion for annotation requests", async () => {
    sessions.initFromParams({ label: "nightly" });
    await sessions.load();
    expect(api.getSidebarSessionIndex.mock.calls.at(-1)?.[0].include_automated).toBeUndefined();
    sessions.setIncludeAutomatedFilter(false);
    await sessions.load();
    expect(api.getSidebarSessionIndex.mock.calls.at(-1)?.[0].include_automated).toBe(false);
    const detach = sessions.attachSidebar();
    await sessions.load();
    expect(api.getSidebarSessionIndex.mock.calls.at(-1)?.[0].include_automated).toBe(false);
    detach();
  });

  describe("initFromParams", () => {
    it("should default non-numeric min/max to 0", () => {
      sessions.initFromParams({
        min_messages: "abc",
        max_messages: "",
      });
      expect(sessions.filters.minMessages).toBe(0);
      expect(sessions.filters.maxMessages).toBe(0);
    });
  });

  describe("localStorage persistence", () => {
    it("should save filters to localStorage on load", async () => {
      sessions.filters.project = "myproj";
      sessions.filters.agent = "claude";
      await sessions.load();

      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.project).toBe("myproj");
      expect(saved.agent).toBe("claude");
    });

    it("should restore filters from localStorage on create", async () => {
      localStorage.setItem(
        "session-filters",
        JSON.stringify({ project: "saved-proj", agent: "codex" }),
      );
      const store = createSessionsStore();
      expect(store.filters.project).toBe("saved-proj");
      expect(store.filters.agent).toBe("codex");
      // Defaults for fields not in localStorage
      expect(store.filters.minMessages).toBe(0);
      expect(store.filters.includeOneShot).toBe(true);
    });

    it("holds saved filters through root loads and refreshes", async () => {
      const saved = JSON.stringify({
        version: 2,
        project: "saved-project",
        agent: "codex",
      });
      localStorage.setItem("session-filters", saved);
      const store = createSessionsStore();
      store.resetFiltersForRoot();

      await store.load();
      expect(store.filters.project).toBe("");
      expect(localStorage.getItem("session-filters")).toBe(saved);

      const detach = store.attachSidebar();
      store.refreshSidebarIfAttached();
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      });
      expect(localStorage.getItem("session-filters")).toBe(saved);
      detach();
    });

    it("restores saved filters and resumes persistence", async () => {
      const saved = JSON.stringify({
        version: 2,
        project: "saved-project",
        agent: "codex",
      });
      localStorage.setItem("session-filters", saved);
      const store = createSessionsStore();
      store.resetFiltersForRoot();

      store.restoreSavedFilters();
      expect(store.filters.project).toBe("saved-project");
      expect(store.filters.agent).toBe("codex");

      store.filters.project = "updated-project";
      await store.load();
      const persisted = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(persisted).toMatchObject({
        project: "updated-project",
        agent: "codex",
        version: 2,
      });
    });

    it("releases the root hold when filters diverge", async () => {
      const saved = JSON.stringify({
        version: 2,
        project: "saved-project",
        agent: "codex",
      });
      localStorage.setItem("session-filters", saved);
      const store = createSessionsStore();
      store.resetFiltersForRoot();
      store.filters.project = "new-project";

      await store.load();

      const persisted = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(persisted).toMatchObject({
        project: "new-project",
        agent: "",
        version: 2,
      });
    });

    it("keeps the root hold through session deselection", async () => {
      const saved = JSON.stringify({
        version: 2,
        project: "saved-project",
        agent: "codex",
      });
      localStorage.setItem("session-filters", saved);
      const store = createSessionsStore();
      store.resetFiltersForRoot();
      store.selectSession("session-a");
      store.deselectSession();

      await store.load();

      expect(localStorage.getItem("session-filters")).toBe(saved);
    });

    it("should fall back to defaults on corrupted localStorage", () => {
      localStorage.setItem("session-filters", "not json");
      const store = createSessionsStore();
      expect(store.filters.project).toBe("");
      expect(store.filters.includeOneShot).toBe(true);
    });

    it("clears date bounds from legacy unversioned entries", () => {
      // Entries written before provenance tracking may hold rolling bounds
      // persisted as if explicit; only their date fields are dropped.
      localStorage.setItem(
        "session-filters",
        JSON.stringify({
          project: "saved-proj",
          dateFrom: "2025-07-07",
          dateTo: "2026-07-06",
          date: "2025-07-07",
        }),
      );
      const store = createSessionsStore();
      expect(store.filters.project).toBe("saved-proj");
      expect(store.filters.dateFrom).toBe("");
      expect(store.filters.dateTo).toBe("");
      expect(store.filters.date).toBe("");
      // Migration is written back so it runs only once.
      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.version).toBe(2);
      expect(saved.dateFrom).toBe("");
    });

    it("keeps date bounds from versioned entries", () => {
      localStorage.setItem(
        "session-filters",
        JSON.stringify({
          version: 2,
          dateFrom: "2026-01-01",
          dateTo: "2026-01-31",
        }),
      );
      const store = createSessionsStore();
      expect(store.filters.dateFrom).toBe("2026-01-01");
      expect(store.filters.dateTo).toBe("2026-01-31");
    });

    it("stamps the storage version when persisting", async () => {
      sessions.filters.project = "myproj";
      await sessions.load();
      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.version).toBe(2);
    });

    it("queries a heatmap day without saving it, until the dates change", async () => {
      sessions.applyPanelDateFilters({ date_from: "2026-01-01", date_to: "2026-01-31" }, null);
      sessions.listDays = { from: "2026-01-15", to: "2026-01-15" };
      await sessions.load();

      expect(SessionsService.getApiV1SessionsSidebarIndex).toHaveBeenLastCalledWith(
        expect.objectContaining({ date_from: "2026-01-15", date_to: "2026-01-15" }),
        expect.anything(),
      );
      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.dateFrom).toBe("2026-01-01");
      expect(sessions.hasSessionListOnlyFilters).toBe(true);

      sessions.initFromParams({ date_from: "2026-01-01", date_to: "2026-01-31" });
      expect(sessions.listDays?.from).toBe("2026-01-15");
      sessions.initFromParams({ date_from: "2026-02-01", date_to: "2026-02-28" });
      expect(sessions.listDays).toBeNull();
    });

    it("persists rolling bounds as windowDays intent, not dates", async () => {
      vi.useFakeTimers();
      try {
        vi.setSystemTime(new Date(2026, 6, 6, 12, 0));
        sessions.filters.project = "myproj";
        sessions.applyPanelDateFilters({ date_from: "2025-07-07", date_to: "2026-07-06" }, 365);
        await sessions.load();

        const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
        expect(saved.dateFrom).toBe("");
        expect(saved.dateTo).toBe("");
        expect(saved.date).toBe("");
        expect(saved.windowDays).toBe(365);
        expect(saved.project).toBe("myproj");
        // The current tab still queries with the materialized bounds.
        expect(sessions.filters.dateFrom).toBe("2025-07-07");
        expect(sessions.filters.dateTo).toBe("2026-07-06");
      } finally {
        vi.useRealTimers();
      }
    });

    it("rematerializes a persisted rolling window on load", () => {
      localStorage.setItem(
        "session-filters",
        JSON.stringify({ version: 2, project: "p", windowDays: 30 }),
      );
      const store = createSessionsStore();
      const range = rollingRange(30);
      expect(store.filters.dateFrom).toBe(range.from);
      expect(store.filters.dateTo).toBe(range.to);
      expect(store.dateFiltersWindowDays).toBe(30);
      expect(store.filters.project).toBe("p");
    });

    it("ignores an invalid persisted windowDays", () => {
      localStorage.setItem("session-filters", JSON.stringify({ version: 2, windowDays: -5 }));
      const store = createSessionsStore();
      expect(store.filters.dateFrom).toBe("");
      expect(store.dateFiltersWindowDays).toBe(null);
    });

    it("persists explicitly chosen fixed date bounds", async () => {
      sessions.applyPanelDateFilters({ date_from: "2026-01-01", date_to: "2026-01-31" }, null);
      await sessions.load();

      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.dateFrom).toBe("2026-01-01");
      expect(saved.dateTo).toBe("2026-01-31");
      expect(saved.windowDays).toBeUndefined();
    });

    it("treats deep-linked window_days date bounds as rolling intent", async () => {
      vi.useFakeTimers();
      try {
        vi.setSystemTime(new Date(2026, 6, 6, 12, 0));
        sessions.initFromParams({
          window_days: "365",
          date_from: "2025-07-07",
          date_to: "2026-07-06",
        });
        await sessions.load();

        const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
        expect(saved.dateFrom).toBe("");
        expect(saved.dateTo).toBe("");
        expect(saved.windowDays).toBe(365);
        expect(sessions.filters.dateFrom).toBe("2025-07-07");
        expect(sessions.filters.dateTo).toBe("2026-07-06");
      } finally {
        vi.useRealTimers();
      }
    });

    it("advances rolling date bounds past midnight on load", async () => {
      vi.useFakeTimers();
      try {
        vi.setSystemTime(new Date(2026, 5, 10, 23, 55));
        const day1 = rollingRange(7);
        sessions.applyPanelDateFilters({ date_from: day1.from, date_to: day1.to }, 7);
        await sessions.load();

        expect(SessionsService.getApiV1SessionsSidebarIndex).toHaveBeenLastCalledWith(
          expect.objectContaining({ date_from: "2026-06-04", date_to: "2026-06-10" }),
          expect.anything(),
        );

        vi.setSystemTime(new Date(2026, 5, 11, 0, 5));
        await sessions.load();

        expect(sessions.filters.dateFrom).toBe("2026-06-05");
        expect(sessions.filters.dateTo).toBe("2026-06-11");
        expect(SessionsService.getApiV1SessionsSidebarIndex).toHaveBeenLastCalledWith(
          expect.objectContaining({ date_from: "2026-06-05", date_to: "2026-06-11" }),
          expect.anything(),
        );
      } finally {
        vi.useRealTimers();
      }
    });

    it("keeps explicit fixed date bounds unchanged past midnight on load", async () => {
      vi.useFakeTimers();
      try {
        vi.setSystemTime(new Date(2026, 5, 10, 23, 55));
        sessions.applyPanelDateFilters({ date_from: "2026-06-04", date_to: "2026-06-10" }, null);
        await sessions.load();

        vi.setSystemTime(new Date(2026, 5, 11, 0, 5));
        await sessions.load();

        expect(sessions.filters.dateFrom).toBe("2026-06-04");
        expect(sessions.filters.dateTo).toBe("2026-06-10");
        expect(SessionsService.getApiV1SessionsSidebarIndex).toHaveBeenLastCalledWith(
          expect.objectContaining({ date_from: "2026-06-04", date_to: "2026-06-10" }),
          expect.anything(),
        );
      } finally {
        vi.useRealTimers();
      }
    });

    it("keeps a selected heatmap day past midnight and catches up once deselected", async () => {
      vi.useFakeTimers();
      try {
        vi.setSystemTime(new Date(2026, 5, 10, 23, 55));
        const day1 = rollingRange(7); // 2026-06-04..2026-06-10
        sessions.applyPanelDateFilters({ date_from: day1.from, date_to: day1.to }, 7);
        await sessions.load();

        // After midnight, clicking the oldest heatmap day from the prior range
        // keeps that day selected without advancing the underlying range.
        vi.setSystemTime(new Date(2026, 5, 11, 0, 5));
        sessions.listDays = { from: "2026-06-04", to: "2026-06-04" };
        await sessions.load();
        expect(sessions.listDays?.from).toBe("2026-06-04");
        expect(sessions.filters.dateFrom).toBe("2026-06-04");
        expect(sessions.filters.dateTo).toBe("2026-06-10");
        expect(SessionsService.getApiV1SessionsSidebarIndex).toHaveBeenLastCalledWith(
          expect.objectContaining({ date_from: "2026-06-04", date_to: "2026-06-04" }),
          expect.anything(),
        );

        // Once the selected day is cleared, the rolling range catches up.
        sessions.listDays = null;
        await sessions.load();
        expect(sessions.filters.dateFrom).toBe("2026-06-05");
        expect(sessions.filters.dateTo).toBe("2026-06-11");
        expect(SessionsService.getApiV1SessionsSidebarIndex).toHaveBeenLastCalledWith(
          expect.objectContaining({ date_from: "2026-06-05", date_to: "2026-06-11" }),
          expect.anything(),
        );
      } finally {
        vi.useRealTimers();
      }
    });

    it("rejects an unrepresentable deep-linked window_days and preserves explicit dates", async () => {
      sessions.initFromParams({
        window_days: "1000000000",
        date_from: "2026-01-01",
        date_to: "2026-01-31",
      });
      expect(sessions.dateFiltersWindowDays).toBe(null);
      await sessions.load();

      expect(sessions.filters.dateFrom).toBe("2026-01-01");
      expect(sessions.filters.dateTo).toBe("2026-01-31");
      expect(SessionsService.getApiV1SessionsSidebarIndex).toHaveBeenLastCalledWith(
        expect.objectContaining({ date_from: "2026-01-01", date_to: "2026-01-31" }),
        expect.anything(),
      );
    });

    it("keeps loaded pages when switching from rolling to identical custom dates", async () => {
      vi.useFakeTimers();
      try {
        vi.setSystemTime(new Date(2026, 5, 10, 23, 55));
        const day1 = rollingRange(7);
        sessions.applyPanelDateFilters({ date_from: day1.from, date_to: day1.to }, 7);

        vi.mocked(api.getSidebarSessionIndex)
          .mockResolvedValueOnce({
            sessions: [makeSkinnyRow({ id: "p1" })],
            total: 2,
            next_cursor: "c2",
          })
          .mockResolvedValueOnce({
            sessions: [makeSkinnyRow({ id: "p2" })],
            total: 2,
            next_cursor: null,
          });

        await sessions.load();
        await sessions.loadMore();
        expect(sessions.sessions.map((s) => s.id)).toEqual(["p1", "p2"]);

        // Pinning the same date bounds updates intent without reloading.
        sessions.applyPanelDateFilters({ date_from: day1.from, date_to: day1.to }, null);

        vi.mocked(api.getSidebarSessionIndex).mockClear();
        vi.mocked(api.getSidebarSessionIndex)
          .mockResolvedValueOnce({
            sessions: [makeSkinnyRow({ id: "p1" })],
            total: 2,
            next_cursor: "c2",
          })
          .mockResolvedValueOnce({
            sessions: [makeSkinnyRow({ id: "p2" })],
            total: 2,
            next_cursor: null,
          });

        await sessions.load();

        expect(sessions.sessions.map((s) => s.id)).toEqual(["p1", "p2"]);
        expect(vi.mocked(api.getSidebarSessionIndex).mock.calls).toHaveLength(2);
      } finally {
        vi.useRealTimers();
      }
    });

    it("treats an invalid deep-linked window_days as explicit bounds", async () => {
      sessions.initFromParams({
        window_days: "abc",
        date_from: "2026-01-01",
        date_to: "2026-01-31",
      });
      expect(sessions.dateFiltersWindowDays).toBe(null);
      await sessions.load();

      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.dateFrom).toBe("2026-01-01");
    });

    it("resumes persisting dates when a rolling range is replaced by an explicit one", async () => {
      sessions.applyPanelDateFilters({ date_from: "2025-07-07", date_to: "2026-07-06" }, 365);
      await sessions.load();
      sessions.applyPanelDateFilters({ date_from: "2026-01-01", date_to: "2026-01-31" }, null);
      await sessions.load();

      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.dateFrom).toBe("2026-01-01");
      expect(saved.dateTo).toBe("2026-01-31");
      expect(saved.windowDays).toBeUndefined();
    });

    it("persists a provenance flip even when the bounds are identical", async () => {
      // Fixed range persisted, then a rolling preset materializes to the
      // exact same bounds. Callers that diff serialized filters see no
      // change and skip load(), so the store must persist on apply.
      sessions.applyPanelDateFilters({ date_from: "2025-07-07", date_to: "2026-07-06" }, null);
      await sessions.load();
      sessions.applyPanelDateFilters({ date_from: "2025-07-07", date_to: "2026-07-06" }, 365);

      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.dateFrom).toBe("");
      expect(saved.dateTo).toBe("");
      expect(saved.windowDays).toBe(365);
    });

    it("clears the rolling intent on wholesale filter resets", async () => {
      sessions.applyPanelDateFilters({ date_from: "2025-07-07", date_to: "2026-07-06" }, 365);
      sessions.clearSessionFilters();
      expect(sessions.dateFiltersWindowDays).toBe(null);

      sessions.applyPanelDateFilters({ date_from: "2025-07-07", date_to: "2026-07-06" }, 365);
      sessions.setProjectFilter("myproj");
      expect(sessions.dateFiltersWindowDays).toBe(null);
    });

    it("persists deep-linked explicit date bounds", async () => {
      sessions.initFromParams({
        date_from: "2026-01-01",
        date_to: "2026-01-31",
      });
      await sessions.load();

      const saved = JSON.parse(localStorage.getItem("session-filters") ?? "{}");
      expect(saved.dateFrom).toBe("2026-01-01");
      expect(saved.dateTo).toBe("2026-01-31");
    });
  });

  describe("trimmed conversation trees", () => {
    const row = (id: string, parent?: string, extra: Record<string, unknown> = {}) =>
      makeSkinnyRow({
        id,
        ...(parent ? { parent_session_id: parent, relationship_type: "subagent" } : {}),
        ...extra,
      });
    const whole = [row("root"), row("new", "root"), row("mid", "root"), row("old", "mid")];
    const trimmed = [row("root", undefined, { omitted_descendants: 2 }), row("new", "root")];

    function serve(listed: object[], tree: object[] = whole) {
      api.getSidebarSessionIndex.mockImplementation(async (params: any) => ({
        sessions: params.session_id ? tree : listed,
        total: 1,
      }));
    }
    const requests = () => api.getSidebarSessionIndex.mock.calls.map((call) => call[0] as any);
    const treeRequests = () => requests().filter((params) => params.session_id);
    const listedIds = () => sessions.sessions.map((session) => session.id).sort();
    const settled = () => vi.waitFor(() => expect(sessions.treeLoading).toBe(false));

    it("keeps an opened tree through refreshes until it closes", async () => {
      serve(trimmed);
      await sessions.load();
      await sessions.loadTree("root");
      expect(listedIds()).toEqual(["mid", "new", "old", "root"]);
      expect(sessions.byId.get("root")?.omitted_descendants).toBeUndefined();
      expect(treeRequests()).toHaveLength(1);
      expect(treeRequests()[0]).not.toHaveProperty("limit");
      expect(treeRequests()[0]).not.toHaveProperty("cursor");
      expect(treeRequests()[0]).not.toHaveProperty("max_descendants");

      await sessions.load({ force: true });
      expect(listedIds()).toEqual(["mid", "new", "old", "root"]);
      expect(treeRequests()).toHaveLength(2);

      sessions.closeTree("root");
      await sessions.load({ force: true });
      expect(listedIds()).toEqual(["new", "root"]);
      expect(treeRequests()).toHaveLength(2);
    });

    it("limits descendants on every page, but not under the starred filter", async () => {
      api.getSidebarSessionIndex.mockResolvedValue({
        sessions: [],
        total: 2,
        next_cursor: "page-2",
      });
      await sessions.load();
      await sessions.loadMore();
      await sessions.load({ force: true });
      expect(requests().map((params) => params.max_descendants)).toEqual([50, 50, 50, 50]);

      starred.filterOnly = true;
      await sessions.load({ force: true });
      expect(requests().at(-1).max_descendants).toBeUndefined();
    });

    it("drops a tree that answers after a newer list load began", async () => {
      serve(trimmed);
      await sessions.load();
      const late = Promise.withResolvers<{ sessions: object[]; total: number }>();
      api.getSidebarSessionIndex.mockReturnValueOnce(late.promise);
      const tree = sessions.loadTree("root");

      serve([row("root")]);
      sessions.filters.agent = "codex";
      await sessions.load();
      late.resolve({ sessions: whole, total: 1 });
      await tree;

      expect(listedIds()).toEqual(["root"]);
      expect(sessions.treeLoading).toBe(false);
    });

    it("reports a failed tree and reads it again on retry", async () => {
      serve(trimmed);
      await sessions.load();
      api.getSidebarSessionIndex.mockRejectedValueOnce(new ApiError(503, "busy"));
      await sessions.loadTree("root");
      expect(sessions.sidebarLoadError).toContain("busy");
      expect(listedIds()).toEqual(["new", "root"]);

      await sessions.retrySidebar();
      expect(sessions.sidebarLoadError).toBeNull();
      expect(listedIds()).toEqual(["mid", "new", "old", "root"]);
    });

    it("publishes the new list, trimmed, when rereading a tree fails", async () => {
      serve(trimmed);
      await sessions.load();
      await sessions.loadTree("root");
      api.getSidebarSessionIndex.mockImplementation(async (params: any) => {
        if (params.session_id) throw new ApiError(503, "busy");
        return { sessions: [...trimmed, row("fresh")], total: 2 };
      });

      sessions.filters.agent = "codex";
      await sessions.load();

      expect(listedIds()).toEqual(["fresh", "new", "root"]);
      expect(sessions.byId.get("root")?.omitted_descendants).toBe(2);
      expect(sessions.sidebarLoadError).toContain("busy");
    });

    it.each(["expanding", "refreshing"])(
      "keeps the tree's order and place after %s, so ] and [ follow it",
      async (action) => {
        serve([...trimmed, row("next")]);
        await sessions.load();
        await sessions.loadTree("root");
        if (action === "refreshing") await sessions.load({ force: true });

        expect(sessions.sessions.map((s) => s.id)).toEqual(["root", "new", "mid", "old", "next"]);
        sessions.selectSession("root");
        sessions.navigateSession(1);
        expect(sessions.activeSessionId).toBe("new");
        sessions.selectSession("old");
        sessions.navigateSession(1);
        expect(sessions.activeSessionId).toBe("next");
      },
    );

    const children = Array.from({ length: 51 }, (_, i) => row(`c${i}`, "root"));
    const capped = [
      row("root", undefined, { omitted_descendants: 1 }),
      ...children.slice(0, 50),
      row("next"),
    ];

    it.each([
      { key: "[", from: "next", delta: -1 },
      { key: "]", from: "c49", delta: 1 },
    ])(
      "loads the conversation before $key steps from $from, with no sidebar",
      async ({ from, delta }) => {
        serve(capped, [row("root"), ...children]);
        await sessions.load();
        sessions.selectSession(from);

        sessions.navigateSession(delta);

        await vi.waitFor(() => expect(sessions.activeSessionId).toBe("c50"));
      },
    );

    it("drops a step the user has moved on from while the conversation loaded", async () => {
      serve(capped);
      await sessions.load();
      sessions.selectSession("next");
      const late = Promise.withResolvers<{ sessions: object[]; total: number }>();
      api.getSidebarSessionIndex.mockReturnValueOnce(late.promise);

      sessions.navigateSession(-1);
      sessions.selectSession("c3");
      late.resolve({ sessions: [row("root"), ...children], total: 1 });
      await settled();

      expect(sessions.activeSessionId).toBe("c3");
    });

    it.each([
      { key: "[", from: "c1", delta: -1 },
      { key: "]", from: "c0", delta: 1 },
    ])(
      "loads the hidden rows before $key steps inside a conversation from $from",
      async ({ from, delta }) => {
        const [c0, c1] = [row("c0", "root"), row("c1", "root")];
        serve(
          [row("root", undefined, { omitted_descendants: 1 }), c0, c1],
          [row("root"), c0, row("hidden", "root"), c1],
        );
        await sessions.load();
        sessions.selectSession(from);

        sessions.navigateSession(delta);

        await vi.waitFor(() => expect(sessions.activeSessionId).toBe("hidden"));
      },
    );

    it.each(["expanding", "refreshing"])(
      "leaves a shared session in the earlier conversation after %s a later one",
      async (action) => {
        // Newest first within each conversation, so a root can follow its child.
        const shared = row("shared", "a", { parent_session_ids: ["a", "b"] });
        const b = row("b", undefined, { omitted_descendants: 1 });
        const earlier = [row("a"), row("a1", "a"), shared, row("a2", "a")];
        serve(
          [...earlier, row("b1", "b"), b, row("next")],
          [row("b1", "b"), row("b"), shared, row("b2", "b")],
        );
        await sessions.load();
        await sessions.loadTree("b");
        if (action === "refreshing") await sessions.load({ force: true });

        expect(sessions.sessions.map((s) => s.id)).toEqual([
          "a",
          "a1",
          "shared",
          "a2",
          "b1",
          "b",
          "b2",
          "next",
        ]);
      },
    );

    it.each(["list", "session"])(
      "puts an omitted session under its conversation when the %s arrives first",
      async (first) => {
        serve(trimmed);
        api.getSession.mockImplementation(async (id: string) =>
          makeSession({
            id,
            parent_session_id: id === "old" ? "mid" : "root",
            relationship_type: "subagent",
          }),
        );
        if (first === "list") await sessions.load();
        await sessions.navigateToSession("old");
        if (first === "session") await sessions.load();
        await settled();

        expect(treeRequests().map((params) => params.session_id)).toEqual(["root"]);
        expect(sessions.groupedSessions).toHaveLength(1);
        expect(listedIds()).toEqual(["mid", "new", "old", "root"]);
      },
    );

    it("loads every conversation of an omitted session with two parents", async () => {
      const roots = [
        row("a", undefined, { omitted_descendants: 1 }),
        row("b", undefined, { omitted_descendants: 1 }),
      ];
      serve(roots, []);
      api.getSession.mockImplementation(async (id: string) =>
        makeSession({ id, parent_session_ids: ["a", "b"], relationship_type: "subagent" }),
      );
      await sessions.load();
      await sessions.navigateToSession("shared");
      await settled();

      expect(
        treeRequests()
          .map((params) => params.session_id)
          .sort(),
      ).toEqual(["a", "b"]);
    });

    it("stops climbing at a parent cycle", async () => {
      serve(trimmed);
      api.getSession.mockImplementation(async (id: string) =>
        makeSession({ id, parent_session_id: id === "x" ? "y" : "x" }),
      );
      await sessions.load();
      await sessions.navigateToSession("x");
      await settled();

      expect(api.getSession).toHaveBeenCalledTimes(2);
      expect(treeRequests()).toEqual([]);
    });
  });

  describe("sidebar loading", () => {
    it("updates index facts when selecting an indexed session", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "parent" }), makeSkinnyRow({ id: "child" })]);
      await sessions.load();
      api.getSession.mockResolvedValueOnce(
        makeSession({
          id: "child",
          message_count: 12,
          user_message_count: 4,
          ended_at: "2026-01-01T12:00:00Z",
          termination_status: "awaiting_user",
          transcript_revision: "rev-2",
          parent_session_id: "parent",
          parent_session_ids: ["parent"],
          relationship_type: "subagent",
        }),
      );

      await sessions.navigateToSession("child");

      expect(sessions.activeSession).toMatchObject({
        message_count: 12,
        user_message_count: 4,
        ended_at: "2026-01-01T12:00:00Z",
        termination_status: "awaiting_user",
        transcript_revision: "rev-2",
        parent_session_id: "parent",
        parent_session_ids: ["parent"],
        relationship_type: "subagent",
      });
      expect(sessions.groupedSessions).toHaveLength(1);
      expect(sessions.groupedSessions[0]?.totalMessages).toBe(13);
    });

    it("keeps index facts when hydrating a visible title", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "row", message_count: 1 })]);
      await sessions.load();
      api.getSession.mockResolvedValueOnce(
        makeSession({
          id: "row",
          first_message: "Title",
          message_count: 12,
        }),
      );

      await sessions.hydrateVisibleSessions(["row"]);

      expect(sessions.view(sessions.sessions[0]!)).toMatchObject({
        first_message: "Title",
        message_count: 1,
      });
    });

    it("keeps a rename made after title hydration when selecting the session", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "row", display_name: "Old name" })]);
      await sessions.load();
      api.getSession.mockResolvedValueOnce(
        makeSession({ id: "row", display_name: "Old name", first_message: "Title" }),
      );
      await sessions.hydrateVisibleSessions(["row"]);
      vi.mocked(api.renameSession).mockResolvedValueOnce(
        makeSession({ id: "row", display_name: "New name", first_message: "Title" }),
      );
      await sessions.renameSession("row", "New name");

      await sessions.navigateToSession("row");

      expect(sessions.activeSession?.display_name).toBe("New name");
      expect(sessions.activeSession?.first_message).toBe("Title");
      expect(api.getSession).toHaveBeenCalledTimes(1);
    });

    it("ignores pending hydration after an index rejects a filter", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "row" })]);
      await sessions.load();
      const old = Promise.withResolvers<Session>();
      api.getSession.mockReturnValueOnce(old.promise);
      const hydration = sessions.hydrateVisibleSessions(["row"]);
      api.getSidebarSessionIndex.mockRejectedValueOnce(new ApiError(400, "invalid filter"));
      await sessions.load();
      old.resolve(makeSession({ id: "row", first_message: "Obsolete title" }));
      await hydration;

      await sessions.load();
      api.getSession.mockResolvedValueOnce(
        makeSession({ id: "row", first_message: "Current title" }),
      );
      await sessions.navigateToSession("row");

      expect(sessions.activeSession?.first_message).toBe("Current title");
      expect(api.getSession).toHaveBeenCalledTimes(2);
    });

    it("hydrates the selected session after signal detail arrives first", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "row" })]);
      await sessions.load();
      api.getSession
        .mockResolvedValueOnce(makeSession({ id: "row", health_score_basis: ["signal"] }))
        .mockResolvedValueOnce(makeSession({ id: "row", first_message: "Loaded title" }));

      await sessions.fetchSignalDetail("row");
      await sessions.navigateToSession("row");

      expect(sessions.activeSession?.first_message).toBe("Loaded title");
      expect(sessions.activeSession?.health_score_basis).toEqual(["signal"]);
      expect(api.getSession).toHaveBeenCalledTimes(2);
    });

    it("discards old details when the index rejects a filter", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "row" })]);
      api.getSession.mockResolvedValueOnce(makeSession({ id: "row", first_message: "Old title" }));
      await sessions.load();
      await sessions.navigateToSession("row");
      api.getSidebarSessionIndex.mockRejectedValueOnce(new ApiError(400, "invalid filter"));
      await sessions.load();
      expect(sessions.sessions).toHaveLength(0);

      await sessions.load();
      expect(sessions.activeSession).toBeUndefined();
      api.getSession.mockResolvedValueOnce(makeSession({ id: "row", first_message: "New title" }));
      await sessions.hydrateVisibleSessions(["row"]);
      expect(sessions.activeSession?.first_message).toBe("New title");
    });

    it("keeps project edits when an older hydration completes", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "row" })]);
      await sessions.load();
      const request = Promise.withResolvers<Session>();
      api.getSession.mockReturnValueOnce(request.promise);
      const navigation = sessions.navigateToSession("row");
      vi.mocked(
        SettingsService.putApiV1SettingsSessionProjectAssignmentsBySessionId,
      ).mockResolvedValue({
        session_id: "row",
        project: "assigned",
        original_project: "proj",
        created_at: "2024-01-01T00:00:00Z",
        updated_at: "2024-01-01T00:00:00Z",
      });
      vi.mocked(
        SettingsService.deleteApiV1SettingsSessionProjectAssignmentsBySessionId,
      ).mockResolvedValue({ session_id: "row", project: "restored" });
      api.getSidebarSessionIndex.mockRejectedValue(new Error("network error"));
      await sessions.assignSessionProject("row", "assigned");
      expect(sessions.groupedSessions[0]?.project).toBe("assigned");
      await sessions.clearSessionProjectAssignment("row");
      request.resolve(
        makeSession({ id: "row", project: "old", first_message: "Title", message_count: 12 }),
      );
      await navigation;
      expect(sessions.activeSession).toMatchObject({
        project: "restored",
        project_assigned: false,
        first_message: "Title",
        message_count: 12,
      });
      expect(
        SettingsService.putApiV1SettingsSessionProjectAssignmentsBySessionId,
      ).toHaveBeenCalledWith({ sessionId: "row" }, { project: "assigned" });
      expect(
        SettingsService.deleteApiV1SettingsSessionProjectAssignmentsBySessionId,
      ).toHaveBeenCalledWith({ sessionId: "row" });
    });

    it("regroups real ancestry, teammate, and project changes from the index", async () => {
      const root = makeSkinnyRow({ id: "root" });
      const child = makeSkinnyRow({ id: "child" });
      mockSidebarIndex([root, child]);
      await sessions.load();
      expect(sessions.groupedSessions).toHaveLength(2);
      mockSidebarIndex([root, { ...child, parent_session_id: "root" }]);
      await sessions.load();
      expect(sessions.groupedSessions.map((g) => g.sessions.map((s) => s.id))).toEqual([
        ["root", "child"],
      ]);
      mockSidebarIndex([root, { ...child, is_teammate: true }]);
      await sessions.load();
      expect(sessions.groupedSessions).toHaveLength(1);
      expect(sessions.sessions[1]).toMatchObject({
        parent_session_id: undefined,
        is_teammate: true,
      });
      mockSidebarIndex([root, { ...child, is_teammate: true, project: "other" }]);
      await sessions.load();
      expect(sessions.groupedSessions.map((g) => g.project)).toEqual(["proj", "other"]);
    });

    it("avoids row scans for empty and repeated selections", () => {
      let reads = 0;
      sessions.sessions = new Proxy([makeSession({ id: "row" })], {
        get(target, key, receiver) {
          if (key === "0") reads++;
          return Reflect.get(target, key, receiver);
        },
      });
      expect(sessions.activeSession).toBeUndefined();
      expect(reads).toBe(0);
      sessions.activeSessionId = "row";
      expect(sessions.activeSession?.id).toBe("row");
      const initial = reads;
      for (let i = 0; i < 10; i++) expect(sessions.activeSession?.id).toBe("row");
      expect(reads).toBe(initial);
    });

    it("keeps unchanged index rows and grouping across reloads", async () => {
      const rows = [
        { ...makeSkinnyRow({ id: "first", source_machines: ["host-a"] }), parent_session_ids: [] },
        makeSkinnyRow({ id: "second" }),
      ];
      mockSidebarIndex(rows);
      await sessions.load();
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({ id: "second", first_message: "Title", health_score_basis: ["retained"] }),
      );
      await sessions.hydrateVisibleSessions(["second"]);
      const original = sessions.sessions;
      const grouped = sessions.groupedSessions;
      mockSidebarIndex(JSON.parse(JSON.stringify(rows)));
      await sessions.load();
      expect(sessions.sessions).toBe(original);
      expect(sessions.groupedSessions).toBe(grouped);
      api.getSession.mockResolvedValueOnce(
        makeSession({ id: "second", first_message: "New title" }),
      );
      await sessions.hydrateVisibleSessions(["second"]);
      expect(sessions.view(sessions.byId.get("second")!)).toMatchObject({
        first_message: "New title",
        health_score_basis: ["retained"],
      });

      mockSidebarIndex([rows[0]!, { ...rows[1]!, ended_at: "2026-01-02T00:00:00Z" }]);
      await sessions.load();
      expect(sessions.sessions).not.toBe(original);
      expect(sessions.sessions[0]).toBe(original[0]);
      expect(sessions.sessions[1]).not.toBe(original[1]);
      expect(sessions.view(sessions.sessions[1]!)).toMatchObject({
        ended_at: "2026-01-02T00:00:00Z",
        first_message: "New title",
      });

      const previous = sessions.sessions;
      mockSidebarIndex([
        { ...rows[0]!, source_machines: ["host-b"] },
        { ...rows[1]!, ended_at: "2026-01-02T00:00:00Z" },
      ]);
      await sessions.load();
      expect(sessions.sessions[0]).not.toBe(previous[0]);
      expect(sessions.sessions[0]?.source_machines).toEqual(["host-b"]);
      expect(sessions.sessions[1]).toBe(previous[1]);
    });

    it("publishes each staggered title without rebuilding groups", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "fast" }), makeSkinnyRow({ id: "slow" })]);
      await sessions.load();
      const fast = Promise.withResolvers<Session>();
      const slow = Promise.withResolvers<Session>();
      api.getSession.mockImplementation((id) => (id === "fast" ? fast.promise : slow.promise));
      const grouped = sessions.groupedSessions;
      let publications = 0;
      const cleanup = toStore(() => sessions.groupedSessions).subscribe(() => publications++);
      try {
        const hydrate = sessions.hydrateVisibleSessions(["fast", "slow"]);
        fast.resolve(makeSession({ id: "fast", first_message: "First title" }));
        await vi.waitFor(() =>
          expect(sessions.view(sessions.byId.get("fast")!).first_message).toBe("First title"),
        );
        expect(sessions.view(sessions.byId.get("slow")!).first_message).toBeNull();
        expect(sessions.groupedSessions).toBe(grouped);
        slow.resolve(makeSession({ id: "slow", first_message: "Second title" }));
        await hydrate;
        flushSync();
        expect(sessions.view(sessions.byId.get("slow")!).first_message).toBe("Second title");
        expect(sessions.groupedSessions).toBe(grouped);
        expect(publications).toBe(1);
      } finally {
        cleanup();
      }
    });

    it.each(["Renamed", null])("keeps a rename to %s while titles are in flight", async (name) => {
      mockSidebarIndex([makeSkinnyRow({ id: "row", display_name: "Original" })]);
      await sessions.load();
      const request = Promise.withResolvers<Session>();
      vi.mocked(api.getSession).mockReturnValueOnce(request.promise);
      const hydrate = sessions.navigateToSession("row");
      expect(api.getSession).toHaveBeenCalledWith("row");
      vi.mocked(api.renameSession).mockResolvedValue(
        makeSession({ id: "row", display_name: name ?? undefined }),
      );
      await sessions.renameSession("row", name);
      request.resolve(
        makeSession({ id: "row", display_name: "Original", first_message: "Loaded title" }),
      );
      await hydrate;
      expect(sessions.view(sessions.byId.get("row")!).display_name).toBe(name ?? undefined);
      expect(sessions.activeSession).toMatchObject({
        display_name: name ?? undefined,
        first_message: "Loaded title",
        is_index_only: false,
      });
    });

    it("selects an index-only row before a larger batch finishes", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "active" }), makeSkinnyRow({ id: "slow" })]);
      await sessions.load();
      const slow = Promise.withResolvers<Session>();
      vi.mocked(api.getSession).mockImplementation((id: string) =>
        id === "slow"
          ? slow.promise
          : Promise.resolve(makeSession({ id, first_message: "Active title" })),
      );
      const hydrate = sessions.hydrateVisibleSessions(["active", "slow"]);
      await sessions.navigateToSession("active");
      expect(sessions.activeSession?.first_message).toBe("Active title");
      slow.resolve(makeSession({ id: "slow" }));
      await hydrate;
      expect(sessions.activeSession?.first_message).toBe("Active title");

      await sessions.load();
      const slowAgain = Promise.withResolvers<Session>();
      vi.mocked(api.getSession).mockImplementation((id: string) =>
        id === "slow"
          ? slowAgain.promise
          : Promise.resolve(makeSession({ id, first_message: "Active title" })),
      );
      const pending = sessions.hydrateVisibleSessions(["active", "slow"]);
      await sessions.hydrateVisibleSessions(["active"]);
      vi.mocked(api.getSession).mockResolvedValueOnce(
        makeSession({ id: "active", first_message: "New title" }),
      );
      await sessions.refreshActiveSession();
      expect(sessions.activeSession?.first_message).toBe("New title");
      slowAgain.resolve(makeSession({ id: "slow" }));
      await pending;
      expect(sessions.activeSession?.first_message).toBe("New title");

      await sessions.load();
      const slowCanceled = Promise.withResolvers<Session>();
      vi.mocked(api.getSession).mockImplementation((id: string) =>
        id === "slow"
          ? slowCanceled.promise
          : Promise.resolve(makeSession({ id, first_message: "Title" })),
      );
      const canceled = sessions.hydrateVisibleSessions(["active", "slow"]);
      await sessions.hydrateVisibleSessions(["active"]);
      sessions.cancelRouteReads();
      slowCanceled.resolve(makeSession({ id: "slow" }));
      await canceled;
      expect(sessions.view(sessions.byId.get("active")!).first_message).toBe("Title");
      await sessions.navigateToSession("active");
      expect(sessions.activeSession?.first_message).toBe("Title");
    });

    it("keeps the reads of quickly opened rows within the limit", async () => {
      const ids = Array.from({ length: 5 }, (_, i) => `s${i}`);
      mockSidebarIndex(ids.map((id) => makeSkinnyRow({ id })));
      await sessions.load();
      const response = Promise.withResolvers<Session>();
      vi.mocked(api.getSession).mockReturnValue(response.promise);

      for (const id of ids) sessions.selectSession(id);

      expect(api.getSession).toHaveBeenCalledTimes(3);
      sessions.cancelRouteReads();
      response.resolve(makeSession({ id: "s0" }));
      await sessions.hydrateVisibleSessions(ids);
    });

    it("does not load sessions when no sidebar consumer is mounted", async () => {
      sessions.refreshSidebarIfAttached();

      expect(api.listSessions).not.toHaveBeenCalled();
      expect(api.getSidebarSessionIndex).not.toHaveBeenCalled();
      expect(sessions.sessions).toHaveLength(0);
    });

    it("loads a bounded first page when the sidebar is mounted", async () => {
      const rows = Array.from({ length: 500 }, (_, i) => makeSkinnyRow({ id: `s${i}` }));
      vi.mocked(api.getSidebarSessionIndex).mockResolvedValue({
        sessions: rows,
        total: 86312,
        next_cursor: "next",
      });

      const detach = sessions.attachSidebar();
      await sessions.load();
      detach();

      expect(api.listSessions).not.toHaveBeenCalled();
      expect(api.getSidebarSessionIndex).toHaveBeenLastCalledWith(
        expect.objectContaining({
          limit: 500,
        }),
      );
      expect(sessions.sessions).toHaveLength(500);
      expect(sessions.total).toBe(86312);
      expect(sessions.nextCursor).toBe("next");
    });

    it("keeps sidebar rows skinny and carries sidebar classifications", async () => {
      vi.mocked(api.getSidebarSessionIndex).mockResolvedValue({
        sessions: [
          makeSkinnyRow({
            id: "team",
            project_assigned: true,
            is_teammate: true,
            source_machines: ["raw-device:61", "raw-device:62"],
          }),
        ],
        total: 1,
        next_cursor: null,
      });

      const detach = sessions.attachSidebar();
      await sessions.load();
      detach();

      expect(api.listSessions).not.toHaveBeenCalled();
      expect(sessions.sessions[0]).toMatchObject({
        id: "team",
        project_assigned: true,
        is_teammate: true,
        is_index_only: true,
        source_machines: ["raw-device:61", "raw-device:62"],
      });
      expect(sessions.view(sessions.sessions[0]!).first_message).toBeNull();
    });

    it("coalesces duplicate sidebar loads for the same filter signature", async () => {
      let resolvePage!: (value: {
        sessions: SkinnySessionRow[];
        total: number;
        next_cursor?: string | null;
      }) => void;
      vi.mocked(api.getSidebarSessionIndex).mockReturnValue(
        new Promise((resolve) => {
          resolvePage = resolve;
        }),
      );

      const detach = sessions.attachSidebar();
      const first = sessions.load();
      const second = sessions.load();
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      });

      resolvePage({ sessions: [], total: 0, next_cursor: null });
      await Promise.all([first, second]);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      detach();
    });

    it("aborts an in-flight sidebar load when the filter signature changes", async () => {
      vi.mocked(api.getSidebarSessionIndex)
        .mockReturnValueOnce(new Promise(() => {}))
        .mockResolvedValueOnce({
          sessions: [],
          total: 0,
          next_cursor: null,
        });

      const detach = sessions.attachSidebar();
      void sessions.load();
      await vi.waitFor(() => {
        expect(
          vi.mocked(SessionsService.getApiV1SessionsSidebarIndex).mock.calls[0]?.[1]?.signal
            ?.aborted,
        ).toBe(false);
      });

      sessions.filters.project = "changed";
      await sessions.load();

      expect(
        vi.mocked(SessionsService.getApiV1SessionsSidebarIndex).mock.calls[0]?.[1]?.signal?.aborted,
      ).toBe(true);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      detach();
    });

    it("serializes only the sidebar filter subset for the index request", async () => {
      sessions.filters.project = "proj";
      sessions.filters.excludeProjects = ["proj", "other"];
      sessions.filters.machine = "host-a";
      sessions.filters.agent = "codex";
      sessions.filters.date = "2026-05-23";
      sessions.filters.dateFrom = "2026-05-01";
      sessions.filters.dateTo = "2026-05-31";
      sessions.filters.recentlyActive = true;
      sessions.filters.minMessages = 2;
      sessions.filters.maxMessages = 20;
      sessions.filters.minUserMessages = 1;
      sessions.filters.includeOneShot = false;
      sessions.filters.includeAutomated = true;
      sessions.filters.hideUnknownProject = true;

      const detach = sessions.attachSidebar();
      await sessions.load();
      detach();

      const params = vi.mocked(api.getSidebarSessionIndex).mock.calls[0]![0];
      expect(params).toMatchObject({
        project: "proj",
        exclude_project: "proj,other,unknown",
        machine: "host-a",
        agent: "codex",
        date: "2026-05-23",
        date_from: "2026-05-01",
        date_to: "2026-05-31",
        min_messages: 2,
        max_messages: 20,
        min_user_messages: 1,
        include_one_shot: false,
        include_automated: true,
        limit: 500,
      });
      expect(typeof params.active_since).toBe("string");
      expect(params.cursor).toBeUndefined();
      expect(params.health_grade).toBeUndefined();
      expect(params.outcome).toBeUndefined();
      expect(params.min_tool_failures).toBeUndefined();
      expect(params.starred).toBeUndefined();
    });

    it("requests a server-side starred sidebar page when starred-only is active", async () => {
      starred.filterOnly = true;

      const detach = sessions.attachSidebar();
      await sessions.load();
      detach();

      const params = vi.mocked(api.getSidebarSessionIndex).mock.calls[0]![0];
      expect(params.starred).toBe(true);
      expect(params.cursor).toBeUndefined();
      expect(params.limit).toBe(500);
    });

    it("keeps display_name available without hydration", async () => {
      mockSidebarIndex([
        makeSkinnyRow({
          id: "renamed",
          display_name: "Renamed sidebar title",
        }),
      ]);

      await sessions.load();

      expect(sessions.sessions[0]!.display_name).toBe("Renamed sidebar title");
      expect(sessions.view(sessions.sessions[0]!).first_message).toBeNull();
    });

    it("marks skinny sidebar rows as index-only until hydrated", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "skinny" })]);

      await sessions.load();

      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(true);
    });

    it("preserves hydrated active rows when reloading the index", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "active", message_count: 1 })]);
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({
          id: "active",
          first_message: "hydrated active detail",
          message_count: 1,
        }),
      );

      await sessions.load();
      sessions.selectSession("active");
      await vi.waitFor(() => {
        expect(sessions.activeSession?.first_message).toBe("hydrated active detail");
      });

      mockSidebarIndex([makeSkinnyRow({ id: "active", message_count: 9 })]);
      await sessions.load();

      expect(sessions.sessions).toHaveLength(1);
      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(false);
      expect(sessions.sessions[0]!.message_count).toBe(9);
      expect(sessions.activeSession?.first_message).toBe("hydrated active detail");
    });

    it("keeps the active appended row when the reloaded index omits it", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "listed" })]);
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({
          id: "offpage",
          first_message: "hydrated offpage detail",
        }),
      );

      await sessions.load();
      await sessions.navigateToSession("offpage");
      expect(sessions.activeSession?.first_message).toBe("hydrated offpage detail");

      await sessions.load();

      expect(sessions.sessions.map((s) => s.id)).toEqual(["listed", "offpage"]);
      expect(sessions.activeSession?.first_message).toBe("hydrated offpage detail");
      sessions.deselectSession();
      await sessions.navigateToSession("offpage");
      expect(sessions.activeSession?.first_message).toBe("hydrated offpage detail");
      expect(api.getSession).toHaveBeenCalledTimes(1);

      const failedIndex = Promise.withResolvers<never>();
      api.getSidebarSessionIndex.mockReturnValueOnce(failedIndex.promise);
      const reload = sessions.load();
      await sessions.hydrateVisibleSessions(["offpage"]);
      failedIndex.reject(new Error("network error"));
      await reload;
      await sessions.navigateToSession("offpage");
      expect(sessions.activeSession?.first_message).toBe("hydrated offpage detail");

      vi.mocked(api.getSession).mockResolvedValueOnce(
        makeSession({
          id: "offpage",
          message_count: 12,
          user_message_count: 4,
          ended_at: "2026-01-01T12:00:00Z",
          termination_status: "awaiting_user",
          transcript_revision: "rev-2",
          parent_session_id: "listed",
          parent_session_ids: ["listed"],
          relationship_type: "subagent",
        }),
      );
      await sessions.refreshActiveSession();
      expect(sessions.activeSession).toMatchObject({
        message_count: 12,
        user_message_count: 4,
        ended_at: "2026-01-01T12:00:00Z",
        termination_status: "awaiting_user",
        transcript_revision: "rev-2",
        parent_session_id: "listed",
        parent_session_ids: ["listed"],
        relationship_type: "subagent",
      });
      expect(sessions.groupedSessions).toHaveLength(1);
      expect(sessions.groupedSessions[0]?.totalMessages).toBe(13);
      await sessions.load();
      expect(sessions.activeSession?.message_count).toBe(12);
      expect(sessions.groupedSessions[0]?.totalMessages).toBe(13);
    });

    it("moves the appended active row into place when pagination reaches it", async () => {
      vi.mocked(api.getSidebarSessionIndex).mockResolvedValueOnce({
        sessions: [makeSkinnyRow({ id: "listed" })],
        total: 2,
        next_cursor: "page-2",
      });
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({
          id: "offpage",
          first_message: "hydrated offpage detail",
        }),
      );

      await sessions.load();
      await sessions.navigateToSession("offpage");
      expect(sessions.sessions.map((s) => s.id)).toEqual(["listed", "offpage"]);

      // A page that doesn't contain the appended row keeps it at the
      // tail, preserving index order for keyboard navigation.
      vi.mocked(api.getSidebarSessionIndex).mockResolvedValueOnce({
        sessions: [makeSkinnyRow({ id: "middle" })],
        total: 4,
        next_cursor: "page-3",
      });
      await sessions.loadMore();
      expect(sessions.sessions.map((s) => s.id)).toEqual(["listed", "middle", "offpage"]);

      vi.mocked(api.getSidebarSessionIndex).mockResolvedValueOnce({
        sessions: [makeSkinnyRow({ id: "offpage" }), makeSkinnyRow({ id: "last" })],
        total: 4,
        next_cursor: null,
      });
      await sessions.loadMore();

      expect(sessions.sessions.map((s) => s.id)).toEqual(["listed", "middle", "offpage", "last"]);
      expect(sessions.activeSession?.first_message).toBe("hydrated offpage detail");
    });

    it("refreshes hydrated agent and source identity fields from the sidebar index", async () => {
      mockSidebarIndex([
        makeSkinnyRow({
          id: "active",
          agent_label: "old-label",
          entrypoint: "old-entrypoint",
          source_machines: ["raw-device:61"],
        }),
      ]);
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({
          id: "active",
          agent_label: "old-label",
          entrypoint: "old-entrypoint",
          first_message: "hydrated active detail",
          source_machines: ["raw-device:61"],
        }),
      );

      await sessions.load();
      await sessions.hydrateVisibleSessions(["active"]);

      mockSidebarIndex([
        makeSkinnyRow({
          id: "active",
          agent_label: "triage",
          entrypoint: "sdk-cli",
          source_machines: ["raw-device:61", "raw-device:62"],
        }),
      ]);
      await sessions.load();

      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(false);
      expect(sessions.view(sessions.sessions[0]!).first_message).toBe("hydrated active detail");
      expect(sessions.sessions[0]!.agent_label).toBe("triage");
      expect(sessions.sessions[0]!.entrypoint).toBe("sdk-cli");
      expect(sessions.sessions[0]!.source_machines).toEqual(["raw-device:61", "raw-device:62"]);
    });

    it("clears stale display names from hydrated rows when the index has none", async () => {
      mockSidebarIndex([
        makeSkinnyRow({
          id: "renamed",
          display_name: "Old custom name",
        }),
      ]);
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({
          id: "renamed",
          display_name: "Old custom name",
          first_message: "hydrated detail",
        }),
      );

      await sessions.load();
      await sessions.hydrateVisibleSessions(["renamed"]);
      expect(sessions.sessions[0]!.display_name).toBe("Old custom name");

      mockSidebarIndex([
        makeSkinnyRow({
          id: "renamed",
          display_name: null,
        }),
      ]);
      await sessions.load();

      expect(sessions.sessions[0]!.display_name).toBeUndefined();
      expect(sessions.view(sessions.sessions[0]!).first_message).toBe("hydrated detail");
      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(false);
    });

    it("merges hydrated full rows without changing index order", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "second" }), makeSkinnyRow({ id: "first" })]);
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({ id: "first", first_message: "full detail" }),
      );

      await sessions.load();
      await (sessions as any).hydrateVisibleSessions(["first"]);

      expect(sessions.sessions.map((s) => s.id)).toEqual(["second", "first"]);
      expect(sessions.view(sessions.sessions[1]!).first_message).toBe("full detail");
      expect(sessions.view(sessions.sessions[1]!).is_index_only).toBe(false);
    });

    it("drops stale-version hydration results", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "stale" })]);
      await sessions.load();
      const staleVersion = (sessions as any).sidebarIndexVersion;

      let resolveDetail: ((session: Session) => void) | null = null;
      vi.mocked(api.getSession).mockReturnValueOnce(
        new Promise<Session>((resolve) => {
          resolveDetail = resolve;
        }),
      );
      const hydratePromise = (sessions as any).hydrateVisibleSessions(["stale"], staleVersion);

      mockSidebarIndex([makeSkinnyRow({ id: "stale" })]);
      await sessions.load();
      resolveDetail!(
        makeSession({
          id: "stale",
          first_message: "stale detail",
        }),
      );
      await hydratePromise;

      expect(sessions.sessions.map((s) => s.id)).toEqual(["stale"]);
      expect(sessions.view(sessions.sessions[0]!).first_message).toBeNull();
    });

    it("prunes hydration caches from stale index versions", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "old" })]);
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({ id: "old", first_message: "old detail" }),
      );
      await sessions.load();
      const oldVersion = (sessions as any).sidebarIndexVersion;
      await (sessions as any).hydrateVisibleSessions(["old"]);

      expect((sessions as any).hydratedSessionsByVersion.has(oldVersion)).toBe(true);
      expect((sessions as any).sidebarHydrationInflightByVersion.has(oldVersion)).toBe(true);
      expect((sessions as any).sidebarHydrationEpochByVersion.has(oldVersion)).toBe(true);

      mockSidebarIndex([makeSkinnyRow({ id: "new" })]);
      await sessions.load();
      const newVersion = (sessions as any).sidebarIndexVersion;

      expect(oldVersion).not.toBe(newVersion);
      expect((sessions as any).hydratedSessionsByVersion.has(oldVersion)).toBe(false);
      expect((sessions as any).sidebarHydrationInflightByVersion.has(oldVersion)).toBe(false);
      expect((sessions as any).sidebarHydrationEpochByVersion.has(oldVersion)).toBe(false);
      expect([...(sessions as any).hydratedSessionsByVersion.keys()]).toEqual([newVersion]);
      expect([...(sessions as any).sidebarHydrationEpochByVersion.keys()]).toEqual([newVersion]);
    });

    it("dedupes overlapping visible hydration for the same session", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "same" })]);
      await sessions.load();

      let resolveDetail!: (session: Session) => void;
      vi.mocked(api.getSession).mockReturnValue(
        new Promise<Session>((resolve) => {
          resolveDetail = resolve;
        }),
      );

      const first = (sessions as any).hydrateVisibleSessions(["same"]);
      const second = (sessions as any).hydrateVisibleSessions(["same"]);
      await Promise.resolve();

      expect(api.getSession).toHaveBeenCalledTimes(1);

      resolveDetail(makeSession({ id: "same", first_message: "detail" }));
      await Promise.all([first, second]);

      expect(sessions.view(sessions.sessions[0]!).first_message).toBe("detail");
    });

    it("bounds visible hydration concurrency", async () => {
      const rows = Array.from({ length: 4 }, (_, i) => makeSkinnyRow({ id: `s${i}` }));
      mockSidebarIndex(rows);
      await sessions.load();

      const resolvers: Array<() => void> = [];
      let inFlight = 0;
      let maxInFlight = 0;
      vi.mocked(api.getSession).mockImplementation((id: string) => {
        inFlight++;
        maxInFlight = Math.max(maxInFlight, inFlight);
        return new Promise<Session>((resolve) => {
          resolvers.push(() => {
            inFlight--;
            resolve(makeSession({ id }));
          });
        });
      });

      const hydrate = (sessions as any).hydrateVisibleSessions(rows.map((row) => row.id));

      await vi.waitFor(() => {
        expect(resolvers.length).toBeGreaterThan(0);
      });
      expect(maxInFlight).toBe(3);

      for (let sent = 0; sent < rows.length; sent++) {
        await vi.waitFor(() => expect(resolvers.length).toBeGreaterThan(0));
        resolvers.shift()!();
      }
      await hydrate;
      expect(maxInFlight).toBe(3);
      expect(api.getSession).toHaveBeenCalledTimes(4);
    });

    it("refreshing the active session preserves teammate metadata", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "team", is_teammate: true })]);
      await sessions.load();
      sessions.selectSession("team");
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({ id: "team", first_message: "full detail" }),
      );

      await sessions.refreshActiveSession();

      expect(sessions.view(sessions.sessions[0]!).first_message).toBe("full detail");
      expect(sessions.sessions[0]!.is_teammate).toBe(true);
      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(false);
    });

    it("selecting an index-only session hydrates it", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "select-me" })]);
      await sessions.load();
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({
          id: "select-me",
          first_message: "hydrated on select",
        }),
      );

      sessions.selectSession("select-me");

      await vi.waitFor(() => {
        expect(sessions.view(sessions.sessions[0]!).first_message).toBe("hydrated on select");
      });
      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(false);
    });

    it("does not expose index-only rows through activeSession", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "active" })]);
      await sessions.load();
      let resolveDetail!: (session: Session) => void;
      vi.mocked(api.getSession).mockReturnValue(
        new Promise<Session>((resolve) => {
          resolveDetail = resolve;
        }),
      );

      sessions.selectSession("active");

      expect(sessions.activeSession).toBeUndefined();

      resolveDetail(
        makeSession({
          id: "active",
          first_message: "ready for detail consumers",
        }),
      );
      await vi.waitFor(() => {
        expect(sessions.activeSession?.first_message).toBe("ready for detail consumers");
      });
    });

    it.each(["single", "batch"])("refreshes the star count after a %s delete", async (kind) => {
      const ids = kind === "single" ? ["remove-a"] : ["remove-a", "remove-b"];
      starred.ids = new Set([...ids, "kept"]);
      mockSidebarIndex([makeSkinnyRow({ id: "kept" })]);
      api.getVisibleStars.mockResolvedValueOnce({ session_ids: ["kept"] });

      try {
        if (kind === "single") await sessions.deleteSession("remove-a");
        else await sessions.batchDeleteSessions(ids);

        expect(starred.count).toBe(1);
        expect(starred.isStarred("kept")).toBe(true);
      } finally {
        sessions.clearRecentlyDeleted();
      }
    });

    it("defers the delete refresh until a pending unstar commits", async () => {
      const unstar = Promise.withResolvers<void>();
      api.unstarSession.mockReturnValueOnce(unstar.promise);
      starred.ids = new Set(["removed", "unstarred"]);
      starred.unstar("unstarred");
      try {
        await sessions.deleteSession("removed");
        expect(api.getVisibleStars).not.toHaveBeenCalled();
        expect(starred.isStarred("unstarred")).toBe(false);
      } finally {
        unstar.resolve();
        sessions.clearRecentlyDeleted();
      }
      await vi.waitFor(() => expect(starred.count).toBe(0));
    });

    it("reloads the canonical group total after deleting a child", async () => {
      vi.mocked(api.getSidebarSessionIndex)
        .mockResolvedValueOnce({
          sessions: [
            makeSkinnyRow({ id: "root" }),
            makeSkinnyRow({
              id: "child",
              parent_session_id: "root",
            }),
          ],
          total: 1,
          next_cursor: null,
        })
        .mockResolvedValueOnce({
          sessions: [makeSkinnyRow({ id: "root" })],
          total: 1,
          next_cursor: null,
        });
      vi.mocked((api as any).deleteSession).mockResolvedValue(undefined);
      vi.mocked(api.getProjects).mockResolvedValue({ projects: [] });
      vi.mocked(api.getAgents).mockResolvedValue({ agents: [] });
      vi.mocked((api as any).getMachines).mockResolvedValue({ machines: [] });

      await sessions.load();
      await sessions.deleteSession("child");

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      expect(sessions.sessions.map((s) => s.id)).toEqual(["root"]);
      expect(sessions.total).toBe(1);
      expect(api.getProjects).toHaveBeenCalled();
      expect(api.getAgents).toHaveBeenCalled();
      expect((api as any).getMachines).toHaveBeenCalled();
    });

    it("reloads the canonical group after deleting its root", async () => {
      vi.mocked(api.getSidebarSessionIndex)
        .mockResolvedValueOnce({
          sessions: [
            makeSkinnyRow({ id: "root" }),
            makeSkinnyRow({
              id: "child",
              parent_session_id: "root",
            }),
          ],
          total: 1,
          next_cursor: null,
        })
        .mockResolvedValueOnce({
          sessions: [
            makeSkinnyRow({
              id: "child",
              parent_session_id: "root",
            }),
          ],
          total: 1,
          next_cursor: null,
        });
      vi.mocked((api as any).deleteSession).mockResolvedValue(undefined);

      await sessions.load();
      await sessions.deleteSession("root");

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      expect(sessions.sessions.map((s) => s.id)).toEqual(["child"]);
      expect(sessions.total).toBe(1);
    });

    it("batch delete creates one undo entry for the whole batch", async () => {
      vi.mocked(api.getSidebarSessionIndex)
        .mockResolvedValueOnce({
          sessions: [
            makeSkinnyRow({ id: "remove-a" }),
            makeSkinnyRow({ id: "remove-b" }),
            makeSkinnyRow({ id: "keep-me" }),
          ],
          total: 3,
          next_cursor: null,
        })
        .mockResolvedValueOnce({
          sessions: [makeSkinnyRow({ id: "keep-me" })],
          total: 1,
          next_cursor: null,
        });
      vi.mocked(api.batchDeleteSessions).mockResolvedValue(undefined);
      vi.mocked(api.getProjects).mockResolvedValue({ projects: [] });
      vi.mocked(api.getAgents).mockResolvedValue({ agents: [] });
      vi.mocked((api as any).getMachines).mockResolvedValue({ machines: [] });

      await sessions.load();
      await sessions.batchDeleteSessions(["remove-a", "remove-b"]);

      expect(api.batchDeleteSessions).toHaveBeenCalledWith(["remove-a", "remove-b"]);
      expect(sessions.sessions.map((s) => s.id)).toEqual(["keep-me"]);
      expect(sessions.total).toBe(1);
      expect(sessions.recentlyDeleted).toHaveLength(1);
      expect(sessions.recentlyDeleted[0]!.ids).toEqual(["remove-a", "remove-b"]);
    });

    it("reloads sidebar totals after deleting child rows", async () => {
      vi.mocked(api.getSidebarSessionIndex)
        .mockResolvedValueOnce({
          sessions: [
            makeSkinnyRow({ id: "parent" }),
            makeSkinnyRow({
              id: "child",
              parent_session_id: "parent",
            }),
          ],
          total: 1,
          next_cursor: null,
        })
        .mockResolvedValueOnce({
          sessions: [makeSkinnyRow({ id: "parent" })],
          total: 1,
          next_cursor: null,
        });
      vi.mocked(api.batchDeleteSessions).mockResolvedValue(undefined);
      vi.mocked(api.getProjects).mockResolvedValue({ projects: [] });
      vi.mocked(api.getAgents).mockResolvedValue({ agents: [] });
      vi.mocked((api as any).getMachines).mockResolvedValue({ machines: [] });

      await sessions.load();
      await sessions.batchDeleteSessions(["child"]);

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      expect(sessions.sessions.map((s) => s.id)).toEqual(["parent"]);
      expect(sessions.total).toBe(1);
      expect(sessions.recentlyDeleted[0]!.ids).toEqual(["child"]);
    });

    it("does not reuse a pre-delete in-flight sidebar load after batch delete", async () => {
      let resolveStaleLoad!: (value: {
        sessions: SkinnySessionRow[];
        total: number;
        next_cursor?: string | null;
      }) => void;
      vi.mocked(api.getSidebarSessionIndex)
        .mockReturnValueOnce(
          new Promise((resolve) => {
            resolveStaleLoad = resolve;
          }),
        )
        .mockResolvedValueOnce({
          sessions: [makeSkinnyRow({ id: "keep-me" })],
          total: 1,
          next_cursor: null,
        });
      vi.mocked(api.batchDeleteSessions).mockResolvedValue(undefined);
      vi.mocked(api.getProjects).mockResolvedValue({ projects: [] });
      vi.mocked(api.getAgents).mockResolvedValue({ agents: [] });
      vi.mocked((api as any).getMachines).mockResolvedValue({ machines: [] });

      const staleLoad = sessions.load();
      await Promise.resolve();

      const deletePromise = sessions.batchDeleteSessions(["remove-me"]);

      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      });

      resolveStaleLoad({
        sessions: [makeSkinnyRow({ id: "remove-me" }), makeSkinnyRow({ id: "keep-me" })],
        total: 2,
        next_cursor: null,
      });
      await Promise.all([staleLoad, deletePromise]);

      expect(sessions.sessions.map((s) => s.id)).toEqual(["keep-me"]);
      expect(sessions.total).toBe(1);
    });

    it("completes a restore before pending reads, then reloads the starred sidebar", async () => {
      starred.filterOnly = true;
      const kept = makeSkinnyRow({ id: "kept" });
      const restored = makeSkinnyRow({ id: "restored" });
      mockSidebarIndex([kept]);
      await sessions.load();
      api.restoreSession.mockResolvedValueOnce(undefined);
      let finishStars!: (value: { session_ids: string[] }) => void;
      api.getVisibleStars.mockReturnValueOnce(
        new Promise((resolve) => {
          finishStars = resolve;
        }),
      );
      let finishSidebar!: (value: { sessions: SkinnySessionRow[]; total: number }) => void;
      api.getSidebarSessionIndex.mockReturnValueOnce(
        new Promise((resolve) => {
          finishSidebar = resolve;
        }),
      );

      await sessions.restoreSession("restored");

      expect(api.restoreSession).toHaveBeenCalledWith("restored");
      expect(api.getVisibleStars).toHaveBeenCalledTimes(1);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      expect(api.getSidebarSessionIndex).toHaveBeenLastCalledWith(
        expect.objectContaining({ starred: true }),
      );
      expect(sessions.sessions.map((s) => s.id)).toEqual(["kept"]);
      expect(starred.isStarred("restored")).toBe(false);

      finishStars({ session_ids: ["kept", "restored"] });
      finishSidebar({ sessions: [kept, restored], total: 2 });
      await vi.waitFor(() => {
        expect(sessions.sessions.map((s) => s.id)).toEqual(["kept", "restored"]);
        expect(starred.isStarred("restored")).toBe(true);
      });
    });

    it.each(["single", "batch"])(
      "closes an open subagent the server trashed in a %s delete",
      async (kind) => {
        sessions.selectSession("subagent");
        api.getSession.mockRejectedValueOnce(new ApiError(404, "session not found"));
        mockSidebarIndex([]);

        if (kind === "single") await sessions.deleteSession("parent");
        else await sessions.batchDeleteSessions(["parent"]);

        await vi.waitFor(() => expect(sessions.activeSessionId).toBeNull());
        expect(api.getSession).toHaveBeenCalledWith("subagent");
        sessions.clearRecentlyDeleted();
      },
    );

    it("drops undo ids that are no longer in Trash", async () => {
      const timer = setTimeout(() => {}, 10_000);
      sessions.recentlyDeleted = [{ key: 1, ids: ["subagent"], timer }];
      vi.mocked((api as any).restoreSession).mockRejectedValueOnce(
        new ApiError(404, "session not found or not in trash"),
      );
      mockSidebarIndex([]);

      await sessions.restoreRecentlyDeleted(sessions.recentlyDeleted[0]!);

      expect(sessions.recentlyDeleted).toEqual([]);
    });

    it("removes only one id from a recently deleted batch", () => {
      const timer = setTimeout(() => {}, 10_000);
      sessions.recentlyDeleted = [{ key: 1, ids: ["restore-a", "restore-b"], timer }];

      sessions.clearRecentlyDeleted("restore-a");

      expect(sessions.recentlyDeleted).toHaveLength(1);
      expect(sessions.recentlyDeleted[0]!.ids).toEqual(["restore-b"]);

      sessions.clearRecentlyDeleted();
    });

    it("restores all sessions from one recently deleted batch", async () => {
      const timer = setTimeout(() => {}, 10_000);
      sessions.recentlyDeleted = [{ key: 1, ids: ["restore-a", "restore-b"], timer }];
      vi.mocked((api as any).restoreSession).mockResolvedValue(undefined);
      mockSidebarIndex([makeSkinnyRow({ id: "restore-a" }), makeSkinnyRow({ id: "restore-b" })]);
      api.getVisibleStars.mockResolvedValueOnce({ session_ids: ["restore-a"] });

      await sessions.restoreRecentlyDeleted(sessions.recentlyDeleted[0]!);

      expect((api as any).restoreSession).toHaveBeenNthCalledWith(1, "restore-a");
      expect((api as any).restoreSession).toHaveBeenNthCalledWith(2, "restore-b");
      expect(api.getVisibleStars).toHaveBeenCalledTimes(1);
      expect(starred.isStarred("restore-a")).toBe(true);
      expect(starred.isStarred("restore-b")).toBe(false);
      expect(sessions.recentlyDeleted).toEqual([]);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
    });

    it("does not reuse a post-delete in-flight sidebar load after batch undo", async () => {
      let resolveDeleteReload!: (value: {
        sessions: SkinnySessionRow[];
        total: number;
        next_cursor?: string | null;
      }) => void;
      vi.mocked(api.getSidebarSessionIndex)
        .mockReturnValueOnce(
          new Promise((resolve) => {
            resolveDeleteReload = resolve;
          }),
        )
        .mockResolvedValueOnce({
          sessions: [makeSkinnyRow({ id: "restore-me" })],
          total: 1,
          next_cursor: null,
        });
      vi.mocked(api.batchDeleteSessions).mockResolvedValue(undefined);
      vi.mocked((api as any).restoreSession).mockResolvedValue(undefined);
      vi.mocked(api.getProjects).mockResolvedValue({ projects: [] });
      vi.mocked(api.getAgents).mockResolvedValue({ agents: [] });
      vi.mocked((api as any).getMachines).mockResolvedValue({ machines: [] });

      const deletePromise = sessions.batchDeleteSessions(["restore-me"]);
      await vi.waitFor(() => {
        expect(sessions.recentlyDeleted).toHaveLength(1);
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      });

      const restorePromise = sessions.restoreRecentlyDeleted(sessions.recentlyDeleted[0]!);

      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      });

      resolveDeleteReload({
        sessions: [],
        total: 0,
        next_cursor: null,
      });
      await Promise.all([deletePromise, restorePromise]);

      expect(sessions.sessions.map((s) => s.id)).toEqual(["restore-me"]);
      expect(sessions.total).toBe(1);
    });

    it("makes failed Undo IDs retryable while the restored stars are still loading", async () => {
      const timer = setTimeout(() => {}, 10_000);
      sessions.recentlyDeleted = [
        {
          key: 1,
          ids: ["restore-a", "restore-b", "restore-c"],
          timer,
        },
      ];
      vi.mocked((api as any).restoreSession)
        .mockResolvedValueOnce(undefined)
        .mockRejectedValueOnce(new Error("restore failed"))
        .mockResolvedValueOnce(undefined);
      mockSidebarIndex([makeSkinnyRow({ id: "restore-a" }), makeSkinnyRow({ id: "restore-c" })]);
      const stars = Promise.withResolvers<{ session_ids: string[] }>();
      api.getVisibleStars.mockReturnValueOnce(stars.promise);

      await expect(sessions.restoreRecentlyDeleted(sessions.recentlyDeleted[0]!)).rejects.toThrow(
        "Failed to restore 1 session",
      );

      expect((api as any).restoreSession).toHaveBeenNthCalledWith(1, "restore-a");
      expect((api as any).restoreSession).toHaveBeenNthCalledWith(2, "restore-b");
      expect((api as any).restoreSession).toHaveBeenNthCalledWith(3, "restore-c");
      expect(api.getVisibleStars).toHaveBeenCalledTimes(1);
      expect(sessions.recentlyDeleted).toHaveLength(1);
      expect(sessions.recentlyDeleted[0]!.ids).toEqual(["restore-b"]);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);

      stars.resolve({ session_ids: ["restore-c"] });
      await vi.waitFor(() => expect(starred.isStarred("restore-c")).toBe(true));
      expect(starred.isStarred("restore-b")).toBe(false);
      sessions.clearRecentlyDeleted();
    });

    it("keeps failed ids retryable if the original timer expires during batch undo", async () => {
      vi.useFakeTimers();
      try {
        const timer = setTimeout(() => {
          sessions.recentlyDeleted = sessions.recentlyDeleted.filter((d) => d.key !== 1);
        }, 10_000);
        sessions.recentlyDeleted = [{ key: 1, ids: ["restore-a"], timer }];
        vi.mocked((api as any).restoreSession).mockImplementation(async () => {
          vi.advanceTimersByTime(10_000);
          throw new Error("restore failed");
        });
        mockSidebarIndex([makeSkinnyRow({ id: "restore-a" })]);

        await expect(sessions.restoreRecentlyDeleted(sessions.recentlyDeleted[0]!)).rejects.toThrow(
          "Failed to restore 1 session",
        );
        expect(api.getVisibleStars).not.toHaveBeenCalled();

        expect(sessions.recentlyDeleted).toHaveLength(1);
        expect(sessions.recentlyDeleted[0]!.ids).toEqual(["restore-a"]);

        vi.advanceTimersByTime(9_999);
        expect(sessions.recentlyDeleted).toHaveLength(1);

        vi.advanceTimersByTime(1);
        expect(sessions.recentlyDeleted).toEqual([]);
      } finally {
        vi.useRealTimers();
      }
    });
  });

  describe("parseFiltersFromParams", () => {
    it("should parse all known URL params", () => {
      const f = parseFiltersFromParams({
        project: "myproj",
        machine: "host-a",
        agent: "claude",
        date: "2024-06-15",
        date_from: "2024-06-01",
        date_to: "2024-06-30",
        active_since: "true",
        exclude_project: "unknown",
        min_messages: "5",
        max_messages: "100",
        min_user_messages: "3",
        include_one_shot: "false",
        include_automated: "true",
      });
      expect(f.project).toBe("myproj");
      expect(f.machine).toBe("host-a");
      expect(f.agent).toBe("claude");
      expect(f.date).toBe("2024-06-15");
      expect(f.dateFrom).toBe("2024-06-01");
      expect(f.dateTo).toBe("2024-06-30");
      expect(f.recentlyActive).toBe(true);
      expect(f.hideUnknownProject).toBe(true);
      expect(f.minMessages).toBe(5);
      expect(f.maxMessages).toBe(100);
      expect(f.minUserMessages).toBe(3);
      expect(f.includeOneShot).toBe(false);
      expect(f.includeAutomated).toBe(true);
    });

    it("should return defaults for empty params", () => {
      const f = parseFiltersFromParams({});
      expect(f.project).toBe("");
      expect(f.agent).toBe("");
      expect(f.minMessages).toBe(0);
      expect(f.includeOneShot).toBe(true);
      expect(f.includeAutomated).toBe(false);
    });

    it("should clear project=unknown when exclude_project=unknown", () => {
      const f = parseFiltersFromParams({
        project: "unknown",
        exclude_project: "unknown",
      });
      expect(f.project).toBe("");
      expect(f.hideUnknownProject).toBe(true);
    });

    it("should set hideUnknown from CSV exclude_project values", () => {
      const f = parseFiltersFromParams({
        exclude_project: "alpha,unknown",
      });
      expect(f.hideUnknownProject).toBe(true);
    });

    it("should trim pull request filters and default labels and pull request to empty", () => {
      const f = parseFiltersFromParams({});
      expect(f.labels).toEqual([]);
      expect(f.pr).toBe("");
      expect(parseFiltersFromParams({ pr: "  acme/widgets#42 " }).pr).toBe("acme/widgets#42");
    });
  });

  describe("filtersToParams", () => {
    it("should serialize all set filters", () => {
      const f: Filters = {
        project: "myproj",
        machine: "host-a",
        branch: "myproj\u001ffeature",
        agent: "claude",
        termination: "unclean",
        date: "2024-06-15",
        dateFrom: "2024-06-01",
        dateTo: "2024-06-30",
        recentlyActive: true,
        hideUnknownProject: true,
        excludeProjects: [],
        minMessages: 5,
        maxMessages: 100,
        minUserMessages: 3,
        includeOneShot: false,
        includeAutomated: true,
        automatedFilterSet: true,
        labels: ["ticket=example", "role=reviewer, lead"],
        pr: "acme/widgets#42",
      };
      expect(filtersToParams(f)).toEqual({
        project: "myproj",
        machine: "host-a",
        git_branch: "myproj\u001ffeature",
        agent: "claude",
        termination: "unclean",
        date: "2024-06-15",
        date_from: "2024-06-01",
        date_to: "2024-06-30",
        active_since: "true",
        exclude_project: "unknown",
        min_messages: "5",
        max_messages: "100",
        min_user_messages: "3",
        include_one_shot: "false",
        include_automated: "true",
        label: "ticket=example\nrole=reviewer, lead",
        pr: "acme/widgets#42",
      });
    });

    it("should round-trip through parseFiltersFromParams", () => {
      const original: Filters = {
        project: "myproj",
        machine: "host-a",
        branch: "myproj\u001ffeature",
        agent: "claude",
        termination: "unclean",
        date: "2024-06-15",
        dateFrom: "2024-06-01",
        dateTo: "2024-06-30",
        recentlyActive: true,
        hideUnknownProject: true,
        excludeProjects: [],
        minMessages: 5,
        maxMessages: 100,
        minUserMessages: 3,
        includeOneShot: false,
        includeAutomated: true,
        automatedFilterSet: true,
        labels: ["ticket=example", "role=reviewer, lead"],
        pr: "acme/widgets#42",
      };
      const params = filtersToParams(original);
      const parsed = parseFiltersFromParams(params);
      expect(parsed).toEqual(original);
    });

    it("should round-trip default filters as empty", () => {
      const defaults = parseFiltersFromParams({});
      const params = filtersToParams(defaults);
      const reparsed = parseFiltersFromParams(params);
      expect(reparsed).toEqual(defaults);
      expect(params).toEqual({});
    });
  });

  describe("load serialization", () => {
    it("should pass the browser timezone", async () => {
      await sessions.load();

      expectSidebarIndexCalledWith({
        timezone: "America/New_York",
      });
    });

    it("should omit min/max_messages when 0", async () => {
      sessions.filters.minMessages = 0;
      sessions.filters.maxMessages = 0;
      await sessions.load();

      expectSidebarIndexCalledWith({
        min_messages: undefined,
        max_messages: undefined,
      });
    });

    it("should include positive min_messages", async () => {
      sessions.filters.minMessages = 5;
      await sessions.load();

      expectSidebarIndexCalledWith({ min_messages: 5 });
    });

    it("should include positive max_messages", async () => {
      sessions.filters.maxMessages = 100;
      await sessions.load();

      expectSidebarIndexCalledWith({ max_messages: 100 });
    });

    it("should pass project filter when set", async () => {
      sessions.filters.project = "myproj";
      await sessions.load();

      expectSidebarIndexCalledWith({ project: "myproj" });
    });

    it("should omit project when empty", async () => {
      sessions.filters.project = "";
      await sessions.load();

      expectSidebarIndexCalledWith({
        project: undefined,
      });
    });

    it("should pass agent filter when set", async () => {
      sessions.filters.agent = "claude";
      await sessions.load();

      expectSidebarIndexCalledWith({ agent: "claude" });
    });

    it("should omit agent when empty", async () => {
      sessions.filters.agent = "";
      await sessions.load();

      expectSidebarIndexCalledWith({ agent: undefined });
    });

    it("should pass date filter when set", async () => {
      sessions.filters.date = "2024-06-15";
      await sessions.load();

      expectSidebarIndexCalledWith({
        date: "2024-06-15",
      });
    });

    it("should omit date when empty", async () => {
      sessions.filters.date = "";
      await sessions.load();

      expectSidebarIndexCalledWith({ date: undefined });
    });

    it("should pass date_from filter when set", async () => {
      sessions.filters.dateFrom = "2024-06-01";
      await sessions.load();

      expectSidebarIndexCalledWith({
        date_from: "2024-06-01",
      });
    });

    it("should omit date_from when empty", async () => {
      sessions.filters.dateFrom = "";
      await sessions.load();

      expectSidebarIndexCalledWith({
        date_from: undefined,
      });
    });

    it("should pass date_to filter when set", async () => {
      sessions.filters.dateTo = "2024-06-30";
      await sessions.load();

      expectSidebarIndexCalledWith({
        date_to: "2024-06-30",
      });
    });

    it("should omit date_to when empty", async () => {
      sessions.filters.dateTo = "";
      await sessions.load();

      expectSidebarIndexCalledWith({
        date_to: undefined,
      });
    });
  });

  describe("loadMore serialization", () => {
    it("reloads the first page when the pagination cursor expires", async () => {
      sessions.sessions = [makeSession({ id: "old" })];
      sessions.nextCursor = "expired";
      api.getSidebarSessionIndex
        .mockRejectedValueOnce(new ApiError(400, "invalid cursor"))
        .mockResolvedValueOnce({
          sessions: [makeSkinnyRow({ id: "current" })],
          total: 2,
          next_cursor: "fresh",
        });

      await sessions.loadMore();

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      expect(api.getSidebarSessionIndex.mock.calls.map(([params]) => params.cursor)).toEqual([
        "expired",
        undefined,
      ]);
      expect(sessions.sessions.map((session) => session.id)).toEqual(["current"]);
      expect(sessions.nextCursor).toBe("fresh");
      expect(sessions.loading).toBe(false);
    });

    it("discards an expired cursor even when the first-page reload fails", async () => {
      sessions.sessions = [makeSession({ id: "old" })];
      sessions.nextCursor = "expired";
      api.getSidebarSessionIndex
        .mockRejectedValueOnce(new ApiError(400, "invalid cursor"))
        .mockRejectedValueOnce(new ApiError(503, "temporarily unavailable"));

      await sessions.loadMore();
      await sessions.loadMore();

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      expect(sessions.sessions.map((session) => session.id)).toEqual(["old"]);
      expect(sessions.nextCursor).toBeNull();
      expect(sessions.loading).toBe(false);
    });

    it("does not reload after an obsolete pagination request rejects its cursor", async () => {
      let rejectPage!: (error: Error) => void;
      sessions.nextCursor = "expired";
      api.getSidebarSessionIndex.mockReturnValueOnce(
        new Promise((_, reject) => {
          rejectPage = reject;
        }),
      );

      const page = sessions.loadMore();
      mockSidebarPage({ next_cursor: "current" });
      await sessions.load();
      rejectPage(new ApiError(400, "invalid cursor"));
      await page;

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      expect(sessions.nextCursor).toBe("current");
    });

    it("reports a failed later page and retries that page", async () => {
      api.getSidebarSessionIndex.mockResolvedValueOnce({
        sessions: [makeSkinnyRow({ id: "listed" })],
        total: 2,
        next_cursor: "page-2",
      });
      await sessions.load();
      api.getSidebarSessionIndex.mockRejectedValueOnce(new ApiError(503, "archive is rebuilding"));

      await sessions.loadMore();

      expect(sessions.sidebarLoadError).toBe("archive is rebuilding");
      expect(sessions.sessions.map((s) => s.id)).toEqual(["listed"]);
      expect(sessions.nextCursor).toBe("page-2");
      expect(sessions.loading).toBe(false);

      // Scrolling near the bottom asks again; it waits for Retry instead.
      await sessions.loadMore();
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);

      api.getSidebarSessionIndex.mockResolvedValueOnce({
        sessions: [makeSkinnyRow({ id: "second" })],
        total: 2,
        next_cursor: null,
      });
      await sessions.retrySidebar();

      expect(api.getSidebarSessionIndex.mock.calls.map(([params]) => params.cursor)).toEqual([
        undefined,
        "page-2",
        "page-2",
      ]);
      expect(sessions.sessions.map((s) => s.id)).toEqual(["listed", "second"]);
      expect(sessions.sidebarLoadError).toBeNull();
    });

    it("should pass the browser timezone in loadMore", async () => {
      sessions.nextCursor = "cur-timezone";

      mockSidebarPage();
      await sessions.loadMore();

      expectPaginatedSidebarIndexCalledWith({
        timezone: "America/New_York",
      });
    });

    it("should load the sidebar index once with consistent filters", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "s1" }), makeSkinnyRow({ id: "s2" })]);

      sessions.filters.minMessages = 10;
      sessions.filters.maxMessages = 50;
      await sessions.load();

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      const first = vi.mocked(api.getSidebarSessionIndex).mock.calls[0]?.[0];

      expect(first?.min_messages).toBe(10);
      expect(first?.max_messages).toBe(50);
      expect(first?.cursor).toBeUndefined();

      expect(sessions.sessions).toHaveLength(2);
      expect(sessions.total).toBe(2);
      expect(sessions.nextCursor).toBeNull();
    });

    it("preserves old sidebar rows while the index reload is in flight", async () => {
      // Pre-populate with a list representing a prior load,
      // then trigger a delayed index reload. The old rows stay
      // visible until the new index request succeeds.
      sessions.sessions = [
        makeSession({ id: "old-a" }),
        makeSession({ id: "old-b" }),
        makeSession({ id: "old-c" }),
      ];
      sessions.total = 3;

      let resolveIndex: ((v: { sessions: SkinnySessionRow[]; total: number }) => void) | null =
        null;
      const indexPromise = new Promise<{
        sessions: SkinnySessionRow[];
        total: number;
      }>((resolve) => {
        resolveIndex = resolve;
      });

      vi.mocked(api.getSidebarSessionIndex).mockReturnValueOnce(indexPromise);

      const loadPromise = sessions.load();

      // Flush the load start without resolving the index request.
      await Promise.resolve();
      await Promise.resolve();

      expect(sessions.sessions.map((s) => s.id)).toEqual(["old-a", "old-b", "old-c"]);
      expect(sessions.total).toBe(3);
      expect(sessions.loading).toBe(true);

      resolveIndex!({
        sessions: [makeSkinnyRow({ id: "new-1" }), makeSkinnyRow({ id: "new-2" })],
        total: 2,
      });
      await loadPromise;

      expect(sessions.sessions.map((s) => s.id)).toEqual(["new-1", "new-2"]);
      expect(sessions.total).toBe(2);
      expect(sessions.nextCursor).toBeNull();
    });

    it("should omit min/max when 0 in loadMore", async () => {
      sessions.nextCursor = "cur2";

      mockSidebarPage();
      await sessions.loadMore();

      expectPaginatedSidebarIndexCalledWith({
        min_messages: undefined,
        max_messages: undefined,
      });
    });

    it("should omit agent when empty in loadMore", async () => {
      sessions.nextCursor = "cur3";
      sessions.filters.agent = "";

      mockSidebarPage();
      await sessions.loadMore();

      expectPaginatedSidebarIndexCalledWith({ agent: undefined });
    });

    it("should omit date when empty in loadMore", async () => {
      sessions.nextCursor = "cur3";
      sessions.filters.date = "";

      mockSidebarPage();
      await sessions.loadMore();

      expectPaginatedSidebarIndexCalledWith({ date: undefined });
    });

    it("should omit date_from when empty in loadMore", async () => {
      sessions.nextCursor = "cur3";
      sessions.filters.dateFrom = "";

      mockSidebarPage();
      await sessions.loadMore();

      expectPaginatedSidebarIndexCalledWith({
        date_from: undefined,
      });
    });

    it("should omit date_to when empty in loadMore", async () => {
      sessions.nextCursor = "cur3";
      sessions.filters.dateTo = "";

      mockSidebarPage();
      await sessions.loadMore();

      expectPaginatedSidebarIndexCalledWith({
        date_to: undefined,
      });
    });

    it("should pass all filters in loadMore", async () => {
      sessions.nextCursor = "cur3";
      sessions.filters.agent = "codex";
      sessions.filters.date = "2024-07-01";
      sessions.filters.dateFrom = "2024-07-01";
      sessions.filters.dateTo = "2024-07-31";

      mockSidebarPage();
      await sessions.loadMore();

      expectPaginatedSidebarIndexCalledWith({
        agent: "codex",
        date: "2024-07-01",
        date_from: "2024-07-01",
        date_to: "2024-07-31",
      });
    });
  });

  describe("setProjectFilter", () => {
    it("should reset non-project/date filters, preserve agent, and reset pagination", async () => {
      sessions.filters.agent = "codex";
      sessions.filters.date = "2024-06-15";
      sessions.filters.dateFrom = "2024-06-01";
      sessions.filters.dateTo = "2024-06-30";
      sessions.filters.minMessages = 5;
      sessions.filters.maxMessages = 100;
      sessions.activeSessionId = "old-session";

      sessions.setProjectFilter("myproj");
      // Wait for load() triggered by setProjectFilter to complete,
      // not just start — verifies loading clears after the fetch.
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
        expect(sessions.loading).toBe(false);
      });

      expect(sessions.filters.project).toBe("myproj");
      expect(sessions.filters.agent).toBe("codex");
      expect(sessions.filters.date).toBe("");
      expect(sessions.filters.dateFrom).toBe("");
      expect(sessions.filters.dateTo).toBe("");
      expect(sessions.filters.minMessages).toBe(0);
      expect(sessions.filters.maxMessages).toBe(0);
      expect(sessions.activeSessionId).toBeNull();

      expectSidebarIndexCalledWith({
        project: "myproj",
        agent: "codex",
        date: undefined,
        date_from: undefined,
        date_to: undefined,
        min_messages: undefined,
        max_messages: undefined,
      });
    });
  });

  describe("hideUnknownProject filter", () => {
    it("keeps an excluded project hidden when the link also selects it", async () => {
      const params = { project: "alpha,beta", exclude_project: "beta" };
      sessions.filters = parseFiltersFromParams(params);
      await sessions.load();
      expectSidebarIndexCalledWith(params);
    });

    it("keeps named exclusions in links and requests until removed", async () => {
      const params = { project: "alpha,beta", exclude_project: "gamma,delta,unknown" };
      sessions.filters = parseFiltersFromParams(params);
      expect(filtersToParams(sessions.filters)).toEqual(params);
      expect(sessions.hasSessionListOnlyFilters).toBe(true);
      await sessions.load();
      expectSidebarIndexCalledWith(params);
      sessions.removeExcludedProject("gamma");
      expect(filtersToParams(sessions.filters).exclude_project).toBe("delta,unknown");
    });

    it("should send exclude_project=unknown when enabled", async () => {
      sessions.filters.hideUnknownProject = true;
      await sessions.load();

      expectSidebarIndexCalledWith({
        exclude_project: "unknown",
      });
    });

    it("should omit exclude_project when disabled", async () => {
      sessions.filters.hideUnknownProject = false;
      await sessions.load();

      expectSidebarIndexCalledWith({
        exclude_project: undefined,
      });
    });

    it("should clear project filter when hiding unknown and project is unknown", async () => {
      sessions.filters.project = "unknown";
      sessions.setHideUnknownProjectFilter(true);
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.filters.project).toBe("");
      expect(sessions.filters.hideUnknownProject).toBe(true);
      expectSidebarIndexCalledWith({
        project: undefined,
        exclude_project: "unknown",
      });
    });

    it("should preserve project filter when hiding unknown and project is not unknown", async () => {
      sessions.filters.project = "my_app";
      sessions.setHideUnknownProjectFilter(true);
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.filters.project).toBe("my_app");
      expect(sessions.filters.hideUnknownProject).toBe(true);
    });

    it("should not set hideUnknown for other exclude values", () => {
      sessions.initFromParams({
        exclude_project: "something_else",
      });
      expect(sessions.filters.hideUnknownProject).toBe(false);
    });

    it("should split hide-unknown from usage project exclusions", () => {
      expect(splitExcludeProjectParam("alpha,unknown,beta")).toEqual({
        hideUnknownProject: true,
        excludeProjects: ["alpha", "beta"],
      });
    });

    it("should be included in hasActiveFilters", () => {
      sessions.filters.hideUnknownProject = true;
      expect(sessions.hasActiveFilters).toBe(true);
    });

    it("should suppress exclude_project when project is unknown", async () => {
      sessions.filters.hideUnknownProject = true;
      sessions.filters.project = "unknown";
      await sessions.load();

      expectSidebarIndexCalledWith({
        project: "unknown",
        exclude_project: undefined,
      });
    });

    it("should be cleared by clearSessionFilters", async () => {
      sessions.filters.hideUnknownProject = true;
      sessions.clearSessionFilters();
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.filters.hideUnknownProject).toBe(false);
    });
  });

  describe("hasActiveFilters", () => {
    it("should be false with default filters", () => {
      expect(sessions.hasActiveFilters).toBe(false);
    });

    it.each([
      ["machine", () => (sessions.filters.machine = "host-a")],
      ["agent", () => (sessions.filters.agent = "claude")],
      ["recentlyActive", () => (sessions.filters.recentlyActive = true)],
      ["minUserMessages", () => (sessions.filters.minUserMessages = 3)],
      ["minMessages", () => (sessions.filters.minMessages = 51)],
      ["maxMessages", () => (sessions.filters.maxMessages = 5)],
    ])("should be true when %s filter is set", (_name, apply) => {
      apply();
      expect(sessions.hasActiveFilters).toBe(true);
    });

    it("should be false after clearSessionFilters", async () => {
      sessions.filters.agent = "claude";
      sessions.filters.recentlyActive = true;
      sessions.filters.minUserMessages = 5;
      expect(sessions.hasActiveFilters).toBe(true);

      sessions.clearSessionFilters();
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.hasActiveFilters).toBe(false);
    });

    it("keeps the message range when only shared filters are cleared", () => {
      sessions.filters.minMessages = 6;
      sessions.filters.maxMessages = 15;
      sessions.filters.agent = "claude";

      sessions.clearSessionFilters({ preserveLabelsAndPR: true });

      expect(sessions.filters.agent).toBe("");
      expect(sessions.filters.minMessages).toBe(6);
      expect(sessions.filters.maxMessages).toBe(15);
    });

    it("should preserve project filter after clearSessionFilters", async () => {
      sessions.filters.project = "myproj";
      sessions.filters.agent = "claude";
      sessions.clearSessionFilters();
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.filters.project).toBe("myproj");
      expect(sessions.hasActiveFilters).toBe(false);
    });

    it("clears the date yoke before clearing the active session", () => {
      sessions.activeSessionId = "session-1";
      sessions.filters.dateFrom = "2025-05-01";
      sessions.filters.dateTo = "2025-05-31";
      yokedDates.setEnabled(true);
      yokedDates.updateFromPanel({
        from: "2025-05-01",
        to: "2025-05-31",
        mode: "rolling",
        windowDays: 30,
      });
      expect(yokedDates.range).not.toBeNull();

      const store = sessions as unknown as {
        setActiveSession: (id: string | null) => void;
      };
      const setActiveSession = store.setActiveSession.bind(sessions);
      const spy = vi.spyOn(store, "setActiveSession").mockImplementation((id) => {
        expect(yokedDates.range).toBeNull();
        setActiveSession(id);
      });

      sessions.clearSessionFilters();

      expect(spy).toHaveBeenCalledWith(null);
      expect(sessions.activeSessionId).toBeNull();
      expect(yokedDates.range).toBeNull();
    });

    it("clears the date yoke before clearing the active session when requested by route intent", () => {
      sessions.activeSessionId = "session-1";
      sessions.filters.agent = "codex";
      yokedDates.setEnabled(true);
      yokedDates.updateFromPanel({
        from: "2025-05-01",
        to: "2025-05-31",
        mode: "rolling",
        windowDays: 30,
      });
      expect(yokedDates.range).not.toBeNull();

      const store = sessions as unknown as {
        setActiveSession: (id: string | null) => void;
      };
      const setActiveSession = store.setActiveSession.bind(sessions);
      const spy = vi.spyOn(store, "setActiveSession").mockImplementation((id) => {
        expect(yokedDates.range).toBeNull();
        setActiveSession(id);
      });

      sessions.clearSessionFilters({ clearDateYoke: true });

      expect(spy).toHaveBeenCalledWith(null);
      expect(sessions.activeSessionId).toBeNull();
      expect(yokedDates.range).toBeNull();
    });

    it("keeps the date yoke for non-date filter clears without route date intent", () => {
      sessions.filters.agent = "codex";
      yokedDates.setEnabled(true);
      yokedDates.updateFromPanel({
        from: "2025-05-01",
        to: "2025-05-31",
        mode: "fixed",
      });

      sessions.clearSessionFilters();

      expect(yokedDates.range).toMatchObject({
        from: "2025-05-01",
        to: "2025-05-31",
        mode: "fixed",
      });
    });
  });

  describe("machine filter", () => {
    beforeEach(() => {
      api.getMachines.mockImplementation((params) =>
        Promise.resolve({
          machines: ["host-a", "host-b"],
          resolved_machines: params.machine ? params.machine.split(",") : undefined,
        }),
      );
    });
    it("should toggle one machine on and serialize it", async () => {
      sessions.toggleMachineFilter("host-a");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.filters.machine).toBe("host-a");
      expect(sessions.selectedMachines).toEqual(["host-a"]);
      expect(sessions.isMachineSelected("host-a")).toBe(true);
      expectSidebarIndexCalledWith({ machine: "host-a" });
    });

    it("should allow multiple selected machines", async () => {
      sessions.toggleMachineFilter("host-a");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      });

      sessions.toggleMachineFilter("host-b");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      });

      expect(sessions.filters.machine).toBe("host-a,host-b");
      expect(sessions.selectedMachines).toEqual(["host-a", "host-b"]);
      expect(sessions.isMachineSelected("host-b")).toBe(true);
      expectSidebarIndexCalledWith({
        machine: "host-a,host-b",
      });
    });

    it("should toggle an already-selected machine off", async () => {
      sessions.filters.machine = "host-a,host-b";
      await sessions.loadMachines();

      sessions.toggleMachineFilter("host-a");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.filters.machine).toBe("host-b");
      expect(sessions.selectedMachines).toEqual(["host-b"]);
      expect(sessions.isMachineSelected("host-a")).toBe(false);
      expectSidebarIndexCalledWith({ machine: "host-b" });
    });

    it("should clear the filter when the last machine is removed", async () => {
      sessions.filters.machine = "host-a";
      await sessions.loadMachines();

      sessions.toggleMachineFilter("host-a");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.filters.machine).toBe("");
      expect(sessions.selectedMachines).toEqual([]);
      expectSidebarIndexCalledWith({ machine: undefined });
    });

    it("allows cached machine choices after an unfiltered catalog load fails", async () => {
      await sessions.loadMachines();
      api.getProjects.mockResolvedValue({ projects: [] });
      api.getAgents.mockResolvedValue({ agents: [] });
      api.getMachines.mockRejectedValue(new ApiError(500, "internal error"));
      sessions.invalidateFilterCaches();
      await sessions.loadMachines();

      expect(sessions.machineFilterUpdateFailed).toBe(true);
      expect(sessions.machines).toEqual(["host-a", "host-b"]);
      sessions.toggleMachineFilter("host-b");

      expect(sessions.selectedMachines).toEqual(["host-b"]);
      expect(sessions.isMachineSelected("host-b")).toBe(true);
      await vi.waitFor(() => expectSidebarIndexCalledWith({ machine: "host-b" }));
    });
  });

  describe("label and pull request filters", () => {
    it("sends selected labels and omits them after the last is removed", async () => {
      sessions.addLabelFilter(" ticket=example ");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      });
      sessions.addLabelFilter("ticket=example");
      sessions.addLabelFilter("   ");
      expect(sessions.filters.labels).toEqual(["ticket=example"]);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      sessions.addLabelFilter("role=reviewer");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      });
      expect(sessions.filters.labels).toEqual(["ticket=example", "role=reviewer"]);
      expectSidebarIndexCalledWith({ label: ["ticket=example", "role=reviewer"] });
      sessions.removeLabelFilter("role=reviewer");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(3);
      });
      sessions.removeLabelFilter("ticket=example");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(4);
      });
      expect(sessions.filters.labels).toEqual([]);
      expectSidebarIndexCalledWith({ label: undefined });
    });

    it("sends and clears the pull request filter", async () => {
      sessions.setPRFilter(" acme/widgets#42 ");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      });
      expectSidebarIndexCalledWith({ pr: "acme/widgets#42" });

      sessions.setPRFilter("");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      });
      expectSidebarIndexCalledWith({ pr: undefined });
    });

    it("shows a rejected pull request filter instead of the previous rows", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "before-filter" })]);
      await sessions.load();
      expect(sessions.sessions).toHaveLength(1);

      const rejected = 'pr filter "acme/widgets#zero": invalid pull request number';
      vi.mocked(api.getSidebarSessionIndex).mockRejectedValueOnce(new ApiError(400, rejected));
      sessions.setPRFilter("acme/widgets#zero");
      await vi.waitFor(() => {
        expect(sessions.sidebarLoadError).toBe(rejected);
      });
      expect(sessions.sessions).toEqual([]);
      expect(sessions.total).toBe(0);

      mockSidebarIndex([makeSkinnyRow({ id: "after-fix" })]);
      sessions.setPRFilter("");
      await vi.waitFor(() => {
        expect(sessions.sidebarLoadError).toBeNull();
      });
      expect(sessions.sessions.map((s) => s.id)).toEqual(["after-fix"]);
    });

    it("keeps the listed rows and reports a failed refresh until one succeeds", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "listed" })]);
      await sessions.load();

      vi.mocked(api.getSidebarSessionIndex).mockRejectedValueOnce(
        new ApiError(503, "archive is rebuilding"),
      );
      await sessions.load({ force: true });

      expect(sessions.sidebarLoadError).toBe("archive is rebuilding");
      expect(sessions.sessions.map((s) => s.id)).toEqual(["listed"]);

      mockSidebarIndex([makeSkinnyRow({ id: "listed" })]);
      await sessions.load({ force: true });
      expect(sessions.sidebarLoadError).toBeNull();
    });

    it("passes label and pull request filters to later pages", async () => {
      sessions.filters.labels = ["ticket=example"];
      sessions.filters.pr = "acme/widgets";
      sessions.nextCursor = "page-2";

      await sessions.loadMore();

      expectPaginatedSidebarIndexCalledWith({
        cursor: "page-2",
        label: ["ticket=example"],
        pr: "acme/widgets",
      });
    });

    it("counts as session-list filters but not shared filters", () => {
      sessions.filters.labels = ["ticket=example"];
      expect(sessions.hasActiveFilters).toBe(true);
      expect(sessions.hasSharedFilters).toBe(false);

      sessions.filters.labels = [];
      sessions.filters.pr = "acme/widgets";
      expect(sessions.hasActiveFilters).toBe(true);
      expect(sessions.hasSharedFilters).toBe(false);
    });

    it("clears label and pull request filters with the other filters", () => {
      sessions.filters.labels = ["ticket=example"];
      sessions.filters.pr = "acme/widgets";

      sessions.clearSessionFilters();

      expect(sessions.filters.labels).toEqual([]);
      expect(sessions.filters.pr).toBe("");
    });

    it("restores saved label filters and drops malformed ones", () => {
      storageData.set(
        "session-filters",
        JSON.stringify({ labels: ["ticket=example", 7, " "], pr: " acme/widgets ", version: 2 }),
      );
      expect(createSessionsStore().filters.labels).toEqual(["ticket=example"]);
      expect(createSessionsStore().filters.pr).toBe("acme/widgets");

      storageData.set("session-filters", JSON.stringify({ labels: "oops", pr: 3, version: 2 }));
      const restored = createSessionsStore().filters;
      expect(restored.labels).toEqual([]);
      expect(restored.pr).toBe("");
    });
  });

  describe("agent filter", () => {
    it("should clear the filter when the last agent is removed", async () => {
      sessions.filters.agent = "opencode";

      sessions.toggleAgentFilter("opencode");
      await vi.waitFor(() => {
        expect(api.getSidebarSessionIndex).toHaveBeenCalled();
      });

      expect(sessions.filters.agent).toBe("");
      expect(sessions.selectedAgents).toEqual([]);
      expect(sessions.isAgentSelected("opencode")).toBe(false);
      expectSidebarIndexCalledWith({ agent: undefined });
    });
  });

  describe("navigateSession", () => {
    function seedSessions(store: typeof sessions) {
      store.sessions = [
        makeSession({ id: "s1" }),
        makeSession({ id: "s2" }),
        makeSession({ id: "s3" }),
      ];
    }

    it("should navigate forward in the full list", () => {
      seedSessions(sessions);
      sessions.activeSessionId = "s1";
      sessions.navigateSession(1);
      expect(sessions.activeSessionId).toBe("s2");
    });

    it("should navigate backward in the full list", () => {
      seedSessions(sessions);
      sessions.activeSessionId = "s2";
      sessions.navigateSession(-1);
      expect(sessions.activeSessionId).toBe("s1");
    });

    it("should not go past the end of the list", () => {
      seedSessions(sessions);
      sessions.activeSessionId = "s3";
      sessions.navigateSession(1);
      expect(sessions.activeSessionId).toBe("s3");
    });

    it("should not go before the start of the list", () => {
      seedSessions(sessions);
      sessions.activeSessionId = "s1";
      sessions.navigateSession(-1);
      expect(sessions.activeSessionId).toBe("s1");
    });

    it("should be a no-op when no sessions are loaded", () => {
      sessions.sessions = [];
      sessions.activeSessionId = null;
      sessions.navigateSession(1);
      expect(sessions.activeSessionId).toBeNull();
    });

    it.each([1, -1])("should be a no-op when no session is selected (delta=%i)", (delta) => {
      seedSessions(sessions);
      sessions.activeSessionId = null;
      sessions.navigateSession(delta);
      expect(sessions.activeSessionId).toBeNull();
    });

    it("should jump to first when active session excluded by filter and delta > 0", () => {
      seedSessions(sessions);
      sessions.activeSessionId = "s2";
      const filter = (s: { id: string }) => s.id !== "s2";
      sessions.navigateSession(1, filter);
      expect(sessions.activeSessionId).toBe("s1");
    });

    it("should jump to last when active session excluded by filter and delta < 0", () => {
      seedSessions(sessions);
      sessions.activeSessionId = "s2";
      const filter = (s: { id: string }) => s.id !== "s2";
      sessions.navigateSession(-1, filter);
      expect(sessions.activeSessionId).toBe("s3");
    });

    it("should be a no-op when filtered list is empty", () => {
      seedSessions(sessions);
      sessions.activeSessionId = "s1";
      const filter = () => false;
      sessions.navigateSession(1, filter);
      expect(sessions.activeSessionId).toBe("s1");
    });

    it("should be a no-op when no session selected and filter provided", () => {
      seedSessions(sessions);
      sessions.activeSessionId = null;
      const filter = (s: { id: string }) => s.id === "s1";
      sessions.navigateSession(1, filter);
      expect(sessions.activeSessionId).toBeNull();
    });

    it("should navigate within filtered subset", () => {
      seedSessions(sessions);
      sessions.activeSessionId = "s1";
      const filter = (s: { id: string }) => s.id !== "s2";
      sessions.navigateSession(1, filter);
      expect(sessions.activeSessionId).toBe("s3");
    });

    it("hydrates an index-only target after keyboard navigation", async () => {
      sessions.sessions = [
        makeSession({ id: "s1" }),
        makeSession({
          id: "skinny",
          first_message: null,
          is_index_only: true,
        }),
      ];
      sessions.activeSessionId = "s1";
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({
          id: "skinny",
          first_message: "hydrated from navigation",
        }),
      );

      sessions.navigateSession(1);

      expect(sessions.activeSessionId).toBe("skinny");
      expect(sessions.activeSession).toBeUndefined();
      await vi.waitFor(() => {
        expect(sessions.activeSession?.first_message).toBe("hydrated from navigation");
      });
      expect(api.getSession).toHaveBeenCalledWith("skinny");
      expect(sessions.view(sessions.sessions[1]!).is_index_only).toBe(false);
    });
  });

  describe("renameSession", () => {
    it("keeps omitted sidebar fields and ancestry when renaming a child", async () => {
      mockSidebarIndex([
        makeSkinnyRow({ id: "parent" }),
        makeSkinnyRow({
          id: "child",
          parent_session_id: "parent",
          relationship_type: "subagent",
          source_machines: ["host-a"],
          entrypoint: "cli",
        }),
      ]);
      await sessions.load();
      api.renameSession.mockResolvedValueOnce(
        makeSession({ id: "child", display_name: "Renamed" }),
      );

      await sessions.renameSession("child", "Renamed");

      expect(sessions.byId.get("child")).toMatchObject({
        display_name: "Renamed",
        parent_session_id: "parent",
        relationship_type: "subagent",
        source_machines: ["host-a"],
        entrypoint: "cli",
      });
      expect(sessions.groupedSessions).toHaveLength(1);
      expect(sessions.groupedSessions[0]?.sessions.map((session) => session.id)).toEqual([
        "parent",
        "child",
      ]);
    });

    it("updates the selected session's token totals from the rename response", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "row" })]);
      api.getSession.mockResolvedValueOnce(
        makeSession({ id: "row", total_output_tokens: 10, peak_context_tokens: 20 }),
      );
      await sessions.load();
      await sessions.navigateToSession("row");
      api.renameSession.mockResolvedValueOnce(
        makeSession({
          id: "row",
          display_name: "Renamed",
          total_output_tokens: 100,
          peak_context_tokens: 200,
          has_total_output_tokens: true,
          has_peak_context_tokens: true,
        }),
      );

      await sessions.renameSession("row", "Renamed");

      expect(sessions.activeSession).toMatchObject({
        display_name: "Renamed",
        total_output_tokens: 100,
        peak_context_tokens: 200,
        has_total_output_tokens: true,
        has_peak_context_tokens: true,
      });
    });

    it("keeps an indexed teammate in its group when the rename response omits classification", async () => {
      mockSidebarIndex([
        makeSkinnyRow({ id: "main" }),
        makeSkinnyRow({ id: "teammate", is_teammate: true }),
      ]);
      await sessions.load();
      expect(sessions.groupedSessions[0]?.sessions.map((s) => s.id)).toEqual(["main", "teammate"]);
      api.renameSession.mockResolvedValue(makeSession({ id: "teammate", display_name: "Renamed" }));

      await sessions.renameSession("teammate", "Renamed");

      expect(sessions.groupedSessions).toHaveLength(1);
      expect(sessions.groupedSessions[0]?.sessions.map((s) => s.id)).toEqual(["main", "teammate"]);
    });

    it("groups an off-page teammate from its first message through a rename", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "main" })]);
      api.getSession.mockResolvedValue(
        makeSession({ id: "teammate", first_message: "<teammate-message>Task</teammate-message>" }),
      );
      api.renameSession.mockResolvedValue(makeSession({ id: "teammate", display_name: "Renamed" }));
      await sessions.load();

      await sessions.navigateToSession("teammate");

      expect(sessions.groupedSessions).toHaveLength(1);
      expect(sessions.groupedSessions[0]?.sessions.map((s) => s.id)).toEqual(["main", "teammate"]);
      await sessions.renameSession("teammate", "Renamed");
      expect(sessions.groupedSessions).toHaveLength(1);
      expect(sessions.groupedSessions[0]?.sessions.map((s) => s.id)).toEqual(["main", "teammate"]);
    });

    it("clears display_name in store when rename is cleared and response omits the field", async () => {
      // Session starts with a custom user rename.
      mockSidebarIndex([makeSkinnyRow({ id: "s1", display_name: "custom-name" })]);
      await sessions.load();
      expect(sessions.sessions[0]!.display_name).toBe("custom-name");

      // Backend clears the name but finds no agent name to restore, so
      // display_name is absent from the JSON response (omitempty on nil).
      vi.mocked(api.renameSession).mockResolvedValue(makeSession({ id: "s1" }));

      await sessions.renameSession("s1", null);

      expect(sessions.sessions[0]!.display_name).toBeUndefined();
    });

    it("keeps agent name restored by backend when rename is cleared", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "s1", display_name: "custom-name" })]);
      await sessions.load();

      // Backend re-parsed the file and restored the agent name.
      vi.mocked(api.renameSession).mockResolvedValue(
        makeSession({ id: "s1", display_name: "agent-name" }),
      );

      await sessions.renameSession("s1", null);

      expect(sessions.sessions[0]!.display_name).toBe("agent-name");
    });

    it("keeps a completed rename when an in-flight sidebar index load resolves with the old name", async () => {
      const pendingIndex = Promise.withResolvers<{ sessions: SkinnySessionRow[]; total: number }>();
      api.getSidebarSessionIndex.mockReturnValueOnce(pendingIndex.promise);
      api.getSession.mockResolvedValueOnce(makeSession({ id: "s1", project: "project-duration" }));
      api.renameSession.mockResolvedValueOnce(
        makeSession({ id: "s1", project: "project-duration", display_name: "Renamed" }),
      );

      await sessions.navigateToSession("s1");
      const loadPromise = sessions.load();
      await vi.waitFor(() => expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1));

      await sessions.renameSession("s1", "Renamed");
      expect(sessions.activeSession?.display_name).toBe("Renamed");

      pendingIndex.resolve({
        sessions: [makeSkinnyRow({ id: "s1", project: "project-duration" })],
        total: 1,
      });
      await loadPromise;

      expect(sessions.byId.get("s1")?.display_name).toBe("Renamed");
      expect(sessions.activeSession?.display_name).toBe("Renamed");
    });

    it("keeps a cleared rename when an in-flight sidebar index load resolves with the old name", async () => {
      mockSidebarIndex([makeSkinnyRow({ id: "s1", display_name: "Old name" })]);
      api.getSession.mockResolvedValueOnce(makeSession({ id: "s1", display_name: "Old name" }));
      await sessions.load();
      await sessions.navigateToSession("s1");

      const pendingIndex = Promise.withResolvers<{ sessions: SkinnySessionRow[]; total: number }>();
      api.getSidebarSessionIndex.mockReturnValueOnce(pendingIndex.promise);
      api.renameSession.mockResolvedValueOnce(makeSession({ id: "s1" }));

      const reloadPromise = sessions.load({ force: true });
      await vi.waitFor(() => expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2));

      await sessions.renameSession("s1", null);
      expect(sessions.activeSession?.display_name).toBeUndefined();

      pendingIndex.resolve({
        sessions: [makeSkinnyRow({ id: "s1", display_name: "Old name" })],
        total: 1,
      });
      await reloadPromise;

      expect(sessions.byId.get("s1")?.display_name).toBeUndefined();
      expect(sessions.activeSession?.display_name).toBeUndefined();
    });

    it("keeps a completed rename when an in-flight loadMore page resolves with the old name", async () => {
      api.getSidebarSessionIndex.mockResolvedValueOnce({
        sessions: [makeSkinnyRow({ id: "page1" })],
        next_cursor: "cursor-2",
        total: 2,
      });
      api.getSession.mockResolvedValueOnce(
        makeSession({ id: "page2", project: "project-duration" }),
      );
      await sessions.load();
      await sessions.navigateToSession("page2");

      const pendingPage2 = Promise.withResolvers<{ sessions: SkinnySessionRow[]; total: number }>();
      api.getSidebarSessionIndex.mockReturnValueOnce(pendingPage2.promise);
      api.renameSession.mockResolvedValueOnce(
        makeSession({ id: "page2", project: "project-duration", display_name: "Renamed" }),
      );

      const loadMorePromise = sessions.loadMore();
      await vi.waitFor(() => expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2));

      await sessions.renameSession("page2", "Renamed");
      expect(sessions.activeSession?.display_name).toBe("Renamed");

      pendingPage2.resolve({
        sessions: [makeSkinnyRow({ id: "page2", project: "project-duration" })],
        total: 2,
      });
      await loadMorePromise;

      expect(sessions.byId.get("page2")?.display_name).toBe("Renamed");
      expect(sessions.activeSession?.display_name).toBe("Renamed");
    });

    it("allows a later sidebar load started after renameSession to update display_name", async () => {
      const pendingIndex = Promise.withResolvers<{ sessions: SkinnySessionRow[]; total: number }>();
      api.getSidebarSessionIndex.mockReturnValueOnce(pendingIndex.promise);
      api.getSession.mockResolvedValueOnce(makeSession({ id: "s1" }));
      api.renameSession.mockResolvedValueOnce(makeSession({ id: "s1", display_name: "Local" }));

      await sessions.navigateToSession("s1");
      const firstLoad = sessions.load();
      await vi.waitFor(() => expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1));

      await sessions.renameSession("s1", "Local");
      pendingIndex.resolve({ sessions: [makeSkinnyRow({ id: "s1" })], total: 1 });
      await firstLoad;

      mockSidebarIndex([makeSkinnyRow({ id: "s1", display_name: "From server" })]);
      await sessions.load({ force: true });

      expect(sessions.byId.get("s1")?.display_name).toBe("From server");
      expect(sessions.activeSession?.display_name).toBe("From server");
    });
  });

  it("uses machine keys as labels when an older daemon omits machine_labels", async () => {
    api.getMachines.mockResolvedValue({ machines: ["host-a.example"] });

    await sessions.loadMachines();

    expect(sessions.machines).toEqual(["host-a.example"]);
    expect(sessions.machineLabel("host-a.example")).toBe("host-a.example");
  });

  it("canonicalizes saved alias lists with the server before picker edits", async () => {
    localStorage.setItem(
      "session-filters",
      JSON.stringify({ version: 2, machine: "old-owner,installation-a,source-a" }),
    );
    sessions = createSessionsStore();
    api.getMachines.mockImplementation((params) => {
      if (params.machine === "old-owner,installation-a,source-a") {
        return Promise.resolve({
          machines: ["installation-a", "installation-a", "source-a"],
          resolved_machines: ["installation-a", "installation-a", "source-a"],
        });
      }
      return Promise.resolve({
        machines: ["installation-a", "source-a"],
        machine_labels: { "installation-a": "Laptop" },
      });
    });

    await sessions.loadMachines();

    expect(sessions.selectedMachines).toEqual(["installation-a", "source-a"]);
    expect(filtersToParams(sessions.filters).machine).toBe("installation-a,source-a");
    expect(JSON.parse(localStorage.getItem("session-filters")!).machine).toBe(
      "installation-a,source-a",
    );
  });

  describe("machine names from a URL", () => {
    const catalog = {
      machines: ["id-a", "id-b"],
      machine_labels: { "id-a": "Workstation", "id-b": "Secondary" },
    };

    it("resolves the whole selector before picker edits", async () => {
      api.getMachines.mockResolvedValue({ ...catalog, resolved_machines: ["id-a"] });
      sessions.initFromParams({ machine: "Work, Linux" });
      await sessions.loadMachines();
      sessions.toggleMachineFilter("id-b");
      expect(sessions.filters.machine).toBe("id-a,id-b");
      sessions.toggleMachineFilter("id-b");
      expect(sessions.filters.machine).toBe("id-a");
    });

    it("keeps the resolved machine when other URL filters change", async () => {
      api.getMachines.mockResolvedValue({ ...catalog, resolved_machines: ["id-a"] });
      sessions.initFromParams({ machine: "Workstation" });
      await sessions.loadMachines();
      const requests = api.getMachines.mock.calls.length;

      sessions.initFromParams({ machine: "id-a", agent: "claude" });
      expect(sessions.machineFilterPending).toBe(false);
      expect(sessions.machineRowsDisabled).toBe(false);
      await sessions.loadMachines();

      expect(api.getMachines).toHaveBeenCalledTimes(requests);
      expect(sessions.isMachineSelected("id-a")).toBe(true);
    });

    it.each([new Error("offline"), new ApiError(500, "internal error")])(
      "preserves the selector when machine resolution is unavailable: %s",
      async (error) => {
        api.getMachines.mockImplementation((params) =>
          params.machine ? Promise.reject(error) : Promise.resolve(catalog),
        );
        sessions.initFromParams({ machine: "Workstation" });
        await sessions.loadMachines();
        sessions.toggleMachineFilter("id-b");
        expect(sessions.filters.machine).toBe("Workstation");
        expect(api.getSidebarSessionIndex).not.toHaveBeenCalled();
      },
    );

    it("waits for resolution before accepting picker edits", async () => {
      let finish!: (value: { machines: string[]; resolved_machines: string[] }) => void;
      api.getMachines.mockImplementation((params) =>
        params.machine
          ? new Promise((resolve) => {
              finish = resolve;
            })
          : Promise.resolve(catalog),
      );
      sessions.initFromParams({ machine: "Workstation" });
      const loading = sessions.loadMachines();
      sessions.toggleMachineFilter("id-b");
      sessions.toggleMachineFilter("id-c");
      expect(sessions.filters.machine).toBe("Workstation");
      finish({ machines: ["id-a"], resolved_machines: ["id-a"] });
      await loading;
      sessions.toggleMachineFilter("id-b");
      sessions.toggleMachineFilter("id-c");
      expect(sessions.filters.machine).toBe("id-a,id-b,id-c");
    });

    it.each(["URL", "saved"])(
      "resolves a name after %s visibility flags refresh metadata",
      async (source) => {
        api.getMachines.mockImplementation((params) =>
          Promise.resolve(
            params.machine ? { machines: ["id-a"], resolved_machines: ["id-a"] } : catalog,
          ),
        );
        api.getProjects.mockResolvedValue({ projects: [] });
        api.getAgents.mockResolvedValue({ agents: [] });
        if (source === "URL") {
          sessions.initFromParams({ machine: "Workstation", include_one_shot: "false" });
        } else {
          localStorage.setItem(
            "session-filters",
            JSON.stringify({ version: 2, machine: "Workstation", includeOneShot: false }),
          );
          sessions.restoreSavedFilters();
        }
        await sessions.loadMachines();
        await vi.waitFor(() => expect(sessions.filters.machine).toBe("id-a"));
        expect(api.getMachines).toHaveBeenCalledTimes(1);
      },
    );

    it("treats a whitespace-only URL machine as unfiltered", async () => {
      api.getMachines.mockResolvedValue(catalog);
      sessions.initFromParams({ machine: " " });
      await sessions.loadMachines();
      expect(sessions.filters.machine).toBe("");
      expect(JSON.parse(localStorage.getItem("session-filters")!).machine).toBe("");
    });

    it("refreshes a canonical selection after alias adoption", async () => {
      let adopted = false;
      api.getMachines.mockImplementation((params) =>
        Promise.resolve({
          machines: adopted ? ["new-id"] : ["old-id"],
          resolved_machines: params.machine ? [adopted ? "new-id" : "old-id"] : undefined,
        }),
      );
      sessions.initFromParams({ machine: "old-id" });
      await sessions.loadMachines();
      adopted = true;
      api.getProjects.mockResolvedValue({ projects: [] });
      api.getAgents.mockResolvedValue({ agents: [] });
      sessions.invalidateFilterCaches();
      await sessions.loadMachines();
      expect(sessions.filters.machine).toBe("new-id");
      expect(sessions.isMachineSelected("new-id")).toBe(true);
    });

    it("caches explicit rejection and recovers the picker catalog until metadata changes", async () => {
      api.getMachines.mockImplementation((params) =>
        params.machine
          ? Promise.reject(new ApiError(400, "unknown machine", "invalid_machine_filter"))
          : Promise.resolve(catalog),
      );
      sessions.initFromParams({ machine: "missing" });
      await sessions.loadMachines();
      await sessions.loadMachines();
      expect(sessions.machines).toEqual(["id-a", "id-b"]);
      expect(api.getMachines.mock.calls.filter(([p]) => p.machine)).toHaveLength(1);
      api.getProjects.mockResolvedValue({ projects: [] });
      api.getAgents.mockResolvedValue({ agents: [] });
      sessions.invalidateFilterCaches();
      await sessions.loadMachines();
      expect(api.getMachines.mock.calls.filter(([p]) => p.machine)).toHaveLength(2);
      sessions.toggleMachineFilter("id-b");
      expect(sessions.filters.machine).toBe("id-b");
      await vi.waitFor(() => expectSidebarIndexCalledWith({ machine: "id-b" }));
    });

    it("preserves a stale saved selector until the user clears it", async () => {
      localStorage.setItem(
        "session-filters",
        JSON.stringify({ version: 2, machine: "id-a,id-gone" }),
      );
      sessions = createSessionsStore();
      api.getMachines.mockImplementation((params) =>
        params.machine
          ? Promise.reject(
              new ApiError(400, "unknown machine; known machines: id-a", "invalid_machine_filter"),
            )
          : Promise.resolve(catalog),
      );
      sessions.restoreSavedFilters();
      await sessions.loadMachines();
      expect(sessions.filters.machine).toBe("id-a,id-gone");
      expect(JSON.parse(localStorage.getItem("session-filters")!).machine).toBe("id-a,id-gone");
      sessions.setMachineFilter("id-a,id-gone");
      expect(sessions.filters.machine).toBe("");
    });

    it("ignores resolution of a URL selector after the selection changes", async () => {
      let finish!: (value: { machines: string[]; resolved_machines: string[] }) => void;
      api.getMachines.mockImplementation((params) =>
        params.machine
          ? new Promise((resolve) => {
              finish = resolve;
            })
          : Promise.resolve(catalog),
      );
      sessions.initFromParams({ machine: "Workstation" });
      const loading = sessions.loadMachines();
      await vi.waitFor(() => expect(finish).toBeDefined());
      sessions.setMachineFilter("id-b");
      finish({ machines: ["id-a"], resolved_machines: ["id-a"] });
      await loading;
      expect(sessions.filters.machine).toBe("id-b");
    });
  });

  it("clears paginated rows when the machine filter is rejected", async () => {
    sessions.initFromParams({ machine: "Shared" });
    api.getSidebarSessionIndex.mockResolvedValueOnce({
      sessions: [makeSkinnyRow({ id: "current" })],
      total: 2,
      next_cursor: "page-2",
    });
    await sessions.load();
    expect(sessions.sessions).toHaveLength(1);
    api.getSidebarSessionIndex.mockImplementationOnce((params) => {
      expect(params.machine).toBe("Shared");
      return Promise.reject(new ApiError(400, "ambiguous machine", "invalid_machine_filter"));
    });
    await sessions.loadMore();
    expect(sessions.sessions).toEqual([]);
    expect(sessions.nextCursor).toBeNull();
    expect(sessions.total).toBe(0);
    expect(sessions.sidebarLoadError).toBe("ambiguous machine");
  });

  it("discards stored and pending titles when pagination rejects the machine filter", async () => {
    const rows = [makeSkinnyRow({ id: "stored" }), makeSkinnyRow({ id: "pending" })];
    api.getSidebarSessionIndex.mockResolvedValueOnce({
      sessions: rows,
      total: 3,
      next_cursor: "page-2",
    });
    await sessions.load();
    const pending = Promise.withResolvers<Session>();
    api.getSession
      .mockResolvedValueOnce(makeSession({ id: "stored", first_message: "Old stored title" }))
      .mockReturnValueOnce(pending.promise);
    await sessions.hydrateVisibleSessions(["stored"]);
    const hydration = sessions.hydrateVisibleSessions(["pending"]);
    api.getSidebarSessionIndex.mockRejectedValueOnce(
      new ApiError(400, "ambiguous machine", "invalid_machine_filter"),
    );
    await sessions.loadMore();
    pending.resolve(makeSession({ id: "pending", first_message: "Old pending title" }));
    await hydration;

    mockSidebarIndex(rows);
    await sessions.load();
    api.getSession
      .mockResolvedValueOnce(makeSession({ id: "stored", first_message: "Fresh stored title" }))
      .mockResolvedValueOnce(makeSession({ id: "pending", first_message: "Fresh pending title" }));
    await sessions.navigateToSession("stored");
    expect(sessions.activeSession?.first_message).toBe("Fresh stored title");
    await sessions.navigateToSession("pending");
    expect(sessions.activeSession?.first_message).toBe("Fresh pending title");
  });

  describe("loadProjects dedup", () => {
    beforeEach(() => {
      mockGetProjects();
    });

    it("should only call API once across multiple loadProjects", async () => {
      await sessions.loadProjects();
      await sessions.loadProjects();
      await sessions.loadProjects();

      expect(api.getProjects).toHaveBeenCalledTimes(1);
    });

    it("should not fire concurrent requests", async () => {
      const p1 = sessions.loadProjects();
      const p2 = sessions.loadProjects();
      await Promise.all([p1, p2]);

      expect(api.getProjects).toHaveBeenCalledTimes(1);
    });

    it("should let concurrent callers await the same result", async () => {
      const p1 = sessions.loadProjects();
      const p2 = sessions.loadProjects();
      await Promise.all([p1, p2]);

      expect(sessions.projects).toHaveLength(1);
      expect(sessions.projects[0]!.name).toBe("proj");
    });

    it("should resolve without throwing when API rejects", async () => {
      vi.mocked(api.getProjects).mockRejectedValueOnce(new Error("network"));

      await expect(sessions.loadProjects()).resolves.toBeUndefined();
      // Projects stay at default (empty).
      expect(sessions.projects).toHaveLength(0);
    });

    it("should allow retry after a failed load", async () => {
      vi.mocked(api.getProjects).mockRejectedValueOnce(new Error("network"));
      await sessions.loadProjects();

      // Second attempt should succeed.
      mockGetProjects();
      await sessions.loadProjects();
      expect(sessions.projects).toHaveLength(1);
    });
  });

  describe("non-throwing background loads", () => {
    it("load preserves previous sessions on failure", async () => {
      const existing = [makeSession({ id: "s1" })];
      sessions.sessions = existing;
      sessions.total = 1;

      vi.mocked(api.getSidebarSessionIndex).mockRejectedValueOnce(new Error("network"));
      await sessions.load();

      expect(sessions.loading).toBe(false);
      expect(sessions.sessions).toHaveLength(1);
      expect(sessions.sessions[0]!.id).toBe("s1");
      expect(sessions.total).toBe(1);

      mockSidebarIndex([makeSkinnyRow({ id: "row" })]);
      await sessions.load();
      const failedIndex = Promise.withResolvers<never>();
      api.getSidebarSessionIndex.mockReturnValueOnce(failedIndex.promise);
      const reload = sessions.load();
      api.getSession.mockResolvedValue(makeSession({ id: "row", first_message: "Loaded title" }));
      await sessions.hydrateVisibleSessions(["row"]);
      failedIndex.reject(new Error("network error"));
      await reload;
      await sessions.navigateToSession("row");
      expect(sessions.activeSession?.first_message).toBe("Loaded title");
    });

    it("initFromParams + load preserves sessions on failure", async () => {
      const existing = [makeSession({ id: "s1" })];
      sessions.sessions = existing;
      sessions.total = 1;

      vi.mocked(api.getSidebarSessionIndex).mockRejectedValueOnce(new Error("network"));
      sessions.initFromParams({ project: "other" });
      await sessions.load();

      expect(sessions.loading).toBe(false);
      expect(sessions.sessions).toHaveLength(1);
      expect(sessions.sessions[0]!.id).toBe("s1");
      expect(sessions.total).toBe(1);
    });

    it("filter change preserves sessions on failure", async () => {
      const existing = [makeSession({ id: "s1" })];
      sessions.sessions = existing;
      sessions.total = 1;

      vi.mocked(api.getSidebarSessionIndex).mockRejectedValueOnce(new Error("network"));
      sessions.setAgentFilter("claude");
      await vi.waitFor(() => {
        expect(sessions.loading).toBe(false);
      });

      expect(sessions.sessions).toHaveLength(1);
      expect(sessions.sessions[0]!.id).toBe("s1");
      expect(sessions.total).toBe(1);
    });

    it("loadAgents resolves when API rejects", async () => {
      vi.mocked(api.getAgents).mockRejectedValueOnce(new Error("network"));
      await expect(sessions.loadAgents()).resolves.toBeUndefined();
      expect(sessions.agents).toHaveLength(0);
    });
  });

  describe("invalidateFilterCaches version guard", () => {
    beforeEach(() => {
      // Both loadProjects and loadAgents fire inside
      // invalidateFilterCaches, so supply defaults for the
      // API the test isn't explicitly controlling.
      vi.mocked(api.getProjects).mockResolvedValue({
        projects: [],
      });
      vi.mocked(api.getAgents).mockResolvedValue({
        agents: [],
      });
    });

    it("discards stale projects response after invalidation", async () => {
      let resolveStale!: (v: { projects: { name: string; session_count: number }[] }) => void;
      const stalePromise = new Promise<{ projects: { name: string; session_count: number }[] }>(
        (r) => {
          resolveStale = r;
        },
      );
      vi.mocked(api.getProjects)
        .mockReturnValueOnce(stalePromise)
        .mockResolvedValueOnce({
          projects: [{ name: "fresh-proj", session_count: 5 }],
        });

      // Start first load (will hang on stalePromise).
      void sessions.loadProjects();

      // Invalidate before stale resolves — bumps version,
      // clears promise, and starts a fresh load.
      sessions.invalidateFilterCaches();

      // Now resolve the stale request.
      resolveStale({
        projects: [{ name: "stale-proj", session_count: 1 }],
      });
      await vi.waitFor(() => {
        expect(sessions.projects).toHaveLength(1);
      });

      // Fresh response should win.
      expect(sessions.projects[0]!.name).toBe("fresh-proj");
    });

    it("discards stale agents response after invalidation", async () => {
      type AgentsRes = { agents: { name: string; session_count: number }[] };
      let resolveStale!: (v: AgentsRes) => void;
      const stalePromise = new Promise<AgentsRes>((r) => {
        resolveStale = r;
      });
      vi.mocked(api.getAgents)
        .mockReturnValueOnce(stalePromise)
        .mockResolvedValueOnce({
          agents: [{ name: "fresh-agent", session_count: 3 }],
        });

      void sessions.loadAgents();
      sessions.invalidateFilterCaches();

      resolveStale({
        agents: [{ name: "stale-agent", session_count: 1 }],
      });
      await vi.waitFor(() => {
        expect(sessions.agents).toHaveLength(1);
      });

      expect(sessions.agents[0]!.name).toBe("fresh-agent");
    });
  });

  describe("bare UUID navigation", () => {
    const uuid = "123e4567-e89b-12d3-a456-426614174000";
    const canonical = `pi:${uuid}`;
    beforeEach(() => {
      router.navigateToSession(uuid);
      vi.mocked(api.getSession)
        .mockRejectedValueOnce(new ApiError(404, "missing"))
        .mockResolvedValue(makeSession({ id: canonical }));
      vi.mocked(SessionsService.getApiV1SessionIdsResolve).mockResolvedValue({ ids: [canonical] });
    });
    afterEach(() => {
      router.replace("sessions");
    });
    async function pendingLookup() {
      const { promise, resolve } = Promise.withResolvers<{ ids: string[] }>();
      vi.mocked(SessionsService.getApiV1SessionIdsResolve).mockReturnValue(promise);
      const navigation = sessions.navigateToSession(uuid);
      await vi.waitFor(() =>
        expect(SessionsService.getApiV1SessionIdsResolve).toHaveBeenCalledOnce(),
      );
      return async () => {
        const currentSessionId = router.sessionId;
        resolve({ ids: [canonical] });
        await navigation;
        expect(router.sessionId).toBe(currentSessionId);
      };
    }
    it.each([
      { name: "bare UUID", input: uuid },
      { name: "delegated T3 thread", input: "thread:delegated-task:command%3Amcp%3Aabc" },
    ])("resolves a missing $name and hands the canonical ID to the router", async ({ input }) => {
      router.navigateToSession(input);
      await sessions.navigateToSession(input);
      expect(SessionsService.getApiV1SessionIdsResolve).toHaveBeenCalledExactlyOnceWith(
        { partial: input, raw_suffix: true, limit: 2 },
        { signal: expect.any(AbortSignal) },
      );
      expect(sessions.activeSessionId).toBe(canonical);
      expect(sessions.activeSession?.id).toBe(canonical);
      expect(sessions.activeSessionNotFound).toBe(false);
      expect(router.sessionId).toBe(canonical);
    });
    it.each([
      { name: "ambiguous", ids: [canonical, `box~${canonical}`] },
      { name: "hosted-branch ambiguous", ids: [`pi:${uuid}~${"a".repeat(64)}`, `omp:${uuid}`] },
      { name: "failed", ids: null },
    ])("keeps a $name lookup missing", async ({ ids }) => {
      const lookup = vi.mocked(SessionsService.getApiV1SessionIdsResolve);
      if (ids) lookup.mockResolvedValue({ ids });
      else lookup.mockRejectedValue(new Error("offline"));
      await sessions.navigateToSession(uuid);
      expect(sessions.activeSessionId).toBe(uuid);
      expect(sessions.activeSessionNotFound).toBe(true);
      expect(router.sessionId).toBe(uuid);
    });
    it("keeps a missing plain ID missing without a raw lookup", async () => {
      router.navigateToSession("missing");
      await sessions.navigateToSession("missing");
      expect(SessionsService.getApiV1SessionIdsResolve).not.toHaveBeenCalled();
      expect(sessions.activeSessionId).toBe("missing");
      expect(sessions.activeSessionNotFound).toBe(true);
      expect(router.sessionId).toBe("missing");
    });
    it("does not resolve an exact Claude UUID hit", async () => {
      vi.mocked(api.getSession)
        .mockReset()
        .mockResolvedValue(makeSession({ id: uuid }));
      await sessions.navigateToSession(uuid);
      expect(sessions.activeSession?.id).toBe(uuid);
      expect(SessionsService.getApiV1SessionIdsResolve).not.toHaveBeenCalled();
    });
    it("does not restore a session after a machine filter change", async () => {
      const finish = await pendingLookup();
      sessions.setMachineFilter("local");
      await finish();
      expect(sessions.activeSessionId).toBeNull();
      expect(api.getSession).toHaveBeenCalledTimes(1);
    });
    it("does not pull the router back from usage after lookup", async () => {
      const finish = await pendingLookup();
      router.navigate("usage");
      await finish();
      expect(router.sessionId).toBeNull();
    });
    it("an aborted metadata 404 cannot poison a revisit", async () => {
      const { promise, reject } = Promise.withResolvers<Session>();
      vi.mocked(api.getSession).mockReset().mockReturnValueOnce(promise);
      const navigation = sessions.navigateToSession(uuid);
      sessions.deselectSession();
      sessions.selectSession(uuid);
      reject(new ApiError(404, "missing"));
      await navigation;
      expect(sessions.activeSessionNotFound).toBe(false);
      expect(sessions.activeSessionId).toBe(uuid);
    });
  });

  describe("navigateToSession", () => {
    it("sets activeSessionId synchronously before fetching", async () => {
      let resolveGet!: (s: Session) => void;
      const getPromise = new Promise<Session>((r) => {
        resolveGet = r;
      });
      vi.mocked(api.getSession).mockReturnValue(getPromise);
      mockSidebarPage();

      const promise = sessions.navigateToSession("new-id");

      // activeSessionId must be set before the await resolves
      expect(sessions.activeSessionId).toBe("new-id");
      expect(sessions.sessions).toHaveLength(0);

      resolveGet(makeSession({ id: "new-id" }));
      await promise;

      expect(sessions.sessions).toHaveLength(1);
      expect(sessions.sessions[0]!.id).toBe("new-id");
    });

    it("skips fetch for already-loaded session", async () => {
      mockSidebarPage();
      sessions.sessions = [makeSession({ id: "existing" })];

      await sessions.navigateToSession("existing");

      expect(sessions.activeSessionId).toBe("existing");
      expect(api.getSession).not.toHaveBeenCalled();
    });

    it("flags not-found when the metadata fetch 404s", async () => {
      mockSidebarPage();
      vi.mocked(api.getSession).mockRejectedValue(new ApiError(404, "session not found"));

      await sessions.navigateToSession("missing");

      expect(sessions.activeSessionId).toBe("missing");
      expect(sessions.activeSessionNotFound).toBe(true);
    });

    it("does not flag not-found for non-404 failures", async () => {
      mockSidebarPage();
      vi.mocked(api.getSession).mockRejectedValue(new ApiError(500, "boom"));

      await sessions.navigateToSession("missing");

      expect(sessions.activeSessionNotFound).toBe(false);
    });

    it("clears the not-found flag when the selection changes", async () => {
      mockSidebarPage();
      vi.mocked(api.getSession).mockRejectedValue(new ApiError(404, "session not found"));
      await sessions.navigateToSession("missing");
      expect(sessions.activeSessionNotFound).toBe(true);

      sessions.sessions = [makeSession({ id: "other" })];
      sessions.selectSession("other");

      expect(sessions.activeSessionNotFound).toBe(false);
    });

    it("retryActiveSession refetches and clears the flag on success", async () => {
      mockSidebarPage();
      vi.mocked(api.getSession).mockRejectedValueOnce(new ApiError(404, "session not found"));
      await sessions.navigateToSession("late");
      expect(sessions.activeSessionNotFound).toBe(true);

      const loadVersion = sessions.activeSessionLoadVersion;
      vi.mocked(api.getSession).mockResolvedValue(makeSession({ id: "late" }));
      await sessions.retryActiveSession();

      expect(sessions.activeSessionId).toBe("late");
      expect(sessions.activeSessionNotFound).toBe(false);
      expect(sessions.sessions.some((s) => s.id === "late")).toBe(true);
      expect(sessions.activeSessionLoadVersion).toBe(loadVersion + 1);
    });

    it("retryActiveSession keeps the flag while the session is still missing", async () => {
      mockSidebarPage();
      vi.mocked(api.getSession).mockRejectedValue(new ApiError(404, "session not found"));
      await sessions.navigateToSession("missing");
      expect(sessions.activeSessionNotFound).toBe(true);

      const loadVersion = sessions.activeSessionLoadVersion;
      await sessions.retryActiveSession();

      expect(sessions.activeSessionId).toBe("missing");
      expect(sessions.activeSessionNotFound).toBe(true);
      expect(sessions.activeSessionLoadVersion).toBe(loadVersion);
    });

    it("retryActiveSession keeps the flag when the retry fails without a 404", async () => {
      sessions.sessions = [makeSession({ id: "gone" })];
      sessions.selectSession("gone");
      sessions.activeSessionNotFound = true;
      vi.mocked(api.getSession).mockRejectedValue(new ApiError(500, "boom"));

      await sessions.retryActiveSession();

      expect(sessions.activeSessionNotFound).toBe(true);
    });

    it("retryActiveSession verifies a hydrated row and recovers", async () => {
      sessions.sessions = [makeSession({ id: "gone", first_message: "cached" })];
      sessions.selectSession("gone");
      sessions.activeSessionNotFound = true;
      const loadVersion = sessions.activeSessionLoadVersion;
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({ id: "gone", first_message: "restored" }),
      );

      await sessions.retryActiveSession();

      expect(sessions.activeSessionNotFound).toBe(false);
      expect(sessions.activeSessionLoadVersion).toBe(loadVersion + 1);
      expect(sessions.view(sessions.sessions[0]!).first_message).toBe("restored");
    });

    it("retryActiveSession rehydrates an index-only row and recovers", async () => {
      sessions.sessions = [
        makeSession({
          id: "late",
          first_message: null,
          is_index_only: true,
        }),
      ];
      vi.mocked(api.getSession).mockRejectedValueOnce(new ApiError(404, "session not found"));
      await sessions.navigateToSession("late");
      expect(sessions.activeSessionNotFound).toBe(true);

      const loadVersion = sessions.activeSessionLoadVersion;
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({ id: "late", first_message: "synced" }),
      );
      await sessions.retryActiveSession();

      expect(sessions.activeSessionNotFound).toBe(false);
      expect(sessions.activeSessionLoadVersion).toBe(loadVersion + 1);
      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(false);
    });

    it("does not bump the load version on a first successful load", async () => {
      mockSidebarPage();
      const loadVersion = sessions.activeSessionLoadVersion;
      vi.mocked(api.getSession).mockResolvedValue(makeSession({ id: "fresh" }));

      await sessions.navigateToSession("fresh");

      expect(sessions.activeSessionNotFound).toBe(false);
      expect(sessions.activeSessionLoadVersion).toBe(loadVersion);
    });

    it("ignores a stale hydration 404 after the sidebar index moved on", async () => {
      sessions.sessions = [
        makeSession({
          id: "stale",
          first_message: null,
          is_index_only: true,
        }),
      ];
      let rejectGet!: (err: unknown) => void;
      vi.mocked(api.getSession).mockReturnValue(
        new Promise((_resolve, reject) => {
          rejectGet = reject;
        }),
      );

      const promise = sessions.navigateToSession("stale");
      sessions.sidebarIndexVersion += 1;
      rejectGet(new ApiError(404, "session not found"));
      await promise;

      expect(sessions.activeSessionNotFound).toBe(false);
    });

    it("flags not-found when index-only hydration 404s", async () => {
      sessions.sessions = [
        makeSession({
          id: "stale",
          first_message: null,
          is_index_only: true,
        }),
      ];
      vi.mocked(api.getSession).mockRejectedValue(new ApiError(404, "session not found"));

      await sessions.navigateToSession("stale");

      expect(sessions.activeSessionId).toBe("stale");
      expect(sessions.activeSessionNotFound).toBe(true);
      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(true);
    });

    it("does not flag not-found when index-only hydration fails without a 404", async () => {
      sessions.sessions = [
        makeSession({
          id: "stale",
          first_message: null,
          is_index_only: true,
        }),
      ];
      vi.mocked(api.getSession).mockRejectedValue(new ApiError(500, "boom"));

      await sessions.navigateToSession("stale");

      expect(sessions.activeSessionNotFound).toBe(false);
    });

    it("does not flag not-found when hydration 404s for an inactive row", async () => {
      sessions.sessions = [
        makeSession({ id: "active" }),
        makeSession({
          id: "stale",
          first_message: null,
          is_index_only: true,
        }),
      ];
      sessions.selectSession("active");
      vi.mocked(api.getSession).mockRejectedValue(new ApiError(404, "session not found"));

      await sessions.hydrateVisibleSessions(["stale"]);

      expect(sessions.activeSessionNotFound).toBe(false);
    });

    it("hydrates an already-loaded index-only session", async () => {
      sessions.sessions = [
        makeSession({
          id: "existing",
          first_message: null,
          is_index_only: true,
        }),
      ];
      vi.mocked(api.getSession).mockResolvedValue(
        makeSession({
          id: "existing",
          first_message: "hydrated navigation",
        }),
      );

      await sessions.navigateToSession("existing");

      expect(api.getSession).toHaveBeenCalledWith("existing");
      expect(sessions.activeSessionId).toBe("existing");
      expect(sessions.view(sessions.sessions[0]!).first_message).toBe("hydrated navigation");
      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(false);
    });

    it("merges a navigation fetch if the index row arrives while fetching", async () => {
      let resolveGet!: (s: Session) => void;
      vi.mocked(api.getSession).mockReturnValue(
        new Promise<Session>((resolve) => {
          resolveGet = resolve;
        }),
      );

      const promise = sessions.navigateToSession("racy");
      sessions.sessions = [
        makeSession({
          id: "racy",
          first_message: null,
          is_index_only: true,
        }),
      ];
      resolveGet(
        makeSession({
          id: "racy",
          first_message: "fetched during navigation",
          message_count: 7,
          parent_session_id: "parent",
        }),
      );
      await promise;

      expect(sessions.sessions).toHaveLength(1);
      expect(sessions.view(sessions.sessions[0]!).first_message).toBe("fetched during navigation");
      expect(sessions.view(sessions.sessions[0]!).is_index_only).toBe(false);
      expect(sessions.activeSession?.first_message).toBe("fetched during navigation");
      expect(sessions.activeSession?.message_count).toBe(7);
      expect(sessions.sessions[0]?.parent_session_id).toBe("parent");
    });
  });

  describe("route cancellation", () => {
    it("aborts pagination and treats cancellation as normal completion", async () => {
      vi.mocked(SessionsService.getApiV1SessionsSidebarIndex).mockImplementation(
        (params, options) =>
          rejectGeneratedRequestOnAbort(
            () => api.getSidebarSessionIndex(params),
            options?.signal ?? undefined,
          ) as ReturnType<typeof SessionsService.getApiV1SessionsSidebarIndex>,
      );
      vi.mocked(api.getSidebarSessionIndex).mockReturnValue(new Promise(() => {}));
      sessions.nextCursor = "next";

      const load = sessions.loadMore();
      await Promise.resolve();
      sessions.cancelRouteReads();

      expect(
        vi
          .mocked(SessionsService.getApiV1SessionsSidebarIndex)
          .mock.calls.map((call) => call[1]?.signal),
      ).toHaveLength(1);
      expect(
        vi.mocked(SessionsService.getApiV1SessionsSidebarIndex).mock.calls[0]?.[1]?.signal?.aborted,
      ).toBe(true);
      await expect(load).resolves.toBeUndefined();
    });

    it("keeps a replacement signal-detail request registered", async () => {
      vi.mocked(SessionsService.getApiV1SessionsById).mockImplementation(
        ({ id }, options) =>
          rejectGeneratedRequestOnAbort(
            () => api.getSession(id),
            options?.signal ?? undefined,
          ) as ReturnType<typeof SessionsService.getApiV1SessionsById>,
      );
      vi.mocked(api.getSession).mockReturnValue(new Promise(() => {}));

      const obsolete = sessions.fetchSignalDetail("detail");
      await Promise.resolve();
      sessions.cancelRouteReads();
      void sessions.fetchSignalDetail("detail");
      await obsolete;

      void sessions.fetchSignalDetail("detail");
      await Promise.resolve();

      expect(api.getSession).toHaveBeenCalledTimes(2);
    });
  });
});

function makeSession(overrides: Partial<Session> & { id: string }): Session {
  return {
    compaction_count: 0,
    consecutive_failure_max: 0,
    edit_churn_count: 0,
    ended_with_role: "",
    final_failure_streak: 0,
    has_peak_context_tokens: false,
    has_total_output_tokens: false,
    mid_task_compaction_count: 0,
    outcome: "",
    outcome_confidence: "",
    secret_leak_count: 0,
    tool_failure_signal_count: 0,
    tool_retry_count: 0,
    project: "proj",
    machine: "local",
    agent: "claude",
    first_message: null,
    started_at: null,
    ended_at: null,
    message_count: 1,
    user_message_count: 1,
    total_output_tokens: 0,
    peak_context_tokens: 0,
    is_automated: false,
    created_at: "2024-01-01T00:00:00Z",
    ...overrides,
  };
}

it("ties equal activity instants regardless of trailing zeros", () => {
  expect(recencyKey({ ended_at: "2026-06-01T12:00:00.310Z" })).toBe(
    recencyKey({ ended_at: "2026-06-01T12:00:00.31Z" }),
  );
});

describe("buildSessionGroups", () => {
  it("orders groups within a millisecond", () => {
    const early = makeSession({ id: "early", ended_at: "2026-06-01T12:00:00.1231Z" });
    const late = makeSession({ id: "late", ended_at: "2026-06-01T12:00:00.1234Z" });
    const groups = buildSessionGroups([early, late]);
    expect(orderSessionGroups(groups, "44")[0]!.primarySessionId).toBe("late");
  });

  it("orders variable-width fractions by instant within and across groups", () => {
    const early = makeSession({
      id: "early",
      started_at: "2026-06-01T11:59:00.31Z",
      ended_at: "2026-06-01T12:00:00.31Z",
    });
    const late = makeSession({
      id: "late",
      started_at: "2026-06-01T11:59:00.319Z",
      ended_at: "2026-06-01T12:00:00.319Z",
    });
    const groups = buildSessionGroups([early, late]);
    expect(orderSessionGroups(groups, "44")[0]!.primarySessionId).toBe("late");
    const [chain] = buildSessionGroups([early, { ...late, parent_session_id: early.id }]);
    expect(chain!.primarySessionId).toBe("late");
  });

  it("sidebar index rows preserve status-tier order", () => {
    const isoAgo = (ms: number) => new Date(Date.now() - ms).toISOString();
    const rows = [
      makeSkinnyRow({
        id: "unclean",
        ended_at: isoAgo(2 * 60 * 60 * 1000),
        termination_status: "tool_call_pending",
      }),
      makeSkinnyRow({
        id: "quiet",
        ended_at: isoAgo(30 * 60 * 1000),
        termination_status: "clean",
      }),
      makeSkinnyRow({
        id: "stale",
        ended_at: isoAgo(30 * 60 * 1000),
        termination_status: "truncated",
      }),
      makeSkinnyRow({
        id: "idle",
        ended_at: isoAgo(5 * 60 * 1000),
      }),
      makeSkinnyRow({
        id: "waiting",
        ended_at: isoAgo(5 * 60 * 1000),
        termination_status: "awaiting_user",
      }),
      makeSkinnyRow({
        id: "working",
        ended_at: isoAgo(30 * 1000),
      }),
    ];

    const groups = buildSessionGroups(rows as any);

    expect(groups.map((g) => g.primarySessionId)).toEqual([
      "working",
      "waiting",
      "idle",
      "stale",
      "quiet",
      "unclean",
    ]);
  });

  it("sidebar index freshness rollup uses every skinny group member", () => {
    const rows = [
      makeSkinnyRow({
        id: "rolled-root",
        ended_at: "2024-01-01T00:00:00Z",
      }),
      makeSkinnyRow({
        id: "plain",
        ended_at: "2024-01-02T00:00:00Z",
      }),
      makeSkinnyRow({
        id: "rolled-child",
        parent_session_id: "rolled-root",
        relationship_type: "subagent",
        ended_at: "2024-01-03T00:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(rows as any);

    expect(groups.map((g) => g.key)).toEqual(["rolled-root", "plain"]);
  });

  it("sidebar index orphan teammate adoption uses is_teammate", () => {
    const rows = [
      makeSkinnyRow({
        id: "main",
        project: "proj",
        started_at: "2024-01-01T00:00:00Z",
      }),
      makeSkinnyRow({
        id: "teammate",
        project: "proj",
        is_teammate: true,
        started_at: "2024-01-01T00:01:00Z",
      }),
    ];

    const groups = buildSessionGroups(rows as any);

    expect(groups).toHaveLength(1);
    expect(groups[0]!.sessions.map((s) => s.id)).toContain("teammate");
  });

  it("includes a shared hosted child under both proven parent variants", () => {
    const rows = [
      makeSession({ id: "parent-a", project: "proj" }),
      makeSession({ id: "parent-b", project: "proj" }),
      {
        ...makeSession({ id: "shared-child", project: "proj" }),
        parent_session_ids: ["parent-a", "parent-b"],
        relationship_type: "subagent",
      },
    ];
    const groups = buildSessionGroups(rows);
    expect(
      groups.map((group) => ({ key: group.key, ids: group.sessions.map((session) => session.id) })),
    ).toEqual([
      { key: "parent-a", ids: ["parent-a", "shared-child"] },
      { key: "parent-b", ids: ["parent-b", "shared-child"] },
    ]);
  });

  it("groups two-session chain", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-01T00:00:00Z",
        ended_at: "2024-01-01T01:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: "2024-01-01T02:00:00Z",
        ended_at: "2024-01-01T03:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups).toHaveLength(1);
    expect(groups[0]!.sessions).toHaveLength(2);
  });

  it("keeps sessions without parent ungrouped", () => {
    const sessions = [
      makeSession({ id: "s1", project: "proj" }),
      makeSession({ id: "s2", project: "proj" }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups).toHaveLength(2);
    expect(groups[0]!.sessions).toHaveLength(1);
    expect(groups[1]!.sessions).toHaveLength(1);
  });

  it("missing middle link creates separate groups", () => {
    // Chain: s1 -> s2 -> s3, but s2 is not in the loaded set
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-01T00:00:00Z",
      }),
      makeSession({
        id: "s3",
        project: "proj",
        parent_session_id: "s2",
        started_at: "2024-01-03T00:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    // s3 can't walk to s1 because s2 is missing
    expect(groups).toHaveLength(2);
  });

  it("three-session chain groups correctly", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-01T00:00:00Z",
        ended_at: "2024-01-01T01:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: "2024-01-01T02:00:00Z",
        ended_at: "2024-01-01T03:00:00Z",
      }),
      makeSession({
        id: "s3",
        project: "proj",
        parent_session_id: "s2",
        started_at: "2024-01-01T04:00:00Z",
        ended_at: "2024-01-01T05:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups).toHaveLength(1);
    expect(groups[0]!.sessions).toHaveLength(3);
    // Sorted by started_at asc
    expect(groups[0]!.sessions[0]!.id).toBe("s1");
    expect(groups[0]!.sessions[1]!.id).toBe("s2");
    expect(groups[0]!.sessions[2]!.id).toBe("s3");
  });

  it("computes correct group metadata", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        message_count: 10,
        first_message: "first session msg",
        started_at: "2024-01-01T00:00:00Z",
        ended_at: "2024-01-01T01:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        message_count: 5,
        first_message: "second session msg",
        started_at: "2024-01-01T02:00:00Z",
        ended_at: "2024-01-01T04:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups).toHaveLength(1);

    const g = groups[0]!;
    expect(g.totalMessages).toBe(15);
    expect(g.startedAt).toBe("2024-01-01T00:00:00Z");
    expect(g.endedAt).toBe("2024-01-01T04:00:00Z");
    expect(g.primarySessionId).toBe("s2");
  });

  it("selects primary by ended_at not started_at", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-01T00:00:00Z",
        ended_at: "2024-01-01T05:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: "2024-01-02T00:00:00Z",
        ended_at: "2024-01-02T01:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups[0]!.primarySessionId).toBe("s2");
  });

  it("selects primary by ended_at when started_at later", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-02T00:00:00Z",
        ended_at: "2024-01-02T01:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: "2024-01-01T00:00:00Z",
        ended_at: "2024-01-03T00:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups[0]!.primarySessionId).toBe("s2");
  });

  it("null ended_at falls back to started_at for primary", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-01T00:00:00Z",
        ended_at: "2024-01-01T05:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: "2024-01-02T00:00:00Z",
        ended_at: null,
      }),
    ];

    const groups = buildSessionGroups(sessions);
    // s2 recencyKey = started_at "2024-01-02" > s1 ended_at "2024-01-01T05"
    expect(groups[0]!.primarySessionId).toBe("s2");
  });

  it("completed session wins over in-progress when ended_at later", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-01T00:00:00Z",
        ended_at: "2024-01-03T00:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: "2024-01-02T00:00:00Z",
        ended_at: null,
      }),
    ];

    const groups = buildSessionGroups(sessions);
    // s1 recencyKey = ended_at "2024-01-03" > s2 started_at "2024-01-02"
    expect(groups[0]!.primarySessionId).toBe("s1");
  });

  it("selects primary by created_at when both null", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: null,
        ended_at: null,
        created_at: "2024-01-01T00:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: null,
        ended_at: null,
        created_at: "2024-01-02T00:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups[0]!.primarySessionId).toBe("s2");
  });

  it("equal ended_at picks earliest started_at deterministically", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-02T00:00:00Z",
        ended_at: "2024-01-03T00:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: "2024-01-01T00:00:00Z",
        ended_at: "2024-01-03T00:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    // Both have same ended_at, so recencyKey ties;
    // after started_at asc sort, s2 is first -> kept as primary
    expect(groups[0]!.primarySessionId).toBe("s2");
  });

  it("sorts sessions within group by startedAt asc", () => {
    const sessions = [
      makeSession({
        id: "s2",
        project: "proj",
        parent_session_id: "s1",
        started_at: "2024-01-02T00:00:00Z",
      }),
      makeSession({
        id: "s1",
        project: "proj",
        started_at: "2024-01-01T00:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups[0]!.sessions[0]!.id).toBe("s1");
    expect(groups[0]!.sessions[1]!.id).toBe("s2");
  });

  it("handles empty sessions array", () => {
    const groups = buildSessionGroups([]);
    expect(groups).toHaveLength(0);
  });

  it("mixes grouped and ungrouped sessions", () => {
    const sessions = [
      makeSession({
        id: "s1",
        project: "proj",
        ended_at: "2024-01-03T00:00:00Z",
      }),
      makeSession({
        id: "s2",
        project: "proj",
        ended_at: "2024-01-02T00:00:00Z",
      }),
      makeSession({
        id: "s3",
        project: "proj",
        parent_session_id: "s1",
        ended_at: "2024-01-01T00:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups).toHaveLength(2);
    expect(groups[0]!.sessions).toHaveLength(2);
    expect(groups[1]!.sessions).toHaveLength(1);
  });

  it("aged awaiting_user falls through to quiet", () => {
    // The waiting bubble is meant for freshly-blocked sessions.
    // Once an awaiting_user session ages past the 10m active
    // window it must fall through to quiet, not stay on the
    // bubble forever.
    const old = new Date(Date.now() - 30 * 60 * 1000).toISOString();
    const fresh = new Date(Date.now() - 30 * 1000).toISOString();
    expect(
      getSessionStatus({
        ended_at: old,
        termination_status: "awaiting_user",
      } as Session),
    ).toBe("quiet");
    expect(
      getSessionStatus({
        ended_at: fresh,
        termination_status: "awaiting_user",
      } as Session),
    ).toBe("waiting");
  });

  it("status-tier sort puts unclean below quiet", () => {
    // All four sessions are >1h idle so the time-based tier is
    // either quiet (clean/null) or unclean (flagged). Within a
    // tier, freshness wins. Order should be:
    //   quiet-newer → quiet-older → unclean-newer → unclean-older
    // i.e. unclean sinks to the very bottom regardless of
    // recency relative to quiet rows.
    const sessions = [
      makeSession({
        id: "unclean-newer",
        project: "u-new",
        ended_at: "2024-01-04T00:00:00Z",
        termination_status: "tool_call_pending",
      }),
      makeSession({
        id: "quiet-older",
        project: "q-old",
        ended_at: "2024-01-01T00:00:00Z",
      }),
      makeSession({
        id: "unclean-older",
        project: "u-old",
        ended_at: "2024-01-02T00:00:00Z",
        termination_status: "truncated",
      }),
      makeSession({
        id: "quiet-newer",
        project: "q-new",
        ended_at: "2024-01-03T00:00:00Z",
      }),
    ];

    const groups = buildSessionGroups(sessions);
    expect(groups.map((g) => g.sessions[0]!.id)).toEqual([
      "quiet-newer",
      "quiet-older",
      "unclean-newer",
      "unclean-older",
    ]);
  });
});

describe("SessionsStore live refresh", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    storageData.clear();
    mockSidebarPage();
    mockSidebarIndex();
    mockGetProjects();
  });

  it.each(["messages", "sync"])(
    "%s events invalidate hydrated detail before the index reload",
    async (scope) => {
      const { events } = await import("./events.svelte.js");
      let registered: ((e: { scope: string }) => void) | null = null;
      const spy = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
        registered = fn as (e: { scope: string }) => void;
        return () => {};
      });

      mockSidebarIndex([makeSkinnyRow({ id: "row" })]);
      const sessions = createSessionsStore();
      const detach = sessions.attachSidebar();
      await sessions.load();
      vi.mocked(api.getSession)
        .mockResolvedValueOnce(
          makeSession({
            id: "row",
            first_message: "first hydrate",
          }),
        )
        .mockResolvedValueOnce(
          makeSession({
            id: "row",
            first_message: "second hydrate",
          }),
        );
      await sessions.hydrateVisibleSessions(["row"]);

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      expect(api.getSession).toHaveBeenCalledTimes(1);
      expect(spy).toHaveBeenCalled();
      expect(registered).not.toBeNull();

      registered!({ scope });
      await sessions.hydrateVisibleSessions(["row"]);

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      expect(api.getSession).toHaveBeenCalledTimes(2);
      expect(sessions.view(sessions.sessions[0]!).first_message).toBe("second hydrate");

      detach();
      spy.mockRestore();
    },
  );

  it("messages events refresh active child sessions", async () => {
    const { events } = await import("./events.svelte.js");
    let registered: ((e: { scope: string }) => void) | null = null;
    const spy = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
      registered = fn as (e: { scope: string }) => void;
      return () => {};
    });

    vi.mocked(SessionsService.getApiV1SessionsByIdChildren)
      .mockResolvedValueOnce([
        makeSession({
          id: "child",
          parent_session_id: "root",
          transcript_revision: "child-rev-1",
        }),
      ] as unknown as DbSession[])
      .mockResolvedValueOnce([
        makeSession({
          id: "child",
          parent_session_id: "root",
          transcript_revision: "child-rev-2",
        }),
      ] as unknown as DbSession[]);

    const sessions = createSessionsStore();
    const detach = sessions.attachSidebar();
    sessions.activeSessionId = "root";
    await sessions.loadChildSessions("root");
    expect(sessions.childSessions.get("child")?.transcript_revision).toBe("child-rev-1");
    expect(sessions.activeSessionUsageVersion).toBe(0);

    registered!({ scope: "messages" });

    await vi.waitFor(() => {
      expect(sessions.childSessions.get("child")?.transcript_revision).toBe("child-rev-2");
    });
    expect(SessionsService.getApiV1SessionsByIdChildren).toHaveBeenCalledTimes(2);
    expect(sessions.activeSessionUsageVersion).toBe(1);

    detach();
    spy.mockRestore();
  });

  it("sessions and sync events coalesce to one debounced index reload", async () => {
    vi.useFakeTimers();
    const { events } = await import("./events.svelte.js");
    let registered!: (e: { scope: string }) => void;
    const spy = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
      registered = fn as (e: { scope: string }) => void;
      return () => {};
    });
    const sessions = createSessionsStore();
    const detach = sessions.attachSidebar();
    try {
      mockSidebarIndex([makeSkinnyRow({ id: "row" })]);
      await sessions.load();
      vi.mocked(api.getSidebarSessionIndex).mockImplementation(async () => {
        const fresh = api.getSidebarSessionIndex.mock.calls.length === 3;
        await new Promise((resolve) => setTimeout(resolve, fresh ? 400 : 1200));
        return { sessions: [makeSkinnyRow({ id: "row", message_count: fresh ? 5 : 2 })], total: 1 };
      });
      registered({ scope: "sessions" });
      registered({ scope: "sync" });
      await vi.advanceTimersByTimeAsync(299);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(1);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
      for (let i = 0; i < 3; i++) {
        registered({ scope: "sessions" });
        await vi.advanceTimersByTimeAsync(400);
      }
      expect(sessions.sessions[0]!.message_count).toBe(2);
      await vi.advanceTimersByTimeAsync(400);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(3);
      expect(sessions.sessions[0]!.message_count).toBe(5);
    } finally {
      detach();
      spy.mockRestore();
      vi.useRealTimers();
    }
  });

  // Two listed pages; `first` is what the server now returns for page 1.
  function mockTwoPages(...first: SkinnySessionRow[]) {
    api.getSidebarSessionIndex.mockImplementation(async ({ cursor }: { cursor?: string }) =>
      cursor
        ? { sessions: [makeSkinnyRow({ id: "older" })], total: 2, next_cursor: "page-3" }
        : { sessions: first, total: 2, next_cursor: "page-2" },
    );
  }

  async function loadTwoPages(sessions: ReturnType<typeof createSessionsStore>) {
    mockTwoPages(makeSkinnyRow({ id: "newer" }));
    await sessions.load();
    await sessions.loadMore();
    api.getSidebarSessionIndex.mockClear();
  }

  it("keeps every loaded page through a live refresh", async () => {
    vi.useFakeTimers();
    try {
      const sessions = createSessionsStore();
      sessions.filters.recentlyActive = true;
      await loadTwoPages(sessions);
      // active_since moves with the clock and must not count as a filter change.
      vi.advanceTimersByTime(60_000);
      mockTwoPages(
        makeSkinnyRow({ id: "newer", message_count: 5 }),
        makeSkinnyRow({ id: "child", parent_session_id: "newer", relationship_type: "subagent" }),
      );

      await sessions.load();

      expect(sessions.sessions.map((s) => s.id)).toEqual(["newer", "child", "older"]);
      expect(sessions.sessions[0]!.message_count).toBe(5);
      expect(sessions.nextCursor).toBe("page-3");
    } finally {
      vi.useRealTimers();
    }
  });

  it("counts a page still loading on live refresh, but not one that failed", async () => {
    vi.useFakeTimers();
    let receive!: (event: { scope: string }) => void;
    const spy = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
      receive = fn as (event: { scope: string }) => void;
      return () => {};
    });
    const sessions = createSessionsStore();
    const detach = sessions.attachSidebar();
    try {
      mockTwoPages(makeSkinnyRow({ id: "newer" }));
      await sessions.load();
      let answer!: (page: unknown) => void;
      api.getSidebarSessionIndex.mockImplementationOnce(
        () => new Promise((resolve) => (answer = resolve)),
      );
      const more = sessions.loadMore();
      receive({ scope: "sessions" });
      await vi.advanceTimersByTimeAsync(300);
      answer({ sessions: [makeSkinnyRow({ id: "older" })], total: 2, next_cursor: "page-3" });
      await more;

      expect(sessions.sessions.map((s) => s.id)).toEqual(["newer", "older"]);

      api.getSidebarSessionIndex.mockRejectedValueOnce(new Error("offline"));
      await sessions.loadMore();
      api.getSidebarSessionIndex.mockClear();
      receive({ scope: "sessions" });
      await vi.advanceTimersByTimeAsync(300);

      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
    } finally {
      detach();
      spy.mockRestore();
      vi.useRealTimers();
    }
  });

  it("starts again from page 1 after a filter change or a rejected filter", async () => {
    const sessions = createSessionsStore();
    await loadTwoPages(sessions);
    sessions.filters.agent = "codex";

    await sessions.load();

    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);

    await sessions.loadMore();
    sessions.filters.agent = "gemini";
    api.getSidebarSessionIndex.mockRejectedValueOnce(new ApiError(400, "bad filter"));
    await sessions.load();
    sessions.filters.agent = "codex";
    api.getSidebarSessionIndex.mockClear();

    await sessions.load();

    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
  });

  it("starts the reread over when a later cursor is rejected", async () => {
    const sessions = createSessionsStore();
    await loadTwoPages(sessions);
    api.getSidebarSessionIndex
      .mockResolvedValueOnce({
        sessions: [makeSkinnyRow({ id: "newer" })],
        total: 2,
        next_cursor: "page-2",
      })
      .mockRejectedValueOnce(new ApiError(400, "invalid cursor"));

    await sessions.load();

    // Page 1 and the rejected page 2, then both pages again.
    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(4);
    expect(sessions.sessions.map((s) => s.id)).toEqual(["newer", "older"]);
    expect(sessions.sidebarLoadError).toBeNull();
  });

  it("retries once when a later cursor stays rejected", async () => {
    const sessions = createSessionsStore();
    await loadTwoPages(sessions);
    let rejections = 0;
    api.getSidebarSessionIndex.mockImplementation(async (params) => {
      // Gives in eventually, so an endless retry fails the test instead of hanging it.
      if (params?.cursor && ++rejections < 10) throw new ApiError(400, "invalid cursor");
      return { sessions: [makeSkinnyRow({ id: "newer" })], total: 2, next_cursor: "page-2" };
    });

    await sessions.load();

    // Page 1 and the rejected page 2, then one retry.
    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(4);
    expect(sessions.sidebarLoadError).toBe("invalid cursor");
  });

  it.each(["sessions", "sync"])(
    "shows a session restored in another tab after a coalesced %s notification",
    async (scope) => {
      vi.useFakeTimers();
      const previousIds = starred.ids;
      const previousFilter = starred.filterOnly;
      let receive!: (event: { scope: string }) => void;
      const subscription = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
        receive = fn as (event: { scope: string }) => void;
        return () => {};
      });
      events.settleStartup();
      const store = createSessionsStore();
      const detach = store.attachSidebar();
      try {
        // This tab starts after the session was trashed, so both reads omit it.
        starred.filterOnly = true;
        api.getVisibleStars.mockResolvedValueOnce({ session_ids: [] });
        await starred.refresh();
        await store.load();
        expect(store.sessions).toEqual([]);
        expect(starred.isStarred("restored")).toBe(false);

        mockSidebarIndex([makeSkinnyRow({ id: "restored" })]);
        api.getVisibleStars.mockResolvedValueOnce({ session_ids: ["restored"] });
        receive({ scope });
        receive({ scope });
        receive({ scope: "messages" });
        await vi.advanceTimersByTimeAsync(299);
        expect(api.getVisibleStars).toHaveBeenCalledTimes(1);
        await vi.advanceTimersByTimeAsync(1);

        expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
        expect(api.getSidebarSessionIndex).toHaveBeenLastCalledWith(
          expect.objectContaining({ starred: true }),
        );
        expect(api.restoreSession).not.toHaveBeenCalled();
        expect(
          store.sessions.filter((row) => starred.isStarred(row.id)).map((row) => row.id),
        ).toEqual(["restored"]);
        expect(api.getVisibleStars).toHaveBeenCalledTimes(2);

        receive({ scope: "messages" });
        await vi.advanceTimersByTimeAsync(300);
        expect(api.getVisibleStars).toHaveBeenCalledTimes(2);
        receive({ scope });
        detach();
        await vi.advanceTimersByTimeAsync(300);
        expect(api.getVisibleStars).toHaveBeenCalledTimes(2);
      } finally {
        detach();
        subscription.mockRestore();
        api.getVisibleStars.mockReset().mockResolvedValue({ session_ids: [] });
        starred.ids = previousIds;
        starred.filterOnly = previousFilter;
        vi.useRealTimers();
      }
    },
  );

  it("does not let a sessions notification read through a pending optimistic unstar", async () => {
    vi.useFakeTimers();
    const previousIds = starred.ids;
    let receive!: (event: { scope: string }) => void;
    const subscription = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
      receive = fn as (event: { scope: string }) => void;
      return () => {};
    });
    const store = createSessionsStore();
    const detach = store.attachSidebar();
    let finishUnstar!: () => void;
    try {
      starred.ids = new Set(["locally-unstarred"]);
      api.unstarSession.mockReturnValueOnce(
        new Promise<void>((resolve) => {
          finishUnstar = resolve;
        }),
      );
      api.getVisibleStars.mockResolvedValueOnce({ session_ids: ["restored"] });
      starred.unstar("locally-unstarred");
      receive({ scope: "sessions" });
      await vi.advanceTimersByTimeAsync(300);
      expect(api.getVisibleStars).not.toHaveBeenCalled();
      expect(starred.isStarred("locally-unstarred")).toBe(false);

      finishUnstar();
      await vi.advanceTimersByTimeAsync(0);
      expect(api.getVisibleStars).toHaveBeenCalledTimes(1);
      expect(starred.isStarred("restored")).toBe(true);
      expect(starred.isStarred("locally-unstarred")).toBe(false);
    } finally {
      finishUnstar?.();
      await vi.advanceTimersByTimeAsync(0);
      detach();
      subscription.mockRestore();
      api.getVisibleStars.mockReset().mockResolvedValue({ session_ids: [] });
      api.unstarSession.mockReset().mockResolvedValue(undefined);
      starred.ids = previousIds;
      vi.useRealTimers();
    }
  });

  it("sessions events refresh active labels and ancestry", async () => {
    const { events } = await import("./events.svelte.js");
    let registered: ((e: { scope: string }) => void) | null = null;
    const spy = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
      registered = fn as (e: { scope: string }) => void;
      return () => {};
    });

    const sessions = createSessionsStore();
    const detach = sessions.attachSidebar();
    sessions.activeSessionId = "worker";
    sessions.sessions = [
      makeSession({
        id: "worker",
        labels: ["role=reviewer"],
        parent_session_id: "manager",
        parent_session_ids: ["manager"],
        relationship_type: "subagent",
      }),
    ];
    vi.mocked(api.getSession).mockResolvedValue(makeSession({ id: "worker", labels: [] }));
    expect(sessions.activeSession?.labels).toEqual(["role=reviewer"]);

    registered!({ scope: "sessions" });
    await vi.waitFor(() => {
      expect(sessions.activeSession?.labels).toEqual([]);
      expect(sessions.activeSession?.parent_session_id).toBeUndefined();
      expect(sessions.activeSession?.parent_session_ids).toBeUndefined();
      expect(sessions.activeSession?.relationship_type).toBeUndefined();
    });
    expect(SessionsService.getApiV1SessionsById).toHaveBeenCalledWith(
      { id: "worker" },
      expect.any(Object),
    );

    detach();
    spy.mockRestore();
  });

  it("sessions events replace cached project filter options", async () => {
    const { events } = await import("./events.svelte.js");
    let registered: ((e: { scope: string }) => void) | null = null;
    const spy = vi.spyOn(events, "subscribe").mockImplementation((fn) => {
      registered = fn as (e: { scope: string }) => void;
      return () => {};
    });

    vi.mocked(api.getProjects)
      .mockResolvedValueOnce({
        projects: [{ name: "old-project", session_count: 1 }],
      })
      .mockResolvedValueOnce({
        projects: [{ name: "new-project", session_count: 1 }],
      });
    const sessions = createSessionsStore();
    const detach = sessions.attachSidebar();
    await sessions.loadProjects();
    expect(sessions.projects).toEqual([{ name: "old-project", session_count: 1 }]);

    registered!({ scope: "sessions" });
    await vi.waitFor(() => {
      expect(sessions.projects).toEqual([{ name: "new-project", session_count: 1 }]);
    });
    expect(api.getProjects).toHaveBeenCalledTimes(2);

    detach();
    spy.mockRestore();
  });

  it("refetches on the safety-net interval after becoming visible", async () => {
    vi.useFakeTimers();
    const { events } = await import("./events.svelte.js");
    const subscription = vi.spyOn(events, "subscribe").mockReturnValue(() => {});
    const visibility = vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    const sessions = createSessionsStore();
    const detach = sessions.attachSidebar();
    try {
      await sessions.load();
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(15 * 60 * 1000);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
      visibility.mockReturnValue(false);
      await vi.advanceTimersByTimeAsync(5 * 60 * 1000);
      expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
    } finally {
      detach();
      visibility.mockRestore();
      subscription.mockRestore();
      vi.useRealTimers();
    }
  });

  it("refreshes active child sessions on the 5-minute safety-net interval", async () => {
    vi.useFakeTimers();
    const { events } = await import("./events.svelte.js");
    const spy = vi.spyOn(events, "subscribe").mockReturnValue(() => {});

    vi.mocked(SessionsService.getApiV1SessionsByIdChildren)
      .mockResolvedValueOnce([
        makeSession({
          id: "child",
          parent_session_id: "root",
          total_output_tokens: 1,
        }),
      ] as unknown as DbSession[])
      .mockResolvedValueOnce([
        makeSession({
          id: "child",
          parent_session_id: "root",
          total_output_tokens: 9,
        }),
      ] as unknown as DbSession[]);

    const sessions = createSessionsStore();
    const detach = sessions.attachSidebar();
    sessions.activeSessionId = "root";
    await sessions.load();
    await sessions.loadChildSessions("root");
    expect(sessions.childSessions.get("child")?.total_output_tokens).toBe(1);
    expect(sessions.activeSessionUsageVersion).toBe(0);

    await vi.advanceTimersByTimeAsync(5 * 60 * 1000);

    await vi.waitFor(() => {
      expect(sessions.childSessions.get("child")?.total_output_tokens).toBe(9);
    });
    expect(SessionsService.getApiV1SessionsByIdChildren).toHaveBeenCalledTimes(2);
    expect(sessions.activeSessionUsageVersion).toBe(1);

    detach();
    spy.mockRestore();
    vi.useRealTimers();
  });

  it("dispose() unsubscribes and clears the safety-net timer", async () => {
    vi.useFakeTimers();
    const { events } = await import("./events.svelte.js");
    const unsub = vi.fn();
    const spy = vi.spyOn(events, "subscribe").mockReturnValue(unsub);

    const sessions = createSessionsStore();
    sessions.attachSidebar();
    await sessions.load();
    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);

    sessions.dispose();
    expect(unsub).toHaveBeenCalledTimes(1);

    // After dispose the interval is cleared, so advancing well past
    // 5 minutes triggers no further fetches.
    await vi.advanceTimersByTimeAsync(10 * 60 * 1000);
    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);

    spy.mockRestore();
    vi.useRealTimers();
  });
});

it("keeps grouping on equal status ticks and reorders when a tier changes", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-01-01T12:00:00Z"));
  vi.resetModules();
  try {
    const { createSessionsStore: create } = await import("./sessions.svelte.js");
    const store = create();
    store.sessions = [
      makeSession({ id: "working", ended_at: "2026-01-01T11:59:50Z" }),
      makeSession({
        id: "waiting",
        ended_at: "2026-01-01T11:58:00Z",
        termination_status: "awaiting_user",
      }),
    ];
    const grouped = store.groupedSessions;
    expect(grouped.map((group) => group.key)).toEqual(["working", "waiting"]);
    vi.advanceTimersByTime(30_000);
    expect(store.groupedSessions).toBe(grouped);
    vi.advanceTimersByTime(30_000);
    expect(store.groupedSessions.map((group) => group.key)).toEqual(["waiting", "working"]);
    store.dispose();
  } finally {
    vi.clearAllTimers();
    vi.useRealTimers();
  }
});

it("waits for events_ready before reading once, then catches changes during that read", async () => {
  vi.useFakeTimers();
  vi.resetModules();
  const { events } = await import("./events.svelte.js");
  const { createSessionsStore } = await import("./sessions.svelte.js");
  class FakeEventSource extends EventTarget {
    readyState = 1;
    close() {
      this.readyState = 2;
    }
  }
  const stream = new FakeEventSource();
  api.watchEvents.mockImplementationOnce((onEvent) => {
    stream.addEventListener("data_changed", () => onEvent({ scope: "sessions" }));
    return stream;
  });
  api.getSidebarSessionIndex.mockClear();
  const response = Promise.withResolvers<{ sessions: SkinnySessionRow[]; total: number }>();
  api.getSidebarSessionIndex.mockReturnValueOnce(response.promise);
  mockSidebarIndex([makeSkinnyRow({ id: "saved-during-read" })]);
  const sessions = createSessionsStore();
  const detach = sessions.attachSidebar();
  try {
    const first = sessions.load();
    await vi.advanceTimersByTimeAsync(0);
    expect(api.getSidebarSessionIndex).not.toHaveBeenCalled();
    events.setAvailable(true);
    stream.dispatchEvent(new Event("events_ready"));
    expect(api.getSidebarSessionIndex).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(400);
    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
    stream.dispatchEvent(new Event("data_changed"));
    await vi.advanceTimersByTimeAsync(400);
    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(1);
    response.resolve({ sessions: [], total: 0 });
    await first;
    await vi.advanceTimersByTimeAsync(0);
    expect(api.getSidebarSessionIndex).toHaveBeenCalledTimes(2);
    expect(sessions.sessions.map((session) => session.id)).toEqual(["saved-during-read"]);
  } finally {
    detach();
    vi.clearAllTimers();
    vi.useRealTimers();
  }
});
