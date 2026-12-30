import type { DbMessage as Message } from "../api/generated/index.js";

const SYSTEM_MSG_PREFIXES = [
  "This session is being continued",
  "[Request interrupted",
  "<task-notification>",
  "<command-message>",
  "<command-name>",
  "<local-command-",
  "Stop hook feedback:",
];

const SYSTEM_REMINDER_OPEN_TAG = "<system-reminder>";
const SYSTEM_REMINDER_CLOSE_TAG = "</system-reminder>";
// Preview-only: matches the bare open tag and the attributed form
// (`<system-reminder data-role="user-context">`) that clients write
// when they inject per-turn context as the first user message. The
// literal constants above stay the classification matcher.
const SYSTEM_REMINDER_OPEN_TAG_RE = /^<system-reminder(?:\s[^>]*)?>/;

const LEGACY_GOAL_CONTEXT_PREFIX = "<goal_context>";
const CODEX_INTERNAL_CONTEXT_TAG_PREFIX = "<codex_internal_context";
const GOAL_CONTEXT_SOURCE_ATTR_RE = /(?:^|\s)source="goal"(?:\s|\/|$)/;

export const HOOK_SUBTYPES = new Set([
  "hook_success",
  "hook_additional_context",
  "hook_cancelled",
  "stop_hook_summary",
]);

/** Subtype of a Pi `/skill:NAME` expansion stored as its own system row. */
export const SKILL_INVOCATION_SUBTYPE = "skill_invocation";

export function delegationSubtype(m: Message): string | undefined {
  if (m.source_subtype && m.source_type !== "SYSTEM_MESSAGE") return m.source_subtype;
  if (!m.is_system) return m.source_subtype || undefined;
  const content = m.content.trim();
  if (
    content.startsWith("[Message] ") &&
    content.includes(" sender=") &&
    content.includes(" content=")
  ) {
    return "peer_message";
  }
  return m.source_subtype || undefined;
}

/** System cards whose text in-session find searches. */
export const SEARCHABLE_CARD_SUBTYPES = new Set([
  "peer_message",
  "task_report",
  "pull_request_update",
  "scheduled_prompt",
  "hook_reply",
]);

// Subtypes the parsers, or foldDeliveries, promote into visible system messages. Most render via
// SystemBoundaryCard; skill_invocation renders as an ordinary message row
// (see isSkillInvocationMessage). These must pass through the MessageList
// filter even though is_system=true.
const VISIBLE_SYSTEM_SUBTYPES = new Set([
  SKILL_INVOCATION_SUBTYPE,
  "continuation",
  "resume",
  "interrupted",
  "task_notification",
  "stop_hook",
  ...SEARCHABLE_CARD_SUBTYPES,
  ...HOOK_SUBTYPES,
]);

/**
 * Reports whether the message is a skill expansion row. It stays on role
 * "user" but is not a prompt; the transcript renders its
 * `[Skill: NAME]...[/Skill]` content as a collapsed skill block.
 */
export function isSkillInvocationMessage(m: Message): boolean {
  return m.is_system === true && m.source_subtype === SKILL_INVOCATION_SUBTYPE;
}

/**
 * Reports whether the transcript renders this message as a system boundary
 * card instead of ordinary message content. The Claude parser keeps these
 * rows on role "user" so analytics do not count them as assistant replies,
 * so the role alone cannot tell them apart.
 */
export function systemBoundarySubtype(m: Message): string | undefined {
  if (m.is_compact_boundary || !m.is_system || isSkillInvocationMessage(m)) return undefined;
  const subtype = delegationSubtype(m);
  return subtype && subtype !== "compact_boundary" ? subtype : undefined;
}

/** Reports whether the message carries imported hook output. */
export function isHookSuccessMessage(m: Message): boolean {
  return (
    m.is_system === true &&
    !!m.source_subtype &&
    HOOK_SUBTYPES.has(m.source_subtype) &&
    m.source_type === (m.source_subtype === "stop_hook_summary" ? "system" : "attachment")
  );
}

