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
    analytics.selectedWeekHours = new Set();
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

    expect([...analytics.selectedWeekHours]).toEqual([144]);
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
    expect([...analytics.selectedWeekHours]).toEqual([1]);
    expect(mondayOne.getAttribute("aria-selected")).toBe("true");

    mondayOne.dispatchEvent(new KeyboardEvent("keydown", { key: "End", bubbles: true }));
    await tick();
    expect(document.activeElement).toBe(cells[47]);

    cells[47]!.dispatchEvent(new KeyboardEvent("keydown", { key: "Home", bubbles: true }));
    await tick();
    expect(document.activeElement).toBe(cells[24]);

    unmount(component);
  });

  // At the 480px fallback width: 29px of row labels, then 24 columns; 24px of
  // even hour labels, seven 24px rows, then 24px of odd hour labels.
  const at = (row: number, hour: number) => ({
    clientX: hour === -1 ? 10 : 29 + (hour + 0.5) * ((480 - 29 - 4) / 24),
    clientY: 24 + (row + 0.5) * 24,
  });

  async function drag(
    from: [number, number],
    to: [number, number],
    options: {
      add?: boolean;
      end?: "pointerup" | "pointercancel";
      via?: [number, number][];
    } = {},
  ) {
    const chart = document.querySelector(".how-chart")!;
    const send = (type: string, point: [number, number]) =>
      chart.dispatchEvent(
        new PointerEvent(type, {
          bubbles: true,
          button: 0,
          isPrimary: true,
          pointerId: 1,
          ctrlKey: options.add,
          ...at(...point),
        }),
      );
    send("pointerdown", from);
    for (const point of options.via ?? []) send("pointermove", point);
    send("pointermove", to);
    await tick();
    send(options.end ?? "pointerup", to);
    await tick();
  }

  const selected = () => [...analytics.selectedWeekHours].sort((a, b) => a - b);

  it("selects a dragged block in one load, in any direction, and clears it on repeat", async () => {
    const component = mountWithData();
    await tick();
    const fetches = stubFetches();

    await drag([2, 11], [1, 9]);
    expect(selected()).toEqual([9, 10, 11, 33, 34, 35]);
    for (const fetch of fetches) expect(fetch).toHaveBeenCalledOnce();

    await drag([1, 9], [2, 11]);
    expect(selected()).toEqual([]);

    await drag([1, 9], [2, 11], { end: "pointercancel" });
    expect(selected()).toEqual([]);
    unmount(component);
  });

  it("adds and removes blocks with Ctrl, and selects days and hours from labels", async () => {
    const component = mountWithData();
    await tick();
    stubFetches();

    await drag([0, -1], [0, -1]);
    await drag([6, -1], [6, -1], { add: true });
    // Saturday and Sunday are the last 48 hours of a Monday-first week.
    expect(selected()).toEqual(Array.from({ length: 48 }, (_, i) => 120 + i));

    await drag([0, 0], [0, 23], { add: true });
    expect(selected()).toEqual(Array.from({ length: 24 }, (_, i) => 120 + i));

    analytics.selectedWeekHours = new Set();
    await drag([7, 9], [7, 12]);
    expect(selected()).toEqual(
      [0, 1, 2, 3, 4, 5, 6].flatMap((d) => [9, 10, 11, 12].map((h) => d * 24 + h)),
    );
    unmount(component);
  });

  it("picks one hour from a day label and an hour label, in either order", async () => {
    const component = mountWithData();
    await tick();
    stubFetches();

    // Tuesday, then the odd label below columns 8 and 9.
    await drag([2, -1], [2, -1]);
    await drag([7, 7.6], [7, 7.6]);
    expect(selected()).toEqual([24 + 9]);

    // A drag off a label reaches the hour beside it: left past the edge, or
    // out and back.
    analytics.selectedWeekHours = new Set();
    await drag([7, 0], [7, -2]);
    expect(selected()).toEqual([0, 1, 2, 3, 4, 5, 6].flatMap((d) => [d * 24, d * 24 + 1]));
    analytics.selectedWeekHours = new Set();
    await drag([-1, 0], [-1, 1], {
      via: [
        [-1, 4],
        [-1, 0],
      ],
    });
    expect(selected()).toEqual([0, 1, 2, 3, 4, 5, 6].flatMap((d) => [d * 24, d * 24 + 1]));
    analytics.selectedWeekHours = new Set();
    await drag([-1, 10], [-1, 11], {
      via: [
        [-1, 7],
        [-1, 10],
      ],
    });
    expect(selected()).toEqual([0, 1, 2, 3, 4, 5, 6].flatMap((d) => [d * 24 + 10, d * 24 + 11]));

    // Small movements on the outermost labels still pick one hour.
    for (const [row, from, to, hour] of [
      [7, -0.4, 0.4, 1],
      [-1, 22.6, 23.4, 22],
    ] as const) {
      analytics.selectedWeekHours = new Set([...Array(24).keys()]);
      await drag([row, from], [row, to]);
      expect(selected()).toEqual([hour]);
    }

    // An hour label replaces a single hour; a day label then crosses it.
    await drag([-1, 10.9], [-1, 10.9]);
    expect(selected()).toEqual([0, 1, 2, 3, 4, 5, 6].map((d) => d * 24 + 10));
    await drag([2, -1], [2, -1]);
    expect(selected()).toEqual([24 + 10]);
    unmount(component);
  });

  it("extends with Shift+arrows, applies on Shift release, and clears on Escape", async () => {
    const component = mountWithData();
    await tick();
    const fetches = stubFetches();
    const press = async (key: string, shiftKey = false, type = "keydown") => {
      document.activeElement!.dispatchEvent(
        new KeyboardEvent(type, { key, shiftKey, bubbles: true }),
      );
      await tick();
    };
    document.querySelector<SVGElement>('[data-how-row="1"][data-how-hour="0"]')!.focus();
    await press("ArrowRight", true);
    await press("ArrowDown", true);
    expect(fetches[0]).not.toHaveBeenCalled();
    await press("Shift", false, "keyup");
    expect(selected()).toEqual([0, 1, 24, 25]);
    expect(fetches[0]).toHaveBeenCalledOnce();

    await press("Escape");
    expect(selected()).toEqual([]);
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
