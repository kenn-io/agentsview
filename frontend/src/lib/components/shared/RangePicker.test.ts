import { describe, it, expect, vi, beforeEach, afterAll, beforeAll } from "vite-plus/test";
import { render, screen, fireEvent } from "@testing-library/svelte";

import RangePicker from "./RangePicker.svelte";
import type { RangeSelection } from "./rangeSelection.js";

// The wrapper renders kit-ui's RangePicker, whose popover tracks panel
// resizes; jsdom has no ResizeObserver, so stub one for panel-open tests.
class ResizeObserverStub {
  observe(): void {}
  unobserve(): void {}
  disconnect(): void {}
}

const relative30: RangeSelection = { mode: "relative", days: 30 };

function setup(selection: RangeSelection = relative30) {
  const onSelect = vi.fn();
  render(RangePicker, { selection, onSelect });
  return { onSelect };
}

async function openPanel() {
  // Before opening, the trigger is the only button present.
  await fireEvent.click(screen.getAllByRole("button")[0]!);
}

let originalResizeObserver: typeof ResizeObserver | undefined;

beforeAll(() => {
  originalResizeObserver = globalThis.ResizeObserver;
  Object.defineProperty(globalThis, "ResizeObserver", {
    configurable: true,
    writable: true,
    value: ResizeObserverStub,
  });
});

afterAll(() => {
  Object.defineProperty(globalThis, "ResizeObserver", {
    configurable: true,
    writable: true,
    value: originalResizeObserver,
  });
});

beforeEach(() => {
  vi.useRealTimers();
});

describe("RangePicker", () => {
  it("shows the localized preset label on the trigger", () => {
    setup();
    expect(screen.getByRole("button", { name: /Last 30 days/ })).toBeTruthy();
  });

  it("templates non-preset relative windows through the app message", () => {
    // Exercises the wrapper's "{days}" template mapping for lastDaysLabel.
    setup({ mode: "relative", days: 14 });
    expect(screen.getByRole("button", { name: /Last 14 days/ })).toBeTruthy();
  });

  it("labels a calendar week selection on the trigger", () => {
    setup({ mode: "calendar", unit: "week", anchor: "2026-06-17" });
    expect(screen.getByRole("button", { name: /Week of Jun 15/ })).toBeTruthy();
  });

  it("opens to the tab matching the selection mode with localized tabs", async () => {
    setup();
    await openPanel();
    for (const t of ["Relative", "Calendar", "Custom"]) {
      expect(screen.getByRole("radio", { name: t })).toBeTruthy();
    }
    expect(screen.getByRole("radio", { name: "Relative" }).getAttribute("aria-checked")).toBe(
      "true",
    );
  });

  it("seeds Custom with the first local day of All", async () => {
    vi.stubEnv("TZ", "America/Los_Angeles");
    try {
      render(RangePicker, {
        selection: { mode: "relative", days: 0 },
        earliestSession: "2024-02-03T04:05:06Z",
        onSelect: vi.fn(),
      });
      await openPanel();
      await fireEvent.click(screen.getByRole("radio", { name: "Custom" }));
      expect(screen.getByText("2024-02-02")).toBeTruthy();
    } finally {
      vi.unstubAllEnvs();
    }
  });

  it("emits a relative selection when a preset is clicked", async () => {
    const { onSelect } = setup();
    await openPanel();
    await fireEvent.click(screen.getByRole("button", { name: "7d" }));
    expect(onSelect).toHaveBeenCalledWith({ mode: "relative", days: 7 });
  });

  it("emits a calendar selection from the unit pills and month grid", async () => {
    vi.setSystemTime(new Date("2026-06-17T12:00:00Z"));
    const { onSelect } = setup();
    await openPanel();
    await fireEvent.click(screen.getByRole("radio", { name: "Calendar" }));
    await fireEvent.click(screen.getByRole("button", { name: "Week" }));
    expect(onSelect).toHaveBeenLastCalledWith({
      mode: "calendar",
      unit: "week",
      anchor: "2026-06-17",
    });
    // The old stepper is a month grid now; picking a day moves the anchor.
    await fireEvent.click(screen.getByRole("gridcell", { name: "Wednesday, June 24, 2026" }));
    expect(onSelect).toHaveBeenLastCalledWith({
      mode: "calendar",
      unit: "week",
      anchor: "2026-06-24",
    });
  });
});
