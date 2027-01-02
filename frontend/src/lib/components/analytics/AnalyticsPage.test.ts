// @vitest-environment jsdom
import { afterEach, describe, expect, it, onTestFinished, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { analytics } from "../../stores/analytics.svelte.js";
import { outcomeTotals } from "../../stores/outcomeTotals.svelte.js";
import { analyticsPageDates } from "../../stores/analyticsPageDates.js";
import { insights } from "../../stores/insights.svelte.js";
import { router } from "../../stores/router.svelte.js";
import { sessions } from "../../stores/sessions.svelte.js";
import { settings } from "../../stores/settings.svelte.js";
import { sync } from "../../stores/sync.svelte.js";
import { ui } from "../../stores/ui.svelte.js";
import { yokedDates } from "../../stores/yokedDates.svelte.js";
import { branchFilterToken } from "../../branchFilters.js";
// @ts-ignore
import AnalyticsPage from "./AnalyticsPage.svelte";
// @ts-ignore
import QualityPage from "../quality/QualityPage.svelte";
import { requestUrl } from "../../test-support/request-url.js";
import { makeSummary } from "../../test-support/analytics.js";
import { AnalyticsService, MetadataService } from "../../api/generated/index.js";
import { ApiError, TransportError } from "../../api/runtime.js";
import { m, setLocale } from "../../i18n/index.js";

async function flushEffects() {
  await tick();
  await Promise.resolve();
  await tick();
}

async function selectRelativeRange(days: number) {
  const trigger = document.querySelector<HTMLButtonElement>(".kit-date-range-picker__trigger");
  expect(trigger).not.toBeNull();
  trigger!.click();
  await flushEffects();

  const preset = [...document.querySelectorAll<HTMLButtonElement>("button")].find(
    (button) => button.textContent?.trim() === `${days}d`,
  );
  expect(preset).not.toBeUndefined();
  preset!.click();
  await flushEffects();
}

let component: ReturnType<typeof mount> | undefined;

afterEach(() => {
  if (component) {
    unmount(component);
    component = undefined;
  }
  vi.restoreAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
  document.body.innerHTML = "";
  localStorage.clear();
  window.history.replaceState(null, "", "/");
  router.route = "sessions";
  router.params = {};
  router.sessionId = null;
  router.isRootPath = false;
  analytics.isPinned = false;
  analytics.windowDays = 365;
  analytics.granularity = "day";
  analytics.from = "";
  analytics.to = "";
  analytics.selectedDate = null;
  analytics.selectedActivityRange = null;
  analytics.activity = null;
  analytics.machine = "";
  analytics.model = "";
  analytics.termination = "";
  analytics.minUserMessages = 0;
  analytics.recentlyActive = false;
  outcomeTotals.reset();
  settings.githubConfigured = false;
  sync.serverVersion = null;
  analytics.selectedWeekHours = new Set();
  sessions.filters.date = "";
  sessions.loading = false;
  sessions.filters.dateFrom = "";
  sessions.filters.dateTo = "";
  sessions.filters.machine = "";
  sessions.filters.branch = "";
  analytics.branch = "";
  yokedDates.setEnabled(false);
  analyticsPageDates.clear();
  ui.sidebarOpen = true;
  ui.isMobileViewport = false;
});

it.each(["sessions", "quality"] as const)(
  "refreshes %s when Hide unknown changes",
  async (route) => {
    const dashboard = vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    const quality = vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(insights, "load").mockResolvedValue();
    analytics.applyRollingWindow(365);
    router.route = route;
    router.isRootPath = false;
    sessions.loading = false;
    sessions.filters.excludeProjects = ["alpha"];
    component =
      route === "sessions"
        ? mount(AnalyticsPage, { target: document.body })
        : mount(QualityPage, { target: document.body });
    await flushEffects();
    const fetch = route === "sessions" ? dashboard : quality;
    fetch.mockClear();
    try {
      sessions.filters.hideUnknownProject = true;
      await flushEffects();
      expect(fetch).toHaveBeenCalled();
      expect(analytics.filterParams()).toMatchObject({ exclude_project: "unknown" });
      expect(analytics.filterParams({ includeProject: false })).toMatchObject({
        exclude_project: "unknown",
      });

      fetch.mockClear();
      sessions.filters.hideUnknownProject = false;
      await flushEffects();
      expect(fetch).toHaveBeenCalled();
      expect(analytics.filterParams()).not.toHaveProperty("exclude_project");

      sessions.filters.hideUnknownProject = true;
      sessions.filters.project = "unknown";
      await flushEffects();
      expect(analytics.filterParams()).toMatchObject({ project: "unknown" });
      expect(analytics.filterParams()).not.toHaveProperty("exclude_project");
    } finally {
      sessions.filters.hideUnknownProject = false;
      sessions.filters.project = "";
      sessions.filters.excludeProjects = [];
      await flushEffects();
    }
  },
);

describe("AnalyticsPage grouped model filter", () => {
  it("keeps a saved variant's group available after clearing an empty period", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(outcomeTotals, "load").mockResolvedValue();
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    analytics.model = "claude-opus-4-20250514";
    analytics.summary = {
      total_sessions: 0,
      total_messages: 0,
      total_output_tokens: 0,
      token_reporting_sessions: 0,
      models: [],
      model_aliases: { "claude-opus-4-20250514": "claude-4" },
      active_projects: 0,
      active_days: 0,
      avg_messages: 0,
      median_messages: 0,
      p90_messages: 0,
      most_active_project: "",
      concentration: 0,
      agents: {},
    };
    sessions.loading = false;
    router.route = "sessions";
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    document
      .querySelector<HTMLButtonElement>('button[aria-label="Model: claude-opus-4-20250514"]')!
      .click();
    await flushEffects();
    const groupRow = () =>
      [...document.querySelectorAll<HTMLButtonElement>(".kit-filter-dropdown__item")].find(
        (row) =>
          row.querySelector(".kit-filter-dropdown__label")?.textContent?.trim() === "claude-4",
      );
    const rows = [...document.querySelectorAll<HTMLButtonElement>(".kit-filter-dropdown__item")];
    const groups = rows.filter(
      (row) => row.querySelector(".kit-filter-dropdown__label")?.textContent?.trim() === "claude-4",
    );
    expect(rows).toHaveLength(2);
    expect(groups).toHaveLength(1);
    expect(groupRow()!.querySelector(".kit-filter-dropdown__check.on")).not.toBeNull();
    expect(groupRow()!.getAttribute("title")).toBe("claude-opus-4-20250514");
    groupRow()!.click();
    await flushEffects();
    expect(analytics.model).toBe("");
    expect(groupRow()).toBeDefined();
  });
});

