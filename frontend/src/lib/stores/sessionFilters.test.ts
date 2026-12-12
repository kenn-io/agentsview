import { describe, expect, it, beforeEach } from "vitest";
import { defaultFilters, loadSavedFilters, saveFilters } from "./sessionFilters.js";

describe("saved session filters", () => {
  beforeEach(() => localStorage.clear());

  it("does not restore a rolling range after choosing fixed dates", () => {
    saveFilters(defaultFilters(), 7);
    const rolling = loadSavedFilters();
    expect(rolling.windowDays).toBe(7);
    saveFilters({ ...rolling.filters, dateFrom: "2025-01-01", dateTo: "2025-01-31" });
    const fixed = loadSavedFilters();
    expect(fixed.windowDays).toBeNull();
    expect(fixed.filters.dateFrom).toBe("2025-01-01");
    expect(fixed.filters.dateTo).toBe("2025-01-31");
    expect(fixed.filters).not.toHaveProperty("windowDays");
  });

  it("rewrites legacy dates and defaults wrong types", () => {
    localStorage.setItem(
      "session-filters",
      JSON.stringify({ project: {}, dateFrom: "2020-01-01" }),
    );
    const loaded = loadSavedFilters();
    expect(loaded.filters.project).toBe("");
    expect(loaded.filters.dateFrom).toBe("");
    expect(JSON.parse(localStorage.getItem("session-filters")!).version).toBe(2);
  });
});
