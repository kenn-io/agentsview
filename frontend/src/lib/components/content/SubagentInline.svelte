<!-- ABOUTME: Expandable inline view of a subagent's conversation.
     ABOUTME: Lazily loads and renders subagent messages within a parent ToolBlock. -->
<script lang="ts">
  import { errorTelemetry } from "../../utils/error-telemetry.js";
  import type { Session } from "../../api/types.js";
import type { DbMessage as Message } from "../../api/generated/index.js";
  import { SessionsService } from "../../api/generated/index";
  import {
    isAbortError,
  } from "../../api/runtime.js";
  import { formatFullCount, formatTokenUsage } from "../../utils/format.js";
  import { sessionDisplayId } from "../../utils/sessionDisplayId.js";
  import { computeMainModel } from "../../utils/model.js";
  import { modelAliases } from "../../stores/modelAliases.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { router } from "../../stores/router.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { isHookSuccessMessage } from "../../utils/messages.js";
  import SystemBoundaryCard from "../system/SystemBoundaryCard.svelte";
  import { fileReferences } from "../../stores/file-references.svelte.js";
  import MessageContent from "./MessageContent.svelte";
  import {
    ChevronRightIcon,
    ExternalLinkIcon,
  } from "../../icons.js";
  import { m } from "../../i18n/index.js";
  import { LatestRead } from "../../utils/latest-read.js";
  import { onDestroy, untrack } from "svelte";

  interface Props {
    sessionId: string;
  }

  // One page of the messages API, which is all this inline view loads.
  const MESSAGE_LIMIT = 1000;

  let { sessionId }: Props = $props();
  let expanded = $state(false);
  let messages = $state<Message[] | null>(null);
  let sessionMeta = $state<Session | null>(null);
  let loading = $state(false);
  let error = $state<string | null>(null);
  const nestedRead = new LatestRead();

  $effect(() => {
    void sessionId;
    nestedRead.cancel();
    expanded = false;
    messages = null;
    sessionMeta = null;
    loading = false;
    error = null;
  });

  onDestroy(() => nestedRead.cancel());

  let subagentSession = $derived(sessions.childSessions.get(sessionId) ?? null);
  let tokenSourceSession = $derived(sessionMeta ?? subagentSession);

  // A direct child refetches only when its own revision changes. A subagent
  // launched by another subagent is not in the list, so any reload refetches it.
  // A changed row is newer than the fetched details, so they go, even if the
  // refetch is collapsed away before it replies.
  let childRevision = $derived(
    subagentSession?.transcript_revision ?? sessions.childSessions,
  );
  $effect(() => {
    void childRevision;
    untrack(() => {
      if (subagentSession) sessionMeta = null;
      if (expanded) void load();
    });
  });

  function toggleExpand() {
    expanded = !expanded;
    if (!expanded) {
      nestedRead.cancel();
      loading = false;
      return;
    }
    void load();
  }

  async function load() {
    const signal = nestedRead.begin();
    // Rows already on screen stay until the new ones arrive.
    loading = !messages;
    error = null;
    try {
      const resp = await SessionsService.getApiV1SessionsByIdMessages(
        { id: sessionId },
        { limit: MESSAGE_LIMIT },
        { signal },
      );
      if (!nestedRead.isCurrent(signal)) return;
      // A growing transcript can cross the limit while the page loads.
      const meta = await SessionsService.getApiV1SessionsById({ id: sessionId }, { signal }).catch((e) => {
        if (isAbortError(e)) throw e;
        return null;
      });
      if (!nestedRead.isCurrent(signal)) return;
      messages = resp.messages;
      sessionMeta = meta;
    } catch (e) {
      if (isAbortError(e) || !nestedRead.isCurrent(signal)) return;
      error = e instanceof Error
        ? e.message
        : m.subagent_inline_failed_to_load();
    } finally {
      if (nestedRead.finish(signal)) loading = false;
    }
  }

  async function openAsSession(e: MouseEvent) {
    e.preventDefault();
    e.stopPropagation();
    router.navigateToSession(sessionId);
  }

  let agentLabel = $derived(tokenSourceSession?.agent ?? null);
  let messageCountLabel = $derived(
    tokenSourceSession
      ? m.subagent_inline_message_count({
          count: tokenSourceSession.message_count,
          countLabel: formatFullCount(tokenSourceSession.message_count),
        })
      : null,
  );
  // Some agents' stored counts run above the rows of a complete list, so only a
  // full page is reported as cut off.
  let cutOffLabel = $derived(
    messages && messages.length >= MESSAGE_LIMIT
      ? firstMessagesLabel(messages.length, tokenSourceSession?.message_count)
      : null,
  );
  // A nested subagent whose details request failed has no total.
  function firstMessagesLabel(loaded: number, total: number | undefined) {
    const shown = formatFullCount(loaded);
    if (total === undefined) return m.subagent_inline_first_messages_no_total({ shown });
    return total > loaded
      ? m.subagent_inline_first_messages({ shown, total: formatFullCount(total) })
      : null;
  }
  let subagentModel = $derived(
    messages && tokenSourceSession &&
    messages.length >= tokenSourceSession.message_count
      ? computeMainModel(messages, modelAliases.map)
      : "",
  );
  let subagentHasContextTokens = $derived(
    tokenSourceSession
      ? (tokenSourceSession.has_peak_context_tokens ??
        tokenSourceSession.peak_context_tokens > 0)
      : false,
  );
  let subagentHasOutputTokens = $derived(
    tokenSourceSession
      ? (tokenSourceSession.has_total_output_tokens ??
        tokenSourceSession.total_output_tokens > 0)
      : false,
  );
  let subagentTokenSummary = $derived(
    tokenSourceSession
      ? formatTokenUsage(
          tokenSourceSession.peak_context_tokens,
          subagentHasContextTokens,
          tokenSourceSession.total_output_tokens,
          subagentHasOutputTokens,
        )
      : null,
  );
