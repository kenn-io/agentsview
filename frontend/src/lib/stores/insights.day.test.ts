import { afterEach, describe, expect, it, vi } from "vite-plus/test";

const api = vi.hoisted(() => ({
  generateInsight: vi.fn(() => ({ abort: vi.fn(), done: new Promise(() => {}) })),
}));
vi.mock("../api/client.js", () => ({ generateInsight: api.generateInsight }));

afterEach(() => {
  vi.useRealTimers();
});

async function openOnMondayReturnOnFriday() {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(2026, 11, 21, 12, 0));
  vi.resetModules();
  const { insights } = await import("./insights.svelte.js");
  vi.setSystemTime(new Date(2026, 11, 25, 12, 0));
  return insights;
}

function expectRequested(from: string, to: string) {
  expect(api.generateInsight).toHaveBeenLastCalledWith(
    expect.objectContaining({ date_from: from, date_to: to }),
    expect.any(Function),
    expect.any(Function),
  );
}

describe("app left open overnight", () => {
  it("generates for today when the dates were never changed", async () => {
    const insights = await openOnMondayReturnOnFriday();

    insights.generate();

    expectRequested("2026-12-25", "2026-12-25");
  });

  it("keeps dates the user picked, even the day the app opened", async () => {
    const insights = await openOnMondayReturnOnFriday();
    insights.setDateFrom("2026-12-21");
    insights.setDateTo("2026-12-21");

    insights.generate();

    expectRequested("2026-12-21", "2026-12-21");
  });
});
