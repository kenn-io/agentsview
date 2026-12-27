// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
// @ts-ignore
import CostTimeSeriesChart from "./CostTimeSeriesChart.svelte";
import { usage } from "../../stores/usage.svelte.js";
import { sessions } from "../../stores/sessions.svelte.js";
import { testMoney } from "../../test/money.js";
import type { Money } from "../../money.js";
import { settings } from "../../stores/settings.svelte.js";
import type { DbDailyUsageEntry, UsageSummaryResponse } from "../../api/generated/index";
import { usageChartStyleMaps } from "../../utils/usageChartStyles.js";
import { setLocale } from "../../i18n/index.js";

const OBSERVED_WIDTH = 1648;

class ImmediateResizeObserver implements ResizeObserver {
  private readonly callback: ResizeObserverCallback;

  constructor(callback: ResizeObserverCallback) {
    this.callback = callback;
  }

  observe(target: Element): void {
    this.callback(
      [
        {
          target,
          contentRect: {
            width: OBSERVED_WIDTH,
            height: 200,
            x: 0,
            y: 0,
            top: 0,
            right: OBSERVED_WIDTH,
            bottom: 200,
            left: 0,
            toJSON: () => ({}),
          },
        } as ResizeObserverEntry,
      ],
      this,
    );
  }

  unobserve(): void {}
  disconnect(): void {}
}

// The name and value of each series in the tooltip for the hovered day.
async function hoveredRows(day: number): Promise<string[]> {
  document
    .querySelectorAll(".slot-hit")
    [day]!.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
  await tick();
  return Array.from(document.querySelectorAll(".tooltip .tooltip-row"), (row) =>
    row.textContent!.replace(/\s+/g, " ").trim(),
  );
}

function dailyEntry(index: number): DbDailyUsageEntry {
  const date = new Date("2026-06-04T00:00:00");
  date.setDate(date.getDate() + index);
  const isoDate = date.toISOString().slice(0, 10);

  return {
    date: isoDate,
    inputTokens: 100,
    outputTokens: 50,
    cacheCreationTokens: 0,
    cacheReadTokens: 0,
    totalCost: testMoney(10),
    modelsUsed: ["model"],
    projectBreakdowns: [
      {
        project_key: "pl1:sha256:agentsview",
        project: "agentsview",
        inputTokens: 100,
        outputTokens: 50,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(10),
      },
    ],
    modelBreakdowns: [],
    agentBreakdowns: [],
    machineBreakdowns: [],
    branchBreakdowns: [],
  };
}

function usageSummary(
  daily = Array.from({ length: 15 }, (_, index) => dailyEntry(index)),
): UsageSummaryResponse {
  return {
    from: daily[0]!.date,
    to: daily.at(-1)!.date,
    projects: {},
    totals: {
      inputTokens: 1500,
      outputTokens: 750,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalCost: testMoney(150),
      cacheSavings: testMoney(0),
    },
    daily,
    projectTotals: [
      {
        project_key: "pl1:sha256:agentsview",
        project: "agentsview",
        inputTokens: 1500,
        outputTokens: 750,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(150),
      },
    ],
    modelTotals: [],
    agentTotals: [],
    branchTotals: [],
    sessionCounts: {
      total: 15,
      byProject: { agentsview: 15 },
      byAgent: {},
    },
    cacheStats: {
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      uncachedInputTokens: 1500,
      outputTokens: 750,
      hitRate: 0,
      savingsVsUncached: testMoney(0),
    },
  };
}

function modelDailyEntry(
  index: number,
  models: Array<{ modelName: string; cost: Money; inputTokens?: number; outputTokens?: number }>,
): DbDailyUsageEntry {
  const entry = dailyEntry(index);
  entry.projectBreakdowns = [];
  entry.modelBreakdowns = models.map(
    ({ modelName, cost, inputTokens = 60, outputTokens = 30 }) => ({
      modelName,
      inputTokens,
      outputTokens,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost,
    }),
  );
  return entry;
}

function mountChart() {
  const groupBy = usage.toggles.timeSeries.groupBy;
  return mount(CostTimeSeriesChart, {
    target: document.body,
    props: {
      styleMap: usageChartStyleMaps(usage.summary, settings.chartPalette)[groupBy],
    },
  });
}

