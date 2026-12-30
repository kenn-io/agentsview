/** Heatmap rows, Sunday first. `dow` is the API day, Monday=0. */
export const WEEK_ROWS = [
  { label: "Sun", dow: 6 },
  { label: "Mon", dow: 0 },
  { label: "Tue", dow: 1 },
  { label: "Wed", dow: 2 },
  { label: "Thu", dow: 3 },
  { label: "Fri", dow: 4 },
  { label: "Sat", dow: 5 },
];

export interface GridPoint {
  row: number;
  hour: number;
}

/** Hour of the week, from 0 (Monday 00:00) through 167 (Sunday 23:00). */
export function weekHour(row: number, hour: number): number {
  return WEEK_ROWS[row]!.dow * 24 + hour;
}

/** Hours of the week in the rectangle between two opposite corners. */
export function weekHourBlock(a: GridPoint, b: GridPoint): Set<number> {
  const block = new Set<number>();
  for (let row = Math.min(a.row, b.row); row <= Math.max(a.row, b.row); row++) {
    for (let hour = Math.min(a.hour, b.hour); hour <= Math.max(a.hour, b.hour); hour++) {
      block.add(weekHour(row, hour));
    }
  }
  return block;
}

/** Whether a non-empty selection holds only whole days. */
export function isWholeDays(selected: ReadonlySet<number>): boolean {
  return (
    selected.size > 0 &&
    [...selected].every((hour) => {
      const day = Math.floor(hour / 24) * 24;
      return Array.from({ length: 24 }, (_, h) => day + h).every((h) => selected.has(h));
    })
  );
}

/** Whether a non-empty selection holds only hours selected on every day. */
export function isWholeHours(selected: ReadonlySet<number>): boolean {
  return (
    selected.size > 0 &&
    [...selected].every((hour) =>
      WEEK_ROWS.every(({ dow }) => selected.has(dow * 24 + (hour % 24))),
    )
  );
}

/** Inclusive runs of consecutive numbers in an ascending list. */
function runs(values: number[]): [number, number][] {
  const out: [number, number][] = [];
  for (const value of values) {
    const last = out[out.length - 1];
    if (last && last[1] === value - 1) last[1] = value;
    else out.push([value, value]);
  }
  return out;
}

const clock = (hour: number) => `${String(hour).padStart(2, "0")}:00`;

/** Short label such as "Mon–Fri 09:00–17:00". Days with the same hours share
 * one part, and "+N" stands for the parts after the second. */
export function weekHoursLabel(selected: ReadonlySet<number>): string {
  const rowsByHours = new Map<string, number[]>();
  WEEK_ROWS.forEach((_, row) => {
    const hours = Array.from({ length: 24 }, (_, hour) => hour).filter((hour) =>
      selected.has(weekHour(row, hour)),
    );
    if (hours.length === 0) return;
    const label =
      hours.length === 24
        ? ""
        : runs(hours)
            .map(([from, to]) => `${clock(from)}–${clock(to + 1)}`)
            .join(", ");
    rowsByHours.set(label, [...(rowsByHours.get(label) ?? []), row]);
  });

  const parts = Array.from(rowsByHours, ([hours, rows]) => {
    if (rows.length === WEEK_ROWS.length && hours) return hours;
    const days = runs(rows)
      .map(([from, to]) =>
        from === to ? WEEK_ROWS[from]!.label : `${WEEK_ROWS[from]!.label}–${WEEK_ROWS[to]!.label}`,
      )
      .join(", ");
    return hours ? `${days} ${hours}` : days;
  });
  const shown = parts.slice(0, 2).join("; ");
  return parts.length > 2 ? `${shown} +${parts.length - 2}` : shown;
}
