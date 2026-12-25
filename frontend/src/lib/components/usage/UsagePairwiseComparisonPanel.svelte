<script lang="ts">
  import LoadError from "../shared/LoadError.svelte";
  import { Card, overlayScrollbars, Table, Typeahead, type TypeaheadOption } from "@kenn-io/kit-ui";
  import { usage } from "../../stores/usage.svelte.js";
  import { m } from "../../i18n/index.js";
  import { formatCount } from "../../utils/format.js";
  import type { UsagePairwiseDimension } from "../../api/types/usage.js";
  import type { Money } from "../../money.js";
  import { formatMoney, formatSignedMoney } from "../../money.js";
  import { sumSelectedTokens } from "../../stores/usageTokenTypes.js";

  const loadingPickers = $derived(
    !usage.summary ||
      (usage.loading.pairwise &&
        !usage.pairwiseSelection.left.value &&
        !usage.pairwiseSelection.right.value),
  );

  function fmtSignedCount(value: number): string {
    const prefix = value >= 0 ? "+" : "-";
    return `${prefix}${formatCount(Math.abs(value))}`;
  }

  function fmtRatio(value: number | null | undefined): string {
    if (value == null) return m.shared_none();
    const prefix = value >= 0 ? "+" : "";
    return `${prefix}${(value * 100).toFixed(1)}%`;
  }

  function fmtMaybeCost(value: Money | null | undefined): string {
    if (value == null) return m.shared_none();
    return formatMoney(value);
  }

  function fmtMaybeTokens(value: number | null | undefined): string {
    if (value == null) return m.shared_none();
    return formatCount(value);
  }

  function fmtMaybeSignedCost(value: Money | null | undefined): string {
    if (value == null) return m.shared_none();
    return formatSignedMoney(value);
  }

  function fmtMaybeSignedTokens(value: number | null | undefined): string {
    if (value == null) return m.shared_none();
    return fmtSignedCount(value);
  }

  function optionsFor(dimension: UsagePairwiseDimension): string[] {
    return dimension === "project"
      ? usage.pairwiseProjectOptions
      : usage.pairwiseModelOptions;
  }

  function valueLabel(dimension: UsagePairwiseDimension, value: string): string {
    return dimension === "project"
      ? usage.pairwiseProjectLabel(value)
      : value;
  }

  function typeaheadOptionsFor(
    dimension: UsagePairwiseDimension,
  ): TypeaheadOption[] {
    return optionsFor(dimension).map((option) => ({
      name: option,
      label: valueLabel(dimension, option),
    }));
  }

  function dimensionLabel(dimension: UsagePairwiseDimension): string {
    return dimension === "project"
      ? m.usage_project()
      : m.usage_model();
  }

  const dimensionOptions: TypeaheadOption[] = $derived([
    {
      name: "model",
      label: m.usage_model(),
    },
    {
      name: "project",
      label: m.usage_project(),
    },
  ]);

  const isTokenMode = $derived(usage.mode === "token");

  type MetricRow = {
    label: string;
    left: string;
    right: string;
    delta: string;
    ratio: string;
  };

  const hasSelection = $derived(
    !!usage.pairwiseSelection.left.value &&
      !!usage.pairwiseSelection.right.value,
  );

  // Zero cost with a missing price is unknown, not free.
  function unpricedSide(side: "left" | "right"): boolean {
    const result = usage.pairwiseComparison?.[side];
    return result?.totalCost.microdollars === 0 && !!result.unpriced;
  }

  const rows = $derived.by((): MetricRow[] => {
    const comparison = usage.pairwiseComparison;
    if (!comparison) return [];

    if (isTokenMode) {
      const leftTokens = sumSelectedTokens(
        comparison.left,
        usage.selectedTokenTypes,
      );
      const rightTokens = sumSelectedTokens(
        comparison.right,
        usage.selectedTokenTypes,
      );
      const tokenDelta = rightTokens - leftTokens;
      const tokenRatio = leftTokens === 0
        ? null
        : tokenDelta / leftTokens;
      const leftPerSession = comparison.left.sessionCount > 0
        ? leftTokens / comparison.left.sessionCount
        : null;
      const rightPerSession = comparison.right.sessionCount > 0
        ? rightTokens / comparison.right.sessionCount
        : null;
      const perSessionDelta =
        leftPerSession === null || rightPerSession === null
          ? null
          : rightPerSession - leftPerSession;
      const perSessionRatio =
        leftPerSession === null || leftPerSession === 0 ||
          perSessionDelta === null
          ? null
          : perSessionDelta / leftPerSession;
      return [
        {
          label: m.usage_pairwise_total_tokens(),
          left: formatCount(leftTokens),
          right: formatCount(rightTokens),
          delta: fmtSignedCount(tokenDelta),
          ratio: fmtRatio(tokenRatio),
        },
        {
          label: m.analytics_col_sessions(),
          left: formatCount(comparison.left.sessionCount),
          right: formatCount(comparison.right.sessionCount),
          delta: fmtSignedCount(comparison.deltas.sessionCountDelta),
          ratio: fmtRatio(comparison.deltas.sessionCountDeltaRatio),
        },
        {
          label: m.usage_pairwise_tokens_per_session(),
          left: fmtMaybeTokens(leftPerSession),
          right: fmtMaybeTokens(rightPerSession),
          delta: fmtMaybeSignedTokens(perSessionDelta),
          ratio: fmtRatio(perSessionRatio),
        },
        {
          label: m.usage_uncached_input(),
          left: formatCount(comparison.left.inputTokens),
          right: formatCount(comparison.right.inputTokens),
          delta: fmtSignedCount(comparison.deltas.inputTokensDelta),
          ratio: fmtRatio(comparison.deltas.inputTokensDeltaRatio),
        },
        {
          label: m.analytics_metric_output_tokens(),
          left: formatCount(comparison.left.outputTokens),
          right: formatCount(comparison.right.outputTokens),
          delta: fmtSignedCount(comparison.deltas.outputTokensDelta),
          ratio: fmtRatio(comparison.deltas.outputTokensDeltaRatio),
        },
      ];
    }

    const leftUnpriced = unpricedSide("left");
    const rightUnpriced = unpricedSide("right");
    // A cost delta needs both sides' costs.
    const noCostDelta = leftUnpriced || rightUnpriced;

    return [
      {
        label: m.usage_total_cost(),
        left: leftUnpriced ? m.usage_unpriced() : formatMoney(comparison.left.totalCost),
        right: rightUnpriced ? m.usage_unpriced() : formatMoney(comparison.right.totalCost),
        delta: noCostDelta ? m.shared_none() : formatSignedMoney(comparison.deltas.totalCostDelta),
        ratio: fmtRatio(noCostDelta ? null : comparison.deltas.totalCostDeltaRatio),
      },
      {
        label: m.analytics_col_sessions(),
        left: formatCount(comparison.left.sessionCount),
        right: formatCount(comparison.right.sessionCount),
        delta: fmtSignedCount(comparison.deltas.sessionCountDelta),
        ratio: fmtRatio(comparison.deltas.sessionCountDeltaRatio),
      },
      {
        label: m.usage_pairwise_cost_per_session(),
        left: leftUnpriced ? m.usage_unpriced() : fmtMaybeCost(comparison.left.costPerSession),
        right: rightUnpriced ? m.usage_unpriced() : fmtMaybeCost(comparison.right.costPerSession),
        delta: fmtMaybeSignedCost(noCostDelta ? null : comparison.deltas.costPerSessionDelta),
        ratio: fmtRatio(noCostDelta ? null : comparison.deltas.costPerSessionRatio),
      },
      {
        label: m.usage_pairwise_total_tokens(),
        left: formatCount(comparison.left.totalTokens),
        right: formatCount(comparison.right.totalTokens),
        delta: fmtSignedCount(comparison.deltas.totalTokensDelta),
        ratio: fmtRatio(comparison.deltas.totalTokensDeltaRatio),
      },
      {
        label: m.usage_pairwise_tokens_per_session(),
        left: fmtMaybeTokens(comparison.left.tokensPerSession),
        right: fmtMaybeTokens(comparison.right.tokensPerSession),
        delta: fmtMaybeSignedTokens(comparison.deltas.tokensPerSessionDelta),
        ratio: fmtRatio(comparison.deltas.tokensPerSessionRatio),
      },
      {
        label: m.usage_uncached_input(),
        left: formatCount(comparison.left.inputTokens),
        right: formatCount(comparison.right.inputTokens),
        delta: fmtSignedCount(comparison.deltas.inputTokensDelta),
        ratio: fmtRatio(comparison.deltas.inputTokensDeltaRatio),
      },
      {
        label: m.analytics_metric_output_tokens(),
        left: formatCount(comparison.left.outputTokens),
        right: formatCount(comparison.right.outputTokens),
        delta: fmtSignedCount(comparison.deltas.outputTokensDelta),
        ratio: fmtRatio(comparison.deltas.outputTokensDeltaRatio),
      },
    ];
  });
