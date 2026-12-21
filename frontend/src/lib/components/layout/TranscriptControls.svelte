<script lang="ts">
  import { onDestroy } from "svelte";
  import { m } from "../../i18n/index.js";
  import {
    ArrowDownToLineIcon,
    ArrowDownWideNarrowIcon,
    ArrowUpNarrowWideIcon,
    CheckIcon,
    CopyIcon,
  } from "../../icons.js";
  import { fetchMarkdownExport } from "../../api/client.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { copyToClipboard } from "../../utils/clipboard.js";
  import TranscriptViewMenu from "./TranscriptViewMenu.svelte";

  // Controls that act on the open transcript: what it shows, whether it
  // follows new messages, and its order. SessionBreadcrumb places them in
  // the session header.

  let copied = $state(false);
  let copyTimer: ReturnType<typeof setTimeout> | undefined;

  onDestroy(() => clearTimeout(copyTimer));

  async function copyAsMarkdown() {
    const id = sessions.activeSessionId;
    if (!id) return;
    try {
      const text = await fetchMarkdownExport(id, ui.hiddenBlocks);
      if (!(await copyToClipboard(text))) return;
    } catch (e) {
      console.error("Copy as Markdown failed:", e);
      return;
    }
    clearTimeout(copyTimer);
    copied = true;
    copyTimer = setTimeout(() => {
      copied = false;
    }, 1500);
  }
</script>

<span class="transcript-controls">
  <TranscriptViewMenu />
  <!-- Follow latest stays visible: it is live state, and its pressed look
       is the only sign that the view is pinned to new messages. -->
  <button
    class="control-btn"
    class:active={ui.followLatest}
    onclick={() => ui.toggleFollowLatest()}
    title={m.header_actions_follow_latest()}
    aria-label={m.header_actions_follow_latest()}
    aria-pressed={ui.followLatest}
  >
    <ArrowDownToLineIcon size="14" aria-hidden="true" />
  </button>
  <button
    class="control-btn"
    onclick={() => ui.toggleSort()}
    title={m.header_actions_toggle_sort()}
    aria-label={m.header_actions_toggle_sort()}
  >
    {#if ui.sortNewestFirst}
      <ArrowDownWideNarrowIcon size="14" aria-hidden="true" />
    {:else}
      <ArrowUpNarrowWideIcon size="14" aria-hidden="true" />
    {/if}
  </button>
  {#if sessions.activeSessionId}
    <button
      class="control-btn"
      onclick={copyAsMarkdown}
      title={copied ? m.common_copied() : m.header_actions_copy_as_markdown_help()}
      aria-label={copied ? m.common_copied() : m.header_actions_copy_as_markdown()}
    >
      {#if copied}
        <CheckIcon size="14" aria-hidden="true" />
      {:else}
        <CopyIcon size="14" aria-hidden="true" />
      {/if}
    </button>
  {/if}
</span>

<style>
  .transcript-controls {
    display: inline-flex;
    align-items: center;
    gap: 2px;
    flex-shrink: 0;
  }

  .control-btn {
    width: 28px;
    height: 28px;
    display: flex;
    align-items: center;
    justify-content: center;
    border-radius: var(--radius-sm);
    color: var(--text-secondary);
    flex-shrink: 0;
    transition: background 0.12s, color 0.12s;
  }

  .control-btn:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .control-btn.active {
    background: var(--selected-bg);
    box-shadow: var(--selected-edge);
    color: var(--text-primary);
  }

  /* The 44px touch target narrows with zoom, so all four controls still
     share one row on a 360px screen at 200%. */
  @media (pointer: coarse) {
    .control-btn {
      width: min(44px, calc(44px * var(--agentsview-zoom-compensation, 1)));
      height: 44px;
    }
  }
</style>
