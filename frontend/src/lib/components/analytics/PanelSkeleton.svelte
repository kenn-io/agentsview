<script module lang="ts">
  export type SkeletonShape =
    | { kind: "bars" }
    | { kind: "rows" }
    | { kind: "tiles" }
    /** A seven-row grid. `left`, `top`, and `bottom` leave room for its labels. */
    | {
        kind: "cells";
        columns: number;
        left: number;
        top: number;
        bottom?: number;
        width?: number;
      };
</script>

<script lang="ts">
  import LoadWait from "./LoadWait.svelte";

  interface Props {
    label: string;
    shape: SkeletonShape;
    height: number;
    /** When the running read began, on the `performance.now()` clock. */
    since?: number;
  }

  let { label, shape, height, since }: Props = $props();

  const BAR_HEIGHTS = [35, 50, 42, 65, 55, 78, 60, 88, 70, 52, 66, 45];
  const ROW_WIDTHS = [82, 64, 73, 51, 60, 44];
  const rows = $derived(Math.max(1, Math.floor(height / 28)));
</script>

<div class="loading-state skeleton {shape.kind}" role="status" style:height="{height}px">
  <span class="kit-sr-only">{label}</span>
  <div class="wait"><LoadWait {since} /></div>
  {#if shape.kind === "bars"}
    {#each { length: 24 } as _, i (i)}
      <span class="block" style:height="{BAR_HEIGHTS[i % BAR_HEIGHTS.length]}%"></span>
    {/each}
  {:else if shape.kind === "cells"}
    <div
      class="cell-grid"
      style:width={shape.width ? `${shape.width}px` : undefined}
      style:padding="{shape.top}px 4px {shape.bottom ?? 4}px {shape.left}px"
      style:grid-template-columns="repeat({shape.columns}, 1fr)"
    >
      {#each { length: shape.columns * 7 } as _, i (i)}<span class="block"></span>{/each}
    </div>
  {:else if shape.kind === "tiles"}
    {#each { length: 7 } as _, i (i)}<span class="block"></span>{/each}
  {:else}
    {#each { length: rows } as _, i (i)}
      <span class="block" style:width="{ROW_WIDTHS[i % ROW_WIDTHS.length]}%"></span>
    {/each}
  {/if}
</div>

<style>
  /* Holds the loaded panel's height, so its shape must never add to it. */
  .skeleton {
    position: relative;
    box-sizing: border-box;
    overflow: hidden;
  }

  .wait {
    position: absolute;
    top: 50%;
    left: 50%;
    transform: translate(-50%, -50%);
  }

  .block {
    display: block;
    border-radius: 2px;
    background: color-mix(in srgb, var(--text-primary) 7%, transparent);
    animation: skeleton-pulse 1.8s ease-in-out infinite alternate;
  }

  .bars {
    display: flex;
    align-items: flex-end;
    gap: 4px;
    padding: 12px 8px 24px 40px;
  }

  .bars .block {
    flex: 1;
  }

  .cell-grid {
    display: grid;
    grid-template-rows: repeat(7, 1fr);
    gap: 2px;
    box-sizing: border-box;
    height: 100%;
    max-width: 100%;
  }

  .tiles {
    display: grid;
    grid-template-columns: 1fr 1fr 1fr;
    grid-auto-rows: 1fr;
    gap: 8px;
  }

  .rows {
    display: flex;
    flex-direction: column;
    justify-content: space-around;
  }

  .rows .block {
    height: 10px;
  }

  @keyframes skeleton-pulse {
    from {
      opacity: 1;
    }
    to {
      opacity: 0.5;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .block {
      animation: none;
    }
  }
</style>
