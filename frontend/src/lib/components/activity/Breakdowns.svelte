<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { m } from "../../i18n/index.js";
  import { router } from "../../stores/router.svelte.js";
  import type { KeyMinutes, Report } from "../../api/types.js";
  import { formatMoney, moneyFromMicrodollars } from "../../money.js";
  import { PROJECT_MAPPING_WORKSPACE_ENABLED } from "../../feature-flags.js";
  import { branchFilterToken, branchLabel } from "../../branchFilters.js";

  interface Props {
    report: Report;
    projectWorkspaceEnabled?: boolean;
  }

  let {
    report,
    projectWorkspaceEnabled = PROJECT_MAPPING_WORKSPACE_ENABLED,
  }: Props = $props();

  type Metric = "minutes" | "cost";
  let metric = $state<Metric>("minutes");

  type BreakdownRow = KeyMinutes & { displayLabel?: string };

  function rowValue(row: BreakdownRow): number {
    return metric === "cost" ? row.cost.microdollars : row.agent_minutes;
  }

  // Each session belongs to one class, so the three segments sum to the row.
  function interactiveValue(row: BreakdownRow): number {
    return metric === "cost"
      ? row.interactive_cost.microdollars
      : row.interactive_agent_minutes;
  }

  function subagentValue(row: BreakdownRow): number {
    return metric === "cost" ? row.subagent_cost.microdollars : row.subagent_agent_minutes;
  }

  function automatedValue(row: BreakdownRow): number {
    return metric === "cost" ? row.automated_cost.microdollars : row.automated_agent_minutes;
  }

  // Rank by the selected metric and drop rows that are zero for it: an untimed
  // cost-only row contributes nothing to the minutes view (and would otherwise
  // render as an empty "0" bar), and a zero-cost row drops from the cost view.
  // The backend pre-sorts by minutes, so re-sort for the cost view.
  function rankedRows(arr: BreakdownRow[]): BreakdownRow[] {
    return arr
      .filter((r) => rowValue(r) > 0)
      .sort((a, b) => rowValue(b) - rowValue(a));
  }

  const byProject = $derived(rankedRows(report.by_project));
  const byModel = $derived(rankedRows(report.by_model));
  const byAgent = $derived(rankedRows(report.by_agent));
  const BRANCH_ROW_LIMIT = 40;
  const OTHER_BRANCHES_KEY = "__activity_other_branches__";
  // Tokenizing branch rows depends only on the report, not the metric, so
  // keep it out of the rankedRows derived: flipping minutes/cost re-ranks
  // without re-allocating every row of an uncapped (project, branch) list.
  const branchRows = $derived(
    (report.by_branch ?? []).map((b) => ({
      ...b,
      key: branchFilterToken(b.project_key, b.branch),
      displayLabel: branchLabel(b.project, b.branch, m.shared_no_branch()),
    })),
  );
  const byBranch = $derived.by(() => {
    const ranked = rankedRows(branchRows);
    if (ranked.length <= BRANCH_ROW_LIMIT) return ranked;

    const visible = ranked.slice(0, BRANCH_ROW_LIMIT - 1);
    const omitted = ranked.slice(BRANCH_ROW_LIMIT - 1);
    const sum = (value: (row: BreakdownRow) => number) =>
      omitted.reduce((total, row) => total + value(row), 0);
    return [
      ...visible,
      {
        key: OTHER_BRANCHES_KEY,
        displayLabel: m.shared_other(),
        agent_minutes: sum((row) => row.agent_minutes),
        cost: moneyFromMicrodollars(sum((row) => row.cost.microdollars)),
        interactive_agent_minutes: sum(
          (row) => row.interactive_agent_minutes,
        ),
        subagent_agent_minutes: sum((row) => row.subagent_agent_minutes),
        automated_agent_minutes: sum((row) => row.automated_agent_minutes),
        interactive_cost: moneyFromMicrodollars(
          sum((row) => row.interactive_cost.microdollars),
        ),
        subagent_cost: moneyFromMicrodollars(sum((row) => row.subagent_cost.microdollars)),
        automated_cost: moneyFromMicrodollars(
          sum((row) => row.automated_cost.microdollars),
        ),
      },
    ];
  });

  interface Panel {
    title: string;
    rows: BreakdownRow[];
    projectRows: boolean;
    label?: (row: BreakdownRow) => string;
    /** Give labels half the panel and clip them only where they overflow.
     *  A project/branch label cut at a fixed length hides the branch. */
    wideLabels?: boolean;
  }

  const panels = $derived.by((): Panel[] => [
    { title: m.activity_project(), rows: byProject, projectRows: true },
    { title: m.activity_model(), rows: byModel, projectRows: false },
    { title: m.activity_agent(), rows: byAgent, projectRows: false },
    {
      title: m.activity_branch(),
      rows: byBranch,
      projectRows: false,
      label: (row) => row.displayLabel ?? row.key,
      wideLabels: true,
    },
  ]);

  function rowIdentity(row: BreakdownRow, projectRows: boolean): string {
    return projectRows ? (row.project_key || row.key) : row.key;
  }

  function projectKeyOf(row: BreakdownRow): string {
    return row.project_key || row.key;
  }

  function projectHref(row: BreakdownRow): string {
    return router.buildHref("data", { project_key: projectKeyOf(row) });
  }

  function openInData(event: MouseEvent, row: BreakdownRow) {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0)
      return;
    event.preventDefault();
    router.navigate("data", { project_key: projectKeyOf(row) });
  }

  function maxValue(rows: BreakdownRow[]): number {
    if (rows.length === 0) return 1;
    const m = Math.max(...rows.map(rowValue));
    // Fall back to 1 only when the max is non-positive, so the largest bar
    // reaches 100% even when every value is under one unit.
    return m > 0 ? m : 1;
  }

  function barWidth(value: number, max: number): number {
    return (value / max) * 100;
  }

  function fmtMinutes(v: number): string {
    return formatCount(Math.round(v));
  }

  function fmtValue(row: KeyMinutes): string {
    return metric === "cost" ? formatMoney(row.cost) : fmtMinutes(row.agent_minutes);
  }

  function fmtSeg(v: number): string {
    return metric === "cost" ? formatMoney(moneyFromMicrodollars(v)) : fmtMinutes(v);
  }

  function truncate(name: string, max: number): string {
    if (name.length <= max) return name;
    return name.slice(0, max - 1) + "…";
  }

  let tooltip = $state<{ x: number; y: number; text: string } | null>(null);

  function sumValue(rows: KeyMinutes[]): number {
    let total = 0;
    for (const r of rows) total += rowValue(r);
    return total;
  }

  // The hover tooltip and the bar's accessible name share this text.
  function rowSummary(row: BreakdownRow, total: number, label: string): string {
    const pct = total > 0 ? Math.round((rowValue(row) / total) * 100) : 0;
    const unit = metric === "cost" ? "" : m.activity_min_unit();
    const split = m.activity_class_split({ int: fmtSeg(interactiveValue(row)), sub: fmtSeg(subagentValue(row)), auto: fmtSeg(automatedValue(row)) });
    return `${label} · ${fmtValue(row)}${unit} · ${pct}% · ${split}`;
  }

  function showTip(e: MouseEvent, row: BreakdownRow, total: number, label: string) {
    const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
    tooltip = {
      x: rect.left + rect.width / 2,
      y: rect.top - 4,
      text: rowSummary(row, total, label),
    };
  }

  function hideTip() {
    tooltip = null;
  }
