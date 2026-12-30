import { localDateStr } from "../utils/dates.js";
import { describe, it, expect, vi, beforeEach, afterEach } from "vite-plus/test";
import type { Report } from "../api/types/activity.js";
import { testMoney } from "../test/money.js";
import { ApiError } from "../api/runtime.js";

const api = vi.hoisted(() => ({
  getActivityReport: vi.fn(),
  getActivitySessions: vi.fn(),
  getProjects: vi.fn(),
  getAgents: vi.fn(),
  getMachines: vi.fn(),
  getBranches: vi.fn(),
}));

const eventBus = vi.hoisted(() => ({
  subscribe: vi.fn(),
}));

vi.mock("../api/generated/index", () => ({
  MetadataService: {
    getApiV1Projects: api.getProjects,
    getApiV1Agents: api.getAgents,
    getApiV1Machines: api.getMachines,
    getApiV1Branches: api.getBranches,
  },
}));
vi.mock("../api/activity-report.js", () => ({
  fetchActivityReport: api.getActivityReport,
  fetchActivitySessions: api.getActivitySessions,
}));
vi.mock("../api/runtime.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api/runtime.js")>()),
  isAbortError: vi.fn(() => false),
}));
vi.mock("./sync.svelte.js", () => ({ sync: { onSyncComplete: vi.fn() } }));
vi.mock("./events.svelte.js", () => ({ events: { subscribe: eventBus.subscribe } }));
vi.mock("./router.svelte.js", () => ({
  router: { params: {}, replaceParams: vi.fn(), route: "activity" },
}));

import { activity } from "./activity.svelte.js";
import { sync } from "./sync.svelte.js";
import * as routerMod from "./router.svelte.js";

// activity.svelte.ts registers its sync hook once, at import time. Capture the
// callback now, before beforeEach resets the recorded call, so the
// sync-refresh tests can invoke it directly.
const syncCallback = vi.mocked(sync.onSyncComplete).mock.calls[0]?.[0];
const eventsCallback = eventBus.subscribe.mock.calls[0]?.[0] as
  | ((event: { scope: "messages" | "sessions" | "sync" }) => void)
  | undefined;

function makeReport(overrides: Partial<Report> = {}): Report {
  return {
    timezone: "UTC",
    range_start: "2026-06-16T00:00:00Z",
    range_end: "2026-06-17T00:00:00Z",
    bucket_unit: "minute",
    bucket_seconds: 300,
    bucket_count: 288,
    partial: false,
    as_of: null,
    effective_end: "2026-06-17T00:00:00Z",
    elapsed_bucket_count: 288,
    buckets: [],
    peak: { agents: 0, at: null },
    totals: {
      active_minutes: 0,
      idle_minutes: 1440,
      agent_minutes: 0,
      sessions: 0,
      untimed_sessions: 0,
      distinct_projects: 0,
      distinct_models: 0,
      output_tokens: 0,
      cost: testMoney(0),
    },
    by_project: [],
    by_model: [],
    by_agent: [],
    by_session: [],
    sessions_total: 0,
    projects: {},
    ...overrides,
  } as Report;
}

// Holds an ActivityPage attachment for tests that register one, so afterEach
// can release it and keep the shared singleton's attach count isolated.
let detach: (() => void) | null = null;

beforeEach(() => {
  api.getActivityReport.mockReset();
  api.getActivitySessions.mockReset();
  api.getProjects.mockReset();
  api.getAgents.mockReset();
  api.getMachines.mockReset();
  api.getBranches.mockReset();
  api.getProjects.mockResolvedValue({ projects: [] });
  api.getAgents.mockResolvedValue({ agents: [] });
  api.getMachines.mockResolvedValue({ machines: [] });
  api.getBranches.mockResolvedValue({ branches: [] });
  activity.report = null;
  activity.reportGeneration = 0;
  activity.loading = false;
  activity.error = null;
  activity.lastUpdatedAt = null;
  activity.lastQueryDurationMs = null;
  activity.lastQuerySteps = [];
  activity.hasNewData = false;
  activity.projects = [];
  activity.agents = [];
  activity.machines = [];
  activity.setPreset("day");
  activity.setDate("2026-06-16");
  activity.setProject("");
  activity.setAgent("");
  activity.setMachine("");
  activity.setBranch("");
  activity.setAutomation("all");
  // Reset the filter-option cache so each test exercises the fetch.
  activity.invalidateFilterOptions();
  // Restore a fresh router.replaceParams spy. The writeUrl test reassigns it,
  // so reset here to keep that reassignment from leaking into later tests.
  (routerMod.router as unknown as { replaceParams: ReturnType<typeof vi.fn> }).replaceParams =
    vi.fn();
});
afterEach(() => {
  // Release any ActivityPage attachment so the singleton's attach count does
  // not leak into the next test's sync-refresh assertions.
  detach?.();
  detach = null;
});

