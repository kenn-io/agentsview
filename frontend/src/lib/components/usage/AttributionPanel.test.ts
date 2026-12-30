import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { reportErrorShown } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({
  reportErrorShown: vi.fn(),
  reportTelemetry: vi.fn(),
}));
import { mount, tick, unmount } from "svelte";
import type { DbTopSessionEntry, UsageSummaryResponse } from "../../api/generated/index";
import { testMoney } from "../../test/money.js";
import { formatMoney } from "../../money.js";

const usageServiceMocks = vi.hoisted(() => ({
  getApiV1UsageSummary: vi.fn().mockResolvedValue({}),
  getApiV1UsageComparison: vi.fn().mockResolvedValue({}),
  getApiV1UsagePairwiseComparison: vi.fn().mockResolvedValue({}),
  getApiV1UsageTopSessions: vi.fn().mockResolvedValue([]),
}));

vi.mock("../../api/runtime.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../api/runtime.js")>()),
  isAbortError: vi.fn(() => false),
}));

vi.mock("../../api/generated/index", () => ({
  UsageService: usageServiceMocks,
}));

import AttributionPanel from "./AttributionPanel.svelte";
import { sessions } from "../../stores/sessions.svelte.js";
import { settings } from "../../stores/settings.svelte.js";
import { usage } from "../../stores/usage.svelte.js";
import type { SeriesStyle } from "@kenn-io/kit-ui/utils/palette";
import { usageChartStyleMaps } from "../../utils/usageChartStyles.js";
import { branchFilterToken } from "../../branchFilters.js";

function summaryWithAgents(agents: string[]): UsageSummaryResponse {
  return {
    from: "2024-01-01",
    to: "2024-01-31",
    projects: {},
    totals: {
      inputTokens: 100,
      outputTokens: 50,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      totalCost: testMoney(12),
      cacheSavings: testMoney(0),
    },
    daily: [],
    projectTotals: [],
    modelTotals: [],
    branchTotals: [],
    agentTotals: agents.map((agent, i) => ({
      agent,
      inputTokens: 60 - i * 20,
      outputTokens: 30 - i * 10,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(8 - i * 4),
    })),
    sessionCounts: { total: 2, byProject: {}, byAgent: {} },
    cacheStats: {
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      uncachedInputTokens: 100,
      outputTokens: 50,
      hitRate: 0,
      savingsVsUncached: testMoney(0),
    },
  };
}

function summaryWithDuplicateProjectLabels(): UsageSummaryResponse {
  const summary = summaryWithAgents([]);
  summary.projectTotals = [
    {
      project_key: "pl1:sha256:first",
      project: "",
      inputTokens: 60,
      outputTokens: 30,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(8),
    },
    {
      project_key: "pl1:sha256:second",
      project: "",
      inputTokens: 40,
      outputTokens: 20,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(4),
    },
  ];
  return summary;
}

function summaryWithModels(): UsageSummaryResponse {
  const summary = summaryWithAgents([]);
  summary.modelTotals = [
    {
      model: "gpt-5.6-sol",
      inputTokens: 60,
      outputTokens: 30,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(8),
    },
    {
      model: "claude-opus-5",
      inputTokens: 40,
      outputTokens: 20,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(4),
    },
  ];
  return summary;
}

function solid(color: string): SeriesStyle {
  return { color, fill: "solid", dash: "solid", marker: "circle" };
}

function mountPanel(styleMap?: ReadonlyMap<string, SeriesStyle>, branchRowLimit?: number) {
  const groupBy = usage.toggles.attribution.groupBy;
  usage.mergeKnownProjects((usage.attributionSummary ?? usage.summary)?.projectTotals ?? [], {});
  return mount(AttributionPanel, {
    target: document.body,
    props: {
      styleMap: styleMap ?? usageChartStyleMaps(usage.summary, settings.chartPalette)[groupBy],
      ...(branchRowLimit === undefined ? {} : { branchRowLimit }),
    },
  });
}

beforeEach(() => {
  vi.clearAllMocks();
  usage.selectedProjectKey = "";
  usage.selectedModel = "";
  usage.knownProjects = [];
  usage.attributionSummary = null;
  usage.backToProjects();
  usage.excludedProjectKeys = "";
  usage.excludedAgents = "";
  usage.excludedModels = "";
  usageServiceMocks.getApiV1UsageTopSessions.mockResolvedValue([]);
});

afterEach(() => {
  usage.backToProjects();
  usage.selectedProjectKey = "";
  usage.selectedModel = "";
  usage.attributionSummary = null;
  sessions.filters.agent = "";
});