describe("AnalyticsPage outcome window", () => {
  async function start(backendAvailable: boolean | null = true) {
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const load = vi.spyOn(outcomeTotals, "load").mockResolvedValue();
    settings.githubConfigured = true;
    sync.serverVersion =
      backendAvailable === null
        ? null
        : {
            version: "test",
            commit: "test",
            build_date: "",
            api_version: 10,
            data_version: 1,
            insight_generation_available: false,
            friction_available: false,
            friction_build_allowed: false,
            session_stats_available: backendAvailable,
            kata_available: false,
          };
    router.route = "sessions";
    router.isRootPath = false;
    router.params = { date_from: "2026-03-01", date_to: "2026-03-31" };
    analytics.from = "2026-03-01";
    analytics.to = "2026-03-31";
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    return load;
  }

  it("excludes unknown projects from outcomes only while Hide unknown applies", async () => {
    const load = await start();
    try {
      sessions.filters.hideUnknownProject = true;
      await flushEffects();
      expect(load).toHaveBeenLastCalledWith(
        expect.objectContaining({ excludeProject: ["unknown"] }),
      );

      sessions.filters.project = "unknown";
      await flushEffects();
      expect(load).toHaveBeenLastCalledWith(
        expect.objectContaining({ includeProject: ["unknown"], excludeProject: undefined }),
      );
    } finally {
      sessions.filters.hideUnknownProject = false;
      sessions.filters.project = "";
      await flushEffects();
    }
  });

  it.each([false, null])(
    "skips outcome requests until backend support is known (%s)",
    async (available) => {
      const load = await start(available);
      expect(load).not.toHaveBeenCalled();
      expect(document.querySelector(".outcome-load-prs")).toBeNull();
      expect(document.querySelector(".outcome-container")?.textContent).toContain(
        available === false
          ? "Outcome totals are unavailable on this backend."
          : "Reading git history...",
      );
      analytics.selectedDate = "2026-03-08";
      document.querySelector<HTMLButtonElement>('button[aria-label="Refresh analytics"]')!.click();
      await flushEffects();
      expect(load).not.toHaveBeenCalled();

      sync.serverVersion = {
        version: "test",
        commit: "test",
        build_date: "",
        api_version: 10,
        data_version: 1,
        insight_generation_available: false,
        friction_available: false,
        friction_build_allowed: false,
        session_stats_available: true,
        kata_available: false,
        read_only: true,
      };
      await flushEffects();
      expect(load).toHaveBeenCalledTimes(1);
      expect(document.querySelector(".outcome-load-prs")).not.toBeNull();
    },
  );

  it("updates the PR action when GitHub configuration changes", async () => {
    await start();
    settings.githubConfigured = false;
    await flushEffects();
    expect(document.querySelector(".outcome-container")?.textContent).toContain(
      "Add a GitHub token",
    );
    expect(document.querySelector(".outcome-load-prs")).toBeNull();
    settings.githubConfigured = true;
    await flushEffects();
    expect(document.querySelector(".outcome-load-prs")).not.toBeNull();
  });

  it("sends one pull-request request when the token arrives and totals load", async () => {
    const load = await start();
    load.mockRestore();
    settings.githubConfigured = false;
    await flushEffects();
    const fetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (url) =>
      Response.json({
        outcome_stats: {
          repos_active: 1,
          commits: 2,
          loc_added: 3,
          loc_removed: 0,
          files_changed: 1,
          ...(requestUrl(url).includes("include_github_outcomes=true")
            ? { prs_opened: 7, prs_merged: 5 }
            : {}),
        },
      }),
    );

    settings.githubConfigured = true;
    await flushEffects();
    document.querySelector<HTMLButtonElement>(".outcome-load-prs")!.click();

    await vi.waitFor(() =>
      expect(document.querySelector(".outcome-container")?.textContent).toContain(
        "Pull requests opened",
      ),
    );
    expect(
      fetch.mock.calls
        .map(([url]) => requestUrl(url))
        .filter((url) => url.includes("include_github_outcomes=true")),
    ).toHaveLength(1);
  });

  it.each([
    { unsupported: false, requestedPRs: false, gitLoads: 1 },
    { unsupported: true, requestedPRs: false, gitLoads: 0 },
    { unsupported: false, requestedPRs: true, gitLoads: 0 },
  ])(
    "refresh reloads only unrequested Git totals: %o",
    async ({ unsupported, requestedPRs, gitLoads }) => {
      const load = await start();
      const loadPRs = vi.spyOn(outcomeTotals, "loadWithPullRequests").mockResolvedValue();
      if (unsupported) analytics.model = "demo-model";
      await flushEffects();
      load.mockClear();
      outcomeTotals.includePullRequests = requestedPRs;
      if (requestedPRs) {
        outcomeTotals.stats = {
          repos_active: 1,
          commits: 2,
          loc_added: 3,
          loc_removed: 0,
          files_changed: 1,
          prs_opened: 0,
          prs_merged: 0,
        };
        expect(outcomeTotals.pullRequestLookupFailed).toBe(false);
      }
      document.querySelector<HTMLButtonElement>('button[aria-label="Refresh analytics"]')!.click();
      await flushEffects();
      expect(load).toHaveBeenCalledTimes(gitLoads);
      expect(loadPRs).not.toHaveBeenCalled();
    },
  );

  it.each(["transport error", "skipped PR", "skipped author", "absent totals"])(
    "refresh reloads Git totals after a failed pull request lookup and restores the button (%s)",
    async (failure) => {
      const initialLoad = await start();
      initialLoad.mockRestore();
      const load = vi.spyOn(outcomeTotals, "load");
      const lookup = vi.spyOn(outcomeTotals, "loadWithPullRequests");
      const fetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (url) => {
        if (requestUrl(url).includes("include_github_outcomes=true")) {
          if (failure === "transport error") throw new Error("Pull request lookup failed");
          return Response.json({
            outcome_stats: {
              repos_active: 1,
              commits: 2,
              loc_added: 3,
              loc_removed: 0,
              files_changed: 1,
              prs_opened: failure === "absent totals" ? undefined : 0,
              prs_merged: failure === "absent totals" ? undefined : 0,
              skipped:
                failure === "absent totals"
                  ? []
                  : [
                      {
                        repo: "example",
                        op: failure === "skipped author" ? "author" : "pr",
                        reason: "GitHub lookup failed",
                      },
                    ],
            },
          });
        }
        return Response.json({
          outcome_stats: {
            repos_active: 1,
            commits: 2,
            loc_added: 3,
            loc_removed: 0,
            files_changed: 1,
          },
        });
      });
      document.querySelector<HTMLButtonElement>(".outcome-load-prs")!.click();
      expect(outcomeTotals.pullRequestLookupFailed).toBe(false);
      await lookup.mock.results[0]!.value;
      await flushEffects();
      expect(outcomeTotals.error).toBe(
        failure === "transport error" ? "Pull request lookup failed" : null,
      );
      expect(document.querySelector(".outcome-load-prs")).toBeNull();

      document.querySelector<HTMLButtonElement>('button[aria-label="Refresh analytics"]')!.click();
      await flushEffects();
      expect(load).toHaveBeenCalledTimes(1);
      await load.mock.results[0]!.value;
      await flushEffects();
      expect(fetch).toHaveBeenCalledTimes(2);
      expect(requestUrl(fetch.mock.calls[1]![0])).toContain("include_github_outcomes=false");
      expect(outcomeTotals.stats?.commits).toBe(2);
      expect(outcomeTotals.error).toBeNull();
      expect(document.querySelector(".outcome-load-prs")).not.toBeNull();
    },
  );

  it("passes the current outcome window to Retry", async () => {
    const load = await start();
    const retry = vi.spyOn(outcomeTotals, "retry").mockResolvedValue();
    outcomeTotals.error = "Outcome request timed out";
    await flushEffects();
    document.querySelector<HTMLButtonElement>(".outcome-container .load-error button")!.click();
    expect(retry).toHaveBeenCalledExactlyOnceWith(load.mock.calls[0]![0]);
  });

  it("uses local days for the range and follows selected days and activity ranges", async () => {
    vi.stubEnv("TZ", "America/New_York");
    const load = await start();
    expect(load).toHaveBeenLastCalledWith(
      expect.objectContaining({
        since: "2026-03-01T05:00:00.000Z",
        until: "2026-04-01T04:00:00.000Z",
      }),
    );

    analytics.selectedDate = "2026-03-08";
    await flushEffects();
    expect(load).toHaveBeenLastCalledWith(
      expect.objectContaining({
        since: "2026-03-08T05:00:00.000Z",
        until: "2026-03-09T04:00:00.000Z",
      }),
    );

    analytics.selectedDate = null;
    analytics.selectedActivityRange = { from: "2026-03-09", to: "2026-03-15" };
    await flushEffects();
    expect(load).toHaveBeenLastCalledWith(
      expect.objectContaining({
        since: "2026-03-09T04:00:00.000Z",
        until: "2026-03-16T04:00:00.000Z",
      }),
    );

    analytics.selectedActivityRange = null;
    await flushEffects();
    expect(load).toHaveBeenLastCalledWith(
      expect.objectContaining({
        since: "2026-03-01T05:00:00.000Z",
        until: "2026-04-01T04:00:00.000Z",
      }),
    );
  });

  it.each([
    ["branch", branchFilterToken("pl1:sha256:alpha", "main"), ""],
    ["machine", "demo-machine", ""],
    ["model", "demo-model", ""],
    ["termination", "completed", ""],
    ["minUserMessages", 2, 0],
    ["recentlyActive", true, false],
    ["selectedWeekHours", new Set([0]), new Set<number>()],
  ] as const)(
    "withholds totals while %s is active and reloads when cleared",
    async (key, value, cleared) => {
      const load = await start();
      load.mockClear();
      Object.assign(analytics, { [key]: value });
      await flushEffects();
      expect(document.querySelector(".outcome-empty")?.textContent).toContain(
        "Clear branch, machine, model",
      );
      expect(load).not.toHaveBeenCalled();

      Object.assign(analytics, { [key]: cleared });
      await flushEffects();
      expect(load).toHaveBeenCalledTimes(1);
      expect(document.querySelector(".outcome-load-prs")).not.toBeNull();
    },
  );
});

