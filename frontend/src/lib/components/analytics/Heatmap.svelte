<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { Chart, Layer, Rect, Text } from "layerchart";
  import { analytics } from "../../stores/analytics.svelte.js";
  import { Table } from "@kenn-io/kit-ui";
  import PanelStatus from "./PanelStatus.svelte";
  import type { HeatmapMetric } from "../../stores/analytics.svelte.js";
  import { formatDateTime, formatDayRange, getLocale, m } from "../../i18n/index.js";
  import { heatmapLevelColor } from "./heatmapRamp.js";

  const MAX_CELL_SIZE = 16;
  const MAX_CELL_GAP = 2;
  const MAX_CELL_STEP = MAX_CELL_SIZE + MAX_CELL_GAP;
  const LABEL_WIDTH = 36;
  const HEADER_HEIGHT = 16;
  const DAY_LABELS = ["", "Mon", "", "Wed", "", "Fri", ""];

  interface DayCell {
    date: string;
    value: number;
    level: number;
    dayOfWeek: number;
  }

  function metricLabel(metric: HeatmapMetric): string {
    switch (metric) {
      case "sessions":
        return m.analytics_metric_sessions();
      case "output_tokens":
        return m.analytics_metric_output_tokens();
      default:
        return m.analytics_metric_messages();
    }
  }

  let tooltip = $state<{
    x: number;
    y: number;
    text: string;
  } | null>(null);
  let chartAreaWidth = $state(0);

  function dayLabel(date: string): string {
    return formatDateTime(`${date}T00:00:00`, {
      month: "short",
      day: "numeric",
      year: "numeric",
    });
  }

  // Days being dragged over, in either direction. They become the filter only
  // when the drag ends, so a drag loads the dashboard once.
  let draft = $state.raw<{ from: DayCell; to: DayCell; pointerId: number } | null>(null);
  let scrollEl = $state<HTMLDivElement>();
  // Escape clears the selection only after the last press was on this chart.
  let pressedHere = false;

  const selection = $derived.by<{ from: string; to: string } | null>(() => {
    if (draft) {
      const [from, to] = [draft.from.date, draft.to.date].sort();
      return { from: from!, to: to! };
    }
    if (analytics.selectedDate) {
      return { from: analytics.selectedDate, to: analytics.selectedDate };
    }
    return analytics.selectedActivityRange;
  });

  function isSelected(cell: DayCell): boolean {
    return selection !== null && cell.date >= selection.from && cell.date <= selection.to;
  }

  function showTooltip(target: Element, text: string) {
    const rect = target.getBoundingClientRect();
    tooltip = { x: rect.left + rect.width / 2, y: rect.top - 4, text };
  }

  function valueLabel(value: number): string {
    return `${formatCount(value)} ${metricLabel(analytics.metric)}`;
  }

  // The day under the pointer, or the nearest one past an edge.
  function cellAt(event: PointerEvent): DayCell {
    const rect = scrollEl!.getBoundingClientRect();
    // The app's zoom setting scales the rendered size but not chart units.
    const scale = rect.width > 0 ? rect.width / scrollEl!.offsetWidth || 1 : 1;
    const col = Math.floor(((event.clientX - rect.left) / scale - LABEL_WIDTH) / cellStep);
    const row = Math.floor(((event.clientY - rect.top) / scale - HEADER_HEIGHT) / cellStep);
    const days = grid.cols.flat();
    const week = Math.min(grid.cols.length - 1, Math.max(0, col));
    const index = week * 7 + Math.min(6, Math.max(0, row)) - days[0]!.dayOfWeek;
    return days[Math.min(days.length - 1, Math.max(0, index))]!;
  }

  function handlePointerDown(event: PointerEvent) {
    if (event.button !== 0 || !event.isPrimary) return;
    if (!(event.target instanceof Element) || !event.target.closest(".heatmap-cell")) return;
    event.preventDefault();
    scrollEl!.setPointerCapture?.(event.pointerId);
    const cell = cellAt(event);
    draft = { from: cell, to: cell, pointerId: event.pointerId };
  }

  function handlePointerMove(event: PointerEvent) {
    if (!draft || draft.pointerId !== event.pointerId) return;
    const to = cellAt(event);
    if (to.date === draft.to.date) return;
    draft = { ...draft, to };
    const total = grid.cols.flat().reduce((sum, day) => sum + (isSelected(day) ? day.value : 0), 0);
    const target = scrollEl!.querySelector(`[data-date="${to.date}"]`);
    if (target) {
      showTooltip(
        target,
        `${formatDayRange(selection!.from, selection!.to, false)} · ${valueLabel(total)}`,
      );
      // Above the grid, so the label does not cover the days being selected.
      tooltip!.y = scrollEl!.getBoundingClientRect().top;
    }
  }

  function handlePointerUp(event: PointerEvent) {
    if (!draft || draft.pointerId !== event.pointerId) return;
    const { from, to } = selection!;
    const pressed = draft.from;
    draft = null;
    tooltip = null;
    const current = analytics.selectedActivityRange;
    if (current?.from === from && current.to === to) {
      analytics.clearActivitySelection();
    } else if (from === to) {
      // A day without activity has nothing to show, unless it is selected
      // and the click clears it.
      if (pressed.value > 0 || analytics.selectedDate === from) analytics.selectDate(from);
    } else {
      analytics.setActivitySelection(from, to);
    }
  }

  function cancelDraft() {
    draft = null;
    tooltip = null;
  }

  function handleWindowPointerDown(event: PointerEvent) {
    pressedHere = event.target instanceof Node && !!scrollEl?.contains(event.target);
  }

  function handleWindowKeydown(event: KeyboardEvent) {
    if (event.key !== "Escape") {
      // Any other key may open a control that needs Escape itself.
      pressedHere = false;
      return;
    }
    if (!pressedHere || !selection) return;
    event.preventDefault();
    event.stopImmediatePropagation();
    if (draft) cancelDraft();
    else if (analytics.selectedDate) analytics.clearDate();
    else analytics.clearActivitySelection();
  }

  // Use a simple pre-computed grid
  const grid = $derived.by(() => {
    const entries = analytics.heatmap?.entries;
    if (!entries || entries.length === 0) {
      return { cols: [] as DayCell[][], months: [] as { col: number; label: string }[] };
    }

    const cols: DayCell[][] = [];
    let currentCol: DayCell[] = [];
    let lastMonth = "";
    const monthLabels: { col: number; label: string }[] = [];

    for (let i = 0; i < entries.length; i++) {
      const entry = entries[i]!;
      const d = new Date(entry.date + "T00:00:00");
      const dow = d.getDay();
      const cell: DayCell = {
        date: entry.date,
        value: entry.value,
        level: entry.level,
        dayOfWeek: dow,
      };

      // New column on Sunday (except first entry)
      if (i > 0 && dow === 0) {
        cols.push(currentCol);
        currentCol = [];
      }

      const month = d.toLocaleString(getLocale(), { month: "short" });
      if (month !== lastMonth && dow <= 3) {
        monthLabels.push({ col: cols.length, label: month });
        lastMonth = month;
      }

      currentCol.push(cell);
    }
    if (currentCol.length > 0) {
      cols.push(currentCol);
    }

    return { cols, months: monthLabels };
  });

  const activeDays = $derived(grid.cols.flat().filter((cell) => cell.value > 0));

  // The weeks the chart will have once loaded. The server sends at most a year.
  const expectedColumns = $derived.by(() => {
    const from = new Date(analytics.from + "T00:00:00Z");
    const to = new Date(analytics.to + "T00:00:00Z");
    const days = Math.min(366, (to.getTime() - from.getTime()) / 86_400_000 + 1);
    const firstDay = (((to.getUTCDay() - days + 1) % 7) + 7) % 7;
    return Math.ceil((firstDay + days) / 7);
  });
  const columns = $derived(grid.cols.length || expectedColumns);

  const cellStep = $derived.by(() => {
    if (chartAreaWidth === 0) {
      return MAX_CELL_STEP;
    }
    return Math.min(MAX_CELL_STEP, Math.max(1, (chartAreaWidth - LABEL_WIDTH - 4) / columns));
  });
  const cellGap = $derived(Math.min(MAX_CELL_GAP, cellStep * 0.2));
  const cellSize = $derived(Math.max(1, cellStep - cellGap));
  const svgWidth = $derived(columns * cellStep + LABEL_WIDTH + 4);
  const svgHeight = $derived(7 * cellStep + HEADER_HEIGHT + 4);
