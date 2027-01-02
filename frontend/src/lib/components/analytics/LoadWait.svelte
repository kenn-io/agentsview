<script lang="ts">
  import { untrack } from "svelte";
  import { m } from "../../i18n/index.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { formatRefreshProgress } from "../../utils/refresh.js";

  interface Props {
    /** When the running read began, on the `performance.now()` clock.
     * Defaults to when this was first shown. */
    since?: number;
  }

  let { since = performance.now() }: Props = $props();

  // A quick load needs no text. A slow one shows how long it has been
  // waiting, so it does not look stuck.
  const SLOW_LOAD_MS = 3000;
  let now = $state(untrack(() => since));
  $effect(() => {
    now = since;
    const timer = setInterval(() => {
      now = performance.now();
    }, 1000);
    return () => clearInterval(timer);
  });
  const elapsedMs = $derived(now - since);
</script>

{#if elapsedMs >= SLOW_LOAD_MS}
  <span class="load-wait">
    <span aria-hidden="true">{formatRefreshProgress(m.shared_refresh_loading(), elapsedMs)}</span>
    {#if sync.syncing}<span>{m.analytics_slower_during_sync()}</span>{/if}
  </span>
{/if}

<style>
  .load-wait {
    display: flex;
    flex-direction: column;
    align-items: center;
    padding: var(--space-2) var(--space-4);
    border-radius: var(--radius-sm);
    background: var(--bg-surface);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    font-variant-numeric: tabular-nums;
    text-align: center;
  }
</style>
