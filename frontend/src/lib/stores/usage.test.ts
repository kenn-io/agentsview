import { attachResponseTiming } from "../api/runtime.js";
import { UsageService } from "../api/generated/index";
import { beforeEach, afterEach, describe, expect, it, vi } from "vite-plus/test";
import type {
  Comparison,
  DbTopSessionEntry,
  ServiceUsagePairwiseComparisonResponse,
  UsageSummaryResponse,
} from "../api/generated/index";
import { testMoney } from "../test/money.js";
import { buildUsageUrlParams } from "./usageUrl.js";

const usageServiceMocks = vi.hoisted(() => {
  const money = (dollars: number) => ({
    microdollars: Math.round(dollars * 1_000_000),
  });
  return {
    // The total-only read behind the hidden-spend line.
    getApiV1UsageSummaryTotal: vi.fn().mockResolvedValue({ totals: { totalCost: money(0) } }),
    getApiV1UsageSummary: vi.fn().mockResolvedValue({
      from: "2024-01-01",
      to: "2024-01-31",
      totals: {
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        totalCost: money(0),
      },
      daily: [],
      projectTotals: [
        {
          project_key: "pl1:sha256:alpha",
          project: "alpha",
          inputTokens: 0,
          outputTokens: 0,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
          cost: money(0),
        },
        {
          project_key: "pl1:sha256:beta",
          project: "beta",
          inputTokens: 0,
          outputTokens: 0,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
          cost: money(0),
        },
      ],
      modelTotals: [
        {
          model: "claude-sonnet-4-20250514",
          inputTokens: 0,
          outputTokens: 0,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
          cost: money(0),
        },
        {
          model: "gpt-4o",
          inputTokens: 0,
          outputTokens: 0,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
          cost: money(0),
        },
      ],
      agentTotals: [],
      branchTotals: [],
      sessionCounts: {
        total: 0,
        byProject: {},
        byAgent: {},
      },
      cacheStats: {
        cacheReadTokens: 0,
        cacheCreationTokens: 0,
        uncachedInputTokens: 0,
        outputTokens: 0,
        hitRate: 0,
        savingsVsUncached: money(0),
      },
    }),
    getApiV1UsageComparison: vi.fn().mockResolvedValue({
      priorFrom: "2023-12-01",
      priorTo: "2023-12-31",
      priorTotalCost: money(1),
      deltaPct: 0.5,
    }),
    getApiV1UsagePairwiseComparison: vi.fn().mockResolvedValue({
      left: {
        dimension: "model",
        value: "claude-sonnet-4-20250514",
        totalCost: money(1),
        inputTokens: 10,
        outputTokens: 5,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        totalTokens: 15,
        sessionCount: 1,
        costPerSession: money(1),
        tokensPerSession: 15,
      },
      right: {
        dimension: "model",
        value: "gpt-4o",
        totalCost: money(2),
        inputTokens: 20,
        outputTokens: 10,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        totalTokens: 30,
        sessionCount: 2,
        costPerSession: money(1),
        tokensPerSession: 15,
      },
      deltas: {
        totalCostDelta: money(1),
        totalCostDeltaRatio: 1,
        inputTokensDelta: 10,
        inputTokensDeltaRatio: 1,
        outputTokensDelta: 5,
        outputTokensDeltaRatio: 1,
        cacheCreationDelta: 0,
        cacheCreationDeltaRatio: null,
        cacheReadDelta: 0,
        cacheReadDeltaRatio: null,
        totalTokensDelta: 15,
        totalTokensDeltaRatio: 1,
        sessionCountDelta: 1,
        sessionCountDeltaRatio: 1,
        costPerSessionDelta: money(0),
        costPerSessionRatio: 0,
        tokensPerSessionDelta: 0,
        tokensPerSessionRatio: 0,
      },
    }),
    getApiV1UsageTopSessions: vi.fn().mockResolvedValue([]),
    getUsageZoom: vi.fn().mockResolvedValue([]),
  };
});

const metadataServiceMocks = vi.hoisted(() => ({
  getApiV1Branches: vi.fn().mockResolvedValue({
    branches: [{ project: "alpha", branch: "main", session_count: 3 }],
  }),
}));

const apiRuntimeMocks = vi.hoisted(() => {
  class ApiError extends Error {
    constructor(
      public readonly status: number,
      message: string,
      public readonly code?: string,
    ) {
      super(message);
      this.name = "ApiError";
    }
  }
  return {
    ApiError,

    isAbortError: vi.fn(() => false),
  };
});

vi.mock("../api/runtime.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api/runtime.js")>()),
  ...apiRuntimeMocks,
}));

vi.mock("../api/generated/index", () => ({
  UsageService: {
    getApiV1UsageSummary: vi.fn((params, options) =>
      params?.breakdowns === false
        ? usageServiceMocks.getApiV1UsageSummaryTotal(params, options)
        : usageServiceMocks.getApiV1UsageSummary(params, options),
    ),
    getApiV1UsageComparison: usageServiceMocks.getApiV1UsageComparison,
    getApiV1UsagePairwiseComparison: usageServiceMocks.getApiV1UsagePairwiseComparison,
    getApiV1UsageTopSessions: vi.fn((params, options) =>
      params?.group_by === "group"
        ? usageServiceMocks.getUsageZoom(params, options)
        : usageServiceMocks.getApiV1UsageTopSessions(params, options),
    ),
  },
  MetadataService: {
    getApiV1Branches: metadataServiceMocks.getApiV1Branches,
  },
}));

const TOGGLES_KEY = "usage-toggles";

function topSession(sessionId: string): DbTopSessionEntry {
  return {
    sessionId,
    displayName: sessionId,
    agent: "codex",
    project: "demo",
    startedAt: "2026-06-07T12:00:00Z",
    inputTokens: 100,
    outputTokens: 25,
    cacheCreationTokens: 0,
    cacheReadTokens: 0,
    totalTokens: 125,
    cost: testMoney(1),
  };
}

function installStorage(initial: Record<string, string> = {}) {
  const data = new Map(Object.entries(initial));
  const storage = {
    getItem: vi.fn((key: string) => data.get(key) ?? null),
    setItem: vi.fn((key: string, value: string) => {
      data.set(key, value);
    }),
    removeItem: vi.fn((key: string) => {
      data.delete(key);
    }),
    clear: vi.fn(() => {
      data.clear();
    }),
  };
  Object.defineProperty(globalThis, "localStorage", {
    value: storage,
    configurable: true,
    writable: true,
  });
  return storage;
}

async function loadStore() {
  vi.resetModules();
  return import("./usage.svelte.js");
}

function usageSummary(totalCost = 0): UsageSummaryResponse {
  return {
    from: "2024-01-01",
    to: "2024-01-31",
    projects: {},
    totals: {
      inputTokens: 0,
      outputTokens: 0,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalCost: testMoney(totalCost),
      cacheSavings: testMoney(0),
    },
    daily: [],
    projectTotals: [
      {
        project_key: "pl1:sha256:alpha",
        project: "alpha",
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(0),
      },
      {
        project_key: "pl1:sha256:beta",
        project: "beta",
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(0),
      },
    ],
    modelTotals: [
      {
        model: "claude-sonnet-4-20250514",
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(0),
      },
      {
        model: "gpt-4o",
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(0),
      },
    ],
    agentTotals: [],
    branchTotals: [],
    sessionCounts: {
      total: 0,
      byProject: {},
      byAgent: {},
    },
    cacheStats: {
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      uncachedInputTokens: 0,
      outputTokens: 0,
      hitRate: 0,
      savingsVsUncached: testMoney(0),
    },
  };
}

function usageSummaryWithBranch(): UsageSummaryResponse {
  return {
    ...usageSummary(),
    branchTotals: [
      {
        project_key: "pl1:sha256:alpha",
        project: "alpha",
        branch: "main",
        inputTokens: 1,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(0),
      },
    ],
  };
}

function usageComparison(): Comparison {
  return {
    priorFrom: "2023-12-01",
    priorTo: "2023-12-31",
    priorTotalCost: testMoney(1),
    deltaPct: 0.5,
  };
}

function usageSummaryWithOptions(
  options: {
    totalCost?: number;
    projects?: string[];
    models?: string[];
  } = {},
): UsageSummaryResponse {
  const totalCost = options.totalCost ?? 0;
  const projects = options.projects ?? ["alpha", "beta"];
  const models = options.models ?? ["claude-sonnet-4-20250514", "gpt-4o"];
  // Usage without a known project still has a project entry, with an empty key.
  const projectEntries = projects.length === 0 && models.length > 0 ? [""] : projects;
  return {
    from: "2024-01-01",
    to: "2024-01-31",
    projects: {},
    totals: {
      inputTokens: 0,
      outputTokens: 0,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalCost: testMoney(totalCost),
      cacheSavings: testMoney(0),
    },
    daily: [],
    projectTotals: projectEntries.map((project) => ({
      project_key: project && `pl1:sha256:${project}`,
      project,
      inputTokens: 0,
      outputTokens: 0,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(0),
    })),
    modelTotals: models.map((model) => ({
      model,
      inputTokens: 0,
      outputTokens: 0,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(0),
    })),
    agentTotals: [],
    branchTotals: [],
    sessionCounts: {
      total: 0,
      byProject: {},
      byAgent: {},
    },
    cacheStats: {
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      uncachedInputTokens: 0,
      outputTokens: 0,
      hitRate: 0,
      savingsVsUncached: testMoney(0),
    },
  };
}

function usagePairwiseComparison(): ServiceUsagePairwiseComparisonResponse {
  return {
    left: {
      dimension: "model",
      value: "claude-sonnet-4-20250514",
      totalCost: testMoney(1),
      inputTokens: 10,
      outputTokens: 5,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalTokens: 15,
      sessionCount: 1,
      costPerSession: testMoney(1),
      tokensPerSession: 15,
    },
    right: {
      dimension: "model",
      value: "gpt-4o",
      totalCost: testMoney(2),
      inputTokens: 20,
      outputTokens: 10,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalTokens: 30,
      sessionCount: 2,
      costPerSession: testMoney(1),
      tokensPerSession: 15,
    },
    deltas: {
      totalCostDelta: testMoney(1),
      totalCostDeltaRatio: 1,
      inputTokensDelta: 10,
      inputTokensDeltaRatio: 1,
      outputTokensDelta: 5,
      outputTokensDeltaRatio: 1,
      cacheCreationDelta: 0,
      cacheCreationDeltaRatio: null,
      cacheReadDelta: 0,
      cacheReadDeltaRatio: null,
      totalTokensDelta: 15,
      totalTokensDeltaRatio: 1,
      sessionCountDelta: 1,
      sessionCountDeltaRatio: 1,
      costPerSessionDelta: testMoney(0),
      costPerSessionRatio: 0,
      tokensPerSessionDelta: 0,
      tokensPerSessionRatio: 0,
    },
  };
}

afterEach(() => {});

describe("UsageStore filter persistence", () => {
  beforeEach(() => {
    installStorage();
    localStorage.removeItem(TOGGLES_KEY);
    localStorage.removeItem("usage-filters");
    vi.clearAllMocks();
  });

  it("saves exclude filters to localStorage on fetchAll", async () => {
    const { usage } = await loadStore();
    usage.excludedProjects = "proj-a";
    usage.excludedProjectKeys = "pl1:sha256:proj-a";
    usage.excludedAgents = "claude";
    usage.excludedModels = "opus";
    usage.selectedGitBranch = "proj-a\u001fmain";
    await usage.fetchAll();

    const saved = JSON.parse(localStorage.getItem("usage-filters") ?? "{}");
    expect(saved.excludedProjects).toBe("proj-a");
    expect(saved.excludedProjectKeys).toBeUndefined();
    expect(saved.excludedAgents).toBe("claude");
    expect(saved.excludedModels).toBe("opus");
    expect(saved.selectedGitBranch).toBe("proj-a\u001fmain");
  });

  it("restores usage filters from localStorage on load", async () => {
    localStorage.setItem(
      "usage-filters",
      JSON.stringify({
        excludedProjects: "saved-proj",
        excludedProjectKeys: "pl1:sha256:saved-proj",
        excludedModels: "opus",
      }),
    );
    const { usage } = await loadStore();
    expect(usage.excludedProjects).toBe("saved-proj");
    expect(usage.excludedProjectKeys).toBe("");
    expect(usage.excludedModels).toBe("opus");
    expect(usage.excludedAgents).toBe("");
  });

  it("preserves unsupported usage metadata when comparison data is merged", async () => {
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValueOnce({
      ...usageSummary(0),
      unsupportedUsage: { kind: "copilot-no-token-data" },
    });

    const { usage } = await loadStore();
    await usage.fetchSummary();
    await Promise.resolve();

    expect(usage.summary?.unsupportedUsage).toEqual({
      kind: "copilot-no-token-data",
    });
    await vi.waitFor(() => expect(usage.summary?.comparison).toEqual(usageComparison()));
  });

  it("falls back to defaults on corrupted localStorage", async () => {
    localStorage.setItem("usage-filters", "not json");
    const { usage } = await loadStore();
    expect(usage.excludedProjects).toBe("");
    expect(usage.excludedAgents).toBe("");
  });
});

describe("UsageStore group-by linking", () => {
  beforeEach(() => {
    installStorage();
    localStorage.removeItem(TOGGLES_KEY);
    vi.clearAllMocks();
  });

  it("normalizes legacy split groupBy values onto shared state", async () => {
    localStorage.setItem(
      TOGGLES_KEY,
      JSON.stringify({
        timeSeries: { groupBy: "agent", view: "lines" },
        attribution: { groupBy: "model", view: "list" },
      }),
    );

    const { usage } = await loadStore();

    expect(usage.toggles.timeSeries.groupBy).toBe("agent");
    expect(usage.toggles.attribution.groupBy).toBe("agent");
    expect(usage.toggles.timeSeries.view).toBe("lines");
    expect(usage.toggles.attribution.view).toBe("list");
  });

  it("syncs attribution selector when time-series selector changes", async () => {
    const { usage } = await loadStore();

    usage.setTimeSeriesGroupBy("model");

    expect(usageServiceMocks.getApiV1UsageSummary).not.toHaveBeenCalled();
    expect(usage.toggles.timeSeries.groupBy).toBe("model");
    expect(usage.toggles.attribution.groupBy).toBe("model");
    expect(JSON.parse(localStorage.getItem(TOGGLES_KEY) || "{}")).toMatchObject({
      timeSeries: { groupBy: "model" },
      attribution: { groupBy: "model" },
    });
  });

  it("syncs time-series selector when attribution selector changes", async () => {
    const { usage } = await loadStore();

    usage.setAttributionGroupBy("agent");

    expect(usageServiceMocks.getApiV1UsageSummary).not.toHaveBeenCalled();
    expect(usage.toggles.timeSeries.groupBy).toBe("agent");
    expect(usage.toggles.attribution.groupBy).toBe("agent");
    expect(JSON.parse(localStorage.getItem(TOGGLES_KEY) || "{}")).toMatchObject({
      timeSeries: { groupBy: "agent" },
      attribution: { groupBy: "agent" },
    });
  });

  it("refetches when switching away from a selected model", async () => {
    const { usage } = await loadStore();
    usage.setAttributionGroupBy("model");
    usage.toggleSelection("model", "gpt-4o");
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    vi.clearAllMocks();

    usage.setTimeSeriesGroupBy("project");

    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledExactlyOnceWith(
      expect.objectContaining({ model: "gpt-4o" }),
      expect.anything(),
    );
    expect(usage.selectedModel).toBe("gpt-4o");
  });

  it("defaults the cost chart to smooth areas and remembers the chosen style", async () => {
    localStorage.setItem(
      TOGGLES_KEY,
      JSON.stringify({ timeSeries: { groupBy: "project", view: "stacked-area" } }),
    );

    const { usage } = await loadStore();
    expect(usage.toggles.timeSeries.view).toBe("smooth");

    usage.setTimeSeriesView("bars");

    expect(JSON.parse(localStorage.getItem(TOGGLES_KEY) || "{}")).toMatchObject({
      timeSeries: { view: "bars" },
    });
  });
});

