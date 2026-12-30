// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { analytics } from "../../stores/analytics.svelte.js";
import Heatmap from "./Heatmap.svelte";

const originalClientWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "clientWidth");

// Weeks are 18px columns after 36px of labels; days are 18px rows after a
// 16px header.
async function drag(target: Element, from: [number, number], to: [number, number]) {
  const send = (type: string, [week, day]: [number, number]) =>
    target.dispatchEvent(
      new PointerEvent(type, {
        bubbles: true,
        button: 0,
        isPrimary: true,
        pointerId: 1,
        clientX: 36 + week * 18 + 8,
        clientY: 16 + day * 18 + 8,
      }),
    );
  send("pointerdown", from);
  send("pointermove", to);
  await tick();
  send("pointerup", to);
  await tick();
}

describe("Heatmap", () => {
  afterEach(() => {
    analytics.heatmap = null;
    analytics.errors.heatmap = null;
    analytics.summary = null;
    analytics.metric = "messages";
    document.body.innerHTML = "";
    vi.restoreAllMocks();
    if (originalClientWidth) {
      Object.defineProperty(HTMLElement.prototype, "clientWidth", originalClientWidth);
    }
  });

  it("fits a full year, enables Output Tokens without a summary, and guards empty results", async () => {
    Object.defineProperty(HTMLElement.prototype, "clientWidth", {
      configurable: true,
      get: () => 600,
    });
    analytics.summary = null;
    const metric = vi.spyOn(analytics, "setMetric").mockImplementation(() => {});
    analytics.heatmap = {
      metric: "messages",
      entries_from: "2025-08-21",
      levels: { l1: 1, l2: 2, l3: 3, l4: 4 },
      entries: Array.from({ length: 365 }, (_, index) => ({
        date: new Date(Date.UTC(2025, 7, 21 + index)).toISOString().slice(0, 10),
        value: index % 5,
        level: index % 5,
      })),
    };

    const data = analytics.heatmap;
    const component = mount(Heatmap, { target: document.body });
    await tick();

    expect(document.querySelector(".loading-state")).toBeNull();
    const container = document.querySelector<HTMLElement>(".heatmap-scroll");
    const chart = container?.querySelector<SVGSVGElement>("svg");
    expect(container).not.toBeNull();
    expect(chart).not.toBeNull();
    expect(Number(chart?.getAttribute("width"))).toBeLessThanOrEqual(container?.clientWidth ?? 0);

    const tokens = [...document.querySelectorAll<HTMLButtonElement>("button")].find(
      (button) => button.textContent?.trim() === "Output Tokens",
    );
    expect(tokens).toBeDefined();
    tokens!.click();
    expect(metric).toHaveBeenCalledWith("output_tokens");

    analytics.metric = "output_tokens";
    analytics.heatmap = { ...data!, metric: "output_tokens", entries: [] };
    await tick();
    expect(document.body.textContent).toContain("No data for this period");
    analytics.errors.heatmap = "request failed";
    await tick();
    expect(document.querySelector(".load-error")).not.toBeNull();
    expect(document.body.textContent).toContain("No data for this period");
    analytics.heatmap = null;
    await tick();
    expect(document.body.textContent).not.toContain("No data for this period");

    unmount(component);
  });

  it("lists active days in a table and keeps day clicks as a pointer shortcut", async () => {
    const select = vi.spyOn(analytics, "selectDate").mockImplementation(() => {});
    analytics.heatmap = {
      metric: "messages",
      entries_from: "2026-03-01",
      levels: { l1: 1, l2: 2, l3: 3, l4: 4 },
      entries: [
        { date: "2026-03-01", value: 0, level: 0 },
        { date: "2026-03-02", value: 1200, level: 4 },
        { date: "2026-03-03", value: 3, level: 1 },
      ],
    };
    const component = mount(Heatmap, { target: document.body });
    await tick();

    const table = document.querySelector("table")!;
    expect(table.querySelector("caption")?.textContent).toBe("Activity");
    expect(Array.from(table.querySelectorAll("thead th"), (cell) => cell.textContent)).toEqual([
      "Date",
      "Messages",
    ]);
    // Days without activity are left out; counts read as the hover tooltip does.
    expect(
      Array.from(table.querySelectorAll("tbody tr"), (row) =>
        Array.from(row.children, (cell) => cell.textContent),
      ),
    ).toEqual([
      ["Mar 2, 2026", "1.2K"],
      ["Mar 3, 2026", "3"],
    ]);

    // The squares are hidden from assistive technology, so none poses as a
    // control it cannot reach.
    const cells = [...document.querySelectorAll<SVGRectElement>(".heatmap-cell")];
    expect(cells).toHaveLength(3);
    expect(cells.some((cell) => cell.hasAttribute("role") || cell.hasAttribute("tabindex"))).toBe(
      false,
    );
    expect(cells[0]!.closest('[aria-hidden="true"]')).not.toBeNull();
    await drag(cells[0]!, [0, 0], [0, 0]);
    await drag(cells[1]!, [0, 1], [0, 1]);
    expect(select.mock.calls).toEqual([["2026-03-02"]]);

    unmount(component);
  });

  it("selects dragged days in date order, clears on repeat, and clears on Escape", async () => {
    const set = vi.spyOn(analytics, "setActivitySelection").mockImplementation((from, to) => {
      analytics.selectedActivityRange = { from, to };
    });
    const clear = vi.spyOn(analytics, "clearActivitySelection").mockImplementation(() => {
      analytics.selectedActivityRange = null;
    });
    // Starts on a Wednesday, so the first column is partial.
    analytics.heatmap = {
      metric: "messages",
      entries_from: "2026-03-04",
      levels: { l1: 1, l2: 2, l3: 3, l4: 4 },
      entries: Array.from({ length: 21 }, (_, index) => ({
        date: `2026-03-${String(4 + index).padStart(2, "0")}`,
        value: 1,
        level: 1,
      })),
    };
    const component = mount(Heatmap, { target: document.body });
    await tick();
    const cell = document.querySelector(".heatmap-cell")!;

    // Tuesday of the third week back to Friday of the first.
    await drag(cell, [2, 2], [0, 5]);
    expect(set.mock.calls).toEqual([["2026-03-06", "2026-03-17"]]);
    expect(document.querySelectorAll(".heatmap-cell.selected")).toHaveLength(12);

    await drag(cell, [0, 5], [2, 2]);
    expect(clear).toHaveBeenCalledOnce();

    await drag(cell, [0, 5], [2, 2]);
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
    expect(clear).toHaveBeenCalledTimes(2);

    // Ctrl+K opens the command palette, which then owns Escape.
    await drag(cell, [0, 5], [2, 2]);
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "k", ctrlKey: true }));
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
    expect(clear).toHaveBeenCalledTimes(2);

    // A click clears a one-day range made on the activity timeline.
    analytics.selectedActivityRange = { from: "2026-03-06", to: "2026-03-06" };
    await drag(cell, [0, 5], [0, 5]);
    expect(clear).toHaveBeenCalledTimes(3);
    unmount(component);
  });
});
