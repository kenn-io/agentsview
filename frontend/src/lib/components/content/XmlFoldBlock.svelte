<script lang="ts">
  import { Disclosure } from "@kenn-io/kit-ui";
  import { SquareMinusIcon, SquarePlusIcon } from "../../icons.js";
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

<!-- Folded, the element reads `[+] <tag ... />`: a self-closing element
     whose elided content the ellipsis marks. Open, it reads like the
     element itself: `[−] <tag>`, the raw text, then `</tag>`. The body
     mounts only while open, because a long session repeats an 11 KB block
     on every turn. -->
<Disclosure variant="bare" bind:open class="xml-fold" summaryAttributes={{ class: "xml-fold-toggle", title: hint, "aria-label": spokenTag }}>
  {#snippet summary()}
    <span class="box" aria-hidden="true">
      {#if open}
        <SquareMinusIcon size="13" strokeWidth="1.8" />
      {:else}
        <SquarePlusIcon size="13" strokeWidth="1.8" />
      {/if}
    </span>
    <span class="tag">&lt;{tag}{#if !open}<span class="ellipsis" aria-hidden="true">{" ..."}</span>{" /"}{/if}&gt;</span>
  {/snippet}
  {#if open}
    <pre class="xml-fold-body">{content}</pre>
    <div class="closing">&lt;/{tag}&gt;</div>
  {/if}
</Disclosure>

<style>
  /* The body and its guide line up under the tag, past the box. */
  :global(.xml-fold) {
    --xml-fold-box: 13px;
    --xml-fold-gap: var(--space-3);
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

  .box {
    display: inline-flex;
    flex-shrink: 0;
  }

  .tag {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .closing {
    padding-left: calc(var(--xml-fold-box) + var(--xml-fold-gap));
  }

  .xml-fold-body {
    margin: var(--space-1) 0 var(--space-1) calc(var(--xml-fold-box) / 2);
    padding: var(--space-1) 0 var(--space-1)
      calc(var(--xml-fold-box) / 2 + var(--xml-fold-gap) - var(--xml-fold-guide));
    border-left: var(--xml-fold-guide) solid var(--border-muted);
    color: var(--text-secondary);
    font: inherit;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
</style>