describe("UsageStore branch grouping", () => {
  beforeEach(() => {
    installStorage();
    localStorage.removeItem(TOGGLES_KEY);
    vi.clearAllMocks();
  });

  afterEach(() => {
    // clearAllMocks keeps implementations. Leave a resolving summary behind
    // so a later suite never inherits the pending load above.
    usageServiceMocks.getApiV1UsageSummary.mockReset().mockResolvedValue(usageSummary());
  });

  it("omits branch breakdowns from the ordinary summary", async () => {
    const { usage } = await loadStore();

    await usage.fetchSummary();

    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.not.objectContaining({ branch_breakdowns: true }),
    );
  });

  it("reloads with branch breakdowns when Branch is first chosen, then reuses them", async () => {
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(usageSummary());
    const { usage } = await loadStore();
    await usage.fetchSummary();
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(usageSummaryWithBranch());
    const summaryCalls = usageServiceMocks.getApiV1UsageSummary.mock.calls.length;

    usage.setAttributionGroupBy("branch");

    await vi.waitFor(() => expect(usage.summary?.branchTotals).toHaveLength(1));
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ branch_breakdowns: true }),
    );
    const callsAfterBranch = usageServiceMocks.getApiV1UsageSummary.mock.calls.length;
    expect(callsAfterBranch).toBeGreaterThan(summaryCalls);

    usage.setTimeSeriesGroupBy("model");
    usage.setTimeSeriesGroupBy("branch");
    await Promise.resolve();

    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledTimes(callsAfterBranch);
    expect(usage.summary?.branchTotals).toHaveLength(1);
  });

  it("ends with branch breakdowns when Branch is chosen during the first load", async () => {
    let resolveInitial: ((value: UsageSummaryResponse) => void) | undefined;
    usageServiceMocks.getApiV1UsageSummary.mockImplementation((params) =>
      params.branch_breakdowns
        ? Promise.resolve(usageSummaryWithBranch())
        : new Promise((resolve) => {
            resolveInitial = resolve;
          }),
    );
    const { usage } = await loadStore();

    const initialLoad = usage.fetchSummary({ loadComparison: false });
    await vi.waitFor(() => expect(resolveInitial).toBeDefined());
    usage.setAttributionGroupBy("branch");
    resolveInitial?.(usageSummary());
    await initialLoad;

    await vi.waitFor(() => expect(usage.summary?.branchTotals).toHaveLength(1));
  });
});

describe("UsageStore treemap tile scale", () => {
  beforeEach(() => {
    installStorage();
    localStorage.removeItem(TOGGLES_KEY);
  });

  it("defaults to linear and ignores an unknown saved scale", async () => {
    localStorage.setItem(
      TOGGLES_KEY,
      JSON.stringify({ attribution: { groupBy: "project", view: "treemap", tileScale: "cubic" } }),
    );

    const { usage } = await loadStore();

    expect(usage.toggles.attribution.tileScale).toBe("linear");
  });

  it("remembers the chosen scale across reloads", async () => {
    const first = await loadStore();
    first.usage.setAttributionTileScale("log");

    const { usage } = await loadStore();

    expect(usage.toggles.attribution.tileScale).toBe("log");
  });
});

