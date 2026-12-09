// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi, type MockInstance } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
// @ts-ignore
import HourOfWeekHeatmap from "./HourOfWeekHeatmap.svelte";
import Heatmap from "./Heatmap.svelte";
import { analytics } from "../../stores/analytics.svelte.js";

const originalClientWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "clientWidth");

describe("HourOfWeekHeatmap", () => {
  afterEach(() => {
    analytics.hourOfWeek = null;
    analytics.selectedDow = null;
    analytics.selectedHour = null;
    // @ts-ignore
    analytics.errors = {
      ...analytics.errors,
      hourOfWeek: null,
    };
    document.body.innerHTML = "";
    vi.restoreAllMocks();
    if (originalClientWidth) {
      Object.defineProperty(HTMLElement.prototype, "clientWidth", originalClientWidth);
    }
  });

  function mountWithData() {
    analytics.hourOfWeek = {
      cells: Array.from({ length: 168 }, (_, index) => ({
        day_of_week: Math.floor(index / 24),
        hour: index % 24,
        messages: index === 144 ? 9 : index === 1 ? 3 : 0,
      })),
    };
    // @ts-ignore
    analytics.errors = {
      ...analytics.errors,
      hourOfWeek: null,
    };

    return mount(HourOfWeekHeatmap, { target: document.body });
  }

  function stubFetches(): MockInstance[] {
    return [
      vi.spyOn(analytics, "fetchSummary").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchActivity").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchHeatmap").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchProjects").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchSessionShape").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchVelocity").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchTools").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchSkills").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchTopSessions").mockResolvedValue("ok"),
      vi.spyOn(analytics, "fetchSignals").mockResolvedValue("ok"),
    ];
  }

  it("renders Sunday first, preserves filter values, and retains the chart beside failures", async () => {
    const component = mountWithData();
    await tick();
    expect(document.querySelector(".loading-state")).toBeNull();
    analytics.errors.hourOfWeek = "request failed";
    await tick();
    expect(document.querySelector(".load-error")).not.toBeNull();
    expect(document.querySelector(".how-chart")).not.toBeNull();

    const dayLabels = Array.from(document.querySelectorAll(".day-label")).map((el) =>
      el.textContent?.trim(),
    );
    expect(dayLabels).toEqual(["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"]);

    const fetchSpies = stubFetches();
    const firstCell = document.querySelector(".how-cell");
    expect(firstCell).toBeTruthy();
    firstCell!.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    await tick();

    expect(analytics.selectedDow).toBe(6);
    expect(analytics.selectedHour).toBe(0);
    for (const spy of fetchSpies) {
      expect(spy).toHaveBeenCalledOnce();
    }

    analytics.hourOfWeek = null;
    await tick();
    expect(document.querySelector(".how-chart")).toBeNull();

    unmount(component);
  });

  it("uses a single-tab-stop roving grid with arrow navigation, focus tooltips, and selection", async () => {
    const component = mountWithData();
    await tick();
    stubFetches();

    const grid = document.querySelector<SVGElement>('[role="grid"]');
    expect(grid).not.toBeNull();
    const cells = Array.from(document.querySelectorAll<SVGElement>('.how-cell[role="gridcell"]'));
    expect(cells).toHaveLength(168);
    // Only one cell is in the Tab order at a time.
    expect(cells.filter((cell) => cell.getAttribute("tabindex") === "0")).toHaveLength(1);

    const sundayMidnight = cells[0]!;
    expect(sundayMidnight.getAttribute("tabindex")).toBe("0");
    expect(sundayMidnight.getAttribute("aria-label")).toMatch(/Sun.*00.*9/);
    expect(sundayMidnight.getAttribute("aria-selected")).toBe("false");

    sundayMidnight.focus();
    await tick();
    expect(document.querySelector(".tooltip")?.textContent).toMatch(/Sun.*00.*9/);

    // Arrow navigation moves focus and roving tabindex across hours and days.
    sundayMidnight.dispatchEvent(
      new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true }),
    );
    await tick();
    expect(document.activeElement).toBe(cells[1]);
    expect(cells[1]!.getAttribute("tabindex")).toBe("0");
    expect(sundayMidnight.getAttribute("tabindex")).toBe("-1");

    cells[1]!.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true }));
    await tick();
    // Row 1 is Monday (dayIdx 0), hour 1 (3 messages in fixture).
    const mondayOne = cells[25]!;
    expect(document.activeElement).toBe(mondayOne);
    expect(mondayOne.getAttribute("aria-label")).toMatch(/Mon.*01.*3/);

    mondayOne.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    await tick();
    expect(analytics.selectedDow).toBe(0);
    expect(analytics.selectedHour).toBe(1);
    expect(mondayOne.getAttribute("aria-selected")).toBe("true");

    mondayOne.dispatchEvent(new KeyboardEvent("keydown", { key: "End", bubbles: true }));
    await tick();
    expect(document.activeElement).toBe(cells[47]);

    cells[47]!.dispatchEvent(new KeyboardEvent("keydown", { key: "Home", bubbles: true }));
    await tick();
    expect(document.activeElement).toBe(cells[24]);

    unmount(component);
  });

  it("lets full-size day and hour pickers select and combine any day/hour pair", async () => {
    const component = mountWithData();
    await tick();
    stubFetches();

    const triggers = () =>
      Array.from(
        document.querySelectorAll<HTMLButtonElement>(".how-controls .kit-typeahead__trigger"),
      );
    expect(
      triggers().map((button) =>
        button.querySelector(".kit-typeahead__value-label")?.textContent?.trim(),
      ),
    ).toEqual(["All days", "All hours"]);

    async function pickOption(triggerIndex: number, label: string) {
      triggers()[triggerIndex]!.click();
      await tick();
      const option = Array.from(document.querySelectorAll<HTMLElement>('[role="option"]')).find(
        (el) => el.textContent?.trim() === label,
      );
      expect(option, `option ${label} should exist`).toBeDefined();
      option!.dispatchEvent(new MouseEvent("mousedown", { bubbles: true, cancelable: true }));
      await tick();
    }

    // Picking a day then an hour combines both dimensions.
    await pickOption(0, "Mon");
    expect(analytics.selectedDow).toBe(0);
    expect(analytics.selectedHour).toBeNull();

    await pickOption(1, "09:00");
    expect(analytics.selectedDow).toBe(0);
    expect(analytics.selectedHour).toBe(9);
    expect(
      triggers().map((button) =>
        button.querySelector(".kit-typeahead__value-label")?.textContent?.trim(),
      ),
    ).toEqual(["Mon", "09:00"]);

    // Re-selecting the active day keeps the combined selection intact instead of toggling it off.
    await pickOption(0, "Mon");
    expect(analytics.selectedDow).toBe(0);
    expect(analytics.selectedHour).toBe(9);

    // Clearing the day keeps the hour filter.
    await pickOption(0, "All days");
    expect(analytics.selectedDow).toBeNull();
    expect(analytics.selectedHour).toBe(9);
    expect(
      triggers().map((button) =>
        button.querySelector(".kit-typeahead__value-label")?.textContent?.trim(),
      ),
    ).toEqual(["All days", "09:00"]);

    unmount(component);
  });

  it("fits all 24 hour columns inside the available width", async () => {
    Object.defineProperty(HTMLElement.prototype, "clientWidth", {
      configurable: true,
      get: () => 480,
    });
    const component = mountWithData();
    await tick();

    const svg = document.querySelector<SVGSVGElement>(".how-chart svg");
    expect(Number(svg?.getAttribute("width"))).toBe(480);
    const cells = document.querySelectorAll<SVGRectElement>(".how-cell");
    expect(cells).toHaveLength(7 * 24);
    const last = cells[cells.length - 1]!;
    expect(Number(last.getAttribute("x")) + Number(last.getAttribute("width"))).toBeLessThanOrEqual(
      480,
    );

    unmount(component);
  });

  it("steps by quartile and shares the calendar heatmap's colors", async () => {
    // Monday hours 0-7 carry 1..8 messages: quartiles put 1-3 on the first
    // step, 4-5 on the second, 6-7 on the third and 8 on the top step.
    analytics.hourOfWeek = {
      cells: Array.from({ length: 8 }, (_, hour) => ({
        day_of_week: 0,
        hour,
        messages: hour + 1,
      })),
    };
    analytics.heatmap = {
      metric: "messages",
      entries_from: "2026-01-05",
      levels: { l1: 1, l2: 2, l3: 3, l4: 4 },
      entries: Array.from({ length: 5 }, (_, level) => ({
        date: `2026-01-0${5 + level}`,
        value: level,
        level,
      })),
    };
    const hours = mount(HourOfWeekHeatmap, { target: document.body });
    const calendarHost = document.createElement("div");
    document.body.append(calendarHost);
    const calendar = mount(Heatmap, { target: calendarHost });
    await tick();

    const howCells = Array.from(document.querySelectorAll<SVGRectElement>(".how-cell"));
    // Rows run Sunday first, so Monday is the second row of 24 cells.
    const monday = howCells.slice(24, 32).map((cell) => cell.getAttribute("fill"));
    const calendarFills = Array.from(calendarHost.querySelectorAll<SVGRectElement>(".heatmap-cell"))
      .slice(-5)
      .map((cell) => cell.getAttribute("fill"));

    expect(new Set(calendarFills).size).toBe(5);
    const [empty, step1, step2, step3, step4] = calendarFills;
    expect(monday).toEqual([step1, step1, step1, step2, step2, step3, step3, step4]);
    expect(howCells[0]!.getAttribute("fill")).toBe(empty);

    unmount(calendar);
    unmount(hours);
    analytics.heatmap = null;
  });
});
