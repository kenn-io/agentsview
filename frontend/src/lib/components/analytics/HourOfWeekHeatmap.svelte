<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { Chart, Layer, Rect, Text } from "layerchart";
  import { Typeahead, type TypeaheadOption } from "@kenn-io/kit-ui";
  import { analytics } from "../../stores/analytics.svelte.js";
  import PanelStatus from "./PanelStatus.svelte";
  import { m } from "../../i18n/index.js";
  import {
    heatmapLevel,
    heatmapLevelColor,
    quartileThresholds,
  } from "./heatmapRamp.js";

  const CELL_GAP = 2;
  const CELL_HEIGHT = 17;
  const ROW_STEP = CELL_HEIGHT + CELL_GAP;
  const ROW_LABEL_WIDTH = 29;
  const COL_LABEL_HEIGHT = 18;
  const FALLBACK_WIDTH = 480;
  const DAYS = [
    { label: "Sun", dayIdx: 6 },
    { label: "Mon", dayIdx: 0 },
    { label: "Tue", dayIdx: 1 },
    { label: "Wed", dayIdx: 2 },
    { label: "Thu", dayIdx: 3 },
    { label: "Fri", dayIdx: 4 },
    { label: "Sat", dayIdx: 5 },
  ];

  const dayOptions: TypeaheadOption[] = DAYS.map((day) => ({
    name: String(day.dayIdx),
    label: day.label,
  }));

  const hourOptions: TypeaheadOption[] = Array.from({ length: 24 }, (_, hour) => ({
    name: String(hour),
    label: `${String(hour).padStart(2, "0")}:00`,
  }));

  const selectedDayValue = $derived(
    analytics.selectedDow === null ? "" : String(analytics.selectedDow),
  );
  const selectedHourValue = $derived(
    analytics.selectedHour === null ? "" : String(analytics.selectedHour),
  );

  let chartEl = $state<HTMLDivElement>();
  let activeRow = $state(0);
  let activeHour = $state(0);

  $effect(() => {
    if (analytics.selectedDow !== null) {
      const idx = DAYS.findIndex((day) => day.dayIdx === analytics.selectedDow);
      if (idx >= 0) activeRow = idx;
    }
    if (analytics.selectedHour !== null) {
      activeHour = analytics.selectedHour;
    }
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
      dayIdx: number;
      hours: {
        hour: number;
        value: number;
        level: number;
      }[];
    }[] = [];
    for (const day of DAYS) {
      const hours: {
        hour: number;
        value: number;
        level: number;
      }[] = [];
      for (let h = 0; h < 24; h++) {
        const value = lookup.get(`${day.dayIdx}:${h}`) ?? 0;
        hours.push({
          hour: h,
          value,
          level: heatmapLevel(value, thresholds),
        });
      }
      rows.push({
        day: day.label,
        dayIdx: day.dayIdx,
        hours,
      });
    }
    return rows;
  });

  let availableWidth = $state(0);
  const chartWidth = $derived(availableWidth || FALLBACK_WIDTH);
  const cellStep = $derived(
    Math.max((chartWidth - ROW_LABEL_WIDTH - 4) / 24, 1),
  );
  const cellWidth = $derived(Math.max(cellStep - CELL_GAP, 1));
  const svgHeight = COL_LABEL_HEIGHT + 7 * ROW_STEP + 4;

  function showCellTooltip(
    target: EventTarget | null,
    day: string,
    hour: number,
    value: number,
  ) {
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

  function handleCellLeave() {
    tooltip = null;
  }

  function handleCellClick(dow: number, hour: number) {
    analytics.selectHourOfWeek(dow, hour);
  }

  function handleDayClick(dow: number) {
    analytics.selectHourOfWeek(dow, null);
  }

  function handleHourClick(hour: number) {
    analytics.selectHourOfWeek(null, hour);
  }

  function handleDaySelect(value: string) {
    const nextDow = value === "" ? null : Number(value);
    if (nextDow === analytics.selectedDow) return;
    analytics.selectHourOfWeek(nextDow, analytics.selectedHour);
  }

  function handleHourSelect(value: string) {
    const nextHour = value === "" ? null : Number(value);
    if (nextHour === analytics.selectedHour) return;
    analytics.selectHourOfWeek(analytics.selectedDow, nextHour);
  }

  function focusCell(rowIdx: number, hour: number) {
    activeRow = rowIdx;
    activeHour = hour;
    chartEl
      ?.querySelector<SVGElement>(`[data-how-row="${rowIdx}"][data-how-hour="${hour}"]`)
      ?.focus();
  }

  function handleCellKeydown(
    event: KeyboardEvent,
    rowIdx: number,
    dow: number,
    hour: number,
  ) {
    if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      handleCellClick(dow, hour);
    } else if (event.key === "ArrowRight") {
      event.preventDefault();
      focusCell(rowIdx, Math.min(23, hour + 1));
    } else if (event.key === "ArrowLeft") {
      event.preventDefault();
      focusCell(rowIdx, Math.max(0, hour - 1));
    } else if (event.key === "ArrowDown") {
      event.preventDefault();
      focusCell(Math.min(DAYS.length - 1, rowIdx + 1), hour);
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      focusCell(Math.max(0, rowIdx - 1), hour);
    } else if (event.key === "Home") {
      event.preventDefault();
      focusCell(rowIdx, 0);
    } else if (event.key === "End") {
      event.preventDefault();
      focusCell(rowIdx, 23);
    }
  }

  function isDimmed(dow: number, hour: number): boolean {
    const sd = analytics.selectedDow;
    const sh = analytics.selectedHour;
    if (sd === null && sh === null) return false;
    if (sd !== null && sh !== null) {
      return dow !== sd || hour !== sh;
    }
    if (sd !== null) return dow !== sd;
    return hour !== sh;
  }

