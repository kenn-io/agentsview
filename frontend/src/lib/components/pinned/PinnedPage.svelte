<script lang="ts">
  import { onDestroy } from "svelte";
  import { CopyButton, EmptyState, overlayScrollbars } from "@kenn-io/kit-ui";
  import LibraryPageHeader from "../shared/LibraryPageHeader.svelte";
  import LoadError from "../shared/LoadError.svelte";
  import LoadingState from "../shared/LoadingState.svelte";
  import { m } from "../../i18n/index.js";
  import {
    ExternalLinkIcon,
    PinIcon,
    XIcon,
  } from "../../icons.js";
  import { pins } from "../../stores/pins.svelte.js";
  import { generatedErrorMessage } from "../../api/runtime.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { router } from "../../stores/router.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { formatRelativeTime, truncate } from "../../utils/format.js";
  import { loadAssetImages, renderMarkdown } from "../../utils/markdown.js";
  import { highlightCodeFences } from "../../utils/highlight-fences.js";
  import { copyToClipboard } from "../../utils/clipboard.js";
  import { isTypedPrompt, normalizeMessagePreview, previewMessage, splitUserImageLines } from "../../utils/messages.js";
  import { parseSkillInvocation, parseTypedPrompt } from "../../utils/content-parser.js";
  import CodeBlock from "../content/CodeBlock.svelte";
  import PromptImages from "../content/PromptImages.svelte";
  import XmlFoldBlock from "../content/XmlFoldBlock.svelte";
  import PromptModeControl from "../content/PromptModeControl.svelte";
  import type { DbMessage as Message } from "../../api/generated/index.js";
  $effect(() => {
    pins.loadAll(sessions.filters.project || undefined);
  });

  function retryLoad() {
    void pins.loadAll(sessions.filters.project || undefined);
  }

  onDestroy(() => pins.cancelAllPinsRead());

  /** Set of expanded pin IDs. */
  let expanded: Set<number> = $state(new Set());
  /** Typed-prompt pins switched to Formatted. */
  let formatted: Set<number> = $state(new Set());
  let pinError = $state("");
  let failedPinId: number | null = $state(null);

  async function unpin(pin: import("../../api/generated/index.js").DbPinnedMessage) {
    pinError = "";
    try {
      if (pin.message_key) await pins.removeReference(pin);
      else await pins.unpin(pin.session_id, pin.message_id);
    } catch (error) {
      failedPinId = pin.id;
      pinError = generatedErrorMessage(error);
    }
  }

  // A pin carries no system flag, so a skill expansion is known by its envelope.
  function isTypedPin(pin: import("../../api/generated/index.js").DbPinnedMessage) {
    const message = { role: pin.role ?? "", content: pin.content ?? "" } as Message;
    return isTypedPrompt(message) && !parseSkillInvocation(message.content);
  }

  function setFormatted(pinId: number, on: boolean) {
    const next = new Set(formatted);
    if (on) next.add(pinId);
    else next.delete(pinId);
    formatted = next;
  }

  function toggleExpand(pinId: number) {
    const next = new Set(expanded);
    if (next.has(pinId)) next.delete(pinId);
    else next.add(pinId);
    expanded = next;
  }

  function navigateToPin(sessionId: string, ordinal: number) {
    ui.scrollToOrdinal(ordinal, sessionId);
    router.navigateToSession(sessionId);
  }

  function getSessionInfo(pin: import("../../api/generated/index.js").DbPinnedMessage) {
    // Use backend-provided session metadata (available for all-pins
    // query). Fall back to the sessions store for older data.
    if (pin.session_project || pin.session_agent) {
      return {
        project: pin.session_project ?? "unknown",
        agent: pin.session_agent ?? "unknown",
        name:
          pin.session_display_name
          ?? (
            normalizeMessagePreview(pin.session_first_message)
            || pin.session_project
            || pin.session_id.slice(0, 12)
          ),
      };
    }
    const row = sessions.byId.get(pin.session_id);
    const s = row ? sessions.view(row) : undefined;
    return s
      ? {
          project: s.project,
          agent: s.agent,
          // normalizeMessagePreview can return "" — use || not ?? to fall through.
          name:
            s.display_name
            ?? (normalizeMessagePreview(s.first_message) || s.project),
        }
      : {
          project: "unknown",
          agent: "unknown",
          name: pin.session_id.slice(0, 12) + "...",
        };
  }

  let copiedId: number | null = $state(null);

  async function handleCopy(pinId: number, content: string | null | undefined) {
    if (!content) return;
    const ok = await copyToClipboard(content);
    if (ok) {
      copiedId = pinId;
      setTimeout(() => { if (copiedId === pinId) copiedId = null; }, 1500);
    }
  }

  function previewContent(content: string | null | undefined, isUser: boolean, typed: boolean): string {
    if (!content) return "";
    let cleaned = isUser ? previewMessage(content).text : content;
    // Thinking tags and tool use markers someone typed are their own words.
    if (!typed) {
      cleaned = cleaned
        .replace(/<antThinking>[\s\S]*?<\/antThinking>/g, "")
        .replace(/\[tool_use:.*?\]/g, "");
    }
    cleaned = cleaned
      .replace(/^\s*\n/, "")
      .trimEnd();
    return truncate(cleaned, 300);
  }
