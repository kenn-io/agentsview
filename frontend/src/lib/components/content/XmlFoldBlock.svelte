<script lang="ts">
  import { Disclosure } from "@kenn-io/kit-ui";
  import { CodeXmlIcon, SquareMinusIcon, SquarePlusIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";

  interface Props {
    tag: string;
    content: string;
  }

  let { tag, content }: Props = $props();
  let open = $state(false);
  let hint = $derived(open ? m.xml_fold_collapse({ tag }) : m.xml_fold_expand({ tag }));
</script>

<!-- Folds like an XML element in a code editor. The body mounts only while
     open, because a long session repeats an 11 KB block on every turn. -->
<Disclosure variant="bare" bind:open class="xml-fold" summaryAttributes={{ class: "xml-fold-toggle", title: hint }}>
  {#snippet summary()}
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
  {/snippet}
  {#if open}
    <pre class="xml-fold-body">{content}</pre>
    <div class="closing"><span class="tag">&lt;/{tag}&gt;</span></div>
  {/if}
</Disclosure>

<style>
  /* Both tags start one icon column in from the toggle, like an editor's
     opening and closing tags. The indent guide runs under the toggle. */
  :global(.xml-fold) {
    --xml-fold-icon: 13px;
    --xml-fold-gap: 6px;
    --xml-fold-pad: 2px;
    --xml-fold-tag-indent: calc(var(--xml-fold-pad) + 2 * (var(--xml-fold-icon) + var(--xml-fold-gap)));
    font-family: var(--font-mono);
    font-size: 12px;
    line-height: 1.6;
    color: var(--text-muted);
  }

  :global(.xml-fold-toggle) {
    display: inline-flex;
    align-items: center;
    gap: var(--xml-fold-gap);
    max-width: 100%;
    padding: 1px 6px 1px var(--xml-fold-pad);
    border-radius: var(--radius-sm);
  }

  :global(.xml-fold-toggle:hover) {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }

  .gutter {
    display: inline-flex;
    flex-shrink: 0;
  }

  :global(.xml-fold-toggle .xml-icon) {
    flex-shrink: 0;
  }

  .tag {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* The folded-region marker an editor draws in place of hidden lines. */
  .ellipsis {
    flex-shrink: 0;
    padding: 0 5px;
    border: 1px solid var(--border-muted);
    border-radius: 3px;
    background: var(--bg-inset);
    line-height: 14px;
  }

  .xml-fold-body {
    margin: 2px 0 2px calc(var(--xml-fold-pad) + var(--xml-fold-icon) / 2);
    padding: 4px 0 4px calc(var(--xml-fold-tag-indent) - var(--xml-fold-pad) - var(--xml-fold-icon) / 2);
    border-left: 1px solid var(--border-muted);
    color: var(--text-secondary);
    font: inherit;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .closing {
    display: flex;
    padding-left: var(--xml-fold-tag-indent);
  }
</style>
