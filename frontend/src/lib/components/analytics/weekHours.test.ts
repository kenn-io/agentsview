import { describe, expect, it } from "vite-plus/test";
import { weekHourBlock, weekHoursLabel } from "./weekHours.js";

const block = (row1: number, hour1: number, row2: number, hour2: number) =>
  weekHourBlock({ row: row1, hour: hour1 }, { row: row2, hour: hour2 });

describe("weekHoursLabel", () => {
  it.each([
    ["one hour", block(2, 9, 2, 9), "Tue 09:00–10:00"],
    ["work week", block(1, 9, 5, 16), "Mon–Fri 09:00–17:00"],
    ["every day", block(0, 22, 6, 23), "22:00–24:00"],
    ["weekend", new Set([...block(0, 0, 0, 23), ...block(6, 0, 6, 23)]), "Sun, Sat"],
    [
      "many blocks",
      new Set([...block(1, 1, 1, 1), ...block(2, 2, 2, 2), ...block(3, 3, 3, 3)]),
      "Mon 01:00–02:00; Tue 02:00–03:00 +1",
    ],
  ])("describes %s", (_, hours, label) => {
    expect(weekHoursLabel(hours)).toBe(label);
  });
});