describe("load", () => {
  it("advances the report generation when the same report ID reloads", async () => {
    api.getActivityReport.mockResolvedValue(makeReport({ report_id: "stable-report" }));

    await activity.load();
    expect(activity.reportGeneration).toBe(1);
    await activity.load();
    expect(activity.reportGeneration).toBe(2);
  });

  it("builds one query object covering the full report scope", async () => {
    activity.setCustomRange("2026-06-10", "2026-06-16");
    activity.setProject("source-project");
    activity.setAgent("codex");
    activity.setMachine("remote.example");
    activity.setAutomation("automated");
    activity.bucket = "1h";

    const params = activity.queryParams();
    api.getActivityReport.mockResolvedValue(makeReport());
    await activity.load();

    expect(api.getActivityReport).toHaveBeenCalledWith(
      params,
      expect.any(AbortSignal),
      expect.any(Function),
    );
    expect(params).toEqual({
      preset: "custom",
      date: "2026-06-10",
      from: new Date("2026-06-10T00:00:00").toISOString(),
      to: new Date("2026-06-17T00:00:00").toISOString(),
      timezone: activity.timezone,
      bucket: "1h",
      project: "source-project",
      agent: "codex",
      machine: "remote.example",
      automation: "automated",
    });
  });

  it("aborts the obsolete report when a replacement starts", async () => {
    const signals: AbortSignal[] = [];
    api.getActivityReport
      .mockImplementationOnce((_query, signal) => {
        signals.push(signal);
        return new Promise(() => {});
      })
      .mockResolvedValueOnce(makeReport());

    void activity.load();
    await Promise.resolve();
    await activity.load();

    expect(signals[0]?.aborted).toBe(true);
  });

  it("aborts the visible report on teardown", async () => {
    const signals: AbortSignal[] = [];
    api.getActivityReport.mockImplementationOnce((_query, signal) => {
      signals.push(signal);
      return new Promise(() => {});
    });

    void activity.load();
    await Promise.resolve();
    activity.cancelInFlightReads();

    expect(signals[0]?.aborted).toBe(true);
  });

  it("sends preset/date/timezone and stores the report", async () => {
    api.getActivityReport.mockResolvedValue(makeReport());
    await activity.load();
    expect(api.getActivityReport).toHaveBeenCalledTimes(1);
    const arg = api.getActivityReport.mock.calls[0]![0];
    expect(arg.preset).toBe("day");
    expect(arg.date).toBe("2026-06-16");
    expect(typeof arg.timezone).toBe("string");
    expect(activity.report?.range_start).toBe("2026-06-16T00:00:00Z");
    expect(activity.error).toBeNull();
  });

  it("passes project/agent/machine/branch filters", async () => {
    api.getActivityReport.mockResolvedValue(makeReport());
    activity.setProject("p1");
    activity.setAgent("claude");
    activity.setMachine("m1");
    activity.setBranch("p1\x1fmain");
    await activity.load();
    const arg = api.getActivityReport.mock.calls.at(-1)![0];
    expect(arg.project).toBe("p1");
    expect(arg.agent).toBe("claude");
    expect(arg.machine).toBe("m1");
    expect(arg.git_branch).toBe("p1\x1fmain");
  });

  it("clears a branch scoped to another project on project change", async () => {
    activity.setProject("p1");
    activity.setBranch("p1\x1fmain");
    activity.setProject("p2");
    expect(activity.branch).toBe("");
  });

  it("keeps the branch when the project change matches its scope", async () => {
    activity.setBranch("p1\x1fmain");
    activity.setProject("p1");
    expect(activity.branch).toBe("p1\x1fmain");
  });

  it("clears a conflicting legacy branch during URL hydration", () => {
    activity.hydrateFromUrl({ project: "p2", git_branch: "p1\x1fmain" });
    expect(activity.project).toBe("p2");
    expect(activity.branch).toBe("");
  });

  it("ignores unreadable dates in the URL", () => {
    for (const date of ["2026-13-45", "yesterday"]) {
      activity.hydrateFromUrl({ date });
      expect(activity.date).toBe(localDateStr(new Date()));
    }

    activity.hydrateFromUrl({ preset: "custom", from: "yesterday", to: "2026-02-30" });
    expect(activity.from).toBe("");
    expect(activity.to).toBe("");
  });

  it.each([
    { from: "yesterday", to: "2026-02-28" },
    { from: "2026-02-01", to: "" },
    { from: "2026-02-01" },
    { window_days: "1000000000" },
  ] as Record<string, string>[])(
    "loads the default range for a custom link with %o",
    async (range) => {
      activity.report = makeReport();
      api.getActivityReport.mockResolvedValue(makeReport());
      activity.hydrateFromUrl({ preset: "custom", project: "beta", ...range });
      await expect(activity.load()).resolves.toBe(true);
      expect(activity.preset).toBe("day");
      expect(api.getActivityReport.mock.lastCall?.[0]).toMatchObject({
        preset: "day",
        date: localDateStr(new Date()),
        project: "beta",
      });
    },
  );

  it("defaults the automation class to all", async () => {
    api.getActivityReport.mockResolvedValue(makeReport());
    await activity.load();
    expect(api.getActivityReport.mock.calls.at(-1)![0].automation).toBe("all");
  });

  it("passes the selected automation class", async () => {
    api.getActivityReport.mockResolvedValue(makeReport());
    activity.setAutomation("automated");
    await activity.load();
    expect(api.getActivityReport.mock.calls.at(-1)![0].automation).toBe("automated");
  });

  it("ignores a stale response when params change mid-flight", async () => {
    let resolveFirst!: (r: Report) => void;
    api.getActivityReport.mockImplementationOnce(
      () =>
        new Promise<Report>((r) => {
          resolveFirst = r;
        }),
    );
    const p1 = activity.load();
    activity.setDate("2026-06-17");
    api.getActivityReport.mockResolvedValueOnce(
      makeReport({ range_start: "2026-06-17T00:00:00Z" }),
    );
    await activity.load();
    resolveFirst(makeReport({ range_start: "2026-06-16T00:00:00Z" }));
    await p1;
    expect(activity.report?.range_start).toBe("2026-06-17T00:00:00Z");
  });

  it("uses a fallback message for non-Error rejections", async () => {
    api.getActivityReport.mockRejectedValueOnce("boom");
    await activity.load();
    expect(activity.error).toBe("Failed to load activity report");
    expect(activity.report).toBeNull();
    expect(activity.loading).toBe(false);
  });

  it("surfaces the message for Error rejections", async () => {
    api.getActivityReport.mockRejectedValueOnce(new Error("network down"));
    await activity.load();
    expect(activity.error).toBe("network down");
    expect(activity.report).toBeNull();
    expect(activity.loading).toBe(false);
  });

  it("keeps the existing report and reports the error when a background refresh fails", async () => {
    api.getActivityReport.mockResolvedValueOnce(makeReport());
    await activity.load();
    const loadedReport = activity.report;
    const stampedAt = activity.lastUpdatedAt;
    expect(loadedReport).not.toBeNull();

    api.getActivityReport.mockRejectedValueOnce(new Error("network down"));
    await activity.load({ background: true });

    // Report-first rendering depends on the report staying mounted: a transient
    // background refresh failure must not blank the dashboard or bump the
    // freshness stamp, but the failure is reported so the page can say the
    // report is stale. A non-background load still clears on error (above).
    expect(activity.report).toBe(loadedReport);
    expect(activity.error).toBe("network down");
    expect(activity.loading).toBe(false);
    expect(activity.lastUpdatedAt).toBe(stampedAt);
  });

  it("clears the cached report after an invalid machine filter", async () => {
    const diagnostic = 'unknown machine "Workstation"; known machines: id-a';
    activity.setMachine("Workstation");
    api.getActivityReport.mockResolvedValueOnce(makeReport());
    await activity.load();
    expect(activity.report).not.toBeNull();

    api.getActivityReport.mockRejectedValueOnce(
      new ApiError(400, diagnostic, "invalid_machine_filter"),
    );
    await activity.load({ background: true });

    expect(activity.report).toBeNull();
    expect(activity.error).toBe(diagnostic);
    expect(activity.loading).toBe(false);
    expect(activity.machine).toBe("Workstation");
  });

  it("recomputes rolling custom ranges before refreshing", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(new Date("2026-06-19T12:00:00"));
      activity.setCustomRange("2026-05-21", "2026-06-19", 30);
      const replaceParams = routerMod.router.replaceParams as ReturnType<typeof vi.fn>;
      replaceParams.mockClear();
      api.getActivityReport.mockResolvedValue(makeReport());

      vi.setSystemTime(new Date("2026-06-20T12:00:00"));
      await activity.load({ background: true });

      const arg = api.getActivityReport.mock.calls.at(-1)![0];
      expect(arg.from).toBe(new Date("2026-05-22T00:00:00").toISOString());
      expect(arg.to).toBe(new Date("2026-06-21T00:00:00").toISOString());
      expect(activity.from).toBe("2026-05-22");
      expect(activity.to).toBe("2026-06-20");
      expect(replaceParams.mock.calls.at(-1)?.[0]).toMatchObject({
        preset: "custom",
        from: "2026-05-22",
        to: "2026-06-20",
        window_days: "30",
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("surfaces the error when a background refresh fails before any report", async () => {
    // No successful load yet, so report is null and there is nothing to keep.
    api.getActivityReport.mockRejectedValueOnce(new Error("first load down"));
    await activity.load();
    expect(activity.report).toBeNull();
    expect(activity.error).toBe("first load down");

    // A refresh (toolbar button or scheduler) firing before any report exists
    // must still surface the failure: background mode degrades to foreground
    // when report is null, instead of clearing then suppressing the error and
    // leaving a misleading "No data" state.
    api.getActivityReport.mockRejectedValueOnce(new Error("refresh down"));
    await activity.load({ background: true });
    expect(activity.report).toBeNull();
    expect(activity.error).toBe("refresh down");
    expect(activity.loading).toBe(false);
  });
});

describe("session paging", () => {
  it.each(["invalid activity report ID", "invalid activity session cursor"])(
    "reloads the report after %s",
    async (message) => {
      activity.report = makeReport({ report_id: "expired-report" });
      api.getActivitySessions.mockRejectedValueOnce(new ApiError(400, message));
      api.getActivityReport.mockResolvedValueOnce(
        makeReport({
          report_id: "current-report",
          sessions_next_cursor: "current-cursor",
        }),
      );

      expect(await activity.loadSessionPage({ cursor: "expired-cursor" })).toBe(true);

      expect(api.getActivityReport).toHaveBeenCalledTimes(1);
      expect(api.getActivitySessions).toHaveBeenCalledTimes(1);
      expect(activity.report?.report_id).toBe("current-report");
      expect(activity.report?.sessions_next_cursor).toBe("current-cursor");
      expect(activity.sessionsError).toBeNull();
      expect(activity.sessionsLoading).toBe(false);
    },
  );

  it("stops recovery when the new report fails to load", async () => {
    activity.report = makeReport({ report_id: "expired-report" });
    api.getActivitySessions.mockRejectedValueOnce(new ApiError(400, "invalid activity report ID"));
    api.getActivityReport.mockRejectedValueOnce(new ApiError(503, "temporarily unavailable"));

    expect(await activity.loadSessionPage({ cursor: "expired-cursor" })).toBe(false);

    expect(api.getActivityReport).toHaveBeenCalledTimes(1);
    expect(activity.report).toBeNull();
    expect(activity.error).toBe("temporarily unavailable");
  });

  it("does not recover an expired page after route cancellation", async () => {
    activity.report = makeReport({ report_id: "expired-report" });
    let rejectPage!: (error: Error) => void;
    api.getActivitySessions.mockReturnValueOnce(
      new Promise((_, reject) => {
        rejectPage = reject;
      }),
    );

    const page = activity.loadSessionPage({ cursor: "expired-cursor" });
    activity.cancelInFlightReads();
    rejectPage(new ApiError(400, "invalid activity report ID"));

    expect(await page).toBe(false);
    expect(api.getActivityReport).not.toHaveBeenCalled();
  });

  it("does not replace a report reload when an older page expires", async () => {
    activity.report = makeReport({ report_id: "expired-report" });
    let rejectPage!: (error: Error) => void;
    api.getActivitySessions.mockReturnValueOnce(
      new Promise((_, reject) => {
        rejectPage = reject;
      }),
    );
    let resolveReport!: (report: Report) => void;
    api.getActivityReport.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveReport = resolve;
      }),
    );

    const page = activity.loadSessionPage({ cursor: "expired-cursor" });
    const reload = activity.load();
    rejectPage(new ApiError(400, "invalid activity report ID"));
    expect(await page).toBe(false);
    resolveReport(makeReport({ report_id: "replacement-report" }));
    expect(await reload).toBe(true);

    expect(api.getActivityReport).toHaveBeenCalledTimes(1);
    expect(activity.report?.report_id).toBe("replacement-report");
  });

  it("appends a cursor page and starts a new list on sort or reload", async () => {
    activity.report = makeReport({
      report_id: "signed-report",
      by_session: [{ session_id: "first" }] as Report["by_session"],
      sessions_next_cursor: "page-2",
      sessions_total: 3,
    });
    const startVersion = activity.sessionsListVersion;

    api.getActivitySessions.mockResolvedValueOnce({
      report_id: "signed-report",
      sessions: [{ session_id: "second" }],
      next_cursor: "page-3",
      total: 3,
    });
    await activity.loadSessionPage({ cursor: "page-2" });

    expect(activity.report?.by_session).toEqual([
      { session_id: "first" },
      { session_id: "second" },
    ]);
    expect(activity.report?.sessions_next_cursor).toBe("page-3");
    expect(activity.report?.sessions_total).toBe(3);
    expect(activity.sessionsListVersion).toBe(startVersion);

    api.getActivitySessions.mockResolvedValueOnce({
      report_id: "signed-report",
      sessions: [{ session_id: "cheapest" }],
      next_cursor: "cost-page-2",
      total: 3,
    });
    await activity.loadSessionPage({ sort: "cost", direction: "asc" });

    expect(activity.report?.by_session).toEqual([{ session_id: "cheapest" }]);
    expect(activity.report?.sessions_next_cursor).toBe("cost-page-2");
    expect(activity.sessionsListVersion).toBe(startVersion + 1);

    api.getActivityReport.mockResolvedValueOnce(
      makeReport({
        report_id: "next-day",
        by_session: [{ session_id: "tomorrow" }] as Report["by_session"],
      }),
    );
    await activity.load();

    expect(activity.report?.by_session).toEqual([{ session_id: "tomorrow" }]);
    expect(activity.sessionsSort).toBe("agent_minutes");
    expect(activity.sessionsListVersion).toBe(startVersion + 2);
  });

  it("keeps sorting by the requested column when a sort replaces a stale report", async () => {
    activity.report = makeReport({ report_id: "stale-report" });
    const generation = activity.reportGeneration;
    api.getActivitySessions.mockResolvedValueOnce({
      report_id: "fresh-report",
      sessions: [{ session_id: "a-title" }],
      total: 2,
      refresh_required: true,
      report: makeReport({
        report_id: "fresh-report",
        by_session: [{ session_id: "a-title" }] as Report["by_session"],
      }),
    });

    expect(await activity.loadSessionPage({ sort: "session", direction: "asc" })).toBe(true);

    expect(activity.report?.report_id).toBe("fresh-report");
    expect(activity.reportGeneration).toBe(generation + 1);
    expect(activity.sessionsSort).toBe("session");
    expect(activity.sessionsDirection).toBe("asc");

    api.getActivitySessions.mockResolvedValueOnce({
      report_id: "fresh-report",
      sessions: [{ session_id: "priciest" }],
      total: 2,
    });

    expect(await activity.loadSessionPage({ sort: "cost", direction: "desc" })).toBe(true);

    expect(api.getActivitySessions).toHaveBeenLastCalledWith(
      "fresh-report",
      expect.objectContaining({ sort: "cost", direction: "desc" }),
      expect.any(AbortSignal),
    );
    expect(activity.report?.by_session).toEqual([{ session_id: "priciest" }]);
    expect(activity.sessionsSort).toBe("cost");
    expect(activity.sessionsDirection).toBe("desc");
  });

  it("keeps the loaded rows when a cursor page fails", async () => {
    activity.report = makeReport({
      report_id: "signed-report",
      by_session: [{ session_id: "first" }] as Report["by_session"],
      sessions_next_cursor: "page-2",
    });
    api.getActivitySessions.mockRejectedValueOnce(new ApiError(503, "temporarily unavailable"));

    expect(await activity.loadSessionPage({ cursor: "page-2" })).toBe(false);

    expect(activity.report?.by_session).toEqual([{ session_id: "first" }]);
    expect(activity.report?.sessions_next_cursor).toBe("page-2");
    expect(activity.sessionsError).toBe("temporarily unavailable");
    expect(activity.sessionsLoading).toBe(false);
  });

  it("replaces the embedded page with a server-filtered bucket range", async () => {
    activity.report = makeReport({
      report_id: "signed-report",
      sessions_total: 301,
    });
    api.getActivitySessions.mockResolvedValue({
      report_id: "signed-report",
      sessions: [{ session_id: "active" }],
      next_cursor: "next-page",
      total: 1,
    });

    await activity.loadSessionPage({
      bucketRange: { start: 7, end: 9 },
      sort: "cost",
      direction: "asc",
    });

    expect(api.getActivitySessions).toHaveBeenCalledWith(
      "signed-report",
      {
        limit: 200,
        cursor: undefined,
        sort: "cost",
        direction: "asc",
        bucketRange: { start: 7, end: 9 },
      },
      expect.any(AbortSignal),
    );
    expect(activity.report?.by_session).toEqual([{ session_id: "active" }]);
    expect(activity.report?.sessions_total).toBe(1);
    expect(activity.sessionsBucketRange).toEqual({ start: 7, end: 9 });
  });

  it("cancels a stale bucket range page when a newer selection starts", async () => {
    activity.report = makeReport({ report_id: "signed-report" });
    const signals: AbortSignal[] = [];
    api.getActivitySessions
      .mockImplementationOnce((_id, _options, signal: AbortSignal) => {
        signals.push(signal);
        return new Promise(() => {});
      })
      .mockResolvedValueOnce({
        report_id: "signed-report",
        sessions: [],
        total: 0,
      });

    void activity.loadSessionPage({ bucketRange: { start: 1, end: 2 } });
    await Promise.resolve();
    await activity.loadSessionPage({ bucketRange: { start: 4, end: 6 } });

    expect(signals[0]?.aborted).toBe(true);
    expect(activity.sessionsBucketRange).toEqual({ start: 4, end: 6 });
  });
});