describe("UsageStore session filter params", () => {
  beforeEach(() => {
    installStorage();
    vi.clearAllMocks();
  });

  it("uses summary aliases when toggling a saved member exclusion", async () => {
    const { usage } = await loadStore();
    usage.excludedModels = "claude-opus-4-20250514";
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValueOnce({
      ...usageSummary(),
      model_aliases: { "claude-opus-4-20250514": "claude-4" },
    });
    await usage.fetchSummary();
    usage.toggleModel("claude-4");
    expect(usage.excludedModels).toBe("claude-4");
  });

  it("requests grouped model rows only from summary and pairwise endpoints", async () => {
    const { usage } = await loadStore();
    await usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ group_models: true }),
    );
    expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ group_models: true }),
    );
    expect(usageServiceMocks.getApiV1UsageComparison.mock.lastCall?.[0]).not.toHaveProperty(
      "group_models",
    );
    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.lastCall?.[0]).not.toHaveProperty(
      "group_models",
    );
  });

  describe("hidden spend", () => {
    // Cost is $10 for neither kind, plus $3 automated and $1 one-shot.
    const costFor = (params?: { include_automated?: boolean; include_one_shot?: boolean }) =>
      10 + (params?.include_automated ? 3 : 0) + (params?.include_one_shot ? 1 : 0);
    function mockCostsByFilters() {
      usageServiceMocks.getApiV1UsageSummary.mockImplementation((params) =>
        Promise.resolve(usageSummary(costFor(params))),
      );
      usageServiceMocks.getApiV1UsageSummaryTotal.mockImplementation((params) =>
        Promise.resolve(usageSummary(costFor(params))),
      );
    }

    const hiddenReads = () => usageServiceMocks.getApiV1UsageSummaryTotal.mock.calls;

    async function setup(oneShot: boolean, automated: boolean) {
      const { usage } = await loadStore();
      const { sessions } = await import("./sessions.svelte.js");
      vi.spyOn(sessions, "load").mockResolvedValue(undefined);
      const setKinds = vi.spyOn(sessions, "setSessionKindFilters");
      sessions.filters.includeOneShot = oneShot;
      sessions.filters.includeAutomated = automated;
      return { usage, sessions, setKinds };
    }

    const original = usageServiceMocks.getApiV1UsageSummary.getMockImplementation();
    afterEach(() => {
      usageServiceMocks.getApiV1UsageSummary.mockReset();
      if (original) usageServiceMocks.getApiV1UsageSummary.mockImplementation(original);
      usageServiceMocks.getApiV1UsageSummaryTotal.mockReset();
      usageServiceMocks.getApiV1UsageSummaryTotal.mockResolvedValue({
        totals: { totalCost: testMoney(0) },
      });
    });

    it("is all sessions minus the shown total, asking only for the total", async () => {
      mockCostsByFilters();
      const { usage } = await setup(false, false);
      await usage.fetchAll();
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(4_000_000));
      expect(hiddenReads()[0]?.[0]).toEqual(
        expect.objectContaining({
          include_one_shot: true,
          include_automated: true,
          session_counts: false,
        }),
      );
    });

    it("has no hidden cost when hidden sessions cost nothing", async () => {
      usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(usageSummary(10));
      usageServiceMocks.getApiV1UsageSummaryTotal.mockResolvedValue(usageSummary(10));
      const { usage } = await setup(true, false);
      await usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(1));
      await vi.waitFor(() => expect(usage.querying.hidden).toBe(false));
      expect(usage.hiddenCost).toBeNull();
    });

    it("shows no hidden line on direct entry with both kinds already on", async () => {
      mockCostsByFilters();
      const { usage } = await setup(true, true);
      await usage.fetchAll();
      expect(hiddenReads()).toHaveLength(0);
      expect(usage.hiddenCost).toBeNull();
    });

    it("click from a mixed scope counts the hidden kind against its own total", async () => {
      mockCostsByFilters();
      const { usage, setKinds } = await setup(true, false);
      await usage.fetchAll();
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(3_000_000));

      usage.countHiddenSessions();
      expect(setKinds).toHaveBeenCalledWith({
        includeOneShot: true,
        includeAutomated: true,
        automatedFilterSet: true,
      });
      expect(usage.hiddenKinds).toEqual({ automated: true, oneShot: false });

      await usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(2));
      // Shown $14 with automated on; hiding only automated again leaves $11.
      expect(hiddenReads()[1]?.[0]).toEqual(
        expect.objectContaining({ include_one_shot: true, include_automated: undefined }),
      );
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(3_000_000));
    });

    it.each([
      {
        start: [true, false],
        count: { includeOneShot: true, includeAutomated: true, automatedFilterSet: true },
        hide: { includeOneShot: true, includeAutomated: false, automatedFilterSet: false },
      },
      {
        start: [false, true],
        count: { includeOneShot: true, includeAutomated: true, automatedFilterSet: false },
        hide: { includeOneShot: false, includeAutomated: true, automatedFilterSet: false },
      },
    ])("Hide restores only what the click revealed from $start", async ({ start, count, hide }) => {
      const { usage, setKinds } = await setup(start[0]!, start[1]!);
      usage.countHiddenSessions();
      expect(setKinds).toHaveBeenLastCalledWith(count);
      usage.hideHiddenSessions();
      expect(setKinds).toHaveBeenLastCalledWith(hide);
    });

    it("turning a revealed switch off by hand ends the counted state", async () => {
      mockCostsByFilters();
      const { usage, sessions } = await setup(true, false);
      usage.countHiddenSessions();
      await usage.fetchAll();
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(3_000_000));

      sessions.filters.includeAutomated = false;
      await usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(2));
      expect(hiddenReads()[1]?.[0]).toEqual(
        expect.objectContaining({ include_one_shot: true, include_automated: true }),
      );
    });

    it("recomputes the counted amount after a sync and across a scope change", async () => {
      mockCostsByFilters();
      const { usage, sessions } = await setup(true, false);
      await usage.fetchAll();
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(3_000_000));
      usage.countHiddenSessions();
      await usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(2));

      // Extra automated spend, first from a sync, then in another project.
      const withExtra = (extra: number) => (params?: Parameters<typeof costFor>[0]) =>
        Promise.resolve(usageSummary(costFor(params) + (params?.include_automated ? extra : 0)));
      usageServiceMocks.getApiV1UsageSummary.mockImplementation(withExtra(2));
      usageServiceMocks.getApiV1UsageSummaryTotal.mockImplementation(withExtra(2));
      await usage.fetchAll();
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(5_000_000));

      usageServiceMocks.getApiV1UsageSummary.mockImplementation(withExtra(4));
      usageServiceMocks.getApiV1UsageSummaryTotal.mockImplementation(withExtra(4));
      sessions.filters.project = "other";
      await usage.fetchAll();
      expect(usage.hiddenKinds).toEqual({ automated: true, oneShot: false });
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(7_000_000));
    });

    async function revealThenFail() {
      mockCostsByFilters();
      const ctx = await setup(true, false);
      await ctx.usage.fetchAll();
      await vi.waitFor(() => expect(ctx.usage.hiddenCost?.microdollars).toBe(3_000_000));
      ctx.usage.countHiddenSessions();
      await ctx.usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(2));
      usageServiceMocks.getApiV1UsageSummaryTotal.mockRejectedValue(new Error("boom"));
      return ctx;
    }

    it("keeps the amount while counted when a same-scope refresh fails", async () => {
      const { usage } = await revealThenFail();
      await usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(3));
      await vi.waitFor(() => expect(usage.querying.hidden).toBe(false));
      expect(usage.hiddenCost?.microdollars).toBe(3_000_000);
    });

    it("drops the previous scope's amount when a read fails after a scope change", async () => {
      const { usage, sessions } = await revealThenFail();
      sessions.filters.project = "other";
      await usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(3));
      await vi.waitFor(() => expect(usage.querying.hidden).toBe(false));
      expect(usage.hiddenCost).toBeNull();
      expect(usage.hiddenKinds).toEqual({ automated: true, oneShot: false });
    });

    it("clears the old scope's amount at once, even when the main read fails", async () => {
      const { usage, sessions } = await revealThenFail();
      usageServiceMocks.getApiV1UsageSummary.mockRejectedValue(new Error("boom"));
      sessions.filters.project = "other";
      await usage.fetchAll();
      expect(usage.hiddenCost).toBeNull();
      expect(usage.hiddenKinds).toEqual({ automated: true, oneShot: false });
    });

    it("ends the counted state when the other kind is hidden by hand", async () => {
      mockCostsByFilters();
      const { usage, sessions } = await setup(true, false);
      await usage.fetchAll();
      usage.countHiddenSessions();
      await usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(2));

      sessions.filters.includeOneShot = false;
      await usage.fetchAll();
      await vi.waitFor(() => expect(hiddenReads()).toHaveLength(3));
      expect(hiddenReads()[2]?.[0]).toEqual(
        expect.objectContaining({ include_one_shot: true, include_automated: true }),
      );
      // Shown $13 (automated only); all kinds make $14.
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(1_000_000));
      expect(usage.hiddenCounted).toBe(false);
    });

    it("skips the hidden read in token mode and clears the amount on a mode change", async () => {
      mockCostsByFilters();
      const { usage } = await setup(true, false);
      await usage.fetchAll();
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(3_000_000));

      usage.setMode("token");
      expect(usage.hiddenCost).toBeNull();
      await usage.fetchAll();
      expect(hiddenReads()).toHaveLength(1);

      usage.setMode("cost");
      await vi.waitFor(() => expect(usage.hiddenCost?.microdollars).toBe(3_000_000));
    });

    it("does not count the hidden read as the page being busy", async () => {
      usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(usageSummary(10));
      usageServiceMocks.getApiV1UsageSummaryTotal.mockReturnValue(new Promise(() => {}));
      const { usage } = await setup(false, false);
      await usage.fetchAll();
      await vi.waitFor(() => expect(usage.querying.hidden).toBe(true));
      expect(usage.isQuerying).toBe(false);
    });

    it("clears the amount when the scope changes", async () => {
      mockCostsByFilters();
      const { usage, sessions } = await setup(false, false);
      await usage.fetchAll();
      await vi.waitFor(() => expect(usage.hiddenCost).not.toBeNull());
      usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(usageSummary(10));
      usageServiceMocks.getApiV1UsageSummaryTotal.mockReturnValue(new Promise(() => {}));
      sessions.filters.project = "other";
      void usage.fetchAll();
      await vi.waitFor(() => expect(usage.hiddenCost).toBeNull());
    });

    it("aborts the hidden read with the other in-flight reads", async () => {
      let signal: AbortSignal | undefined;
      usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(usageSummary(10));
      usageServiceMocks.getApiV1UsageSummaryTotal.mockImplementation((_params, options) => {
        signal = options?.signal;
        return new Promise(() => {});
      });
      const { usage } = await setup(false, false);
      await usage.fetchAll();
      await vi.waitFor(() => expect(signal).toBeDefined());
      expect(signal?.aborted).toBe(false);
      usage.cancelInFlightReads();
      expect(signal?.aborted).toBe(true);
    });
  });

  it("passes shared session filters to usage endpoints", async () => {
    const { usage } = await loadStore();
    const { sessions } = await import("./sessions.svelte.js");

    sessions.filters.project = "proj-a";
    sessions.filters.machine = "host-a,host-b";
    sessions.filters.branch = "proj-a\u001fmain";
    sessions.filters.agent = "claude,codex";
    sessions.filters.termination = "abandoned";
    sessions.filters.minUserMessages = 5;
    sessions.filters.includeOneShot = false;
    sessions.filters.includeAutomated = true;
    sessions.filters.recentlyActive = true;

    await usage.fetchAll();

    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        project: "proj-a",
        machine: "host-a,host-b",
        git_branch: "proj-a\u001fmain",
        agent: "claude,codex",
        termination: "abandoned",
        min_user_messages: 5,
        include_one_shot: false,
        include_automated: true,
      }),
    );
    const params = usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0];
    expect(params?.active_since).toEqual(expect.any(String));

    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        project: "proj-a",
        machine: "host-a,host-b",
        git_branch: "proj-a\u001fmain",
        agent: "claude,codex",
        termination: "abandoned",
        min_user_messages: 5,
        include_one_shot: false,
        include_automated: true,
        sort: "cost",
      }),
    );
  });

  it("requests top sessions sorted by tokens in token mode", async () => {
    const { usage } = await loadStore();
    usage.mode = "token";
    usage.setSelectedTokenTypes(["output"]);
    await usage.fetchTopSessions();
    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        sort: "tokens",
        token_types: "output",
      }),
    );
  });

  it("defaults to all token types and rejects an empty selection", async () => {
    const { usage } = await loadStore();

    expect(usage.selectedTokenTypes).toEqual(["input", "cache_write", "cache_read", "output"]);
    expect(usage.setSelectedTokenTypes(["output"])).toBe(true);
    expect(usage.selectedTokenTypes).toEqual(["output"]);
    expect(usage.setSelectedTokenTypes([])).toBe(false);
    expect(usage.selectedTokenTypes).toEqual(["output"]);
  });

  it("invalidates token rankings when selected token types change", async () => {
    const { usage } = await loadStore();
    usage.mode = "token";
    await usage.fetchTopSessions();
    expect(usage.topSessions).not.toBeNull();

    expect(usage.setSelectedTokenTypes(["output"])).toBe(true);

    expect(usage.topSessions).toBeNull();
    expect(usage.errors.topSessions).toBeNull();
    expect(usage.loading.topSessions).toBe(false);
  });

  it("invalidates a ranking when the usage mode changes", async () => {
    const { usage } = await loadStore();
    await usage.fetchTopSessions();
    expect(usage.topSessions).not.toBeNull();

    expect(usage.setMode("token")).toBe(true);

    expect(usage.mode).toBe("token");
    expect(usage.topSessions).toBeNull();
    expect(usage.errors.topSessions).toBeNull();
    expect(usage.loading.topSessions).toBe(false);
  });

  it("preserves the current ranking when setting the same mode", async () => {
    const { usage } = await loadStore();
    await usage.fetchTopSessions();
    const current = usage.topSessions;

    expect(usage.setMode("cost")).toBe(false);
    expect(usage.topSessions).toBe(current);
  });

  it("aborts an in-flight ranking when the usage mode changes", async () => {
    usageServiceMocks.getApiV1UsageTopSessions.mockImplementationOnce(() => new Promise(() => {}));
    const { usage } = await loadStore();

    void usage.fetchTopSessions();
    await Promise.resolve();
    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.calls[0]?.[1]?.signal?.aborted).toBe(
      false,
    );

    usage.setMode("token");

    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.calls[0]?.[1]?.signal?.aborted).toBe(
      true,
    );
    expect(usage.topSessions).toBeNull();
  });

  it("passes exclusion filters to usage endpoints", async () => {
    const { usage } = await loadStore();

    usage.excludedProjects = "proj-a,proj-b";
    usage.excludedProjectKeys = "pl1:sha256:project";
    usage.excludedAgents = "codex";

    await usage.fetchAll();

    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        exclude_project: "proj-a,proj-b",
        exclude_project_key: "pl1:sha256:project",
        exclude_agent: "codex",
      }),
    );
    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        exclude_project: "proj-a,proj-b",
        exclude_project_key: "pl1:sha256:project",
        exclude_agent: "codex",
      }),
    );
  });

  it("toggles a project key and refreshes usage", async () => {
    const { usage } = await loadStore();
    const summary = usageServiceMocks.getApiV1UsageSummary;

    usage.toggleProjectKey("pl1:sha256:project");
    expect(usage.excludedProjectKeys).toBe("pl1:sha256:project");
    await vi.waitFor(() =>
      expect(summary.mock.lastCall?.[0]).toEqual(
        expect.objectContaining({ exclude_project_key: "pl1:sha256:project" }),
      ),
    );

    usage.toggleProjectKey("pl1:sha256:project");
    expect(usage.excludedProjectKeys).toBe("");
    await vi.waitFor(() => expect(summary.mock.lastCall?.[0]?.exclude_project_key).toBeUndefined());
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
  });

  it.each(["excluded", "excluded recovery failure", "selected", "zoomed"] as const)(
    "refreshes response-scoped %s project keys after archive identity changes",
    async (scope) => {
      const original = usageServiceMocks.getApiV1UsageSummary.getMockImplementation();
      const { usage } = await loadStore();
      const back = vi.spyOn(window.history, "back").mockImplementation(() => {});
      const excluded = scope.startsWith("excluded");
      const failRecovery = scope === "excluded recovery failure";
      let rejectSummary!: (error: Error) => void;
      if (excluded) {
        await usage.fetchAll();
        usageServiceMocks.getApiV1UsageSummary.mockClear();
        usageServiceMocks.getApiV1UsageTopSessions.mockClear();
        usageServiceMocks.getApiV1UsagePairwiseComparison.mockClear();
        usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
          () =>
            new Promise((_, reject) => {
              rejectSummary = reject;
            }),
        );
        if (failRecovery)
          usageServiceMocks.getApiV1UsageSummary.mockRejectedValueOnce(
            new Error("recovery failed"),
          );
        usage.excludedProjectKeys = "pl1:sha256:stale";
      } else {
        usage.selectedProjectKey = "pl1:sha256:stale";
        if (scope === "zoomed") usage.setOpenProject(usage.selectedProjectKey);
        usage.selectedTimeRange = { from: "2024-01-08", to: "2024-01-14" };
        usageServiceMocks.getApiV1UsageSummary.mockImplementation((params) =>
          params.project_key || params.exclude_project_key
            ? Promise.reject(
                new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
              )
            : Promise.resolve(usageSummary(9)),
        );
      }

      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
      const refresh = usage.fetchAll({ preserveTimeRange: !excluded });
      const selectedComparison = usagePairwiseComparison();
      if (excluded) {
        selectedComparison.left.value = "gpt-4o";
        usageServiceMocks.getApiV1UsagePairwiseComparison
          .mockResolvedValueOnce(selectedComparison)
          .mockResolvedValueOnce(selectedComparison);
        usage.setPairwiseSide("left", { value: "gpt-4o" });
        rejectSummary(
          new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
        );
      }
      await refresh;
      warn.mockRestore();

      expect(usage.excludedProjectKeys).toBe("");
      expect(usage.summary).not.toBeNull();
      expect(back).not.toHaveBeenCalled();
      if (excluded) {
        expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledTimes(2);
        expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[0]?.[0]).toEqual(
          expect.objectContaining({
            exclude_project_key: "pl1:sha256:stale",
          }),
        );
        expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[1]?.[0]).toEqual(
          expect.not.objectContaining({ exclude_project_key: expect.anything() }),
        );
        expect(usageServiceMocks.getApiV1UsageTopSessions).toHaveBeenCalledTimes(
          failRecovery ? 1 : 2,
        );
        if (!failRecovery) {
          expect(usageServiceMocks.getApiV1UsageComparison.mock.lastCall?.[0]).not.toHaveProperty(
            "exclude_project_key",
          );
          expect(usage.summary?.comparison).toEqual(usageComparison());
        }
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(3);
        expect(
          usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0],
        ).not.toHaveProperty("exclude_project_key");
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0]).toMatchObject({
          left_value: "gpt-4o",
          right_value: "gpt-4o",
        });
        expect(usage.pairwiseComparison).toEqual(selectedComparison);
        expect(usage.pairwiseSelection).toEqual({
          left: { dimension: "model", value: "gpt-4o" },
          right: { dimension: "model", value: "gpt-4o" },
        });
      } else {
        expect(usage.selectedProjectKey).toBe("");
        expect(usage.zoomedProject).toBeNull();
        expect(usage.errors.summary).toBeNull();
        expect(usage.selectedTimeRange).toEqual({ from: "2024-01-08", to: "2024-01-14" });
        expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledTimes(6);
        expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[5]![0]).toEqual(
          expect.objectContaining({ from: usage.from, to: usage.to }),
        );
      }
      back.mockRestore();
      usage.cancelInFlightReads();
      if (original) usageServiceMocks.getApiV1UsageSummary.mockImplementation(original);
    },
  );

  it("recovers a stale persisted opaque branch selection", async () => {
    const staleBranch = "pl1:sha256:stale\u001fmain";
    const storage = installStorage({
      "usage-filters": JSON.stringify({
        selectedGitBranch: staleBranch,
      }),
    });
    usageServiceMocks.getApiV1UsageSummary
      .mockRejectedValueOnce(
        new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
      )
      .mockResolvedValueOnce(usageSummary());
    const { usage } = await loadStore();

    await usage.fetchAll();

    expect(usage.selectedGitBranch).toBe("main");
    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledTimes(2);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[0]?.[0]).toEqual(
      expect.objectContaining({ selected_git_branch: staleBranch }),
    );
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[1]?.[0]).toEqual(
      expect.objectContaining({ selected_git_branch: "main" }),
    );
    expect(usageServiceMocks.getApiV1UsageTopSessions).toHaveBeenCalledTimes(2);
    expect(JSON.parse(storage.getItem("usage-filters") ?? "{}").selectedGitBranch).toBe("main");
    expect(usage.summary).not.toBeNull();
  });

  it("recovers a stale opaque URL branch during a cached refetch", async () => {
    const staleBranch = "pl1:sha256:stale\u001fmain";
    const { usage } = await loadStore();
    await usage.fetchSummary({ loadComparison: false });
    const summaryCalls = usageServiceMocks.getApiV1UsageSummary.mock.calls.length;
    usage.selectedGitBranch = staleBranch;
    usageServiceMocks.getApiV1UsageSummary
      .mockRejectedValueOnce(
        new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
      )
      .mockResolvedValueOnce(usageSummary(2));

    await usage.fetchAll();

    expect(usage.selectedGitBranch).toBe("main");
    expect(usage.summary?.totals.totalCost).toEqual(testMoney(2));
    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledTimes(summaryCalls + 2);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ selected_git_branch: "main" }),
    );
  });

  it("preserves a valid qualified branch while clearing a stale project key", async () => {
    const validBranch = "pl1:sha256:valid\u001fmain";
    usageServiceMocks.getApiV1UsageSummary
      .mockRejectedValueOnce(
        new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
      )
      .mockResolvedValueOnce(usageSummary());
    const { usage } = await loadStore();
    usage.excludedProjectKeys = "pl1:sha256:stale";
    usage.selectedGitBranch = validBranch;

    await usage.fetchAll();

    expect(usage.excludedProjectKeys).toBe("");
    expect(usage.selectedGitBranch).toBe(validBranch);
    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledTimes(2);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ selected_git_branch: validBranch }),
    );
  });

  it("falls back after both project and branch keys prove stale", async () => {
    const staleBranch = "pl1:sha256:stale-branch\u001fmain";
    usageServiceMocks.getApiV1UsageSummary
      .mockRejectedValueOnce(
        new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
      )
      .mockRejectedValueOnce(
        new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
      )
      .mockResolvedValueOnce(usageSummary());
    const { usage } = await loadStore();
    usage.excludedProjectKeys = "pl1:sha256:stale-project";
    usage.selectedGitBranch = staleBranch;

    await usage.fetchAll();

    expect(usage.excludedProjectKeys).toBe("");
    expect(usage.selectedGitBranch).toBe("main");
    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledTimes(3);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ selected_git_branch: "main" }),
    );
    expect(usage.summary).not.toBeNull();
  });

  it("passes the branch selection to usage endpoints", async () => {
    const { usage } = await loadStore();

    usage.selectedGitBranch = "proj-a\u001fmain\u001eproj-b\u001fdev";

    await usage.fetchAll();

    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        selected_git_branch: "proj-a\u001fmain\u001eproj-b\u001fdev",
      }),
    );
    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        selected_git_branch: "proj-a\u001fmain\u001eproj-b\u001fdev",
      }),
    );
  });

  it("sends the sidebar branch filter and the local selection as separate params", async () => {
    const { usage } = await loadStore();
    const { sessions } = await import("./sessions.svelte.js");

    sessions.filters.branch = "proj-a\u001fmain\u001eproj-b\u001fdev";
    usage.selectedGitBranch = "proj-c\u001ffeat";
    await usage.fetchAll();

    // The server resolves project keys and intersects the two lists, so a
    // selection with no overlap is not collapsed or dropped in the browser.
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        git_branch: "proj-a\u001fmain\u001eproj-b\u001fdev",
        selected_git_branch: "proj-c\u001ffeat",
      }),
    );
  });

  it("scopes the local branch selection to the sidebar project filter", async () => {
    const { usage } = await loadStore();
    const { sessions } = await import("./sessions.svelte.js");
    const tokenA = "proj-a\u001fmain";
    const tokenB = "proj-b\u001fdev";

    sessions.filters.project = "proj-a";
    usage.selectedGitBranch = `main\u001e${tokenA}\u001e${tokenB}`;
    await usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        selected_git_branch: `main\u001e${tokenA}`,
        project: "proj-a",
      }),
    );

    // Plain names remain valid when a different project is pinned; only
    // conflicting legacy project-pair tokens are removed.
    sessions.filters.project = "proj-c";
    await usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ project: "proj-c" }),
    );
    const params = usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0];
    expect(params?.selected_git_branch).toBe("main");
  });

  it("keeps a clicked branch matching the legacy sidebar token for its project", async () => {
    const { usage } = await loadStore();
    const { sessions } = await import("./sessions.svelte.js");
    const legacy = "alpha\u001fmain";
    const clicked = "pl1:sha256:alpha\u001fmain";
    sessions.filters.branch = legacy;
    usage.summary = usageSummaryWithBranch();

    usage.toggleBranch(clicked);

    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ git_branch: legacy, selected_git_branch: legacy }),
    );
    expect(usage.isBranchSelected(clicked)).toBe(true);
    usage.cancelInFlightReads();

    // A reload has no usage rows to resolve the key, so the stored
    // selection must still match the sidebar on the first request.
    const reloaded = await loadStore();
    const reloadedSessions = await import("./sessions.svelte.js");
    reloadedSessions.sessions.filters.branch = legacy;
    await reloaded.usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ git_branch: legacy, selected_git_branch: legacy }),
    );
  });

  // A path-like project has no label in usage rows, so the browser cannot
  // tell which legacy sidebar token an opaque key stands for.
  it("sends a stored opaque branch key beside a legacy sidebar token it cannot resolve", async () => {
    const { usage } = await loadStore();
    const { sessions } = await import("./sessions.svelte.js");
    const selected = "pl1:sha256:alpha\u001fmain";
    sessions.filters.branch = "/repos/alpha\u001fmain";
    usage.selectedGitBranch = selected;

    await usage.fetchAll();

    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[0]?.[0]).toEqual(
      expect.objectContaining({
        git_branch: "/repos/alpha\u001fmain",
        selected_git_branch: selected,
      }),
    );
  });

  it("preserves a legacy branch token when toggled by plain branch name", async () => {
    const { usage } = await loadStore();
    const token = "proj-amain";
    usage.selectedGitBranch = token;

    usage.toggleBranch("feature");
    expect(usage.selectedGitBranch).toBe(`${token}feature`);

    usage.toggleBranch("main");
    expect(usage.selectedGitBranch).toBe("feature");
  });

  it("toggles the branch selection with the list separator", async () => {
    const { usage } = await loadStore();
    const tokenA = "proj-a\u001fmain";
    const tokenB = "proj-b\u001fmain";

    usage.toggleBranch(tokenA);
    usage.toggleBranch(tokenB);
    expect(usage.selectedGitBranch).toBe(`${tokenA}\u001e${tokenB}`);
    expect(usage.isBranchSelected(tokenA)).toBe(true);
    expect(usage.isBranchSelected(tokenB)).toBe(true);
    expect(usage.hasActiveFilters).toBe(true);

    usage.toggleBranch(tokenA);
    expect(usage.selectedGitBranch).toBe(tokenB);
    expect(usage.isBranchSelected(tokenA)).toBe(false);
    expect(usage.isBranchSelected(tokenB)).toBe(true);

    usage.selectAllBranches();
    expect(usage.selectedGitBranch).toBe("");
  });

  it.each(["default", "rolled dates", "excluded model", "empty range"] as const)(
    "starts the %s comparison before totals and adopts its echo",
    async (scenario) => {
      vi.useFakeTimers({ toFake: ["Date"] });
      try {
        vi.setSystemTime(new Date("2026-06-15T16:00:00Z"));
        const { usage } = await loadStore();
        if (scenario !== "default") await usage.fetchAll();
        usageServiceMocks.getApiV1UsagePairwiseComparison.mockClear();
        let resolveSummary!: (value: UsageSummaryResponse) => void;
        let resolvePair!: (value: ServiceUsagePairwiseComparisonResponse) => void;
        usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolveSummary = resolve;
            }),
        );
        usageServiceMocks.getApiV1UsagePairwiseComparison.mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolvePair = resolve;
            }),
        );
        if (scenario === "rolled dates") vi.setSystemTime(new Date("2026-06-16T16:00:00Z"));
        if (scenario === "excluded model") usage.excludedModels = "claude-sonnet-4-20250514";
        if (scenario === "empty range") usage.applyDateRange("2024-02-01", "2024-02-29");
        const refresh = usage.fetchAll();
        const params = usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0];
        if (scenario === "default") {
          expect(params).not.toHaveProperty("left_value");
          expect(params).not.toHaveProperty("right_value");
          expect(usage.summary).toBeNull();
        } else {
          expect(params).toMatchObject({
            left_value: "claude-sonnet-4-20250514",
            right_value: "gpt-4o",
            fallback_to_default: true,
          });
          if (scenario === "rolled dates")
            expect(params).toMatchObject({ from: "2026-05-18", to: "2026-06-16" });
          else if (scenario === "empty range")
            expect(params).toMatchObject({ from: "2024-02-01", to: "2024-02-29" });
          else expect(params).toMatchObject({ exclude_model: "claude-sonnet-4-20250514" });
        }
        expect(usage.pairwiseComparison).toBeNull();
        const comparison = usagePairwiseComparison();
        if (scenario === "default" || scenario === "rolled dates")
          comparison.left.value = "new-model";
        if (scenario === "excluded model") {
          comparison.left = { ...comparison.left, dimension: "project", value: "pl1:sha256:alpha" };
          comparison.right = {
            ...comparison.right,
            dimension: "project",
            value: "pl1:sha256:beta",
          };
        }
        if (scenario === "empty range") {
          delete comparison.left.dimension;
          delete comparison.left.value;
          delete comparison.right.dimension;
          delete comparison.right.value;
        }
        resolvePair(comparison);
        await vi.waitFor(() => expect(usage.pairwiseComparison).toEqual(comparison));
        resolveSummary(
          scenario === "excluded model"
            ? usageSummaryWithOptions({ projects: ["alpha", "beta"], models: ["gpt-4o"] })
            : scenario === "empty range"
              ? usageSummaryWithOptions({ projects: [], models: [] })
              : usageSummary(),
        );
        await refresh;
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(1);
        expect(usage.lastUpdatedAt).not.toBeNull();
        expect(usage.pairwiseSelection).toEqual({
          left: {
            dimension: comparison.left.dimension ?? "model",
            value: comparison.left.value ?? "",
          },
          right: {
            dimension: comparison.right.dimension ?? "model",
            value: comparison.right.value ?? "",
          },
        });
      } finally {
        vi.useRealTimers();
      }
    },
  );

  it.each(["success", "recently active success", "failure", "aborted first load"] as const)(
    "finishes a comparison when totals fail, comparison %s",
    async (outcome) => {
      const { usage } = await loadStore();
      vi.useFakeTimers({ toFake: ["Date"] });
      vi.setSystemTime(new Date("2026-06-15T16:00:00Z"));
      const { sessions } = await import("./sessions.svelte.js");
      sessions.filters.recentlyActive = outcome === "recently active success";
      if (outcome === "aborted first load") {
        usageServiceMocks.getApiV1UsagePairwiseComparison.mockImplementationOnce(
          () => new Promise(() => {}),
        );
        void usage.fetchAll();
        await vi.waitFor(() =>
          expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(1),
        );
        expect(usage.loading.pairwise).toBe(true);
      } else {
        await usage.fetchAll();
      }
      usageServiceMocks.getApiV1UsagePairwiseComparison.mockClear();
      let rejectSummary!: (error: Error) => void;
      let resolvePair!: (value: ServiceUsagePairwiseComparisonResponse) => void;
      let rejectPair!: (error: Error) => void;
      usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            rejectSummary = reject;
          }),
      );
      usageServiceMocks.getApiV1UsagePairwiseComparison.mockImplementationOnce(
        () =>
          new Promise((resolve, reject) => {
            resolvePair = resolve;
            rejectPair = reject;
          }),
      );
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
      try {
        let finished = false;
        const refresh = usage.fetchAll().then(() => {
          finished = true;
        });
        if (outcome === "recently active success") {
          expect(
            usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0],
          ).toHaveProperty("active_since");
          vi.setSystemTime(new Date("2026-06-15T16:01:00Z"));
        }
        expect(finished).toBe(false);
        rejectSummary(new Error("totals failed"));
        await vi.waitFor(() => expect(usage.querying.summary).toBe(false));
        await new Promise((resolve) => setTimeout(resolve, 0));
        expect(finished).toBe(false);
        expect(usage.querying.pairwise).toBe(true);
        if (outcome === "failure") rejectPair(new Error("comparison failed"));
        else resolvePair(usagePairwiseComparison());
        await refresh;
        expect(finished).toBe(true);
        expect(usage.loading.pairwise).toBe(false);
        expect(usage.querying.pairwise).toBe(false);
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(1);
        // A failed refresh keeps the earlier comparison and reports the failure.
        expect(usage.errors.pairwise).toBe(outcome === "failure" ? "comparison failed" : null);
        expect(usage.pairwiseComparison).toEqual(usagePairwiseComparison());
        if (outcome !== "aborted first load") expect(usage.summary).not.toBeNull();
      } finally {
        warn.mockRestore();
        sessions.filters.recentlyActive = false;
        vi.useRealTimers();
      }
    },
  );

  it("keeps a recently active comparison visible through a later refresh", async () => {
    const { usage } = await loadStore();
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-06-15T16:00:00Z"));
    const { sessions } = await import("./sessions.svelte.js");
    sessions.filters.recentlyActive = true;
    try {
      await usage.fetchAll();
      expect(usage.pairwiseComparison).toEqual(usagePairwiseComparison());
      vi.setSystemTime(new Date("2026-06-15T16:01:00Z"));
      usageServiceMocks.getApiV1UsagePairwiseComparison.mockClear();
      const refresh = usage.fetchAll();
      expect(usage.pairwiseComparison).toEqual(usagePairwiseComparison());
      await refresh;
      expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(1);
      const request = usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0];
      expect(request).toHaveProperty("active_since", "2026-06-14T16:01:00.000Z");
      expect(request).not.toHaveProperty("fallback_to_default");
    } finally {
      sessions.filters.recentlyActive = false;
      vi.useRealTimers();
    }
  });

  it.each(["ready totals", "pending totals"])(
    "waits for a selector replacement before completing the refresh, %s",
    async (scenario) => {
      const pendingTotals = scenario === "pending totals";
      const { usage } = await loadStore();
      await usage.fetchAll();
      let resolveOld!: (value: ServiceUsagePairwiseComparisonResponse) => void;
      let resolveNew!: (value: ServiceUsagePairwiseComparisonResponse) => void;
      usageServiceMocks.getApiV1UsagePairwiseComparison
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolveOld = resolve;
            }),
        )
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolveNew = resolve;
            }),
        );
      let resolveSummary!: (value: UsageSummaryResponse) => void;
      if (pendingTotals) {
        usage.applyDateRange("2024-02-01", "2024-02-29");
        usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolveSummary = resolve;
            }),
        );
      }
      let finished = false;
      const refresh = usage.fetchAll().then(() => {
        finished = true;
        return usage.pairwiseComparison?.left.totalTokens;
      });
      await vi.waitFor(() => expect(usage.loading.summary).toBe(false));
      usage.setPairwiseSide("left", { value: "gpt-4o" });
      expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0]).toMatchObject({
        left_dimension: "model",
        left_value: "gpt-4o",
        right_dimension: "model",
        right_value: "gpt-4o",
      });
      expect(
        usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0],
      ).not.toHaveProperty("fallback_to_default");
      resolveOld(usagePairwiseComparison());
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(finished).toBe(false);
      const replacement = usagePairwiseComparison();
      replacement.left.value = "gpt-4o";
      replacement.left.totalTokens = 900;
      resolveNew(replacement);
      if (pendingTotals) {
        await vi.waitFor(() => expect(usage.pairwiseComparison).toEqual(replacement));
        const fallback = usagePairwiseComparison();
        fallback.left.value = "model-b";
        fallback.right.value = "model-c";
        fallback.left.totalTokens = 700;
        let resolveFallback!: (value: ServiceUsagePairwiseComparisonResponse) => void;
        usageServiceMocks.getApiV1UsagePairwiseComparison.mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolveFallback = resolve;
            }),
        );
        resolveSummary(usageSummaryWithOptions({ projects: [], models: ["model-b", "model-c"] }));
        await vi.waitFor(() =>
          expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(4),
        );
        await new Promise((resolve) => setTimeout(resolve, 0));
        expect(finished).toBe(false);
        resolveFallback(fallback);
        expect(await refresh).toBe(700);
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(4);
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0]).toMatchObject({
          left_value: "gpt-4o",
          right_value: "gpt-4o",
          fallback_to_default: true,
        });
      } else {
        expect(await refresh).toBe(900);
        expect(
          usageServiceMocks.getApiV1UsagePairwiseComparison.mock.calls[1]?.[0],
        ).not.toHaveProperty("fallback_to_default");
      }
      expect(usage.lastUpdatedAt).not.toBeNull();
      expect(usage.pairwiseComparison?.left.totalTokens).toBe(pendingTotals ? 700 : 900);
      expect(usage.pairwiseSelection).toEqual({
        left: { dimension: "model", value: pendingTotals ? "model-b" : "gpt-4o" },
        right: { dimension: "model", value: pendingTotals ? "model-c" : "gpt-4o" },
      });
    },
  );

  it("preserves a half-picked dimension until a refresh offers values", async () => {
    const { usage } = await loadStore();
    const noProjects = usageSummaryWithOptions({
      projects: [],
      models: ["claude-sonnet-4-20250514", "gpt-4o"],
    });
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValueOnce(noProjects);
    await usage.fetchAll();
    usageServiceMocks.getApiV1UsagePairwiseComparison.mockClear();
    usage.setPairwiseSide("right", { dimension: "project" });
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValueOnce(noProjects);
    await usage.fetchAll();
    expect(usage.lastUpdatedAt).not.toBeNull();
    expect(usage.pairwiseSelection).toEqual({
      left: { dimension: "model", value: "claude-sonnet-4-20250514" },
      right: { dimension: "project", value: "" },
    });
    expect(usageServiceMocks.getApiV1UsagePairwiseComparison).not.toHaveBeenCalled();
    expect(usage.pairwiseComparison).toBeNull();
    const comparison = usagePairwiseComparison();
    comparison.right = { ...comparison.right, dimension: "project", value: "pl1:sha256:alpha" };
    usageServiceMocks.getApiV1UsagePairwiseComparison.mockResolvedValueOnce(comparison);
    usage.applyDateRange("2024-01-01", "2024-03-31");
    await usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(1);
    expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0]).toMatchObject({
      from: "2024-01-01",
      to: "2024-03-31",
      left_value: "claude-sonnet-4-20250514",
      right_dimension: "project",
      right_value: "pl1:sha256:alpha",
    });
    expect(usage.pairwiseSelection.right).toEqual({
      dimension: "project",
      value: "pl1:sha256:alpha",
    });
    expect(usage.pairwiseComparison).toEqual(comparison);
  });

  it.each(["changed filters", "deleted project"] as const)(
    "clears stale pairwise results after %s without selector changes",
    async (scenario) => {
      const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
      try {
        const { usage } = await loadStore();

        if (scenario === "deleted project") {
          const remembered = usagePairwiseComparison();
          remembered.right = {
            ...remembered.right,
            dimension: "project",
            value: "pl1:sha256:alpha",
          };
          usageServiceMocks.getApiV1UsagePairwiseComparison.mockResolvedValueOnce(remembered);
        }
        await usage.fetchAll();
        if (scenario === "deleted project") {
          usageServiceMocks.getApiV1UsageSummary.mockResolvedValueOnce(
            usageSummaryWithOptions({
              projects: ["beta"],
              models: ["claude-sonnet-4-20250514", "gpt-4o"],
            }),
          );
          let resolveFallback!: (value: ServiceUsagePairwiseComparisonResponse) => void;
          usageServiceMocks.getApiV1UsagePairwiseComparison.mockClear();
          usageServiceMocks.getApiV1UsagePairwiseComparison
            .mockRejectedValueOnce(
              new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
            )
            .mockImplementationOnce(
              () =>
                new Promise((resolve) => {
                  resolveFallback = resolve;
                }),
            );
          const refresh = usage.fetchAll();
          await vi.waitFor(() =>
            expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(2),
          );
          const [initial, fallback] = usageServiceMocks.getApiV1UsagePairwiseComparison.mock.calls;
          expect(initial?.[0]).toMatchObject({
            right_dimension: "project",
            right_value: "pl1:sha256:alpha",
          });
          expect(initial?.[0]).not.toHaveProperty("fallback_to_default");
          expect(fallback?.[0]).toEqual({ ...initial?.[0], fallback_to_default: true });
          expect(usage.pairwiseComparison).toBeNull();
          resolveFallback(usagePairwiseComparison());
          await refresh;
          expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(2);
          expect(usage.pairwiseComparison).toEqual(usagePairwiseComparison());
          expect(usage.pairwiseSelection.right).toEqual({ dimension: "model", value: "gpt-4o" });
          expect(usage.errors.pairwise).toBeNull();
          return;
        }
        expect(usage.pairwiseComparison).toEqual(usagePairwiseComparison());

        usageServiceMocks.getApiV1UsagePairwiseComparison.mockRejectedValueOnce(
          new Error("pairwise failed"),
        );

        usage.applyDateRange("2024-02-01", "2024-02-29");
        await usage.fetchAll();

        expect(usage.pairwiseSelection).toEqual({
          left: {
            dimension: "model",
            value: "claude-sonnet-4-20250514",
          },
          right: {
            dimension: "model",
            value: "gpt-4o",
          },
        });
        expect(usage.pairwiseComparison).toBeNull();
        expect(usage.errors.pairwise).toBe("pairwise failed");
        usageServiceMocks.getApiV1UsagePairwiseComparison.mockClear();
        usageServiceMocks.getApiV1UsageSummary.mockRejectedValueOnce(
          new Error("range request failed"),
        );
        usage.setTimeRange("2024-02-07", "2024-02-10");
        await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(2);
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.calls[0]?.[0]).toMatchObject({
          from: "2024-02-07",
          to: "2024-02-10",
        });
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.lastCall?.[0]).toMatchObject({
          from: "2024-02-01",
          to: "2024-02-29",
        });
        expect(usage.pairwiseComparison).toEqual(usagePairwiseComparison());
      } finally {
        warn.mockRestore();
      }
    },
  );

  it("replaces a deleted project when a picker change cancels comparison recovery", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      const { usage } = await loadStore();
      const remembered = usagePairwiseComparison();
      remembered.right = { ...remembered.right, dimension: "project", value: "pl1:sha256:alpha" };
      usageServiceMocks.getApiV1UsagePairwiseComparison.mockResolvedValueOnce(remembered);
      await usage.fetchAll();
      usageServiceMocks.getApiV1UsageSummary.mockResolvedValueOnce(
        usageSummaryWithOptions({
          projects: ["beta"],
          models: ["claude-sonnet-4-20250514", "gpt-4o"],
        }),
      );
      usageServiceMocks.getApiV1UsagePairwiseComparison.mockClear();
      usageServiceMocks.getApiV1UsagePairwiseComparison
        .mockRejectedValueOnce(
          new apiRuntimeMocks.ApiError(400, "unknown project key", "unknown_project_key"),
        )
        .mockImplementationOnce(
          (_request, options) =>
            new Promise((_resolve, reject) => {
              options?.signal?.addEventListener("abort", () =>
                reject(new DOMException("aborted", "AbortError")),
              );
            }),
        )
        .mockResolvedValueOnce(usagePairwiseComparison());
      const refresh = usage.fetchAll();
      await vi.waitFor(() =>
        expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(2),
      );

      usage.setPairwiseSide("left", { value: "gpt-4o" });
      await refresh;

      const picked = usageServiceMocks.getApiV1UsagePairwiseComparison.mock.calls[2]?.[0];
      expect(picked).toMatchObject({
        left_dimension: "model",
        left_value: "gpt-4o",
        right_dimension: "project",
        right_value: "pl1:sha256:beta",
      });
    } finally {
      warn.mockRestore();
    }
  });

  it("picks a named project when unnamed usage costs the most", async () => {
    const { usage } = await loadStore();
    usage.summary = usageSummaryWithOptions({ projects: ["", "alpha"], models: ["gpt-4o"] });
    usage.pairwiseSelection.right = { dimension: "model", value: "gpt-4o" };

    usage.setPairwiseSide("left", { dimension: "project" });

    expect(usage.pairwiseSelection.left).toEqual({
      dimension: "project",
      value: "pl1:sha256:alpha",
    });
  });

  it("clears pairwise querying when a selector change leaves no comparable values", async () => {
    const { usage } = await loadStore();

    usageServiceMocks.getApiV1UsagePairwiseComparison.mockImplementationOnce(
      () => new Promise(() => {}),
    );

    void usage.fetchAll();
    await vi.waitFor(() =>
      expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(1),
    );

    usage.summary = usageSummaryWithOptions({
      projects: [],
      models: ["gpt-4o"],
    });

    usage.pairwiseSelection.right = { dimension: "model", value: "gpt-4o" };
    usage.setPairwiseSide("left", { dimension: "project" });

    expect(usage.pairwiseSelection.left).toEqual({
      dimension: "project",
      value: "",
    });
    expect(usage.loading.pairwise).toBe(false);
    expect(usage.querying.pairwise).toBe(false);
  });

  it("records refresh time and preserves data marked during a read", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(new Date("2026-06-15T16:00:00Z"));
      const { usage } = await loadStore();

      usage.markNewData();
      expect(usage.hasNewData).toBe(true);
      await usage.fetchAll();

      expect(usage.lastUpdatedAt).toBe(new Date("2026-06-15T16:00:00Z").getTime());
      expect(usage.hasNewData).toBe(false);

      usage.markNewData();

      const pending = Promise.withResolvers<UsageSummaryResponse>();
      usageServiceMocks.getApiV1UsageSummary.mockReturnValueOnce(pending.promise);
      vi.setSystemTime(new Date("2026-06-15T16:03:00Z"));
      const refresh = usage.fetchAll();
      expect(usage.hasNewData).toBe(false);
      usage.markNewData();
      pending.resolve(usageSummary(15));
      await refresh;

      expect(usage.lastUpdatedAt).toBe(new Date("2026-06-15T16:03:00Z").getTime());
      expect(usage.hasNewData).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it("records how long the full refresh took, from request to data applied", async () => {
    vi.useFakeTimers({ toFake: ["Date", "performance"] });
    try {
      const { usage } = await loadStore();
      expect(usage.lastQueryDurationMs).toBeNull();

      // The slowest panel bounds the refresh: top sessions lands 400 ms in.
      usageServiceMocks.getApiV1UsageTopSessions.mockImplementationOnce(async () => {
        vi.advanceTimersByTime(400);
        return [];
      });
      await usage.fetchAll();

      expect(usage.lastQueryDurationMs).toBe(400);
      expect(usage.lastQuerySteps[0]?.name).toBe("summary");
      expect(usage.lastQuerySteps).toContainEqual({
        name: "topSessions",
        startMs: 0,
        durationMs: 400,
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("excludes waiting for the window summary from comparison apply time", async () => {
    vi.useFakeTimers({ toFake: ["Date", "performance"] });
    try {
      const { usage } = await loadStore();
      usage.applyDateRange("2026-06-04", "2026-06-18");
      usage.summary = usageSummary(15);
      usage.selectedTimeRange = { from: "2026-06-07", to: "2026-06-10" };
      const windowResponse = Promise.withResolvers<UsageSummaryResponse>();
      usageServiceMocks.getApiV1UsageSummary
        .mockImplementationOnce(async () => {
          const data = usageSummary(3);
          attachResponseTiming(data, { sentAt: 0, headersAt: 10, bodyAt: 20 });
          return data;
        })
        .mockReturnValueOnce(windowResponse.promise);
      usageServiceMocks.getApiV1UsageComparison.mockImplementationOnce(async () => {
        const data = usageComparison();
        attachResponseTiming(data, { sentAt: 0, headersAt: 10, bodyAt: 30 });
        return data;
      });

      const refresh = usage.fetchAll({ preserveTimeRange: true });
      vi.advanceTimersByTime(100);
      windowResponse.resolve(usageSummary(15));
      await refresh;

      expect(usage.summary?.comparison).toEqual(usageComparison());
      const comparison = usage.lastQuerySteps.find((step) => step.name === "comparison")!;
      expect(comparison.segments!.find((segment) => segment.phase === "apply")).toEqual({
        phase: "apply",
        startMs: 100,
        durationMs: 0,
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("records the window summary as its own step and delays apply until both arrive", async () => {
    vi.useFakeTimers({ toFake: ["Date", "performance"] });
    try {
      const { usage } = await loadStore();
      usage.applyDateRange("2026-06-04", "2026-06-18");
      usage.summary = usageSummary(15);
      usage.selectedTimeRange = { from: "2026-06-07", to: "2026-06-10" };
      // The selected-range response lands 20 ms after it is sent, the
      // full-window one 60 ms after; the store applies both together.
      const timedSummary = async (params: { from?: string; to?: string }) => {
        const sentAt = performance.now();
        const isWindow = params.from === "2026-06-04" && params.to === "2026-06-18";
        const data = usageSummary(isWindow ? 15 : 3);
        await Promise.resolve();
        vi.advanceTimersByTime(isWindow ? 60 : 20);
        const at = performance.now();
        attachResponseTiming(data, { sentAt, headersAt: at, bodyAt: at });
        return data;
      };
      // One-shot for the two summary requests of this refresh only, so the
      // default mock stays in place for later tests.
      usageServiceMocks.getApiV1UsageSummary
        .mockImplementationOnce(timedSummary)
        .mockImplementationOnce(timedSummary);

      await usage.fetchAll({ preserveTimeRange: true });

      expect(usage.lastQuerySteps.map((step) => step.name).slice(0, 2)).toEqual([
        "summary",
        "contextSummary",
      ]);
      const summary = usage.lastQuerySteps.find((step) => step.name === "summary")!;
      const window = usage.lastQuerySteps.find((step) => step.name === "contextSummary")!;
      const windowBody = window.segments!.find((segment) => segment.phase === "download")!;
      // The selected-range body arrived first; its apply phase waits for the
      // window body instead of being drawn as render time.
      expect(summary.segments!.find((segment) => segment.phase === "apply")!.startMs).toBe(
        windowBody.startMs + windowBody.durationMs,
      );
      expect(
        summary.segments!.find((segment) => segment.phase === "download")!.startMs,
      ).toBeLessThan(windowBody.startMs);
    } finally {
      vi.useRealTimers();
    }
  });

  it("times the full-window attribution request with the other summary steps", async () => {
    vi.useFakeTimers({ toFake: ["Date", "performance"] });
    try {
      const { usage } = await loadStore();
      usage.applyDateRange("2026-06-04", "2026-06-18");
      usage.summary = usageSummary(15);
      usage.toggles.attribution.groupBy = "project";
      usage.selectedProjectKey = "pl1:sha256:alpha";
      usage.selectedTimeRange = { from: "2026-06-07", to: "2026-06-10" };
      // The unselected full-window response lands last.
      const timedSummary = async (params: { from?: string; project_key?: string }) => {
        const sentAt = performance.now();
        const data = usageSummary(3);
        await Promise.resolve();
        vi.advanceTimersByTime(params.from === "2026-06-04" && !params.project_key ? 90 : 20);
        const at = performance.now();
        attachResponseTiming(data, { sentAt, headersAt: at, bodyAt: at });
        return data;
      };
      for (let i = 0; i < 4; i++)
        usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(timedSummary);

      await usage.fetchAll({ preserveTimeRange: true });

      expect(usage.lastQuerySteps.map((step) => step.name).slice(0, 4)).toEqual([
        "summary",
        "contextSummary",
        "attributionSummary",
        "referenceSummary",
      ]);
      const step = (name: string) => usage.lastQuerySteps.find((entry) => entry.name === name)!;
      const referenceBody = step("referenceSummary").segments!.find(
        (segment) => segment.phase === "download",
      )!;
      expect(step("summary").segments!.find((segment) => segment.phase === "apply")!.startMs).toBe(
        referenceBody.startMs + referenceBody.durationMs,
      );
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not mark cached partial refresh failures as current", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      vi.setSystemTime(new Date("2026-06-15T16:00:00Z"));
      const { usage } = await loadStore();

      await usage.fetchAll();
      const previousUpdatedAt = usage.lastUpdatedAt;

      usageServiceMocks.getApiV1UsageTopSessions.mockRejectedValueOnce(
        new Error("top sessions failed"),
      );

      vi.setSystemTime(new Date("2026-06-15T16:05:00Z"));
      await usage.fetchAll();

      expect(usage.lastUpdatedAt).toBe(previousUpdatedAt);
    } finally {
      warn.mockRestore();
      vi.useRealTimers();
    }
  });

  it.each(["summary first", "comparison first"])(
    "starts comparison with summary during full refresh, %s",
    async (order) => {
      let resolveSummary!: (value: UsageSummaryResponse) => void;
      let resolveComparison!: (value: Comparison) => void;
      usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveSummary = resolve;
          }),
      );
      usageServiceMocks.getApiV1UsageComparison.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveComparison = resolve;
          }),
      );

      const { usage } = await loadStore();
      const fetch = usage.fetchAll();
      expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalled();
      expect(usageServiceMocks.getApiV1UsageComparison).toHaveBeenCalledTimes(1);
      expect(usageServiceMocks.getApiV1UsageTopSessions).toHaveBeenCalled();
      expect(usageServiceMocks.getApiV1UsageComparison.mock.lastCall?.[0]).toHaveProperty(
        "current_microdollars",
        0,
      );
      expect(usage.summary).toBeNull();

      if (order === "summary first") {
        resolveSummary(usageSummary(3));
        await vi.waitFor(() => expect(usage.summary?.totals.totalCost).toEqual(testMoney(3)));
        expect(usage.summary?.comparison).toBeUndefined();
        resolveComparison(usageComparison());
      } else {
        resolveComparison(usageComparison());
        await Promise.resolve();
        expect(usage.summary).toBeNull();
        resolveSummary(usageSummary(3));
      }
      await fetch;
      expect(usage.summary?.totals.totalCost).toEqual(testMoney(3));
      expect(usage.summary?.comparison).toEqual(usageComparison());
    },
  );

  it("aborts pending comparison when totals fail during full refresh", async () => {
    let rejectSummary!: (error: Error) => void;
    usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
      () =>
        new Promise((_, reject) => {
          rejectSummary = reject;
        }),
    );
    usageServiceMocks.getApiV1UsageComparison.mockImplementationOnce(
      (_params, { signal }) =>
        new Promise((_, reject) => {
          signal.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")));
        }),
    );
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const { usage } = await loadStore();
    const fetch = usage.fetchAll();
    const signal = usageServiceMocks.getApiV1UsageComparison.mock.lastCall?.[1].signal;
    expect(signal?.aborted).toBe(false);
    rejectSummary(new Error("Summary failed"));
    await fetch;
    expect(signal?.aborted).toBe(true);
    expect(usage.querying.comparison).toBe(false);
    warn.mockRestore();
  });

  it("tracks cached usage refetches as querying without first-load skeletons", async () => {
    const { usage } = await loadStore();

    await usage.fetchAll();
    expect(usage.summary).not.toBeNull();
    expect(usage.loading.summary).toBe(false);
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));

    let resolveSummary: ((value: UsageSummaryResponse) => void) | undefined;
    usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveSummary = resolve;
        }),
    );

    const refetch = usage.fetchAll();
    await Promise.resolve();

    expect(usage.loading.summary).toBe(false);
    expect(usage.querying.summary).toBe(true);
    expect(usage.isQuerying).toBe(true);

    resolveSummary?.(usageSummary(2));
    await refetch;

    expect(usage.querying.summary).toBe(false);
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usage.summary?.totals.totalCost).toEqual(testMoney(2));
  });

  it("aborts stale top sessions when a new full refresh starts", async () => {
    usageServiceMocks.getApiV1UsageTopSessions.mockImplementationOnce(() => new Promise(() => {}));
    usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(() => new Promise(() => {}));

    const { usage } = await loadStore();

    void usage.fetchTopSessions();
    await Promise.resolve();
    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.calls[0]?.[1]?.signal?.aborted).toBe(
      false,
    );

    void usage.fetchAll();
    await Promise.resolve();

    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.calls[0]?.[1]?.signal?.aborted).toBe(
      true,
    );
  });

  it("aborts visible panel requests on teardown", async () => {
    const response = Promise.withResolvers<UsageSummaryResponse>();
    usageServiceMocks.getApiV1UsageSummary
      .mockReturnValueOnce(response.promise)
      .mockResolvedValueOnce(usageSummary(7));
    const { usage } = await loadStore();

    const interrupted = usage.fetchSummary();
    await Promise.resolve();
    usage.cancelInFlightReads();

    expect(vi.mocked(UsageService.getApiV1UsageSummary).mock.calls[0]?.[1]?.signal?.aborted).toBe(
      true,
    );
    await usage.fetchSummary();
    response.resolve(usageSummary(1));
    await interrupted;
    expect(usage.summary?.totals.totalCost).toEqual(testMoney(7));
  });

  it("reuses summary params for top sessions during full refresh", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(new Date("2026-04-25T12:00:00"));
      let resolveSummary: ((value: UsageSummaryResponse) => void) | undefined;
      usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveSummary = resolve;
          }),
      );

      const { usage } = await loadStore();
      const { sessions } = await import("./sessions.svelte.js");
      sessions.filters.recentlyActive = true;

      const fetch = usage.fetchAll();
      await Promise.resolve();
      const summaryParams = usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0];

      vi.setSystemTime(new Date("2026-04-26T12:00:00"));
      resolveSummary?.(usageSummary());
      await fetch;

      const topSessionParams = usageServiceMocks.getApiV1UsageTopSessions.mock.lastCall?.[0];
      expect(topSessionParams?.active_since).toBe(summaryParams?.active_since);
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not let stale comparison abort the current comparison", async () => {
    const { usage } = await loadStore();
    const loaded = await usage.fetchSummary({ loadComparison: false });
    expect(loaded).not.toBeNull();
    if (!loaded) return;
    const loadedSummary = loaded;

    let resolveComparison: ((value: Comparison) => void) | undefined;
    usageServiceMocks.getApiV1UsageComparison.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveComparison = resolve;
        }),
    );
    const compare = usage as unknown as {
      fetchComparison: (
        summaryVersion: number,
        params: typeof loadedSummary.params,
        summary: Promise<typeof loadedSummary | null>,
      ) => Promise<void>;
    };

    const currentComparison = compare.fetchComparison(
      loadedSummary.version,
      loadedSummary.params,
      Promise.resolve(loadedSummary),
    );
    await Promise.resolve();
    const currentSignal = vi.mocked(UsageService.getApiV1UsageComparison).mock.calls[0]?.[1]
      ?.signal;
    expect(currentSignal).toBeDefined();
    expect(currentSignal?.aborted).toBe(false);

    await compare.fetchComparison(
      loadedSummary.version - 1,
      loadedSummary.params,
      Promise.resolve(loadedSummary),
    );

    expect(currentSignal?.aborted).toBe(false);
    expect(usageServiceMocks.getApiV1UsageComparison).toHaveBeenCalledTimes(1);

    resolveComparison?.(usageComparison());
    await currentComparison;
  });

  it("aborts active comparison when a newer summary starts", async () => {
    const { usage } = await loadStore();
    const loaded = await usage.fetchSummary({ loadComparison: false });
    expect(loaded).not.toBeNull();
    if (!loaded) return;
    const loadedSummary = loaded;

    usageServiceMocks.getApiV1UsageComparison.mockImplementationOnce(() => new Promise(() => {}));
    const compare = usage as unknown as {
      fetchComparison: (
        summaryVersion: number,
        params: typeof loadedSummary.params,
        summary: Promise<typeof loadedSummary | null>,
      ) => Promise<void>;
    };
    void compare.fetchComparison(
      loadedSummary.version,
      loadedSummary.params,
      Promise.resolve(loadedSummary),
    );
    await Promise.resolve();
    const comparisonSignal = vi.mocked(UsageService.getApiV1UsageComparison).mock.calls[0]?.[1]
      ?.signal;
    expect(comparisonSignal).toBeDefined();
    expect(comparisonSignal?.aborted).toBe(false);

    usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(() => new Promise(() => {}));
    void usage.fetchSummary({ loadComparison: false });
    await Promise.resolve();

    expect(comparisonSignal?.aborted).toBe(true);
  });

  it("refreshes comparison when summary is refreshed directly", async () => {
    const { usage } = await loadStore();

    await usage.fetchSummary();
    await vi.waitFor(() => expect(usage.summary?.comparison).toEqual(usageComparison()));

    expect(usageServiceMocks.getApiV1UsageComparison).toHaveBeenCalledTimes(1);
    expect(usageServiceMocks.getApiV1UsagePairwiseComparison).toHaveBeenCalledTimes(1);
    expect(usageServiceMocks.getApiV1UsageTopSessions).not.toHaveBeenCalled();
    expect(usage.summary?.comparison).toEqual({
      priorFrom: "2023-12-01",
      priorTo: "2023-12-31",
      priorTotalCost: testMoney(1),
      deltaPct: 0.5,
    });
    expect(usage.pairwiseComparison).toEqual(usagePairwiseComparison());
  });

  it("clears stale pairwise data and ignores late selector responses", async () => {
    const { usage } = await loadStore();

    await usage.fetchAll();

    let resolveFirst: ((value: ServiceUsagePairwiseComparisonResponse) => void) | undefined;
    let resolveSecond: ((value: ServiceUsagePairwiseComparisonResponse) => void) | undefined;
    usageServiceMocks.getApiV1UsagePairwiseComparison
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirst = resolve;
          }),
      )
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveSecond = resolve;
          }),
      );

    usage.setPairwiseSide("left", { dimension: "project" });
    await Promise.resolve();
    expect(usage.pairwiseComparison).toBeNull();
    expect(usage.loading.pairwise).toBe(true);

    usage.setPairwiseSide("right", {
      dimension: "project",
      value: "pl1:sha256:alpha",
    });
    await Promise.resolve();

    resolveFirst?.({
      ...usagePairwiseComparison(),
      left: {
        ...usagePairwiseComparison().left,
        dimension: "project",
        value: "pl1:sha256:alpha",
        totalCost: testMoney(99),
      },
    });
    await Promise.resolve();
    expect(usage.pairwiseComparison).toBeNull();

    const latest = {
      ...usagePairwiseComparison(),
      left: {
        ...usagePairwiseComparison().left,
        dimension: "project",
        value: "pl1:sha256:alpha",
        totalCost: testMoney(3),
      },
      right: {
        ...usagePairwiseComparison().right,
        dimension: "project",
        value: "pl1:sha256:alpha",
      },
      deltas: {
        ...usagePairwiseComparison().deltas,
        totalCostDelta: testMoney(2),
        totalCostDeltaRatio: 2,
      },
    };
    resolveSecond?.(latest);
    await vi.waitFor(() => {
      expect(usage.pairwiseComparison).toEqual(latest);
    });
    expect(usage.pairwiseSelection).toEqual({
      left: { dimension: "project", value: "pl1:sha256:alpha" },
      right: { dimension: "project", value: "pl1:sha256:alpha" },
    });
    expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.calls[1]?.[0]).toEqual(
      expect.objectContaining({
        left_dimension: "project",
      }),
    );
    expect(usageServiceMocks.getApiV1UsagePairwiseComparison.mock.calls[2]?.[0]).toEqual(
      expect.objectContaining({
        left_dimension: "project",
        right_dimension: "project",
        right_value: "pl1:sha256:alpha",
      }),
    );
  });

  it("aborts stale summary requests when a newer fetch starts", async () => {
    usageServiceMocks.getApiV1UsageSummary
      .mockImplementationOnce(() => new Promise(() => {}))
      .mockResolvedValueOnce({
        from: "2024-01-01",
        to: "2024-01-31",
        totals: {
          inputTokens: 0,
          outputTokens: 0,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
          totalCost: testMoney(0),
        },
        daily: [],
        projectTotals: [],
        modelTotals: [],
        agentTotals: [],
        sessionCounts: {
          total: 0,
          byProject: {},
          byAgent: {},
        },
        cacheStats: {
          cacheReadTokens: 0,
          cacheCreationTokens: 0,
          uncachedInputTokens: 0,
          outputTokens: 0,
          hitRate: 0,
          savingsVsUncached: testMoney(0),
        },
      });

    const { usage } = await loadStore();

    void usage.fetchSummary();
    await Promise.resolve();
    void usage.fetchSummary();
    await Promise.resolve();

    expect(vi.mocked(UsageService.getApiV1UsageSummary).mock.calls[0]?.[1]?.signal).toBeDefined();
    expect(vi.mocked(UsageService.getApiV1UsageSummary).mock.calls[0]?.[1]?.signal?.aborted).toBe(
      true,
    );
  });
});