</script>

<div class="how-container">
  <PanelStatus
    hasData={analytics.hourOfWeek !== null}
    pending={analytics.querying.hourOfWeek}
    error={analytics.errors.hourOfWeek}
    onRetry={() => analytics.fetchHourOfWeek()}
  />
  {#if grid}
    <!-- Full-size equivalent controls for selecting any day, hour, or exact
         day/hour pair without precision clicking the compact heatmap cells. -->
    <div class="how-controls">
      <Typeahead
        options={dayOptions}
        value={selectedDayValue}
        fallbackLabel={m.analytics_hour_of_week_all_days()}
        placeholder={m.analytics_hour_of_week_day_label()}
        title={m.analytics_hour_of_week_day_label()}
        emptyLabel={m.analytics_hour_of_week_no_matching_days()}
        allowClear={analytics.selectedDow !== null}
        clearLabel={m.analytics_hour_of_week_all_days()}
        onselect={handleDaySelect}
      />
      <Typeahead
        options={hourOptions}
        value={selectedHourValue}
        fallbackLabel={m.analytics_hour_of_week_all_hours()}
        placeholder={m.analytics_hour_of_week_hour_label()}
        title={m.analytics_hour_of_week_hour_label()}
        emptyLabel={m.analytics_hour_of_week_no_matching_hours()}
        allowClear={analytics.selectedHour !== null}
        clearLabel={m.analytics_hour_of_week_all_hours()}
        onselect={handleHourSelect}
      />
    </div>
    <div class="how-chart" bind:this={chartEl} bind:clientWidth={availableWidth}>
      <Chart
        width={chartWidth}
        height={svgHeight}
        padding={0}
      >
        <Layer class="how-svg">
          {#each [0, 3, 6, 9, 12, 15, 18, 21] as hour}
            <Text
              value={hour}
              x={hour * cellStep + ROW_LABEL_WIDTH + cellWidth / 2}
              y={COL_LABEL_HEIGHT - 4}
              class={`hour-label${analytics.selectedHour === hour ? " active-label" : ""}`}
              textAnchor="middle"
              aria-hidden="true"
              onclick={() => handleHourClick(hour)}
            />
          {/each}

          {#each grid as row, rowIdx}
            <Text
              value={row.day}
              x={ROW_LABEL_WIDTH - 4}
              y={rowIdx * ROW_STEP + COL_LABEL_HEIGHT + CELL_HEIGHT - 2}
              class={`day-label${analytics.selectedDow === row.dayIdx ? " active-label" : ""}`}
              textAnchor="end"
              aria-hidden="true"
              onclick={() => handleDayClick(row.dayIdx)}
            />
          {/each}

          <!-- One tab stop for the whole matrix; arrow keys move between cells. -->
          <g role="grid" aria-label={m.analytics_activity_by_day_hour()}>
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
                    class={`how-cell${isDimmed(row.dayIdx, cell.hour) ? " dimmed" : ""}`}
                    role="gridcell"
                    tabindex={rowIdx === activeRow && cell.hour === activeHour ? 0 : -1}
                    data-how-row={rowIdx}
                    data-how-hour={cell.hour}
                    aria-label={cellLabel(row.day, cell.hour, cell.value)}
                    aria-selected={analytics.selectedDow === row.dayIdx &&
                      analytics.selectedHour === cell.hour}
                    onmouseenter={(event) =>
                      showCellTooltip(event.currentTarget, row.day, cell.hour, cell.value)}
                    onmouseleave={handleCellLeave}
                    onfocus={(event) => {
                      activeRow = rowIdx;
                      activeHour = cell.hour;
                      showCellTooltip(event.currentTarget, row.day, cell.hour, cell.value);
                    }}
                    onblur={handleCellLeave}
                    onclick={() => handleCellClick(row.dayIdx, cell.hour)}
                    onkeydown={(event) =>
                      handleCellKeydown(event, rowIdx, row.dayIdx, cell.hour)}
                  />
                {/each}
              </g>
            {/each}
          </g>
        </Layer>
      </Chart>
    </div>

    {#if tooltip}
      <div
        class="tooltip"
        style="left: {tooltip.x}px; top: {tooltip.y}px;"
      >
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

  .how-controls {
    --typeahead-control-height: 26px;
    --typeahead-control-font-size: 11px;
    --typeahead-min-width: 96px;
    --typeahead-max-width: 120px;
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: flex-end;
    gap: 6px;
    margin-bottom: 6px;
  }

  .how-chart {
    width: 100%;
    min-width: 0;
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

  .how-container :global(.how-cell:hover) {
    fill-opacity: 0.8;
    stroke: var(--text-muted);
    stroke-width: 1;
  }

  .how-container :global(.how-cell:focus-visible) {
    outline: none;
    stroke: var(--accent-blue);
    stroke-width: 1.5;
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