describe("loadFilterOptions", () => {
  it("loads machine choices after a rejected selector without clearing it", async () => {
    activity.hydrateFromUrl({ machine: "unknown" });
    api.getMachines
      .mockRejectedValueOnce(new ApiError(400, "unknown machine", "invalid_machine_filter"))
      .mockResolvedValueOnce({ machines: ["id-a"] });

    await activity.loadFilterOptions();

    expect(activity.machine).toBe("unknown");
    expect(activity.machines).toEqual(["id-a"]);
    expect(api.getMachines).toHaveBeenCalledTimes(2);
    expect(api.getMachines.mock.lastCall?.[0]).toEqual({
      include_one_shot: true,
      include_automated: true,
    });
  });

  it("resolves a whole machine URL label containing a comma to its ID", async () => {
    await activity.loadFilterOptions();
    activity.hydrateFromUrl({ machine: "Work, Linux" });
    api.getMachines.mockResolvedValueOnce({
      machines: ["id-a"],
      resolved_machines: ["id-a"],
    });

    await activity.loadFilterOptions();

    expect(api.getMachines.mock.lastCall?.[0]).toEqual({
      include_one_shot: true,
      include_automated: true,
      machine: "Work, Linux",
    });
    expect(activity.machine).toBe("id-a");
    expect(routerMod.router.replaceParams).toHaveBeenLastCalledWith({
      preset: "day",
      date: activity.date,
      machine: "id-a",
    });
  });

  it("fetches options with one-shot + automated included and stores them", async () => {
    api.getProjects.mockResolvedValueOnce({
      projects: [{ name: "proj-a", count: 1 }],
    });
    api.getAgents.mockResolvedValueOnce({
      agents: [{ name: "claude", count: 2 }],
    });
    api.getMachines.mockResolvedValueOnce({
      machines: ["laptop", "desktop"],
    });
    await activity.loadFilterOptions();

    const full = { include_one_shot: true, include_automated: true };
    expect(api.getProjects.mock.lastCall?.[0]).toEqual(full);
    expect(api.getAgents.mock.lastCall?.[0]).toEqual(full);
    expect(api.getMachines.mock.lastCall?.[0]).toEqual(full);
    expect(api.getBranches).not.toHaveBeenCalled();

    expect(activity.projects).toEqual([{ name: "proj-a", count: 1 }]);
    expect(activity.agents).toEqual([{ name: "claude", count: 2 }]);
    expect(activity.machines).toEqual(["laptop", "desktop"]);
  });

  it("requests every list before any of them answers", async () => {
    let releaseProjects!: (value: { projects: [] }) => void;
    api.getProjects.mockReturnValueOnce(
      new Promise((resolve) => {
        releaseProjects = resolve;
      }),
    );
    api.getAgents.mockResolvedValueOnce({ agents: [{ name: "claude", count: 2 }] });
    api.getMachines.mockResolvedValueOnce({ machines: ["laptop"] });

    const loading = activity.loadFilterOptions();

    expect(api.getAgents).toHaveBeenCalledTimes(1);
    expect(api.getMachines).toHaveBeenCalledTimes(1);
    releaseProjects({ projects: [] });
    await expect(loading).resolves.toBe(true);
    expect(activity.agents).toEqual([{ name: "claude", count: 2 }]);
    expect(activity.machines).toEqual(["laptop"]);
  });

  it("fetches once across repeated calls", async () => {
    api.getProjects.mockResolvedValue({ projects: [] });
    api.getAgents.mockResolvedValue({ agents: [] });
    api.getMachines.mockResolvedValue({ machines: [] });

    await activity.loadFilterOptions();
    await activity.loadFilterOptions();

    expect(api.getProjects).toHaveBeenCalledTimes(1);
    expect(api.getAgents).toHaveBeenCalledTimes(1);
    expect(api.getMachines).toHaveBeenCalledTimes(1);
  });

  it("leaves lists empty when a fetch fails", async () => {
    api.getProjects.mockRejectedValueOnce(new Error("boom"));
    api.getAgents.mockResolvedValueOnce({ agents: [] });
    api.getMachines.mockResolvedValueOnce({ machines: [] });

    await activity.loadFilterOptions();

    expect(activity.projects).toEqual([]);
  });

  it("retries on the next call after a transient failure", async () => {
    api.getProjects
      .mockRejectedValueOnce(new Error("boom"))
      .mockResolvedValueOnce({ projects: [{ name: "proj-a", count: 1 }] });
    api.getAgents.mockResolvedValue({ agents: [] });
    api.getMachines.mockResolvedValue({ machines: [] });

    await activity.loadFilterOptions();
    expect(activity.projects).toEqual([]); // projects failed, not cached

    await activity.loadFilterOptions(); // un-cached load retries
    expect(api.getProjects).toHaveBeenCalledTimes(2);
    expect(activity.projects).toEqual([{ name: "proj-a", count: 1 }]);
  });

  it("refetches after invalidateFilterOptions", async () => {
    api.getProjects.mockResolvedValue({ projects: [] });
    api.getAgents.mockResolvedValue({ agents: [] });
    api.getMachines.mockResolvedValue({ machines: [] });

    await activity.loadFilterOptions();
    expect(api.getProjects).toHaveBeenCalledTimes(1);

    // Mirrors the sync.onSyncComplete hook: a completed sync drops the
    // cache so newly imported projects/agents/machines are picked up.
    activity.invalidateFilterOptions();
    await activity.loadFilterOptions();
    expect(api.getProjects).toHaveBeenCalledTimes(2);
  });
});

