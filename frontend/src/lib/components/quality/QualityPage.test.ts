import { reportErrorShown } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({ reportErrorShown: vi.fn() }));
// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { fireEvent, screen } from "@testing-library/svelte";
import { analytics } from "../../stores/analytics.svelte.js";
import { insights } from "../../stores/insights.svelte.js";
import { router } from "../../stores/router.svelte.js";
import { sessions } from "../../stores/sessions.svelte.js";
import { events } from "../../stores/events.svelte.js";
import { AnalyticsService, MetadataService } from "../../api/generated/index.js";
import type { DbSignalsAnalyticsResponse as SignalsAnalyticsResponse } from "../../api/generated/index.js";
import { sync } from "../../stores/sync.svelte.js";
import { BRANCH_LIST_SEP, branchFilterToken } from "../../branchFilters.js";

// @ts-ignore
import QualityPage from "./QualityPage.svelte";

describe("QualityPage", () => {
  let component: ReturnType<typeof mount> | undefined;
  let insightLoadCalls = 0;

  beforeEach(() => {
    vi.mocked(reportErrorShown).mockClear();
    analytics.signals = null;
    analytics.errors.signals = null;
    router.route = "quality";
    router.params = {};
    vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
    insightLoadCalls = 0;
    vi.spyOn(insights, "load").mockImplementation(async () => {
      insightLoadCalls += 1;
    });
  });

  afterEach(async () => {
    if (component) await unmount(component);
    component = undefined;
    document.body.innerHTML = "";
    analytics.signals = null;
    analytics.loading.signals = false;
    analytics.querying.signals = false;
    analytics.errors.signals = null;
    router.route = "sessions";
    router.params = {};
    sessions.filters.branch = "";
    analytics.branch = "";
    sync.serverVersion = null;
    vi.restoreAllMocks();
  });

  it("shows both years in the Quality patterns heading across New Year", async () => {
    router.params = { date_from: "2025-12-23", date_to: "2026-12-22" };
    component = mount(QualityPage, { target: document.body });
    await tick();

    expect(
      document.querySelector('[aria-labelledby="facts-title"] .section-heading')?.textContent,
    ).toContain("Dec 23, 2025 – Dec 22, 2026".replace(/ /g, "\u00a0"));
  });

  it("adds newly imported agents to the filter without remounting", async () => {
    let onEvent: ((event: { scope: "sessions" }) => void) | undefined;
    vi.spyOn(events, "subscribeDebounced").mockImplementation((listener) => {
      onEvent = listener;
      return () => {};
    });
    let imported = false;
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadMachines").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockImplementation(async () => {
      sessions.agents = imported ? [{ name: "codex", session_count: 1 }] : [];
    });
    component = mount(QualityPage, { target: document.body });
    await tick();
    imported = true;
    onEvent!({ scope: "sessions" });
    await tick();
    await tick();
    const trigger = document.querySelector<HTMLButtonElement>('[title="Filter insights by agent"]');
    expect(trigger).not.toBeNull();
    trigger!.click();
    await tick();
    const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((item) =>
      item.textContent?.includes("Codex (1)"),
    );
    expect(option).toBeDefined();
    option!.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
    await tick();
    expect(analytics.agent).toBe("codex");
    analytics.agent = "";
  });

  it("loads quality once with the already-selected machine from a label deep link", async () => {
    const requests: string[] = [];
    vi.mocked(analytics.fetchSignalsForQuality).mockImplementation(async () => {
      requests.push(analytics.machine);
    });
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    const metadata =
      Promise.withResolvers<Awaited<ReturnType<typeof MetadataService.getApiV1Machines>>>();
    vi.spyOn(MetadataService, "getApiV1Machines").mockReturnValue(metadata.promise);
    router.params = { machine: "Workstation", date_from: "2026-03-01", date_to: "2026-03-31" };
    const savedFilters = sessions.filters;
    const savedMachine = analytics.machine;
    analytics.machine = "id-a";
    sessions.initFromParams(router.params);

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      expect(requests).toEqual([]);

      metadata.resolve({
        machines: ["id-a"],
        resolved_machines: ["id-a"],
        machine_labels: { "id-a": "Workstation" },
        machine_aliases: {},
      });
      await sessions.loadMachines();
      await tick();

      expect(requests).toEqual(["id-a"]);
    } finally {
      if (component) await unmount(component);
      component = undefined;
      sessions.filters = savedFilters;
      analytics.machine = savedMachine;
    }
  });

  it("links to the Friction Log from recommendations when available", async () => {
    sync.serverVersion = {
      api_version: 1,
      data_version: 1,
      insight_generation_available: false,
      friction_available: true,
      friction_build_allowed: true,
      friction_readable: true,
      session_stats_available: false,
      kata_available: false,
      version: "dev",
      commit: "unknown",
      build_date: "",
      read_only: false,
    };
    component = mount(QualityPage, { target: document.body });
    await tick();

    const link = document.querySelector<HTMLAnchorElement>("a.friction-link");
    expect(link).not.toBeNull();
    expect(link!.getAttribute("href")).toBe("/friction");
    expect(document.body.textContent).toContain("Daily digests of corrections");

    link!.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 }));
    expect(router.route).toBe("friction");
  });

  it("omits the Friction Log card when the server does not build digests", async () => {
    sync.serverVersion = null;
    component = mount(QualityPage, { target: document.body });
    await tick();
    expect(document.querySelector("a.friction-link")).toBeNull();
  });

  it("renders deterministic quality analysis without loading generated reports", async () => {
    component = mount(QualityPage, { target: document.body });
    await tick();

    expect(document.body.textContent).toContain("Deterministic recommendations");
    expect(document.body.textContent).toContain("Quality patterns");
    expect(insightLoadCalls).toBe(0);
  });

  it("reports the analytics kind for a visible signals failure", async () => {
    analytics.errors.signals = "Signals failed";
    component = mount(QualityPage, { target: document.body });
    await tick();
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("analytics");
  });

  it("loads signals for the branch filter set before the page opened", async () => {
    const main = branchFilterToken("pl1:sha256:alpha", "main");
    sessions.filters.branch = main;
    const branchAtFetch: string[] = [];
    vi.mocked(analytics.fetchSignalsForQuality).mockImplementation(async () => {
      branchAtFetch.push(analytics.branch);
    });

    component = mount(QualityPage, { target: document.body });
    await tick();

    expect(analytics.branch).toBe(main);
    expect(branchAtFetch.at(-1)).toBe(main);
  });

  it("names a carried machine and reloads without it, keeping the toolbar project", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "refreshFilterOptions").mockImplementation(() => {});
    const fetchAll = vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    const fetched: string[][] = [];
    vi.mocked(analytics.fetchSignalsForQuality).mockImplementation(async () => {
      fetched.push([analytics.machine, analytics.project]);
    });
    sessions.setSelectedMachines(["laptop"]);
    analytics.model = "opus";

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      expect(screen.queryByRole("button", { name: "opus" })).toBeNull();
      analytics.project = "shop";
      await tick();
      fetched.length = 0;

      await fireEvent.click(screen.getByRole("button", { name: "laptop" }));
      await tick();

      expect(fetched).toEqual([["", "shop"]]);
      expect(fetchAll).not.toHaveBeenCalled();
      expect(screen.queryByRole("button", { name: "laptop" })).toBeNull();
    } finally {
      sessions.setSelectedMachines([]);
      analytics.machine = "";
      analytics.project = "";
      analytics.model = "";
    }
  });

  it("keeps the Analytics model filter on Clear all", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    analytics.model = "opus";

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      analytics.termination = "unclean";
      analytics.minUserMessages = 3;
      await tick();
      await fireEvent.click(screen.getByRole("button", { name: "Clear all" }));

      expect(analytics.termination).toBe("");
      expect(analytics.minUserMessages).toBe(0);
      expect(analytics.model).toBe("opus");
    } finally {
      analytics.model = "";
      analytics.termination = "";
      analytics.minUserMessages = 0;
    }
  });

  it("leaves the toolbar's project, agent, and scope out of the chips and Clear all", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    const savedFilters = sessions.filters;
    sessions.filters = { ...savedFilters, project: "api", agent: "claude", includeAutomated: true };

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      analytics.project = "shop";
      analytics.agent = "codex";
      analytics.automatedScope = "automated";
      await tick();
      expect(document.querySelector(".active-filters")).toBeNull();

      analytics.termination = "unclean";
      analytics.minUserMessages = 3;
      await tick();
      await fireEvent.click(screen.getByRole("button", { name: "Clear all" }));

      expect([analytics.project, analytics.agent, analytics.automatedScope]).toEqual([
        "shop",
        "codex",
        "automated",
      ]);
      expect(sessions.filters).toMatchObject({
        project: "api",
        agent: "claude",
        includeAutomated: true,
      });
    } finally {
      sessions.filters = savedFilters;
      analytics.project = "";
      analytics.agent = "";
      analytics.automatedScope = "human";
      analytics.includeAutomated = false;
      analytics.termination = "";
      analytics.minUserMessages = 0;
    }
  });

  it("removes a carried project from Quality and Sessions", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    const savedFilters = sessions.filters;
    sessions.filters = { ...savedFilters, project: "api" };

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      await fireEvent.click(screen.getByTitle("Clear project filter"));
      await tick();

      expect([analytics.project, sessions.filters.project]).toEqual(["", ""]);
      expect(document.querySelector(".active-filters")).toBeNull();
    } finally {
      sessions.filters = savedFilters;
      analytics.project = "";
    }
  });

  it("removes carried agents one at a time", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    const savedFilters = sessions.filters;
    sessions.filters = { ...savedFilters, agent: "claude,codex" };

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      await fireEvent.click(screen.getByTitle("Remove Claude filter"));
      await tick();

      expect([analytics.agent, sessions.filters.agent]).toEqual(["codex", "codex"]);

      await fireEvent.click(screen.getByTitle("Remove Codex filter"));
      await tick();

      expect([analytics.agent, sessions.filters.agent]).toEqual(["", ""]);
    } finally {
      sessions.filters = savedFilters;
      analytics.agent = "";
    }
  });

  it("removes an agent repeated in the Sessions URL with one click", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    const savedFilters = sessions.filters;
    router.params = { agent: "claude,claude" };
    sessions.initFromParams(router.params);

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      await fireEvent.click(screen.getByTitle("Remove Claude filter"));
      await tick();

      expect([analytics.agent, sessions.filters.agent]).toEqual(["", ""]);
      expect(screen.queryByTitle("Remove Claude filter")).toBeNull();
    } finally {
      sessions.filters = savedFilters;
      analytics.agent = "";
    }
  });

  it("shows one chip per value when carried lists repeat one", async () => {
    const savedFilters = sessions.filters;
    const branch = branchFilterToken("pl1:sha256:alpha", "main");
    sessions.filters = {
      ...savedFilters,
      agent: "claude,claude",
      branch: [branch, branch].join(BRANCH_LIST_SEP),
      termination: "active,active",
    };

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();

      expect(screen.getAllByTitle("Remove Claude filter")).toHaveLength(1);
      expect(screen.getAllByTitle(/^Remove .*main filter$/)).toHaveLength(1);
      expect(screen.getAllByTitle("Remove Active from status filter")).toHaveLength(1);
    } finally {
      sessions.filters = savedFilters;
      analytics.agent = "";
      analytics.branch = "";
      analytics.termination = "";
    }
  });

  it("chips the Sessions filters while the saved machine filter is being checked", async () => {
    const requests: string[][] = [];
    vi.mocked(analytics.fetchSignalsForQuality).mockImplementation(async () => {
      requests.push([analytics.machine, analytics.termination]);
    });
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    const metadata =
      Promise.withResolvers<Awaited<ReturnType<typeof MetadataService.getApiV1Machines>>>();
    vi.spyOn(MetadataService, "getApiV1Machines").mockReturnValue(metadata.promise);
    router.params = { machine: "Workstation", termination: "active" };
    const savedFilters = sessions.filters;
    const savedMachine = analytics.machine;
    sessions.initFromParams(router.params);
    analytics.termination = "unclean";

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      expect(screen.queryByTitle("Remove Unclean from status filter")).toBeNull();
      expect(screen.getByTitle("Remove Active from status filter")).not.toBeNull();
      expect(requests).toEqual([]);

      metadata.resolve({
        machines: ["id-a"],
        resolved_machines: ["id-a"],
        machine_labels: { "id-a": "Workstation" },
        machine_aliases: {},
      });
      await sessions.loadMachines();
      await tick();

      expect(requests).toEqual([["id-a", "active"]]);
    } finally {
      if (component) await unmount(component);
      component = undefined;
      sessions.filters = savedFilters;
      analytics.machine = savedMachine;
      analytics.termination = "";
    }
  });

  it("holds a chip reload until the saved machine filter has been checked", async () => {
    const requests: string[][] = [];
    vi.mocked(analytics.fetchSignalsForQuality).mockImplementation(async () => {
      requests.push([analytics.machine, analytics.termination]);
    });
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    const metadata =
      Promise.withResolvers<Awaited<ReturnType<typeof MetadataService.getApiV1Machines>>>();
    vi.spyOn(MetadataService, "getApiV1Machines").mockReturnValue(metadata.promise);
    router.params = { machine: "Workstation", termination: "unclean" };
    const savedFilters = sessions.filters;
    const savedMachine = analytics.machine;
    sessions.initFromParams(router.params);
    analytics.termination = "unclean";

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      await fireEvent.click(screen.getByTitle("Remove Unclean from status filter"));
      await tick();
      expect(requests).toEqual([]);

      metadata.resolve({
        machines: ["id-a"],
        resolved_machines: ["id-a"],
        machine_labels: { "id-a": "Workstation" },
        machine_aliases: {},
      });
      await sessions.loadMachines();
      await tick();

      expect(requests).toEqual([["id-a", ""]]);
    } finally {
      if (component) await unmount(component);
      component = undefined;
      sessions.filters = savedFilters;
      analytics.machine = savedMachine;
      analytics.termination = "";
    }
  });

  it("removes carried branch, status, and minimum-prompt filters from their chips", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    const savedFilters = sessions.filters;
    const branch = branchFilterToken("pl1:sha256:alpha", "main");
    sessions.filters = { ...savedFilters, branch, termination: "unclean", minUserMessages: 3 };

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      for (const chip of [
        /^Remove .*main filter$/,
        "Remove Unclean from status filter",
        "Clear min prompts filter",
      ]) {
        await fireEvent.click(screen.getByTitle(chip));
        await tick();
      }

      expect(analytics).toMatchObject({ branch: "", termination: "", minUserMessages: 0 });
      expect(sessions.filters).toMatchObject({ branch: "", termination: "", minUserMessages: 0 });
      expect(document.querySelector(".active-filters")).toBeNull();
    } finally {
      sessions.filters = savedFilters;
      analytics.termination = "";
      analytics.minUserMessages = 0;
    }
  });

  it("keeps Hide unknown on Clear all while its chip is suppressed", async () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    const savedFilters = sessions.filters;
    sessions.filters = { ...savedFilters, hideUnknownProject: true };

    try {
      component = mount(QualityPage, { target: document.body });
      await tick();
      analytics.project = "unknown";
      analytics.termination = "unclean";
      analytics.minUserMessages = 3;
      await tick();
      await fireEvent.click(screen.getByRole("button", { name: "Clear all" }));

      expect(analytics.hideUnknownProject).toBe(true);
      expect(sessions.filters.hideUnknownProject).toBe(true);
    } finally {
      sessions.filters = savedFilters;
      analytics.project = "";
      analytics.hideUnknownProject = false;
      analytics.termination = "";
      analytics.minUserMessages = 0;
    }
  });

  it("reloads signals when only the branch filter changes", async () => {
    component = mount(QualityPage, { target: document.body });
    await tick();
    vi.mocked(analytics.fetchSignalsForQuality).mockClear();

    const dev = branchFilterToken("pl1:sha256:alpha", "dev");
    sessions.filters.branch = dev;
    await tick();

    expect(analytics.branch).toBe(dev);
    expect(analytics.fetchSignalsForQuality).toHaveBeenCalledTimes(1);
  });

  it("shows refresh activity while a filtered quality query is running", async () => {
    component = mount(QualityPage, { target: document.body });
    await tick();

    analytics.querying.signals = true;
    await tick();

    const content = document.querySelector(".content");
    const refreshButton = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Refresh quality"]',
    );

    expect(content?.getAttribute("aria-busy")).toBe("true");
    expect(content?.querySelector(".query-progress")).not.toBeNull();
    expect(refreshButton?.getAttribute("aria-disabled")).toBe("true");
    refreshButton!.focus();
    expect(document.activeElement).toBe(refreshButton);
    vi.mocked(analytics.fetchSignalsForQuality).mockClear();
    await fireEvent.click(refreshButton!);
    expect(analytics.fetchSignalsForQuality).not.toHaveBeenCalled();
  });

  it("shows Quality freshness instead of dashboard freshness", async () => {
    const now = new Date("2026-06-15T15:00:00Z").getTime();
    vi.spyOn(Date, "now").mockReturnValue(now);
    analytics.lastUpdatedAt = now - 3 * 60_000;
    analytics.qualityLastUpdatedAt = now - 7 * 60_000;

    component = mount(QualityPage, { target: document.body });
    await tick();

    expect(document.body.textContent).toContain("Updated 7m ago");
    expect(document.body.textContent).not.toContain("Updated 3m ago");
  });

  it("keeps the error alert and Retry button mounted during a background refresh after failure", async () => {
    vi.restoreAllMocks();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "loadMachines").mockResolvedValue();

    let onEvent: ((event: { scope: "sync" }) => void) | undefined;
    vi.spyOn(events, "subscribeDebounced").mockImplementation((listener) => {
      onEvent = listener;
      return () => {};
    });

    const first = Promise.withResolvers<SignalsAnalyticsResponse>();
    const backgroundRefresh = Promise.withResolvers<SignalsAnalyticsResponse>();
    const retryRefresh = Promise.withResolvers<SignalsAnalyticsResponse>();
    let backgroundAborted = false;
    const requests = [first, backgroundRefresh, retryRefresh];
    const getSignals = vi
      .spyOn(AnalyticsService, "getApiV1AnalyticsSignals")
      .mockImplementation((_params, options) => {
        const index = getSignals.mock.calls.length - 1;
        if (index === 1) {
          options?.signal?.addEventListener(
            "abort",
            () => {
              backgroundAborted = true;
              backgroundRefresh.reject(new DOMException("Aborted", "AbortError"));
            },
            { once: true },
          );
        }
        return requests[index]!.promise;
      });

    component = mount(QualityPage, { target: document.body });
    await tick();

    // Initial load with no error still shows the skeleton.
    expect(document.querySelector(".skeleton-card")).not.toBeNull();
    expect(document.querySelector('[role="alert"]')).toBeNull();

    first.reject(new Error("injected read failure"));
    await vi.waitFor(() => {
      expect(document.querySelector('[role="alert"]')?.textContent).toContain(
        "injected read failure",
      );
    });
    const retryButton = document.querySelector<HTMLButtonElement>('[role="alert"] button');
    expect(retryButton).not.toBeNull();
    expect(retryButton!.textContent?.trim()).toBe("Retry");

    // An SSE-driven background refresh starts while the alert is on screen.
    onEvent!({ scope: "sync" });
    await tick();

    expect(getSignals).toHaveBeenCalledTimes(2);
    expect(analytics.loading.signals).toBe(true);
    expect(document.querySelector(".skeleton-card")).toBeNull();
    expect(document.querySelector<HTMLButtonElement>('[role="alert"] button')).toBe(retryButton);
    expect(retryButton!.isConnected).toBe(true);

    // Clicking the still-mounted Retry button aborts the background refresh and recovers.
    retryButton!.click();
    await tick();

    expect(backgroundAborted).toBe(true);
    expect(getSignals).toHaveBeenCalledTimes(3);

    retryRefresh.resolve({
      scored_sessions: 1,
      unscored_sessions: 0,
      grade_distribution: { A: 1 },
      avg_health_score: 92,
      outcome_distribution: { completed: 1 },
      outcome_confidence_distribution: { high: 1 },
      tool_health: {
        total_failure_signals: 0,
        total_retries: 0,
        total_edit_churn: 0,
        sessions_with_failures: 0,
        failure_rate: 0,
      },
      context_health: {
        avg_compaction_count: 0,
        sessions_with_compaction: 0,
        mid_task_compaction_count: 0,
        sessions_with_mid_task_compaction: 0,
        sessions_with_context_data: 1,
        avg_context_pressure: 0.1,
        high_pressure_sessions: 0,
      },
      quality_health: {
        computed_sessions: 1,
        totals: {
          short_prompt_count: 0,
          unstructured_start: 0,
          missing_success_criteria_count: 0,
          missing_verification_count: 0,
          duplicate_prompt_count: 0,
          no_code_context_count: 0,
          runaway_tool_loop_count: 0,
          frustration_marker_count: 0,
        },
        sessions_with_signal: {
          short_prompt_count: 0,
          unstructured_start: 0,
          missing_success_criteria_count: 0,
          missing_verification_count: 0,
          duplicate_prompt_count: 0,
          no_code_context_count: 0,
          runaway_tool_loop_count: 0,
          frustration_marker_count: 0,
        },
      },
      trend: [],
      by_agent: [],
      by_project: [],
      calibration: {},
    });

    await vi.waitFor(() => {
      expect(document.querySelector('[role="alert"]')).toBeNull();
    });
    expect(document.body.textContent).toContain("92");
  });
});
