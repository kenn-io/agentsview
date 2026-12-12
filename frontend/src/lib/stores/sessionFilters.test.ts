import { describe, expect, it, beforeEach } from "vitest";
import { defaultFilters, loadSavedFilters, saveFilters } from "./sessionFilters.js";

describe("saved session filters", () => {
  beforeEach(() => localStorage.clear());

  it("clears malformed saved dates and reversed bounds", () => {
    localStorage.setItem("session-filters", JSON.stringify({ version: 2, date: "bad", dateFrom: "bad-date", dateTo: "2025-01-31" }));
    expect(loadSavedFilters().filters).toMatchObject({ date: "", dateFrom: "", dateTo: "2025-01-31" });
    localStorage.setItem("session-filters", JSON.stringify({ version: 2, date: "2025-02-30", dateFrom: "2024-02-29", dateTo: "2025-02-29" }));
    expect(loadSavedFilters().filters).toMatchObject({ date: "", dateFrom: "2024-02-29", dateTo: "" });
    localStorage.setItem("session-filters", JSON.stringify({ version: 2, dateFrom: "2025-02-01", dateTo: "2025-01-31" }));
    expect(loadSavedFilters().filters).toMatchObject({ dateFrom: "", dateTo: "" });
  });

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
