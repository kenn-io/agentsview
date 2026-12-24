import { describe, expect, it, beforeEach } from "vite-plus/test";
import {
  defaultFilters,
  loadSavedFilters,
  parseFiltersFromParams,
  saveFilters,
} from "./sessionFilters.js";

describe("saved session filters", () => {
  beforeEach(() => localStorage.clear());

  it("defaults an out-of-range rolling window", () => {
    localStorage.setItem(
      "session-filters",
      JSON.stringify({ version: 2, windowDays: 1000000000000 }),
    );
    const loaded = loadSavedFilters();
    expect(loaded.windowDays).toBeNull();
  });

  it("clears malformed saved dates and reversed bounds", () => {
    for (const field of ["date", "dateFrom", "dateTo"]) {
      localStorage.setItem("session-filters", JSON.stringify({ version: 2, [field]: "bad" }));
      expect(loadSavedFilters().filters).toMatchObject({ [field]: "" });
      localStorage.setItem(
        "session-filters",
        JSON.stringify({ version: 2, [field]: "2025-02-30" }),
      );
      expect(loadSavedFilters().filters).toMatchObject({ [field]: "" });
    }
    localStorage.setItem(
      "session-filters",
      JSON.stringify({ version: 2, dateFrom: "2025-02-01", dateTo: "2025-01-31" }),
    );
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

  it("defaults wrong-typed saved filters", () => {
    localStorage.setItem("session-filters", JSON.stringify({ version: 2, project: {} }));
    const loaded = loadSavedFilters();
    expect(loaded.filters.project).toBe("");
  });
});

describe("parseFiltersFromParams", () => {
  it("drops empty and repeated statuses from a link's status filter", () => {
    expect(parseFiltersFromParams({ termination: ", ," }).termination).toBe("");
    expect(parseFiltersFromParams({ termination: ",unclean,, stale,unclean" }).termination).toBe(
      "unclean,stale",
    );
  });
});
