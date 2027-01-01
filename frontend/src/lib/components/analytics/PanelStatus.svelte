<script lang="ts">
  import { m } from "../../i18n/index.js";
  import LoadWait from "./LoadWait.svelte";
  import LoadError from "../shared/LoadError.svelte";
  import PanelSkeleton, { type SkeletonShape } from "./PanelSkeleton.svelte";

  interface Props {
    hasData: boolean;
    pending: boolean;
    error: string | null;
    /** When the running read began, on the `performance.now()` clock. */
    since?: number;
    onRetry: () => void;
    loadingLabel?: string;
    /** What the loaded content looks like. Null for a panel that always has
     * content to show, such as placeholders. */
    skeleton?: SkeletonShape | null;
    /** Height of the loaded content, used until the panel has loaded once. */
    height?: number;
  }

  let {
    hasData,
    pending,
    error,
    since,
    onRetry,
    loadingLabel = m.usage_loading(),
    skeleton = { kind: "rows" },
    height = 120,
  }: Props = $props();

  let anchor = $state<HTMLDivElement>();
  let loadedHeight = $state(0);

  // A filter change drops the panel's data until the new read lands. Remember
  // how tall the content was so the page does not move in between.
  $effect(() => {
    const panel = anchor?.parentElement;
    if (!panel || !hasData || error || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(() => {
      const box = panel.getBoundingClientRect();
      if (box.height === 0) return;
      // The app's zoom setting scales rectangles but not style lengths.
      const scale = box.height / panel.offsetHeight;
      loadedHeight = (box.bottom - anchor!.getBoundingClientRect().bottom) / scale;
    });
    observer.observe(panel);
    return () => observer.disconnect();
  });
</script>

<!-- A dashboard panel's own load state, so one failed panel never blanks
     the others. A failed retry keeps the error until a load succeeds. -->
{#if skeleton}
  <!-- Marks where the content starts. -->
  <div bind:this={anchor}></div>
{/if}
{#if error}
  <LoadError
    class="panel-status-error"
    message={error}
    onRetry={pending ? undefined : onRetry}
    telemetry="analytics"
  />
  {#if pending}
    <div role="status">
      <span class="kit-sr-only">{loadingLabel}</span>
      <LoadWait {since} />
    </div>
  {/if}
{:else if !hasData && skeleton}
  <PanelSkeleton label={loadingLabel} shape={skeleton} height={loadedHeight || height} {since} />
{/if}

<style>
  :global(.panel-status-error) {
    margin-block: 12px;
  }
</style>