</script>

<div class="pinned-page">
  <LibraryPageHeader title={m.pinned_title()}>
    {#snippet trailing()}
      {#if pins.pins.length > 0}
        <span class="pin-count">{pins.pins.length}</span>
      {/if}
    {/snippet}
  </LibraryPageHeader>

  {#if pins.error && pins.pins.length === 0}
    <LoadError message={pins.error} onRetry={retryLoad} />
  {:else if pins.loading && pins.pins.length === 0}
    <LoadingState label={m.pinned_loading()} />
  {:else if pins.pins.length === 0 && sessions.filters.project}
    <EmptyState
      align="top"
      title={m.pinned_none_for_project()}
      description={m.pinned_none_for_project_hint()}
    >
      {#snippet icon()}
        <PinIcon size="24" strokeWidth="1.75" />
      {/snippet}
    </EmptyState>
  {:else if pins.pins.length === 0}
    <EmptyState align="top" title={m.pinned_none()} description={m.pinned_none_hint()}>
      {#snippet icon()}
        <PinIcon size="24" strokeWidth="1.75" />
      {/snippet}
    </EmptyState>
  {:else}
    {#if pins.error}
      <LoadError message={pins.error} onRetry={retryLoad} />
    {/if}
    <div class="pin-list">
      {#each pins.pins as pin (`${pin.session_id}:${pin.message_key ?? pin.id}`)}
        {@const info = getSessionInfo(pin)}
        {@const isExpanded = expanded.has(pin.id)}
        {@const isUser = pin.role === "user"}
        {@const typed = !!pin.content && isTypedPin(pin)}
        {@const preview = previewContent(pin.content, isUser, typed)}
        {@const hasImages = isUser && splitUserImageLines(pin.content ?? "").groups.length > 0}
        <!-- A typed prompt always expands, since the switch is in the expanded view. -->
        {@const hasMore = typed || hasImages || (pin.content?.length ?? 0) > 300}
        <div class="pin-card" class:expanded={isExpanded}>
          {#if pinError && failedPinId === pin.id}<p role="alert">{pinError}</p>{/if}
          <div class="pin-card-header">
            <span
              class="role-badge"
              class:user={pin.role === "user"}
              class:assistant={pin.role === "assistant"}
              class:tool={pin.role === "tool"}
            >
              {pin.role === "user" ? "U" : pin.role === "tool" ? "T" : "A"}
            </span>
            <span class="pin-agent">{info.agent}</span>
            <span class="pin-session-name">{truncate(info.name, 60)}</span>
            <span class="pin-ordinal">#{pin.ordinal}</span>
            <span class="pin-time">{formatRelativeTime(pin.created_at)}</span>
          </div>

          {#if pin.unresolved}
            <div class="pin-content-preview">{m.pinned_unresolved()}</div>
          {/if}
          {#if preview || hasImages}
            <div class="pin-content-wrap">
              {#if isExpanded && typed}
                <PromptModeControl value={formatted.has(pin.id) ? "formatted" : "raw"}
                  onchange={(next) => setFormatted(pin.id, next === "formatted")} />
              {/if}
              {#if isExpanded && typed && !formatted.has(pin.id)}
                <!-- The blank line after leading pictures is the archive's, not the person's. -->
                {@const prompt = splitUserImageLines(pin.content ?? "")}
                <div class="pin-content-full" {@attach overlayScrollbars({ axis: "y" })}>
                  <PromptImages groups={prompt.groups} />
                  {#each parseTypedPrompt(prompt.text) as segment, index (index)}
                    {#if segment.type === "images"}
                      <PromptImages groups={segment.groups} />
                    {:else if segment.type === "code"}
                      <CodeBlock content={segment.content} language={segment.label} />
                    {:else if segment.type === "xml-fold"}
                      <XmlFoldBlock tag={segment.label ?? ""} content={segment.content} />
                    {:else}
                      <div class="pin-prompt-text">{segment.content}</div>
                    {/if}
                  {/each}
                </div>
              {:else if isExpanded && pin.content}
                <div
                  class="pin-content-full markdown"
                  use:highlightCodeFences={{ content: pin.content }}
                  use:loadAssetImages={pin.content}
                  {@attach overlayScrollbars({ axis: "y" })}
                >
                  {@html renderMarkdown(pin.content, {
                    renderUnknownXmlBlocksAsPreformatted: ui.renderUnknownXmlBlocksAsPreformatted,
                    fileLinksAsText: true,
                    alerts: true,
                  })}
                </div>
              {:else}
                <div class="pin-content-preview">{preview}</div>
              {/if}
            </div>
          {/if}

          <div class="pin-card-footer">
            <button
              class="pin-card-meta"
              disabled={pin.unresolved}
              onclick={() => navigateToPin(pin.session_id, pin.ordinal)}
              title={m.pinned_go_to_message()}
            >
              <ExternalLinkIcon size="10" strokeWidth="2.2" aria-hidden="true" />
              <span>{info.project}</span>
            </button>
            <div class="pin-card-actions">
              {#if hasMore}
                <button
                  class="expand-btn"
                  onclick={() => toggleExpand(pin.id)}
                >
                  {isExpanded ? m.pinned_collapse() : m.pinned_expand()}
                </button>
              {/if}
              <CopyButton
                copied={copiedId === pin.id}
                ariaLabel={m.pinned_copy_message()}
                copiedAriaLabel={m.pinned_copied_message()}
                title={m.pinned_copy_message()}
                copiedTitle={m.pinned_copied_message()}
                onclick={() => handleCopy(pin.id, pin.content)}
              />
              <button
                class="unpin-btn"
                title={m.pinned_unpin()}
                onclick={() => unpin(pin)}
              >
                <XIcon size="12" strokeWidth="2.4" aria-hidden="true" />
              </button>
            </div>
          </div>
        </div>
      {/each}
    </div>
  {/if}
</div>

<style>
  /* Shared library page frame: a 1040px content column. */
  .pinned-page {
    max-width: 1088px;
    margin: 0 auto;
    padding: 28px 24px;
  }

  .pin-count {
    color: var(--text-muted);
    font-size: 13px;
    font-variant-numeric: tabular-nums;
  }


  .pin-list {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(340px, 1fr));
    gap: 12px;
  }

  .pin-card {
    background: var(--bg-surface);
    border: 1px solid var(--border-muted);
    border-radius: 8px;
    transition: border-color 0.15s;
  }

  .pin-card:hover {
    border-color: var(--border-default);
  }

  .pin-card-header {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 10px 14px 0;
  }

  .role-badge {
    width: 18px;
    height: 18px;
    border-radius: 50%;
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 9px;
    font-weight: 700;
    color: var(--accent-purple-foreground);
    flex-shrink: 0;
    line-height: 1;
    background: var(--accent-purple);
  }

  .role-badge.user {
    background: var(--accent-blue);
    color: var(--accent-blue-foreground);
  }

  .role-badge.tool {
    background: var(--text-muted);
    color: var(--bg-surface);
  }

  .pin-agent {
    font-size: 9px;
    font-weight: 600;
    text-transform: uppercase;
    color: var(--accent-purple);
    letter-spacing: 0.03em;
    flex-shrink: 0;
  }

  .pin-session-name {
    font-size: 12px;
    font-weight: 500;
    color: var(--text-primary);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    flex: 1;
    min-width: 0;
  }

  .pin-ordinal {
    font-size: 10px;
    color: var(--text-muted);
    flex-shrink: 0;
  }

  .pin-time {
    font-size: 10px;
    color: var(--text-muted);
    flex-shrink: 0;
  }

  .pin-content-wrap {
    padding: 8px 14px;
  }

  .pin-content-wrap :global(.prompt-mode) { margin-bottom: 8px; }

  .pin-prompt-text {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .pin-content-preview {
    font-size: 12px;
    line-height: 1.6;
    color: var(--text-secondary);
    white-space: pre-wrap;
    word-break: break-word;
  }

  .pin-content-full {
    font-size: 13px;
    line-height: 1.65;
    color: var(--text-primary);
    word-wrap: break-word;
    max-height: 500px;
    overflow-y: auto;
  }

  /* Markdown prose inside expanded pins */
  .pin-content-full :global(p) {
    margin: 0.4em 0;
  }
  .pin-content-full :global(p:first-child) {
    margin-top: 0;
  }
  .pin-content-full :global(p:last-child),
  .pin-content-full :global(p:has(+ .kit-scrollbar)) {
    margin-bottom: 0;
  }
  .pin-content-full :global(.kit-markdown-alert__title + p) {
    margin-top: 0;
  }
  .pin-content-full :global(code) {
    font-family: var(--font-mono);
    font-size: 0.85em;
    background: var(--bg-inset);
    border: 1px solid var(--border-muted);
    border-radius: 4px;
    padding: 0.15em 0.4em;
  }
  .pin-content-full :global(code.file-link-target) {
    color: var(--text-muted);
  }
  .pin-content-full :global(pre:not(.unknown-xml-block)) {
    background: var(--code-bg);
    color: var(--code-text);
    border-radius: var(--radius-md);
    padding: 10px 14px;
    overflow-x: auto;
    margin: 0.4em 0;
  }
  .pin-content-full :global(pre code) {
    background: none;
    border: none;
    padding: 0;
    font-size: 12px;
    color: inherit;
  }
  .pin-content-full :global(ul),
  .pin-content-full :global(ol) {
    padding-left: 1.4em;
    margin: 0.4em 0;
  }
  .pin-content-full :global(blockquote) {
    border-left: 3px solid var(--border-default);
    margin: 0.4em 0;
    padding: 0.2em 0.8em;
    color: var(--text-secondary);
  }
  .pin-content-full :global(a) {
    color: var(--accent-blue);
    text-decoration: none;
  }
  .pin-content-full :global(a:hover) {
    text-decoration: underline;
  }

  .pin-card-footer {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 6px 14px 10px;
  }

  .pin-card-meta {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    font-size: 10px;
    color: var(--text-muted);
    background: none;
    border: none;
    cursor: pointer;
    padding: 3px 8px;
    border-radius: var(--radius-sm);
    transition: background 0.12s, color 0.12s;
  }

  .pin-card-meta:hover {
    background: var(--bg-surface-hover);
    color: var(--accent-blue);
  }

  .pin-card-actions {
    display: flex;
    align-items: center;
    gap: 4px;
  }

  .expand-btn {
    font-size: 10px;
    font-weight: 500;
    color: var(--accent-blue);
    background: none;
    border: none;
    cursor: pointer;
    padding: 3px 8px;
    border-radius: var(--radius-sm);
    transition: background 0.12s;
  }

  .expand-btn:hover {
    background: color-mix(in srgb, var(--accent-blue) 8%, transparent);
  }

  .unpin-btn {
    display: flex;
    align-items: center;
    justify-content: center;
    width: 26px;
    height: 26px;
    border: none;
    border-radius: var(--radius-sm);
    background: transparent;
    color: var(--text-muted);
    cursor: pointer;
    flex-shrink: 0;
    transition: background 0.15s, color 0.15s;
  }

  .unpin-btn:hover {
    background: color-mix(in srgb, var(--accent-red, #e55) 12%, transparent);
    color: var(--accent-red, #e55);
  }

  /* Make expanded cards span full width in grid */
  .pin-card.expanded {
    grid-column: 1 / -1;
  }
</style>