</script>

<svelte:window
  onpointerdowncapture={handleWindowPointerDown}
  onkeydowncapture={handleWindowKeydown}
/>

<div class="heatmap-container" bind:clientWidth={chartAreaWidth}>
  <div class="heatmap-header">
    <h3 class="chart-title">{m.analytics_activity_title()}</h3>
    <div class="metric-toggle">
      <button
        class="toggle-btn"
        class:active={analytics.metric === "messages"}
        onclick={() => analytics.setMetric("messages")}
      >
        {m.analytics_metric_messages()}
      </button>
      <button
        class="toggle-btn"
        class:active={analytics.metric === "sessions"}
        onclick={() => analytics.setMetric("sessions")}
      >
        {m.analytics_metric_sessions()}
      </button>
      <button
        class="toggle-btn"
        class:active={analytics.metric === "output_tokens"}
        onclick={() => analytics.setMetric("output_tokens")}
      >
        {m.analytics_metric_output_tokens()}
      </button>
    </div>
  </div>

  <PanelStatus
    hasData={analytics.heatmap !== null}
    pending={analytics.querying.heatmap}
    since={analytics.queriedAt.heatmap}
    error={analytics.errors.heatmap}
    onRetry={() => analytics.fetchHeatmap()}
    skeleton={{ kind: "cells", columns, left: LABEL_WIDTH, top: HEADER_HEIGHT, width: svgWidth }}
    height={svgHeight + 4}
  />
  {#if analytics.heatmap?.entries_from && analytics.heatmap.entries_from > analytics.from}
    <div class="clamp-note">{m.analytics_heatmap_showing_recent_year()}</div>
  {/if}
  {#if grid.cols.length > 0}
    <!-- Clicking or dragging days is a pointer shortcut; the date range picker
         can filter to the same days from the keyboard. Screen readers read the
         active days from the table below instead of a year of unlabelled
         squares. -->
    <div
      class="heatmap-scroll"
      class:dragging={draft !== null}
      aria-hidden="true"
      bind:this={scrollEl}
      onpointerdown={handlePointerDown}
      onpointermove={handlePointerMove}
      onpointerup={handlePointerUp}
      onpointercancel={cancelDraft}
    >
      <Chart width={svgWidth} height={svgHeight} padding={0}>
        <Layer class="heatmap-svg">
          {#each DAY_LABELS as label, i}
            {#if label}
              <Text
                value={label}
                x={LABEL_WIDTH - 4}
                y={i * cellStep + HEADER_HEIGHT + cellSize - 1}
                class="day-label"
                textAnchor="end"
              />
            {/if}
          {/each}

          {#each grid.months as month}
            <Text
              value={month.label}
              x={month.col * cellStep + LABEL_WIDTH}
              y={HEADER_HEIGHT - 4}
              class="month-label"
            />
          {/each}

          {#each grid.cols as col, colIdx}
            {#each col as cell}
              <Rect
                x={colIdx * cellStep + LABEL_WIDTH}
                y={cell.dayOfWeek * cellStep + HEADER_HEIGHT}
                width={cellSize}
                height={cellSize}
                rx={2}
                fill={heatmapLevelColor(cell.level)}
                class={`heatmap-cell clickable${isSelected(cell) ? " selected" : selection ? " dimmed" : ""}`}
                data-date={cell.date}
                onmouseenter={(event) => {
                  if (!draft) {
                    showTooltip(
                      event.currentTarget,
                      `${dayLabel(cell.date)}: ${valueLabel(cell.value)}`,
                    );
                  }
                }}
                onmouseleave={() => {
                  if (!draft) tooltip = null;
                }}
              />
            {/each}
          {/each}
        </Layer>
      </Chart>
    </div>

    <!-- A screen-reader copy of the chart data: never shown, so nothing to sort. -->
    <Table bare unsorted class="kit-sr-only">
      <caption>
        {m.analytics_activity_title()}
      </caption>
      <thead>
        <tr>
          <th scope="col">{m.analytics_skill_trend_date()}</th>
          <th scope="col">{metricLabel(analytics.metric)}</th>
        </tr>
      </thead>
      <tbody>
        {#each activeDays as cell (cell.date)}
          <tr>
            <th scope="row">{dayLabel(cell.date)}</th>
            <td>{formatCount(cell.value)}</td>
          </tr>
        {/each}
      </tbody>
    </Table>

    {#if tooltip}
      <div class="tooltip" style="left: {tooltip.x}px; top: {tooltip.y}px;">
        <span>{tooltip.text}</span>
      </div>
    {/if}
  {:else if analytics.heatmap}
    <div class="empty" style:height="{svgHeight + 4}px">{m.shared_no_data_for_period()}</div>
  {/if}
</div>

<style>
  .heatmap-container {
    position: relative;
    flex: 1;
  }

  .heatmap-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-bottom: 8px;
  }

  .chart-title {
    font-size: 12px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .metric-toggle {
    display: flex;
    gap: 2px;
    padding: 2px;
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }

  .toggle-btn {
    height: 22px;
    padding: 0 8px;
    border-radius: var(--radius-sm);
    font-size: 11px;
    font-weight: 500;
    color: var(--text-muted);
    cursor: pointer;
    transition:
      background 0.1s,
      color 0.1s;
  }

  .toggle-btn:hover {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }

  /* Shared selected-segment idiom (app.css): raised pill, medium weight. */
  .toggle-btn.active {
    background: var(--selected-strong-bg);
    box-shadow: var(--selected-strong-edge);
    color: var(--text-primary);
    font-weight: var(--selected-strong-weight);
  }

  .heatmap-scroll {
    overflow: hidden;
    padding-bottom: 4px;
    min-width: 0;
    /* Vertical touch swipes still scroll the page. */
    touch-action: pan-y;
    user-select: none;
  }

  .heatmap-scroll.dragging {
    cursor: crosshair;
  }

  .heatmap-container :global(.heatmap-svg) {
    display: block;
    margin: 0 auto;
  }

  .heatmap-container :global(.day-label),
  .heatmap-container :global(.month-label) {
    font-size: 11px;
    fill: var(--text-secondary);
    font-family: var(--font-sans);
  }

  .heatmap-container :global(.heatmap-cell.clickable) {
    cursor: pointer;
  }

  .heatmap-container :global(.heatmap-cell.clickable:hover) {
    opacity: 0.8;
    stroke: var(--text-muted);
    stroke-width: 1;
  }

  .heatmap-container :global(.heatmap-cell.selected) {
    stroke: var(--accent-blue);
    stroke-opacity: 0.6;
    stroke-width: 1;
  }

  .heatmap-container :global(.heatmap-cell.dimmed) {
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

  .clamp-note {
    color: var(--text-muted);
    font-size: 11px;
    margin-bottom: 4px;
  }

  /* As tall as the chart, so a selection with no data moves nothing. */
  .empty {
    display: grid;
    place-items: center;
    color: var(--text-muted);
    font-size: 12px;
    text-align: center;
  }
</style>
