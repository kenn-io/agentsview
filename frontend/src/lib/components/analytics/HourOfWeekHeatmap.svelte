<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { Chart, Layer, Rect, Text } from "layerchart";
  import { analytics } from "../../stores/analytics.svelte.js";
  import {
    isWholeDays,
    isWholeHours,
    WEEK_ROWS,
    weekHour,
    weekHourBlock,
    weekHoursLabel,
    type GridPoint,
  } from "./weekHours.js";
  import PanelStatus from "./PanelStatus.svelte";
  import { m } from "../../i18n/index.js";
  import { heatmapLevel, heatmapLevelColor, quartileThresholds } from "./heatmapRamp.js";

  const CELL_GAP = 2;
  // Rows and label strips are 24px, the smallest pointer target we allow.
  const CELL_HEIGHT = 22;
  const ROW_STEP = CELL_HEIGHT + CELL_GAP;
  const ROW_LABEL_WIDTH = 29;
  const COL_LABEL_HEIGHT = 24;
  const FALLBACK_WIDTH = 480;

  let chartEl = $state<HTMLDivElement>();
  let activeRow = $state(0);
  let activeHour = $state(0);

  type Zone = "cell" | "day" | "hour";
  // A block being drawn with the pointer or with Shift+arrow keys. It becomes
  // the filter only when the drag ends, so a drag loads the dashboard once.
  let draft = $state.raw<{
    zone: Zone;
    from: GridPoint;
    to: GridPoint;
    add: boolean;
    pointerId: number | null;
    /** Columns in which an hour-label press still means that label. Null once
     * the drag has left them. */
    label: { from: number; to: number } | null;
  } | null>(null);

  const draftBlock = $derived.by(() => {
    if (!draft) return null;
    const { zone, from, to } = draft;
    if (zone === "cell") return weekHourBlock(from, to);
    const block =
      zone === "day"
        ? weekHourBlock({ row: from.row, hour: 0 }, { row: to.row, hour: 23 })
        : weekHourBlock({ row: 0, hour: from.hour }, { row: 6, hour: to.hour });
    // A day label then an hour label, in either order, picks where they cross.
    // It is the full-size way to pick one hour: cells can be narrower than 24px.
    const current = analytics.selectedWeekHours;
    const crosses = zone === "day" ? isWholeHours(current) : isWholeDays(current);
    return crosses && !draft.add ? new Set([...block].filter((hour) => current.has(hour))) : block;
  });

  const selection = $derived.by<ReadonlySet<number>>(() => {
    const current = analytics.selectedWeekHours;
    if (!draft || !draftBlock) return current;
    if (!draft.add) return draftBlock;
    // Adding from an already selected block removes it instead.
    const removing = [...draftBlock].every((hour) => current.has(hour));
    const next = new Set(current);
    for (const hour of draftBlock) {
      if (removing) next.delete(hour);
      else next.add(hour);
    }
    return next;
  });

  let tooltip = $state<{
    x: number;
    y: number;
    text: string;
  } | null>(null);

  const grid = $derived.by(() => {
    const cells = analytics.hourOfWeek?.cells;
    if (!cells || cells.length === 0) return null;

    const lookup = new Map<string, number>();
    for (const c of cells) {
      lookup.set(`${c.day_of_week}:${c.hour}`, c.messages);
    }
    const thresholds = quartileThresholds(cells.map((c) => c.messages));

    const rows: {
      day: string;
      hours: {
        hour: number;
        value: number;
        level: number;
      }[];
    }[] = [];
    for (const day of WEEK_ROWS) {
      const hours: {
        hour: number;
        value: number;
        level: number;
      }[] = [];
      for (let h = 0; h < 24; h++) {
        const value = lookup.get(`${day.dow}:${h}`) ?? 0;
        hours.push({
          hour: h,
          value,
          level: heatmapLevel(value, thresholds),
        });
      }
      rows.push({
        day: day.label,
        hours,
      });
    }
    return rows;
  });

  let availableWidth = $state(0);
  const chartWidth = $derived(availableWidth || FALLBACK_WIDTH);
  const cellStep = $derived(Math.max((chartWidth - ROW_LABEL_WIDTH - 4) / 24, 1));
  const cellWidth = $derived(Math.max(cellStep - CELL_GAP, 1));
  const svgHeight = COL_LABEL_HEIGHT + 7 * ROW_STEP + COL_LABEL_HEIGHT;

  function showCellTooltip(target: EventTarget | null, day: string, hour: number, value: number) {
    if (!(target instanceof Element)) return;
    const rect = target.getBoundingClientRect();
    tooltip = {
      x: rect.left + rect.width / 2,
      y: rect.top - 4,
      text: cellLabel(day, hour, value),
    };
  }

  function cellLabel(day: string, hour: number, value: number): string {
    return m.analytics_hour_of_week_tooltip({
      day,
      hour: hour.toString().padStart(2, "0"),
      count: value,
      countLabel: formatCount(value),
    });
  }

  function commitDraft() {
    if (!draft) return;
    const next = selection;
    const current = analytics.selectedWeekHours;
    draft = null;
    // Selecting the same block again clears it.
    const same = next.size === current.size && [...next].every((hour) => current.has(hour));
    analytics.selectWeekHours(same ? new Set() : next);
  }

  function selectCell(point: GridPoint, add: boolean) {
    draft = { zone: "cell", from: point, to: point, add, pointerId: null, label: null };
    commitDraft();
  }

  /** The zone and nearest cell under the pointer. `column` is its exact
   * horizontal position in hours, which may lie outside the grid. */
  function locate(event: PointerEvent): { zone: Zone | null; point: GridPoint; column: number } {
    const rect = chartEl!.getBoundingClientRect();
    // The app's zoom setting scales the rendered size but not chart units.
    const scale = rect.width > 0 ? rect.width / chartWidth : 1;
    const column = ((event.clientX - rect.left) / scale - ROW_LABEL_WIDTH) / cellStep;
    const row = ((event.clientY - rect.top) / scale - COL_LABEL_HEIGHT) / ROW_STEP;
    const clamp = (value: number, max: number) => Math.min(max, Math.max(0, Math.floor(value)));
    const inRows = row >= 0 && row < 7;
    return {
      zone: column >= 0 ? (inRows ? "cell" : "hour") : inRows ? "day" : null,
      point: { row: clamp(row, 6), hour: clamp(column, 23) },
      column,
    };
  }

  function handlePointerDown(event: PointerEvent) {
    if (event.button !== 0 || !event.isPrimary) return;
    const { zone, point, column } = locate(event);
    if (!zone) return;
    event.preventDefault();
    chartEl!.setPointerCapture?.(event.pointerId);
    tooltip = null;
    // Even hours are labeled above the grid and odd hours below it, so every
    // label gets a pair of columns.
    const pair = Math.floor(point.hour / 2) * 2;
    if (zone === "hour") point.hour = point.row === 0 ? pair : pair + 1;
    draft = {
      zone,
      from: point,
      to: point,
      add: event.metaKey || event.ctrlKey,
      pointerId: event.pointerId,
      // Half a column to spare on each side, for an unsteady finger.
      label:
        zone === "hour"
          ? { from: Math.min(pair, column) - 0.5, to: Math.max(pair + 2, column) + 0.5 }
          : null,
    };
    if (zone === "cell") focusCell(point.row, point.hour);
    showDraftTooltip();
  }

  function handlePointerMove(event: PointerEvent) {
    if (!draft || draft.pointerId !== event.pointerId) return;
    const { point, column } = locate(event);
    if (draft.label && column >= draft.label.from && column < draft.label.to) return;
    if (!draft.label && point.row === draft.to.row && point.hour === draft.to.hour) return;
    // Once off its label, a drag follows single columns, even back over it.
    draft = { ...draft, to: point, label: null };
    showDraftTooltip();
  }

  function handlePointerUp(event: PointerEvent) {
    if (!draft || draft.pointerId !== event.pointerId) return;
    tooltip = null;
    commitDraft();
  }

  function cancelDraft() {
    draft = null;
    tooltip = null;
  }

  // Shows the block being drawn and how many messages it holds.
  function showDraftTooltip() {
    if (!draft || !draftBlock || !grid || !chartEl) return;
    const rect = chartEl.getBoundingClientRect();
    const scale = rect.width > 0 ? rect.width / chartWidth : 1;
    const { zone, from, to } = draft;
    const firstHour = zone === "day" ? 0 : Math.min(from.hour, to.hour);
    const lastHour = zone === "day" ? 23 : Math.max(from.hour, to.hour);
    const top = zone === "hour" ? 0 : Math.min(from.row, to.row);
    let messages = 0;
    grid.forEach((row, rowIdx) => {
      for (const cell of row.hours) {
        if (draftBlock.has(weekHour(rowIdx, cell.hour))) messages += cell.value;
      }
    });
    tooltip = {
      x: rect.left + (ROW_LABEL_WIDTH + ((firstHour + lastHour + 1) / 2) * cellStep) * scale,
      y: rect.top + (COL_LABEL_HEIGHT + top * ROW_STEP) * scale - 4,
      text: `${weekHoursLabel(draftBlock)} · ${formatCount(messages)}`,
    };
  }

  function focusCell(rowIdx: number, hour: number) {
    activeRow = rowIdx;
    activeHour = hour;
    chartEl
      ?.querySelector<SVGElement>(`[data-how-row="${rowIdx}"][data-how-hour="${hour}"]`)
      ?.focus({ preventScroll: draft?.pointerId != null });
  }

  function handleCellKeydown(event: KeyboardEvent, row: number, hour: number) {
    if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      selectCell({ row, hour }, event.metaKey || event.ctrlKey);
      return;
    }
    if (event.key === "Escape") {
      if (!draft && analytics.selectedWeekHours.size === 0) return;
      event.preventDefault();
      event.stopPropagation();
      if (draft) cancelDraft();
      else analytics.clearTimeFilter();
      return;
    }
    const moves: Record<string, GridPoint> = {
      ArrowRight: { row, hour: Math.min(23, hour + 1) },
      ArrowLeft: { row, hour: Math.max(0, hour - 1) },
      ArrowDown: { row: Math.min(6, row + 1), hour },
      ArrowUp: { row: Math.max(0, row - 1), hour },
      Home: { row, hour: 0 },
      End: { row, hour: 23 },
    };
    const to = moves[event.key];
    if (!to) return;
    event.preventDefault();
    if (event.shiftKey) {
      draft = {
        zone: "cell",
        from: draft?.from ?? { row, hour },
        to,
        add: event.metaKey || event.ctrlKey,
        pointerId: null,
        label: null,
      };
    }
    focusCell(to.row, to.hour);
    if (event.shiftKey) showDraftTooltip();
  }

  function handleKeyup(event: KeyboardEvent) {
    if (event.key !== "Shift" || draft?.pointerId !== null) return;
    tooltip = null;
    commitDraft();
  }

  function handleFocusOut(event: FocusEvent) {
    if (draft?.pointerId !== null) return;
    if (event.relatedTarget instanceof Node && chartEl?.contains(event.relatedTarget)) return;
    cancelDraft();
  }
