import { daysAgo, localDateStr, parseLocalDate, today } from "../../utils/dates.js";

export interface DateRange {
  from: string;
  to: string;
}

export interface DateRangePreset {
  label: string;
  days: number;
}

const DATE_RANGE_PRESETS: DateRangePreset[] = [
  { label: "7d", days: 7 },
  { label: "30d", days: 30 },
  { label: "90d", days: 90 },
  { label: "1y", days: 365 },
  { label: "All", days: 0 },
];

export { daysAgo, localDateStr };

export function todayStr(): string {
  return today();
}

export function allFromDate(earliestSession: string | null | undefined): string {
  if (earliestSession) {
    if (parseLocalDate(earliestSession)) return earliestSession;
    const date = new Date(earliestSession);
    if (!Number.isNaN(date.getTime())) return localDateStr(date);
  }
  return daysAgo(365);
}

/**
 * "Last N days" spans N calendar days inclusive of today — today plus the
 * N−1 preceding dates. Matches kit-ui's RangePicker, which seeds the Custom
 * tab and labels presets with the same semantics, and rollingRange() in
 * utils/dates.ts.
 */
export function presetRange(days: number, earliestSession: string | null | undefined): DateRange {
  return {
    from: days === 0 ? allFromDate(earliestSession) : daysAgo(days - 1),
    to: todayStr(),
  };
}

export function isPresetActive(
  from: string,
  to: string,
  days: number,
  earliestSession: string | null | undefined,
): boolean {
  const range = presetRange(days, earliestSession);
  return from === range.from && to === range.to;
}

export function activePresetDays(
  from: string,
  to: string,
  earliestSession: string | null | undefined,
  rollingDays?: number | null,
  isPinned?: boolean,
): number | null {
  if (!isPinned && rollingDays != null) {
    return rollingDays;
  }

  const matches = DATE_RANGE_PRESETS.filter((preset) =>
    isPresetActive(from, to, preset.days, earliestSession),
  );
  if (matches.length === 0) return null;

  const all = matches.find((preset) => preset.days === 0);
  if (all) return all.days;
  return matches[0]?.days ?? null;
}
