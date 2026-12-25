// @vitest-environment jsdom
import { reportErrorShown } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({
  reportErrorShown: vi.fn(),
  reportTelemetry: vi.fn(),
}));
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { sessions } from "../../stores/sessions.svelte.js";
import { usage } from "../../stores/usage.svelte.js";
import { formatCount } from "../../utils/format.js";
import { testMoney } from "../../test/money.js";
import type { UsageSummaryResponse } from "../../api/generated/index";
import UsageSummaryCards from "./UsageSummaryCards.svelte";

let component: ReturnType<typeof mount> | undefined;

function summary(): UsageSummaryResponse {
  return {
    from: "2026-07-01",
    to: "2026-07-01",
    projects: {},
    totals: {
      inputTokens: 100,
      cacheCreationTokens: 40,
      cacheReadTokens: 800,
      outputTokens: 25,
      totalCost: testMoney(1),
      cacheSavings: testMoney(0),
    },
    daily: [
      {
        date: "2026-07-01",
        inputTokens: 100,
        cacheCreationTokens: 40,
        cacheReadTokens: 800,
        outputTokens: 25,
        totalCost: testMoney(1),
        modelsUsed: ["model"],
        modelBreakdowns: [],
        projectBreakdowns: [],
        agentBreakdowns: [],
        machineBreakdowns: [],
        branchBreakdowns: [],
      },
    ],
    projectTotals: [],
    modelTotals: [],
    agentTotals: [],
    branchTotals: [],
    sessionCounts: {
      total: 1,
      byProject: { demo: 1 },
      byAgent: { codex: 1 },
    },
    cacheStats: {
      cacheReadTokens: 800,
      cacheCreationTokens: 40,
      uncachedInputTokens: 100,
      outputTokens: 25,
      hitRate: 0.8,
      savingsVsUncached: testMoney(0),
    },
  };
}

function issueSummary(): UsageSummaryResponse {
  const s = summary();
  const totals = {
    inputTokens: 248_600_000,
    cacheCreationTokens: 1_400_000,
    cacheReadTokens: 7_650_000_000,
    outputTokens: 20_000_000,
  };
  s.totals = { ...s.totals, ...totals };
  s.daily = [{ ...s.daily[0]!, ...totals }];
  return s;
}

function cardLabels(): string[] {
  return Array.from(document.querySelectorAll<HTMLElement>(".card-label")).map(
    (label) => label.textContent?.trim() ?? "",
  );
}

function cardFor(label: string): HTMLElement | undefined {
  return (
    Array.from(document.querySelectorAll<HTMLElement>(".card-label")).find(
      (el) => el.textContent?.trim() === label,
    )?.parentElement ?? undefined
  );
}

function cardValue(label: string): string | undefined {
  return cardFor(label)?.querySelector(".card-value")?.textContent?.trim();
}

function cardSub(label: string): string | undefined {
  return cardFor(label)?.querySelector(".card-sub")?.textContent?.trim();
}

afterEach(() => {
  // Undo a reveal through the still-mocked list load, then the filters.
  usage.hideHiddenSessions();
  sessions.filters.includeOneShot = true;
  sessions.filters.includeAutomated = false;
  sessions.filters.automatedFilterSet = false;
  vi.restoreAllMocks();
  if (component) {
    unmount(component);
    component = undefined;
  }
  if (usage.selectedTimeRange !== null) {
    usage.clearTimeRange();
  }
  usage.cancelInFlightReads();
  usage.summary = null;
  usage.referenceSummary = null;
  usage.selectedProjectKey = "";
  usage.errors.summary = null;
  usage.hiddenCost = null;
  usage.mode = "cost";
  usage.setSelectedTokenTypes(["input", "cache_write", "cache_read", "output"]);
  document.body.innerHTML = "";
});