describe("AttributionPanel selection", () => {
  it("highlights both agents picked in the header", async () => {
    usage.summary = summaryWithAgents(["claude", "codex"]);
    sessions.filters.agent = "claude,codex";
    usage.toggles.attribution.groupBy = "agent";
    usage.toggles.attribution.view = "list";
    const component = mountPanel();
    await tick();
    expect(document.querySelectorAll('.list-row[aria-pressed="true"]')).toHaveLength(2);
    expect(document.querySelectorAll(".dimmed")).toHaveLength(0);
    await unmount(component);
  });

  it.each([
    ["treemap", ".tile"],
    ["treemap", ".rail-row"],
    ["list", ".list-row"],
  ] as const)("keeps every item through %s %s", async (view, selector) => {
    const full = summaryWithDuplicateProjectLabels();
    full.projectTotals[0]!.project = "Project A";
    full.projectTotals[1]!.project = "Project B";
    const narrowed = structuredClone(full);
    narrowed.projectTotals = [narrowed.projectTotals[1]!];
    usage.summary = full;
    usageServiceMocks.getApiV1UsageSummary.mockImplementation(async (params) =>
      params.project_key ? narrowed : full,
    );
    usage.toggles.attribution.groupBy = "project";
    usage.toggles.attribution.view = view;
    const component = mountPanel();
    await tick();
    document
      .querySelectorAll(selector)[1]!
      .dispatchEvent(new MouseEvent("click", { detail: 1, bubbles: true }));
    await vi.waitFor(() => expect(usage.attributionSummary).toEqual(full));
    await tick();
    const rows = document.querySelectorAll(selector);
    expect(rows).toHaveLength(2);
    expect(rows[1]!.getAttribute("aria-pressed")).toBe("true");
    expect(rows[0]!.classList.contains("dimmed")).toBe(true);
    if (selector !== ".tile") {
      rows[1]!.dispatchEvent(new MouseEvent("click", { detail: 2, bubbles: true }));
      rows[1]!.dispatchEvent(new MouseEvent("dblclick", { detail: 2, bubbles: true }));
      expect(usage.zoomedProject).toEqual({ key: "pl1:sha256:second", label: "Project B" });
    }
    await unmount(component);
  });

  it("keeps every row during the request that clears focus", async () => {
    const full = summaryWithDuplicateProjectLabels();
    const narrowed = structuredClone(full);
    narrowed.projectTotals = [narrowed.projectTotals[0]!];
    usage.selectedProjectKey = "pl1:sha256:first";
    usage.summary = narrowed;
    usage.attributionSummary = full;
    usageServiceMocks.getApiV1UsageSummary.mockImplementationOnce(() => new Promise(() => {}));
    usage.toggles.attribution.groupBy = "project";
    usage.toggles.attribution.view = "list";
    const component = mountPanel();
    await tick();
    const rows = document.querySelectorAll(".list-row");
    rows[0]!.dispatchEvent(new MouseEvent("click", { detail: 1, bubbles: true }));
    await tick();
    expect(document.querySelectorAll(".list-row")).toHaveLength(2);
    expect(rows[0]!.getAttribute("aria-pressed")).toBe("false");
    expect(document.querySelectorAll(".dimmed")).toHaveLength(0);
    await unmount(component);
    usage.cancelInFlightReads();
  });

  it.each([
    ["model", "Enter"],
    ["agent", "Enter"],
    ["project", "Enter"],
    ["project", " "],
  ] as const)("%s row: %j selects it", async (by, key) => {
    const full =
      by === "model"
        ? summaryWithModels()
        : by === "agent"
          ? summaryWithAgents(["claude", "codex"])
          : summaryWithDuplicateProjectLabels();
    if (by === "project") full.projectTotals[1]!.project = "Project B";
    usage.summary = full;
    usageServiceMocks.getApiV1UsageSummary.mockResolvedValue(full);
    usage.toggles.attribution.groupBy = by;
    usage.toggles.attribution.view = "list";
    const component = mountPanel();
    await tick();
    const openButton = () =>
      [
        ...document.querySelectorAll<HTMLButtonElement>(
          ".selection-actions:not(.inactive) span:not(.inactive) button",
        ),
      ].find((button) => button.textContent?.trim() === "Open");
    const actions = document.querySelector<HTMLElement>(".selection-actions")!;
    expect(actions.classList.contains("inactive")).toBe(true);
    const row = document.querySelectorAll(".list-row")[1]!;
    row.dispatchEvent(new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true }));
    if (by === "agent") await usage.fetchAll({ preserveTimeRange: true });
    await vi.waitFor(() => expect(usage.attributionSummary).toEqual(full));
    await tick();
    expect(row.getAttribute("aria-pressed")).toBe("true");
    expect(actions.classList.contains("inactive")).toBe(false);
    expect(usage.zoomedProject).toBeNull();
    if (by !== "project") {
      // Open appears only for projects; models clear through Clear selection, agents through a quick second click.
      expect(openButton()).toBeUndefined();
      if (by === "model")
        [...actions.querySelectorAll<HTMLButtonElement>("button")]
          .find((button) => button.textContent?.trim() === "Clear selection")!
          .click();
      else row.dispatchEvent(new MouseEvent("click", { detail: 2, bubbles: true }));
      await tick();
      expect(row.getAttribute("aria-pressed")).toBe("false");
      expect(actions.classList.contains("inactive")).toBe(true);
    } else {
      expect(openButton()).toBeDefined();
      usage.attributionSummary = { ...full, projectTotals: [full.projectTotals[0]!] };
      await tick();
      expect(openButton()).toBeUndefined();
      usage.attributionSummary = full;
      await tick();
      openButton()!.click();
      await tick();
      expect(usage.zoomedProject).toEqual({ key: "pl1:sha256:second", label: "Project B" });
      expect(openButton()).toBeUndefined();
    }
    await unmount(component);
  });
});

