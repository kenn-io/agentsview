<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { formatSecondsDuration } from "../../utils/duration.js";
  import { analytics } from "../../stores/analytics.svelte.js";
  import PanelStatus from "./PanelStatus.svelte";
  import { router } from "../../stores/router.svelte.js";
  import { m } from "../../i18n/index.js";

  const uid = $props.id();

  interface AgentRow {
    name: string;
    sessions: number;
    messages: number;
    turnCycleP50: number;
    msgsPerMin: number;
    toolsPerMin: number;
    totalToolCalls: number;
    topCategories: string[];
  }

  function formatRate(val: number): string {
    if (val <= 0) return "-";
    return val.toFixed(1);
  }

  const agents = $derived.by((): AgentRow[] => {
    const names = new Set<string>();

    const summaryAgents = analytics.summary?.agents;
    if (summaryAgents) {
      for (const k of Object.keys(summaryAgents)) {
        names.add(k);
      }
    }

    const velocityAgents = analytics.velocity?.by_agent;
    if (velocityAgents) {
      for (const bd of velocityAgents) {
        names.add(bd.label);
      }
    }

    const toolAgents = analytics.tools?.by_agent;
    if (toolAgents) {
      for (const ta of toolAgents) {
        names.add(ta.agent);
      }
    }

    const sorted = [...names].sort();

    return sorted.map((name): AgentRow => {
      const sa = summaryAgents?.[name];
      const vb = velocityAgents?.find((b) => b.label === name);
      const ta = toolAgents?.find((a) => a.agent === name);

      const topCats = ta?.categories.slice(0, 3).map((c) => c.category) ?? [];

      return {
        name,
        sessions: sa?.sessions ?? 0,
        messages: sa?.messages ?? 0,
        turnCycleP50: vb?.overview.turn_cycle_sec.p50 ?? 0,
        msgsPerMin: vb?.overview.msgs_per_active_min ?? 0,
        toolsPerMin: vb?.overview.tool_calls_per_active_min ?? 0,
        totalToolCalls: ta?.total ?? 0,
        topCategories: topCats,
      };
    });
  });

  // The comparison joins three responses, so it waits for all of them
  // instead of reading a missing one as zeroes.
  const sources = [
    { panel: "summary", fetch: () => analytics.fetchSummary() },
    { panel: "velocity", fetch: () => analytics.fetchVelocity() },
    { panel: "tools", fetch: () => analytics.fetchTools() },
  ] as const;
  const failed = $derived(sources.filter((s) => analytics.errors[s.panel]));
  const ready = $derived(sources.every((s) => analytics[s.panel] !== null));
  // The newest read still running, so replaced reads count from the start.
  const since = $derived.by(() => {
    const running = sources
      .filter((s) => analytics.querying[s.panel])
      .map((s) => analytics.queriedAt[s.panel] ?? 0);
    return running.length > 0 ? Math.max(...running) : undefined;
  });
</script>

<div class="agent-comparison">
  <h3 class="chart-title" id="{uid}-title">{m.analytics_agent_comparison_title()}</h3>

  <PanelStatus
    hasData={ready}
    pending={failed.some((s) => analytics.querying[s.panel])}
    {since}
    error={failed[0] ? analytics.errors[failed[0].panel] : null}
    onRetry={() => failed.forEach((s) => s.fetch())}
  />
  {#if ready && agents.length < 2}
    <div class="empty">
      {m.analytics_agent_comparison_empty()}
    </div>
  {:else if ready}
    <div class="comparison-table" role="table" aria-labelledby="{uid}-title">
      <div class="table-header" role="row">
        <span class="col-agent" role="columnheader">{m.analytics_col_agent()}</span>
        <span class="col-num" role="columnheader">{m.analytics_col_sessions()}</span>
        <span class="col-num" role="columnheader">{m.analytics_col_messages()}</span>
        <span class="col-num" role="columnheader">{m.analytics_col_cycle_p50()}</span>
        <span class="col-num" role="columnheader">{m.analytics_col_msgs_min()}</span>
        <span class="col-num" role="columnheader">{m.analytics_col_tools_min()}</span>
        <span class="col-num" role="columnheader">{m.analytics_col_tool_calls()}</span>
        <span class="col-cats" role="columnheader">{m.analytics_col_top_categories()}</span>
      </div>
      {#each agents as agent}
        <!-- The agent button's hit area stretches over the whole row, so a
             click anywhere opens that agent's sessions while the cells keep
             their column headers. -->
        <div class="table-row" role="row">
          <span class="col-agent" role="cell">
            <button
              type="button"
              class="row-action"
              onclick={() => router.navigateToSessions({ agent: agent.name })}
            >
              {agent.name}
            </button>
          </span>
          <span class="col-num" role="cell">
            {formatCount(agent.sessions)}
          </span>
          <span class="col-num" role="cell">
            {formatCount(agent.messages)}
          </span>
          <span class="col-num" role="cell">
            {formatSecondsDuration(agent.turnCycleP50)}
          </span>
          <span class="col-num" role="cell">
            {formatRate(agent.msgsPerMin)}
          </span>
          <span class="col-num" role="cell">
            {formatRate(agent.toolsPerMin)}
          </span>
          <span class="col-num" role="cell">
            {formatCount(agent.totalToolCalls)}
          </span>
          <span class="col-cats" role="cell">
            {agent.topCategories.join(", ") || "-"}
          </span>
        </div>
      {/each}
    </div>
  {/if}
</div>

<style>
  .agent-comparison {
    position: relative;
    flex: 1;
  }

  .chart-title {
    font-size: 12px;
    font-weight: 600;
    color: var(--text-primary);
    margin-bottom: 8px;
  }

  .comparison-table {
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .table-header,
  .table-row {
    display: flex;
    align-items: center;
    gap: 4px;
    padding: 4px 0;
  }

  .table-header {
    border-bottom: 1px solid var(--border-muted);
    font-size: 11px;
    color: var(--text-secondary);
    font-weight: 500;
  }

  .table-row {
    position: relative;
    font-size: 11px;
    color: var(--text-secondary);
    cursor: pointer;
  }

  .row-action {
    padding: 0;
    font-weight: inherit;
    text-align: left;
  }

  .row-action::after {
    content: "";
    position: absolute;
    inset: 0;
  }

  .row-action:focus-visible {
    outline: none;
  }

  .row-action:focus-visible::after {
    outline: var(--focus-ring);
    outline-offset: -1px;
  }

  .table-row:hover {
    background: var(--bg-surface-hover);
  }

  .col-agent {
    flex: 0 0 80px;
    min-width: 60px;
    font-weight: 500;
  }

  .col-num {
    width: 72px;
    text-align: right;
    font-variant-numeric: tabular-nums;
  }

  .table-row .col-num {
    white-space: nowrap;
  }

  .col-cats {
    flex: 1;
    min-width: 80px;
    text-align: left;
    color: var(--text-muted);
    font-size: 11px;
  }

  .empty {
    color: var(--text-muted);
    font-size: 12px;
    padding: 24px;
    text-align: center;
  }
</style>
