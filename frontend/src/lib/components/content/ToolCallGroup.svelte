<script lang="ts">
  import type { DbMessage as Message } from "../../api/generated/index.js";
  import type {
    DbCallTiming as CallTiming,
    DbTurnTiming as TurnTiming,
  } from "../../api/generated/index.js";
  import { formatTimestamp } from "../../utils/format.js";
  import { formatDuration } from "../../utils/duration.js";
  import { copyToClipboard } from "../../utils/clipboard.js";
  import { formatMessageForCopy } from "../../utils/copy-message.js";
  import { parseMessageContent, enrichSegments } from "../../utils/content-parser.js";
  import {
    messageToolCount,
    TOOL_GROUP_PAGE_CALLS,
    visibleToolGroupMessages,
  } from "../../utils/toolGroupVisibility.js";
  import { liveTick } from "../../stores/liveTick.svelte.js";
  import { sessionTiming } from "../../stores/sessionTiming.svelte.js";
  import ToolBlock from "./ToolBlock.svelte";
  import MessageLinkButton from "./MessageLinkButton.svelte";
  import ThinkingBlock from "./ThinkingBlock.svelte";
  import { collectSearchBlocks } from "../../search/block-text.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { inSessionSearch } from "../../stores/inSessionSearch.svelte.js";
  import ParallelGroup from "./ParallelGroup.svelte";
  import { CopyButton } from "@kenn-io/kit-ui";
  import { displayToolName } from "../../utils/toolDisplay.js";
  import { WrenchIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";

  interface Props {
    messages: Message[];
    timestamp: string;
    searchable?: boolean;
    sortNewestFirst?: boolean;
    divider?: { ordinal: number; label: string };
    /** Calls shown before the "show more" footer. The list owns it so a
     *  group scrolled out of the virtual window keeps its expansion. */
    shownCalls?: number;
    /** The list follows the latest message and this group holds it. */
    revealLatest?: boolean;
  }

  let {
    messages,
    timestamp,
    searchable = false,
    sortNewestFirst = false,
    divider,
    shownCalls = $bindable(TOOL_GROUP_PAGE_CALLS),
    revealLatest = false,
  }: Props = $props();
  let copied = $state(false);

  let totalCalls = $derived(messages.reduce((n, message) => n + messageToolCount(message), 0));
  let label = $derived(m.tool_call_group_call_count({ count: totalCalls }));
  let displayMessages = $derived(sortNewestFirst ? [...messages].reverse() : messages);
  // Find needs every call rendered to reveal a match, and a jump or keyboard
  // step to a hidden message shows the group down to that message.
  let visibleMessages = $derived.by(() => {
    if (inSessionSearch.isActive) return displayMessages;
    const visible = visibleToolGroupMessages(displayMessages, shownCalls);
    const selected = ui.selectedOrdinal;
    const selectedIndex =
      selected === null ? -1 : displayMessages.findIndex((message) => message.ordinal === selected);
    return selectedIndex >= visible.length ? displayMessages.slice(0, selectedIndex + 1) : visible;
  });
  let visibleCalls = $derived(
    visibleMessages.reduce((n, message) => n + messageToolCount(message), 0),
  );
  let hiddenCalls = $derived(totalCalls - visibleCalls);
  let nextPageCalls = $derived(Math.min(TOOL_GROUP_PAGE_CALLS, hiddenCalls));
  let firstPage = $derived(visibleToolGroupMessages(displayMessages, TOOL_GROUP_PAGE_CALLS));
  let canShowFewer = $derived(
    !inSessionSearch.isActive && visibleMessages.length > firstPage.length,
  );

  // While the list follows the latest message, new calls must stay in view.
  // The group opens for good rather than only while following, so it does
  // not shrink under the reader when they scroll up and following stops.
  $effect(() => {
    if (revealLatest && shownCalls < totalCalls) shownCalls = totalCalls;
  });

  function showFewer() {
    // Following would open the group again at once, so collapsing it stops
    // following, as a pointer press on the list already does.
    if (revealLatest) ui.setFollowLatest(false);
    shownCalls = TOOL_GROUP_PAGE_CALLS;
    // A selected call past the first page holds the group open; collapsing
    // drops that selection so the group can close.
    const selected = displayMessages.findIndex((message) => message.ordinal === ui.selectedOrdinal);
    if (selected >= firstPage.length) ui.selectedOrdinal = null;
  }

  function soloDurationLabel(
    ct: CallTiming | undefined,
    turn: TurnTiming | undefined,
    msg: Message,
  ): string | undefined {
    if (ct?.duration_ms != null) return formatDuration(ct.duration_ms);
    if (sessionTiming.timing?.running && turn != null && turn.duration_ms == null) {
      const startMs = new Date(turn.started_at ?? msg.timestamp).getTime();
      const elapsed = Number.isNaN(startMs) ? 0 : Math.max(0, liveTick.now - startMs);
      return m.tool_call_group_running_duration({ duration: formatDuration(elapsed) });
    }
    return undefined;
  }

  function isRunningTurn(msg: Message): boolean {
    if (!sessionTiming.timing?.running) return false;
    const turn = sessionTiming.index.turnByMessage.get(msg.id);
    return turn != null && turn.duration_ms == null;
  }

  let copyTimer: ReturnType<typeof setTimeout>;
  async function handleCopy() {
    const combined = messages.map((message) => formatMessageForCopy(message)).join("\n\n");
    const ok = await copyToClipboard(combined);
    if (ok) {
      clearTimeout(copyTimer);
      copied = true;
      copyTimer = setTimeout(() => {
        copied = false;
      }, 1500);
    }
  }
</script>

<div class="tool-group">
  <div class="tool-group-header">
    <span class="tool-icon"><WrenchIcon size="12" strokeWidth="2" aria-hidden="true" /></span>
    <span class="group-label">{label}</span>
    <CopyButton
      revealOnHover
      {copied}
      ariaLabel={m.tool_call_group_copy_tool_calls()}
      copiedAriaLabel={m.tool_call_group_copied_tool_calls()}
      title={m.tool_call_group_copy_tool_calls()}
      copiedTitle={m.tool_call_group_copied()}
      onclick={handleCopy}
    />
    <span class="group-timestamp">{formatTimestamp(timestamp, ui.alwaysShowYear)}</span>
  </div>
  <div class="tool-group-body">
    {#each visibleMessages as message (message.ordinal)}
      {#if divider?.ordinal === message.ordinal}
        <div class="read-progress-divider" role="separator" aria-label={m.read_progress_boundary()}>
          {divider.label}
        </div>
      {/if}
      {@const calls = message.tool_calls ?? []}
      {@const turn = sessionTiming.index.turnByMessage.get(message.id)}
      <div class="group-member" data-message-ordinal={message.ordinal}>
        {#snippet memberLink()}
          <span class="member-link">
            <MessageLinkButton sessionId={message.session_id} ordinal={message.ordinal} />
          </span>
        {/snippet}
        {#if ui.isBlockVisible("thinking")}
          {#each
            collectSearchBlocks(message).filter(
              (block) => block.kind === "thinking",
            ) as block (block.key)
          }
            <ThinkingBlock content={block.text} searchKey={searchable ? block.key : undefined} />
          {/each}
        {/if}
        {#if calls.length === 1}
          {@const soloCall = calls[0]!}
          <ToolBlock
            sessionId={message.session_id}
            ordinal={message.ordinal}
            toolCall={soloCall}
            content=""
            label={displayToolName(soloCall)}
            durationLabel={soloDurationLabel(
              sessionTiming.index.callByToolUseID.get(soloCall.tool_use_id ?? ""),
              turn,
              message,
            )}
            isRunning={isRunningTurn(message)}
            searchScope={searchable ? { ordinal: message.ordinal, callIdx: 0 } : undefined}
            headerActions={memberLink}
          />
        {:else if calls.length >= 2}
          <ParallelGroup
            sessionId={message.session_id}
            ordinal={message.ordinal}
            toolCalls={calls}
            callTimingByID={sessionTiming.index.callByToolUseID}
            isRunning={isRunningTurn(message)}
            searchOrdinal={searchable ? message.ordinal : undefined}
            headerActions={memberLink}
          />
        {:else}
          {#each
            enrichSegments(parseMessageContent(message), message.tool_calls).filter(
              (s) => s.type === "tool",
            ) as seg, segIdx (`${message.id}-${segIdx}`)
          }
            <ToolBlock
              sessionId={message.session_id}
              ordinal={message.ordinal}
              content={seg.content}
              label={seg.label}
              toolCall={seg.toolCall}
              searchScope={
                searchable ? { ordinal: message.ordinal, callIdx: `seg${segIdx}` } : undefined
              }
              headerActions={segIdx === 0 ? memberLink : undefined}
            />
          {/each}
        {/if}
      </div>
    {/each}
  </div>
  {#if hiddenCalls > 0 || canShowFewer}
    <!-- Paging only changes what this group shows, so it does not reach the
         row's click handler and move the message selection. -->
    <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
    <div class="group-more" onclick={(event) => event.stopPropagation()}>
      {#if hiddenCalls > 0}
        <button
          type="button"
          class="group-more-btn"
          onclick={() => {
            shownCalls = visibleCalls + TOOL_GROUP_PAGE_CALLS;
          }}
        >
          {m.tool_call_group_show_more({ count: nextPageCalls })}
        </button>
        <button
          type="button"
          class="group-more-btn"
          onclick={() => {
            shownCalls = totalCalls;
          }}
        >
          {m.tool_call_group_show_all({ count: totalCalls })}
        </button>
      {/if}
      {#if canShowFewer}
        <button type="button" class="group-more-btn" onclick={showFewer}>
          {m.tool_call_group_show_fewer()}
        </button>
      {/if}
    </div>
  {/if}
</div>

<style>
  .tool-group {
    border-left: var(--role-tool-bar-width) var(--role-tool-bar-style) var(--role-tool-accent);
    background: var(--tool-bg);
    border-radius: 0 var(--radius-md) var(--radius-md) 0;
    /* Same inline padding as a message card, so the header icon, tool rows,
       and timestamp line up with the role header and prose above. Layouts
       with other card padding override it in MessageList. */
    padding: 6px 16px;
  }
  :global(:root:not(.dark)) .tool-icon {
    color: color-mix(in srgb, var(--role-tool-accent) 65%, var(--text-primary));
  }
  .tool-group-header {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 2px;
  }
  .tool-icon {
    display: flex;
    align-items: center;
    flex-shrink: 0;
    color: var(--role-tool-ink);
  }
  .group-label {
    font-size: 12px;
    font-weight: 600;
    color: var(--text-secondary);
  }
  .group-timestamp {
    font-size: 12px;
    color: var(--text-muted);
    margin-left: auto;
    font-variant-numeric: tabular-nums;
  }
  /* Each copy button shows only while its own row or member is hovered, so
     a long group does not light up a column of icons at once. */
  .tool-group:hover > .tool-group-header :global(.kit-copy-btn),
  .group-member:hover .member-link :global(.message-link-btn) {
    opacity: 1;
  }
  /* Consecutive tool rows touch and use the tighter row padding from
     ToolBlock, so a run of calls reads as one unit beside the prose. */
  .tool-group-body {
    display: flex;
    flex-direction: column;
    gap: 0;
    --tool-row-pad-block: 3px;
    --tool-row-copy-trim: -1px;
  }
  /* The link sits in the first row's action column, beside the input copy
     button, and takes the same trim so it does not set the row height. */
  .member-link {
    display: flex;
    flex: 0 0 auto;
    margin-block: var(--tool-row-copy-trim, 0);
    margin-right: 4px;
  }
  .group-more {
    display: flex;
    gap: 16px;
    padding: 4px 10px 2px;
  }
  .group-more-btn {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--accent-blue);
    border-radius: var(--radius-sm);
    transition: color 0.1s;
  }
  .group-more-btn:hover {
    color: var(--text-primary);
    text-decoration: underline;
  }
  .read-progress-divider {
    display: flex;
    align-items: center;
    gap: 8px;
    margin: 4px 0 6px;
    color: var(--accent-blue);
    font-size: 11px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.06em;
  }
  .read-progress-divider::before,
  .read-progress-divider::after {
    content: "";
    height: 1px;
    flex: 1;
    background: color-mix(in srgb, var(--accent-blue) 35%, transparent);
  }
  .tool-group-body :global(.tool-block) {
    margin: 0;
    border-left: none;
    border-radius: 0;
  }
</style>