describe("UsageStore rolling default date range", () => {
  beforeEach(() => {
    installStorage();
    localStorage.removeItem("usage-toggles");
    localStorage.removeItem("usage-filters");
    vi.clearAllMocks();
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-04-25T12:00:00"));
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("constructor produces isPinned=false and windowDays=30 with rolling defaults", async () => {
    const { usage } = await loadStore();
    expect(usage.isPinned).toBe(false);
    expect(usage.windowDays).toBe(30);
    expect(usage.from).toBe("2026-03-27");
    expect(usage.to).toBe("2026-04-25");
  });

  it("fetchAll re-derives from/to against the current clock while unpinned", async () => {
    const { usage } = await loadStore();

    expect(usage.from).toBe("2026-03-27");
    expect(usage.to).toBe("2026-04-25");

    vi.setSystemTime(new Date("2026-04-26T12:00:00"));
    await usage.fetchAll();

    expect(usage.from).toBe("2026-03-28");
    expect(usage.to).toBe("2026-04-26");
  });

  it("setDateRange pins and subsequent fetchAll does not roll", async () => {
    const { usage } = await loadStore();
    usage.setDateRange("2026-01-01", "2026-01-15");
    expect(usage.isPinned).toBe(true);
    expect(usage.from).toBe("2026-01-01");
    expect(usage.to).toBe("2026-01-15");

    vi.setSystemTime(new Date("2026-04-26T12:00:00"));
    await usage.fetchAll();

    expect(usage.isPinned).toBe(true);
    expect(usage.from).toBe("2026-01-01");
    expect(usage.to).toBe("2026-01-15");
  });

  it("setRollingWindow sets windowDays, clears the pin, and re-derives dates", async () => {
    const { usage } = await loadStore();
    usage.setDateRange("2026-01-01", "2026-01-15");
    expect(usage.isPinned).toBe(true);

    usage.setRollingWindow(7);

    expect(usage.isPinned).toBe(false);
    expect(usage.windowDays).toBe(7);
    expect(usage.from).toBe("2026-04-19");
    expect(usage.to).toBe("2026-04-25");
  });

  it("after setRollingWindow, fetchAll keeps rolling", async () => {
    const { usage } = await loadStore();
    usage.setRollingWindow(7);
    expect(usage.from).toBe("2026-04-19");

    vi.setSystemTime(new Date("2026-04-26T12:00:00"));
    await usage.fetchAll();

    expect(usage.from).toBe("2026-04-20");
    expect(usage.to).toBe("2026-04-26");
  });
});

describe("UsageStore time-series range selection", () => {
  beforeEach(() => {
    installStorage();
    vi.clearAllMocks();
  });

  it("applies the brushed-range comparison", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = { ...usageSummary(15), comparison: usageComparison() };
    const rangeResponse = Promise.withResolvers<UsageSummaryResponse>();
    usageServiceMocks.getApiV1UsageSummary.mockReturnValueOnce(rangeResponse.promise);

    usage.setTimeRange("2026-06-07", "2026-06-10");

    rangeResponse.resolve(usageSummary(3));
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usage.summary?.comparison).toEqual(usageComparison());
  });

  it("filters Usage requests without replacing the parent chart window", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    const context = usageSummary(15);
    usage.summary = context;

    usage.setTimeRange("2026-06-07", "2026-06-10");

    expect(usage.from).toBe("2026-06-04");
    expect(usage.to).toBe("2026-06-18");
    expect(usage.timeSeriesSummary).toEqual(context);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ from: "2026-06-07", to: "2026-06-10" }),
    );
  });

  it("refreshes the parent chart context while keeping an active selection", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    const originalParent = usageSummary(15);
    const initialSelection = usageSummary(4);
    const refreshedSelection = usageSummary(6);
    const refreshedParent = usageSummary(21);
    originalParent.from = "2026-06-04";
    originalParent.to = "2026-06-18";
    initialSelection.from = "2026-06-07";
    initialSelection.to = "2026-06-10";
    refreshedSelection.from = "2026-06-07";
    refreshedSelection.to = "2026-06-10";
    refreshedParent.from = "2026-06-04";
    refreshedParent.to = "2026-06-18";
    usage.summary = originalParent;
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValueOnce(initialSelection);

    usage.setTimeRange("2026-06-07", "2026-06-10");
    await vi.waitFor(() => {
      expect(usage.summary).toMatchObject(initialSelection);
    });
    vi.clearAllMocks();
    usageServiceMocks.getApiV1UsageSummary.mockImplementation(async (params) => {
      if (params.from === "2026-06-04" && params.to === "2026-06-18") {
        return refreshedParent;
      }
      return refreshedSelection;
    });

    await usage.fetchAll({ preserveTimeRange: true });

    expect(usage.selectedTimeRange).toEqual({ from: "2026-06-07", to: "2026-06-10" });
    expect(usage.summary).toMatchObject(refreshedSelection);
    expect(usage.timeSeriesSummary).toEqual(refreshedParent);
    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledTimes(2);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[0]?.[0]).toEqual(
      expect.objectContaining({ from: "2026-06-07", to: "2026-06-10" }),
    );
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[1]?.[0]).toEqual(
      expect.objectContaining({ from: "2026-06-04", to: "2026-06-18" }),
    );

    usage.clearTimeRange();
    expect(usage.summary).toEqual(refreshedParent);
  });

  it("ignores a zero-width chart selection", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);
    vi.clearAllMocks();

    usage.setTimeRange("2026-06-07", "2026-06-07");

    expect(usage.selectedTimeRange).toBeNull();
    expect(usageServiceMocks.getApiV1UsageSummary).not.toHaveBeenCalled();
  });

  it("does not refetch an unchanged chart selection", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);
    usage.setTimeRange("2026-06-07", "2026-06-10");
    vi.clearAllMocks();

    usage.setTimeRange("2026-06-07", "2026-06-10");

    expect(usageServiceMocks.getApiV1UsageSummary).not.toHaveBeenCalled();
  });

  it.each([false, true])(
    "shows locally aggregated daily data before the range request finishes, project selected=%s",
    async (selected) => {
      const { usage } = await loadStore();
      usage.applyDateRange("2026-06-04", "2026-06-18");
      const context = usageSummary(6);
      context.daily = [
        {
          date: "2026-06-07",
          inputTokens: 10,
          outputTokens: 1,
          cacheCreationTokens: 2,
          cacheReadTokens: 3,
          totalCost: testMoney(1),
          modelsUsed: ["model-a"],
          projectBreakdowns: [
            {
              project_key: "pl1:sha256:alpha",
              project: "alpha",
              inputTokens: 10,
              outputTokens: 1,
              cacheCreationTokens: 2,
              cacheReadTokens: 3,
              cost: testMoney(1),
            },
          ],
          modelBreakdowns: [],
          agentBreakdowns: [],
          machineBreakdowns: [],
          branchBreakdowns: [],
        },
        {
          date: "2026-06-08",
          inputTokens: 20,
          outputTokens: 2,
          cacheCreationTokens: 4,
          cacheReadTokens: 6,
          totalCost: testMoney(2),
          modelsUsed: ["model-a"],
          projectBreakdowns: [
            {
              project_key: "pl1:sha256:alpha",
              project: "alpha",
              inputTokens: 20,
              outputTokens: 2,
              cacheCreationTokens: 4,
              cacheReadTokens: 6,
              cost: testMoney(2),
            },
          ],
          modelBreakdowns: [],
          agentBreakdowns: [],
          machineBreakdowns: [],
          branchBreakdowns: [],
        },
        {
          date: "2026-06-09",
          inputTokens: 30,
          outputTokens: 3,
          cacheCreationTokens: 6,
          cacheReadTokens: 9,
          totalCost: testMoney(3),
          modelsUsed: ["model-b"],
          projectBreakdowns: [
            {
              project_key: "pl1:sha256:beta",
              project: "beta",
              inputTokens: 30,
              outputTokens: 3,
              cacheCreationTokens: 6,
              cacheReadTokens: 9,
              cost: testMoney(3),
            },
          ],
          modelBreakdowns: [],
          agentBreakdowns: [],
          machineBreakdowns: [],
          branchBreakdowns: [],
        },
      ];
      usage.summary = context;
      if (selected) {
        usage.toggles.attribution.groupBy = "project";
        usage.selectedProjectKey = "pl1:sha256:beta";
        usage.attributionSummary = context;
        usage.referenceSummary = context;
      }

      usage.setTimeRange("2026-06-08", "2026-06-09");

      if (selected)
        expect(usage.attributionSummary?.projectTotals.map((total) => total.project)).toEqual([
          "beta",
          "alpha",
        ]);
      expect(usage.timeSeriesSummary).toEqual(context);
      expect(usage.summary).toMatchObject({
        from: "2026-06-08",
        to: "2026-06-09",
        totals: {
          inputTokens: 50,
          outputTokens: 5,
          cacheCreationTokens: 10,
          cacheReadTokens: 15,
          totalCost: testMoney(5),
        },
        projectTotals: [
          expect.objectContaining({
            project_key: "pl1:sha256:beta",
            cost: testMoney(3),
          }),
          expect.objectContaining({
            project_key: "pl1:sha256:alpha",
            cost: testMoney(2),
          }),
        ],
      });
      expect(usage.summary?.daily.map((day) => day.date)).toEqual(["2026-06-08", "2026-06-09"]);
      if (selected) {
        usage.clearTimeRange(false);
        expect(usage.attributionSummary).toEqual(context);
      }
      usage.cancelInFlightReads();
    },
  );

  it("keeps plan-only model rows when deriving a selected range", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    const context = usageSummary(15);
    context.modelTotals = [
      {
        model: "model-priced",
        inputTokens: 40,
        outputTokens: 4,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(4),
        planOnlySessions: 2,
      },
      {
        model: "model-plan-only",
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(0),
        planOnlySessions: 3,
      },
    ];
    context.daily = [
      {
        date: "2026-06-08",
        inputTokens: 10,
        outputTokens: 1,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        totalCost: testMoney(1),
        modelsUsed: ["model-priced"],
        projectBreakdowns: [],
        modelBreakdowns: [
          {
            modelName: "model-priced",
            inputTokens: 10,
            outputTokens: 1,
            cacheCreationTokens: 0,
            cacheReadTokens: 0,
            cost: testMoney(1),
          },
        ],
        agentBreakdowns: [],
        machineBreakdowns: [],
        branchBreakdowns: [],
      },
    ];
    usage.summary = context;

    usage.setTimeRange("2026-06-08", "2026-06-09");

    expect(usage.summary?.modelTotals).toEqual([
      {
        model: "model-priced",
        inputTokens: 10,
        outputTokens: 1,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(1),
        planOnlySessions: 2,
      },
      {
        model: "model-plan-only",
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(0),
        planOnlySessions: 3,
      },
    ]);
    usage.cancelInFlightReads();
  });

  it("recomputes branch totals for the selected days before the range request finishes", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    const branch = (name: string, cost: number) => ({
      project_key: "pl1:sha256:alpha",
      project: "alpha",
      branch: name,
      inputTokens: cost * 10,
      outputTokens: cost,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(cost),
    });
    const day = (date: string, branchBreakdowns: ReturnType<typeof branch>[]) => ({
      date,
      inputTokens: 0,
      outputTokens: 0,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalCost: testMoney(0),
      modelsUsed: [],
      projectBreakdowns: [],
      modelBreakdowns: [],
      agentBreakdowns: [],
      machineBreakdowns: [],
      branchBreakdowns,
    });
    const context = usageSummary(15);
    context.daily = [
      day("2026-06-07", [branch("main", 1)]),
      day("2026-06-08", [branch("dev", 4), branch("main", 2)]),
      day("2026-06-09", [branch("dev", 8)]),
    ];
    context.branchTotals = [branch("dev", 12), branch("main", 3)];
    usage.summary = context;

    usage.setTimeRange("2026-06-08", "2026-06-09");

    expect(usage.summary?.branchTotals).toEqual([branch("dev", 12), branch("main", 2)]);
    usage.cancelInFlightReads();
  });

  it("loads branch breakdowns for the chart window when Branch is chosen under a brush", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    const plainWindow = usageSummary(15);
    plainWindow.from = "2026-06-04";
    plainWindow.to = "2026-06-18";
    const richWindow = { ...usageSummaryWithBranch(), from: "2026-06-04", to: "2026-06-18" };
    const richRange = { ...usageSummaryWithBranch(), from: "2026-06-07", to: "2026-06-10" };
    usageServiceMocks.getApiV1UsageSummary.mockImplementation(async (params) => {
      if (!params.branch_breakdowns)
        return { ...usageSummary(4), from: params.from, to: params.to };
      return params.from === "2026-06-04" ? richWindow : richRange;
    });
    usage.summary = plainWindow;
    usage.setTimeRange("2026-06-07", "2026-06-10");
    await vi.waitFor(() => expect(usage.isTimeRangeSummaryProvisional).toBe(false));

    usage.setAttributionGroupBy("branch");

    await vi.waitFor(() => expect(usage.timeSeriesSummary).toEqual(richWindow));
    expect(usage.summary?.branchTotals).toEqual(richRange.branchTotals);
    expect(usage.selectedTimeRange).toEqual({ from: "2026-06-07", to: "2026-06-10" });
  });

  it("restores the parent summary when the selected-range request fails", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValueOnce(usageSummary(15));
    await usage.fetchAll();
    const context = usage.summary;
    usageServiceMocks.getApiV1UsageSummary.mockRejectedValueOnce(new Error("range request failed"));

    usage.setTimeRange("2026-06-07", "2026-06-10");

    await vi.waitFor(() => {
      expect(usage.errors.summary).toBe("range request failed");
    });
    expect(usage.selectedTimeRange).toBeNull();
    expect(usage.summary).toEqual(context);
    expect(usage.timeSeriesSummary).toEqual(context);
  });

  it("restores parent top sessions when a selected-range summary fails", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);
    usage.topSessions = [topSession("parent-before")];
    usageServiceMocks.getApiV1UsageSummary.mockRejectedValueOnce(new Error("range request failed"));
    usageServiceMocks.getApiV1UsageTopSessions
      .mockResolvedValueOnce([topSession("selected-range")])
      .mockResolvedValueOnce([topSession("parent-after")]);

    usage.setTimeRange("2026-06-07", "2026-06-10");

    await vi.waitFor(() => {
      expect(usageServiceMocks.getApiV1UsageTopSessions).toHaveBeenCalledTimes(2);
    });
    expect(usageServiceMocks.getApiV1UsageTopSessions.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ from: "2026-06-04", to: "2026-06-18" }),
    );
    expect(usage.topSessions).toEqual([topSession("parent-after")]);
  });

  it("clears selected-range top sessions when parent recovery fails", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);
    usage.topSessions = [topSession("parent-before")];
    usageServiceMocks.getApiV1UsageSummary.mockRejectedValueOnce(new Error("range request failed"));
    usageServiceMocks.getApiV1UsageTopSessions
      .mockResolvedValueOnce([topSession("selected-range")])
      .mockRejectedValueOnce(new Error("parent sessions failed"));

    usage.setTimeRange("2026-06-07", "2026-06-10");

    await vi.waitFor(() => {
      expect(usageServiceMocks.getApiV1UsageTopSessions).toHaveBeenCalledTimes(2);
    });
    expect(usage.selectedTimeRange).toBeNull();
    expect(usage.topSessions).toBeNull();
    expect(usage.errors.topSessions).toBe("parent sessions failed");
  });

  it("does not retain parent top sessions when a selected-range request fails", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);
    usage.topSessions = [topSession("parent")];
    usageServiceMocks.getApiV1UsageTopSessions.mockRejectedValueOnce(
      new Error("top sessions failed"),
    );

    usage.setTimeRange("2026-06-07", "2026-06-10");

    await vi.waitFor(() => {
      expect(usage.errors.topSessions).toBe("top sessions failed");
    });
    expect(usage.selectedTimeRange).toEqual({
      from: "2026-06-07",
      to: "2026-06-10",
    });
    expect(usage.topSessions).toBeNull();
  });

  it("clears an active brush before applying a non-date filter", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);
    usage.setTimeRange("2026-06-07", "2026-06-10");
    vi.clearAllMocks();

    usage.toggleModel("model-a");

    expect(usage.selectedTimeRange).toBeNull();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ from: "2026-06-04", to: "2026-06-18", exclude_model: "model-a" }),
    );
  });

  it("keeps a filter whose request is superseded by a refresh", async () => {
    let resolveFilterRequest: ((value: UsageSummaryResponse) => void) | undefined;
    usageServiceMocks.getApiV1UsageSummary
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFilterRequest = resolve;
          }),
      )
      .mockResolvedValue(usageSummary(15));
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);
    usage.selectedTimeRange = { from: "2026-06-07", to: "2026-06-10" };

    usage.toggleAgent("codex", { preserveTimeRange: true });
    await Promise.resolve();
    await usage.fetchAll({ preserveTimeRange: true });
    resolveFilterRequest?.(usageSummary(15));
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(usage.excludedAgents).toBe("codex");
  });

  it("rolls back a filter when its provisional-range request fails", async () => {
    let resolveInitialRange: ((value: UsageSummaryResponse) => void) | undefined;
    usageServiceMocks.getApiV1UsageSummary
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveInitialRange = resolve;
          }),
      )
      .mockRejectedValueOnce(new Error("filter request failed"))
      .mockResolvedValue(usageSummary(15));
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);

    usage.setTimeRange("2026-06-07", "2026-06-10");
    usage.toggleAgent("codex", { preserveTimeRange: true });

    await vi.waitFor(() => {
      expect(usage.excludedAgents).toBe("");
    });
    expect(usage.selectedTimeRange).toBeNull();
    const parentRequest = usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0];
    expect(parentRequest).toEqual(
      expect.objectContaining({
        from: "2026-06-04",
        to: "2026-06-18",
      }),
    );
    expect(parentRequest?.exclude_agent).toBeUndefined();
    resolveInitialRange?.(usageSummary(15));
  });

  it("clears the brush and refetches the parent window", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.summary = usageSummary(15);
    usage.setTimeRange("2026-06-07", "2026-06-10");
    vi.clearAllMocks();

    usage.clearTimeRange();

    expect(usage.selectedTimeRange).toBeNull();
    expect(usage.summary).toEqual(usage.timeSeriesSummary);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ from: "2026-06-04", to: "2026-06-18" }),
    );
  });
});

