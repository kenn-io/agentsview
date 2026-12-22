import { reportErrorShown } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({ reportErrorShown: vi.fn() }));
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import UsagePairwiseComparisonPanel from "./UsagePairwiseComparisonPanel.svelte";
import { usage } from "../../stores/usage.svelte.js";
import type {
  ServiceUsagePairwiseComparisonResponse,
  UsageSummaryResponse,
} from "../../api/generated/index";
import { testMoney } from "../../test/money.js";

function usageSummary(): UsageSummaryResponse {
  return {
    from: "2024-01-01",
    to: "2024-01-31",
    projects: {},
    totals: {
      inputTokens: 400,
      outputTokens: 200,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalCost: testMoney(99.99),
      cacheSavings: testMoney(0),
    },
    daily: [],
    projectTotals: [
      {
        project_key: "pl1:sha256:alpha",
        project: "alpha",
        inputTokens: 200,
        outputTokens: 100,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(10),
      },
      {
        project_key: "pl1:sha256:beta",
        project: "beta",
        inputTokens: 100,
        outputTokens: 50,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(8),
      },
    ],
    modelTotals: [
      {
        model: "claude-sonnet-4-20250514",
        inputTokens: 200,
        outputTokens: 100,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(10),
      },
      {
        model: "gpt-4o",
        inputTokens: 100,
        outputTokens: 50,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(8),
      },
    ],
    agentTotals: [],
    branchTotals: [],
    sessionCounts: {
      total: 2,
      byProject: { alpha: 1, beta: 1 },
      byAgent: {},
    },
    cacheStats: {
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      uncachedInputTokens: 400,
      outputTokens: 200,
      hitRate: 0,
      savingsVsUncached: testMoney(0),
    },
  };
}

function pairwiseComparison(): ServiceUsagePairwiseComparisonResponse {
  return {
    left: {
      totalCost: testMoney(4),
      inputTokens: 200,
      outputTokens: 100,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalTokens: 300,
      sessionCount: 2,
      costPerSession: testMoney(2),
      tokensPerSession: 150,
    },
    right: {
      totalCost: testMoney(5.5),
      inputTokens: 100,
      outputTokens: 50,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalTokens: 150,
      sessionCount: 1,
      costPerSession: testMoney(5.5),
      tokensPerSession: 150,
    },
    deltas: {
      totalCostDelta: testMoney(1.5),
      totalCostDeltaRatio: 0.375,
      inputTokensDelta: -100,
      inputTokensDeltaRatio: -0.5,
      outputTokensDelta: -50,
      outputTokensDeltaRatio: -0.5,
      cacheCreationDelta: 0,
      cacheCreationDeltaRatio: null,
      cacheReadDelta: 0,
      cacheReadDeltaRatio: null,
      totalTokensDelta: -150,
      totalTokensDeltaRatio: -0.5,
      sessionCountDelta: -1,
      sessionCountDeltaRatio: -0.5,
      costPerSessionDelta: testMoney(3.5),
      costPerSessionRatio: 1.75,
      tokensPerSessionDelta: 0,
      tokensPerSessionRatio: 0,
    },
  };
}

