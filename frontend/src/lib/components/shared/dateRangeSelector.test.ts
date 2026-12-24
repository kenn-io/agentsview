import { describe, expect, it, vi } from "vite-plus/test";

import { activePresetDays, allFromDate, isPresetActive, presetRange } from "./dateRangeSelector.js";

describe("date range selector presets", () => {
  it("builds last-n-days ranges ending today", () => {
    vi.setSystemTime(new Date("2026-04-25T12:00:00Z"));

    expect(presetRange(90, "2020-01-01")).toEqual({
      from: "2026-01-26",
      to: "2026-04-25",
    });
  });

  it("uses earliest session date for all-time preset", () => {
    vi.setSystemTime(new Date("2026-04-25T12:00:00Z"));

    vi.stubEnv("TZ", "America/Los_Angeles");
    try {
      expect(allFromDate("2024-02-03")).toBe("2024-02-03");
      expect(allFromDate("2024-02-03T04:05:06Z")).toBe("2024-02-02");
    } finally {
      vi.unstubAllEnvs();
    }
    expect(presetRange(0, "2024-02-03")).toEqual({
      from: "2024-02-03",
      to: "2026-04-25",
    });
  });

  it("falls back to one year ago when all-time date is missing", () => {
    vi.setSystemTime(new Date("2026-04-25T12:00:00Z"));

    expect(allFromDate(null)).toBe("2025-04-25");
  });

  it("marks matching presets active", () => {
    vi.setSystemTime(new Date("2026-04-25T12:00:00Z"));

    expect(isPresetActive("2026-01-26", "2026-04-25", 90, null)).toBe(true);
    expect(isPresetActive("2026-01-25", "2026-04-25", 90, null)).toBe(false);
  });

  it("uses rolling state to avoid duplicate active presets", () => {
    vi.setSystemTime(new Date("2026-04-25T12:00:00Z"));

    expect(activePresetDays("2026-04-18", "2026-04-25", "2026-04-18", 7, false)).toBe(7);
  });

  it("uses all-time when a pinned range matches all sessions", () => {
    vi.setSystemTime(new Date("2026-04-25T12:00:00Z"));

    expect(activePresetDays("2026-04-18", "2026-04-25", "2026-04-18", 7, true)).toBe(0);
  });
});