describe("sync refresh hook", () => {
  it("refetches options on sync while an ActivityPage is attached", async () => {
    expect(typeof syncCallback).toBe("function");
    api.getActivityReport.mockResolvedValue(makeReport());
    api.getProjects.mockResolvedValue({ projects: [] });
    api.getAgents.mockResolvedValue({ agents: [] });
    api.getMachines.mockResolvedValue({ machines: [] });

    detach = activity.attach();
    await activity.loadFilterOptions();
    expect(api.getProjects).toHaveBeenCalledTimes(1);

    // A completed sync runs the registered hook: invalidate + refetch. The
    // refetch calls getProjects synchronously (before its first await), so
    // the count bumps immediately -- without any explicit reload here. An
    // invalidate-only hook would leave it at 1.
    syncCallback?.();
    expect(api.getProjects).toHaveBeenCalledTimes(2);

    // Settle the in-flight refetch the hook started.
    await activity.loadFilterOptions();
  });

  it("does not reload the report on sync, only flags new data via SSE", async () => {
    api.getActivityReport.mockResolvedValue(makeReport());
    api.getProjects.mockResolvedValue({ projects: [] });
    api.getAgents.mockResolvedValue({ agents: [] });
    api.getMachines.mockResolvedValue({ machines: [] });

    detach = activity.attach();
    await activity.load();
    expect(api.getActivityReport).toHaveBeenCalledTimes(1);

    // The sync hook refreshes filter options but must NOT reload the report:
    // re-aggregating on every sync thrashes the CPU while a session is active.
    // Refetching is bounded to the RefreshControl scheduler and manual button;
    // SSE only flags new data. load() calls getActivityReport synchronously, so
    // an errant reload would already show here.
    syncCallback?.();
    expect(api.getActivityReport).toHaveBeenCalledTimes(1);

    // Settle the in-flight options refetch the hook started.
    await activity.loadFilterOptions();
  });

  it("invalidates without refetching on sync when no page is attached", async () => {
    api.getActivityReport.mockResolvedValue(makeReport());
    api.getProjects.mockResolvedValue({ projects: [] });
    api.getAgents.mockResolvedValue({ agents: [] });
    api.getMachines.mockResolvedValue({ machines: [] });

    await activity.loadFilterOptions();
    expect(api.getProjects).toHaveBeenCalledTimes(1);

    // No ActivityPage attached: the hook invalidates but must not fetch options
    // or reload the report on its own. Both calls run synchronously before their
    // first await, so an errant refetch/reload would already show here.
    syncCallback?.();
    expect(api.getProjects).toHaveBeenCalledTimes(1);
    expect(api.getActivityReport).not.toHaveBeenCalled();

    // The invalidation took effect: the next explicit load refetches.
    await activity.loadFilterOptions();
    expect(api.getProjects).toHaveBeenCalledTimes(2);
  });
});

