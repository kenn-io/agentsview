<script lang="ts">
  import type { Snippet } from "svelte";
  import { XIcon } from "../../icons.js";

  interface Props {
    title: string;
    onclick: () => void;
    children: Snippet;
  }

  let { title, onclick, children }: Props = $props();
</script>

<button class="filter-chip" {onclick} {title}>
  {@render children()}
  <span class="chip-x">
    <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
  </span>
</button>

<style>
  .filter-chip {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    height: 22px;
    padding: 0 6px;
    font-size: 11px;
    font-weight: 500;
    color: var(--accent-blue);
    background: color-mix(
      in srgb, var(--accent-blue) 10%, transparent
    );
    border-radius: var(--radius-sm);
    cursor: pointer;
    transition: background 0.1s;
  }

  .filter-chip:hover {
    background: color-mix(
      in srgb, var(--accent-blue) 18%, transparent
    );
  }

  .chip-x {
    display: inline-flex;
    align-items: center;
    opacity: 0.65;
    flex-shrink: 0;
  }
</style>
