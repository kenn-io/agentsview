<!-- ABOUTME: Shows a prompt's archived pictures, one group per run of picture lines. -->
<!-- ABOUTME: A picture the import could not store shows as a placeholder. -->
<script lang="ts">
  import { IMAGE_UNAVAILABLE } from "../../utils/messages.js";
  import ToolResultImages from "./ToolResultImages.svelte";

  let { groups }: { groups: (string[] | null)[] } = $props();
</script>

{#each groups as group, index (index)}
  {#if group}
    <ToolResultImages sources={group} />
  {:else}
    <div class="image-unavailable">{IMAGE_UNAVAILABLE}</div>
  {/if}
{/each}

<style>
  .image-unavailable {
    font-size: 13px;
    line-height: 1.7;
    color: var(--text-muted);
  }
  :global(.compact) .image-unavailable {
    font-size: 12px;
    line-height: 1.55;
  }
</style>