describe("UsageStore attribution focus", () => {
  beforeEach(() => {
    installStorage();
    vi.clearAllMocks();
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(usageSummary());
  });

  it.each(["focus", "exclude"])(
    "keeps raw model focus consistent after aliases arrive, then clears it on %s",
    async (action) => {
      const { usage } = await loadStore();
      usage.setAttributionGroupBy("model");
      usage.toggleSelection("model", "gpt-4o");
      await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
      expect(usage.isSelected("model", "gpt-4o")).toBe(true);
      usageServiceMocks.getApiV1UsageSummary.mockClear();

      // A server restart adds aliases while the same tab retains its focus.
      usageServiceMocks.getApiV1UsageSummary.mockResolvedValue({
        ...usageSummary(),
        modelTotals: [{ ...usageSummary().modelTotals[0]!, model: "group" }],
        model_aliases: { "gpt-4o": "group", "claude-sonnet": "group" },
      });
      await usage.fetchAll();
      expect(usage.selectedModel).toBe("gpt-4o");
      expect(usage.isSelected("model", "group")).toBe(true);
      expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[0]?.[0].model).toBe("gpt-4o");

      usageServiceMocks.getApiV1UsageSummary.mockClear();
      if (action === "focus") usage.toggleSelection("model", "group");
      else usage.toggleModel("group");
      await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
      expect(usage.hasSelection("model")).toBe(false);
      expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalled();
      for (const [params] of usageServiceMocks.getApiV1UsageSummary.mock.calls) {
        expect(params.model).toBeUndefined();
        expect(params.exclude_model).toBe(action === "focus" ? undefined : "group");
      }
    },
  );

  it.each([
    ["project", "picker"],
    ["model", "picker"],
    ["agent", "picker"],
    ["project", "Deselect all"],
    ["model", "Deselect all"],
  ] as const)("drops selected %s before %s exclusions reach the API", async (by, action) => {
    const { usage } = await loadStore();
    const id = by === "project" ? "pl1:sha256:alpha" : by === "model" ? "gpt-4o" : "claude";
    usage.toggleSelection(by, id);
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    if (by === "project") usage.setOpenProject(id);
    usageServiceMocks.getApiV1UsageSummary.mockClear();
    if (action === "Deselect all") {
      if (by === "project") usage.deselectAllProjectKeys([id]);
      else usage.deselectAllModels([id]);
    } else if (by === "project") usage.toggleProjectKey(id);
    else if (by === "model") usage.toggleModel(id);
    else usage.toggleAgent(id);
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usage.hasSelection(by)).toBe(false);
    expect(usage.zoomedProject).toBeNull();
    const include = by === "project" ? "project_key" : by;
    const exclude = by === "project" ? "exclude_project_key" : `exclude_${by}`;
    for (const [params] of usageServiceMocks.getApiV1UsageSummary.mock.calls) {
      expect(params[include]).toBeUndefined();
      expect(params[exclude]).toBe(id);
    }
    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalled();
    usage.cancelInFlightReads();
  });

  it.each([
    ["project", "pl1:sha256:alpha"],
    ["branch", "pl1:sha256:alpha\u001fmain"],
  ] as const)(
    "reports a failed summary after a %s selection change instead of keeping the old totals",
    async (by, id) => {
      const { usage } = await loadStore();
      await usage.fetchAll();
      expect(usage.errors.summary).toBeNull();
      usageServiceMocks.getApiV1UsageSummary.mockRejectedValueOnce(new Error("selection failed"));
      usage.toggleSelection(by, id);
      await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
      expect(usage.errors.summary).toBe("selection failed");
      usage.cancelInFlightReads();
    },
  );

  it("refetches the full window when a brush interrupts a selection refresh", async () => {
    const { usage } = await loadStore();
    usage.applyDateRange("2024-01-01", "2024-01-31");
    await usage.fetchAll();
    let release!: () => void;
    usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(
      () => new Promise((resolve) => (release = () => resolve(usageSummary(1)))),
    );
    usage.toggleSelection("project", "pl1:sha256:alpha");
    const selected = usageSummary(4);
    usageServiceMocks.getApiV1UsageSummary.mockImplementation(async (params) =>
      params.project_key && params.from === "2024-01-01" ? selected : usageSummary(2),
    );
    usage.setTimeRange("2024-01-08", "2024-01-14");
    release();
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(
      usageServiceMocks.getApiV1UsageSummary.mock.calls.map(([params]) => params),
    ).toContainEqual(
      expect.objectContaining({
        project_key: "pl1:sha256:alpha",
        from: "2024-01-01",
        to: "2024-01-31",
      }),
    );
    expect(usage.timeSeriesSummary).toEqual(selected);
    usage.cancelInFlightReads();
  });

  it("keeps model selection in memory while saving exclusions", async () => {
    localStorage.setItem("usage-filters", JSON.stringify({ selectedModel: "old-model" }));
    const { usage } = await loadStore();
    expect(usage.selectedModel).toBe("");
    usage.toggleSelection("model", "gpt-4o");
    usage.excludedModels = "hidden-model";
    await usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0].model).toBe("gpt-4o");
    expect(buildUsageUrlParams(usage)).toEqual({ exclude_model: "hidden-model" });
    expect(JSON.parse(localStorage.getItem("usage-filters")!)).toEqual(
      expect.objectContaining({ excludedModels: "hidden-model" }),
    );
    expect(JSON.parse(localStorage.getItem("usage-filters")!).selectedModel).toBeUndefined();
    usage.cancelInFlightReads();
    const restored = (await loadStore()).usage;
    expect(restored.selectedModel).toBe("");
    expect(restored.excludedModels).toBe("hidden-model");
    await restored.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0].model).toBeUndefined();
    restored.cancelInFlightReads();
  });

  it("highlights both header agents, removes one, then clears the sole selection", async () => {
    const { usage } = await loadStore();
    const { sessions } = await import("./sessions.svelte.js");
    sessions.filters.agent = "claude,codex";
    expect(usage.isSelected("agent", "claude")).toBe(true);
    expect(usage.isSelected("agent", "codex")).toBe(true);
    usage.toggleSelection("agent", "claude");
    await usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0].agent).toBe("codex");
    usage.toggleSelection("agent", "codex");
    await usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0].agent).toBeUndefined();
    expect(usage.hasSelection("agent")).toBe(false);
    usage.cancelInFlightReads();
  });

  it("clears only the displayed dimension and preserves the brush and exclusions", async () => {
    const { usage } = await loadStore();
    usage.toggles.attribution.groupBy = "model";
    usage.selectedProjectKey = "pl1:sha256:alpha";
    usage.selectedModel = "gpt-4o";
    usage.excludedModels = "hidden";
    usage.selectedTimeRange = { from: "2024-01-08", to: "2024-01-14" };
    usage.clearSelection("model");
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[0]?.[0]).toEqual(
      expect.objectContaining({
        project_key: "pl1:sha256:alpha",
        exclude_model: "hidden",
        from: "2024-01-08",
        to: "2024-01-14",
      }),
    );
    expect(usage.selectedModel).toBe("");
    usage.cancelInFlightReads();
  });

  it.each(["project", "agent"] as const)(
    "keeps every %s colored through brush and grouping changes",
    async (by) => {
      const { usage } = await loadStore();
      const { usageChartStyleMaps } = await import("../utils/usageChartStyles.js");
      const { sessions } = await import("./sessions.svelte.js");
      const full = usageSummary(12);
      full.projectTotals[0]!.cost = testMoney(8);
      full.projectTotals[1]!.cost = testMoney(4);
      full.agentTotals = [
        {
          agent: "claude",
          cost: testMoney(4),
          inputTokens: 0,
          outputTokens: 0,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
        },
        {
          agent: "codex",
          cost: testMoney(8),
          inputTokens: 0,
          outputTokens: 0,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
        },
      ];
      const brushed = structuredClone(full);
      brushed.projectTotals[0]!.cost = testMoney(1);
      brushed.agentTotals[0]!.cost = testMoney(1);
      usage.applyDateRange("2024-01-01", "2024-01-31");
      usage.toggles.attribution.groupBy = by;
      if (by === "agent") sessions.filters.agent = "claude";
      usageServiceMocks.getApiV1UsageSummary.mockImplementation(async (params) => {
        const response = structuredClone(params.from === "2024-01-08" ? brushed : full);
        if (params.project_key)
          response.projectTotals = response.projectTotals.filter(
            (entry) => entry.project_key === params.project_key,
          );
        if (params.agent)
          response.agentTotals = response.agentTotals.filter(
            (entry) => entry.agent === params.agent,
          );
        return response;
      });
      await usage.fetchAll();
      const colors = {
        agentsview: usageChartStyleMaps(usage.colorSummary, "agentsview")[by],
        matplotlib: usageChartStyleMaps(usage.colorSummary, "matplotlib")[by],
      };
      usage.setTimeRange("2024-01-08", "2024-01-14");
      await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
      if (by === "project") {
        usage.toggleSelection("project", "pl1:sha256:beta");
        await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
        usage.setAttributionGroupBy("model");
        await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
      }
      usage.setAttributionGroupBy(by);
      await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
      expect(usage.selectedTimeRange).toEqual({ from: "2024-01-08", to: "2024-01-14" });
      expect(
        by === "project"
          ? usage.attributionSummary?.projectTotals.length
          : usage.attributionSummary?.agentTotals.length,
      ).toBe(2);
      for (const palette of ["agentsview", "matplotlib"] as const) {
        const result = usageChartStyleMaps(usage.colorSummary, palette)[by];
        for (const [id, style] of colors[palette]) expect(result.get(id)).toEqual(style);
        expect(result.size).toBe(2);
        expect(new Set([...result.values()].map((style) => style.color)).size).toBe(2);
      }
      usage.cancelInFlightReads();
    },
  );

  it("restores full-window attribution offline after a successful selected brush followed by a failed brush", async () => {
    const { usage } = await loadStore();
    const full = usageSummary(12);
    full.projectTotals[0]!.cost = testMoney(8);
    full.projectTotals[1]!.cost = testMoney(4);
    const brushed = structuredClone(full);
    brushed.totals.totalCost = testMoney(3);
    brushed.projectTotals[0]!.cost = testMoney(1);
    brushed.projectTotals[1]!.cost = testMoney(2);
    usage.applyDateRange("2024-01-01", "2024-01-31");
    let offline = false;
    usageServiceMocks.getApiV1UsageSummary.mockImplementation(async (params) => {
      if (offline) throw new Error("range request failed");
      const response = structuredClone(params.from === "2024-01-08" ? brushed : full);
      if (params.project_key)
        response.projectTotals = response.projectTotals.filter(
          (entry) => entry.project_key === params.project_key,
        );
      return response;
    });
    await usage.fetchAll();
    usage.toggleSelection("project", "pl1:sha256:beta");
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    usage.setTimeRange("2024-01-08", "2024-01-14");
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usage.attributionSummary?.projectTotals).toEqual(brushed.projectTotals);
    usageServiceMocks.getApiV1UsageSummary.mockClear();
    offline = true;
    usage.setTimeRange("2024-01-15", "2024-01-21");
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usage.errors.summary).toBe("range request failed");
    expect(usage.selectedTimeRange).toBeNull();
    expect(usage.summary?.projectTotals).toEqual([full.projectTotals[1]]);
    expect(usage.attributionSummary?.projectTotals).toEqual(full.projectTotals);
    usage.cancelInFlightReads();
  });

  it.each([
    ["project", "pl1:sha256:alpha", "project_key"],
    ["model", "gpt-4o", "model"],
    ["agent", "codex", "agent"],
  ] as const)("keeps %s focus as an include when dates widen", async (by, id, param) => {
    const { usage } = await loadStore();
    usage.summary = usageSummary();
    usage.applyDateRange("2024-01-08", "2024-01-14");
    usage.excludedModels = "hidden-model";
    usageServiceMocks.getApiV1UsageSummary.mockImplementation(async (params) => {
      const response = usageSummary();
      if (params[param]) response.projectTotals = [response.projectTotals[0]!];
      return response;
    });
    usage.toggles.attribution.groupBy = by;
    usage.toggleSelection(by, id);
    if (by === "agent") await usage.fetchAll({ preserveTimeRange: true });
    await vi.waitFor(() => expect(usage.attributionSummary).not.toBeNull());
    expect(
      usageServiceMocks.getApiV1UsageSummary.mock.calls.map(([params]) => params),
    ).toContainEqual(
      expect.objectContaining({
        [param]: id,
        from: "2024-01-08",
        to: "2024-01-14",
        exclude_model: "hidden-model",
      }),
    );
    const unfocused = usageServiceMocks.getApiV1UsageSummary.mock.calls[1]![0];
    expect(unfocused[param]).toBeUndefined();
    expect(unfocused).toEqual(
      expect.objectContaining({
        from: "2024-01-08",
        to: "2024-01-14",
        exclude_model: "hidden-model",
      }),
    );
    expect(usage.summary?.projectTotals).toHaveLength(1);
    expect(usage.attributionSummary?.projectTotals).toHaveLength(2);
    usage.setTimeRange("2024-01-09", "2024-01-10");
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    usageServiceMocks.getApiV1UsageSummary.mockClear();
    await usage.fetchAll({ preserveTimeRange: true });
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[1]![0]).toEqual(
      expect.objectContaining({ [param]: id, from: "2024-01-08", to: "2024-01-14" }),
    );
    usage.applyDateRange("2024-01-01", "2024-02-29");
    usageServiceMocks.getApiV1UsageSummary.mockClear();
    await usage.fetchAll();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[0]![0]).toEqual(
      expect.objectContaining({ [param]: id, from: "2024-01-01", to: "2024-02-29" }),
    );
    expect(usage.isSelected(by, id)).toBe(true);
    expect(usage.zoomedProject).toBeNull();
    usageServiceMocks.getApiV1UsageSummary.mockClear();
    usage.toggles.attribution.groupBy = by;
    usage.toggleSelection(by, id);
    if (by === "agent") await usage.fetchAll({ preserveTimeRange: true });
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usageServiceMocks.getApiV1UsageSummary).toHaveBeenCalledOnce();
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0][param]).toBeUndefined();
    expect(usage.attributionSummary).toBeNull();
    usage.cancelInFlightReads();
  });

  it("combines project and model selection and clears both with Clear filters", async () => {
    const { usage } = await loadStore();
    usage.toggleSelection("project", "pl1:sha256:alpha");
    usage.toggleSelection("model", "gpt-4o");
    expect(usage.isSelected("project", "pl1:sha256:alpha")).toBe(true);
    expect(usage.isSelected("model", "gpt-4o")).toBe(true);
    usage.clearFilters();
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    expect(usageServiceMocks.getApiV1UsageSummary.mock.lastCall?.[0].model).toBeUndefined();
    usage.cancelInFlightReads();
  });
});

