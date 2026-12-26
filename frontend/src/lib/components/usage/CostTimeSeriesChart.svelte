<script lang="ts">
  import { Area, Chart, Layer, Line, Rect, Text } from "layerchart";
  import {
    Button,
    SegmentedControl,
    type SegmentedControlOption,
  } from "@kenn-io/kit-ui";
  import { seriesSwatchBackground, type SeriesStyle } from "@kenn-io/kit-ui/utils/palette";
  import { scaleLinear } from "d3-scale";
  import { curveLinear, curveMonotoneX } from "d3-shape";
  import { usage } from "../../stores/usage.svelte.js";
  import type { GroupBy, TimeSeriesView } from "../../stores/usagePreferences.js";
  import { branchLabel, branchFilterToken } from "../../branchFilters.js";
  import { formatDateTime, m } from "../../i18n/index.js";
  import { formatMoney, moneyFromMicrodollars } from "../../money.js";
  import { sumSelectedTokens } from "../../stores/usageTokenTypes.js";
  import { addDays } from "../../utils/dates.js";
  import { formatCount } from "../../utils/format.js";
  import { seriesPaint } from "../../utils/seriesPaint.js";
  import SeriesPatternDefs from "../shared/SeriesPatternDefs.svelte";
  import type {
    DbDailyUsageEntry,
    UsageSummaryResponse,
  } from "../../api/generated/index";

  interface Props {
    styleMap: ReadonlyMap<string, SeriesStyle>;
  }

  let { styleMap }: Props = $props();

  const uid = $props.id();

  // Plot geometry matches the Activity timeline.
  const TOP_PAD = 8;
  const PLOT_H = 160;
  const X_LABEL_H = 18;
  const MIN_Y_LABEL_W = 32;
  const Y_LABEL_CHAR_W = 7;
  const Y_LABEL_GAP = 6;
  const RIGHT_PAD = 16;
  const TICK_TARGET = 4;
  const PLOT_BOTTOM = TOP_PAD + PLOT_H;
  const SVG_H = PLOT_BOTTOM + X_LABEL_H;
  const DAY_MS = 86_400_000;
  const MAX_SERIES = 10;
  const MIN_SERIES_SHARE = 0.005;
  // A day with usage stays visible beside a day hundreds of times larger.
  const MIN_BAR_H = 2;
  // A seam covers part of its segment, so shorter segments go without one.
  const MIN_SEAMED_H = 3;
  const SEAM_H = 1;

  interface Point {
    date: string;
    time: number;
    values: Record<string, number>;
  }

  function dateTime(date: string): number {
    return Date.parse(`${date}T00:00:00Z`);
  }

  const groupBy = $derived(usage.toggles.timeSeries.groupBy);
  const isTokenMode = $derived(usage.mode === "token");
  const chartTitle = $derived(
    isTokenMode
      ? m.usage_tokens_over_time_title()
      : m.usage_cost_over_time_title(),
  );

  function breakdownTokens(b: {
    inputTokens: number;
    outputTokens: number;
    cacheCreationTokens: number;
    cacheReadTokens: number;
  }): number {
    return sumSelectedTokens(b, usage.selectedTokenTypes);
  }

  const noBranchLabel = $derived(m.shared_no_branch());

  // key is the stable series identity (opaque project key or branch
  // token); label is the human-readable name shown in the legend.
  function breakdownItems(
    day: DbDailyUsageEntry,
    groupBy: GroupBy,
  ): Array<{ key: string; label: string; value: number }> {
    switch (groupBy) {
      case "project":
        return (day.projectBreakdowns ?? []).map((b) => ({
          key: b.project_key,
          label: b.project,
          value: isTokenMode
            ? breakdownTokens(b)
            : b.cost.microdollars,
        }));
      case "model":
        return (day.modelBreakdowns ?? []).map((b) => ({
          key: b.modelName,
          label: b.modelName,
          value: isTokenMode
            ? breakdownTokens(b)
            : b.cost.microdollars,
        }));
      case "agent":
        return (day.agentBreakdowns ?? []).map((b) => ({
          key: b.agent,
          label: b.agent,
          value: isTokenMode
            ? breakdownTokens(b)
            : b.cost.microdollars,
        }));
      case "branch":
        return (day.branchBreakdowns ?? []).map((b) => {
          const token = branchFilterToken(b.project_key, b.branch);
          return {
            key: token,
            label: branchLabel(
              b.project || m.insights_page_unassigned_project(),
              b.branch,
              noBranchLabel,
            ),
            value: isTokenMode
              ? breakdownTokens(b)
              : b.cost.microdollars,
          };
        });
    }
  }

  function isSeriesVisible(key: string): boolean {
    if (groupBy === "project") return !usage.isProjectKeyExcluded(key);
    if (groupBy === "agent") return !usage.isAgentExcluded(key);
    if (groupBy === "model") return !usage.isModelExcluded(key);
    return true;
  }

  function fillMissingDailyEntries(
    summary: UsageSummaryResponse,
  ): DbDailyUsageEntry[] {
    const entriesByDate = new Map(
      summary.daily.map((entry) => [entry.date, entry]),
    );
    const daily: DbDailyUsageEntry[] = [];
    for (let date = summary.from; date <= summary.to;) {
      daily.push(entriesByDate.get(date) ?? {
        date,
        inputTokens: 0,
        outputTokens: 0,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        totalCost: { microdollars: 0 },
        modelsUsed: [],
        projectBreakdowns: [],
        modelBreakdowns: [],
        agentBreakdowns: [],
        machineBreakdowns: [],
        branchBreakdowns: [],
      });
      const nextDate = addDays(date, 1);
      if (!nextDate) break;
      date = nextDate;
    }
    return daily;
  }

  interface SeriesData {
    points: Point[];
    keys: string[];
    maxY: number;
    labels: Record<string, string>;
  }

  function buildSeries(summary: UsageSummaryResponse | null): SeriesData {
    if (!summary || summary.daily.length === 0) {
      return { points: [], keys: [], maxY: 0, labels: {} };
    }
    const daily = fillMissingDailyEntries(summary);

    // Sum the selected value per key across the whole range to find top N.
    const totals = new Map<string, number>();
    const labels: Record<string, string> = Object.create(null);
    let hasBreakdownData = false;
    for (const day of daily) {
      const items = breakdownItems(day, groupBy);
      hasBreakdownData ||= items.length > 0;
      for (const { key, label, value } of items) {
        if (!isSeriesVisible(key)) continue;
        labels[key] = label;
        totals.set(key, (totals.get(key) ?? 0) + value);
      }
    }

    if (groupBy === "branch") {
      // Branch breakdowns contain only session-attributable usage. Keep the
      // chart honest by making the remainder explicit instead of silently
      // plotting partial totals as if they were complete.
      let unattributedTotal = 0;
      for (const day of daily) {
        const attributed = breakdownItems(day, groupBy)
          .reduce((sum, item) => sum + item.value, 0);
        const total = isTokenMode
          ? breakdownTokens(day)
          : day.totalCost.microdollars;
        unattributedTotal += Math.max(0, total - attributed);
      }
      if (unattributedTotal > 0) {
        totals.set("__unattributed__", unattributedTotal);
        labels["__unattributed__"] = m.usage_unattributed();
      }
    }

    if (totals.size === 0) {
      if (hasBreakdownData) {
        return { points: [], keys: [], maxY: 0, labels };
      }
      const points = daily.map((d) => ({
        date: d.date,
        time: dateTime(d.date),
        values: {
          total: isTokenMode
            ? breakdownTokens(d)
            : d.totalCost.microdollars,
        },
      }));
      let maxY = 0;
      for (const pt of points) {
        if (pt.values.total > maxY) maxY = pt.values.total;
      }
      return { points, keys: ["total"], maxY, labels };
    }

    // Keep visible shares up to the series limit, then group the remainder.
    const ranked = [...totals.entries()]
      .sort((a, b) => b[1] - a[1]);
    // Shares use the visible total in this summary.
    const windowTotal = ranked.reduce((sum, [, value]) => sum + value, 0);
    const retained = ranked
      .filter(([, value]) => value > 0 && value >= windowTotal * MIN_SERIES_SHARE)
      .slice(0, MAX_SERIES);
    const topKeys = new Set(retained.map(([key]) => key));
    const hasOther = ranked.some(([key, value]) => !topKeys.has(key) && value > 0);

    const points: Point[] = [];
    for (const day of daily) {
      const values: Record<string, number> = Object.create(null);
      const items = breakdownItems(day, groupBy).filter(({ key }) =>
        isSeriesVisible(key)
      );

      for (const { key, value } of items) {
        if (topKeys.has(key)) {
          values[key] = (values[key] ?? 0) + value;
        } else {
          values["__other__"] =
            (values["__other__"] ?? 0) + value;
        }
      }
      if (groupBy === "branch") {
        const attributed = breakdownItems(day, groupBy)
          .reduce((sum, item) => sum + item.value, 0);
        const total = isTokenMode
          ? breakdownTokens(day)
          : day.totalCost.microdollars;
        const remainder = Math.max(0, total - attributed);
        if (remainder > 0) {
          const key = topKeys.has("__unattributed__")
            ? "__unattributed__"
            : "__other__";
          values[key] = (values[key] ?? 0) + remainder;
        }
      }
      points.push({ date: day.date, time: dateTime(day.date), values });
    }

    // Build ordered key list: top N by value desc, then
    // __other__ (displayed as "Other" in legend/labels).
    const keys = retained.map(([key]) => key);
    if (hasOther) keys.push("__other__");

    let maxY = 0;
    for (const pt of points) {
      let stack = 0;
      for (const k of keys) {
        stack += pt.values[k] ?? 0;
      }
      if (stack > maxY) maxY = stack;
    }

    return { points, keys, maxY, labels };
  }

  const seriesData = $derived(buildSeries(usage.timeSeriesSummary));
  // The legend lists the unselected view's series so selecting never changes its line count.
  const legendData = $derived(
    usage.colorSummary === usage.timeSeriesSummary ? seriesData : buildSeries(usage.colorSummary),
  );
  // Series qualifying within the selected summary follow the reference names, then Other once.
  const legendKeys = $derived.by(() => {
    const named = [...new Set([...legendData.keys, ...seriesData.keys])].filter((key) => key !== "__other__");
    return legendData.keys.includes("__other__") || seriesData.keys.includes("__other__") ? [...named, "__other__"] : named;
  });

  const view = $derived(usage.toggles.timeSeries.view);
  const viewOptions = $derived<SegmentedControlOption[]>([
    { value: "smooth", label: m.usage_chart_style_smooth() },
    { value: "lines", label: m.usage_chart_style_lines() },
    { value: "bars", label: m.usage_chart_style_bars() },
  ]);
  const groupByOptions = $derived<SegmentedControlOption[]>([
    { value: "project", label: m.analytics_col_project() },
    { value: "model", label: m.usage_model() },
    { value: "agent", label: m.analytics_col_agent() },
    { value: "branch", label: m.usage_branch() },
  ]);
  // A single day has no neighbor to draw an area toward.
  const drawBars = $derived(
    view === "bars" || seriesData.points.length === 1,
  );

  // niceScale picks a step from the 1/2/5 × 10ⁿ set so the
  // chosen max is an integer multiple of the step and every
  // tick lands on a round value.
  function niceScale(
    maxY: number,
  ): { step: number; max: number } {
    if (!Number.isFinite(maxY) || maxY <= 0) {
      return isTokenMode ? { step: 1, max: 1 } : { step: 10_000, max: 10_000 };
    }
    const rough = maxY / TICK_TARGET;
    const exp = Math.floor(Math.log10(rough));
    const base = Math.pow(10, exp);
    const normalized = rough / base;
    let mult: number;
    if (normalized <= 1) mult = 1;
    else if (normalized <= 2) mult = 2;
    else if (normalized <= 5) mult = 5;
    else mult = 10;
    const step = mult * base;
    const max = Math.ceil(maxY / step) * step;
    return { step, max };
  }

  const scale = $derived(niceScale(seriesData.maxY));

  const yTickValues = $derived.by(() => {
    const { step, max } = scale;
    if (max <= 0 || step <= 0) return [];
    const count = Math.round(max / step);
    return Array.from({ length: count + 1 }, (_, i) => step * i);
  });

  const yLabelWidth = $derived.by(() => {
    let maxLength = 0;
    for (const value of yTickValues) {
      maxLength = Math.max(maxLength, [...fmtYLabel(value)].length);
    }
    return Math.max(
      MIN_Y_LABEL_W,
      maxLength * Y_LABEL_CHAR_W + Y_LABEL_GAP,
    );
  });

  let containerEl: HTMLDivElement | undefined = $state();
  let containerWidth = $state(600);

  $effect(() => {
    if (!containerEl) return;
    const ro = new ResizeObserver((entries) => {
      const entry = entries[0];
      if (entry) containerWidth = Math.floor(entry.contentRect.width);
    });
    ro.observe(containerEl);
    return () => ro.disconnect();
  });

  const plotWidth = $derived(
    Math.max(containerWidth - yLabelWidth - RIGHT_PAD, 100),
  );
  const rangeStartMs = $derived(seriesData.points[0]?.time ?? 0);
  const rangeEndMs = $derived(
    (seriesData.points.at(-1)?.time ?? 0) + DAY_MS,
  );

  // Each day owns the cell [day start, next day start) on the x axis.
  function xForMs(ms: number): number {
    return yLabelWidth +
      ((ms - rangeStartMs) / (rangeEndMs - rangeStartMs)) * plotWidth;
  }

  function yForValue(value: number): number {
    return PLOT_BOTTOM - (value / scale.max) * PLOT_H;
  }

  const MUTED_STYLE: SeriesStyle = {
    color: "var(--text-muted)",
    fill: "solid",
    dash: "solid",
    marker: "circle",
  };

  // The folded tail recedes as a quiet grey in both themes; the named
  // series carry the chart.
  const OTHER_STYLE: SeriesStyle = { ...MUTED_STYLE, color: "var(--usage-series-other)" };

  function seriesStyle(key: string): SeriesStyle {
    if (key === "__other__") return OTHER_STYLE;
    if (key === "__unattributed__") return MUTED_STYLE;
    return styleMap.get(key) ?? MUTED_STYLE;
  }

  function seriesFill(key: string): string {
    return seriesPaint(uid, seriesStyle(key));
  }

  function seriesSwatch(key: string): string {
    return seriesSwatchBackground(seriesStyle(key));
  }

  function seriesLabel(key: string): string {
    return key === "__other__"
      ? m.shared_other()
      : seriesData.labels[key] ?? legendData.labels[key] ?? key;
  }

  const cells = $derived(seriesData.points.map((point, idx) => {
    const cellX = xForMs(point.time);
    const cellW = plotWidth / seriesData.points.length;
    const gap = Math.min(cellW * 0.2, 2);
    const keys = seriesData.keys.filter((key) => (point.values[key] ?? 0) > 0);
    const total = keys.reduce((sum, key) => sum + point.values[key]!, 0);
    const barH = Math.max(PLOT_BOTTOM - yForValue(total), MIN_BAR_H);
    let stacked = 0;
    const segments = keys.map((key, i) => {
      const value = point.values[key]!;
      const height = (value / total) * barH;
      stacked += value;
      return {
        key,
        y: PLOT_BOTTOM - (stacked / total) * barH,
        height,
        fill: seriesFill(key),
        seamed: i < keys.length - 1 && height >= MIN_SEAMED_H,
      };
    });
    return {
      idx,
      cellX,
      cellW,
      x: cellX + gap / 2,
      w: Math.max(cellW - gap, 1),
      segments,
      total,
    };
  }));

  // Area vertices sit at day centers so they line up with the bars.
  const areaLayers = $derived.by(() => {
    const below = seriesData.points.map(() => 0);
    return seriesData.keys.map((key) => ({
      key,
      fill: seriesFill(key),
      data: seriesData.points.map((point, i) => {
        const y0 = below[i] ?? 0;
        const y1 = y0 + (point.values[key] ?? 0);
        below[i] = y1;
        return { time: point.time + DAY_MS / 2, y0, y1 };
      }),
    }));
  });

  // Monotone curves never swing past a day's value or below zero.
  const areaCurve = $derived(view === "lines" ? curveLinear : curveMonotoneX);

  function dateLabel(date: string): string {
    return formatDateTime(`${date}T00:00:00`, {
      month: "short",
      day: "numeric",
    });
  }

  function tooltipDateLabel(date: string): string {
    return formatDateTime(`${date}T00:00:00`, {
      year: "numeric",
      month: "short",
      day: "numeric",
    });
  }

  const xTicks = $derived.by(() => {
    const pts = seriesData.points;
    const last = pts.length - 1;
    const step = Math.max(Math.ceil(pts.length / 6), 1);
    type XTick = { x: number; label: string; anchor: "start" | "middle" | "end" };
    return cells.flatMap((cell): XTick[] => {
      const index = cell.idx;
      const keep = index === 0 ||
        index === last ||
        (index % step === 0 && last - index >= step / 2);
      if (!keep) return [];
      const label = dateLabel(pts[index]!.date);
      // Narrow edge cells anchor their label inside the plot.
      if (cell.cellW < 48 && last > 0 && index === 0) {
        return [{ x: cell.cellX, label, anchor: "start" }];
      }
      if (cell.cellW < 48 && last > 0 && index === last) {
        return [{ x: cell.cellX + cell.cellW, label, anchor: "end" }];
      }
      return [{ x: cell.cellX + cell.cellW / 2, label, anchor: "middle" }];
    });
  });

  function fmtCostYLabel(v: number): string {
    if (scale.step < 10_000) {
      const digits = Math.ceil(-Math.log10(scale.step / 1_000_000));
      return formatMoney(moneyFromMicrodollars(v), { fractionDigits: digits });
    }
    return formatMoney(moneyFromMicrodollars(v));
  }

  function fmtYLabel(v: number): string {
    return isTokenMode ? formatCount(v) : fmtCostYLabel(v);
  }

  // Formats a tooltip value in the current mode: a token count or money.
  function fmtTooltipValue(v: number): string {
    return isTokenMode ? formatCount(v) : formatMoney(moneyFromMicrodollars(v));
  }

  // Series with nothing on this day are left out: a column of $0.00 rows
  // says nothing. Tiny non-zero values still show (as "<$0.01").
  function tooltipRows(point: Point) {
    return seriesData.keys
      .map((key) => ({
        key,
        label: seriesLabel(key),
        value: point.values[key] ?? 0,
        swatch: seriesSwatch(key),
        patterned: seriesStyle(key).fill !== "solid",
      }))
      .filter((row) => row.value > 0)
      .sort((a, b) => b.value - a.value);
  }

  let tooltip = $state<{ x: number; y: number; idx: number } | null>(null);
  let tooltipEl = $state<HTMLDivElement>();
  let tooltipPos = $state<{ left: number; top: number } | null>(null);
  const TIP_PAD = 8;

  // Clamp the measured tooltip inside the viewport, as the Activity
  // timeline does. It renders hidden for one frame while this measures it.
  $effect(() => {
    if (!tooltip || !tooltipEl) {
      tooltipPos = null;
      return;
    }
    const w = tooltipEl.offsetWidth;
    const h = tooltipEl.offsetHeight;
    const left = Math.min(
      Math.max(tooltip.x - w / 2, TIP_PAD),
      Math.max(window.innerWidth - w - TIP_PAD, TIP_PAD),
    );
    const top = Math.max(tooltip.y - h, TIP_PAD);
    tooltipPos = { left, top };
  });

  function showDayTip(event: MouseEvent, idx: number) {
    const rect = (event.currentTarget as Element).getBoundingClientRect();
    tooltip = { x: rect.left + rect.width / 2, y: rect.top - 4, idx };
  }

  function hideTip() {
    tooltip = null;
  }

  // Day hits are keyed by index; drop a hover captured against old data.
  $effect.pre(() => {
    void seriesData;
    void view;
    hideTip();
  });

  const tooltipPoint = $derived(
    tooltip ? seriesData.points[tooltip.idx] ?? null : null,
  );

  // Rows shown for the hovered day, computed once so the total and the
  // list below it always come from the same data.
  const tooltipRowsForPoint = $derived(
    tooltipPoint ? tooltipRows(tooltipPoint) : [],
  );

  // The day's total is the sum of the rows the tooltip lists, which are
  // the series drawn on the chart. Series hidden by the model, project,
  // or agent filters are not counted, so the total matches the stack
  // height rather than the summary cards. With a single row the total
  // would repeat it, so it is shown only for two or more rows.
  const tooltipTotal = $derived(
    tooltipRowsForPoint.length > 1
      ? tooltipRowsForPoint.reduce((sum, row) => sum + row.value, 0)
      : null,
  );

  const selectedRange = $derived.by(() => {
    const selection = usage.selectedTimeRange;
    if (!selection) return null;
    const pts = seriesData.points;
    const start = pts.findIndex((point) => point.date >= selection.from);
    const end = pts.findLastIndex((point) => point.date <= selection.to);
    if (start < 0 || end < start) return null;
    return { start, end: end + 1 };
  });

  let dragStart = $state<number | null>(null);
  let dragEnd = $state<number | null>(null);
  let keyboardAnchorIndex = $state<number | null>(null);

  const activeRange = $derived.by(() => {
    if (dragStart !== null) {
      const end = dragEnd ?? dragStart;
      return {
        start: Math.min(dragStart, end),
        end: Math.max(dragStart, end) + 1,
      };
    }
    return selectedRange;
  });

  const selectionBounds = $derived.by(() => {
    if (!activeRange) return null;
    const first = cells[activeRange.start];
    const last = cells[activeRange.end - 1];
    if (!first || !last) return null;
    return {
      x: first.cellX,
      width: last.cellX + last.cellW - first.cellX,
    };
  });

  function inRange(idx: number): boolean {
    return activeRange !== null &&
      idx >= activeRange.start &&
      idx < activeRange.end;
  }

  // The summary range needs two distinct days, so one-day picks do nothing.
  function selectRange(startIndex: number, endIndex: number) {
    const from = seriesData.points[Math.min(startIndex, endIndex)]?.date;
    const to = seriesData.points[Math.max(startIndex, endIndex)]?.date;
    if (from && to && from !== to) usage.setTimeRange(from, to);
  }

  function beginRangeDrag(event: PointerEvent, idx: number) {
    if (event.button !== 0) return;
    event.preventDefault();
    dragStart = idx;
    dragEnd = idx;
  }

  function extendRangeDrag(idx: number) {
    if (dragStart === null) return;
    dragEnd = idx;
  }

  function moveRangeDrag(event: PointerEvent) {
    if (dragStart === null || !containerEl || cells.length === 0) return;
    const x = event.clientX - containerEl.getBoundingClientRect().left;
    const first = cells[0]!;
    const last = cells.at(-1)!;
    if (x <= first.cellX) {
      dragEnd = 0;
      return;
    }
    if (x >= last.cellX + last.cellW) {
      dragEnd = cells.length - 1;
      return;
    }
    const idx = cells.findIndex((cell) => x < cell.cellX + cell.cellW);
    if (idx >= 0) dragEnd = idx;
  }

  function finishRangeDrag() {
    if (dragStart === null) return;
    const start = dragStart;
    const end = dragEnd ?? dragStart;
    dragStart = null;
    dragEnd = null;
    selectRange(start, end);
  }

  function cancelRangeDrag() {
    dragStart = null;
    dragEnd = null;
  }

  function onDayKey(event: KeyboardEvent, idx: number) {
    if (event.key === "Escape" && usage.selectedTimeRange) {
      event.preventDefault();
      usage.clearTimeRange();
      keyboardAnchorIndex = null;
      return;
    }
    if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      keyboardAnchorIndex = idx;
      return;
    }
    if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
    event.preventDefault();
    const next = Math.max(
      0,
      Math.min(cells.length - 1, idx + (event.key === "ArrowRight" ? 1 : -1)),
    );
    if (event.shiftKey) {
      const anchor = keyboardAnchorIndex ?? idx;
      keyboardAnchorIndex = anchor;
      selectRange(anchor, next);
    } else {
      keyboardAnchorIndex = next;
    }
    queueMicrotask(() => {
      containerEl?.querySelector<SVGElement>(
        `[data-cost-day-index="${next}"]`,
      )?.focus();
    });
  }

  function handleGroupByChange(g: GroupBy) {
    usage.setTimeSeriesGroupBy(g);
  }