describe("AnalyticsPage initial load", () => {
  it("loads unfiltered analytics while machine metadata is pending", async () => {
    const fetch = vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const metadata =
      Promise.withResolvers<Awaited<ReturnType<typeof MetadataService.getApiV1Machines>>>();
    vi.spyOn(MetadataService, "getApiV1Machines").mockReturnValue(metadata.promise);
    router.isRootPath = true;
    router.params = {};
    sessions.initFromParams(router.params);
    component = mount(AnalyticsPage, { target: document.body });

    try {
      await flushEffects();
      expect(sessions.filters.machine).toBe("");
      expect(sessions.machineFilterPending).toBe(false);
      expect(fetch).toHaveBeenCalledTimes(1);
    } finally {
      metadata.resolve({
        machines: [],
        resolved_machines: [],
        machine_labels: {},
        machine_aliases: {},
      });
      await sessions.loadMachines();
    }
  });

  it("loads analytics once with the resolved machine from a label deep link", async () => {
    const requests: string[] = [];
    vi.spyOn(analytics, "fetchAll").mockImplementation(async () => {
      requests.push(analytics.machine);
    });
    vi.spyOn(sessions, "load").mockResolvedValue();
    const metadata =
      Promise.withResolvers<Awaited<ReturnType<typeof MetadataService.getApiV1Machines>>>();
    vi.spyOn(MetadataService, "getApiV1Machines").mockReturnValue(metadata.promise);
    router.isRootPath = false;
    router.params = { machine: "Workstation", date_from: "2026-03-01", date_to: "2026-03-31" };
    sessions.initFromParams(router.params);
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    metadata.resolve({
      machines: ["id-a"],
      resolved_machines: ["id-a"],
      machine_labels: { "id-a": "Workstation" },
      machine_aliases: {},
    });
    await sessions.loadMachines();
    await flushEffects();

    expect(requests).toEqual(["id-a"]);
  });

  async function start() {
    vi.useFakeTimers();
    const fetch = vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    router.isRootPath = true;
    sessions.loading = true;
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    return fetch;
  }

  it("withholds first load while the sidebar index is in flight", async () => {
    analytics.granularity = "day";
    const activity = vi.spyOn(analytics, "fetchActivity").mockResolvedValue("ok");
    const fetch = await start();
    expect(fetch).not.toHaveBeenCalled();
    expect(analytics.granularity).toBe("week");
    expect(activity).not.toHaveBeenCalled();
  });

  it("releases exactly once after sidebar loading clears", async () => {
    const fetch = await start();
    sessions.loading = false;
    await flushEffects();
    expect(fetch).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(0);
    expect(fetch).toHaveBeenCalledTimes(1);
    sessions.loading = true;
    await flushEffects();
    sessions.loading = false;
    await flushEffects();
    await vi.advanceTimersByTimeAsync(2000);
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it("refreshes immediately while deferred without a second fetch", async () => {
    const fetch = await start();
    document.querySelector<HTMLButtonElement>('button[aria-label="Refresh analytics"]')!.click();
    expect(fetch).toHaveBeenCalledTimes(1);
    sessions.loading = false;
    await flushEffects();
    await vi.advanceTimersByTimeAsync(2000);
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it("cancels the deferred load before a range change fetch", async () => {
    const fetch = await start();
    await selectRelativeRange(30);
    expect(fetch).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(2000);
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it("fails open at exactly 2000 ms", async () => {
    const fetch = await start();
    await vi.advanceTimersByTimeAsync(1999);
    expect(fetch).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it.each([true, false])(
    "unmount cancels pending load and reads with loading=%s",
    async (loading) => {
      const fetch = await start();
      const cancel = vi.spyOn(analytics, "cancelInFlightReads");
      sessions.loading = loading;
      await flushEffects();
      await unmount(component!);
      component = undefined;
      await vi.advanceTimersByTimeAsync(2000);
      expect(fetch).not.toHaveBeenCalled();
      expect(cancel).toHaveBeenCalledTimes(1);
    },
  );
});

describe("AnalyticsPage sidebar controls", () => {
  it("places the desktop expand control to the left of the relocated filter", async () => {
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    ui.sidebarOpen = false;
    ui.isMobileViewport = false;

    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    const anchor = document.querySelector<HTMLElement>(".toolbar-filter-anchor");
    const expandButton = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Open sidebar"]',
    );
    const filterButton = anchor?.querySelector<HTMLButtonElement>(".filter-btn");

    expect(anchor).not.toBeNull();
    expect(expandButton).not.toBeNull();
    expect(filterButton).not.toBeNull();
    expect(expandButton?.nextElementSibling).toBe(filterButton);
    expect(expandButton?.title).toBe("Toggle sidebar (b)");

    expandButton!.click();
    await flushEffects();

    expect(ui.sidebarOpen).toBe(true);
  });

  it("leaves collapsed mobile sidebar controls in the title bar", async () => {
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    ui.sidebarOpen = false;
    ui.isMobileViewport = true;

    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    expect(document.querySelector(".toolbar-filter-anchor")).toBeNull();
    expect(document.querySelector('button[aria-label="Open sidebar"]')).toBeNull();
  });
});

describe("AnalyticsPage refresh behavior", () => {
  it("preserves an end-only session filter on refresh", async () => {
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const to = "2026-12-10";
    window.history.replaceState(null, "", `/sessions?date_to=${to}`);
    router.isRootPath = false;
    router.params = { date_to: to };
    sessions.filters.dateTo = to;
    analytics.from = "2026-11-01";
    analytics.to = "2026-12-01";
    yokedDates.setEnabled(true);
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    document.querySelector<HTMLButtonElement>('button[aria-label="Refresh analytics"]')!.click();
    await flushEffects();

    expect(router.params).toEqual({ date_to: to });
    expect(sessions.filters.dateFrom).toBe("");
    expect(sessions.filters.dateTo).toBe(to);
  });

  it("does not rematerialize rolling dates after cleared session date params", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-06-20T12:00:00"));
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();

    window.history.replaceState(
      null,
      "",
      "/sessions?window_days=30&date_from=2026-05-21&date_to=2026-06-20",
    );
    router.route = "sessions";
    router.sessionId = null;
    router.params = {
      window_days: "30",
      date_from: "2026-05-21",
      date_to: "2026-06-20",
    };
    analytics.windowDays = 30;
    analytics.isPinned = false;
    analytics.from = "2026-05-21";
    analytics.to = "2026-06-20";
    sessions.filters.date = "";
    sessions.filters.dateFrom = "2026-05-21";
    sessions.filters.dateTo = "2026-06-20";
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-05-21",
      to: "2026-06-20",
      mode: "rolling",
      windowDays: 30,
    });

    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    sessions.filters.date = "";
    sessions.filters.dateFrom = "";
    sessions.filters.dateTo = "";
    router.params = {};
    await flushEffects();

    expect(sessions.filters.date).toBe("");
    expect(sessions.filters.dateFrom).toBe("");
    expect(sessions.filters.dateTo).toBe("");
    expect(yokedDates.range).toBeNull();

    unmount(component);
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    const refresh = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Refresh analytics"]',
    );
    expect(refresh).not.toBeNull();
    refresh!.click();
    await flushEffects();

    expect(sessions.filters.date).toBe("");
    expect(sessions.filters.dateFrom).toBe("");
    expect(sessions.filters.dateTo).toBe("");
    expect(yokedDates.range).toBeNull();
  });

  it("updates analytics dates and re-fetches when rolling dates advance past midnight", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-06-10T23:55:00"));
    const fetchAll = vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();

    window.history.replaceState(
      null,
      "",
      "/sessions?window_days=7&date_from=2026-06-04&date_to=2026-06-10",
    );
    router.route = "sessions";
    router.sessionId = null;
    router.isRootPath = false;
    router.params = {
      window_days: "7",
      date_from: "2026-06-04",
      date_to: "2026-06-10",
    };
    analytics.windowDays = 7;
    analytics.isPinned = false;
    analytics.from = "2026-06-04";
    analytics.to = "2026-06-10";
    sessions.applyPanelDateFilters({ date_from: "2026-06-04", date_to: "2026-06-10" }, 7);

    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    fetchAll.mockClear();

    vi.setSystemTime(new Date("2026-06-11T00:05:00"));
    router.params = {
      window_days: "7",
      date_from: "2026-06-05",
      date_to: "2026-06-11",
    };
    await flushEffects();

    expect(analytics.from).toBe("2026-06-05");
    expect(analytics.to).toBe("2026-06-11");
    expect(fetchAll).toHaveBeenCalledTimes(1);
  });

  it("advances a restored rolling seed to the current day", async () => {
    const analyticsFetchStates: Array<{
      isPinned: boolean;
      windowDays: number;
      from: string;
      to: string;
    }> = [];
    const sessionLoadStates: typeof analyticsFetchStates = [];
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-06-20T12:00:00"));
    vi.spyOn(analytics, "fetchAll").mockImplementation(() => {
      analyticsFetchStates.push({
        isPinned: analytics.isPinned,
        windowDays: analytics.windowDays,
        from: analytics.from,
        to: analytics.to,
      });
      return Promise.resolve();
    });
    vi.spyOn(sessions, "load").mockImplementation(() => {
      sessionLoadStates.push({
        isPinned: analytics.isPinned,
        windowDays: analytics.windowDays,
        from: analytics.from,
        to: analytics.to,
      });
      return Promise.resolve();
    });
    router.route = "sessions";
    router.params = {};
    analytics.windowDays = 365;
    analytics.isPinned = false;
    analytics.from = "2025-06-21";
    analytics.to = "2026-06-20";
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-05-22",
      to: "2026-06-20",
      mode: "rolling",
      windowDays: 30,
    });
    vi.setSystemTime(new Date("2026-06-21T12:00:00"));

    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    expect(analytics.isPinned).toBe(false);
    expect(analytics.windowDays).toBe(30);
    expect(analytics.from).toBe("2026-05-23");
    expect(analytics.to).toBe("2026-06-21");
    expect(sessions.filters.dateFrom).toBe("2026-05-23");
    expect(sessions.filters.dateTo).toBe("2026-06-21");
    expect(router.params).toMatchObject({
      window_days: "30",
      date_from: "2026-05-23",
      date_to: "2026-06-21",
    });
    expect(analyticsFetchStates[0]).toEqual({
      isPinned: false,
      windowDays: 30,
      from: "2026-05-23",
      to: "2026-06-21",
    });
    expect(sessionLoadStates[0]).toEqual({
      isPinned: false,
      windowDays: 30,
      from: "2026-05-23",
      to: "2026-06-21",
    });
  });

  it("retains independent Sessions and Quality ranges when linking is disabled", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-07-10T12:00:00"));
    vi.stubGlobal(
      "ResizeObserver",
      class {
        constructor(private callback: ResizeObserverCallback) {}
        observe(target: Element) {
          this.callback(
            [
              {
                target,
                contentRect: {
                  width: 600,
                  height: 200,
                  x: 0,
                  y: 0,
                  top: 0,
                  left: 0,
                  right: 600,
                  bottom: 200,
                  toJSON: () => ({}),
                },
              } as ResizeObserverEntry,
            ],
            this as unknown as ResizeObserver,
          );
        }
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(insights, "load").mockResolvedValue();

    analytics.applyRollingWindow(365);
    router.route = "sessions";
    router.params = {};
    yokedDates.setEnabled(false);

    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    await selectRelativeRange(30);
    expect(analytics.windowDays).toBe(30);

    unmount(component);
    component = undefined;
    router.navigate("quality");
    component = mount(QualityPage, { target: document.body });
    await flushEffects();

    expect(analytics.windowDays).toBe(365);
    await selectRelativeRange(7);
    expect(analytics.windowDays).toBe(7);

    unmount(component);
    component = undefined;
    router.navigate("sessions");
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    expect(analytics.windowDays).toBe(30);

    unmount(component);
    component = undefined;
    router.navigate("quality");
    component = mount(QualityPage, { target: document.body });
    await flushEffects();

    expect(analytics.windowDays).toBe(7);
  });

  it("mirrors the sidebar branch filter into the analytics store", async () => {
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();

    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();

    sessions.filters.branch = "proj-amain";
    await flushEffects();

    expect(analytics.branch).toBe("proj-amain");

    sessions.filters.branch = "";
    await flushEffects();

    expect(analytics.branch).toBe("");
  });

  it("uses an Activity brush as a Sessions filter without replacing the chart window", async () => {
    vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(600);
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    const loadSessions = vi.spyOn(sessions, "load").mockResolvedValue();
    const from = "2026-08-01";
    const to = "2026-08-10";
    window.history.replaceState(null, "", `/sessions?date_from=${from}&date_to=${to}`);
    router.isRootPath = false;
    router.params = { date_from: from, date_to: to };
    analytics.from = from;
    analytics.to = to;
    analytics.isPinned = true;
    analytics.granularity = "day";
    analytics.selectedActivityRange = null;
    analytics.errors.activity = null;
    sessions.filters.dateFrom = from;
    sessions.filters.dateTo = to;
    analytics.activity = {
      granularity: "day",
      series: Array.from({ length: 10 }, (_, index) => ({
        date: `2026-08-${String(index + 1).padStart(2, "0")}`,
        sessions: 1,
        messages: 2,
        user_messages: 1,
        assistant_messages: 1,
        tool_calls: 0,
        thinking_messages: 0,
        by_agent: {},
      })),
    };

    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    await vi.waitFor(() => {
      expect(document.querySelector(".lc-brush-context")).not.toBeNull();
    });
    const brush = document.querySelector<HTMLElement>(".lc-brush-context");
    expect(brush).not.toBeNull();
    vi.spyOn(brush!, "getBoundingClientRect").mockReturnValue({
      x: 0,
      y: 0,
      left: 0,
      top: 0,
      right: 552,
      bottom: 124,
      width: 552,
      height: 124,
      toJSON: () => ({}),
    });
    brush!.dispatchEvent(
      new MouseEvent("pointerdown", {
        bubbles: true,
        clientX: 120,
        clientY: 40,
      }),
    );
    window.dispatchEvent(
      new MouseEvent("pointermove", {
        bubbles: true,
        clientX: 300,
        clientY: 40,
      }),
    );
    brush!.dispatchEvent(
      new MouseEvent("pointerup", {
        bubbles: true,
        clientX: 300,
        clientY: 40,
      }),
    );
    await flushEffects();

    expect(analytics.from).toBe(from);
    expect(analytics.to).toBe(to);
    expect(sessions.listDays).toEqual({ from: "2026-08-03", to: "2026-08-06" });
    expect([sessions.filters.dateFrom, sessions.filters.dateTo]).toEqual([from, to]);
    expect(router.params).toEqual({ date_from: from, date_to: to });
    expect(loadSessions).toHaveBeenCalled();
  });

  it.each([
    ["succeeds", true],
    ["fails", false],
  ])("exports the selected day when its Activity read %s", async (_name, succeeds) => {
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    const day = {
      date: "2026-08-03",
      sessions: 7,
      messages: 9,
      user_messages: 4,
      assistant_messages: 5,
      tool_calls: 2,
      thinking_messages: 1,
      by_agent: {},
    };
    let finish!: () => void;
    const activity = vi.spyOn(AnalyticsService, "getApiV1AnalyticsActivity").mockReturnValue(
      new Promise((resolve, reject) => {
        finish = () =>
          succeeds ? resolve({ granularity: "day", series: [day] }) : reject(new Error("boom"));
      }),
    );
    let csv: Blob | undefined;
    let filename = "";
    vi.stubGlobal(
      "URL",
      Object.assign(class extends URL {}, {
        createObjectURL: (blob: Blob) => {
          csv = blob;
          return "blob:csv";
        },
        revokeObjectURL: () => {},
      }),
    );
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
      this: HTMLAnchorElement,
    ) {
      filename = this.download;
    });
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    analytics.activity = { granularity: "day", series: [{ ...day, date: "2026-08-01" }] };
    analytics.summary = makeSummary();
    analytics.selectedDate = "2026-08-03";

    const button = document.querySelector<HTMLButtonElement>(".export-btn")!;
    analytics.querying.activity = false;
    analytics.querying.summary = true;
    await flushEffects();
    expect(button.disabled).toBe(true);
    analytics.querying.summary = false;
    await flushEffects();

    activity.mockClear();
    button.click();
    await flushEffects();
    button.click();
    expect(activity).toHaveBeenCalledTimes(1);
    analytics.selectedDate = "2026-08-04";
    finish();
    await vi.waitFor(() => expect(csv).toBeDefined());

    expect(activity.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ from: "2026-08-03", to: "2026-08-03", granularity: "day" }),
    );
    expect(filename).toBe("analytics-2026-08-03-to-2026-08-03.csv");
    const text = await csv!.text();
    expect(text).toContain("Summary");
    expect(text).not.toContain("2026-08-01");
    expect(text.includes("2026-08-03,7,9")).toBe(succeeds);
    expect(text.includes("Activity\nNot included")).toBe(!succeeds);
    await vi.waitFor(() => expect(button.disabled).toBe(false));
  });

  it("names and fills a CSV export with the selected date range", async () => {
    const activity = vi
      .spyOn(AnalyticsService, "getApiV1AnalyticsActivity")
      .mockResolvedValue({ granularity: "day", series: [] });
    vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:csv");
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
    let filename = "";
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
      this: HTMLAnchorElement,
    ) {
      filename = this.download;
    });
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    analytics.summary = makeSummary();
    analytics.selectedActivityRange = { from: "2026-08-03", to: "2026-08-06" };
    for (const panel of Object.keys(analytics.querying)) {
      analytics.querying[panel as keyof typeof analytics.querying] = false;
    }
    await flushEffects();

    activity.mockClear();
    document.querySelector<HTMLButtonElement>(".export-btn")!.click();
    await vi.waitFor(() => expect(filename).toBe("analytics-2026-08-03-to-2026-08-06.csv"));
    expect(activity.mock.calls.map(([params]) => params)).toContainEqual(
      expect.objectContaining({ from: "2026-08-03", to: "2026-08-06", granularity: "day" }),
    );
  });

  it.each([
    ["/sessions", false],
    ["/", true],
  ])("reloads when the sidebar clears the selected day on %s", async (_path, isRootPath) => {
    router.route = "sessions";
    router.isRootPath = isRootPath;
    const fetchAll = vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    for (const panel of [
      "Summary",
      "Projects",
      "SessionShape",
      "Velocity",
      "Tools",
      "Skills",
      "TopSessions",
      "Signals",
    ] as const) {
      vi.spyOn(analytics, `fetch${panel}`).mockResolvedValue("ok");
    }
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    analytics.selectDate("2026-08-03");
    await flushEffects();
    expect(analytics.selectedDate).toBe("2026-08-03");
    fetchAll.mockClear();

    sessions.clearSessionFilters();
    await flushEffects();

    expect(analytics.selectedDate).toBeNull();
    expect(fetchAll).toHaveBeenCalled();
  });

  it("keeps requested GitHub totals through automatic refresh", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const panels = vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    let resolvePRs!: (value: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      resolvePRs = resolve;
    });
    const statsRequests: { url: string; signal: AbortSignal | null | undefined }[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (url, options) => {
      if (!requestUrl(url).includes("/api/v1/session-stats"))
        return Response.json({ models: [], agents: [] });
      statsRequests.push({ url: requestUrl(url), signal: options?.signal });
      if (requestUrl(url).includes("include_github_outcomes=true")) return pending;
      return Response.json({
        outcome_stats: {
          repos_active: 1,
          commits: 2,
          loc_added: 3,
          loc_removed: 0,
          files_changed: 1,
        },
      });
    });
    settings.githubConfigured = true;
    sync.serverVersion = {
      version: "test",
      commit: "test",
      build_date: "",
      api_version: 10,
      data_version: 1,
      insight_generation_available: false,
      friction_available: false,
      friction_build_allowed: false,
      session_stats_available: true,
      kata_available: false,
    };
    router.params = { date_from: "2026-03-01", date_to: "2026-03-31" };
    analytics.from = "2026-03-01";
    analytics.to = "2026-03-31";
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    statsRequests.length = 0;
    const lookup = vi.spyOn(outcomeTotals, "loadWithPullRequests");
    document.querySelector<HTMLButtonElement>(".outcome-load-prs")!.click();
    await flushEffects();
    expect(statsRequests).toHaveLength(1);
    const signal = statsRequests[0]!.signal;
    expect(signal).toBeDefined();
    expect(statsRequests[0]!.url).toContain("include_github_outcomes=true");
    const beforeRefresh = panels.mock.calls.length;
    await vi.advanceTimersByTimeAsync(5 * 60 * 1000);
    await flushEffects();
    expect(panels).toHaveBeenCalledTimes(beforeRefresh + 1);
    expect(statsRequests).toHaveLength(1);
    expect(signal?.aborted).toBe(false);
    resolvePRs(
      Response.json({
        outcome_stats: {
          repos_active: 1,
          commits: 2,
          loc_added: 3,
          loc_removed: 0,
          files_changed: 1,
          prs_opened: 7,
          prs_merged: 5,
        },
      }),
    );
    await lookup.mock.results[0]!.value;
    await flushEffects();
    const showsOpenedPRs = () =>
      [...document.querySelectorAll(".outcome-card")].some(
        (card) =>
          card.textContent?.includes("7") && card.textContent?.includes("Pull requests opened"),
      );
    expect(outcomeTotals.stats?.prs_opened).toBe(7);
    expect(showsOpenedPRs()).toBe(true);
    await vi.advanceTimersByTimeAsync(5 * 60 * 1000);
    await flushEffects();
    expect(panels).toHaveBeenCalledTimes(beforeRefresh + 2);
    expect(statsRequests).toHaveLength(1);
    expect(showsOpenedPRs()).toBe(true);
  });
});