/**
 * Returns true if the message is system-injected and should be
 * hidden from the UI. Checks the backend is_system flag first,
 * then falls back to prefix detection for parsers that don't set it.
 *
 * Compact boundary messages and promoted system-subtype messages
 * (VISIBLE_SYSTEM_SUBTYPES) are system-flagged but rendered as dividers/cards, so they are
 * kept visible here. Hook output rows are system-flagged too and are
 * rendered as their own card, so they stay visible as well.
 */
// Keep row visibility in sync with markdownHiddenRow in internal/server/export_markdown_filter.go.
export function isSystemMessage(m: Message): boolean {
  if (m.is_compact_boundary) return false;
  const subtype = delegationSubtype(m);
  if (subtype && VISIBLE_SYSTEM_SUBTYPES.has(subtype)) {
    return false;
  }
  if (m.is_system) return true;
  if (m.role !== "user") return false;
  const { remainder, stripped } = stripLeadingReminderBlocks(m.content);
  if (stripped && remainder.length === 0) return true;
  const trimmed = stripped ? remainder : m.content.trim();
  return isGoalContextMessage(trimmed) || SYSTEM_MSG_PREFIXES.some((p) => trimmed.startsWith(p));
}

function stripLeadingReminderBlocks(content: string): {
  remainder: string;
  stripped: boolean;
} {
  const original = content.trimStart();
  let rest = original;
  let stripped = false;
  while (rest.startsWith(SYSTEM_REMINDER_OPEN_TAG)) {
    const closeIdx = rest.indexOf(SYSTEM_REMINDER_CLOSE_TAG);
    if (closeIdx < 0) return { remainder: original, stripped: false };
    rest = rest.slice(closeIdx + SYSTEM_REMINDER_CLOSE_TAG.length).trimStart();
    stripped = true;
  }
  return { remainder: rest, stripped };
}

/**
 * Removes leading `<system-reminder>` envelopes from preview text,
 * including the attributed form the literal matcher above misses.
 * Returns `content` unchanged when nothing was stripped, when an
 * envelope is unclosed, or when the envelopes are the whole message,
 * so a truncated tag and a context-only message both keep a
 * non-empty label instead of collapsing to "".
 */
function stripLeadingReminderEnvelopes(content: string): string {
  let rest = content.trimStart();
  let stripped = false;
  for (;;) {
    const open = SYSTEM_REMINDER_OPEN_TAG_RE.exec(rest);
    if (!open) break;
    const closeIdx = rest.indexOf(SYSTEM_REMINDER_CLOSE_TAG, open[0].length);
    if (closeIdx < 0) return content;
    rest = rest.slice(closeIdx + SYSTEM_REMINDER_CLOSE_TAG.length).trimStart();
    stripped = true;
  }
  return stripped && rest.length > 0 ? rest : content;
}

function isGoalContextMessage(trimmedContent: string): boolean {
  if (trimmedContent.startsWith(LEGACY_GOAL_CONTEXT_PREFIX)) {
    return true;
  }
  if (!trimmedContent.startsWith(CODEX_INTERNAL_CONTEXT_TAG_PREFIX)) {
    return false;
  }
  const tagEnd = trimmedContent.indexOf(">");
  if (tagEnd < 0) {
    return false;
  }
  const openTag = trimmedContent.slice(0, tagEnd);
  return GOAL_CONTEXT_SOURCE_ATTR_RE.test(openTag);
}

export interface MessagePreview {
  /** Display text, with leading system-reminder envelopes removed and
   *  Claude Code shell-shortcut wrappers
   *  replaced: `<bash-input>cmd</bash-input>` becomes `!cmd`,
   *  stdout/stderr are unwrapped. */
  text: string;
  /** True when the underlying message was a shell shortcut
   *  (`<bash-input>` or `<bash-stdout>`/`<bash-stderr>`). Lets
   *  the caller style the preview as code. */
  isShell: boolean;
}

// Keep this format in sync with the archive's leading attachment lines.
const userImageLine =
  /^!\[image\]\((asset:\/\/[a-f0-9]{64}\.(?:png|jpg|jpeg|webp|gif)|data:image\/(?:png|jpeg|webp|gif);base64,[A-Za-z0-9+/=]+)\)$/;