describe("UsageStore project zoom", () => {
  beforeEach(() => {
    installStorage();
    vi.clearAllMocks();
    usageServiceMocks.getUsageZoom.mockReset().mockResolvedValue([]);
    usageServiceMocks.getApiV1UsageTopSessions.mockReset().mockResolvedValue([]);
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(usageSummary());
  });

  const group = (cost: number): DbTopSessionEntry => ({
    ...topSession(""),
    groupKey: "job-a",
    groupLabel: "Digest",
    cost: testMoney(cost),
  });

  it("loads groups only after opening a project, scoped to that project", async () => {
    const { usage } = await loadStore();
    await usage.fetchAll();
    expect(usageServiceMocks.getUsageZoom).not.toHaveBeenCalled();
    usage.setOpenProject("pl1:sha256:alpha");
    expect(usageServiceMocks.getUsageZoom).toHaveBeenCalledTimes(1);
    expect(usageServiceMocks.getUsageZoom.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        project_key: "pl1:sha256:alpha",
        group_by: "group",
        limit: 100,
        sort: "cost",
      }),
    );
    await vi.waitFor(() => expect(usage.loading.zoom).toBe(false));
    expect(usage.excludedProjectKeys).toBe("");
    usage.toggleProjectKey("pl1:sha256:alpha");
    usage.backToProjects();
    expect(usage.zoomedProject).toBeNull();
    expect(usage.zoomRows).toBeNull();
    expect(usage.excludedProjectKeys).toBe("pl1:sha256:alpha");
  });

  it("keeps filters while pending and failed, and retries on another click", async () => {
    const { usage } = await loadStore();
    let reject!: (error: Error) => void;
    usage.excludedProjectKeys = "pl1:sha256:beta";
    usageServiceMocks.getUsageZoom.mockImplementationOnce(
      () =>
        new Promise((_, r) => {
          reject = r;
        }),
    );
    usage.setOpenProject("pl1:sha256:alpha");
    expect(usage.loading.zoom).toBe(true);
    expect(usage.excludedProjectKeys).toBe("pl1:sha256:beta");
    reject(new Error("zoom failed"));
    await vi.waitFor(() => expect(usage.errors.zoom).toBe("zoom failed"));
    expect(usage.excludedProjectKeys).toBe("pl1:sha256:beta");
    usageServiceMocks.getUsageZoom.mockResolvedValueOnce([group(9)]);
    usage.setOpenProject("pl1:sha256:alpha");
    await vi.waitFor(() => expect(usage.zoomRows).toEqual([group(9)]));
  });

  it("clears old range rows and refreshes zoom even when top sessions fail", async () => {
    const { usage } = await loadStore();
    usage.mergeKnownProjects(usageSummary().projectTotals, {});
    usageServiceMocks.getUsageZoom.mockResolvedValueOnce([group(1)]);
    usage.setOpenProject("pl1:sha256:alpha");
    await vi.waitFor(() => expect(usage.zoomRows).toEqual([group(1)]));
    let resolveZoom!: (rows: DbTopSessionEntry[]) => void;
    usageServiceMocks.getUsageZoom.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveZoom = resolve;
        }),
    );
    usageServiceMocks.getApiV1UsageTopSessions.mockRejectedValueOnce(new Error("top failed"));
    usage.applyDateRange("2026-10-01", "2026-10-08");
    const refreshed = usage.fetchAll();
    expect(usage.zoomRows).toBeNull();
    expect(usageServiceMocks.getUsageZoom.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({
        project_key: "pl1:sha256:alpha",
        from: "2026-10-01",
        to: "2026-10-08",
      }),
    );
    resolveZoom([group(9)]);
    await refreshed;
    expect(usage.zoomRows).toEqual([group(9)]);
    expect(usage.excludedProjectKeys).toBe("");
    const emptySummary = usageSummary();
    emptySummary.projectTotals = [];
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(emptySummary);
    usageServiceMocks.getUsageZoom.mockResolvedValue([]);
    await usage.fetchAll({ preserveTimeRange: true });
    expect(usage.zoomedProject).toEqual({ key: "pl1:sha256:alpha", label: "alpha" });
    expect(usage.zoomRows).toEqual([]);
  });

  it.each(["a metric change", "a same-range refresh", "a cancelled read"])(
    "keeps zoom rows through a failed refetch after %s",
    async (event) => {
      const { usage } = await loadStore();
      usageServiceMocks.getUsageZoom.mockResolvedValueOnce([group(1)]);
      usage.setOpenProject("pl1:sha256:alpha");
      await vi.waitFor(() => expect(usage.zoomRows).toEqual([group(1)]));
      await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
      let reject!: (error: Error) => void;
      usageServiceMocks.getUsageZoom.mockImplementationOnce(
        () =>
          new Promise((_, r) => {
            reject = r;
          }),
      );
      const refreshed =
        event === "a metric change"
          ? Promise.resolve(usage.setMode("token"))
          : usage.fetchAll({ preserveTimeRange: true });
      expect(usageServiceMocks.getUsageZoom).toHaveBeenCalledTimes(2);
      expect(usage.zoomRows).toEqual([group(1)]);
      expect(usage.loading.zoom).toBe(false);
      if (event === "a cancelled read") {
        usage.cancelInFlightReads();
        expect(usageServiceMocks.getUsageZoom.mock.lastCall?.[1]?.signal?.aborted).toBe(true);
      }
      reject(new Error("zoom failed"));
      await refreshed;
      await vi.waitFor(() => expect(usage.querying.zoom).toBe(false));
      expect(usage.zoomRows).toEqual([group(1)]);
      // A failed refetch keeps the rows and reports the failure; a cancelled
      // read reports nothing.
      expect(usage.errors.zoom).toBe(event === "a cancelled read" ? null : "zoom failed");
      usage.cancelInFlightReads();
    },
  );

  it.each(["a metric change", "a token-type change"])(
    "drops a zoom list cut at the limit after %s, and reports a failed refetch",
    async (event) => {
      const { usage } = await loadStore();
      if (event === "a token-type change") usage.setMode("token");
      const cut = [group(1), { ...topSession(""), cost: testMoney(5) }];
      usageServiceMocks.getUsageZoom.mockResolvedValueOnce(cut);
      usage.setOpenProject("pl1:sha256:alpha");
      await vi.waitFor(() => expect(usage.zoomRows).toEqual(cut));
      await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
      usageServiceMocks.getUsageZoom.mockRejectedValueOnce(new Error("zoom failed"));
      if (event === "a metric change") usage.setMode("token");
      else usage.setSelectedTokenTypes(["output"]);
      expect(usage.zoomRows).toBeNull();
      expect(usage.loading.zoom).toBe(true);
      await vi.waitFor(() => expect(usage.errors.zoom).toBe("zoom failed"));
      expect(usage.zoomRows).toBeNull();
    },
  );

  it("drops zoom rows when Recently active toggles, but keeps them when only its cutoff moves", async () => {
    const { usage } = await loadStore();
    const { sessions } = await import("./sessions.svelte.js");
    const now = vi.spyOn(Date, "now").mockReturnValue(Date.parse("2026-10-08T12:00:00Z"));
    usageServiceMocks.getUsageZoom.mockResolvedValueOnce([group(1)]);
    usage.setOpenProject("pl1:sha256:alpha");
    await vi.waitFor(() => expect(usage.zoomRows).toEqual([group(1)]));

    sessions.filters.recentlyActive = true;
    usageServiceMocks.getUsageZoom.mockRejectedValueOnce(new Error("zoom failed"));
    await usage.fetchAll({ preserveTimeRange: true });
    expect(usage.zoomRows).toBeNull();
    expect(usage.errors.zoom).toBe("zoom failed");

    usageServiceMocks.getUsageZoom.mockResolvedValueOnce([group(2)]);
    await usage.fetchAll({ preserveTimeRange: true });
    expect(usage.zoomRows).toEqual([group(2)]);

    now.mockReturnValue(Date.parse("2026-10-08T12:05:00Z"));
    usageServiceMocks.getUsageZoom.mockRejectedValueOnce(new Error("zoom failed"));
    await usage.fetchAll({ preserveTimeRange: true });
    expect(usageServiceMocks.getUsageZoom.mock.lastCall?.[0]).toEqual(
      expect.objectContaining({ active_since: "2026-10-07T12:05:00.000Z" }),
    );
    expect(usage.zoomRows).toEqual([group(2)]);
    expect(usage.errors.zoom).toBe("zoom failed");
    now.mockRestore();
  });

  it.each(["returning to projects", "metric and token selection changes"])(
    "drops stale zoom results after %s",
    async (event) => {
      const { usage } = await loadStore();
      const pending: Array<(rows: DbTopSessionEntry[]) => void> = [];
      usageServiceMocks.getUsageZoom.mockImplementation(
        () => new Promise((resolve) => pending.push(resolve)),
      );
      usage.setOpenProject("pl1:sha256:alpha");
      if (event === "returning to projects") {
        usage.backToProjects();
        expect(usage.loading.zoom).toBe(false);
        pending[0]!([group(1)]);
        await Promise.resolve();
        expect(usage.zoomRows).toBeNull();
        expect(usage.zoomedProject).toBeNull();
        return;
      }
      const firstSignal = usageServiceMocks.getUsageZoom.mock.lastCall?.[1].signal as AbortSignal;
      usage.setMode("token");
      const secondSignal = usageServiceMocks.getUsageZoom.mock.lastCall?.[1].signal as AbortSignal;
      usage.setSelectedTokenTypes(["output"]);
      expect(usageServiceMocks.getUsageZoom).toHaveBeenCalledTimes(3);
      expect(firstSignal.aborted).toBe(true);
      expect(secondSignal.aborted).toBe(true);
      expect(usage.zoomRows).toBeNull();
      expect(usageServiceMocks.getUsageZoom.mock.lastCall?.[0]).toEqual(
        expect.objectContaining({
          project_key: "pl1:sha256:alpha",
          sort: "tokens",
          token_types: "output",
        }),
      );
      pending[2]!([group(9)]);
      await vi.waitFor(() => expect(usage.loading.zoom).toBe(false));
      pending[0]!([group(1)]);
      pending[1]!([group(2)]);
      await Promise.resolve();
      expect(usage.zoomRows).toEqual([group(9)]);
    },
  );
});

