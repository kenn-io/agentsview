<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { analytics } from "../../stores/analytics.svelte.js";
  import PanelStatus from "./PanelStatus.svelte";
  import { router } from "../../stores/router.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import type { DbDistributionBucket as DistributionBucket } from "../../api/generated/index.js";
  import { m } from "../../i18n/index.js";

  type View = "length" | "duration" | "autonomy";
  let activeView: View = $state("length");

  function viewLabel(view: View): string {
    switch (view) {
      case "duration":
        return m.analytics_session_shape_duration();
      case "autonomy":
        return m.analytics_session_shape_autonomy();
      default:
        return m.analytics_metric_messages();
    }
  }

  const activeBuckets = $derived.by(() => {
    const shape = analytics.sessionShape;
    if (!shape) return [];
    switch (activeView) {
      case "length":
        return shape.length_distribution;
      case "duration":
        return shape.duration_distribution;
      case "autonomy":
        return shape.autonomy_distribution;
    }
  });

  const maxCount = $derived(
    Math.max(1, ...activeBuckets.map((b) => b.count)),
  );

  function barWidth(bucket: DistributionBucket): string {
    return `${(bucket.count / maxCount) * 100}%`;
  }

  function parseLengthBucket(
    label: string,
  ): { min: number; max?: number } {
    if (label.endsWith("+")) {
      return { min: parseInt(label, 10) };
    }
    const parts = label.split("-");
    return {
      min: parseInt(parts[0]!, 10),
      max: parseInt(parts[1]!, 10),
    };
  }

  function handleBucketClick(bucket: DistributionBucket) {
    if (activeView !== "length" || bucket.count === 0) return;
    const { min, max } = parseLengthBucket(bucket.label);
    const params: Record<string, string> = {
      min_messages: String(min),
    };
    if (max !== undefined) {
      params["max_messages"] = String(max);
    }
    router.navigateToSessions(params, ["min_messages", "max_messages"]);
    // The list and its filter chip are hidden on phones and when collapsed.
    ui.sidebarOpen = true;
  }
</script>

{#snippet bucketContent(bucket: DistributionBucket)}
  <span class="bar-label">{bucket.label}</span>
  <span class="bar-track" aria-hidden="true">
    <span
      class="bar-fill"
      style="width: {barWidth(bucket)}"
    ></span>
  </span>
  <span class="bar-count">{formatCount(bucket.count)}</span>
{/snippet}

<div class="shape-container">
  <div class="shape-header">
    <h3 class="chart-title">{m.analytics_session_shape_title()}</h3>
    <div class="view-toggle">
      {#each (["length", "duration", "autonomy"] as const) as v}
        <button
          class="toggle-btn"
          class:active={activeView === v}
          onclick={() => (activeView = v)}
        >
          {viewLabel(v)}
        </button>
      {/each}
    </div>
  </div>

  <PanelStatus
    hasData={analytics.sessionShape !== null}
    pending={analytics.querying.sessionShape}
    error={analytics.errors.sessionShape}
    onRetry={() => analytics.fetchSessionShape()}
    skeleton={{ kind: "bars" }}
  />
  {#if activeBuckets.length > 0}
    <div class="bar-chart">
      {#each activeBuckets as bucket}
        {#if activeView === "length" && bucket.count > 0}
          <button
            type="button"
            class="bar-row clickable"
            onclick={() => handleBucketClick(bucket)}
          >
            {@render bucketContent(bucket)}
          </button>
        {:else}
          <div class="bar-row">
            {@render bucketContent(bucket)}
          </div>
        {/if}
      {/each}
    </div>
    {#if analytics.sessionShape}
      <div class="shape-footer">
        {m.analytics_session_shape_session_count({
          count: analytics.sessionShape.count,
          countLabel: formatCount(analytics.sessionShape.count),
        })}
      </div>
    {/if}
  {:else if analytics.sessionShape}
    <div class="empty">{m.shared_no_data_for_period()}</div>
  {/if}
</div>

<style>
  .shape-container {
    position: relative;
    flex: 1;
  }

  .shape-header {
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

  .view-toggle {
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
    transition: background 0.1s, color 0.1s;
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

  .bar-chart {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .bar-row {
    display: flex;
    width: 100%;
    align-items: center;
    gap: 8px;
    padding: 2px 4px;
    border-radius: var(--radius-sm);
    transition: background 0.1s;
  }

  .bar-row.clickable {
    cursor: pointer;
  }

  .bar-row.clickable:hover {
    background: var(--bg-surface-hover);
  }

  .bar-label {
    width: 48px;
    font-size: 11px;
    color: var(--text-muted);
    text-align: right;
    flex-shrink: 0;
  }

  .bar-track {
    display: block;
    flex: 1;
    height: 16px;
    background: var(--bg-inset);
    border-radius: var(--radius-sm);
    overflow: hidden;
  }

  .bar-fill {
    display: block;
    height: 100%;
    background: var(--accent-blue, #3b82f6);
    border-radius: var(--radius-sm);
    min-width: 2px;
  }

  .bar-count {
    width: 32px;
    font-size: 11px;
    color: var(--text-secondary);
    text-align: right;
    flex-shrink: 0;
  }

  .shape-footer {
    margin-top: 8px;
    font-size: 11px;
    color: var(--text-muted);
    text-align: right;
  }

  .empty {
    color: var(--text-muted);
    font-size: 12px;
    padding: 24px;
    text-align: center;
  }
</style>