</script>

<div class="breakdowns">
  <div class="breakdowns-header">
    <h3 class="breakdowns-title">{m.activity_breakdown()}</h3>
    <div class="panel-actions">
      <div class="legend" aria-hidden="true">
        <span class="legend-item">
          <span class="swatch interactive"></span>{m.activity_interactive()}
        </span>
        <span class="legend-item">
          <span class="swatch subagent"></span>{m.activity_subagents()}
        </span>
        <span class="legend-item">
          <span class="swatch automated"></span>{m.activity_automated()}
        </span>
      </div>
      <div class="metric-toggle" role="group" aria-label={m.activity_breakdown_metric()}>
      <button
        type="button"
        class="metric-btn"
        class:active={metric === "minutes"}
        aria-pressed={metric === "minutes"}
        onclick={() => (metric = "minutes")}
      >
        {m.activity_agent_min()}
      </button>
      <button
        type="button"
        class="metric-btn"
        class:active={metric === "cost"}
        aria-pressed={metric === "cost"}
        onclick={() => (metric = "cost")}
      >
        {m.activity_cost()}
      </button>
      </div>
    </div>
  </div>

  <div class="breakdown-grid">
    {#each panels as panel (panel.title)}
      {@const max = maxValue(panel.rows)}
      {@const total = sumValue(panel.rows)}
      <div class="breakdown-panel">
        <h4 class="panel-title">{panel.title}</h4>
        {#if panel.rows.length > 0}
          <div class="bar-list" role="list">
            {#each panel.rows as row (rowIdentity(row, panel.projectRows))}
              {@const label = panel.label?.(row) ?? row.key}
              <div
                class="bar-row"
                role="listitem"
                onmouseenter={(e) => showTip(e, row, total, label)}
                onmouseleave={hideTip}
              >
                {#if panel.projectRows && projectWorkspaceEnabled}
                  <a
                    class="bar-label"
                    href={projectHref(row)}
                    title={m.activity_view_in_data({ project: row.key })}
                    onclick={(event) => openInData(event, row)}
                  >
                    {truncate(row.key, 22)}
                  </a>
                {:else}
                  <span class="bar-label" class:wide={panel.wideLabels} title={label}>
                    {panel.wideLabels ? label : truncate(label, 22)}
                  </span>
                {/if}
                <div class="bar-track" role="img" aria-label={rowSummary(row, total, label)}>
                  <div
                    class="bar-seg interactive"
                    style="width: {barWidth(interactiveValue(row), max)}%"
                  ></div>
                  <div
                    class="bar-seg subagent"
                    style="width: {barWidth(subagentValue(row), max)}%"
                  ></div>
                  <div
                    class="bar-seg automated"
                    style="width: {barWidth(automatedValue(row), max)}%"
                  ></div>
                </div>
                <span class="bar-value">
                  {fmtValue(row)}
                </span>
              </div>
            {/each}
          </div>
        {:else}
          <div class="empty">{m.activity_none_lower()}</div>
        {/if}
      </div>
    {/each}
  </div>

  {#if tooltip}
    <div class="tooltip" style="left: {tooltip.x}px; top: {tooltip.y}px;">
      <span>{tooltip.text}</span>
    </div>
  {/if}
</div>

<style>
  .breakdowns {
    display: flex;
    flex-direction: column;
  }

  .breakdowns-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 8px;
    margin-bottom: 12px;
  }

  .breakdowns-title {
    font-size: 12px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .panel-actions {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    min-width: 0;
    gap: 12px;
  }

  .legend {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: var(--space-5);
  }

  .legend-item {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 11px;
    color: var(--text-muted);
  }

  .swatch {
    width: 8px;
    height: 8px;
    border-radius: 2px;
  }

  .swatch.interactive {
    background: var(--accent-blue);
  }

  .swatch.subagent,
  .bar-seg.subagent {
    background: var(--accent-violet);
  }

  .swatch.automated {
    background: var(--accent-orange);
  }

  /* Same choice-group idiom as every other chart toggle: inset track,
     raised selected pill (app.css tokens). */
  .metric-toggle {
    display: inline-flex;
    gap: 2px;
    padding: 2px;
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }

  .metric-btn {
    padding: 2px 8px;
    font-size: 11px;
    font-weight: 500;
    color: var(--text-muted);
    background: transparent;
    border-radius: var(--radius-sm);
    cursor: pointer;
    border: none;
  }

  .metric-btn:hover {
    color: var(--text-secondary);
  }

  .metric-btn.active {
    background: var(--selected-strong-bg);
    box-shadow: var(--selected-strong-edge);
    color: var(--text-primary);
    font-weight: var(--selected-strong-weight);
  }

  .breakdown-grid {
    display: grid;
    grid-template-columns: repeat(
      auto-fit,
      minmax(220px, 1fr)
    );
    gap: 16px;
  }

  .breakdown-panel {
    min-width: 0;
  }

  .panel-title {
    font-size: 11px;
    font-weight: 600;
    color: var(--text-primary);
    margin-bottom: 8px;
  }

  .bar-list {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
  }

  .bar-row {
    display: flex;
    align-items: center;
    gap: 8px;
    position: relative;
  }

  .bar-label {
    flex-shrink: 0;
    width: 96px;
    font-size: 11px;
    color: var(--text-secondary);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .bar-label.wide {
    width: 50%;
    min-width: 96px;
  }

  a.bar-label {
    color: var(--text-secondary);
    text-decoration: none;
  }

  a.bar-label:hover {
    text-decoration: underline;
  }

  .bar-track {
    flex: 1;
    display: flex;
    height: 14px;
    background: var(--bg-inset);
    border-radius: 2px;
    overflow: hidden;
  }

  .bar-seg {
    height: 100%;
  }

  .bar-seg.interactive {
    background: var(--accent-blue);
  }

  .bar-seg.automated {
    background: var(--accent-orange);
  }

  .bar-value {
    flex-shrink: 0;
    width: 56px;
    text-align: right;
    font-size: 11px;
    font-family: var(--font-mono);
    color: var(--text-muted);
  }

  .empty {
    color: var(--text-muted);
    font-size: 11px;
    padding: 8px 0;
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
</style>
