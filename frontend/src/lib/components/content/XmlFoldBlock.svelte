<script lang="ts">
  import { CodeXmlIcon, SquareMinusIcon, SquarePlusIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";

  interface Props {
    tag: string;
    content: string;
  }

  let { tag, content }: Props = $props();
  let open = $state(false);
  let label = $derived(open
    ? m.xml_fold_collapse({ tag })
    : m.xml_fold_expand({ tag }));
</script>

<div class="xml-fold" class:open>
  <button type="button" class="xml-fold-toggle" aria-expanded={open} aria-label={label} title={label}
    onclick={() => { open = !open; }}>
    <span class="gutter" aria-hidden="true">
      {#if open}
        <SquareMinusIcon size="13" strokeWidth="1.8" />
      {:else}
        <SquarePlusIcon size="13" strokeWidth="1.8" />
      {/if}
    </span>
    <CodeXmlIcon class="xml-icon" size="13" strokeWidth="1.8" aria-hidden="true" />
    <span class="tag">&lt;{tag}&gt;</span>
    {#if !open}
      <span class="ellipsis" aria-hidden="true">⋯</span>
      <span class="tag">&lt;/{tag}&gt;</span>
    {/if}
  </button>
  {#if open}
    <pre class="xml-fold-body">{content}</pre>
    <div class="closing"><span class="tag">&lt;/{tag}&gt;</span></div>
  {/if}
</div>

<style>
  .xml-fold {
    font-family: var(--font-mono);
    font-size: 12px;
    line-height: 1.6;
    color: var(--text-muted);
  }

  .xml-fold-toggle {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    max-width: 100%;
    padding: 1px 6px 1px 2px;
    border: none;
    border-radius: var(--radius-sm);
    background: transparent;
    color: inherit;
    font: inherit;
    text-align: left;
    cursor: pointer;
  }

  .xml-fold-toggle:hover {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }

  .gutter {
    display: inline-flex;
    flex-shrink: 0;
  }

  .xml-fold-toggle :global(.xml-icon) {
    flex-shrink: 0;
  }

  .tag {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* The folded-region marker VS Code draws in place of hidden lines. */
  .ellipsis {
    flex-shrink: 0;
    padding: 0 5px;
    border: 1px solid var(--border-muted);
    border-radius: 3px;
    background: var(--bg-inset);
    line-height: 14px;
  }

  .xml-fold-body {
    margin: 2px 0 2px 9px;
    padding: 4px 0 4px 16px;
    border-left: 1px solid var(--border-muted);
    color: var(--text-secondary);
    font: inherit;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .closing {
    padding-left: 21px;
  }
</style>
