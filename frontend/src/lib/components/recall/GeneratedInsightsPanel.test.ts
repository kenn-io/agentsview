import { reportErrorShown } from "../../utils/telemetry.js";
import type { InsightTask } from "../../stores/insights.svelte.js";
vi.mock("../../utils/telemetry.js", () => ({ reportErrorShown: vi.fn() }));
// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { router } from "../../stores/router.svelte.js";
import { ui } from "../../stores/ui.svelte.js";

const mocks = vi.hoisted(() => ({
  cancelInFlightReads: vi.fn(),
  deleteItem: vi.fn(),
  downloadInsightExport: vi.fn().mockResolvedValue(undefined),
  generate: vi.fn(),
  load: vi.fn().mockResolvedValue(undefined),
  refreshFilterOptions: vi.fn(),
  select: vi.fn(),
  selectTask: vi.fn(),
}));

const state = vi.hoisted(() => {
  const selectedItem = {
    id: 42,
    type: "llm_canned",
    kind: "prompt_maturity_review",
    date_from: "2026-07-01",
    date_to: "2026-07-31",
    project: "agentsview",
    agent: "claude",
    model: "local-model",
    content: "# Generated report",
    created_at: "2026-08-01T12:00:00Z",
  };
  return {
    serverVersion: { read_only: false, insight_generation_available: true },
    sessions: {
      filters: { includeOneShot: true },
      agents: [] as Array<{ name: string; session_count: number }>,
      projects: [],
      refreshFilterOptions: mocks.refreshFilterOptions,
    },
    store: {
      dateFrom: "2026-07-01",
      dateTo: "2026-07-31",
      project: "agentsview",
      sessionAgent: "codex",
      automatedScope: "human",
      cannedKind: "prompt_maturity_review",
      agent: "claude",
      promptText: "Focus on verification",
      items: [selectedItem],
      tasks: [],
      loading: false,
      error: null as string | null,
      selectedId: 42 as number | null,
      selectedTaskId: null as string | null,
      routeInsightId: null as number | null,
      selectedItem: selectedItem as typeof selectedItem | undefined,
      selectedTask: undefined as InsightTask | undefined,
      cancelInFlightReads: mocks.cancelInFlightReads,
      deleteItem: mocks.deleteItem,
      dismissTask: vi.fn(),
      generate: mocks.generate,
      load: mocks.load,
      retryTask: vi.fn(),
      select: mocks.select,
      selectTask: mocks.selectTask,
      setAgent: vi.fn(),
      setAutomatedScope: vi.fn(),
      setCannedKind: vi.fn(),
      setDateFrom: vi.fn(),
      setDateTo: vi.fn(),
      setProject: vi.fn(),
      setSessionAgent: vi.fn(),
      setType: vi.fn(),
    },
  };
});
const savedInsight = state.store.items[0]!;

vi.mock("../../stores/insights.svelte.js", async () => {
  const { SvelteMap } = await import("svelte/reactivity");
  const selected = new SvelteMap<string, unknown>();
  for (const key of ["selectedId", "selectedTask", "selectedTaskId"]) {
    Object.defineProperty(state.store, key, {
      get: () => selected.get(key),
      set: (value: unknown) => {
        selected.set(key, value);
      },
    });
  }
  return { insights: state.store };
});

vi.mock("../../stores/sessions.svelte.js", () => ({
  sessions: state.sessions,
}));

vi.mock("../../stores/sync.svelte.js", () => ({
  sync: {
    serverVersion: state.serverVersion,
    stats: { earliest_session: "2026-01-01T00:00:00Z" },
  },
}));

vi.mock("../../api/client.js", () => ({
  downloadInsightExport: mocks.downloadInsightExport,
}));

vi.mock("../../utils/markdown.js", () => ({
  renderMarkdown: (content: string) => content,
  loadAssetImages: () => ({ destroy() {} }),
}));

// @ts-ignore
import GeneratedInsightsPanel from "./GeneratedInsightsPanel.svelte";