describe("AnalyticsPage failed load", () => {
  const panels = [
    "Summary",
    "Activity",
    "Heatmap",
    "Projects",
    "HourOfWeek",
    "Sessions",
    "Velocity",
    "Tools",
    "Skills",
    "TopSessions",
    "Signals",
  ] as const;
  // Bound before start() replaces fetchAll with a spy.
  const readAll = analytics.fetchAll.bind(analytics);

  afterEach(() => {
    for (const key of Object.keys(analytics.errors) as (keyof typeof analytics.errors)[]) {
      analytics[key] = null;
      analytics.errors[key] = null;
    }
  });

  async function start() {
    const refetch = vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    component = mount(AnalyticsPage, { target: document.body });
    await flushEffects();
    return refetch;
  }

  /** Reads the GitHub totals through their store, failing the request with the error. */
  async function failTotals(error: Error) {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        if (error instanceof ApiError) {
          return Response.json({ error: error.message }, { status: error.status });
        }
        throw error.cause;
      }),
    );
    await outcomeTotals.load({ since: "2026-03-01", until: "2026-03-31" });
  }

  function rejectPanels(error: Error) {
    for (const panel of panels) {
      vi.spyOn(AnalyticsService, `getApiV1Analytics${panel}`).mockRejectedValue(error);
    }
  }

  /** Fails every dashboard read, and the GitHub totals, the same way. */
  async function reject(error: Error) {
    rejectPanels(error);
    await failTotals(error);
  }

  async function fail(error: Error = new ApiError(500, "boom")) {
    await reject(error);
    await readAll();
    await flushEffects();
  }

  const message = () => document.querySelector(".analytics-unavailable");
  const tryAgain = () =>
    [...document.querySelectorAll("button")].find(
      (button) => button.textContent?.trim() === "Try again",
    )!;

  it("keeps the charts when two panels fail while the rest still load", async () => {
    await start();
    const pending = Promise.withResolvers<never>();
    onTestFinished(async () => {
      analytics.cancelInFlightReads();
      pending.reject(new DOMException("Aborted", "AbortError"));
      await reading;
    });
    for (const panel of panels) {
      vi.spyOn(AnalyticsService, `getApiV1Analytics${panel}`).mockReturnValue(
        pending.promise as never,
      );
    }
    for (const panel of ["Velocity", "Tools"] as const) {
      vi.spyOn(AnalyticsService, `getApiV1Analytics${panel}`).mockRejectedValue(
        new ApiError(500, "boom"),
      );
    }
    const reading = readAll();
    await vi.waitFor(() => expect(analytics.errors.tools).toBe("boom"));
    await flushEffects();

    expect(document.querySelector(".chart-grid")).not.toBeNull();
  });

  it.each([
    [new ApiError(500, "boom"), "Error code: 500"],
    [
      new TransportError(new TypeError("offline")),
      "Couldn't reach the server. Error code: network",
    ],
  ])("replaces the charts with one message and retries", async (error, code) => {
    const refetch = await start();
    await fail(error);

    expect(message()?.textContent).toContain("Can't load analytics");
    expect(message()?.textContent).toContain(code);
    expect(document.querySelector(".chart-grid")).toBeNull();

    refetch.mockClear();
    tryAgain().click();
    expect(refetch).toHaveBeenCalledOnce();
  });

  it("shows loading while the totals or the message's retry are pending", async () => {
    const refetch = await start();
    await fail();
    const totals = Promise.withResolvers<Response>();
    vi.stubGlobal("fetch", vi.fn().mockReturnValue(totals.promise));
    const reading = outcomeTotals.load({ since: "2026-03-01", until: "2026-03-31" });
    await flushEffects();
    expect(message()).toBeNull();
    expect(document.querySelector(".analytics-retrying")).not.toBeNull();

    totals.resolve(Response.json({ error: "boom" }, { status: 500 }));
    await reading;
    await flushEffects();
    const pending = Promise.withResolvers<never>();
    vi.spyOn(AnalyticsService, "getApiV1AnalyticsSummary").mockReturnValue(pending.promise);
    refetch.mockImplementation(readAll);
    onTestFinished(async () => {
      analytics.cancelInFlightReads();
      pending.reject(new DOMException("Aborted", "AbortError"));
      await refetch.mock.results.at(-1)?.value;
    });

    tryAgain().click();
    await flushEffects();

    expect(message()).toBeNull();
    const spinner = document.querySelector(".analytics-retrying");
    expect(spinner?.querySelector('[aria-label="Loading analytics..."]')).not.toBeNull();
    expect(spinner?.textContent?.trim()).toBe("");
  });

  it.each([
    ["HTTP status", new ApiError(503, "boom")],
    ["failure type", new TransportError(new TypeError("boom"))],
    ["error text", new ApiError(500, "gateway timeout")],
  ])("keeps each panel when one failure has a different %s", async (_what, other) => {
    await start();
    await reject(new ApiError(500, "boom"));
    vi.spyOn(AnalyticsService, "getApiV1AnalyticsTools").mockRejectedValue(other);
    await readAll();
    await flushEffects();

    expect(message()).toBeNull();
    expect(document.querySelector(".chart-grid")).not.toBeNull();
  });

  it.each([
    ["status", new ApiError(503, "boom")],
    ["error text", new ApiError(500, "gh timed out")],
  ])("keeps the charts when the GitHub totals fail with another %s", async (_what, other) => {
    await start();
    rejectPanels(new ApiError(500, "boom"));
    await failTotals(other);
    await readAll();
    await flushEffects();

    expect(message()).toBeNull();
    expect(document.querySelector(".chart-grid")).not.toBeNull();
  });

  it("says when the details couldn't be copied, in the app's language", async () => {
    const clipboard = Object.getOwnPropertyDescriptor(navigator, "clipboard");
    const execCommand = document.execCommand;
    onTestFinished(() => {
      if (clipboard) Object.defineProperty(navigator, "clipboard", clipboard);
      else Reflect.deleteProperty(navigator, "clipboard");
      document.execCommand = execCommand;
      setLocale("en");
    });
    setLocale("fr");
    await start();
    await fail();
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText: vi.fn().mockRejectedValue(new Error("denied")) },
    });
    document.execCommand = () => false;

    [...document.querySelectorAll("button")]
      .find((button) => button.textContent?.includes(m.shared_copy_details()))!
      .click();

    await vi.waitFor(() =>
      expect(
        [...document.querySelectorAll('[role="status"]')].map((el) => el.textContent),
      ).toContain(m.common_copy_failed()),
    );
  });

  it("announces one chart's retry outside the busy area while it runs", async () => {
    await start();
    analytics.summary = makeSummary();
    vi.spyOn(AnalyticsService, "getApiV1AnalyticsTools")
      .mockRejectedValueOnce(new ApiError(500, "boom"))
      .mockReturnValueOnce(new Promise(() => {}));
    await analytics.fetchTools();
    await flushEffects();
    const region = [...document.querySelectorAll('[role="status"]')].find(
      (status) => status.closest("[aria-busy]") === null && status.matches(".kit-sr-only"),
    )!;
    expect(region.textContent).toBe("");

    const failed = () =>
      [...document.querySelectorAll(".load-error")].find((card) =>
        card.textContent!.includes("boom"),
      );
    failed()!.querySelector("button")!.click();
    await flushEffects();
    expect(document.querySelector(".analytics-content")!.getAttribute("aria-busy")).toBe("true");
    expect(region.isConnected).toBe(true);
    expect(region.textContent).toBe("Loading analytics...");
    expect(failed()).toBeDefined();

    analytics.cancelInFlightReads();
    await flushEffects();
    expect(region.textContent).toBe("");

    // The GitHub totals come from another store, and can take minutes.
    await failTotals(new ApiError(500, "totals failed"));
    await flushEffects();
    expect(region.textContent).toBe("");
    let settle = (_: Response) => {};
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise<Response>((resolve) => (settle = resolve))),
    );
    const retried = outcomeTotals.retry({ since: "2026-03-01", until: "2026-03-31" });
    await flushEffects();
    expect(region.textContent).toBe("Loading analytics...");
    settle(Response.json({ error: "totals failed again" }, { status: 500 }));
    await retried;
    await flushEffects();
    expect(region.textContent).toBe("");
  });

  it("keeps the charts when a refresh fails over loaded data", async () => {
    await start();
    vi.spyOn(AnalyticsService, "getApiV1AnalyticsHeatmap").mockResolvedValue({
      entries: [],
      entries_from: "2026-03-01",
      levels: { l1: 1, l2: 2, l3: 3, l4: 4 },
      metric: "messages",
    });
    await analytics.fetchHeatmap();
    await fail();

    expect(analytics.errors.heatmap).toBe("boom");
    expect(message()).toBeNull();
    expect(document.querySelector(".chart-grid")).not.toBeNull();
  });
});