</script>

<div class="subagent-inline">
  <div class="subagent-header">
    <button class="subagent-toggle" onclick={toggleExpand}>
      <span class="toggle-chevron" class:open={expanded}>
        <ChevronRightIcon size="12" aria-hidden="true" />
      </span>
      <span class="toggle-label">{m.subagent_inline_label()}</span>
      {#if agentLabel}
        <span class="toggle-meta">{agentLabel}</span>
      {/if}
      {#if messageCountLabel}
        <span class="toggle-meta">{messageCountLabel}</span>
      {/if}
      <span class="toggle-session-id">{sessionDisplayId(sessionId).slice(0, 12)}</span>
      {#if subagentTokenSummary}
        <span class="toggle-tokens">({subagentTokenSummary})</span>
      {/if}
      {#if subagentSession}
        {#if subagentModel}
          <span class="toggle-model" title={subagentModel}>{subagentModel}</span>
        {/if}
      {/if}
    </button>
    <a
      href={router.buildSessionHref(sessionId)}
      class="open-session-link"
      onclick={openAsSession}
      title={m.subagent_inline_open_as_full_session()}
    >
      {m.subagent_inline_open_session()}
      <ExternalLinkIcon size="10" strokeWidth="2.2" aria-hidden="true" />
    </a>
  </div>

  {#if expanded}
    <div class="subagent-messages">
      {#if fileReferences.enabled}
        <div class="subagent-status">{m.docbank_subagent_open_session()}</div>
      {/if}
      {#if cutOffLabel}
        <div class="subagent-status subagent-cut-off">{cutOffLabel}</div>
      {/if}
      {#if loading}
        <div class="subagent-status">{m.subagent_inline_loading()}</div>
      {:else}
        {#if error}
          <div class="subagent-status subagent-error" {@attach errorTelemetry("session")}>{error}</div>
        {/if}
        {#if messages && messages.length > 0}
          {#each messages as message}
            {#if isHookSuccessMessage(message)}
              {#if ui.isBlockVisible("hook")}
                <SystemBoundaryCard
                  subtype={message.source_subtype!}
                  content={message.content}
                  timestamp={message.timestamp}
                />
              {/if}
            {:else}
              <MessageContent
                {message}
                session={tokenSourceSession}
                isSubagentContext={true}
              />
            {/if}
          {/each}
        {:else if messages && !error}
          <div class="subagent-status">{m.subagent_inline_no_messages()}</div>
        {/if}
      {/if}
    </div>
  {/if}
</div>

<style>
  .subagent-inline {
    border-top: 1px solid var(--border-muted);
    margin-top: 2px;
  }

  .subagent-header {
    display: flex;
    align-items: flex-start;
  }

  .subagent-toggle {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 6px;
    /* Wrapped lines start under the label; the chevron hangs to its left. */
    padding: 6px 10px 6px 28px;
    flex: 1;
    min-width: 0;
    text-align: left;
    font-size: 11px;
    color: var(--accent-green);
    border-radius: 0 0 0 var(--radius-sm);
    transition: background 0.1s;
  }

  .subagent-toggle:hover {
    background: var(--bg-surface-hover);
  }

  .toggle-chevron {
    display: inline-flex;
    align-items: center;
    transition: transform 0.15s;
    flex-shrink: 0;
    margin-left: -18px;
  }

  .toggle-chevron.open {
    transform: rotate(90deg);
  }

  .toggle-label {
    font-weight: 600;
    white-space: nowrap;
  }

  .toggle-meta {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--text-muted);
    background: var(--bg-inset);
    padding: 1px 5px;
    border-radius: var(--radius-sm);
    white-space: nowrap;
  }

  .toggle-session-id {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--text-muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    min-width: 0;
  }

  .open-session-link {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 10px;
    color: var(--text-secondary);
    /* Centers on the toggle's first line when its details wrap. */
    padding: 7px 10px;
    white-space: nowrap;
    flex-shrink: 0;
    text-decoration: none;
    transition: color 0.1s, background 0.1s;
  }

  .open-session-link:hover {
    color: var(--accent-green);
    background: var(--bg-surface-hover);
  }

  .toggle-tokens {
    font-size: 10px;
    font-variant-numeric: tabular-nums;
    color: color-mix(in srgb, var(--accent-green) 60%, var(--text-muted));
    white-space: nowrap;
    flex-shrink: 0;
  }

  .toggle-model {
    font-size: 10px;
    color: var(--text-muted);
    white-space: nowrap;
    flex-shrink: 0;
  }

  .subagent-messages {
    border-left: 3px solid var(--accent-green);
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    margin: 0 0 4px 10px;
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 4px 0;
  }

  /* Inner messages already get their role identity from the avatar
     and name; the green rail of .subagent-messages already groups
     them. The per-message left rail is redundant and reads as
     toothy in this context. */
  .subagent-messages :global(.message) {
    border-left: none;
    border-radius: var(--radius-md);
  }

  .subagent-status {
    padding: 8px 14px;
    font-size: 12px;
    color: var(--text-muted);
  }

  /* These share the left edge of the message rows shown under them. */
  .subagent-cut-off,
  .subagent-error {
    padding-inline: 16px;
  }

  /* Sits between the header and the first message, not in a panel of its own. */
  .subagent-cut-off {
    padding-block: 0;
  }

  .subagent-error {
    color: var(--accent-red);
  }
</style>