describe("GeneratedInsightsPanel", () => {
  let component: ReturnType<typeof mount> | undefined;

  beforeEach(() => {
    vi.clearAllMocks();
    state.serverVersion.insight_generation_available = true;
    state.serverVersion.read_only = false;
    router.route = "recall";
    router.params = { tab: "generated" };
    state.store.items = [savedInsight];
    state.store.selectedTask = undefined;
    state.store.selectedId = 42;
    state.store.routeInsightId = null;
    state.store.selectedItem = state.store.items[0]!;
    state.sessions.agents = [];
    state.sessions.filters.includeOneShot = true;
    state.store.automatedScope = "human";
    ui.activeModal = null;
  });

  afterEach(async () => {
    if (component) await unmount(component);
    component = undefined;
    document.body.innerHTML = "";
    router.params = {};
  });

  it("counts a retry failure with the same task ID", async () => {
    const failed = { clientId: "task-a", status: "error", error: "Failed" } as InsightTask;
    state.store.selectedTask = failed;
    state.store.selectedTaskId = "task-a";
    state.store.retryTask.mockImplementation(() => {
      state.store.selectedTask = { ...failed, status: "generating", error: null };
    });
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("insight");
    document.querySelector<HTMLButtonElement>(".generated-actions button")!.click();
    await tick();
    state.store.selectedTask = { ...failed };
    await tick();
    expect(reportErrorShown).toHaveBeenCalledTimes(2);
    state.store.selectedTask = { ...failed };
    await tick();
    expect(reportErrorShown).toHaveBeenCalledTimes(2);
    state.store.selectedTaskId = "task-b";
    state.store.selectedTask = { ...failed, clientId: "task-b" };
    await tick();
    mocks.select.mockImplementation(() => (state.store.selectedTask = undefined));
    document.querySelector<HTMLButtonElement>(".generated-list button")!.click();
    await tick();
    state.store.selectedTask = failed;
    await tick();
    expect(reportErrorShown).toHaveBeenCalledTimes(4);
  });

  it("shows a failed archive read with Retry instead of the empty archive", async () => {
    const items = state.store.items;
    state.store.items = [];
    state.store.selectedId = null as unknown as number;
    state.store.error = "insights table missing";
    try {
      component = mount(GeneratedInsightsPanel, { target: document.body });
      await tick();

      const alert = document.querySelector('[role="alert"]')!;
      expect(alert.textContent).toContain("insights table missing");
      expect(document.body.textContent).not.toContain("No generated insights saved.");
      expect(reportErrorShown).toHaveBeenCalledWith("insight");

      mocks.load.mockClear();
      alert.querySelector<HTMLButtonElement>("button")!.click();
      expect(mocks.load).toHaveBeenCalledOnce();
    } finally {
      state.store.items = items;
      state.store.error = null;
    }
  });

  it("shows every input that scopes a generated report", async () => {
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    const text = document.body.textContent ?? "";
    for (const label of [
      "Date range",
      "Project",
      "Session agent",
      "Session scope",
      "Template",
      "Generator",
      "Optional focus",
    ]) {
      expect(text).toContain(label);
    }
  });

  it("shows and applies the single-turn exclusion when generating", async () => {
    state.sessions.filters.includeOneShot = false;
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    const actions = document.querySelector(".scope-actions")!;
    expect(actions.textContent).toContain("Single-turn hidden");
    actions.querySelector("button")!.click();
    expect(mocks.generate).toHaveBeenCalledWith(false);
  });

  it.each([
    ["all", "Single-turn human sessions hidden"],
    ["automated", ""],
  ])("describes the single-turn filter for %s sessions", async (scope, notice) => {
    state.sessions.filters.includeOneShot = false;
    state.store.automatedScope = scope;
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    expect(document.querySelector(".scope-actions p")?.textContent?.trim() ?? "").toBe(notice);
  });

  it("does not reorder the shared session agent list", async () => {
    state.sessions.agents = [
      { name: "codex", session_count: 5 },
      { name: "claude", session_count: 8 },
    ];

    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    expect(state.sessions.agents.map((agent) => agent.name)).toEqual(["codex", "claude"]);
  });

  it("disables generation when a writable server denies the capability", async () => {
    state.serverVersion.insight_generation_available = false;
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    const generate = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Generate",
    );
    expect(generate).toBeDefined();
    expect(generate!.disabled).toBe(true);
    generate!.click();
    expect(mocks.generate).not.toHaveBeenCalled();
    // The reason sits beside the button and describes it.
    const reason = document.getElementById(generate!.getAttribute("aria-describedby")!);
    expect(reason?.textContent?.trim()).toBe("Insight generation is unavailable for this archive");
  });

  it("explains a read-only archive beside the disabled Generate button", async () => {
    state.serverVersion.insight_generation_available = false;
    state.serverVersion.read_only = true;
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    const generate = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Generate",
    );
    expect(generate!.disabled).toBe(true);
    const reason = document.getElementById(generate!.getAttribute("aria-describedby")!);
    expect(reason?.textContent?.trim()).toBe(
      "This archive is read-only, so new reports can't be generated here.",
    );
  });

  it("shows no unavailable reason while generation is available", async () => {
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    const generate = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Generate",
    );
    expect(generate!.disabled).toBe(false);
    expect(generate!.hasAttribute("aria-describedby")).toBe(false);
    expect(document.querySelector(".generate-reason")).toBeNull();
  });

  it("generates from the scope retained in the insights store", async () => {
    router.params = { tab: "generated", insight: "3" };
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    const generate = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Generate",
    );
    expect(generate).toBeDefined();
    generate!.click();

    expect(state.store.setType).toHaveBeenCalledWith("llm_canned");
    expect(mocks.generate).toHaveBeenCalledOnce();
    // A linked report still loading must not replace the run's result.
    expect(router.params).toEqual({ tab: "generated" });
  });

  it("keeps the link to the report on screen while generating", async () => {
    router.params = { tab: "generated", insight: "42" };
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    Array.from(document.querySelectorAll<HTMLButtonElement>("button"))
      .find((button) => button.textContent?.trim() === "Generate")!
      .click();

    expect(mocks.generate).toHaveBeenCalledOnce();
    expect(router.params).toEqual({ tab: "generated", insight: "42" });
  });

  it("writes selected reports to the Generated insights deep link", async () => {
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    const report = Array.from(
      document.querySelectorAll<HTMLButtonElement>(".generated-list button"),
    ).find((button) => button.textContent?.includes("agentsview"));
    expect(report).toBeDefined();
    report!.click();
    await tick();

    expect(mocks.select).toHaveBeenCalledWith(42);
    expect(router.params).toEqual({ tab: "generated", insight: "42" });
  });

  it.each([
    ["a new report", 43, { tab: "generated", insight: "43" }],
    ["a failed generation", null, { tab: "generated" }],
  ])("moves the link along to %s", async (_, selectedId, params) => {
    router.params = { tab: "generated", insight: "42" };
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    state.store.selectedId = selectedId;
    await tick();

    expect(router.params).toEqual(params);
    expect(mocks.select).not.toHaveBeenCalled();
  });

  it("keeps a newer report when a rebuilt panel sees the old link", async () => {
    router.params = { tab: "generated", insight: "42" };
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    await unmount(component);

    state.store.selectedId = 43;
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    expect(router.params).toEqual({ tab: "generated", insight: "43" });
    expect(mocks.select).not.toHaveBeenCalled();
  });

  it("keeps export, publish, and delete actions available for saved reports", async () => {
    const setPublishTarget = vi.spyOn(ui, "setPublishTarget");
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();

    const buttons = Array.from(document.querySelectorAll<HTMLButtonElement>("button"));
    buttons.find((button) => button.textContent?.trim() === "Export")!.click();
    buttons.find((button) => button.textContent?.trim() === "Publish")!.click();
    buttons.find((button) => button.ariaLabel === "Delete generated insight")!.click();
    await tick();

    expect(mocks.downloadInsightExport).toHaveBeenCalledWith(42);
    expect(setPublishTarget).toHaveBeenCalledWith({ kind: "insight", id: 42 });
    expect(mocks.deleteItem).toHaveBeenCalledWith(42);
    expect(router.params).toEqual({ tab: "generated" });
  });

  it("renders canned reports as Markdown and routes tool-effectiveness reports to their view", async () => {
    state.store.selectedItem = {
      ...state.store.items[0]!,
      schema_version: "llm_insight.v1",
      structured_json: JSON.stringify({
        schema_version: "llm_insight.v1",
        summary: "s",
        recommendations: [],
      }),
    } as typeof state.store.selectedItem;
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    expect(document.querySelector("[data-testid=tool-effectiveness-unavailable]")).toBeNull();
    expect(document.querySelector(".generated-detail .markdown-body")?.textContent).toContain(
      "# Generated report",
    );
    expect(document.querySelector(".tool-effectiveness-report")).toBeNull();
    await unmount(component);

    state.store.selectedItem = {
      ...state.store.items[0]!,
      type: "tool_effectiveness",
      kind: "",
      content: "saved tool report",
    };
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    expect(document.querySelector("[data-testid=tool-effectiveness-unavailable]")).not.toBeNull();
    expect(document.body.textContent).toContain("saved tool report");
    expect(document.querySelector(".generated-badge")?.textContent?.trim()).toBe(
      "Tool Effectiveness",
    );
    expect(document.body.textContent).not.toContain("calls judged");
    await unmount(component);

    state.store.selectedItem = {
      ...state.store.items[0]!,
      type: "tool_effectiveness",
      kind: "",
      schema_version: "tool_effectiveness.v1",
      structured_json: JSON.stringify({
        session_id: "s1",
        call_count: 1234,
        conclusions: [{ assessment: "helped", text: "Read found it", ordinals: [1], calls: [] }],
        omissions: [],
      }),
    } as typeof state.store.selectedItem;
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    expect(document.querySelector(".tool-effectiveness-report")).not.toBeNull();
    const chips = [...document.querySelectorAll(".generated-meta-chip")].map((c) =>
      c.textContent?.trim(),
    );
    expect(chips).toContain("1.2K calls judged");
  });

  it("cancels archive reads without canceling generation tasks", async () => {
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
    await unmount(component);
    component = undefined;

    expect(mocks.cancelInFlightReads).toHaveBeenCalledOnce();
  });
});