describe("AttributionPanel colors", () => {
  afterEach(() => {
    usage.summary = null;
    usage.mode = "cost";
    usage.setSelectedTokenTypes(["input", "cache_write", "cache_read", "output"]);
    usage.toggles.attribution.groupBy = "project";
    usage.toggles.attribution.view = "list";
    settings.chartPalette = "agentsview";
    document.body.innerHTML = "";
  });

  it.each([
    ["cost", "list", ".list-cost"],
    ["token", "treemap", ".rail-cost"],
  ] as const)(
    "shows Plan usage, not zero, for a plan-only model in %s %s",
    async (mode, view, cell) => {
      const summary = summaryWithModels();
      summary.modelTotals[1]!.planOnlySessions = 2;
      summary.modelTotals.push({
        model: "plan-only-model",
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(0),
        planOnlySessions: 3,
      });
      usage.summary = summary;
      usage.mode = mode;
      usage.toggles.attribution.groupBy = "model";
      usage.toggles.attribution.view = view;

      const component = mountPanel();
      await tick();

      const cells = Array.from(document.querySelectorAll(cell), (el) => el.textContent?.trim());
      expect(cells).toEqual(
        mode === "cost" ? ["$8.00", "$4.00", "Plan usage"] : ["90", "60", "Plan usage"],
      );
      void unmount(component);
    },
  );

  // A tokenless row with a reported cost keeps its cost in cost mode; in
  // token mode it has no tokens to show, so its plan-only chats name it.
  it.each([
    ["cost", ["$8.00", "$4.00", "$2.00"], ["57.1%", "28.6%", "14.3%"]],
    ["token", ["90", "60", "Plan usage"], ["60.0%", "40.0%", ""]],
  ] as const)(
    "shows a tokenless model with a reported cost and plan-only sessions in %s mode",
    async (mode, values, shares) => {
      const summary = summaryWithModels();
      summary.modelTotals.push({
        model: "shared-model",
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        cost: testMoney(2),
        planOnlySessions: 1,
      });
      usage.summary = summary;
      usage.mode = mode;
      usage.toggles.attribution.groupBy = "model";
      usage.toggles.attribution.view = "list";

      const component = mountPanel();
      await tick();

      const text = (selector: string) =>
        Array.from(document.querySelectorAll(selector), (el) => el.textContent?.trim());
      expect(text(".list-cost")).toEqual(values);
      expect(text(".list-pct")).toEqual(shares);
      void unmount(component);
    },
  );

  it("keeps colliding model rows distinct", async () => {
    usage.summary = summaryWithModels();
    usage.toggles.attribution.groupBy = "model";
    usage.toggles.attribution.view = "list";

    const component = mountPanel();
    await tick();

    const colors = Array.from(document.querySelectorAll<HTMLElement>(".list-dot")).map((dot) =>
      dot.getAttribute("style"),
    );
    expect(new Set(colors).size).toBe(2);
    unmount(component);
  });

  it("routes distinct model colors through the treemap and rail", async () => {
    usage.summary = summaryWithModels();
    usage.toggles.attribution.groupBy = "model";
    usage.toggles.attribution.view = "treemap";

    const component = mountPanel();
    await tick();

    const tileColors = Array.from(document.querySelectorAll<SVGRectElement>(".tile rect")).map(
      (tile) => tile.getAttribute("fill"),
    );
    const railColors = Array.from(document.querySelectorAll<HTMLElement>(".rail-dot")).map(
      (dot) => dot.style.background,
    );
    expect(new Set(tileColors).size).toBe(2);
    expect(railColors).toEqual(tileColors);
    unmount(component);
  });

  it("formats treemap values as tokens in token mode", async () => {
    const summary = summaryWithAgents(["codex"]);
    summary.agentTotals[0]!.inputTokens = 750_000;
    summary.agentTotals[0]!.outputTokens = 250_000;
    usage.summary = summary;
    usage.mode = "token";
    usage.toggles.attribution.groupBy = "agent";
    usage.toggles.attribution.view = "treemap";

    const component = mountPanel();
    await tick();

    const value = document.querySelector(".tile-value")?.textContent?.trim();
    expect(value).toBe("1.0M");
    expect(value).not.toContain("$");
    unmount(component);
  });

  it("offers the tile scale only in treemap view and resizes the tiles", async () => {
    usage.summary = summaryWithAgents(["claude", "codex"]);
    usage.mode = "cost";
    usage.toggles.attribution.groupBy = "agent";
    usage.toggles.attribution.view = "treemap";
    usage.setAttributionTileScale("linear");

    const component = mountPanel();
    await tick();
    const scaleGroup = () =>
      document.querySelector<HTMLElement>('[role="group"][aria-label="Tile size scale"]');
    const tileWidths = () =>
      [...document.querySelectorAll("clipPath rect")].map((rect) => rect.getAttribute("width"));
    const linearWidths = tileWidths();

    const log = [...scaleGroup()!.querySelectorAll("button")].find(
      (button) => button.textContent?.trim() === "Log",
    )!;
    log.click();
    await tick();

    expect(usage.toggles.attribution.tileScale).toBe("log");
    expect(log.getAttribute("aria-pressed")).toBe("true");
    expect(tileWidths()).not.toEqual(linearWidths);

    usage.setAttributionView("list");
    await tick();
    expect(scaleGroup()).toBeNull();
    usage.setAttributionTileScale("linear");
    unmount(component);
  });

  it("attributes only output tokens when Output is selected", async () => {
    const summary = summaryWithAgents(["codex"]);
    summary.agentTotals[0]!.inputTokens = 750_000;
    summary.agentTotals[0]!.cacheCreationTokens = 125_000;
    summary.agentTotals[0]!.cacheReadTokens = 2_000_000;
    summary.agentTotals[0]!.outputTokens = 250_000;
    usage.summary = summary;
    usage.mode = "token";
    usage.setSelectedTokenTypes(["output"]);
    usage.toggles.attribution.groupBy = "agent";
    usage.toggles.attribution.view = "treemap";

    const component = mountPanel();
    await tick();

    expect(document.querySelector(".tile-value")?.textContent?.trim()).toBe("250.0K");
    unmount(component);
  });

  it("uses the supplied map for list, treemap, and rail colors", async () => {
    usage.summary = summaryWithModels();
    usage.toggles.attribution.groupBy = "model";
    usage.toggles.attribution.view = "list";
    const supplied = new Map([
      ["gpt-5.6-sol", solid("#123456")],
      ["claude-opus-5", solid("#abcdef")],
    ]);

    const component = mountPanel(supplied);
    await tick();

    const listColors = Array.from(document.querySelectorAll<HTMLElement>(".list-dot")).map(
      (dot) => dot.style.background,
    );
    expect(listColors).toEqual(["rgb(18, 52, 86)", "rgb(171, 205, 239)"]);

    usage.toggles.attribution.view = "treemap";
    await tick();
    const tileColors = Array.from(document.querySelectorAll<SVGRectElement>(".tile rect")).map(
      (tile) => tile.getAttribute("fill"),
    );
    const railColors = Array.from(document.querySelectorAll<HTMLElement>(".rail-dot")).map(
      (dot) => dot.style.background,
    );
    expect(tileColors).toEqual(["#123456", "#abcdef"]);
    expect(railColors).toEqual(["rgb(18, 52, 86)", "rgb(171, 205, 239)"]);
    unmount(component);
  });

  it("fills a patterned series with its pattern and shows it in the swatches", async () => {
    usage.summary = summaryWithModels();
    usage.toggles.attribution.groupBy = "model";
    usage.toggles.attribution.view = "treemap";
    const supplied = new Map<string, SeriesStyle>([
      ["gpt-5.6-sol", solid("#123456")],
      ["claude-opus-5", { ...solid("#abcdef"), fill: "hatch" }],
    ]);

    const component = mountPanel(supplied);
    await tick();

    const tiles = Array.from(document.querySelectorAll<SVGRectElement>(".tile rect"));
    expect(tiles[0]!.getAttribute("fill")).toBe("#123456");
    const patternRef = tiles[1]!.getAttribute("fill")!.match(/^url\(#(.+)\)$/)?.[1];
    const pattern = patternRef ? document.getElementById(patternRef) : null;
    expect(pattern?.tagName.toLowerCase()).toBe("pattern");
    expect(pattern?.querySelector("rect")?.getAttribute("fill")).toBe("#abcdef");

    const railStyles = Array.from(document.querySelectorAll<HTMLElement>(".rail-dot")).map(
      (dot) => dot.getAttribute("style") ?? "",
    );
    expect(railStyles[0]).not.toContain("gradient");
    expect(railStyles[1]).toContain("repeating-linear-gradient");
    expect(railStyles[1]).toContain("#abcdef");
    unmount(component);
  });

  it("uses aggregate-cost-ranked Matplotlib colors for model representations", async () => {
    settings.chartPalette = "matplotlib";
    usage.summary = summaryWithModels();
    usage.toggles.attribution.groupBy = "model";
    usage.toggles.attribution.view = "treemap";

    const component = mountPanel();
    await tick();

    const tileColors = Array.from(document.querySelectorAll<SVGRectElement>(".tile rect")).map(
      (tile) => tile.getAttribute("fill"),
    );
    const railColors = Array.from(document.querySelectorAll<HTMLElement>(".rail-dot")).map(
      (dot) => dot.style.background,
    );
    expect(tileColors).toEqual(["#3977a7", "#ef8a46"]);
    expect(railColors).toEqual(["rgb(57, 119, 167)", "rgb(239, 138, 70)"]);
    unmount(component);
  });
});

const topSessionForRemainder = (): DbTopSessionEntry => ({
  sessionId: "",
  displayName: "",
  project: "",
  agent: "",
  startedAt: "",
  inputTokens: 0,
  outputTokens: 0,
  cacheCreationTokens: 0,
  cacheReadTokens: 0,
  totalTokens: 0,
  cost: testMoney(1),
});

describe("AttributionPanel job groups", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    usage.backToProjects();
    usage.zoomRows = null;
    usage.summary = summaryWithDuplicateProjectLabels();
    usage.summary.projectTotals[0]!.project = "hermes-cron";
    usage.mergeKnownProjects(usage.summary.projectTotals, {});
    usage.excludedProjectKeys = "";
    usage.mode = "cost";
    usage.toggles.attribution.groupBy = "project";
    usage.toggles.attribution.view = "list";
  });
  afterEach(() => {
    usage.cancelInFlightReads();
    usage.backToProjects();
    usage.summary = null;
    usage.excludedProjectKeys = "";
    usageServiceMocks.getApiV1UsageTopSessions.mockResolvedValue([]);
    document.body.innerHTML = "";
    vi.restoreAllMocks();
  });

  it.each(["list", "treemap"] as const)(
    "labels a project with no name in the %s view",
    async (view) => {
      usage.toggles.attribution.view = view;
      const component = mountPanel();
      await tick();
      const labels = Array.from(
        document.querySelectorAll(".list-label, .rail-label"),
        (label) => label.textContent,
      );
      expect(labels).toEqual(["hermes-cron", "Unassigned project"]);
      await unmount(component);
    },
  );

  it("reports the analytics kind for a displayed project error", async () => {
    usage.selectedProjectKey = "pl1:sha256:first";
    usageServiceMocks.getApiV1UsageTopSessions.mockRejectedValueOnce(new Error("Project failed"));
    const component = mountPanel();
    try {
      await tick();
      document
        .querySelector<HTMLElement>(".list-row")!
        .dispatchEvent(new MouseEvent("dblclick", { bubbles: true }));
      await tick();
      await vi.waitFor(() => expect(usage.errors.zoom).toBe("Project failed"));
      await tick();
      expect(document.querySelector('[role="alert"]')?.textContent).toContain("Project failed");
      expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("analytics");
    } finally {
      await unmount(component);
    }
  });

  it.each(["with a summary", "after the summary fails on a date change"])(
    "keeps the zoom remainder %s",
    async (situation) => {
      const withSummary = situation === "with a summary";
      let component;
      if (withSummary) {
        component = mountPanel();
        await tick();
        document
          .querySelectorAll<HTMLElement>(".list-row")[0]!
          .dispatchEvent(new MouseEvent("dblclick", { bubbles: true }));
        expect(document.activeElement).toBe(document.querySelector(".attribution-panel"));
      } else {
        usage.applyDateRange("2024-02-01", "2024-02-29");
        usage.summary = null;
        usage.setOpenProject("pl1:sha256:first");
      }
      await vi.waitFor(() => expect(usage.loading.zoom).toBe(false));
      usage.zoomRows = [
        {
          ...topSessionForRemainder(),
          groupKey: "job-a",
          groupLabel: "Digest",
          cost: testMoney(2),
        },
        {
          ...topSessionForRemainder(),
          groupKey: "job-b",
          groupLabel: "Research",
          cost: testMoney(3),
        },
        topSessionForRemainder(),
      ];
      component ??= mountPanel();
      await tick();
      const rows = [...document.querySelectorAll<HTMLElement>(".list-row")];
      expect(rows.map((row) => row.querySelector(".list-cost")!.textContent?.trim())).toEqual([
        "$3.00",
        "$2.00",
        "$1.00",
      ]);
      expect(rows[2]!.querySelector(".list-label")!.textContent).toBe("Other");
      expect(rows[2]!.title).toBe("Other");
      expect(
        new Set(rows.map((row) => row.querySelector(".list-dot")?.getAttribute("style"))).size,
      ).toBe(1);
      if (!withSummary)
        expect(rows.map((row) => row.querySelector(".list-pct")!.textContent?.trim())).toEqual([
          "50.0%",
          "33.3%",
          "16.7%",
        ]);
      await unmount(component);
    },
  );

  const machineRows = ["a1b2c3d4-job", "e5f6a7b8-job", "digest"].flatMap((groupKey) =>
    ["host-a", "host-b"].map((machine) => ({
      groupKey,
      machine,
      groupLabel: groupKey === "digest" ? "Daily digest" : "Digest",
    })),
  );
  const machineLabels = [
    "Digest · a1b2c3d4 · host-a",
    "Digest · a1b2c3d4 · host-b",
    "Digest · e5f6a7b8 · host-a",
    "Digest · e5f6a7b8 · host-b",
    "Daily digest · host-a",
    "Daily digest · host-b",
  ];
  const machineTitles = [
    "Digest · a1b2c3d4-job · host-a",
    "Digest · a1b2c3d4-job · host-b",
    "Digest · e5f6a7b8-job · host-a",
    "Digest · e5f6a7b8-job · host-b",
    "Daily digest · digest · host-a",
    "Daily digest · digest · host-b",
  ];
  it.each<{
    name: string;
    view: "list" | "treemap";
    rows: Partial<DbTopSessionEntry>[];
    labels: string[];
    titles?: string[];
  }>([
    {
      name: "shows an unnamed job's ID",
      view: "list",
      rows: [{ groupKey: "digest", groupLabel: "", displayName: "digest" }],
      labels: ["digest"],
      titles: ["digest"],
    },
    {
      name: "shortens same-named job IDs",
      view: "list",
      rows: [
        { groupKey: "abcdef-job", groupLabel: "Daily digest" },
        { groupKey: "abcdef-other", groupLabel: "Daily digest" },
      ],
      labels: ["Daily digest · abcdef-j", "Daily digest · abcdef-o"],
    },
    {
      name: "hides the home hash in tooltips and shows it only for the same job in two homes",
      view: "list",
      rows: [
        { groupKey: "job-1:0a1b2c3d", groupLabel: "Digest" },
        { groupKey: "job-1:4e5f6a7b", groupLabel: "Digest" },
        { groupKey: "job-2:0a1b2c3d", groupLabel: "Backup" },
      ],
      labels: ["Digest · 0a1b2c3d", "Digest · 4e5f6a7b", "Backup"],
      titles: ["Digest · job-1", "Digest · job-1", "Backup · job-2"],
    },
    {
      name: "distinguishes same-named jobs on two machines in the list",
      view: "list",
      rows: machineRows,
      labels: machineLabels,
      titles: machineTitles,
    },
    {
      name: "distinguishes same-named jobs on two machines in the treemap rail",
      view: "treemap",
      rows: machineRows,
      labels: machineLabels,
      titles: machineTitles,
    },
    {
      name: "shortens full IDs for same-named ungrouped sessions",
      view: "list",
      rows: ["hermes:run-a", "augure-desktop:run-a"].map((sessionId) => ({
        groupKey: "",
        sessionId,
        displayName: "Repeated run",
      })),
      labels: ["Repeated run · hermes:r", "Repeated run · augure-d"],
    },
  ])("$name", async ({ view, rows: zoomRows, labels, titles }) => {
    usage.setOpenProject("pl1:sha256:first");
    await vi.waitFor(() => expect(usage.loading.zoom).toBe(false));
    usage.toggles.attribution.view = view;
    usage.zoomRows = zoomRows.map((row) => ({ ...topSessionForRemainder(), ...row }));
    const component = mountPanel();
    await tick();
    const rows = document.querySelectorAll<HTMLElement>(
      view === "list" ? ".list-row" : ".rail-row",
    );
    expect(
      Array.from(rows, (row) => row.querySelector(".list-label, .rail-label")!.textContent),
    ).toEqual(labels);
    if (titles) expect(Array.from(rows, (row) => row.title)).toEqual(titles);
    for (const row of rows) {
      expect(row.hasAttribute("role")).toBe(false);
      expect(row.hasAttribute("tabindex")).toBe(false);
      expect(row.hasAttribute("aria-pressed")).toBe(false);
    }
    rows[0]!.click();
    expect(usage.zoomedProject?.key).toBe("pl1:sha256:first");
    await unmount(component);
  });

  it.each(["button", "Escape", "Backspace"])(
    "returns focus to the open project's row after %s Back",
    async (action) => {
      usage.summary!.projectTotals[1]!.project = "Project B";
      usage.selectedProjectKey = "pl1:sha256:second";
      const component = mountPanel();
      await tick();
      const projectRow = () =>
        [...document.querySelectorAll<HTMLElement>(".list-row")].find(
          (row) => row.querySelector(".list-label")!.textContent === "Project B",
        );
      projectRow()!.dispatchEvent(new MouseEvent("dblclick", { bubbles: true }));
      await vi.waitFor(() => expect(usage.loading.zoom).toBe(false));
      await tick();
      expect(usage.zoomedProject?.key).toBe("pl1:sha256:second");
      if (action !== "button") {
        // A key that a control in the panel already used does not leave the project.
        const focused = document.activeElement!;
        focused.addEventListener("keydown", (event) => event.preventDefault(), { once: true });
        focused.dispatchEvent(
          new KeyboardEvent("keydown", { key: action, bubbles: true, cancelable: true }),
        );
        await tick();
        expect(usage.zoomedProject?.key).toBe("pl1:sha256:second");
        expect(document.activeElement).toBe(focused);
      }
      if (action === "button") {
        const back = [
          ...document.querySelectorAll<HTMLButtonElement>(".attribution-panel button"),
        ].find((button) => button.textContent?.trim() === "← All projects")!;
        back.focus();
        back.click();
      } else {
        document.activeElement!.dispatchEvent(
          new KeyboardEvent("keydown", { key: action, bubbles: true, cancelable: true }),
        );
      }
      await vi.waitFor(() => expect(usage.zoomedProject).toBeNull());
      await vi.waitFor(() => expect(document.activeElement).toBe(projectRow()));
      await unmount(component);
    },
  );

  it("does not call an open project empty while its refresh is failing", async () => {
    usage.setOpenProject("pl1:sha256:first");
    await vi.waitFor(() => expect(usage.loading.zoom).toBe(false));
    await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
    usage.zoomRows = [];
    usage.errors.zoom = "zoom refresh failed";
    try {
      const component = mountPanel();
      await tick();

      expect(document.querySelector('[role="alert"]')?.textContent).toContain(
        "zoom refresh failed",
      );
      expect(document.body.textContent).not.toContain("No data for this period");
      unmount(component);
    } finally {
      usage.errors.zoom = null;
    }
  });

  it("defers empty conclusions while totals catch up", async () => {
    const catchingUp = vi.spyOn(usage, "catchingUp", "get").mockReturnValue(true);
    usage.summary = summaryWithAgents([]);
    const summaryPanel = mountPanel();
    await tick();
    expect(document.body.textContent).not.toContain("No data for this period");
    catchingUp.mockReturnValue(false);
    usage.summary = summaryWithAgents([]);
    await tick();
    expect(document.querySelector(".empty")?.textContent).toBe("No data for this period");
    unmount(summaryPanel);
  });

  it.each(["switching attribution dimensions", "the project leaving the refreshed summary"])(
    "handles zoom after %s",
    async (event) => {
      usage.setOpenProject("pl1:sha256:first");
      await vi.waitFor(() => expect(usage.loading.zoom).toBe(false));
      const switching = event === "switching attribution dimensions";
      if (!switching) {
        await vi.waitFor(() => expect(usage.isQuerying).toBe(false));
        usage.zoomRows = [];
        usage.summary = summaryWithAgents([]);
      }
      const component = mountPanel();
      await tick();
      if (switching) {
        [...document.querySelectorAll<HTMLButtonElement>("button")]
          .find((button) => button.textContent?.trim() === "Agent")!
          .click();
        expect(usage.zoomedProject).toBeNull();
      } else {
        expect(document.querySelector(".panel-header")?.textContent).toContain("hermes-cron");
        expect(document.querySelector(".empty")?.textContent).toBe("No data for this period");
      }
      unmount(component);
    },
  );
});