describe("CostTimeSeriesChart", () => {
  beforeEach(() => {
    globalThis.ResizeObserver = ImmediateResizeObserver as typeof ResizeObserver;
    usage.summary = usageSummary();
    usage.selectedTimeRange = null;
    usage.toggles.timeSeries.groupBy = "project";
    usage.toggles.attribution.groupBy = "project";
    usage.toggles.timeSeries.view = "smooth";
    settings.chartPalette = "agentsview";
    setLocale("en");
  });

  afterEach(() => {
    vi.restoreAllMocks();
    sessions.filters.agent = "";
    usage.summary = null;
    usage.attributionSummary = null;
    usage.referenceSummary = null;
    usage.selectedModel = "";
    usage.selectedTimeRange = null;
    usage.excludedProjectKeys = "";
    usage.excludedAgents = "";
    usage.excludedModels = "";
    usage.mode = "cost";
    usage.setSelectedTokenTypes(["input", "cache_write", "cache_read", "output"]);
    settings.chartPalette = "agentsview";
    setLocale("en");
    document.body.innerHTML = "";
  });

  it("scales an unused token type to one token", async () => {
    usage.mode = "token";
    usage.setSelectedTokenTypes(["cache_read"]);
    const component = mountChart();
    await tick();

    const labels = Array.from(document.querySelectorAll("text.y-label"), (label) =>
      label.textContent?.trim(),
    );
    expect(labels.at(-1)).toBe("1");
    unmount(component);
  });

  it.each([8_000, 20_000, 40_000, 1])(
    "shows distinct cost ticks for a %i microdollar peak",
    async (peak) => {
      const entry = dailyEntry(0);
      entry.totalCost = { microdollars: peak };
      entry.projectBreakdowns![0]!.cost = { microdollars: peak };
      usage.summary = usageSummary([entry]);
      for (const locale of ["en", "fr"] as const) {
        setLocale(locale);
        const component = mountChart();
        await tick();
        const labels = Array.from(document.querySelectorAll("text.y-label"), (label) =>
          label.textContent?.trim(),
        );
        expect(labels.length).toBeGreaterThan(1);
        expect(new Set(labels).size).toBe(labels.length);
        unmount(component);
      }
    },
  );

  it("announces a tiny daily cost independently of axis precision", async () => {
    const entries = [dailyEntry(0), dailyEntry(1)];
    for (const [index, cost] of [8_000, 1].entries()) {
      entries[index]!.totalCost = { microdollars: cost };
      entries[index]!.projectBreakdowns![0]!.cost = { microdollars: cost };
    }
    usage.summary = usageSummary(entries);
    const component = mountChart();
    await tick();

    expect(document.querySelectorAll(".slot-hit")[1]?.getAttribute("aria-label")).toContain(
      "<$0.01",
    );
    unmount(component);
  });

  it.each([
    [0, "en", ["$0.00", "$0.01"]],
    [0, "fr", ["0,00 $US", "0,01 $US"]],
    [8_000, "en", ["$0.000", "$0.002", "$0.004", "$0.006", "$0.008"]],
    [8_000, "fr", ["0,000 $US", "0,002 $US", "0,004 $US", "0,006 $US", "0,008 $US"]],
    [20_000, "en", ["$0.000", "$0.005", "$0.010", "$0.015", "$0.020"]],
    [20_000, "fr", ["0,000 $US", "0,005 $US", "0,010 $US", "0,015 $US", "0,020 $US"]],
  ] as const)("formats a %i microdollar peak in %s", async (peak, locale, expected) => {
    const entry = dailyEntry(0);
    entry.totalCost = { microdollars: peak };
    entry.projectBreakdowns![0]!.cost = { microdollars: peak };
    usage.summary = usageSummary([entry]);
    setLocale(locale);
    const component = mountChart();
    await tick();
    expect(
      Array.from(document.querySelectorAll("text.y-label"), (label) => label.textContent?.trim()),
    ).toEqual(expected);
    unmount(component);
  });

  it("renders localized French currency labels", async () => {
    setLocale("fr");
    const component = mountChart();
    await tick();

    const labels = Array.from(document.querySelectorAll<SVGTextElement>("text.y-label"));
    expect(labels.some((label) => label.textContent?.includes("$US"))).toBe(true);

    unmount(component);
  });

  it("renders the first and last date labels", async () => {
    const component = mountChart();
    await tick();

    const svg = document.querySelector("svg.chart-svg");
    expect(svg).toBeTruthy();
    const labels = Array.from(document.querySelectorAll<SVGTextElement>("text.x-label"));
    expect(labels[0]?.textContent).toContain("Jun 4");
    expect(labels.at(-1)?.textContent).toContain("Jun 18");

    unmount(component);
  });

  it("renders a visible stacked bar for a one-day range", async () => {
    usage.summary = usageSummary([dailyEntry(0)]);

    const component = mountChart();
    await tick();

    const bar = document.querySelector<SVGRectElement>("rect.cost-seg");
    expect(bar).not.toBeNull();
    expect(Number(bar!.getAttribute("width"))).toBeGreaterThan(0);
    expect(Number(bar!.getAttribute("height"))).toBeGreaterThan(0);
    expect(document.querySelector("path.lc-area-path")).toBeNull();

    unmount(component);
  });

  it("renders stacked areas without dimming their colors", async () => {
    const component = mountChart();
    await tick();

    const area = document.querySelector<SVGPathElement>("path.lc-area-path");
    expect(area).not.toBeNull();
    expect(Number(area!.getAttribute("opacity") ?? 1)).toBe(1);

    unmount(component);
  });

  it("renders a zero-usage day between populated dates", async () => {
    usage.summary = usageSummary();
    usage.summary.from = "2026-06-04";
    usage.summary.to = "2026-06-06";
    usage.summary.daily = [dailyEntry(0), dailyEntry(2)];

    const component = mountChart();
    await tick();

    const labels = Array.from(document.querySelectorAll<SVGTextElement>("text.x-label")).map(
      (label) => label.textContent?.trim(),
    );
    expect(labels).toContain("Jun 5");
    const hits = document.querySelectorAll<SVGRectElement>(".slot-hit");
    expect(hits).toHaveLength(3);
    hits[1]!.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();
    const tooltip = document.querySelector(".tooltip")!;
    expect(tooltip.querySelector(".tooltip-date")?.textContent).toContain("Jun 5, 2026");
    expect(tooltip.querySelector(".tooltip-row")).toBeNull();
    expect(tooltip.querySelector(".tooltip-empty")?.textContent).toBe("No usage");

    unmount(component);
  });

  it("draws a zero-usage day as an empty bar slot in bars mode", async () => {
    usage.toggles.timeSeries.view = "bars";
    usage.summary = usageSummary();
    usage.summary.from = "2026-06-04";
    usage.summary.to = "2026-06-06";
    usage.summary.daily = [dailyEntry(0), dailyEntry(2)];

    const component = mountChart();
    await tick();

    const days = Array.from(document.querySelectorAll<SVGGElement>("[data-cost-bar]"));
    expect(days).toHaveLength(3);
    expect(days.map((day) => day.querySelectorAll("rect.cost-seg").length)).toEqual([1, 0, 1]);
    expect(document.querySelector("path.lc-area-path")).toBeNull();

    unmount(component);
  });

  it("keeps a small day split across many projects visible beside a large one", async () => {
    usage.toggles.timeSeries.view = "bars";
    const split = (index: number, costs: number[]) => {
      const entry = dailyEntry(index);
      entry.projectBreakdowns = costs.map((cost, i) => ({
        ...entry.projectBreakdowns![0]!,
        project_key: `project-${i}`,
        project: `project-${i}`,
        cost: testMoney(cost),
      }));
      entry.totalCost = testMoney(costs.reduce((sum, cost) => sum + cost, 0));
      return entry;
    };
    // The axis tops out at $10,000 over 160px, so $100 is 1.6px and $300 is 4.8px.
    usage.summary = usageSummary([
      split(0, [5_000, 5_000]),
      split(1, [25, 25, 25, 25]),
      split(2, [100, 100, 100]),
    ]);

    const component = mountChart();
    await tick();

    const heightOf = (bar: Element, selector: string) =>
      Array.from(bar.querySelectorAll(selector)).reduce(
        (sum, rect) => sum + Number(rect.getAttribute("height")),
        0,
      );
    // Seams paint over the segments, so what shows is the difference.
    const painted = Array.from(
      document.querySelectorAll("g[data-cost-bar]"),
      (bar) => heightOf(bar, "rect.cost-seg") - heightOf(bar, "rect.cost-seam"),
    );
    expect(painted[0]).toBeCloseTo(159, 5);
    expect(painted[1]).toBeCloseTo(2, 5);
    expect(painted[2]).toBeCloseTo(4.8, 5);

    unmount(component);
  });

  it("draws smooth areas by default without dipping below zero or above the peak", async () => {
    usage.summary = usageSummary(
      Array.from({ length: 6 }, (_, index) => {
        const entry = dailyEntry(index);
        const cost = index % 2 === 0 ? testMoney(0) : testMoney(10);
        entry.projectBreakdowns = [{ ...entry.projectBreakdowns![0]!, cost }];
        entry.totalCost = cost;
        return entry;
      }),
    );

    const component = mountChart();
    await tick();

    const path = document.querySelector<SVGPathElement>("path.lc-area-path")!;
    const d = path.getAttribute("d")!;
    expect(d).toContain("C");
    const ys = [...d.matchAll(/(-?[\d.]+),(-?[\d.]+)/g)].map((match) => Number(match[2]));
    const peakY = Math.min(...ys);
    const baselineY = Math.max(...ys);
    // The plot spans y 8..168; a 10-dollar peak on a 10-dollar scale reaches the top.
    expect(baselineY).toBeCloseTo(168, 5);
    expect(peakY).toBeCloseTo(8, 5);
    expect(document.querySelectorAll("rect.cost-seg")).toHaveLength(0);

    unmount(component);
  });

  it("draws straight area segments in lines mode", async () => {
    usage.toggles.timeSeries.view = "lines";

    const component = mountChart();
    await tick();

    const d = document.querySelector<SVGPathElement>("path.lc-area-path")!.getAttribute("d")!;
    expect(d).not.toContain("C");
    expect(d).toContain("L");

    unmount(component);
  });

  it("switches chart style from the segmented control and remembers it", async () => {
    const setView = vi.spyOn(usage, "setTimeSeriesView");
    const component = mountChart();
    await tick();

    const group = document.querySelector<HTMLElement>(
      '[role="radiogroup"][aria-label="Chart style"]',
    )!;
    const radios = Array.from(group.querySelectorAll<HTMLButtonElement>('[role="radio"]'));
    expect(radios.map((radio) => radio.textContent?.trim())).toEqual(["Smooth", "Lines", "Bars"]);
    expect(radios[0]!.getAttribute("aria-checked")).toBe("true");

    radios[2]!.click();
    await tick();

    expect(setView).toHaveBeenCalledWith("bars");
    expect(usage.toggles.timeSeries.view).toBe("bars");
    expect(document.querySelectorAll("rect.cost-seg").length).toBeGreaterThan(0);
    expect(document.querySelector("path.lc-area-path")).toBeNull();

    unmount(component);
  });

  it("defers the no-data state until the exact usage response arrives", async () => {
    const exactSummary = usageSummary();
    exactSummary.daily = [];
    const catchingUp = vi.spyOn(usage, "catchingUp", "get").mockReturnValue(true);
    usage.summary = exactSummary;
    const component = mountChart();
    await tick();

    expect(document.body.textContent).not.toContain("No data for this period");
    expect(document.querySelector(".chart-svg")).toBeNull();
    catchingUp.mockReturnValue(false);
    usage.summary = { ...exactSummary };
    await tick();
    expect(document.querySelector(".empty")?.textContent).toContain("No data for this period");

    unmount(component);
  });

  it("leaves the empty state to a loaded summary when the summary read failed", async () => {
    usage.summary = null;
    usage.errors.summary = "summary failed";
    try {
      const component = mountChart();
      await tick();

      expect(document.body.textContent).not.toContain("No data for this period");
      unmount(component);
    } finally {
      usage.errors.summary = null;
    }
  });

  it("marks a selected range and exposes a clear-selection action", async () => {
    const component = mountChart();
    await tick();

    expect(document.querySelector(".range-selection")).toBeNull();
    usage.selectedTimeRange = { from: "2026-06-07", to: "2026-06-10" };
    await tick();
    const clear = [...document.querySelectorAll<HTMLButtonElement>("button")].find(
      (button) => button.textContent?.trim() === "Clear selection",
    );
    expect(clear).toBeDefined();
    expect(document.querySelector(".range-selection")).not.toBeNull();
    const pressed = Array.from(document.querySelectorAll(".slot-hit")).map((hit) =>
      hit.getAttribute("aria-pressed"),
    );
    expect(pressed.filter((value) => value === "true")).toHaveLength(4);
    expect(pressed[3]).toBe("true");
    expect(pressed[6]).toBe("true");

    usage.selectedTimeRange = null;
    await tick();
    expect(document.querySelector(".range-selection")).toBeNull();

    unmount(component);
  });

  it("drags across days to select a date range", async () => {
    const setTimeRange = vi.spyOn(usage, "setTimeRange").mockImplementation(() => {});
    const component = mountChart();
    await tick();

    const hits = document.querySelectorAll<SVGRectElement>(".slot-hit");
    hits[3]!.dispatchEvent(new MouseEvent("pointerdown", { bubbles: true, button: 0 }));
    await tick();
    const endX = Number(hits[6]!.getAttribute("x"));
    const endWidth = Number(hits[6]!.getAttribute("width"));
    document
      .querySelector(".chart-body")!
      .dispatchEvent(
        new MouseEvent("pointermove", { bubbles: true, clientX: endX + endWidth / 2 }),
      );
    await tick();
    expect(document.querySelector(".range-selection")).not.toBeNull();
    window.dispatchEvent(new MouseEvent("pointerup", { bubbles: true }));
    await tick();

    expect(setTimeRange).toHaveBeenCalledExactlyOnceWith("2026-06-07", "2026-06-10");
    unmount(component);
  });

  it("ignores a single-day click", async () => {
    const setTimeRange = vi.spyOn(usage, "setTimeRange").mockImplementation(() => {});
    const component = mountChart();
    await tick();

    const hit = document.querySelectorAll<SVGRectElement>(".slot-hit")[2]!;
    hit.dispatchEvent(new MouseEvent("pointerdown", { bubbles: true, button: 0 }));
    window.dispatchEvent(new MouseEvent("pointerup", { bubbles: true }));
    await tick();

    expect(setTimeRange).not.toHaveBeenCalled();
    unmount(component);
  });

  it("selects and clears a range from the keyboard", async () => {
    const setTimeRange = vi.spyOn(usage, "setTimeRange").mockImplementation(() => {});
    const clearTimeRange = vi.spyOn(usage, "clearTimeRange").mockImplementation(() => {});
    const component = mountChart();
    await tick();

    const hits = document.querySelectorAll<SVGRectElement>(".slot-hit");
    hits[3]!.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    hits[3]!.dispatchEvent(
      new KeyboardEvent("keydown", { key: "ArrowRight", shiftKey: true, bubbles: true }),
    );
    expect(setTimeRange).toHaveBeenCalledExactlyOnceWith("2026-06-07", "2026-06-08");

    usage.selectedTimeRange = { from: "2026-06-07", to: "2026-06-08" };
    await tick();
    hits[4]!.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(clearTimeRange).toHaveBeenCalledOnce();

    unmount(component);
  });

  it("scales token series from only the selected token types", async () => {
    usage.mode = "token";
    usage.setSelectedTokenTypes(["output"]);
    const component = mountChart();
    await tick();

    const labels = Array.from(document.querySelectorAll<SVGTextElement>("text.y-label")).map(
      (label) => label.textContent?.trim(),
    );
    // Output tokens peak at 50 a day; a four-step scale tops out at 60.
    expect(labels.at(-1)).toBe("60");
    expect(labels).not.toContain("150");

    unmount(component);
  });

  it("keeps projects with the same display label as distinct series", async () => {
    usage.summary = usageSummary([dailyEntry(0)]);
    usage.summary.daily[0]!.projectBreakdowns = [
      { ...usage.summary.daily[0]!.projectBreakdowns![0]!, cost: testMoney(6) },
      {
        ...usage.summary.daily[0]!.projectBreakdowns![0]!,
        project_key: "pl1:sha256:other-archive",
        cost: testMoney(4),
      },
    ];

    const component = mountChart();
    await tick();

    expect(document.querySelectorAll(".chart-svg rect.cost-seg")).toHaveLength(2);
    expect(document.querySelectorAll(".legend-item")).toHaveLength(2);
    unmount(component);
  });

  it.each(["constructor", "toString", "__proto__"])(
    "stacks a model named %s with numeric costs",
    async (modelName) => {
      usage.toggles.timeSeries.groupBy = "model";
      usage.summary = usageSummary([
        modelDailyEntry(0, [
          { modelName, cost: testMoney(6) },
          { modelName: "regular-model", cost: testMoney(4) },
        ]),
      ]);

      const component = mountChart();
      await tick();

      const bars = Array.from(document.querySelectorAll<SVGRectElement>("rect.cost-seg"));
      expect(bars).toHaveLength(2);
      expect(bars.map((bar) => Number(bar.getAttribute("height")))).toEqual([96, 64]);
      const labels = Array.from(document.querySelectorAll(".legend-item")).map((item) =>
        item.textContent?.trim(),
      );
      expect(labels).toEqual([modelName, "regular-model"]);
      unmount(component);
    },
  );

  it("renders branch legend labels, not raw tokens", async () => {
    const summary = usageSummary();
    for (const day of summary.daily) {
      day.branchBreakdowns = [
        {
          project_key: "pl1:sha256:agentsview",
          project: "agentsview",
          branch: "main",
          inputTokens: 80,
          outputTokens: 40,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
          cost: testMoney(8),
        },
        {
          project_key: "pl1:sha256:agentsview",
          project: "agentsview",
          branch: "",
          inputTokens: 20,
          outputTokens: 10,
          cacheCreationTokens: 0,
          cacheReadTokens: 0,
          cost: testMoney(2),
        },
      ];
    }
    usage.summary = summary;
    usage.toggles.timeSeries.groupBy = "branch";

    const component = mountChart();
    await tick();

    const legendText = Array.from(document.querySelectorAll(".legend-item")).map((el) =>
      el.textContent!.trim(),
    );
    expect(legendText).toContain("agentsview/main");
    expect(legendText).toContain("agentsview/(unknown branch)");
    expect(document.body.textContent).not.toContain("\u001f");

    unmount(component);
  });

  it("keeps colliding branch display labels as distinct series", async () => {
    const summary = usageSummary([dailyEntry(0)]);
    summary.daily[0]!.branchBreakdowns = [
      {
        project_key: "pl1:sha256:first",
        project: "",
        branch: "main",
        inputTokens: 60,
        outputTokens: 30,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(6),
      },
      {
        project_key: "pl1:sha256:second",
        project: "",
        branch: "main",
        inputTokens: 40,
        outputTokens: 20,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(4),
      },
    ];
    usage.summary = summary;
    usage.toggles.timeSeries.groupBy = "branch";

    const component = mountChart();
    await tick();

    expect(document.querySelectorAll(".chart-svg rect.cost-seg")).toHaveLength(2);
    expect(document.body.textContent).not.toContain("pl1:sha256:");
    unmount(component);
  });

  it("uses distinct active model colors for paths and legend dots", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [
        { modelName: "claude-sonnet-5", cost: testMoney(6) },
        { modelName: "claude-opus-4-8", cost: testMoney(4) },
      ]),
      modelDailyEntry(1, [
        { modelName: "claude-sonnet-5", cost: testMoney(3) },
        { modelName: "claude-opus-4-8", cost: testMoney(2) },
      ]),
    ]);

    const component = mountChart();
    await tick();

    const paths = Array.from(document.querySelectorAll<SVGPathElement>("path.lc-area-path")).map(
      (path) => path.getAttribute("fill"),
    );
    const dots = Array.from(document.querySelectorAll<HTMLElement>(".legend-dot")).map(
      (dot) => dot.style.background,
    );
    expect(new Set(paths).size).toBe(2);
    expect(dots).toEqual(paths);
    unmount(component);
  });

  it("draws a single unselected series in the first usage color without a legend", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [{ modelName: "single-model", cost: testMoney(6) }]),
      modelDailyEntry(1, [{ modelName: "single-model", cost: testMoney(3) }]),
    ]);

    const component = mountChart();
    await tick();

    const paths = document.querySelectorAll<SVGPathElement>("path.lc-area-path");
    expect(paths).toHaveLength(1);
    expect(paths[0]!.getAttribute("fill")).toBe("var(--accent-blue)");
    expect(document.querySelector(".legend")).toBeNull();
    unmount(component);
  });

  const names = (by: string, from: number, to: number) =>
    Array.from({ length: to - from }, (_, index) => `${by}-${from + index}`);
  const seriesSummary = (by: "model" | "agent", ids: string[], costs?: Record<string, number>) => {
    const entry = dailyEntry(0);
    entry.projectBreakdowns = [];
    const rows = ids.map((id) => ({
      inputTokens: 60,
      outputTokens: 30,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(costs?.[id] ?? 12 - Number(id.split("-")[1])),
    }));
    if (by === "model")
      entry.modelBreakdowns = rows.map((row, index) => ({ ...row, modelName: ids[index]! }));
    else entry.agentBreakdowns = rows.map((row, index) => ({ ...row, agent: ids[index]! }));
    return usageSummary([entry]);
  };

  it.each<{
    name: string;
    by: "model" | "agent";
    selected: string;
    reference?: string[];
    costs?: Record<string, number>;
    brushed?: string[];
    plotted: string[];
    legend: string[];
    lit: string[];
  }>([
    {
      name: "cuts tiny reference series while keeping a selected series that grows in share",
      by: "model",
      selected: "tiny",
      reference: ["large", "tiny", "smallest"],
      costs: { large: 999, tiny: 1, smallest: 1 },
      plotted: ["tiny"],
      legend: ["large", "tiny", "Other"],
      lit: ["tiny"],
    },
    {
      name: "keeps the unselected entries of a single selected series and dims them",
      by: "model",
      selected: "model-0",
      reference: names("model", 0, 2),
      plotted: ["model-0"],
      legend: ["model-0", "model-1"],
      lit: ["model-0"],
    },
    {
      name: "lists a selected series outside the unselected top ten before Other",
      by: "model",
      selected: "model-11",
      reference: names("model", 0, 12),
      plotted: ["model-11"],
      legend: [...names("model", 0, 10), "model-11", "Other"],
      lit: ["model-11"],
    },
    {
      name: "keeps Other in the legend when eleven selected agents draw it",
      by: "agent",
      selected: names("agent", 1, 12).join(","),
      reference: names("agent", 0, 12),
      plotted: names("agent", 1, 12),
      legend: [...names("agent", 0, 11), "Other"],
      lit: [...names("agent", 1, 11), "Other"],
    },
    {
      name: "lists Other once when the full window has more series than the brushed range",
      by: "model",
      selected: "",
      brushed: names("model", 0, 10),
      plotted: names("model", 0, 11),
      legend: [...names("model", 0, 10), "Other"],
      lit: [...names("model", 0, 10), "Other"],
    },
  ])("$name", async ({ by, selected, reference, costs, brushed, plotted, legend, lit }) => {
    usage.toggles.timeSeries.groupBy = by;
    usage.toggles.attribution.groupBy = by;
    if (by === "model") usage.selectedModel = selected;
    else sessions.filters.agent = selected;
    usage.referenceSummary = reference ? seriesSummary(by, reference, costs) : null;
    usage.attributionSummary = brushed ? seriesSummary(by, brushed) : null;
    usage.summary = seriesSummary(by, plotted, costs);

    const component = mountChart();
    await tick();

    const items = Array.from(document.querySelectorAll<HTMLElement>(".legend-item"));
    expect(items.map((item) => item.textContent?.trim())).toEqual(legend);
    expect(
      items
        .filter((item) => !item.classList.contains("dimmed"))
        .map((item) => item.textContent?.trim()),
    ).toEqual(lit);
    unmount(component);
  });

  it.each(["cost", "token"] as const)(
    "folds tiny %s series into Other while preserving daily stack heights",
    async (mode) => {
      usage.mode = mode;
      usage.setSelectedTokenTypes(["output"]);
      usage.toggles.timeSeries.groupBy = "model";
      usage.toggles.timeSeries.view = "bars";
      const modelNames = ["large", "boundary", "tiny", "smallest"];
      usage.summary = usageSummary(
        [
          [993, 5, 2, 0],
          [987, 5, 6, 2],
        ].map((values, day) => {
          const entry = modelDailyEntry(
            day,
            values.map((value, index) => ({
              modelName: modelNames[index]!,
              cost: testMoney(value),
              inputTokens: 100_000,
              outputTokens: value,
            })),
          );
          entry.totalCost = testMoney(1000);
          entry.inputTokens = 400_000;
          entry.outputTokens = 1000;
          return entry;
        }),
      );
      const component = mountChart();
      await tick();

      const labels = Array.from(document.querySelectorAll(".legend-item"), (item) =>
        item.textContent?.trim(),
      );
      expect(labels).toEqual(["large", "boundary", "Other"]);
      const bars = document.querySelectorAll("g[data-cost-bar]");
      expect(bars).toHaveLength(2);
      for (const bar of bars) {
        const segments = Array.from(bar.querySelectorAll("rect.cost-seg"));
        expect(
          segments.reduce((sum, segment) => sum + Number(segment.getAttribute("height")), 0),
        ).toBeCloseTo(160);
      }
      for (const [day, value] of [2, 8].entries()) {
        document
          .querySelectorAll(".slot-hit")
          [day]!.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
        await tick();
        const other = Array.from(document.querySelectorAll(".tooltip-row")).find((row) =>
          row.textContent?.includes("Other"),
        );
        expect(other?.querySelector("dd")?.textContent?.trim()).toBe(
          mode === "cost" ? `$${value}.00` : String(value),
        );
      }
      usage.excludedModels = "large";
      await tick();
      expect(
        Array.from(document.querySelectorAll(".legend-item"), (item) => item.textContent?.trim()),
      ).toEqual(["boundary", "tiny", "smallest"]);
      unmount(component);
    },
  );

  it("omits zero-cost series and empty Other while keeping day slots", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    const entry = modelDailyEntry(0, [
      { modelName: "zero-a", cost: testMoney(0) },
      { modelName: "zero-b", cost: testMoney(0) },
    ]);
    entry.totalCost = testMoney(0);
    entry.inputTokens = 120;
    entry.outputTokens = 60;
    usage.summary = usageSummary([entry]);
    const component = mountChart();
    await tick();
    expect(document.querySelectorAll(".slot-hit")).toHaveLength(1);
    expect(document.querySelector(".legend")).toBeNull();
    const visibleEntry = modelDailyEntry(0, [
      { modelName: "visible-a", cost: testMoney(9) },
      { modelName: "visible-b", cost: testMoney(1) },
      { modelName: "zero", cost: testMoney(0) },
    ]);
    visibleEntry.totalCost = testMoney(10);
    visibleEntry.inputTokens = 180;
    visibleEntry.outputTokens = 90;
    usage.summary = usageSummary([visibleEntry]);
    await tick();
    expect(
      Array.from(document.querySelectorAll(".legend-item"), (item) => item.textContent?.trim()),
    ).toEqual(["visible-a", "visible-b"]);
    unmount(component);
  });

  it("renders ten named series before rolling the rest into Other", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    const models = Array.from({ length: 11 }, (_, index) => ({
      modelName: `model-${index}`,
      cost: testMoney(11 - index),
    }));
    usage.summary = usageSummary([modelDailyEntry(0, models)]);

    const component = mountChart();
    await tick();

    const marks = Array.from(document.querySelectorAll<SVGElement>(".chart-svg rect.cost-seg"));
    const dots = Array.from(document.querySelectorAll<HTMLElement>(".legend-dot"));
    expect(marks).toHaveLength(11);
    expect(dots).toHaveLength(11);
    expect(marks.at(-1)!.getAttribute("fill")).toBe("var(--usage-series-other)");
    expect(dots.at(-1)!.style.background).toBe("var(--usage-series-other)");
    unmount(component);
  });

  it("shows hovered series in descending value order", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [
        { modelName: "small", cost: testMoney(1) },
        { modelName: "large", cost: testMoney(9) },
        { modelName: "medium", cost: testMoney(4) },
      ]),
      modelDailyEntry(1, [
        { modelName: "small", cost: testMoney(2) },
        { modelName: "large", cost: testMoney(3) },
        { modelName: "medium", cost: testMoney(8) },
      ]),
    ]);

    const component = mountChart();
    await tick();
    document
      .querySelector(".slot-hit")!
      .dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();

    const tooltip = document.querySelector(".tooltip")!;
    expect(tooltip).toBeTruthy();
    expect(tooltip.querySelector(".tooltip-date")?.textContent).toContain("Jun 4, 2026");
    const rows = Array.from(tooltip.querySelectorAll(".tooltip-row"));
    expect(rows).toHaveLength(3);
    expect(rows[0]!.textContent).toContain("large");
    expect(rows[0]!.textContent).toContain("$9.00");
    expect(rows[1]!.textContent).toContain("medium");
    expect(rows[2]!.textContent).toContain("small");

    unmount(component);
  });

  it("hides series with no usage on the hovered day", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    const models = Array.from({ length: 11 }, (_, index) => ({
      modelName: `model-${index}`,
      cost: testMoney(11 - index),
    }));
    const first = modelDailyEntry(0, models);
    const second = modelDailyEntry(1, models.slice(0, 10));
    usage.summary = usageSummary([first, second]);

    const component = mountChart();
    await tick();
    const hits = document.querySelectorAll(".slot-hit");
    hits[0]!.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();
    expect(
      Array.from(document.querySelectorAll(".tooltip-name"), (row) => row.textContent),
    ).toContain("Other");

    hits[1]!.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();
    expect(
      Array.from(document.querySelectorAll(".tooltip-name"), (row) => row.textContent),
    ).toEqual(names("model", 0, 10));

    unmount(component);
  });

  it("leaves series with nothing on the hovered day out of the tooltip", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [
        { modelName: "busy", cost: testMoney(5) },
        { modelName: "idle", cost: testMoney(0) },
      ]),
      modelDailyEntry(1, [
        { modelName: "busy", cost: testMoney(1) },
        { modelName: "idle", cost: testMoney(2) },
      ]),
    ]);

    const component = mountChart();
    await tick();
    document
      .querySelector(".slot-hit")!
      .dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();

    const rows = Array.from(document.querySelectorAll(".tooltip .tooltip-row"));
    expect(rows.map((row) => row.querySelector(".tooltip-name")?.textContent)).toEqual(["busy"]);
    expect(document.querySelector(".tooltip .tooltip-empty")).toBeNull();

    unmount(component);
  });

  // Hovers the first day slot and returns the tooltip's total text, or
  // null when the tooltip shows no total row.
  async function hoverFirstDayTotal(): Promise<string | null> {
    document
      .querySelector(".slot-hit")!
      .dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();
    const total = document.querySelector(".tooltip .tooltip-total");
    return total ? total.textContent!.replace(/\s+/g, " ").trim() : null;
  }

  it("shows the day's total cost above the per-series rows", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [
        { modelName: "large", cost: testMoney(9) },
        { modelName: "medium", cost: testMoney(4) },
        { modelName: "small", cost: testMoney(1.5) },
      ]),
      modelDailyEntry(1, [{ modelName: "large", cost: testMoney(1) }]),
    ]);

    const component = mountChart();
    await tick();

    // 9 + 4 + 1.5 = 14.5, shown in the same money format as the rows.
    expect(await hoverFirstDayTotal()).toBe("Total $14.50");
    // The total sits between the date header and the breakdown list.
    const tooltip = document.querySelector(".tooltip")!;
    expect(Array.from(tooltip.children, (el) => el.className.split(" ")[0])).toEqual([
      "tooltip-date",
      "tooltip-total",
      "tooltip-metrics",
    ]);
    expect(tooltip.querySelectorAll(".tooltip-row")).toHaveLength(3);

    unmount(component);
  });

  it("shows the day's total token count in token mode", async () => {
    usage.mode = "token";
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [
        { modelName: "large", cost: testMoney(9), inputTokens: 400, outputTokens: 300 },
        { modelName: "small", cost: testMoney(1), inputTokens: 150, outputTokens: 50 },
      ]),
      modelDailyEntry(1, [{ modelName: "large", cost: testMoney(1) }]),
    ]);

    const component = mountChart();
    await tick();

    // (400 + 300) + (150 + 50) = 900 tokens across both models.
    expect(await hoverFirstDayTotal()).toBe("Total 900");

    unmount(component);
  });

  it("leaves hidden series out of the day's total", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [
        { modelName: "large", cost: testMoney(9) },
        { modelName: "medium", cost: testMoney(4) },
        { modelName: "small", cost: testMoney(2) },
      ]),
      modelDailyEntry(1, [{ modelName: "large", cost: testMoney(1) }]),
    ]);
    usage.excludedModels = "large";

    const component = mountChart();
    await tick();

    // Only the drawn series count: 4 + 2, not 15 with "large" included.
    expect(await hoverFirstDayTotal()).toBe("Total $6.00");

    unmount(component);
  });

  it("omits the total when the day has a single series", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [
        { modelName: "large", cost: testMoney(9) },
        { modelName: "idle", cost: testMoney(0) },
      ]),
      modelDailyEntry(1, [{ modelName: "idle", cost: testMoney(3) }]),
    ]);

    const component = mountChart();
    await tick();

    // "idle" has nothing on this day, so one row remains and a total
    // would only repeat it.
    expect(await hoverFirstDayTotal()).toBeNull();
    expect(document.querySelectorAll(".tooltip .tooltip-row")).toHaveLength(1);

    unmount(component);
  });

  it("shows the hovered non-first date", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [{ modelName: "model", cost: testMoney(1) }]),
      modelDailyEntry(1, [{ modelName: "model", cost: testMoney(2) }]),
      modelDailyEntry(2, [{ modelName: "model", cost: testMoney(3) }]),
    ]);

    const component = mountChart();
    await tick();
    const hit = document.querySelectorAll(".slot-hit")[2]!;
    hit.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();

    expect(document.querySelector(".tooltip .tooltip-date")?.textContent).toContain("Jun 6, 2026");
    hit.dispatchEvent(new MouseEvent("mouseleave", { bubbles: true }));
    await tick();
    expect(document.querySelector(".tooltip")).toBeNull();
    unmount(component);
  });

  it("does not restore the unfiltered total when every project is excluded", async () => {
    usage.summary = usageSummary();
    usage.selectedTimeRange = { from: "2026-06-04", to: "2026-06-18" };
    usage.excludedProjectKeys = "pl1:sha256:agentsview";

    const component = mountChart();
    await tick();

    expect(document.querySelector(".empty")).toBeTruthy();
    expect(document.querySelectorAll(".chart-svg path.lc-area-path")).toHaveLength(0);
    unmount(component);
  });

  it("hides and restores model series in the cached chart range", async () => {
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary!.daily = [
      modelDailyEntry(0, [
        { modelName: "model-alpha", cost: testMoney(3) },
        { modelName: "model-bravo", cost: testMoney(2) },
      ]),
      modelDailyEntry(1, [
        { modelName: "model-alpha", cost: testMoney(3) },
        { modelName: "model-bravo", cost: testMoney(2) },
      ]),
    ];
    usage.excludedModels = "model-alpha";
    const component = mountChart();
    await tick();
    try {
      expect(document.querySelectorAll("path.lc-area-path")).toHaveLength(1);
      usage.excludedModels = "model-alpha,model-bravo";
      await tick();
      expect(document.querySelectorAll("path.lc-area-path")).toHaveLength(0);
      usage.excludedModels = "";
      await tick();
      expect(document.querySelectorAll("path.lc-area-path")).toHaveLength(2);
    } finally {
      await unmount(component);
    }
  });

  it("uses aggregate-cost-ranked Matplotlib colors for model paths and legend dots", async () => {
    settings.chartPalette = "matplotlib";
    usage.toggles.timeSeries.groupBy = "model";
    usage.summary = usageSummary([
      modelDailyEntry(0, [
        { modelName: "gpt-5.6-sol", cost: testMoney(8) },
        { modelName: "claude-opus-5", cost: testMoney(4) },
      ]),
      modelDailyEntry(1, [
        { modelName: "gpt-5.6-sol", cost: testMoney(3) },
        { modelName: "claude-opus-5", cost: testMoney(2) },
      ]),
    ]);

    const component = mountChart();
    await tick();

    const paths = Array.from(document.querySelectorAll<SVGPathElement>("path.lc-area-path")).map(
      (path) => path.getAttribute("fill"),
    );
    const dots = Array.from(document.querySelectorAll<HTMLElement>(".legend-dot")).map(
      (dot) => dot.style.background,
    );
    expect(paths).toEqual(["#3977a7", "#ef8a46"]);
    expect(dots).toEqual(["rgb(57, 119, 167)", "rgb(239, 138, 70)"]);
    unmount(component);
  });

  it("shows fully unattributable branch cost explicitly", async () => {
    const summary = usageSummary();
    for (const day of summary.daily) {
      day.branchBreakdowns = [];
    }
    usage.summary = summary;
    usage.toggles.timeSeries.groupBy = "branch";

    const component = mountChart();
    await tick();

    expect(document.querySelector(".empty")).toBeNull();
    expect(document.querySelector("svg.chart-svg")).toBeTruthy();
    expect(document.body.textContent).toContain("Unattributed");
    unmount(component);
  });

  it("shows the unattributed remainder beside branch-attributed cost", async () => {
    const summary = usageSummary();
    summary.daily = [dailyEntry(0), dailyEntry(1)];
    summary.daily[0]!.branchBreakdowns = [
      {
        project_key: "pl1:sha256:agentsview",
        project: "agentsview",
        branch: "main",
        inputTokens: 60,
        outputTokens: 30,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(6),
      },
    ];
    summary.daily[1]!.branchBreakdowns = [];
    usage.summary = summary;
    usage.toggles.timeSeries.groupBy = "branch";

    const component = mountChart();
    await tick();

    const legendText = Array.from(document.querySelectorAll(".legend-item")).map((el) =>
      el.textContent!.trim(),
    );
    expect(legendText).toContain("agentsview/main");
    expect(legendText).toContain("Unattributed");
    expect(document.querySelectorAll("path.lc-area-path")).toHaveLength(2);
    // Each day's series must add up to that day's $10 total.
    expect(await hoveredRows(0)).toEqual(["agentsview/main $6.00", "Unattributed $4.00"]);
    expect(await hoveredRows(1)).toEqual(["Unattributed $10.00"]);
    unmount(component);
  });

  it("shows same-day unattributed cost beside branch-attributed cost", async () => {
    const summary = usageSummary();
    summary.daily = [dailyEntry(0)];
    summary.daily[0]!.branchBreakdowns = [
      {
        project_key: "pl1:sha256:agentsview",
        project: "agentsview",
        branch: "main",
        inputTokens: 60,
        outputTokens: 30,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(5),
      },
    ];
    usage.summary = summary;
    usage.toggles.timeSeries.groupBy = "branch";

    const component = mountChart();
    await tick();

    const legendText = Array.from(document.querySelectorAll(".legend-item")).map((el) =>
      el.textContent!.trim(),
    );
    expect(legendText).toContain("agentsview/main");
    expect(legendText).toContain("Unattributed");
    expect(await hoveredRows(0)).toEqual(["agentsview/main $5.00", "Unattributed $5.00"]);
    unmount(component);
  });

  it("keeps the total fallback for non-branch groupings without breakdowns", async () => {
    const summary = usageSummary();
    for (const day of summary.daily) {
      day.projectBreakdowns = [];
    }
    usage.summary = summary;
    usage.toggles.timeSeries.groupBy = "project";

    const component = mountChart();
    await tick();

    expect(document.querySelector(".empty")).toBeNull();
    expect(document.querySelector("svg.chart-svg")).toBeTruthy();
    unmount(component);
  });
});