describe("invalid machine refetches", () => {
  beforeEach(() => {
    installStorage();
    vi.clearAllMocks();
    usageServiceMocks.getApiV1UsageSummary.mockReset().mockResolvedValue(usageSummary());
    usageServiceMocks.getApiV1UsageTopSessions.mockReset().mockResolvedValue([]);
  });
  it("clears cached usage scopes when the machine selector is rejected", async () => {
    const { usage } = await loadStore();
    const { sessions } = await import("./sessions.svelte.js");
    sessions.filters.machine = "host-a";
    await usage.fetchSummary({ loadComparison: false });
    expect(usage.summary).not.toBeNull();
    usage.setTimeRange("2024-01-10", "2024-01-20");
    await vi.waitFor(() => expect(usage.querying.summary).toBe(false));
    expect(usage.timeSeriesSummary).not.toBeNull();
    usage.attributionSummary = usage.summary;
    usage.referenceSummary = usage.summary;
    usage.topSessions = [topSession("old-session")];
    usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce((params) => {
      expect(params.machine).toBe("host-a");
      return Promise.reject(
        new apiRuntimeMocks.ApiError(400, "unknown machine", "invalid_machine_filter"),
      );
    });
    await usage.fetchSummary({ loadComparison: false });
    expect(usage.summary).toBeNull();
    expect(usage.attributionSummary).toBeNull();
    expect(usage.referenceSummary).toBeNull();
    expect(usage.timeSeriesSummary).toBeNull();
    expect(usage.topSessions).toBeNull();
    expect(usage.errors.summary).toBe("unknown machine");
  });
});

