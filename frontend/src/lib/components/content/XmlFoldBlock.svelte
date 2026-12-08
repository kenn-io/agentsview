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
  // Screen readers spell out underscores, so spoken names use spaces.
  let spokenTag = $derived(tag.replaceAll("_", " "));
  let collapseHint = $derived(m.xml_fold_collapse({ tag }));
  let hint = $derived(open ? collapseHint : m.xml_fold_expand({ tag }));
</script>

<!-- Folds like an XML element in a code editor. The body mounts only while
     open, because a long session repeats an 11 KB block on every turn. -->
<Disclosure variant="bare" bind:open class="xml-fold" summaryAttributes={{ class: "xml-fold-toggle", title: hint, "aria-label": spokenTag }}>
  {#snippet summary()}
    <span class="gutter" aria-hidden="true">
      {#if open}
        <SquareMinusIcon size="13" strokeWidth="1.8" />
      {:else}
        <SquarePlusIcon size="13" strokeWidth="1.8" />
      {/if}
    </span>
    <CodeXmlIcon class="xml-icon" size="13" strokeWidth="1.8" aria-hidden="true" />
    <span class="tag" class:open-tag={!open}>&lt;{tag}&gt;</span>
    {#if !open}
      <span class="ellipsis" aria-hidden="true">⋯</span>
      <span class="tag">&lt;/{tag}&gt;</span>
    {/if}
  {/snippet}
  {#if open}
    <pre class="xml-fold-body">{content}</pre>
    <!-- The closing tag also collapses, so a reader at the end of a long
         body does not scroll back up to fold it. -->
    <button type="button" class="xml-fold-toggle xml-fold-close" title={collapseHint} aria-label={m.xml_fold_collapse_label({ tag: spokenTag })}
      onclick={(event) => {
        // This button unmounts on close, so hand focus to the summary above.
        event.currentTarget.closest("details")?.querySelector("summary")?.focus();
        open = false;
      }}>
      <span class="gutter" aria-hidden="true"><SquareMinusIcon size="13" strokeWidth="1.8" /></span>
      <span class="icon-space" aria-hidden="true"></span>
      <span class="tag" aria-hidden="true">&lt;/{tag}&gt;</span>
    </button>
  {/if}
</Disclosure>

<style>
  /* Both tags start one icon column in from the toggle, like an editor's
     opening and closing tags. The indent guide runs under the toggle. */
  :global(.xml-fold) {
    --xml-fold-icon: 13px;
    --xml-fold-gap: var(--space-3);
    --xml-fold-pad: var(--space-1);
    --xml-fold-guide: 1px;
    --xml-fold-tag-indent: calc(var(--xml-fold-pad) + 2 * (var(--xml-fold-icon) + var(--xml-fold-gap)));
    font-family: var(--font-mono);
    font-size: var(--font-size-sm);
    line-height: 1.6;
    color: var(--text-muted);
  }

  :global(.xml-fold-toggle) {
    display: inline-flex;
    overflow: hidden;
    align-items: center;
    gap: var(--xml-fold-gap);
    min-width: 0;
    max-width: 100%;
    min-height: 24px;
    user-select: none;
    padding: 0 var(--xml-fold-gap) 0 var(--xml-fold-pad);
    border-radius: var(--radius-sm);
  }

  :global(.xml-fold-toggle:hover) {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }

  .xml-fold-close:focus-visible {
    outline: var(--focus-ring);
    outline-offset: -2px;
  }

  .gutter {
    display: inline-flex;
    flex-shrink: 0;
  }

  .icon-space {
    width: var(--xml-fold-icon);
    flex-shrink: 0;
  }

  :global(.xml-fold-toggle .xml-icon) {
    flex-shrink: 0;
  }

  .tag {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* On a narrow folded row the closing tag gives way first, so the name stays
     whole. An open block has no closing tag in its row, so its tag may shorten. */
  .open-tag {
    flex-shrink: 0;
  }

  /* The folded-region marker an editor draws in place of hidden lines.
     kit-ui-check-ignore: an inline marker inside the summary row; kit-ui Card is a block <div> */
  .ellipsis {
    flex-shrink: 0;
    padding: 0 var(--space-2);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
    line-height: 1.15;
  }

  .xml-fold-body {
    margin: var(--space-1) 0 var(--space-1) calc(var(--xml-fold-pad) + var(--xml-fold-icon) / 2);
    padding: var(--space-2) 0 var(--space-2) calc(var(--xml-fold-tag-indent) - var(--xml-fold-pad) - var(--xml-fold-icon) / 2 - var(--xml-fold-guide));
    border-left: var(--xml-fold-guide) solid var(--border-muted);
    color: var(--text-secondary);
    font: inherit;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
</style>