describe("UsagePairwiseComparisonPanel", () => {
  beforeEach(() => {
    usage.summary = usageSummary();
    usage.pairwiseSelection = {
      left: { dimension: "model", value: "claude-sonnet-4-20250514" },
      right: { dimension: "project", value: "pl1:sha256:beta" },
    };
    usage.pairwiseComparison = pairwiseComparison();
    usage.loading.pairwise = false;
    usage.errors.pairwise = null;
  });

  afterEach(() => {
    usage.summary = null;
    usage.pairwiseComparison = null;
    usage.pairwiseSelection = {
      left: { dimension: "model", value: "" },
      right: { dimension: "model", value: "" },
    };
    usage.loading.pairwise = false;
    usage.errors.pairwise = null;
    usage.mode = "cost";
    usage.setSelectedTokenTypes(["input", "cache_write", "cache_read", "output"]);
    document.body.innerHTML = "";
    vi.restoreAllMocks();
  });

  it("reports the analytics kind for a visible comparison error", async () => {
    usage.errors.pairwise = "Comparison failed";
    const component = mount(UsagePairwiseComparisonPanel, { target: document.body });
    await tick();
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("analytics");
    unmount(component);
  });

  it.each(["first default", "comparison before totals", "remembered refresh"] as const)(
    "keeps pickers disabled until totals and the first default pair load, %s",
    async (scenario) => {
      if (scenario !== "remembered refresh") usage.summary = null;
      if (scenario === "first default") {
        usage.pairwiseSelection = {
          left: { dimension: "model", value: "" },
          right: { dimension: "model", value: "" },
        };
      }
      usage.loading.pairwise = scenario !== "comparison before totals";
      if (usage.loading.pairwise) usage.pairwiseComparison = null;
      const spy = vi.spyOn(usage, "setPairwiseSide");
      const component = mount(UsagePairwiseComparisonPanel, { target: document.body });
      await tick();
      const pickers = Array.from(
        document.querySelectorAll<HTMLButtonElement>(".pairwise-typeahead button"),
      );
      expect(pickers).toHaveLength(4);
      expect(pickers.every((picker) => picker.disabled)).toBe(scenario !== "remembered refresh");
      if (scenario === "comparison before totals") {
        const dimension = document.querySelector<HTMLButtonElement>(
          'button[aria-label^="Left comparison dimension:"]',
        );
        expect(dimension).toBeTruthy();
        dimension?.click();
        await tick();
        expect(document.querySelector('li[role="option"]')).toBeNull();
        expect(spy).not.toHaveBeenCalled();
      }
      if (scenario !== "remembered refresh") {
        usage.summary = usageSummary();
        await tick();
        if (scenario === "first default") {
          expect(pickers.every((picker) => picker.disabled)).toBe(true);
        }
        usage.pairwiseSelection = {
          left: { dimension: "model", value: "claude-sonnet-4-20250514" },
          right: { dimension: "project", value: "pl1:sha256:beta" },
        };
        usage.pairwiseComparison = pairwiseComparison();
        usage.loading.pairwise = false;
        await tick();
        expect(pickers.every((picker) => !picker.disabled)).toBe(true);
        expect(document.querySelector("tbody tr")).toBeTruthy();
        expect(document.body.textContent).not.toContain("Not enough data");
      }
      unmount(component);
    },
  );

  it("routes selector changes through the usage store", async () => {
    const spy = vi.spyOn(usage, "setPairwiseSide");
    const component = mount(UsagePairwiseComparisonPanel, {
      target: document.body,
    });
    await tick();

    const trigger = document.querySelector<HTMLButtonElement>(
      'button[aria-label^="Left comparison dimension:"]',
    );
    expect(trigger).toBeTruthy();
    if (!trigger) return;
    trigger.click();
    await tick();

    const option = Array.from(document.querySelectorAll<HTMLLIElement>('li[role="option"]')).find(
      (item) => item.textContent?.includes("Project"),
    );
    expect(option).toBeTruthy();
    option?.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
    await tick();

    expect(spy).toHaveBeenCalledWith("left", { dimension: "project" });
    unmount(component);
  });

  it("renders backend-provided delta fields instead of deriving them from summary totals", async () => {
    const component = mount(UsagePairwiseComparisonPanel, {
      target: document.body,
    });
    await tick();

    const text = document.body.textContent ?? "";
    expect(text).toContain("+$1.50");
    expect(text).toContain("+37.5%");
    expect(text).not.toContain("+$94.49");

    unmount(component);
  });

  it("renders null backend ratios as the empty-state marker", async () => {
    usage.pairwiseComparison = {
      ...pairwiseComparison(),
      deltas: {
        ...pairwiseComparison().deltas,
        costPerSessionDelta: null,
        costPerSessionRatio: null,
        tokensPerSessionDelta: null,
        tokensPerSessionRatio: null,
      },
    };
    const component = mount(UsagePairwiseComparisonPanel, {
      target: document.body,
    });
    await tick();

    const text = document.body.textContent ?? "";
    expect(text).toContain("None");
    expect(text).not.toContain("+$0.00");
    expect(text).not.toContain("+0.0%");

    unmount(component);
  });

  it("compares aggregate output tokens when Output is selected", async () => {
    usage.mode = "token";
    usage.setSelectedTokenTypes(["output"]);
    const component = mount(UsagePairwiseComparisonPanel, {
      target: document.body,
    });
    await tick();

    const firstRow = document.querySelector("tbody tr");
    const cells = Array.from(firstRow?.querySelectorAll("th, td") ?? []).map((cell) =>
      cell.textContent?.replace(/\s+/g, " ").trim(),
    );
    expect(cells).toEqual(["Total Tokens", "100", "50", "-50 -50.0%"]);

    unmount(component);
  });

  it.each(["cost", "token"] as const)(
    "labels the input row as uncached input in %s mode",
    async (mode) => {
      usage.mode = mode;
      const component = mount(UsagePairwiseComparisonPanel, {
        target: document.body,
      });
      await tick();

      const headers = Array.from(document.querySelectorAll("tbody th")).map((cell) =>
        cell.textContent?.trim(),
      );
      expect(headers).toContain("Uncached Input");
      expect(headers).not.toContain("Input Tokens");

      unmount(component);
    },
  );

  it.each([
    { side: "left", mark: "model" },
    { side: "right", mark: "project" },
    { side: "right", mark: "nothing" },
  ] as const)(
    "shows a zero cost as Unpriced only when marked: $side side, $mark",
    async ({ side, mark }) => {
      const summary = usageSummary();
      if (mark === "model") {
        summary.daily = [
          {
            date: "2024-01-01",
            inputTokens: 200,
            outputTokens: 100,
            cacheCreationTokens: 0,
            cacheReadTokens: 0,
            totalCost: testMoney(0),
            modelsUsed: [],
            projectBreakdowns: [],
            agentBreakdowns: [],
            branchBreakdowns: [],
            machineBreakdowns: [],
            modelBreakdowns: [
              {
                modelName: "claude-sonnet-4-20250514",
                inputTokens: 200,
                outputTokens: 100,
                cacheCreationTokens: 0,
                cacheReadTokens: 0,
                cost: testMoney(0),
                unpriced: true,
              },
            ],
          },
        ];
      } else if (mark === "project") {
        summary.projectTotals[1]!.unpriced = true;
      }
      usage.summary = summary;
      const comparison = pairwiseComparison();
      comparison[side].totalCost = testMoney(0);
      comparison[side].costPerSession = testMoney(0);
      usage.pairwiseComparison = comparison;
      const component = mount(UsagePairwiseComparisonPanel, { target: document.body });
      await tick();

      const cells = (label: string) => {
        const row = [...document.querySelectorAll("tbody tr")].find(
          (tr) => tr.querySelector("th")!.textContent!.trim() === label,
        )!;
        return [...row.querySelectorAll("td")].map((cell) =>
          cell.textContent!.replace(/\s+/g, " ").trim(),
        );
      };
      const zero = mark === "nothing" ? "$0.00" : "Unpriced";
      const expected = (other: string, delta: string) => [
        ...(side === "left" ? [zero, other] : [other, zero]),
        mark === "nothing" ? delta : "None None",
      ];
      expect(cells("Total Cost")).toEqual(
        expected(side === "left" ? "$5.50" : "$4.00", "+$1.50 +37.5%"),
      );
      expect(cells("Cost / Session")).toEqual(
        expected(side === "left" ? "$5.50" : "$2.00", "+$3.50 +175.0%"),
      );
      expect(cells("Sessions")).toEqual(["2", "1", "-1 -50.0%"]);

      unmount(component);
    },
  );
});
