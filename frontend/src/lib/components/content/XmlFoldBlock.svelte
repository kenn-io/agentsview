<script lang="ts">
  import { Disclosure } from "@kenn-io/kit-ui";
  import { ChevronRightIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";

  interface Props {
    tag: string;
    content: string;
  }

  let { tag, content }: Props = $props();
  let open = $state(false);
  let hint = $derived(open ? m.xml_fold_collapse({ tag }) : m.xml_fold_expand({ tag }));
  // Screen readers spell out underscores, so the spoken name uses spaces.
  let spokenTag = $derived(tag.replaceAll("_", " "));
</script>

<!-- Folds like an element in VS Code: a chevron, the opening tag, and an
     ellipsis where the body was. The closing tag adds nothing for a reader,
     so it is never shown. The body mounts only while open, because a long
     session repeats an 11 KB block on every turn. -->
<Disclosure variant="bare" bind:open class="xml-fold" summaryAttributes={{ class: "xml-fold-toggle", title: hint, "aria-label": spokenTag }}>
  {#snippet summary()}
    <span class="chevron" class:open aria-hidden="true">
      <ChevronRightIcon size="12" strokeWidth="2" />
    </span>
    <span class="tag" class:whole={!open}>&lt;{tag}&gt;</span>
    {#if !open}<span class="ellipsis" aria-hidden="true">⋯</span>{/if}
  {/snippet}
  {#if open}
    <pre class="xml-fold-body">{content}</pre>
  {/if}
</Disclosure>

<style>
  /* The body and its guide line up under the tag, past the chevron. */
  :global(.xml-fold) {
    --xml-fold-chevron: 12px;
    --xml-fold-gap: var(--space-2);
    --xml-fold-guide: 1px;
    font-family: var(--font-mono);
    font-size: var(--font-size-sm);
    line-height: 1.6;
    color: var(--text-muted);
  }

  :global(.xml-fold-toggle) {
    display: inline-flex;
    align-items: center;
    gap: var(--xml-fold-gap);
    min-width: 0;
    max-width: 100%;
    min-height: 24px;
    overflow: hidden;
    user-select: none;
  }

  :global(.xml-fold-toggle:hover) {
    color: var(--text-secondary);
  }

  .chevron {
    display: inline-flex;
    flex-shrink: 0;
    transition: transform var(--transition-fast);
  }

  .chevron.open {
    transform: rotate(90deg);
  }

  .tag {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* On a narrow folded row the ellipsis stays, and the tag shortens last. */
  .tag.whole {
    flex-shrink: 0;
  }

  /* The marker VS Code draws in place of folded lines: plain and grey. */
  .ellipsis {
    flex-shrink: 0;
    margin-left: calc(var(--space-1) - var(--xml-fold-gap));
    color: var(--text-muted);
    letter-spacing: 0.05em;
  }

  .xml-fold-body {
    margin: var(--space-1) 0 var(--space-1) calc(var(--xml-fold-chevron) / 2);
    padding: var(--space-1) 0 var(--space-1)
      calc(var(--xml-fold-chevron) / 2 + var(--xml-fold-gap) - var(--xml-fold-guide));
    border-left: var(--xml-fold-guide) solid var(--border-muted);
    color: var(--text-secondary);
    font: inherit;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
</style>
