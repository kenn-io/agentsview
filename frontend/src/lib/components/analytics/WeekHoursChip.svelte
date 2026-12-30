<script lang="ts">
  import { ClockIcon, XIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";
  import { analytics } from "../../stores/analytics.svelte.js";
  import { weekHoursLabel } from "./weekHours.js";

  const label = $derived(weekHoursLabel(analytics.selectedWeekHours));
</script>

<button
  class="week-hours-chip"
  onclick={() => analytics.clearTimeFilter()}
  title={m.analytics_filters_clear_time()}
>
  <ClockIcon size="10" strokeWidth="1.8" aria-hidden="true" />
  <span class="label">{label}</span>
  <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
</button>

<style>
  .week-hours-chip {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    min-width: 0;
    height: 22px;
    padding: 0 6px;
    font-size: 11px;
    font-weight: 500;
    color: var(--accent-blue);
    background: color-mix(in srgb, var(--accent-blue) 10%, transparent);
    border-radius: var(--radius-sm);
    cursor: pointer;
    transition: background 0.1s;
  }

  .week-hours-chip:hover {
    background: color-mix(in srgb, var(--accent-blue) 18%, transparent);
  }

  .week-hours-chip :global(svg) {
    flex-shrink: 0;
  }

  .label {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
</style>
