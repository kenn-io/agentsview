<script lang="ts">
  import { CalendarIcon, ClockIcon, XIcon } from "../../icons.js";
  import { formatDayRange, m } from "../../i18n/index.js";
  import { analytics } from "../../stores/analytics.svelte.js";
  import { weekHoursLabel } from "./weekHours.js";

  const dateLabel = $derived.by(() => {
    if (!analytics.selectedDate) return "";
    const d = new Date(analytics.selectedDate + "T00:00:00");
    return d.toLocaleDateString("en", {
      month: "short",
      day: "numeric",
      year: "numeric",
    });
  });
</script>

{#snippet chip(Icon: typeof ClockIcon, label: string, title: string, clear: () => void)}
  <button class="selection-chip" onclick={clear} {title}>
    <Icon size="10" strokeWidth="1.8" aria-hidden="true" />
    <span class="label">{label}</span>
    <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
  </button>
{/snippet}

<!-- The day, date range, and hours selected on the charts. -->
{#if analytics.selectedDate}
  {@render chip(CalendarIcon, dateLabel, m.analytics_filters_clear_date(), () =>
    analytics.clearDate(),
  )}
{/if}
{#if analytics.selectedActivityRange}
  {@const range = analytics.selectedActivityRange}
  {@render chip(
    CalendarIcon,
    formatDayRange(range.from, range.to, false),
    m.sidebar_clear_selection(),
    () => analytics.clearActivitySelection(),
  )}
{/if}
{#if analytics.selectedWeekHours.size > 0}
  {@render chip(
    ClockIcon,
    weekHoursLabel(analytics.selectedWeekHours),
    m.analytics_filters_clear_time(),
    () => analytics.clearTimeFilter(),
  )}
{/if}

<style>
  .selection-chip {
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

  .selection-chip:hover {
    background: color-mix(in srgb, var(--accent-blue) 18%, transparent);
  }

  .selection-chip :global(svg) {
    flex-shrink: 0;
  }

  .label {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
</style>