</script>

<svelte:window
  onpointerup={finishRangeDrag}
  onpointercancel={cancelRangeDrag}
/>

<div class="chart-container">
  <div class="chart-header">
    <h3 class="chart-title">
      {chartTitle}
    </h3>
    <div class="chart-actions">
      {#if usage.selectedTimeRange}
        <Button
          size="sm"
          surface="soft"
          label={m.usage_clear_selection()}
          onclick={() => usage.clearTimeRange()}
        />
      {/if}
      <SegmentedControl
        options={viewOptions}
        value={view}
        ariaLabel={m.usage_chart_style()}
        onchange={(value) => usage.setTimeSeriesView(value as TimeSeriesView)}
      />
      <SegmentedControl
        options={groupByOptions}
        value={groupBy}
        ariaLabel={m.trends_group_by()}
        onchange={(value) => handleGroupByChange(value as GroupBy)}
      />
    </div>
  </div>

  {#if seriesData.points.length === 0}
    <!-- Without a current summary, the summary error or refresh status says why. -->
    {#if usage.timeSeriesSummary !== null && !usage.errors.summary && !usage.catchingUp}
      <div class="empty">{m.shared_no_data_for_period()}</div>
    {/if}
  {:else}
    {#if legendKeys.length > 1 || legendKeys.includes("__unattributed__")}
      <div class="legend">
        {#each legendKeys as key (key)}
          <span
            class="legend-item"
            class:dimmed={!seriesData.keys.includes(key)}
          >
            <span
              class="legend-dot"
              class:patterned={seriesStyle(key).fill !== "solid"}
              style="background: {seriesSwatch(key)}"
            ></span>
            {seriesLabel(key)}
          </span>
        {/each}
      </div>
    {/if}

    <div
      class="chart-body"
      role="group"
      aria-label={chartTitle}
      bind:this={containerEl}
      onpointermove={moveRangeDrag}
    >
      <Chart
        data={seriesData.points}
        x="time"
        y={(datum: { y1?: number }) => datum.y1 ?? 0}
        xScale={scaleLinear()}
        xDomain={[rangeStartMs, rangeEndMs]}
        yDomain={[0, scale.max]}
        xRange={[yLabelWidth, yLabelWidth + plotWidth]}
        yRange={[PLOT_BOTTOM, TOP_PAD]}
        padding={0}
        height={SVG_H}
      >
        <Layer class="chart-svg" title={chartTitle}>
          <SeriesPatternDefs scope={uid} styles={seriesData.keys.map(seriesStyle)} />
          {#each yTickValues as value (value)}
            <Line
              x1={yLabelWidth}
              y1={yForValue(value)}
              x2={yLabelWidth + plotWidth}
              y2={yForValue(value)}
              class="grid-line"
            />
            <Text
              value={fmtYLabel(value)}
              x={yLabelWidth - 4}
              y={yForValue(value) + 3}
              class="y-label"
              textAnchor="end"
            />
          {/each}

          {#if drawBars}
            {#each cells as cell (cell.idx)}
              <g class="cost-bar" data-cost-bar={cell.idx}>
                {#each cell.segments as seg (seg.key)}
                  <Rect
                    class={`cost-seg${inRange(cell.idx) ? " selected" : ""}`}
                    x={cell.x}
                    y={seg.y}
                    width={cell.w}
                    height={seg.height}
                    fill={seg.fill}
                  />
                  {#if seg.seamed}
                    <Rect
                      class="cost-seam"
                      x={cell.x}
                      y={seg.y}
                      width={cell.w}
                      height={SEAM_H}
                    />
                  {/if}
                {/each}
              </g>
            {/each}
          {:else}
            {#each areaLayers as layer (layer.key)}
              <Area
                data={layer.data}
                x="time"
                y0="y0"
                y1="y1"
                fill={layer.fill}
                curve={areaCurve}
                class="cost-area"
                opacity={groupBy === "branch" ? 0.7 : 1}
              />
            {/each}
          {/if}

          {#each xTicks as tick (tick.x)}
            <Text
              value={tick.label}
              x={tick.x}
              y={SVG_H - 4}
              class="x-label"
              textAnchor={tick.anchor}
            />
          {/each}

          {#if selectionBounds}
            <Rect
              class="range-selection"
              x={selectionBounds.x}
              y={TOP_PAD}
              width={selectionBounds.width}
              height={PLOT_H}
            />
          {/if}

          {#each cells as cell (cell.idx)}
            {@const point = seriesData.points[cell.idx]!}
            <Rect
              class="slot-hit"
              data-cost-day-index={cell.idx}
              x={cell.cellX}
              y={TOP_PAD}
              width={cell.cellW}
              height={PLOT_H}
              role="button"
              tabindex={0}
              aria-pressed={inRange(cell.idx)}
              aria-label={m.usage_chart_day_label({
                date: tooltipDateLabel(point.date),
                value: fmtTooltipValue(cell.total),
              })}
              onmouseenter={(event: MouseEvent) => showDayTip(event, cell.idx)}
              onmouseleave={hideTip}
              onpointerdown={(event: PointerEvent) => beginRangeDrag(event, cell.idx)}
              onpointerenter={() => extendRangeDrag(cell.idx)}
              onkeydown={(event: KeyboardEvent) => onDayKey(event, cell.idx)}
            />
          {/each}
        </Layer>
      </Chart>

      {#if tooltip && tooltipPoint}
        <div
          bind:this={tooltipEl}
          class="tooltip"
          role="status"
          style={tooltipPos
            ? `left: ${tooltipPos.left}px; top: ${tooltipPos.top}px;`
            : "visibility: hidden;"}
        >
          <div class="tooltip-date">{tooltipDateLabel(tooltipPoint.date)}</div>
          {#if tooltipTotal !== null}
            <!-- Day total, placed first so it is read before the breakdown. -->
            <dl class="tooltip-total">
              <dt>{m.usage_tooltip_total()}</dt>
              <dd>{fmtTooltipValue(tooltipTotal)}</dd>
            </dl>
          {/if}
          <dl class="tooltip-metrics">
            {#each tooltipRowsForPoint as row (row.key)}
              <div class="tooltip-row">
                <dt>
                  <span
                    class="tooltip-swatch"
                    class:patterned={row.patterned}
                    style="background: {row.swatch}"
                  ></span>
                  <span class="tooltip-name">{row.label}</span>
                </dt>
                <dd>{fmtTooltipValue(row.value)}</dd>
              </div>
            {:else}
              <div class="tooltip-empty">{m.usage_tooltip_no_usage()}</div>
            {/each}
          </dl>
        </div>
      {/if}
    </div>
  {/if}
</div>

<style>
  .chart-container {
    flex: 1;
    display: flex;
    flex-direction: column;
  }

  .chart-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 8px;
    margin-bottom: 8px;
  }

  .chart-title {
    font-size: 12px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .chart-actions {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 12px;
  }

  .chart-actions :global(.kit-button.kit-button--sm) {
    height: 22px;
    min-height: 22px;
    padding: 0 8px;
    font-size: 11px;
  }

  .legend {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: var(--space-5);
    margin-bottom: 4px;
  }

  .legend-item {
    display: inline-flex;
    align-items: center;
    gap: var(--space-3);
    font-size: 12px;
    color: var(--text-secondary);
  }

  .legend-item.dimmed {
    opacity: 0.35;
  }

  .legend-dot {
    width: 8px;
    height: 8px;
    border-radius: 2px;
    flex-shrink: 0;
  }

  /* Patterned swatches need room to show at least one full pattern tile.
     Negative margins keep their footprint at the plain swatch's width, so
     labels stay aligned. */
  .legend-dot.patterned,
  .tooltip-swatch.patterned {
    width: 12px;
    height: 12px;
    margin-inline: -2px;
  }

  .chart-body {
    width: 100%;
  }

  .chart-container :global(.chart-svg) {
    display: block;
  }

  .chart-container :global(.grid-line) {
    stroke: var(--border-muted);
    stroke-width: 1;
    stroke-dasharray: 2 2;
  }

  .chart-container :global(.y-label),
  .chart-container :global(.x-label) {
    font-size: 11px;
    fill: var(--text-muted);
    font-family: var(--font-mono);
  }

  .chart-container :global(.cost-seg) {
    opacity: 0.75;
  }

  /* Surface-colored seam so stacked segments read as separate parts. */
  .chart-container :global(.cost-seam) {
    fill: var(--bg-surface);
  }

  /* Near-solid fills in both themes, so each layer matches its legend
     swatch; the surface seam keeps the layers apart. */
  .chart-container :global(.cost-area) {
    fill-opacity: 1;
  }

  .chart-container :global(.cost-seg.selected) {
    opacity: 1;
  }

  .chart-container :global(.range-selection) {
    fill: var(--accent-blue);
    fill-opacity: 0.16;
    stroke: var(--accent-blue);
    stroke-opacity: 1;
    stroke-width: 1.5;
    pointer-events: none;
  }

  .chart-container :global(.slot-hit) {
    fill: transparent;
    cursor: pointer;
  }

  .chart-container :global(.slot-hit:hover) {
    fill: var(--accent-blue);
    opacity: 0.08;
  }

  .chart-container :global(.slot-hit:focus-visible) {
    outline: 1px solid var(--accent-blue);
    outline-offset: -1px;
  }

  .tooltip {
    position: fixed;
    min-width: 168px;
    max-width: 320px;
    padding: 8px 10px;
    background: var(--text-primary);
    color: var(--bg-primary);
    font-size: 11px;
    border-radius: var(--radius-sm);
    white-space: nowrap;
    pointer-events: none;
    z-index: var(--z-tooltip);
  }

  .tooltip-date {
    padding-bottom: 6px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 18%, transparent);
    font-weight: 600;
  }

  /* Day total: same two-column layout as a series row, set off from the
     breakdown below by a divider like the date header's. */
  .tooltip-total {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 16px;
    align-items: baseline;
    margin: 0;
    padding: 6px 0;
    border-bottom: 1px solid color-mix(in srgb, currentColor 18%, transparent);
    font-weight: 600;
  }

  .tooltip-total dd {
    margin: 0;
    font-family: var(--font-mono);
    text-align: right;
  }

  .tooltip-metrics {
    display: grid;
    gap: 4px;
    margin: 6px 0 0;
  }

  /* The tooltip inverts the theme, so page tokens like --text-muted lose
     contrast here; quiet the inherited ink the way series names do. */
  .tooltip-empty {
    font-size: 12px;
    opacity: 0.7;
  }

  .tooltip-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 16px;
    align-items: baseline;
  }

  .tooltip-row dt {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  .tooltip-swatch {
    width: 8px;
    height: 8px;
    border-radius: 2px;
    flex-shrink: 0;
  }

  .tooltip-name {
    overflow: hidden;
    text-overflow: ellipsis;
    opacity: 0.7;
  }

  .tooltip-row dd {
    margin: 0;
    font-family: var(--font-mono);
    font-weight: 600;
    text-align: right;
  }

  .empty {
    color: var(--text-muted);
    font-size: 12px;
    padding: 24px;
    text-align: center;
  }
</style>
