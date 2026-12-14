import { describe, it, expect, vi } from "vite-plus/test";
import { analytics } from "./analytics.svelte.js";
import { OutcomeTotalsStore } from "./outcomeTotals.svelte.js";
import { createSessionsStore } from "./sessions.svelte.js";
import { usage } from "./usage.svelte.js";
import { AnalyticsService, SessionsService, UsageService } from "../api/generated/index";
import { panelReads } from "../utils/limit.js";
import { makeVelocity } from "../test-support/analytics.js";

vi.mock("../api/generated/index", () => ({
  MetadataService: {},
  SessionsService: { getApiV1SessionsById: vi.fn() },
  AnalyticsService: {
    getApiV1AnalyticsSummary: vi.fn(),
    getApiV1AnalyticsActivity: vi.fn(),
    getApiV1AnalyticsHeatmap: vi.fn(),
    getApiV1AnalyticsProjects: vi.fn(),
    getApiV1AnalyticsHourOfWeek: vi.fn(),
    getApiV1AnalyticsSessions: vi.fn(),
    getApiV1AnalyticsVelocity: vi.fn(),
    getApiV1AnalyticsTools: vi.fn(),
    getApiV1AnalyticsSkills: vi.fn(),
    getApiV1AnalyticsTopSessions: vi.fn(),
    getApiV1AnalyticsSignals: vi.fn(),
  },
  UsageService: {
    getApiV1UsageSummary: vi.fn(),
    getApiV1UsageComparison: vi.fn(),
    getApiV1UsagePairwiseComparison: vi.fn(),
    getApiV1UsageTopSessions: vi.fn(),
  },
}));

const window = { since: "2024-01-01", until: "2024-01-31" };

// Every read stays in flight until the test resolves it or its signal aborts, as fetch does.
function holdReads() {
  vi.mocked(SessionsService.getApiV1SessionsById).mockClear();
  const sent: (PromiseWithResolvers<unknown> & { signal: AbortSignal })[] = [];
  const hold = (_params: unknown, options?: { signal?: AbortSignal }) => {
    const read = { ...Promise.withResolvers<unknown>(), signal: options!.signal! };
    const abort = () => read.reject(new DOMException("aborted", "AbortError"));
    if (read.signal.aborted) abort();
    else read.signal.addEventListener("abort", abort, { once: true });
    sent.push(read);
    return read.promise;
  };
  for (const mock of [...Object.values(AnalyticsService), ...Object.values(UsageService)])
    vi.mocked(mock as ReturnType<typeof vi.fn>).mockImplementation(hold);
  vi.mocked(SessionsService.getApiV1SessionsById).mockImplementation(hold as never);
  return { sent, totals: () => new OutcomeTotalsStore(hold as never) };
}

describe("dashboard slow reads", () => {
  it("sends three at a time, outcome totals included", async () => {
    const { sent, totals } = holdReads();
    const first = totals();
    const reads = [analytics.fetchAll(), first.load(window)];
    try {
      expect(sent).toHaveLength(3);
      sent[0]!.resolve(makeVelocity());
      await vi.waitFor(() => expect(sent.length).toBeGreaterThan(3));
      expect(sent).toHaveLength(4);
    } finally {
      analytics.cancelInFlightReads();
      first.reset();
      await Promise.all(reads);
    }
    // Leaving the dashboard sends none of its queued reads.
    expect(sent).toHaveLength(4);
  });

  it("shows only the sent panels as running", async () => {
    holdReads();
    const all = analytics.fetchAll();
    try {
      expect(analytics.liveQuery.steps.filter((step) => step.running)).toHaveLength(3);
    } finally {
      analytics.cancelInFlightReads();
      await all;
    }
  });

  it("holds an opened Usage project to the same three", async () => {
    const { sent } = holdReads();
    try {
      usage.setOpenProject("pl1:sha256:alpha");
      expect(sent).toHaveLength(3);
      expect(usage.liveQuery.steps.map((step) => step.name)).toEqual([
        "summary",
        "attributionSummary",
        "comparison",
      ]);
      sent[2]!.resolve({});
      await vi.waitFor(() => expect(sent).toHaveLength(4));
    } finally {
      usage.cancelInFlightReads();
      usage.backToProjects();
    }
  });

  it("drops a failed Usage load's other reads", async () => {
    const { sent } = holdReads();
    const others = [Promise.withResolvers<void>(), Promise.withResolvers<void>()];
    const held = others.map((other) => panelReads.run(() => other.promise));
    const params = { from: "2024-01-01", to: "2024-01-31" };
    const load = usage.fetchSummary({ loadComparison: false, params, contextParams: params });
    const next = vi.fn(async () => {});
    try {
      expect(sent).toHaveLength(1);
      sent[0]!.reject(new Error("boom"));
      await load;
      expect(sent.slice(1).every((read) => read.signal.aborted)).toBe(true);
      const after = panelReads.run(next);
      await vi.waitFor(() => expect(next).toHaveBeenCalled());
      await after;
    } finally {
      usage.cancelInFlightReads();
      for (const other of others) other.resolve();
      await Promise.all(held);
    }
  });

  it("holds sidebar titles to the same three", async () => {
    const { sent, totals } = holdReads();
    const sidebar = createSessionsStore();
    const first = totals();
    const all = analytics.fetchAll();
    const load = first.load(window);
    const titles = sidebar.hydrateVisibleSessions(["a", "b", "c", "d"]);
    try {
      expect(sent).toHaveLength(3);
      expect(SessionsService.getApiV1SessionsById).not.toHaveBeenCalled();

      // Leaving the dashboard drops its queued reads and hands its places to the titles.
      analytics.cancelInFlightReads();
      first.reset();
      await Promise.all([all, load]);
      await vi.waitFor(() => expect(SessionsService.getApiV1SessionsById).toHaveBeenCalledTimes(3));
      expect(sent.filter((read) => !read.signal.aborted)).toHaveLength(3);

      sidebar.cancelRouteReads();
      await titles;
      expect(SessionsService.getApiV1SessionsById).toHaveBeenCalledTimes(3);
    } finally {
      analytics.cancelInFlightReads();
      sidebar.dispose();
    }
  });

  it("drops queued titles without waking queued dashboard reads", async () => {
    const { sent } = holdReads();
    const sidebar = createSessionsStore();
    const all = analytics.fetchAll();
    const titles = sidebar.hydrateVisibleSessions(["a", "b"]);
    try {
      sidebar.cancelRouteReads();
      await titles;
      expect(sent).toHaveLength(3);
    } finally {
      analytics.cancelInFlightReads();
      await all;
    }
  });

  it("sends waiting titles before waiting dashboard panels", async () => {
    const { sent } = holdReads();
    const sidebar = createSessionsStore();
    const all = analytics.fetchAll();
    const titles = sidebar.hydrateVisibleSessions(["a", "b"]);
    try {
      for (const panel of sent.slice(0, 2)) panel.resolve(makeVelocity());
      await vi.waitFor(() => expect(sent.length).toBeGreaterThanOrEqual(5));
      const ids = vi.mocked(SessionsService.getApiV1SessionsById).mock.calls.map(([p]) => p.id);
      expect(ids).toEqual(["a", "b"]);
    } finally {
      sidebar.cancelRouteReads();
      analytics.cancelInFlightReads();
      await Promise.all([all, titles]);
      sidebar.dispose();
    }
  });
});