function summaryWithBranches(): UsageSummaryResponse {
  const summary = summaryWithAgents([]);
  summary.branchTotals = [
    {
      project_key: "pl1:sha256:alpha",
      project: "alpha",
      branch: "main",
      inputTokens: 60,
      outputTokens: 30,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(8),
    },
    {
      project_key: "pl1:sha256:alpha",
      project: "alpha",
      branch: "dev",
      inputTokens: 40,
      outputTokens: 20,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      cost: testMoney(4),
    },
  ];
  return summary;
}

function manyBranches(count: number, cost: (index: number) => number) {
  return Array.from({ length: count }, (_, index) => ({
    project_key: `pl1:sha256:${index}`,
    project: `project-${index}`,
    branch: `branch-${index}`,
    inputTokens: index,
    outputTokens: 0,
    cacheCreationTokens: 0,
    cacheReadTokens: 0,
    cost: testMoney(cost(index)),
  }));
}

describe("AttributionPanel branch mode", () => {
  beforeEach(() => {
    usage.summary = summaryWithBranches();
    usage.toggles.attribution.groupBy = "branch";
    usage.toggles.attribution.view = "list";
  });

  afterEach(() => {
    usage.summary = null;
    usage.attributionSummary = null;
    usage.toggles.attribution.groupBy = "project";
    usage.focusedBranch = null;
    document.body.innerHTML = "";
    vi.restoreAllMocks();
  });

  it("shows fully unattributed usage instead of an empty branch panel", async () => {
    usage.summary!.branchTotals = [];
    vi.spyOn(usage, "fetchAll").mockResolvedValue();
    const component = mountPanel();
    await tick();

    expect(document.querySelector(".empty")).toBeNull();
    const row = document.querySelector<HTMLElement>(".list-row");
    expect(row?.textContent).toContain("Unattributed");
    expect(row?.textContent).toContain("$12.00");
    expect(row?.textContent).toContain("100.0%");
    row?.click();
    expect(usage.focusedBranch).toBeNull();
    unmount(component);
  });

  it("includes the unattributed remainder in branch percentages", async () => {
    usage.summary!.branchTotals = [usage.summary!.branchTotals[0]!];
    const component = mountPanel();
    await tick();

    const rows = Array.from(document.querySelectorAll<HTMLElement>(".list-row")).map((row) =>
      row.textContent?.replace(/\s+/g, " ").trim(),
    );
    expect(rows).toEqual(["1 alpha/main 66.7% $8.00", "2 Unattributed 33.3% $4.00"]);
    unmount(component);
  });

  it("focuses the clicked branch row", async () => {
    vi.spyOn(usage, "fetchAll").mockResolvedValue();
    const component = mountPanel();
    await tick();

    const row = Array.from(document.querySelectorAll<HTMLDivElement>(".list-row")).find((r) =>
      r.textContent?.includes("alpha/dev"),
    );
    expect(row).toBeTruthy();
    row?.click();
    await tick();

    expect(usage.focusedBranch).toEqual({
      token: branchFilterToken("pl1:sha256:alpha", "dev"),
      projectKey: "pl1:sha256:alpha",
      label: "alpha/dev",
    });
    unmount(component);
  });

  it("marks selected branch rows as pressed and dims the rest", async () => {
    usage.focusedBranch = {
      token: branchFilterToken("pl1:sha256:alpha", "dev"),
      projectKey: "pl1:sha256:alpha",
      label: "alpha/dev",
    };
    const component = mountPanel();
    await tick();

    const rows = Array.from(document.querySelectorAll<HTMLDivElement>(".list-row"));
    const dev = rows.find((r) => r.textContent?.includes("alpha/dev"));
    const main = rows.find((r) => r.textContent?.includes("alpha/main"));
    expect(dev?.getAttribute("aria-pressed")).toBe("true");
    expect(dev?.classList.contains("dimmed")).toBe(false);
    expect(main?.getAttribute("aria-pressed")).toBe("false");
    expect(main?.classList.contains("dimmed")).toBe(true);
    unmount(component);
  });

  it("names the largest branches and sums the rest into one Other row", async () => {
    // Six branches costing 6, 5, ... 1 under a limit of four rows: the three
    // largest are named and the other three (3 + 2 + 1) fold into one row.
    usage.summary!.branchTotals = manyBranches(6, (index) => 6 - index);
    usage.summary!.totals.totalCost = testMoney(21);
    vi.spyOn(usage, "fetchAll").mockResolvedValue();

    const component = mountPanel(undefined, 4);
    await tick();

    const rows = Array.from(document.querySelectorAll<HTMLElement>(".list-row"));
    expect(rows).toHaveLength(4);
    expect(rows[0]!.textContent).toContain("project-0/branch-0");
    expect(rows[2]!.textContent).toContain("project-2/branch-2");
    const other = rows[3]!;
    expect(other.textContent).toContain("Other");
    expect(other.textContent).toContain(formatMoney(testMoney(6)));
    expect(other.getAttribute("role")).toBeNull();
    other.click();
    expect(usage.focusedBranch).toBeNull();

    rows[2]!.click();
    expect(usage.focusedBranch?.token).toBe(branchFilterToken("pl1:sha256:2", "branch-2"));
    unmount(component);
  });

  it("aggregates omitted rows into a non-interactive Other tile", async () => {
    usage.summary!.totals.totalCost = testMoney(80);
    usage.summary!.branchTotals = manyBranches(41, (index) => (index < 39 ? 2 : 1));
    usage.toggles.attribution.view = "treemap";
    vi.spyOn(usage, "fetchAll").mockResolvedValue();

    const component = mountPanel();
    await tick();

    const tiles = document.querySelectorAll<SVGGElement>("g.tile");
    expect(tiles).toHaveLength(40);
    const otherTile = Array.from(tiles).find(
      (tile) => tile.querySelector("title")?.textContent === "Other",
    );
    expect(otherTile).toBeDefined();
    expect(otherTile?.getAttribute("role")).toBeNull();
    expect(otherTile?.getAttribute("tabindex")).toBeNull();

    const otherRect = otherTile?.querySelector("rect");
    const area =
      Number(otherRect?.getAttribute("width")) * Number(otherRect?.getAttribute("height"));
    expect(area / (600 * 260)).toBeCloseTo(2 / 80, 2);

    otherTile?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    expect(usage.focusedBranch).toBeNull();
    await unmount(component);
  });
});

