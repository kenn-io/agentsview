import type { Locator } from "@playwright/test";

export interface RowFit {
  /** The row's label is cut off by its box. */
  clipped: boolean;
  /** Width of the row's label and count text, as drawn. */
  width: number;
}

/** Measure each list row's text width and whether its label is clipped. */
export function measureRows(rows: Locator): Promise<RowFit[]> {
  return rows.evaluateAll((items) =>
    items.map((item) => {
      const text = (el: Element | null) => {
        if (!el) return 0;
        const range = document.createRange();
        range.selectNodeContents(el);
        return range.getBoundingClientRect().width;
      };
      const label = item.querySelector(".kit-typeahead__option-label")!;
      const meta = item.querySelector(".kit-typeahead__option-meta");
      return {
        clipped: label.scrollWidth > label.clientWidth,
        width: text(label) + (meta ? 6 + text(meta) : 0),
      };
    }),
  );
}
