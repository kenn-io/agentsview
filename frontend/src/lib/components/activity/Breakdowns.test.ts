// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
vi.mock("../../feature-flags.js", () => ({
  PROJECT_MAPPING_WORKSPACE_ENABLED: true,
}));
import Breakdowns from "./Breakdowns.svelte";
import { router } from "../../stores/router.svelte.js";
import type { Report } from "../../api/types.js";
import { testMoney } from "../../test/money.js";
import { BRANCH_TOKEN_SEP } from "../../branchFilters.js";

function makeReport(): Report {
  return {
    peak: { agents: 0, at: null },
    interactive_peak: { agents: 0, at: null },
    subagent_peak: { agents: 0, at: null },
    automated_peak: { agents: 0, at: null },
    totals: {
      active_minutes: 0,
      idle_minutes: 0,
      agent_minutes: 0,
      sessions: 0,
      untimed_sessions: 0,
      distinct_projects: 0,
      distinct_models: 0,
      output_tokens: 0,
      cost: testMoney(0),
      subagent_agent_minutes: 0,
      automated_agent_minutes: 0,
      interactive_agent_minutes: 0,
      subagent_cost: testMoney(0),
      automated_cost: testMoney(0),
      interactive_cost: testMoney(0),
      automated_sessions: 0,
      subagent_sessions: 0,
      interactive_sessions: 0,
    },
    partial: false,
    as_of: null,
    timezone: "UTC",
    range_start: "2026-06-16T00:00:00Z",
    range_end: "2026-06-17T00:00:00Z",
    bucket_unit: "minute",
    effective_end: "2026-06-17T00:00:00Z",
    bucket_seconds: 300,
    bucket_count: 0,
    elapsed_bucket_count: 0,
    buckets: [],
    by_project: [
      {
        key: "alpha",
        project_key: "pl1:sha256:alpha",
        agent_minutes: 30,
        cost: testMoney(6),
        interactive_agent_minutes: 15,
        subagent_agent_minutes: 5,
        automated_agent_minutes: 10,
        interactive_cost: testMoney(3),
        subagent_cost: testMoney(1),
        automated_cost: testMoney(2),
      },
      {
        key: "beta",
        project_key: "pl1:sha256:beta",
        agent_minutes: 10,
        cost: testMoney(0),
        interactive_agent_minutes: 10,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(0),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
    ],
    by_model: [],
    by_agent: [],
    by_branch: [],
    by_session: [],
    sessions_total: 0,
    projects: {},
  } as Report;
}

describe("Breakdowns", () => {
  afterEach(() => {
    document.body.innerHTML = "";
  });

  it("shows a tooltip with the key and share-of-total on bar hover", async () => {
    const target = document.createElement("div");
    document.body.appendChild(target);
    const c = mount(Breakdowns, { target, props: { report: makeReport() } });
    await tick();
    const row = target.querySelector(".bar-row") as HTMLElement; // first project row = alpha (30 of 40)
    expect(row).toBeTruthy();
    row.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();
    const tip = target.querySelector(".tooltip");
    expect(tip).toBeTruthy();
    expect(tip!.textContent).toContain("alpha");
    expect(tip!.textContent).toContain("75%");
    row.dispatchEvent(new MouseEvent("mouseleave", { bubbles: true }));
    await tick();
    expect(target.querySelector(".tooltip")).toBeNull();
    unmount(c);
    target.remove();
  });

  it("names each bar with the tooltip's details for screen readers", async () => {
    const target = document.createElement("div");
    document.body.appendChild(target);
    const c = mount(Breakdowns, { target, props: { report: makeReport() } });
    await tick();
    const row = target.querySelector(".bar-row") as HTMLElement;
    const bar = row.querySelector('[role="img"]');
    row.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();
    const tip = target.querySelector(".tooltip")!.textContent!.trim();
    expect(bar?.getAttribute("aria-label")).toBe(tip);
    expect(tip).toContain("75%");
    expect(row.closest('[role="list"]')).not.toBeNull();
    unmount(c);
    target.remove();
  });

  it("stacks three disjoint classes for minutes and cost and shows each contribution", async () => {
    const target = document.createElement("div");
    document.body.appendChild(target);
    const c = mount(Breakdowns, { target, props: { report: makeReport() } });
    await tick();
    // First project row = alpha (15 interactive + 5 subagent + 10 automated minutes).
    const row = target.querySelector(".bar-row") as HTMLElement;
    const interactive = row.querySelector(".bar-seg.interactive") as HTMLElement;
    const automated = row.querySelector(".bar-seg.automated") as HTMLElement;
    const subagent = row.querySelector(".bar-seg.subagent") as HTMLElement;
    expect(interactive).toBeTruthy();
    expect(automated).toBeTruthy();
    expect(subagent).toBeTruthy();
    const width = (el: HTMLElement) => Number.parseFloat(el.style.width);
    expect(width(interactive)).toBeCloseTo(50);
    expect(width(subagent)).toBeCloseTo(100 / 6);
    expect(width(automated)).toBeCloseTo(100 / 3);

    row.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();
    const tip = target.querySelector(".tooltip");
    expect(tip!.textContent).toContain("int 15");
    expect(tip!.textContent).toContain("sub 5");
    expect(tip!.textContent).toContain("auto 10");
    const cost = [...target.querySelectorAll<HTMLButtonElement>(".metric-btn")].find(
      (button) => button.textContent?.trim() === "Cost",
    )!;
    cost.click();
    await tick();
    const costRow = target.querySelector(".bar-row") as HTMLElement;
    expect(width(costRow.querySelector(".bar-seg.subagent")!)).toBeCloseTo(100 / 6);
    costRow.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    await tick();
    expect(target.querySelector(".tooltip")?.textContent).toContain(
      "int $3.00 / sub $1.00 / auto $2.00",
    );
    unmount(c);
    target.remove();
  });

  it("filters cost-only rows from the default agent-minutes view", async () => {
    const report = makeReport();
    // The backend emits rows with cost but zero agent-minutes for untimed
    // usage; they must not render as empty "0" bars in the minutes view.
    report.by_project = [
      {
        key: "timed",
        agent_minutes: 30,
        cost: testMoney(1),
        interactive_agent_minutes: 30,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(1),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
      {
        key: "costonly",
        agent_minutes: 0,
        cost: testMoney(5),
        interactive_agent_minutes: 0,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(5),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
    ] as Report["by_project"];
    const target = document.createElement("div");
    document.body.appendChild(target);
    const c = mount(Breakdowns, { target, props: { report } });
    await tick();
    const labels = [...target.querySelectorAll(".bar-label")].map(
      (el) => el.textContent?.trim() ?? "",
    );
    expect(labels).toContain("timed");
    expect(labels).not.toContain("costonly");
    unmount(c);
    target.remove();
  });

  it("switches to cost, revealing cost-only rows ranked by cost", async () => {
    const report = makeReport();
    report.by_project = [
      {
        key: "timed",
        agent_minutes: 30,
        cost: testMoney(1),
        interactive_agent_minutes: 30,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(1),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
      {
        key: "costonly",
        agent_minutes: 0,
        cost: testMoney(5),
        interactive_agent_minutes: 0,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(5),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
    ] as Report["by_project"];
    const target = document.createElement("div");
    document.body.appendChild(target);
    const c = mount(Breakdowns, { target, props: { report } });
    await tick();
    const costBtn = [...target.querySelectorAll(".metric-btn")].find(
      (b) => b.textContent?.trim() === "Cost",
    ) as HTMLButtonElement | undefined;
    expect(costBtn).toBeTruthy();
    costBtn!.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    await tick();
    const labels = [...target.querySelectorAll(".bar-label")].map(
      (el) => el.textContent?.trim() ?? "",
    );
    // The cost-only row appears and outranks the lower-cost timed row.
    expect(labels[0]).toBe("costonly");
    expect(labels).toContain("timed");
    const values = [...target.querySelectorAll(".bar-value")].map(
      (el) => el.textContent?.trim() ?? "",
    );
    expect(values.some((v) => v.includes("$5.00"))).toBe(true);
    unmount(c);
    target.remove();
  });

  it("renders distinct project identities that share a display label", async () => {
    const report = makeReport();
    report.by_project = [
      { ...report.by_project![0], key: "same", project_key: "pl1:sha256:a" },
      { ...report.by_project![1], key: "same", project_key: "pl1:sha256:b" },
    ] as Report["by_project"];
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, { target, props: { report } });
    await tick();

    expect(target.querySelectorAll(".bar-row")).toHaveLength(2);
    unmount(component);
    target.remove();
  });

  it("links project rows to Data and leaves other panels plain", async () => {
    const report = makeReport();
    report.by_model = [{ ...report.by_project![0]!, key: "model-a" }];
    report.by_agent = [{ ...report.by_project![0]!, key: "agent-a" }];
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, { target, props: { report } });
    await tick();

    const links = target.querySelectorAll("a.bar-label");
    expect(links).toHaveLength(2);
    expect(links[0]!.getAttribute("href")).toBe("/data?project_key=pl1%3Asha256%3Aalpha");
    expect(links[0]!.getAttribute("title")).toBe("View alpha in Data");
    // Model/agent panels render plain spans, and no action buttons remain.
    expect(target.querySelectorAll("span.bar-label")).toHaveLength(2);
    expect(target.querySelectorAll(".bar-row button")).toHaveLength(0);
    unmount(component);
  });

  it("renders project rows as plain labels when the workspace is disabled", async () => {
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, {
      target,
      props: { report: makeReport(), projectWorkspaceEnabled: false },
    });
    await tick();

    expect(target.querySelectorAll("a.bar-label")).toHaveLength(0);
    const labels = [...target.querySelectorAll("span.bar-label")].map((element) =>
      element.textContent?.trim(),
    );
    expect(labels).toEqual(["alpha", "beta"]);
    unmount(component);
  });

  it("includes sticky router params in project hrefs", async () => {
    // The router singleton refreshes its sticky params on popstate.
    window.history.replaceState(null, "", "/activity?desktop=");
    window.dispatchEvent(new PopStateEvent("popstate"));
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, { target, props: { report: makeReport() } });
    await tick();

    try {
      const link = target.querySelector("a.bar-label") as HTMLAnchorElement;
      expect(link.getAttribute("href")).toBe("/data?desktop=&project_key=pl1%3Asha256%3Aalpha");
    } finally {
      unmount(component);
      window.history.replaceState(null, "", "/");
      window.dispatchEvent(new PopStateEvent("popstate"));
    }
  });

  it("falls back to the display key when project_key is absent", async () => {
    const report = makeReport();
    report.by_project = [
      { ...report.by_project![0], key: "legacy", project_key: undefined },
    ] as Report["by_project"];
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, { target, props: { report } });
    await tick();

    const link = target.querySelector("a.bar-label") as HTMLAnchorElement;
    expect(link.getAttribute("href")).toBe("/data?project_key=legacy");
    unmount(component);
  });

  it("navigates via the router on a plain click, preventing the page load", async () => {
    const navigate = vi.spyOn(router, "navigate").mockReturnValue(true);
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, { target, props: { report: makeReport() } });
    await tick();

    const link = target.querySelector("a.bar-label") as HTMLAnchorElement;
    const click = new MouseEvent("click", { bubbles: true, cancelable: true });
    link.dispatchEvent(click);
    expect(click.defaultPrevented).toBe(true);
    expect(navigate).toHaveBeenCalledWith("data", {
      project_key: "pl1:sha256:alpha",
    });
    unmount(component);
    navigate.mockRestore();
  });

  it("lets modifier-key clicks fall through to the browser", async () => {
    const navigate = vi.spyOn(router, "navigate").mockReturnValue(true);
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, { target, props: { report: makeReport() } });
    await tick();

    const link = target.querySelector("a.bar-label") as HTMLAnchorElement;
    // Record whether the component let the event through, then cancel it at
    // the container so jsdom does not attempt a real page navigation.
    let fellThrough = false;
    target.addEventListener("click", (e) => {
      fellThrough = !e.defaultPrevented;
      e.preventDefault();
    });
    const click = new MouseEvent("click", {
      bubbles: true,
      cancelable: true,
      metaKey: true,
    });
    link.dispatchEvent(click);
    expect(fellThrough).toBe(true);
    expect(navigate).not.toHaveBeenCalled();
    unmount(component);
    navigate.mockRestore();
  });

  it("renders branch rows as project/branch labels, never raw tokens", async () => {
    const report = makeReport();
    report.by_branch = [
      {
        project_key: "pl1:sha256:alpha",
        project: "alpha",
        branch: "main",
        agent_minutes: 12,
        cost: testMoney(0),
        interactive_agent_minutes: 12,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(0),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
      {
        project_key: "pl1:sha256:alpha",
        project: "alpha",
        branch: "",
        agent_minutes: 3,
        cost: testMoney(0),
        interactive_agent_minutes: 3,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(0),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
    ];
    const target = document.createElement("div");
    document.body.appendChild(target);
    const c = mount(Breakdowns, { target, props: { report } });
    await tick();
    const labels = [...target.querySelectorAll(".bar-label")].map(
      (el) => el.textContent?.trim() ?? "",
    );
    expect(labels).toContain("alpha/main");
    expect(labels).toContain("alpha/(unknown branch)");
    expect(labels.some((l) => l.includes(BRANCH_TOKEN_SEP))).toBe(false);
    unmount(c);
    target.remove();
  });

  it("shows a long project/branch label in full so sibling branches stay distinct", async () => {
    const report = makeReport();
    const branchRow = (branch: string, minutes: number) => ({
      project_key: "pl1:sha256:service",
      project: "example-service",
      branch,
      agent_minutes: minutes,
      cost: testMoney(0),
      interactive_agent_minutes: minutes,
      subagent_agent_minutes: 0,
      automated_agent_minutes: 0,
      interactive_cost: testMoney(0),
      subagent_cost: testMoney(0),
      automated_cost: testMoney(0),
    });
    report.by_branch = [branchRow("feat/search-index", 12), branchRow("feat/search-ranking", 3)];
    const target = document.createElement("div");
    document.body.appendChild(target);
    const c = mount(Breakdowns, { target, props: { report } });
    await tick();

    const branchPanel = Array.from(target.querySelectorAll(".breakdown-panel")).find(
      (panel) => panel.querySelector(".panel-title")?.textContent === "Branch",
    )!;
    const labels = Array.from(branchPanel.querySelectorAll(".bar-label")).map((label) =>
      label.textContent?.trim(),
    );
    expect(labels).toEqual([
      "example-service/feat/search-index",
      "example-service/feat/search-ranking",
    ]);
    unmount(c);
  });

  it("keeps branch rows with colliding display labels distinct", async () => {
    const report = makeReport();
    report.by_branch = [
      {
        project_key: "pl1:sha256:first",
        project: "",
        branch: "main",
        agent_minutes: 12,
        cost: testMoney(0),
        interactive_agent_minutes: 12,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(0),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
      {
        project_key: "pl1:sha256:second",
        project: "",
        branch: "main",
        agent_minutes: 3,
        cost: testMoney(0),
        interactive_agent_minutes: 3,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(0),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      },
    ];
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, { target, props: { report } });
    await tick();

    const branchPanel = Array.from(target.querySelectorAll<HTMLElement>(".breakdown-panel")).find(
      (panel) => panel.querySelector(".panel-title")?.textContent === "Branch",
    );
    expect(branchPanel?.querySelectorAll(".bar-row")).toHaveLength(2);
    expect(target.textContent).not.toContain("pl1:sha256:");
    unmount(component);
    target.remove();
  });

  it("caps large branch panels with an aggregated Other row", async () => {
    const report = makeReport();
    report.by_branch = Array.from({ length: 41 }, (_, index) => {
      const value = index < 39 ? 2 : 1;
      return {
        project_key: `pl1:sha256:${index}`,
        project: `project-${index}`,
        branch: `branch-${index}`,
        agent_minutes: value,
        cost: testMoney(value),
        interactive_agent_minutes: value,
        subagent_agent_minutes: 0,
        automated_agent_minutes: 0,
        interactive_cost: testMoney(value),
        subagent_cost: testMoney(0),
        automated_cost: testMoney(0),
      };
    });
    const target = document.createElement("div");
    document.body.appendChild(target);
    const component = mount(Breakdowns, { target, props: { report } });
    await tick();

    const branchPanel = Array.from(target.querySelectorAll<HTMLElement>(".breakdown-panel")).find(
      (panel) => panel.querySelector(".panel-title")?.textContent === "Branch",
    );
    expect(branchPanel?.querySelectorAll(".bar-row")).toHaveLength(40);
    const otherRow = Array.from(branchPanel?.querySelectorAll<HTMLElement>(".bar-row") ?? []).find(
      (row) => row.querySelector(".bar-label")?.textContent === "Other",
    );
    expect(otherRow?.querySelector(".bar-value")?.textContent?.trim()).toBe("2");
    expect(branchPanel?.textContent).not.toContain("project-39/branch-39");
    expect(branchPanel?.textContent).not.toContain("project-40/branch-40");

    const costButton = Array.from(target.querySelectorAll<HTMLButtonElement>(".metric-btn")).find(
      (button) => button.textContent?.trim() === "Cost",
    );
    costButton?.click();
    await tick();
    expect(otherRow?.querySelector(".bar-value")?.textContent?.trim()).toBe("$2.00");

    await unmount(component);
    target.remove();
  });
});
