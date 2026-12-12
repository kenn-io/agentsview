// Recent edits column widths the user set by dragging or fitting a column
// edge. Only those columns are kept: a column nobody resized keeps sizing
// itself to the window (the file column takes what the others leave).
import { Setting } from "@kenn-io/kit-ui";

export const COLUMN_WIDTHS_STORAGE_KEY = "agentsview-recent-edits-columns";

export type ColumnWidths = Record<string, number>;

const widthsCodec = {
  parse(raw: string): ColumnWidths | undefined {
    try {
      const parsed: unknown = JSON.parse(raw);
      if (!parsed || typeof parsed !== "object") return undefined;
      const widths: ColumnWidths = {};
      for (const [key, value] of Object.entries(parsed)) {
        if (typeof value === "number" && Number.isFinite(value) && value > 0) {
          widths[key] = Math.round(value);
        }
      }
      return widths;
    } catch {
      return undefined;
    }
  },
  format: (widths: ColumnWidths) => JSON.stringify(widths),
};

const setting = new Setting<ColumnWidths>(COLUMN_WIDTHS_STORAGE_KEY, {}, widthsCodec);

export function loadColumnWidths(): ColumnWidths {
  Setting.sync(setting, COLUMN_WIDTHS_STORAGE_KEY);
  return setting.value;
}

export function saveColumnWidths(widths: ColumnWidths): void {
  setting.set(widths);
}