</script>

<section class="pairwise-panel">
  <div class="panel-header">
    <div>
      <h2>{isTokenMode ? m.usage_pairwise_tokens_title() : m.usage_pairwise_title()}</h2>
      <p>{isTokenMode ? m.usage_pairwise_tokens_subtitle() : m.usage_pairwise_subtitle()}</p>
    </div>
  </div>

  <div class="selectors">
    <Card level="default" padding="none" class="side">
      <span class="side-label">{m.usage_pairwise_left()}</span>
      <div class="side-controls">
        <label>
          <span>{m.usage_pairwise_dimension()}</span>
          <div class="pairwise-typeahead">
            <Typeahead
              disabled={loadingPickers}
              options={dimensionOptions}
              value={usage.pairwiseSelection.left.dimension}
              fallbackLabel={dimensionLabel(usage.pairwiseSelection.left.dimension)}
              placeholder={m.usage_pairwise_left_dimension()}
              title={m.usage_pairwise_left_dimension()}
              emptyLabel={m.usage_pairwise_no_matching_dimensions()}
              onselect={(value) =>
                usage.setPairwiseSide("left", {
                  dimension: value as UsagePairwiseDimension,
                })}
            />
          </div>
        </label>

        <label>
          <span>{m.usage_pairwise_value()}</span>
          <div class="pairwise-typeahead">
            <Typeahead
              options={typeaheadOptionsFor(usage.pairwiseSelection.left.dimension)}
              value={usage.pairwiseSelection.left.value}
              fallbackLabel={usage.pairwiseSelection.left.value || m.usage_pairwise_select_value()}
              placeholder={m.usage_pairwise_left_value()}
              title={m.usage_pairwise_left_value()}
              emptyLabel={m.usage_pairwise_no_matching_values()}
              disabled={loadingPickers || optionsFor(usage.pairwiseSelection.left.dimension).length === 0}
              onselect={(value) =>
                usage.setPairwiseSide("left", {
                  value,
                })}
            />
          </div>
        </label>
      </div>
    </Card>

    <Card level="default" padding="none" class="side">
      <span class="side-label">{m.usage_pairwise_right()}</span>
      <div class="side-controls">
        <label>
          <span>{m.usage_pairwise_dimension()}</span>
          <div class="pairwise-typeahead">
            <Typeahead
              disabled={loadingPickers}
              options={dimensionOptions}
              value={usage.pairwiseSelection.right.dimension}
              fallbackLabel={dimensionLabel(usage.pairwiseSelection.right.dimension)}
              placeholder={m.usage_pairwise_right_dimension()}
              title={m.usage_pairwise_right_dimension()}
              emptyLabel={m.usage_pairwise_no_matching_dimensions()}
              onselect={(value) =>
                usage.setPairwiseSide("right", {
                  dimension: value as UsagePairwiseDimension,
                })}
            />
          </div>
        </label>

        <label>
          <span>{m.usage_pairwise_value()}</span>
          <div class="pairwise-typeahead">
            <Typeahead
              options={typeaheadOptionsFor(usage.pairwiseSelection.right.dimension)}
              value={usage.pairwiseSelection.right.value}
              fallbackLabel={usage.pairwiseSelection.right.value || m.usage_pairwise_select_value()}
              placeholder={m.usage_pairwise_right_value()}
              title={m.usage_pairwise_right_value()}
              emptyLabel={m.usage_pairwise_no_matching_values()}
              disabled={loadingPickers || optionsFor(usage.pairwiseSelection.right.dimension).length === 0}
              onselect={(value) =>
                usage.setPairwiseSide("right", {
                  value,
                })}
            />
          </div>
        </label>
      </div>
    </Card>
  </div>

  {#if usage.errors.pairwise}
    <LoadError
      message={usage.errors.pairwise}
      onRetry={() => void usage.fetchAll({ preserveTimeRange: true })}
      telemetry="analytics"
    />
  {/if}
  {#if usage.errors.pairwise && rows.length === 0}
    <!-- Nothing loaded to keep under the error. -->
  {:else if usage.loading.pairwise && rows.length === 0}
    <Card level="default" padding="none" class="pairwise-note">{m.shared_refresh()}</Card>
  {:else if !hasSelection}
    <Card level="default" padding="none" class="pairwise-note">
      {m.usage_pairwise_not_enough_data()}
    </Card>
  {:else if rows.length > 0}
    <div class="table-wrap" {@attach overlayScrollbars({ axis: "x" })}>
      <Table bare unsorted>
        <thead>
          <tr>
            <th>{m.usage_pairwise_metric()}</th>
            <th>
              {m.usage_pairwise_side_heading({
                dimension: dimensionLabel(usage.pairwiseSelection.left.dimension),
                value: valueLabel(
                  usage.pairwiseSelection.left.dimension,
                  usage.pairwiseSelection.left.value,
                ),
              })}
            </th>
            <th>
              {m.usage_pairwise_side_heading({
                dimension: dimensionLabel(usage.pairwiseSelection.right.dimension),
                value: valueLabel(
                  usage.pairwiseSelection.right.dimension,
                  usage.pairwiseSelection.right.value,
                ),
              })}
            </th>
            <th>{m.usage_pairwise_delta()}</th>
          </tr>
        </thead>
        <tbody>
          {#each rows as row}
            <tr>
              <th scope="row">{row.label}</th>
              <td>{row.left}</td>
              <td>{row.right}</td>
              <td>
                <div class="delta-cell">
                  <span>{row.delta}</span>
                  <span class="ratio">{row.ratio}</span>
                </div>
              </td>
            </tr>
          {/each}
        </tbody>
      </Table>
    </div>
  {/if}
</section>

<style>
  .pairwise-panel {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .panel-header h2 {
    font-size: 14px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .panel-header p {
    margin-top: 4px;
    font-size: 12px;
    color: var(--text-muted);
  }

  .selectors {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 12px;
  }

  .selectors :global(.side) {
    padding: 12px;
  }

  .side-label {
    display: block;
    margin-bottom: 10px;
    font-size: 11px;
    font-weight: 600;
    color: var(--text-muted);
    text-transform: uppercase;
    letter-spacing: 0.04em;
  }

  .side-controls {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: var(--space-5);
  }

  label {
    display: flex;
    flex-direction: column;
    gap: 6px;
    font-size: 11px;
    color: var(--text-muted);
  }

  .pairwise-typeahead {
    min-width: 0;
    /* Custom properties inherit into the child kit-ui .kit-typeahead, so the
       trigger fills its label column instead of kit-ui's default 180-300px. */
    --typeahead-min-width: 100%;
    --typeahead-max-width: 100%;
  }

  .table-wrap {
    overflow-x: auto;
  }

  .table-wrap :global(table) {
    width: 100%;
    border-collapse: collapse;
    font-size: 12px;
  }

  th,
  td {
    padding: 10px 0;
    border-top: 1px solid var(--border-muted);
    text-align: left;
    vertical-align: top;
  }

  thead th {
    border-top: 0;
    padding-top: 0;
    color: var(--text-muted);
    font-size: 11px;
    font-weight: 600;
  }

  tbody th {
    color: var(--text-secondary);
    font-weight: 500;
  }

  .delta-cell {
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .ratio {
    color: var(--text-muted);
    font-size: 11px;
  }

  .pairwise-panel :global(.pairwise-note) {
    padding: 12px;
    color: var(--text-muted);
    font-size: 12px;
  }





  @media (max-width: 760px) {
    .selectors,
    .side-controls {
      grid-template-columns: 1fr;
    }
  }
</style>
