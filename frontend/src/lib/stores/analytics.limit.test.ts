import { describe, it, expect, vi } from "vite-plus/test";
import { analytics } from "./analytics.svelte.js";
import { OutcomeTotalsStore } from "./outcomeTotals.svelte.js";
import { createSessionsStore } from "./sessions.svelte.js";
import { AnalyticsService, SessionsService } from "../api/generated/index";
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
}));

const window = { since: "2024-01-01", until: "2024-01-31" };

// Every read stays in flight until the test resolves it or its signal aborts, as fetch does.
function holdReads() {
  const sent: (PromiseWithResolvers<unknown> & { signal: AbortSignal })[] = [];
  const hold = (_params: unknown, options?: { signal?: AbortSignal }) => {
    const read = { ...Promise.withResolvers<unknown>(), signal: options!.signal! };
    const abort = () => read.reject(new DOMException("aborted", "AbortError"));
    if (read.signal.aborted) abort();
    else read.signal.addEventListener("abort", abort, { once: true });
    sent.push(read);
    return read.promise;
  };
  for (const mock of Object.values(AnalyticsService))
    vi.mocked(mock as ReturnType<typeof vi.fn>).mockImplementation(hold);
  vi.mocked(SessionsService.getApiV1SessionsById).mockImplementation(hold as never);
  return { sent, totals: () => new OutcomeTotalsStore(hold as never) };
}

describe("dashboard slow reads", () => {
  it("sends three at a time, outcome totals included", async () => {
    const { sent, totals } = holdReads();
    const first = totals();
    const late = totals();
    const reads = [analytics.fetchAll(), first.load(window)];
    try {
      expect(sent).toHaveLength(3);
      // Starts a read between one finishing and the next queued one waking.
      void sent[0]!.promise.then(() => reads.push(late.load(window)));
      sent[0]!.resolve(makeVelocity());
      await vi.waitFor(() => expect(sent.length).toBeGreaterThan(3));
      expect(sent).toHaveLength(4);
    } finally {
      analytics.cancelInFlightReads();
      first.reset();
      late.reset();
      await Promise.all(reads);
    }
  });

  it("drops queued reads when the dashboard is left", async () => {
    const { sent } = holdReads();
    const all = analytics.fetchAll();

    analytics.cancelInFlightReads();
    await all;

    expect(sent).toHaveLength(3);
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
});