export const IMAGE_UNAVAILABLE = "[image unavailable]";

export function splitUserImageLines(content: string) {
  const groups: (string[] | null)[] = [];
  let start = 0;
  while (start < content.length) {
    const newline = content.indexOf("\n", start);
    const end = newline === -1 ? content.length : newline;
    const line = content.slice(start, end);
    const ref = userImageLine.exec(line)?.[1];
    if (ref) {
      const group = groups.at(-1);
      if (group) group.push(ref);
      else groups.push([ref]);
    } else if (line === IMAGE_UNAVAILABLE) {
      groups.push(null);
    } else {
      break;
    }
    start = newline === -1 ? end : end + 1;
  }
  if (start !== 0 && content[start] === "\n") start++;
  return { groups, text: content.slice(start) };
}

/**
 * Build a one-line preview of a session's first message.
 * Drop leading image attachments and a bare or attributed `<system-reminder>` envelope.
 * Claude Code's shell-shortcut wrappers are replaced with the human-typed form
 * and flagging whether the original was a shell shortcut so the
 * caller can render the label as code.
 *
 * For message-body rendering use `renderMarkdown` instead — it
 * emits real code blocks via marked extensions.
 */
export function previewMessage(text: string | null | undefined): MessagePreview {
  if (!text) return { text: "", isShell: false };
  const { text: prompt } = splitUserImageLines(text);
  const source = stripLeadingReminderEnvelopes(prompt);
  const isShell = /<bash-(?:input|stdout|stderr)>/.test(source);
  const out = source
    .replace(/<bash-input>([\s\S]*?)<\/bash-input>/g, (_, cmd: string) => `!${cmd.trim()}`)
    .replace(/<bash-(?:stdout|stderr)>([\s\S]*?)<\/bash-(?:stdout|stderr)>/g, (_, body: string) =>
      body.trim(),
    );
  if (source !== prompt && !out.trim()) {
    const originalIsShell = /<bash-(?:input|stdout|stderr)>/.test(prompt);
    const originalOut = prompt
      .replace(/<bash-input>([\s\S]*?)<\/bash-input>/g, (_, cmd: string) => `!${cmd.trim()}`)
      .replace(/<bash-(?:stdout|stderr)>([\s\S]*?)<\/bash-(?:stdout|stderr)>/g, (_, body: string) =>
        body.trim(),
      );
    return { text: originalOut, isShell: originalIsShell };
  }
  return { text: out, isShell };
}

// Claude Code stores a shell shortcut's output as its own user row that
// wraps the entire output in a stdout or stderr block.
const SHELL_OUTPUT_RE = /^<bash-(stdout|stderr)>[\s\S]*<\/bash-\1>$/;

/**
 * Reports whether a message is a prompt someone typed: not injected
 * context, tool output stored on the user role, shell output, or a
 * boundary card.
 */
export function isPromptMessage(m: Message): boolean {
  if (m.role !== "user" || m.is_compact_boundary || m.is_system) return false;
  if (m.source_subtype === "tool_result") return false;
  if (SHELL_OUTPUT_RE.test(stripLeadingReminderEnvelopes(m.content).trim())) return false;
  return !isSystemMessage(m);
}

/**
 * Reports whether the transcript can show a message's text literally: a
 * prompt other than a `!` shell command, which is one complete wrapper tag.
 */
export function isTypedPrompt(m: Message): boolean {
  if (!isPromptMessage(m)) return false;
  const source = stripLeadingReminderEnvelopes(splitUserImageLines(m.content).text);
  const text = source.trim();
  const close = "</bash-input>";
  return !(text.startsWith("<bash-input>") && text.indexOf(close) === text.length - close.length);
}

/** Plain-text variant of `previewMessage` for non-visual callers
 *  (rename input pre-fill, confirm-delete sentence, etc.). */
export function normalizeMessagePreview(text: string | null | undefined): string {
  return previewMessage(text).text;
}
