<script lang="ts">
  import type { Session } from "../../api/types.js";
  import type { DbMessage as Message } from "../../api/generated/index.js";
  import type {
    DbCallTiming as CallTiming,
    DbTurnTiming as TurnTiming,
  } from "../../api/generated/index.js";
  import {
    parseMessageContent,
    parseSkillInvocation,
    parseTypedPrompt,
    enrichSegments,
    type PromptSegment,
  } from "../../utils/content-parser.js";
  import {
    isSkillInvocationMessage,
    isTypedPrompt,
    splitUserImageLines,
  } from "../../utils/messages.js";
  import { formatTimestamp, formatTokenUsage } from "../../utils/format.js";
  import { formatDuration } from "../../utils/duration.js";
  import { copyToClipboard } from "../../utils/clipboard.js";
  import { formatMessageForCopy } from "../../utils/copy-message.js";
  import { sessionAncestryMatches } from "../../utils/session-ancestry.js";
  import { messages as messagesStore } from "../../stores/messages.svelte.js";
  import { modelAliases } from "../../stores/modelAliases.svelte.js";
  import { sessionTiming } from "../../stores/sessionTiming.svelte.js";
  import { liveTick } from "../../stores/liveTick.svelte.js";
  import { generatedErrorMessage, isRemoteConnection } from "../../api/runtime.js";
  import {
    SessionsService,
    type ResumeRequest,
    type ResumeResponse,
  } from "../../api/generated/index";
  import ThinkingBlock from "./ThinkingBlock.svelte";
  import MessageLinkButton from "./MessageLinkButton.svelte";
  import DocbankMatches from "./DocbankMatches.svelte";
  import ToolBlock from "./ToolBlock.svelte";
  import PromptImages from "./PromptImages.svelte";
  import PromptModeControl from "./PromptModeControl.svelte";
  import type { OutputMode } from "./output-mode-options.js";
  import ParallelGroup from "./ParallelGroup.svelte";
  import CodeBlock from "./CodeBlock.svelte";
  import MermaidBlock from "./MermaidBlock.svelte";
  import SkillBlock from "./SkillBlock.svelte";
  import XmlFoldBlock from "./XmlFoldBlock.svelte";
  import { Button, CopyButton } from "@kenn-io/kit-ui";
  import { ui, type BlockType } from "../../stores/ui.svelte.js";
  import { pins } from "../../stores/pins.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { inSessionSearch } from "../../stores/inSessionSearch.svelte.js";
  import { blockKey } from "../../search/block-text.js";
  import { searchBlock } from "../../search/session-block.svelte.js";
  import { highlightCodeFences } from "../../utils/highlight-fences.js";
  import { loadAssetImages, renderMarkdown } from "../../utils/markdown.js";
  import { displayToolName } from "../../utils/toolDisplay.js";
  import { ChevronDownIcon, ChevronRightIcon, CirclePlayIcon, PinIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";

  interface Props {
    message: Message;
    /** Skill expansion that preceded this user message, shown as a disclosure. */
    skillMessage?: Message;
    session?: Session | null;
    isSubagentContext?: boolean;
    searchOrdinal?: number;
    compact?: boolean;
    allowMutations?: boolean;
    revealed?: boolean;
  }
  let {
    message,
    skillMessage,
    session,
    isSubagentContext = false,
    searchOrdinal,
    compact = false,
    allowMutations = true,
    revealed = false,
  }: Props = $props();
  /** A skill row holds one opaque body, so read it from the outer envelope. */
  function skillSegments(msg: Message) {
    if (!isSkillInvocationMessage(msg)) return null;
    const segment = parseSkillInvocation(msg.content);
    return segment ? [segment] : null;
  }
  let { groups: promptImages, text: promptText } = $derived(
    message.role === "user"
      ? splitUserImageLines(message.content)
      : { groups: [], text: message.content },
  );
  let copied = $state(false);
  // Markdown changes what someone typed (`__init__.py`, indentation, `#`), so
  // a prompt opens raw. Find indexes the typed text, so it shows that without
  // dropping the pick.
  let promptMode: OutputMode = $state("raw");
  let typedSegments = $derived(isTypedPrompt(message) ? parseTypedPrompt(promptText) : null);
  // Embedded subagents have their own ordinal namespace and are never searched here.
  let activeSearchOrdinal = $derived(isSubagentContext ? undefined : searchOrdinal);
  let hasSearchQuery = $derived(activeSearchOrdinal !== undefined && inSessionSearch.isActive);
  let rawPrompt = $derived(typedSegments !== null && (promptMode === "raw" || hasSearchQuery));
  let segments: PromptSegment[] = $derived(
    rawPrompt
      ? typedSegments!
      : enrichSegments(skillSegments(message) ?? parseMessageContent(message), message.tool_calls),
  );
  let attachedSkill = $derived(skillMessage ? parseSkillInvocation(skillMessage.content) : null);
  /** Adjacent folded blocks, keyed by the index of the first, so a run of
   * them reads as consecutive lines instead of spaced-out paragraphs. */
  let foldRuns = $derived.by(() => {
    const runs = new Map<number, typeof segments>();
    let start = -1;
    segments.forEach((segment, index) => {
      if (segment.type !== "xml-fold") {
        start = -1;
        return;
      }
      if (start < 0) {
        start = index;
        runs.set(start, []);
      }
      runs.get(start)?.push(segment);
    });
    return runs;
  });
  let isUser = $derived(message.role === "user");
  // Text the agent program attached to a prompt, such as an @-mentioned file.
  let isToolOutput = $derived(message.role === "tool");
  let mainModel = $derived(
    !isSubagentContext && messagesStore.sessionId === message.session_id
      ? messagesStore.displayMainModel
      : "",
  );
  // Compare and show group names, so two gateway keys for one model do not
  // mark each other's messages as from another model.
  let offMainModel = $derived.by((): string => {
    if (isUser || !message.model || !mainModel) return "";
    const model = modelAliases.name(message.model);
    return model !== mainModel ? model : "";
  });
  let hasContextTokens = $derived(message.has_context_tokens ?? message.context_tokens > 0);
  let hasOutputTokens = $derived(message.has_output_tokens ?? message.output_tokens > 0);
  let tokenSummary = $derived(
    formatTokenUsage(
      message.context_tokens,
      hasContextTokens,
      message.output_tokens,
      hasOutputTokens,
    ),
  );
  let owningSession = $derived(
    session !== undefined
      ? session
      : (sessions.sessions.find((s) => s.id === message.session_id) ?? sessions.activeSession),
  );

  const INLINE_TEAMMATE_MESSAGE_RE =
    /<teammate-message\b[^>]*\bteammate_id\s*=\s*(?:"[^"]+"|'[^']+'|[^\s>]+)[^>]*>[\s\S]*?<\/teammate-message\s*>/;
  let hasInlineTeammateMessage = $derived(
    isUser &&
      !isSubagentContext &&
      segments.some(
        (segment) => segment.type === "text" && INLINE_TEAMMATE_MESSAGE_RE.test(segment.content),
      ),
  );
  let sessionKind = $derived.by((): "teammate" | "subagent" | "user" => {
    const s = owningSession;
    if (!s) return "user";
    const all = sessions.sessions;
    if (sessionAncestryMatches(s, all, (ancestor) => ancestor.relationship_type === "subagent"))
      return "subagent";
    if (
      sessionAncestryMatches(s, all, (ancestor) =>
        (sessions.view(ancestor).first_message ?? "").includes("<teammate-message"),
      )
    )
      return "teammate";
    return "user";
  });
  // A skill expansion is stored on role "user" but nobody typed it, so it
  // drops the user label, icon, and colors.
  let isSkillInvocation = $derived(isSkillInvocationMessage(message));
  let roleLabel = $derived.by(() => {
    if (isToolOutput) return m.message_content_role_tool();
    if (!isUser) return m.message_content_role_assistant();
    if (isSubagentContext || sessionKind === "subagent") return m.message_content_role_agent();
    if (sessionKind === "teammate" || hasInlineTeammateMessage)
      return m.message_content_role_teammate();
    return m.message_content_role_user();
  });
  let roleIcon = $derived.by(() => {
    if (isSkillInvocation) return "S";
    if (isToolOutput) return "T";
    if (!isUser) return "A";
    if (isSubagentContext || sessionKind === "subagent") return "S";
    if (sessionKind === "teammate" || hasInlineTeammateMessage) return "T";
    return "U";
  });
  /** Code fences expanded from their filtered placeholder, keyed by segment index. */
  let expandedCodeBlocks = $state(new Set<number>());

  function toggleCodeBlock(segmentIndex: number) {
    const next = new Set(expandedCodeBlocks);
    if (next.has(segmentIndex)) {
      next.delete(segmentIndex);
    } else {
      next.add(segmentIndex);
    }
    expandedCodeBlocks = next;
  }

  function codeFenceToggleLabel(language: string, expanded: boolean): string {
    if (expanded) {
      return language
        ? m.message_content_code_expanded_with_language({ language })
        : m.message_content_code_expanded();
    }
    return language
      ? m.message_content_code_collapsed_with_language({ language })
      : m.message_content_code_collapsed();
  }

  function blockVisible(type: BlockType): boolean {
    return revealed || ui.isBlockVisible(type);
  }
  let showText = $derived(
    blockVisible(
      isSkillInvocation ? "system" : isUser ? "user" : isToolOutput ? "tool" : "assistant",
    ),
  );
  let accentColor = $derived(
    isSkillInvocation
      ? "var(--accent-teal)"
      : isUser
        ? "var(--role-user-accent)"
        : "var(--role-assistant-accent)",
  );
  let accentForeground = $derived(
    isSkillInvocation
      ? "var(--accent-teal-foreground)"
      : isUser
        ? "var(--role-user-accent-foreground)"
        : "var(--role-assistant-accent-foreground)",
  );
  let roleInk = $derived(
    isSkillInvocation
      ? "var(--accent-teal-ink)"
      : isUser
        ? "var(--role-user-ink)"
        : "var(--role-assistant-ink)",
  );
  let roleBg = $derived(isUser && !isSkillInvocation ? "var(--user-bg)" : "var(--assistant-bg)");
  // Every layout draws the role rail at full strength, so the user/assistant
  // distinction reads the same in Default, Compact, Stream, and Skim.
  let railColor = $derived(
    isSkillInvocation
      ? "var(--accent-teal)"
      : isUser
        ? "var(--role-user-accent)"
        : "var(--role-assistant-accent)",
  );
  let pinned = $derived(pins.isPinned(message.id));
  let pinFeedback = $state("");
  let pinFailed = $state(false);
  let forkFeedback = $state("");
  function soloDurationLabel(
    ct: CallTiming | undefined,
    turn: TurnTiming | undefined,
    msg: Message,
  ): string | undefined {
    if (ct?.duration_ms != null) return formatDuration(ct.duration_ms);
    if (sessionTiming.timing?.running && turn != null && turn.duration_ms == null) {
      const startMs = new Date(turn.started_at ?? msg.timestamp).getTime();
      const elapsed = Number.isNaN(startMs) ? 0 : Math.max(0, liveTick.now - startMs);
      return m.message_content_running_duration({ duration: formatDuration(elapsed) });
    }
    return undefined;
  }
  function isRunningTurn(msg: Message): boolean {
    if (!sessionTiming.timing?.running) return false;
    const turn = sessionTiming.index.turnByMessage.get(msg.id);
    return turn != null && turn.duration_ms == null;
  }
  let turnSummary = $derived.by(() => {
    if (isUser || !message.has_tool_use) return null;
    const calls = message.tool_calls?.length ?? 0;
    const turn = sessionTiming.index.turnByMessage.get(message.id);
    if (turn?.duration_ms != null) {
      return {
        text: m.message_content_turn_summary({
          duration: formatDuration(turn.duration_ms),
          count: calls,
        }),
        slow: false,
        running: false,
      };
    }
    if (sessionTiming.timing?.running && turn != null) {
      const startMs = new Date(turn.started_at ?? message.timestamp).getTime();
      const elapsed = Number.isNaN(startMs) ? 0 : Math.max(0, liveTick.now - startMs);
      return {
        text: m.message_content_running_turn_summary({
          duration: formatDuration(elapsed),
          count: calls,
        }),
        slow: false,
        running: true,
      };
    }
    return null;
  });
  let copyTimer: ReturnType<typeof setTimeout>;
  let pinTimer: ReturnType<typeof setTimeout>;
  let forkTimer: ReturnType<typeof setTimeout>;
  async function handleCopy() {
    const ok = await copyToClipboard(formatMessageForCopy(message));
    if (ok) {
      clearTimeout(copyTimer);
      copied = true;
      copyTimer = setTimeout(() => {
        copied = false;
      }, 1500);
    }
  }
  async function handleTogglePin() {
    clearTimeout(pinTimer);
    pinFeedback = "";
    pinFailed = false;
    const wasPinned = pinned;
    try {
      if (!(await pins.togglePin(message.session_id, message.id, message.ordinal))) return;
      clearTimeout(pinTimer);
      pinFeedback = wasPinned ? m.message_content_unpinned() : m.message_content_pinned();
      pinTimer = setTimeout(() => {
        pinFeedback = "";
      }, 1500);
    } catch (error) {
      pinFailed = true;
      pinFeedback = generatedErrorMessage(error);
    }
  }
  let canForkFromMessage = $derived(
    allowMutations &&
      sync.hostSessionActionsAvailable &&
      owningSession?.agent === "claude" &&
      !(owningSession?.id ?? "").includes("~") &&
      !(sync.readOnly && isRemoteConnection()),
  );
  async function handleForkFromHere() {
    if (!canForkFromMessage) return;
    clearTimeout(forkTimer);
    try {
      const resp = (await SessionsService.postApiV1SessionsByIdResume({ id: message.session_id }, {
        ...(sync.readOnly && !isRemoteConnection() ? { command_only: true } : {}),
        from_ordinal: message.ordinal,
        fork_session: true,
      } satisfies ResumeRequest)) as ResumeResponse;
      if (resp.launched) {
        forkFeedback = m.session_breadcrumb_resumed_in({ target: resp.terminal ?? "terminal" });
        forkTimer = setTimeout(() => {
          forkFeedback = "";
        }, 2000);
        return;
      }
      if (resp.command) {
        const ok = await copyToClipboard(resp.command);
        forkFeedback = ok ? m.session_breadcrumb_command_copied() : m.session_breadcrumb_failed();
        forkTimer = setTimeout(() => {
          forkFeedback = "";
        }, 2000);
        return;
      }
    } catch {
      /* Show the existing failure feedback below. */
    }
    forkFeedback = m.session_breadcrumb_failed();
    forkTimer = setTimeout(() => {
      forkFeedback = "";
    }, 2000);
  }
</script>

<div
  class="message"
  class:is-user={isUser && !isSkillInvocation}
  class:compact
  style:border-left-color={railColor}
  style:background={roleBg}
>
  <div class="message-header">
    <span class="role-icon" style:background={accentColor} style:color={accentForeground}>
      {roleIcon}
    </span>
    {#if !isSkillInvocation}<span class="role-label" style:color={roleInk}>{roleLabel}</span>{/if}
    <CopyButton
      revealOnHover
      {copied}
      ariaLabel={m.message_content_copy_message()}
      copiedAriaLabel={m.message_content_copied_message()}
      title={m.message_content_copy_message()}
      copiedTitle={m.message_content_copied()}
      onclick={handleCopy}
    />
    {#if allowMutations}
      <button
        type="button"
        class="pin-btn"
        class:pinned
        title={pinned ? m.message_content_unpin_message() : m.message_content_pin_message()}
        onclick={handleTogglePin}
      >
        <PinIcon size="14" strokeWidth="1.8" aria-hidden="true" />
      </button>
    {/if}
    <MessageLinkButton sessionId={message.session_id} ordinal={message.ordinal} />
    {#if canForkFromMessage}
      <button
        type="button"
        class="pin-btn fork-btn"
        title={m.session_breadcrumb_resume_session()}
        aria-label={m.session_breadcrumb_resume_session()}
        onclick={handleForkFromHere}
      >
        <CirclePlayIcon size="14" strokeWidth="1.8" aria-hidden="true" />
      </button>
    {/if}
    {#if typedSegments && showText && !hasSearchQuery}
      <PromptModeControl value={promptMode} onchange={(next) => (promptMode = next)} />
    {/if}
    {#if pinFeedback}
      <span class="pin-feedback" role={pinFailed ? "alert" : undefined}>{pinFeedback}</span>
    {/if}
    {#if forkFeedback}<span class="fork-feedback">{forkFeedback}</span>{/if}
    <div class="header-meta">
      {#if tokenSummary}<span class="message-tokens">{tokenSummary}</span>{/if}
      {#if turnSummary}
        <span
          class="turn-summary"
          class:slow={turnSummary.slow}
          class:running={turnSummary.running}
        >
          {turnSummary.text}
        </span>
      {/if}
      <span class="timestamp">{formatTimestamp(message.timestamp, ui.alwaysShowYear)}</span>
      {#if offMainModel}<span class="message-model" title={offMainModel}>{offMainModel}</span>{/if}
    </div>
  </div>
  <div class="message-body">
    {#if attachedSkill && blockVisible("system")}
      <div class="markdown attached-skill">
        <SkillBlock content={attachedSkill.content} name={attachedSkill.label} />
      </div>
    {/if}
    <!-- Raw keeps leading pictures where they were attached; Formatted shows them after the text. -->
    {#if showText && rawPrompt}<PromptImages groups={promptImages} />{/if}
    {#each segments as segment, segmentIndex}
      {@const searchKey =
        activeSearchOrdinal === undefined ||
        segment.type === "tool" ||
        segment.type === "xml-fold" ||
        segment.type === "images"
          ? undefined
          : blockKey(activeSearchOrdinal, segment.type, segmentIndex)}
      {#if segment.type === "thinking"}
        {#if blockVisible("thinking")}
          <ThinkingBlock content={segment.content} {searchKey} />
        {/if}
      {:else if segment.type === "tool"}
        <!-- Structured and legacy tool calls are rendered after prose. -->
      {:else if segment.type === "images"}
        {#if showText}<PromptImages groups={segment.groups} />{/if}
      {:else if segment.type === "xml-fold"}
        {@const run = foldRuns.get(segmentIndex)}
        {#if run && blockVisible("system") && showText}
          <div class="xml-fold-run">
            {#each run as fold, foldIndex (foldIndex)}
              <XmlFoldBlock tag={fold.label ?? ""} content={fold.content} />
            {/each}
          </div>
        {/if}
      {:else if segment.type === "code"}
        {@const codeLabel = segment.label?.trim().toLowerCase()}
        {@const language = segment.label?.trim() ?? ""}
        {#if blockVisible("code")}
          {#if codeLabel === "mermaid" && !hasSearchQuery && !rawPrompt}
            <MermaidBlock content={segment.content} />
          {:else}
            <CodeBlock content={segment.content} language={segment.label} {searchKey} />
          {/if}
        {:else}
          {@const expanded = expandedCodeBlocks.has(segmentIndex)}
          {@const toggleLabel = codeFenceToggleLabel(language, expanded)}
          <div class="code-fence-block">
            <Button
              class="code-fence-toggle"
              size="sm"
              surface="soft"
              ariaExpanded={expanded}
              label={toggleLabel}
              title={toggleLabel}
              onclick={() => toggleCodeBlock(segmentIndex)}
            >
              {#snippet trailing()}
                {#if expanded}
                  <ChevronDownIcon size="14" strokeWidth="2" aria-hidden="true" />
                {:else}
                  <ChevronRightIcon size="14" strokeWidth="2" aria-hidden="true" />
                {/if}
              {/snippet}
            </Button>
            {#if expanded}
              {#if codeLabel === "mermaid" && !rawPrompt}
                <MermaidBlock content={segment.content} />
              {:else}
                <CodeBlock content={segment.content} language={segment.label} />
              {/if}
            {/if}
          </div>
        {/if}
      {:else if segment.type === "skill"}
        {#if showText}
          <!-- The .markdown rules below are scoped to this component, so wrap
               SkillBlock to give its rendered body the same prose styles. -->
          <div class="markdown">
            <SkillBlock content={segment.content} name={segment.label} {searchKey} />
          </div>
        {/if}
      {:else}
        {#if showText && rawPrompt}
          <div class="text-content prompt-raw" {@attach searchBlock(searchKey)}>
            {segment.content}
          </div>
        {:else if showText}
          <div
            class="text-content markdown"
            {@attach searchBlock(searchKey)}
            use:highlightCodeFences={{ content: segment.content }}
            use:loadAssetImages={segment.content}
          >
            {@html renderMarkdown(segment.content, {
              renderUnknownXmlBlocksAsPreformatted: ui.renderUnknownXmlBlocksAsPreformatted,
              fileLinksAsText: true,
            })}
          </div>
        {/if}
      {/if}
    {/each}
    {#if showText && !rawPrompt}<PromptImages groups={promptImages} />{/if}
    <DocbankMatches sessionId={message.session_id} ordinal={message.ordinal} />
    {#if blockVisible("tool")}
      {@const turn = sessionTiming.index.turnByMessage.get(message.id)}
      {@const structuredCalls = message.tool_calls ?? []}
      {#if structuredCalls.length === 1}
        {@const soloCall = structuredCalls[0]!}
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
          searchScope={
            activeSearchOrdinal === undefined
              ? undefined
              : { ordinal: activeSearchOrdinal, callIdx: 0 }
          }
        />
      {:else if structuredCalls.length >= 2}
        <ParallelGroup
          sessionId={message.session_id}
          ordinal={message.ordinal}
          toolCalls={structuredCalls}
          callTimingByID={sessionTiming.index.callByToolUseID}
          isRunning={isRunningTurn(message)}
          searchOrdinal={activeSearchOrdinal}
        />
      {:else}
        {#each segments.filter((s) => s.type === "tool") as seg, segIdx (`${message.id}-${segIdx}`)}
          <ToolBlock
            sessionId={message.session_id}
            ordinal={message.ordinal}
            content={seg.content}
            label={seg.label}
            toolCall={seg.toolCall}
            searchScope={
              activeSearchOrdinal === undefined
                ? undefined
                : { ordinal: activeSearchOrdinal, callIdx: `seg${segIdx}` }
            }
          />
        {/each}
      {/if}
    {/if}
  </div>
</div>

<style>
  .message {
    border-left: var(--role-assistant-bar-width) var(--role-assistant-bar-style);
    padding: 10px 16px 12px;
    border-radius: 0 var(--radius-md) var(--radius-md) 0;
  }
  .message.is-user {
    border-left: var(--role-user-bar-width) var(--role-user-bar-style);
  }
  /* One rail per block: the card's role rail already marks this message,
     so a tool row inside it drops its own amber rule and reads as a quiet
     inset. Pattern mode keeps the dashed tool rail, which tells roles
     apart by line shape. */
  :global(:root:not([data-message-role-patterns])) .message :global(.tool-block:not(.in-group)) {
    border-left: none;
  }
  /* A narrow pane can't hold the actions and metadata on one line, so
     both the header and the metadata wrap. */
  .message-header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 8px;
    min-height: 22px;
    margin-bottom: 6px;
  }
  .role-icon {
    width: 18px;
    height: 18px;
    border-radius: 50%;
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 10px;
    font-weight: 700;
    color: white;
    flex-shrink: 0;
    line-height: 1;
  }
  .role-label {
    font-size: 12px;
    font-weight: 600;
    letter-spacing: 0;
  }
  .timestamp {
    font-size: 12px;
    color: var(--text-muted);
    font-variant-numeric: tabular-nums;
  }
  .header-meta {
    margin-left: auto;
    display: flex;
    flex-wrap: wrap;
    justify-content: flex-end;
    align-items: center;
    gap: 4px 16px;
    min-width: 0;
  }
  .message-tokens {
    font-size: 12px;
    font-variant-numeric: tabular-nums;
    color: var(--text-secondary);
  }
  .message-model {
    font-size: 10px;
    color: var(--text-muted);
    padding: 1px 4px;
    border-radius: 3px;
    background: var(--bg-tertiary);
    min-width: 0;
    overflow-wrap: anywhere;
    opacity: 0.8;
  }
  .turn-summary {
    font-size: 12px;
    color: var(--text-secondary);
    font-variant-numeric: tabular-nums;
    /* Plain metadata like the token count beside it: the header's 16px gap
       separates the runs, so no outline makes it look like a button. Only
       slow and running turns get a fill. */
    padding: 0;
    border-radius: var(--radius-sm);
    border: 1px solid transparent;
    background: transparent;
    line-height: 18px;
    white-space: nowrap;
    flex-shrink: 0;
  }
  .turn-summary.slow {
    color: var(--slow-fg);
    background: var(--slow-bg);
    border-color: var(--slow-ring);
    padding: 1px 6px;
  }
  .turn-summary.running {
    color: var(--running-fg);
    background: var(--running-bg);
    border-color: var(--running-ring);
    padding: 1px 6px;
    animation: duration-pulse 1.6s ease-in-out infinite;
  }
  .message:hover :global(.kit-copy-btn),
  .message:hover :global(.message-link-btn) {
    opacity: 1;
  }
  .pin-btn {
    display: flex;
    align-items: center;
    justify-content: center;
    width: 26px;
    height: 26px;
    border: none;
    border-radius: var(--radius-sm, 4px);
    background: transparent;
    color: var(--text-muted);
    cursor: pointer;
    opacity: 0;
    transition:
      opacity 0.15s,
      background 0.15s,
      color 0.15s;
    flex-shrink: 0;
  }
  .message:hover .pin-btn,
  .pin-btn:focus-visible,
  .pin-btn.pinned {
    opacity: 1;
  }
  @media (hover: none) {
    .pin-btn {
      opacity: 1;
    }
  }
  .pin-btn:hover {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }
  .pin-btn.pinned {
    color: var(--accent-blue);
  }
  .pin-btn:active {
    transform: var(--press-transform);
  }
  .message-header :global(.prompt-mode) {
    opacity: 0;
    transition: opacity 0.15s;
  }
  /* On a phone the metadata takes its own lines under the actions, sharing
     their left edge. A user header has only the date, which stays right. */
  @media (max-width: 640px) {
    .message-header {
      margin-bottom: 10px;
    }
    .message:not(.is-user) .header-meta {
      flex-basis: 100%;
      margin-left: 0;
      justify-content: flex-start;
    }
  }
  /* A phone's first row is full, and there the two choices would read as more
     actions, so they take a row of their own. The empty ::after forces the break. */
  @media (max-width: 640px) {
    .message-header:has(:global(.prompt-mode))::after {
      content: "";
      flex-basis: 100%;
      order: 1;
    }
    .message-header :global(.prompt-mode) {
      order: 2;
    }
  }
  .message:hover :global(.prompt-mode),
  .message-header :global(.prompt-mode:focus-within) {
    opacity: 1;
  }
  @media (hover: none) {
    .message-header :global(.prompt-mode) {
      opacity: 1;
    }
  }
  .pin-feedback,
  .fork-feedback {
    font-size: 11px;
    color: var(--text-muted);
    animation: fade-in-out 1.5s ease-in-out;
  }
  .pin-feedback[role="alert"] {
    animation: none;
  }
  @keyframes fade-in-out {
    0% {
      opacity: 0;
    }
    15% {
      opacity: 1;
    }
    75% {
      opacity: 1;
    }
    100% {
      opacity: 0;
    }
  }
  .text-content {
    font-size: 14px;
    line-height: 1.7;
    color: var(--text-primary);
    word-wrap: break-word;
  }
  .prompt-raw {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
  /* Prose fills its card; the transcript column sets the line length. */
  .code-fence-block {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  :global(.code-fence-toggle) {
    align-self: flex-start;
    max-width: 100%;
  }

  .message-body {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .attached-skill {
    margin-bottom: 8px;
  }
  /* The card already pads and separates pasted images, unlike a tool block. */
  .message-body > :global(.tool-images) {
    padding: 0;
    border-top: none;
  }
  .markdown :global(p) {
    margin: 0.5em 0;
  }
  .markdown :global(p:first-child) {
    margin-top: 0;
  }
  .markdown :global(p:last-child) {
    margin-bottom: 0;
  }
  .markdown :global(h1),
  .markdown :global(h2),
  .markdown :global(h3),
  .markdown :global(h4),
  .markdown :global(h5),
  .markdown :global(h6) {
    margin: 0.8em 0 0.4em;
    line-height: 1.3;
    font-weight: 600;
  }
  .markdown :global(h1) {
    font-size: 1.35em;
  }
  .markdown :global(h2) {
    font-size: 1.2em;
  }
  .markdown :global(h3) {
    font-size: 1.1em;
  }
  .markdown :global(h4),
  .markdown :global(h5),
  .markdown :global(h6) {
    font-size: 1em;
  }
  .markdown :global(a) {
    color: var(--accent-blue);
    text-decoration: none;
  }
  .markdown :global(a:hover) {
    text-decoration: underline;
  }
  .markdown :global(code) {
    font-family: var(--font-mono);
    font-size: 0.85em;
    background: var(--bg-inset);
    border: 1px solid var(--border-muted);
    border-radius: 4px;
    padding: 0.15em 0.4em;
  }
  .markdown :global(code.file-link-target) {
    color: var(--text-muted);
  }
  .markdown :global(pre:not(.unknown-xml-block)) {
    background: var(--code-bg);
    color: var(--code-text);
    border-radius: var(--radius-md);
    padding: 12px 16px;
    overflow-x: auto;
    margin: 0.5em 0;
    border: var(--role-code-frame-width) var(--role-code-frame-style) var(--role-code-accent);
  }
  .markdown :global(pre code) {
    background: none;
    border: none;
    padding: 0;
    font-size: 13px;
    color: inherit;
  }
  .markdown :global(blockquote) {
    border-left: 3px solid var(--border-default);
    margin: 0.5em 0;
    padding: 0.3em 1em;
    color: var(--text-secondary);
  }
  .markdown :global(ul),
  .markdown :global(ol) {
    padding-left: 1.6em;
    margin: 0.5em 0;
  }
  .markdown :global(li) {
    margin: 0.2em 0;
    line-height: 1.65;
  }
  .markdown :global(hr) {
    border: none;
    border-top: 1px solid var(--border-muted);
    margin: 0.8em 0;
  }
  /* A block box lets a table wider than the reply scroll sideways. */
  .markdown :global(table) {
    display: block;
    overflow-x: auto;
    border-collapse: collapse;
    margin: 0.5em 0;
    font-size: 13px;
  }
  .markdown :global(th),
  .markdown :global(td) {
    border: 1px solid var(--border-muted);
    padding: 6px 10px;
    text-align: left;
  }
  .markdown :global(th) {
    background: var(--bg-inset);
    font-weight: 600;
  }
  .markdown :global(img) {
    max-width: 100%;
    border-radius: var(--radius-sm);
  }
  .markdown :global(strong) {
    font-weight: 600;
  }
  .message.compact {
    padding: 9px 10px;
  }
  .compact .message-header {
    column-gap: 6px;
    margin-bottom: 6px;
  }
  .compact .role-icon {
    width: 18px;
    height: 18px;
    font-size: 10px;
  }
  .compact .role-label {
    font-size: 11px;
  }
  .compact .timestamp,
  .compact .message-tokens,
  .compact .turn-summary {
    font-size: 11px;
  }
  .compact .text-content {
    font-size: 12px;
    line-height: 1.55;
  }
</style>