describe("live project metadata refresh", () => {
  it("replaces cached filters after a sessions event without reloading the report", async () => {
    api.getProjects
      .mockResolvedValueOnce({ projects: [{ name: "old-project", count: 1 }] })
      .mockResolvedValueOnce({ projects: [{ name: "new-project", count: 1 }] });
    api.getAgents.mockResolvedValue({ agents: [] });
    api.getMachines.mockResolvedValue({ machines: [] });

    detach = activity.attach();
    await activity.loadFilterOptions();
    expect(activity.projects).toEqual([{ name: "old-project", count: 1 }]);

    eventsCallback?.({ scope: "messages" });
    expect(api.getProjects).toHaveBeenCalledTimes(1);

    eventsCallback?.({ scope: "sessions" });
    await vi.waitFor(() => {
      expect(activity.projects).toEqual([{ name: "new-project", count: 1 }]);
    });
    expect(api.getProjects).toHaveBeenCalledTimes(2);
    expect(api.getActivityReport).not.toHaveBeenCalled();
  });

  it("invalidates while detached and refetches on the next visit", async () => {
    api.getProjects
      .mockResolvedValueOnce({ projects: [{ name: "old-project", count: 1 }] })
      .mockResolvedValueOnce({ projects: [{ name: "new-project", count: 1 }] });
    api.getAgents.mockResolvedValue({ agents: [] });
    api.getMachines.mockResolvedValue({ machines: [] });

    await activity.loadFilterOptions();
    expect(activity.projects).toEqual([{ name: "old-project", count: 1 }]);

    eventsCallback?.({ scope: "sessions" });
    expect(api.getProjects).toHaveBeenCalledTimes(1);

    detach = activity.attach();
    await activity.loadFilterOptions();
    expect(activity.projects).toEqual([{ name: "new-project", count: 1 }]);
    expect(api.getProjects).toHaveBeenCalledTimes(2);
  });
});