</script>

<div class="how-container">
  <PanelStatus
    hasData={analytics.hourOfWeek !== null}
    pending={analytics.querying.hourOfWeek}
    since={analytics.queriedAt.hourOfWeek}
    error={analytics.errors.hourOfWeek}
    onRetry={() => analytics.fetchHourOfWeek()}
    skeleton={{
      kind: "cells",
      columns: 24,
      left: ROW_LABEL_WIDTH,
      top: COL_LABEL_HEIGHT,
      bottom: COL_LABEL_HEIGHT,
    }}
    height={svgHeight}
  />
  {#if grid}
    <div
      class="how-chart"
      class:dragging={draft !== null}
      role="presentation"
      bind:this={chartEl}
      bind:clientWidth={availableWidth}
      onpointerdown={handlePointerDown}
      onpointermove={handlePointerMove}
      onpointerup={handlePointerUp}
      onpointercancel={cancelDraft}
      onkeyup={handleKeyup}
      onfocusout={handleFocusOut}
    >
      <Chart width={chartWidth} height={svgHeight} padding={0}>
        <Layer class="how-svg">
          {#each { length: 24 } as _, hour}
            <Text
              value={hour}
              x={hour * cellStep + ROW_LABEL_WIDTH + cellWidth / 2}
              y={hour % 2 === 0 ? COL_LABEL_HEIGHT - 7 : svgHeight - 8}
              class={`hour-label${WEEK_ROWS.every((_, row) => selection.has(weekHour(row, hour))) ? " active-label" : ""}`}
              textAnchor="middle"
              aria-hidden="true"
            />
          {/each}

          {#each grid as row, rowIdx}
            <Text
              value={row.day}
              x={ROW_LABEL_WIDTH - 4}
              y={rowIdx * ROW_STEP + COL_LABEL_HEIGHT + CELL_HEIGHT - 7}
              class={`day-label${row.hours.every((cell) => selection.has(weekHour(rowIdx, cell.hour))) ? " active-label" : ""}`}
              textAnchor="end"
              aria-hidden="true"
            />
          {/each}

          <!-- One tab stop for the whole matrix; arrow keys move between cells. -->
          <g
            role="grid"
            aria-multiselectable="true"
            aria-label={m.analytics_activity_by_day_hour()}
          >
            {#each grid as row, rowIdx}
              <g role="row" aria-label={row.day}>
                {#each row.hours as cell}
                  <Rect
                    x={cell.hour * cellStep + ROW_LABEL_WIDTH}
                    y={rowIdx * ROW_STEP + COL_LABEL_HEIGHT}
                    width={cellWidth}
                    height={CELL_HEIGHT}
                    rx={2}
                    fill={heatmapLevelColor(cell.level)}
                    class={`how-cell${selection.size === 0 ? "" : selection.has(weekHour(rowIdx, cell.hour)) ? " selected" : " dimmed"}`}
                    role="gridcell"
                    tabindex={rowIdx === activeRow && cell.hour === activeHour ? 0 : -1}
                    data-how-row={rowIdx}
                    data-how-hour={cell.hour}
                    aria-label={cellLabel(row.day, cell.hour, cell.value)}
                    aria-selected={selection.has(weekHour(rowIdx, cell.hour))}
                    onmouseenter={(event) => {
                      if (!draft)
                        showCellTooltip(event.currentTarget, row.day, cell.hour, cell.value);
                    }}
                    onmouseleave={() => {
                      if (!draft) tooltip = null;
                    }}
                    onfocus={(event) => {
                      activeRow = rowIdx;
                      activeHour = cell.hour;
                      if (!draft)
                        showCellTooltip(event.currentTarget, row.day, cell.hour, cell.value);
                    }}
                    onblur={() => {
                      if (!draft) tooltip = null;
                    }}
                    onclick={(event) => {
                      // Pointer clicks were handled on release. Assistive
                      // technology sends a click without one.
                      if (event.detail === 0) selectCell({ row: rowIdx, hour: cell.hour }, false);
                    }}
                    onkeydown={(event) => handleCellKeydown(event, rowIdx, cell.hour)}
                  />
                {/each}
              </g>
            {/each}
          </g>
        </Layer>
      </Chart>
    </div>

    {#if tooltip}
      <div class="tooltip" style="left: {tooltip.x}px; top: {tooltip.y}px;">
        <span>{tooltip.text}</span>
      </div>
    {/if}
  {:else if analytics.hourOfWeek}
    <div class="empty">{m.shared_no_data_for_period()}</div>
  {/if}
</div>

<style>
  .how-container {
    position: relative;
    flex: 1;
  }

  /* Vertical touch swipes still scroll the page. */
  .how-chart {
    /* 321px gives each pair of columns 24px. A narrower card lends its 12px
       side padding. */
    --chart-width: max(100%, min(321px, 100% + 24px));
    width: var(--chart-width);
    margin-inline: calc((100% - var(--chart-width)) / 2);
    min-width: 0;
    touch-action: pan-y;
    user-select: none;
  }

  .how-chart.dragging {
    cursor: crosshair;
  }

  .how-container :global(.how-svg) {
    display: block;
  }

  .how-container :global(.hour-label),
  .how-container :global(.day-label) {
    font-size: 11px;
    fill: var(--text-secondary);
    font-family: var(--font-sans);
    cursor: pointer;
  }

  .how-container :global(.hour-label:hover),
  .how-container :global(.day-label:hover) {
    fill: var(--text-primary);
  }

  .how-container :global(.active-label) {
    fill: var(--accent-blue);
    font-weight: 600;
  }

  /* Dim only the cell fill so keyboard focus and hover strokes stay at full
     opacity on dimmed cells. */
  .how-container :global(.how-cell) {
    cursor: pointer;
    transition: fill-opacity 0.15s;
  }

  /* Quiet cells are nearly as dark as dimmed ones, so outline the selection. */
  .how-container :global(.how-cell.selected) {
    stroke: var(--accent-blue);
    stroke-opacity: 0.6;
    stroke-width: 1;
  }

  .how-container :global(.how-cell:hover) {
    fill-opacity: 0.8;
    stroke: var(--text-muted);
    stroke-width: 1;
  }

  .how-container :global(.how-cell:focus-visible) {
    outline: none;
    stroke: var(--accent-blue);
    stroke-opacity: 1;
    stroke-width: 2;
  }

  .how-container :global(.how-cell.dimmed) {
    fill-opacity: 0.2;
  }

  .tooltip {
    position: fixed;
    transform: translateX(-50%) translateY(-100%);
    padding: 4px 8px;
    background: var(--text-primary);
    color: var(--bg-primary);
    font-size: 11px;
    border-radius: var(--radius-sm);
    white-space: nowrap;
    pointer-events: none;
    z-index: var(--z-tooltip);
  }

  .empty {
    color: var(--text-muted);
    font-size: 12px;
    padding: 24px;
    text-align: center;
  }
</style>