describe("UsageSummaryCards", () => {
  it.each([
    { current: 3, prior: 1, expected: "+200% vs prior" },
    { current: 3, prior: 0, expected: "+0% vs prior" },
    { current: 1, prior: 2, expected: "-50% vs prior" },
  ])(
    "compares $current dollars with $prior prior dollars",
    async ({ current, prior, expected }) => {
      const data = summary();
      data.totals.totalCost = testMoney(current);
      data.comparison = {
        priorFrom: "2026-06-30",
        priorTo: "2026-06-30",
        priorTotalCost: testMoney(prior),
        deltaPct: 0,
      };
      usage.summary = data;
      component = mount(UsageSummaryCards, { target: document.body });
      await tick();

      expect(cardSub("Total Cost")).toBe(expected);
    },
  );

  it("reports the analytics kind for a displayed summary failure", async () => {
    const { UsageService } = await import("../../api/generated/index.js");
    vi.mocked(reportErrorShown).mockClear();
    usage.summary = null;
    vi.spyOn(UsageService, "getApiV1UsageSummary").mockRejectedValueOnce(
      new Error("Summary failed"),
    );
    component = mount(UsageSummaryCards, { target: document.body });
    await usage.fetchSummary({ loadComparison: false });
    await tick();
    expect(document.querySelector('[role="alert"]')?.textContent).toContain("Summary failed");
    expect(cardValue("Total Input")).toBe("--");
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("analytics");
  });

  it("keeps saved values after an exact-refresh error", async () => {
    const saved = summary();
    saved.totals.inputTokens = 150;
    usage.summary = saved;
    usage.errors.summary = "could not refresh";
    vi.spyOn(usage, "catchingUp", "get").mockReturnValue(true);
    component = mount(UsageSummaryCards, { target: document.body });
    await tick();
    expect(cardValue("Total Input")).toBe("990");
    expect(cardValue("Uncached Input")).toBe("150");
    expect(document.body.textContent).toContain("Couldn't refresh totals");
  });

  it("shows hidden spend under Total Cost and swaps it for the counted line", async () => {
    usage.summary = summary();
    usage.hiddenCost = testMoney(158.86);
    vi.spyOn(sessions, "load").mockResolvedValue(undefined);
    component = mount(UsageSummaryCards, { target: document.body });
    await tick();

    const note = () => cardFor("Total Cost")?.querySelector(".card-note");
    expect(note()?.textContent?.trim()).toBe("+$158.86 hidden");
    note()?.querySelector("button")?.click();
    await tick();
    expect(note()?.textContent?.replace(/\s+/g, " ").trim()).toBe("incl. $158.86 hidden · Hide");
    note()?.querySelector("button")?.click();
    await tick();
    expect(note()?.textContent?.trim()).toBe("+$158.86 hidden");
  });

  it.each([
    { oneShot: true, automated: false, kind: "Automated" },
    { oneShot: false, automated: true, kind: "One-shot" },
    { oneShot: false, automated: false, kind: "Automated and one-shot" },
  ])("names only the hidden kinds in hover text ($kind)", async ({ oneShot, automated, kind }) => {
    vi.spyOn(sessions, "load").mockResolvedValue(undefined);
    sessions.filters.includeOneShot = oneShot;
    sessions.filters.includeAutomated = automated;
    usage.summary = summary();
    usage.hiddenCost = testMoney(5);
    component = mount(UsageSummaryCards, { target: document.body });
    await tick();

    const button = () => document.querySelector<HTMLButtonElement>(".card-note button");
    expect(button()?.title).toBe(
      `${kind} sessions hidden by the session filters. Click to count them.`,
    );
    button()?.click();
    await tick();
    // Hide names the kinds the click revealed.
    expect(button()?.title).toBe(`Hide ${kind.toLowerCase()} sessions again.`);
  });

  it("shows no hidden line when nothing hidden costs anything", async () => {
    usage.summary = summary();
    usage.hiddenCost = null;
    component = mount(UsageSummaryCards, { target: document.body });
    await tick();
    expect(document.querySelector(".card-note")).toBeNull();
  });

  it.each([
    { today: 8, cost: "$0.01", tokens: 1000 },
    { today: 2, cost: "$0.04", tokens: 3500 },
  ])("averages over elapsed days on Dec $today", async ({ today, cost, tokens }) => {
    vi.useFakeTimers();
    try {
      vi.setSystemTime(new Date(2026, 11, today, 12));
      const s = summary();
      s.from = "2026-12-01";
      s.to = "2026-12-07";
      s.totals.totalCost = testMoney(0.07);
      s.totals.outputTokens = 7000;
      s.daily = [
        { ...s.daily[0]!, date: "2026-12-01", outputTokens: 7000, totalCost: testMoney(0.07) },
      ];
      usage.summary = s;
      component = mount(UsageSummaryCards, { target: document.body });
      await tick();
      expect(cardValue("Daily Burn")).toBe(cost);
      usage.mode = "token";
      usage.setSelectedTokenTypes(["output"]);
      await tick();
      expect(cardValue("Daily Burn")).toBe(formatCount(tokens));
    } finally {
      vi.useRealTimers();
    }
  });

  it("uses the selected token types for aggregate token cards", async () => {
    usage.summary = summary();
    usage.mode = "token";
    usage.setSelectedTokenTypes(["output"]);

    component = mount(UsageSummaryCards, {
      target: document.body,
    });
    await tick();

    expect(document.querySelector(".featured .card-value")?.textContent?.trim()).toBe("25");
    const labels = Array.from(document.querySelectorAll<HTMLElement>(".card-label"));
    const dailyBurn = labels
      .find((label) => label.textContent?.trim() === "Daily Burn")
      ?.previousElementSibling?.textContent?.trim();
    const peakDay = labels
      .find((label) => label.textContent?.trim() === "Peak Day")
      ?.previousElementSibling?.textContent?.trim();
    expect(dailyBurn).toBe("25");
    expect(peakDay).toBe("25");
  });

  it.each(["a brushed range is active", "a selected project has no credits"])(
    "keeps the Copilot credits card while %s",
    async (situation) => {
      const parent = summary();
      parent.from = "2026-07-01";
      parent.to = "2026-07-03";
      parent.totals.copilotAICredits = 5;
      usage.summary = parent;
      if (situation !== "a brushed range is active") {
        usage.selectedProjectKey = "pl1:sha256:selected";
        usage.referenceSummary = parent;
      }
      component = mount(UsageSummaryCards, { target: document.body });
      await tick();
      const cardCount = document.querySelectorAll(".summary-cards .card").length;

      if (situation === "a brushed range is active") {
        usage.setTimeRange("2026-07-01", "2026-07-02");
        usage.cancelInFlightReads();
      } else usage.summary = summary();
      await tick();
      expect(document.querySelectorAll(".summary-cards .card")).toHaveLength(cardCount);
      expect(document.body.textContent).toContain("Copilot AI Credits");
    },
  );

  it.each([
    { case: "some models are unpriced", credits: 7, models: ["demo-preview", "demo-mini"] },
    {
      case: "only the selected project lacks rates",
      credits: 0,
      models: ["demo-preview"],
      selected: true,
    },
    { case: "the range's priced models are free", credits: 0, models: ["demo-preview"] },
    {
      case: "only the selected model lacks rates and the range has no credits",
      credits: 0,
      models: ["demo-preview"],
      selected: true,
      rangeCredits: 0,
    },
    { case: "every model is priced", credits: 7, models: undefined },
  ])(
    "notes partial Copilot credits when $case",
    async ({ credits, models, selected, rangeCredits = 5 }) => {
      const data = summary();
      data.totals.copilotAICredits = credits;
      data.totals.copilotUnpricedModels = models;
      if (selected) {
        const parent = summary();
        parent.totals.copilotAICredits = rangeCredits;
        usage.selectedProjectKey = "pl1:sha256:selected";
        usage.referenceSummary = parent;
      }
      usage.summary = data;
      component = mount(UsageSummaryCards, { target: document.body });
      await tick();

      expect(cardValue("Copilot AI Credits")).toBe(String(credits));
      expect(cardSub("Copilot AI Credits")).toBe(
        models ? `Partial: no rate for ${models.join(", ")} in the full date range` : undefined,
      );
    },
  );

  it.each(["a free project is selected", "the selected days lack the unpriced model"])(
    "keeps the range's partial credits note when %s",
    async (situation) => {
      const range = summary();
      range.to = "2026-07-03";
      range.totals.copilotUnpricedModels = ["demo-preview"];
      const selection = summary();
      selection.totals.copilotUnpricedModels = [];
      if (situation === "a free project is selected") {
        usage.referenceSummary = range;
        usage.selectedProjectKey = "pl1:sha256:free";
      } else {
        usage.summary = range;
        usage.setTimeRange("2026-07-01", "2026-07-02");
        usage.cancelInFlightReads();
      }
      usage.summary = selection;
      component = mount(UsageSummaryCards, { target: document.body });
      await tick();

      expect(cardValue("Copilot AI Credits")).toBe("0");
      expect(cardSub("Copilot AI Credits")).toBe(
        "Partial: no rate for demo-preview in the full date range",
      );
    },
  );

  it("names each unpriced model once when the selection and range share one", async () => {
    const range = summary();
    range.totals.copilotUnpricedModels = ["demo-preview", "demo-mini"];
    const selection = summary();
    selection.totals.copilotUnpricedModels = ["demo-mini"];
    usage.selectedProjectKey = "pl1:sha256:selected";
    usage.referenceSummary = range;
    usage.summary = selection;
    component = mount(UsageSummaryCards, { target: document.body });
    await tick();

    expect(cardSub("Copilot AI Credits")).toBe(
      "Partial: no rate for demo-preview, demo-mini in the full date range",
    );
  });

  it("labels uncached input and adds total input", async () => {
    usage.summary = issueSummary();

    component = mount(UsageSummaryCards, {
      target: document.body,
    });
    await tick();

    expect(cardLabels()).toEqual([
      "Total Cost",
      "Total Input",
      "Uncached Input",
      "Output Tokens",
      "Daily Burn",
      "Peak Day",
      "Cache Hit",
      "Projects",
      "Models",
      "Active Days",
    ]);
    expect(cardValue("Total Input")).toBe("7.9B");
    expect(cardValue("Uncached Input")).toBe("248.6M");
    expect(cardSub("Uncached Input")).toBe("+7.7B cached");

    unmount(component);
    component = undefined;
    const uncachedOnly = issueSummary();
    uncachedOnly.totals.cacheReadTokens = 0;
    usage.summary = uncachedOnly;
    component = mount(UsageSummaryCards, {
      target: document.body,
    });
    await tick();

    expect(cardValue("Uncached Input")).toBe("248.6M");
    expect(cardSub("Uncached Input")).toBeUndefined();
  });

  it("shows total and uncached input in token mode", async () => {
    usage.summary = issueSummary();
    usage.mode = "token";

    component = mount(UsageSummaryCards, {
      target: document.body,
    });
    await tick();

    expect(cardLabels().slice(0, 4)).toEqual([
      "Total Tokens",
      "Total Input",
      "Uncached Input",
      "Output Tokens",
    ]);
    expect(cardValue("Total Input")).toBe("7.9B");
    expect(cardValue("Uncached Input")).toBe("248.6M");

    usage.setSelectedTokenTypes(["input"]);
    await tick();
    expect(document.querySelector(".featured .card-label")?.textContent?.trim()).toBe(
      "Uncached Input",
    );

    usage.setSelectedTokenTypes(["input", "output"]);
    await tick();
    expect(document.querySelector(".featured .card-label")?.textContent?.trim()).toBe(
      "Selected Tokens",
    );

    usage.setSelectedTokenTypes(["output"]);
    await tick();
    expect(document.querySelector(".featured .card-value")?.textContent?.trim()).toBe("20.0M");
    expect(cardValue("Total Input")).toBe("7.9B");
  });

  it("recomputes total input for a brushed range", async () => {
    const parent = summary();
    parent.from = "2026-07-01";
    parent.to = "2026-07-02";
    const day = parent.daily[0]!;
    parent.daily = [
      {
        ...day,
        date: "2026-07-01",
        inputTokens: 100,
        cacheCreationTokens: 10,
        cacheReadTokens: 900,
      },
      { ...day, date: "2026-07-02", inputTokens: 50, cacheCreationTokens: 5, cacheReadTokens: 450 },
    ];
    parent.totals = {
      ...parent.totals,
      inputTokens: 150,
      cacheCreationTokens: 15,
      cacheReadTokens: 1350,
    };
    usage.summary = parent;

    component = mount(UsageSummaryCards, {
      target: document.body,
    });
    await tick();
    expect(cardValue("Total Input")).toBe("1.5K");

    usage.setTimeRange("2026-07-02", "2026-07-03");
    usage.cancelInFlightReads();
    await tick();

    expect(cardValue("Total Input")).toBe("505");
  });

  it("renders the total input card in the summary error state and retries the full refresh", async () => {
    const refresh = vi.spyOn(usage, "fetchAll").mockResolvedValue();
    usage.summary = issueSummary();
    usage.errors.summary = "boom";

    component = mount(UsageSummaryCards, {
      target: document.body,
    });
    await tick();

    expect(document.querySelectorAll(".summary-cards .card")).toHaveLength(10);
    // The kept summary may answer other filters or dates, so no totals show.
    expect(cardValue("Total Input")).toBe("--");
    const alert = document.querySelector('[role="alert"]')!;
    expect(alert.textContent).toContain("Failed to load");
    expect(alert.textContent).toContain("boom");
    // Retry keeps the brush and refetches its full-window context like any refresh.
    alert.querySelector<HTMLButtonElement>("button")!.click();
    expect(refresh).toHaveBeenCalledExactlyOnceWith({ preserveTimeRange: true });
    refresh.mockRestore();
  });

  it.each([
    { comparison: false, expected: "Excludes unpriced: my-model, other-model" },
    { comparison: true, expected: "+200% vs prior\nExcludes unpriced: my-model, other-model" },
  ])(
    "names unpriced models under Total Cost (comparison: $comparison)",
    async ({ comparison, expected }) => {
      const data = summary();
      data.unpricedModels = ["my-model", "other-model"];
      data.totals.totalCost = testMoney(3);
      if (comparison) {
        data.comparison = {
          priorFrom: "2026-06-30",
          priorTo: "2026-06-30",
          priorTotalCost: testMoney(1),
          deltaPct: 0,
        };
      }
      usage.summary = data;

      component = mount(UsageSummaryCards, { target: document.body });
      await tick();

      expect(cardSub("Total Cost")).toBe(expected);
      expect(cardFor("Total Cost")?.closest(".stat-card")?.classList).toContain("sub-two-lines");
    },
  );
});