describe("freshness state", () => {
  it("stamps lastUpdatedAt and clears new-data hints on a load", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      api.getActivityReport.mockResolvedValue(makeReport());
      vi.setSystemTime(new Date("2026-06-16T12:00:00Z"));

      expect(activity.lastUpdatedAt).toBeNull();
      await activity.load();
      expect(activity.lastUpdatedAt).toBe(new Date("2026-06-16T12:00:00Z").getTime());
      expect(activity.hasNewData).toBe(false);

      activity.markNewData();
      expect(activity.hasNewData).toBe(true);

      vi.setSystemTime(new Date("2026-06-16T12:05:00Z"));
      await activity.load();
      expect(activity.lastUpdatedAt).toBe(new Date("2026-06-16T12:05:00Z").getTime());
      expect(activity.hasNewData).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("records how long the report query took, from request to data applied", async () => {
    vi.useFakeTimers({ toFake: ["Date", "performance"] });
    try {
      expect(activity.lastQueryDurationMs).toBeNull();
      api.getActivityReport.mockImplementationOnce(async () => {
        vi.advanceTimersByTime(250);
        return makeReport();
      });
      await activity.load();
      expect(activity.lastQueryDurationMs).toBe(250);

      api.getActivityReport.mockImplementationOnce(async () => {
        vi.advanceTimersByTime(1800);
        return makeReport();
      });
      await activity.load({ background: true });
      expect(activity.lastQueryDurationMs).toBe(1800);
    } finally {
      vi.useRealTimers();
    }
  });

  it("splits the report query into its streamed phases", async () => {
    vi.useFakeTimers({ toFake: ["Date", "performance"] });
    try {
      api.getActivityReport.mockImplementationOnce(async (_query, _signal, onProgress) => {
        vi.advanceTimersByTime(100);
        onProgress?.({ phase: "loading_sessions" });
        vi.advanceTimersByTime(50);
        onProgress?.({ phase: "loading_usage" });
        vi.advanceTimersByTime(300);
        onProgress?.({ phase: "scanning_activity", rows_processed: 10 });
        vi.advanceTimersByTime(20);
        onProgress?.({ phase: "finalizing" });
        vi.advanceTimersByTime(30);
        onProgress?.({ phase: "done" });
        return makeReport();
      });
      await activity.load();

      // Request latency before the first event belongs to the first phase.
      expect(activity.lastQuerySteps).toEqual([
        { name: "sessions", startMs: 0, durationMs: 150 },
        { name: "usage", startMs: 150, durationMs: 300 },
        { name: "scan", startMs: 450, durationMs: 20 },
        { name: "finalize", startMs: 470, durationMs: 30 },
      ]);
      expect(activity.lastQueryDurationMs).toBe(500);
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows each streamed phase live while the report query runs", async () => {
    vi.useFakeTimers({ toFake: ["Date", "performance"] });
    try {
      const startedAt = performance.now();
      let midway: unknown;
      api.getActivityReport.mockImplementationOnce(async (_query, _signal, onProgress) => {
        vi.advanceTimersByTime(100);
        onProgress?.({ phase: "loading_sessions" });
        vi.advanceTimersByTime(50);
        onProgress?.({ phase: "loading_usage" });
        midway = { startedAt: activity.liveQuery.startedAt, steps: activity.liveQuery.steps };
        vi.advanceTimersByTime(300);
        return makeReport();
      });
      await activity.load();

      // The finished phase has its measured time; the phase in progress
      // is marked running from its start.
      expect(midway).toEqual({
        startedAt,
        steps: [
          { name: "sessions", startMs: 0, durationMs: 150 },
          { name: "usage", startMs: 150, durationMs: 0, running: true },
        ],
      });
      expect(activity.liveQuery.startedAt).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("records a single report step when the response is not streamed", async () => {
    vi.useFakeTimers({ toFake: ["Date", "performance"] });
    try {
      api.getActivityReport.mockImplementationOnce(async () => {
        vi.advanceTimersByTime(80);
        return makeReport();
      });
      await activity.load();
      expect(activity.lastQuerySteps).toEqual([{ name: "report", startMs: 0, durationMs: 80 }]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not stamp lastUpdatedAt when a load fails", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(new Date("2026-06-16T12:00:00Z"));
      api.getActivityReport.mockRejectedValueOnce(new Error("network down"));
      await activity.load();
      expect(activity.lastUpdatedAt).toBeNull();
      expect(activity.lastQueryDurationMs).toBeNull();
      activity.markNewData();
      expect(activity.hasNewData).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("url state", () => {
  it("hydrates preset/date/filters from params", () => {
    activity.hydrateFromUrl({
      preset: "week",
      date: "2026-06-16",
      project: "p1",
      agent: "claude",
    });
    expect(activity.preset).toBe("week");
    expect(activity.date).toBe("2026-06-16");
    expect(activity.project).toBe("p1");
    expect(activity.agent).toBe("claude");
  });

  it("hydrates rolling URL state from window_days before fixed dates", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(new Date("2026-06-19T12:00:00"));
      activity.hydrateFromUrl({
        preset: "custom",
        from: "2026-01-01",
        to: "2026-01-31",
        window_days: "30",
      });

      expect(activity.preset).toBe("custom");
      expect(activity.from).toBe("2026-05-21");
      expect(activity.to).toBe("2026-06-19");
      expect(activity.rollingWindowDays).toBe(30);
    } finally {
      vi.useRealTimers();
    }
  });

  it("defaults preset to day and date to today when absent", () => {
    activity.hydrateFromUrl({});
    expect(activity.preset).toBe("day");
    expect(activity.date).toMatch(/^\d{4}-\d{2}-\d{2}$/);
  });

  it("writeUrl replaces params, omitting empty filters and the day default", () => {
    const spy = vi.fn();
    // Setters also write back through replaceParams; install the spy after them
    // so the count below measures the explicit writeUrl() call alone.
    activity.setPreset("month");
    activity.setDate("2026-06-01");
    activity.setProject("");
    // Replace router.replaceParams with a spy for this test.
    (routerMod.router as unknown as { replaceParams: typeof spy }).replaceParams = spy;
    activity.writeUrl();
    expect(spy).toHaveBeenCalledTimes(1);
    const written = spy.mock.calls[0]![0] as Record<string, string>;
    expect(written.preset).toBe("month");
    expect(written.date).toBe("2026-06-01");
    expect("project" in written).toBe(false);
  });

  it("omits date from the URL when the anchor date is empty", () => {
    // Mirror the setter test: read the beforeEach default replaceParams mock
    // rather than a second spy, so this pins the real writeUrl() output.
    const spy = routerMod.router.replaceParams as ReturnType<typeof vi.fn>;
    activity.setPreset("day");
    activity.setDate("");
    spy.mockClear();
    activity.writeUrl();
    const params = spy.mock.calls.at(-1)![0] as Record<string, string>;
    expect(params.preset).toBe("day");
    expect("date" in params).toBe(false);
  });

  it("setters write back to the url via replaceParams", () => {
    // Observe the beforeEach default mock, not a second spy, so this pins the
    // setter -> writeUrl -> router.replaceParams contract Task 4 depends on.
    const spy = routerMod.router.replaceParams as ReturnType<typeof vi.fn>;
    spy.mockClear();
    activity.setPreset("week");
    activity.setDate("2026-06-16");
    expect(spy).toHaveBeenCalledTimes(2);
    const last = spy.mock.calls.at(-1)![0] as Record<string, string>;
    expect(last.preset).toBe("week");
    expect(last.date).toBe("2026-06-16");
    expect("project" in last).toBe(false);
  });

  it("writes and clears rolling window URL intent for custom ranges", () => {
    const spy = routerMod.router.replaceParams as ReturnType<typeof vi.fn>;
    activity.setCustomRange("2026-05-20", "2026-06-19", 30);
    spy.mockClear();

    activity.writeUrl();
    const rolling = spy.mock.calls.at(-1)![0] as Record<string, string>;
    expect(rolling).toEqual({
      preset: "custom",
      from: "2026-05-20",
      to: "2026-06-19",
      window_days: "30",
    });

    spy.mockClear();
    activity.setFrom("2026-05-21");
    const fixed = spy.mock.calls.at(-1)![0] as Record<string, string>;
    expect(fixed.from).toBe("2026-05-21");
    expect("window_days" in fixed).toBe(false);
  });

  it("hydrates the automation class from params", () => {
    activity.hydrateFromUrl({ automation: "interactive" });
    expect(activity.automation).toBe("interactive");
  });

  it("defaults automation to all for an absent or unknown value", () => {
    activity.hydrateFromUrl({});
    expect(activity.automation).toBe("all");
    activity.hydrateFromUrl({ automation: "bogus" });
    expect(activity.automation).toBe("all");
  });

  it("writeUrl omits automation when all and includes it otherwise", () => {
    const spy = routerMod.router.replaceParams as ReturnType<typeof vi.fn>;
    activity.setAutomation("all");
    spy.mockClear();
    activity.writeUrl();
    const cleared = spy.mock.calls.at(-1)![0] as Record<string, string>;
    expect("automation" in cleared).toBe(false);

    activity.setAutomation("automated");
    spy.mockClear();
    activity.writeUrl();
    const set = spy.mock.calls.at(-1)![0] as Record<string, string>;
    expect(set.automation).toBe("automated");
  });
});

describe("step", () => {
  it("advances a day preset by one day", () => {
    activity.setPreset("day");
    activity.setDate("2026-06-16");
    activity.step(1);
    expect(activity.date).toBe("2026-06-17");
    activity.step(-1);
    expect(activity.date).toBe("2026-06-16");
  });
  it("advances a week preset by seven days", () => {
    activity.setPreset("week");
    activity.setDate("2026-06-16");
    activity.step(1);
    expect(activity.date).toBe("2026-06-23");
  });
  it("advances a month preset by one calendar month, clamping the day", () => {
    activity.setPreset("month");
    activity.setDate("2026-01-31");
    activity.step(1);
    // Jan 31 + 1 month clamps to Feb 28 instead of overflowing into March.
    expect(activity.date).toBe("2026-02-28");
  });
  it("clamps the day stepping a month preset backward", () => {
    activity.setPreset("month");
    activity.setDate("2026-03-31");
    activity.step(-1);
    // Mar 31 - 1 month clamps to Feb 28 instead of overflowing into March.
    expect(activity.date).toBe("2026-02-28");
  });
});

describe("custom instant translation", () => {
  it("seeds from/to from the anchor date when selecting custom with empty bounds", () => {
    activity.setPreset("day");
    activity.setDate("2026-06-16");
    activity.setFrom("");
    activity.setTo("");
    activity.setPreset("custom");
    expect(activity.from).toBe("2026-06-16");
    expect(activity.to).toBe("2026-06-16");
  });

  it("sends half-open local instants for a custom range", async () => {
    api.getActivityReport.mockResolvedValue(makeReport());
    activity.setPreset("custom");
    activity.setFrom("2026-06-10");
    activity.setTo("2026-06-12");
    await activity.load();
    const arg = api.getActivityReport.mock.calls.at(-1)![0];
    expect(arg.preset).toBe("custom");
    // from = local 00:00 of 2026-06-10; to = local 00:00 of 2026-06-13.
    expect(arg.from).toBe(new Date("2026-06-10T00:00:00").toISOString());
    expect(arg.to).toBe(new Date("2026-06-13T00:00:00").toISOString());
  });

  it("holds the request for a custom range missing a bound", async () => {
    api.getActivityReport.mockResolvedValue(makeReport());
    activity.setPreset("custom");
    activity.setFrom("2026-06-10");
    activity.setTo(""); // a cleared date input leaves the range incomplete
    await activity.load();
    expect(api.getActivityReport).not.toHaveBeenCalled();
    expect(activity.loading).toBe(false);
  });
});