describe("AttributionPanel unpriced rows", () => {
  const cost = { inputTokens: 40, outputTokens: 20, cacheCreationTokens: 0, cacheReadTokens: 0 };

  function amounts(rowSelector: string, costSelector: string) {
    return [...document.querySelectorAll(rowSelector)].map((row) =>
      row.querySelector(costSelector)!.textContent!.trim(),
    );
  }

  it("reads Unpriced only for a zero-cost unpriced model", async () => {
    const summary = summaryWithModels();
    summary.modelTotals[1] = { ...summary.modelTotals[1]!, model: "group", cost: testMoney(0) };
    summary.modelTotals.push({ ...summary.modelTotals[1]!, model: "free-model" });
    // The summary list has the raw name; only the day rows carry the group's.
    summary.unpricedModels = ["raw-name"];
    // gpt-5.6-sol is flagged too: some of its cost is known, so it keeps it.
    summary.daily = [
      {
        date: "2024-01-01",
        ...cost,
        totalCost: testMoney(8),
        modelsUsed: [],
        projectBreakdowns: [],
        agentBreakdowns: [],
        branchBreakdowns: [],
        machineBreakdowns: [],
        modelBreakdowns: ["group", "gpt-5.6-sol"].map((modelName) => ({
          ...cost,
          modelName,
          cost: testMoney(modelName === "gpt-5.6-sol" ? 8 : 0),
          unpriced: true,
        })),
      },
    ];
    usage.summary = summary;
    usage.toggles.attribution.groupBy = "model";
    usage.toggles.attribution.view = "list";
    const component = mountPanel();
    await tick();

    expect(amounts(".list-row", ".list-cost")).toEqual([
      formatMoney(testMoney(8)),
      "Unpriced",
      formatMoney(testMoney(0)),
    ]);
    const unpriced = document.querySelectorAll(".list-row")[1]!;
    expect(unpriced.querySelector(".list-pct")!.textContent!.trim()).toBe("");
    expect(unpriced.querySelector<HTMLElement>(".list-bar-fill")!.style.width).toBe("0%");
    await unmount(component);
  });

  it.each(["project", "agent", "branch"] as const)(
    "reads Unpriced for a zero-cost unpriced %s row",
    async (groupBy) => {
      const summary = summaryWithAgents([]);
      const rows = [
        { ...cost, cost: testMoney(12) },
        { ...cost, cost: testMoney(0), unpriced: true },
      ];
      summary.projectTotals = rows.map((row, i) => ({
        ...row,
        project_key: `p${i}`,
        project: `p${i}`,
      }));
      summary.agentTotals = rows.map((row, i) => ({ ...row, agent: `a${i}` }));
      summary.branchTotals = rows.map((row, i) => ({
        ...row,
        project_key: "p",
        project: "p",
        branch: `b${i}`,
      }));
      usage.summary = summary;
      usage.toggles.attribution.groupBy = groupBy;
      usage.toggles.attribution.view = "list";
      const component = mountPanel();
      await tick();

      expect(amounts(".list-row", ".list-cost")).toEqual([formatMoney(testMoney(12)), "Unpriced"]);
      await unmount(component);
    },
  );

  it("draws no treemap tile for a row without an amount", async () => {
    const summary = summaryWithAgents(["priced", "missing"]);
    summary.agentTotals[1] = { ...summary.agentTotals[1]!, cost: testMoney(0), unpriced: true };
    usage.summary = summary;
    usage.toggles.attribution.groupBy = "agent";
    usage.toggles.attribution.view = "treemap";
    const component = mountPanel();
    await tick();

    expect(
      [...document.querySelectorAll("g.tile title")].map((title) => title.textContent),
    ).toEqual([expect.stringContaining("priced")]);
    expect(amounts(".rail-row", ".rail-cost")).toEqual([formatMoney(testMoney(8)), "Unpriced"]);
    await unmount(component);
  });

  it("reads Unpriced for a zero-cost unpriced session in an opened project", async () => {
    usage.summary = summaryWithDuplicateProjectLabels();
    const session = {
      ...cost,
      agent: "claude",
      project: "demo",
      startedAt: "2024-01-01T00:00:00Z",
      totalTokens: 60,
    };
    usageServiceMocks.getApiV1UsageTopSessions.mockResolvedValue([
      { ...session, sessionId: "known", displayName: "Known", cost: testMoney(8) },
      {
        ...session,
        sessionId: "missing",
        displayName: "Missing",
        cost: testMoney(0),
        unpriced: true,
      },
    ]);
    usage.toggles.attribution.groupBy = "project";
    usage.toggles.attribution.view = "list";
    const component = mountPanel();
    await tick();
    usage.selectedProjectKey = "pl1:sha256:first";
    usage.setOpenProject("pl1:sha256:first");
    await vi.waitFor(() =>
      expect(amounts(".list-row", ".list-cost")).toEqual([formatMoney(testMoney(8)), "Unpriced"]),
    );
    await unmount(component);
  });
});