describe("catching up", () => {
  it("shows installed totals until the exact summary arrives", async () => {
    installStorage();
    vi.clearAllMocks();
    const exact = Promise.withResolvers<UsageSummaryResponse>();
    const provisional = { ...usageSummary(1), catchingUp: true };
    usageServiceMocks.getApiV1UsageSummary
      .mockReset()
      .mockResolvedValueOnce(provisional)
      .mockReturnValueOnce(exact.promise);
    const { usage } = await loadStore();
    const pending = usage.fetchSummary({ loadComparison: false });
    await vi.waitFor(() => expect(usage.catchingUp).toBe(true));
    expect(usage.summary).toEqual(provisional);
    expect(usage.loading.summary).toBe(false);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[0]?.[0].partial).toBe(true);
    expect(usageServiceMocks.getApiV1UsageSummary.mock.calls[1]?.[0].partial).toBe(false);
    const current = usageSummary(2);
    exact.resolve(current);
    await pending;
    expect(usage.summary).toEqual(current);
    expect(usage.catchingUp).toBe(false);
  });

  it("keeps the catch-up marker after refresh failure until another scope fails", async () => {
    installStorage();
    vi.clearAllMocks();
    usageServiceMocks.getApiV1UsageSummary
      .mockReset()
      .mockResolvedValueOnce({ ...usageSummary(1), catchingUp: true })
      .mockRejectedValueOnce(new Error("could not refresh"))
      .mockRejectedValueOnce(new Error("could not load filters"));
    const { usage } = await loadStore();
    await usage.fetchSummary({ loadComparison: false });
    expect(usage.summary?.catchingUp).toBe(true);
    expect(usage.catchingUp).toBe(true);
    expect(usage.errors.summary).toBe("could not refresh");
    await usage.fetchSummary({ loadComparison: false, params: { agent: "codex" } });
    expect(usage.catchingUp).toBe(false);
    expect(usage.errors.summary).toBe("could not load filters");
  });

  it("clears the catch-up marker when a machine filter is rejected", async () => {
    installStorage();
    vi.clearAllMocks();
    usageServiceMocks.getApiV1UsageSummary
      .mockReset()
      .mockResolvedValueOnce({ ...usageSummary(1), catchingUp: true })
      .mockRejectedValueOnce(
        new apiRuntimeMocks.ApiError(400, "unknown machine", "invalid_machine_filter"),
      );
    const { usage } = await loadStore();
    await usage.fetchSummary({ loadComparison: false });
    expect(usage.catchingUp).toBe(false);
    expect(usage.errors.summary).toBe("unknown machine");
    expect(usage.summary).toBeNull();
  });

  it.each([
    ["context", 1],
    ["attribution", 2],
    ["reference", 3],
  ] as const)(
    "refreshes provisional %s when the primary summary is exact",
    async (_name, staleIndex) => {
      installStorage();
      vi.clearAllMocks();
      const { usage } = await loadStore();
      usage.applyDateRange("2026-06-04", "2026-06-18");
      usage.selectedTimeRange = { from: "2026-06-07", to: "2026-06-10" };
      usage.selectedProjectKey = "pl1:sha256:alpha";
      const first = [usageSummary(3), usageSummary(12), usageSummary(13), usageSummary(14)];
      first[staleIndex] = { ...first[staleIndex]!, catchingUp: true };
      const exact = Array.from({ length: 4 }, () => Promise.withResolvers<UsageSummaryResponse>());
      const mock = usageServiceMocks.getApiV1UsageSummary.mockReset();
      for (const response of first) mock.mockResolvedValueOnce(response);
      for (const response of exact) mock.mockReturnValueOnce(response.promise);
      const pending = usage.fetchSummary({
        loadComparison: false,
        params: usage.selectedTimeRange,
        contextParams: { from: usage.from, to: usage.to },
      });
      await vi.waitFor(() => expect(usage.catchingUp).toBe(true));
      expect(usage.summary).toEqual(first[0]);
      expect(usage.timeSeriesSummary?.catchingUp).not.toBe(true);
      exact.forEach((response, index) => response.resolve(usageSummary(20 + index)));
      await pending;
      expect(usage.timeSeriesSummary).toEqual(usageSummary(21));
      expect(usage.attributionSummary).toEqual(usageSummary(22));
      expect(usage.referenceSummary).toEqual(usageSummary(23));
      expect(usage.catchingUp).toBe(false);
    },
  );

  it("retains same-scope panels and replaces prior-scope panels during catch-up", async () => {
    installStorage();
    vi.clearAllMocks();
    const { usage } = await loadStore();
    usage.applyDateRange("2026-06-04", "2026-06-18");
    usage.selectedTimeRange = { from: "2026-06-07", to: "2026-06-10" };
    usage.selectedProjectKey = "pl1:sha256:alpha";
    const params = usage.selectedTimeRange;
    const parent = usageSummary(15);
    const contextParams = { from: usage.from, to: usage.to };
    usageServiceMocks.getApiV1UsageSummary.mockReset().mockResolvedValue(parent);
    await usage.fetchSummary({ loadComparison: false, params, contextParams });
    const sameScopeExact = Promise.withResolvers<UsageSummaryResponse>();
    usageServiceMocks.getApiV1UsageSummary
      .mockReset()
      .mockImplementation((p) =>
        p.partial
          ? Promise.resolve({ ...usageSummary(4), catchingUp: true })
          : sameScopeExact.promise,
      );
    const sameScopePending = usage.fetchSummary({ loadComparison: false, params, contextParams });
    await vi.waitFor(() => expect(usage.catchingUp).toBe(true));
    expect(usage.timeSeriesSummary).toEqual(parent);
    expect(usage.attributionSummary).toEqual(parent);
    expect(usage.referenceSummary).toEqual(parent);
    sameScopeExact.resolve(parent);
    await sameScopePending;
    const exact = Promise.withResolvers<UsageSummaryResponse>();
    const provisional = { ...usageSummary(5), catchingUp: true };
    usageServiceMocks.getApiV1UsageSummary
      .mockReset()
      .mockImplementation((p) => (p.partial ? Promise.resolve(provisional) : exact.promise));
    const pending = usage.fetchSummary({
      loadComparison: false,
      params: { agent: "codex" },
      contextParams,
    });
    await vi.waitFor(() => expect(usage.summary).toEqual(provisional));
    expect(usage.attributionSummary).toBeNull();
    expect(usage.referenceSummary).toBeNull();
    expect(usage.timeSeriesSummary).toEqual(provisional);
    expect(usage.colorSummary).toEqual(provisional);
    exact.resolve(usageSummary(6));
    await pending;
  });
});
