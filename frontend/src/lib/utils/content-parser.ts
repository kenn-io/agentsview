import type { DbMessage as Message, DbToolCall as ToolCall } from "../api/generated/index.js";
import type { BlockType } from "../stores/ui.svelte.js";
import { LRUCache } from "./cache.js";
import { isRecord } from "./is-record.js";
import { bashCommandText } from "./tool-params.js";
import {
  isHookSuccessMessage,
  isSkillInvocationMessage,
  isTypedPrompt,
  splitUserImageLines,
  systemBoundarySubtype,
} from "./messages.js";

export type SegmentType = "text" | "thinking" | "tool" | "code" | "skill" | "xml-fold";

/**
 * Harness instruction envelopes that T3 Code writes into user turns for
 * Antigravity CLI, Copilot, Grok, and Muse sessions. They render folded and
 * stay out of in-session find. Each list is one exact sequence T3 Code writes.
 */
const T3_HEAD = ["t3_code_instructions"];
const T3_TAIL = ["runtime_info", "pull_request_linking"];
const MUSE_HEAD = ["runtime_info", "pull_request_linking"];
const USER_REQUEST_OPEN = "<user_request>";
const USER_REQUEST_CLOSE = "</user_request>";

/**
 * Finds envelopes only in the layouts T3 Code writes:
 *
 * - Current ACP: the request first, then instructions with a T3 Code digest.
 * - Older Antigravity CLI, Copilot, and Grok: `<t3_code_instructions>` at the very
 *   start, then `<user_request>`. Copilot and Grok end the message with
 *   `<runtime_info>` and `<pull_request_linking>` after `</user_request>`.
 * - Muse: `<runtime_info>` and `<pull_request_linking>` at the very start.
 *   Everything after the last closing tag is ordinary text. Stored Muse turns
 *   start the typed text on that same line, and T3 Code can add a feedback
 *   line there, so no shape is required after it.
 *
 * A quoted closing tag alone can't end a request. The remaining text must
 * match the layout for that order.
 */
function foldedXmlMatches(text: string): Match[] {
  if (/^<user_request>\r?\n/.test(text)) {
    // A request can quote an entire turn. Only consider the final block.
    const open = "<t3_code_instructions>";
    const start = text.lastIndexOf(open);
    if (start < 0 || !/\n<\/user_request>\r?\n\r?\n$/.test(text.slice(0, start))) return [];
    const head = envelopeRun(text, start, T3_HEAD, "head");
    if (!head) return [];
    const end = head[0]!.end;
    const body = text.slice(start + open.length, end - "</t3_code_instructions>".length);
    if (!/^\r?\n/.test(body) || !/\r?\n\r?\n\[T3 Code [0-9a-f]{16}\]\r?\n$/.test(body)) return [];
    const next = end + leadingSpace(text, end);
    if (next === text.length) return head;
    if (!text.startsWith("<runtime_info>", next)) return [];
    return head.concat(envelopeRun(text, next, T3_TAIL, "head") ?? []);
  }
  const muse = envelopeRun(text, 0, MUSE_HEAD, "head");
  if (muse) return muse;
  const head = envelopeRun(text, 0, T3_HEAD, "head");
  const lead = head?.at(-1);
  if (!head || !lead) return [];
  // T3 Code writes each request delimiter on its own line start, and the
  // typed text on the line after the opener.
  const requestStart = lead.end + leadingSpace(text, lead.end);
  const bodyStart = requestStart + USER_REQUEST_OPEN.length;
  if (
    text[requestStart - 1] !== "\n" ||
    !text.startsWith(USER_REQUEST_OPEN, requestStart) ||
    !/^\r?\n/.test(text.slice(bodyStart, bodyStart + 2))
  ) {
    return [];
  }
  // After the request comes nothing (Antigravity CLI) or the full trailing
  // pair (Copilot, Grok). Only the first line-start close may end the
  // message, so a pasted turn followed by text never folds. A later close
  // counts only when the exact trailing pair follows it, which lets a typed
  // request quote `</user_request>` on its own line.
  const closeLine = `\n${USER_REQUEST_CLOSE}`;
  for (let at = text.indexOf(closeLine, bodyStart), first = true; at >= 0; first = false) {
    const afterRequest = at + closeLine.length;
    if (first && afterRequest + leadingSpace(text, afterRequest) === text.length) return head;
    const tail = envelopeRun(text, afterRequest, T3_TAIL, "tail");
    if (tail) return [...head, ...tail];
    at = text.indexOf(closeLine, afterRequest);
  }
  return [];
}

/** Splits off T3 Code's instructions; only that layout wraps the request in <user_request>. */
export function splitHarnessFolds(text: string): { blocks: ContentSegment[]; text: string } {
  const folds = foldedXmlMatches(text);
  if (folds.length === 0) return { blocks: [], text };
  let rest = text;
  for (const fold of [...folds].reverse()) rest = rest.slice(0, fold.start) + rest.slice(fold.end);
  rest = rest.replace(/^\s*\n/, "").trimEnd();
  if (folds[0]!.segment.label === T3_HEAD[0]) {
    rest = rest.replace(/^<user_request>\r?\n|\r?\n<\/user_request>$/g, "");
  }
  return { blocks: folds.map((fold) => fold.segment), text: rest };
}

const SPACE_RE = /\s*/y;

/** Counts whitespace at `from` without copying the rest of a long message. */
function leadingSpace(text: string, from: number): number {
  SPACE_RE.lastIndex = from;
  return SPACE_RE.exec(text)?.[0].length ?? 0;
}

/**
 * Matches `tags` in order from `from`, with only whitespace between them, or
 * returns null. A head starts exactly at `from`. A tail may start after
 * whitespace and must reach the end of the text.
 */
function envelopeRun(
  text: string,
  from: number,
  tags: string[],
  position: "head" | "tail",
): Match[] | null {
  const matches: Match[] = [];
  let pos = from;
  for (const tag of tags) {
    const start = pos + (position === "tail" || matches.length > 0 ? leadingSpace(text, pos) : 0);
    const open = `<${tag}>`;
    const close = `</${tag}>`;
    if (!text.startsWith(open, start)) return null;
    const bodyStart = start + open.length;
    const closeAt = text.indexOf(close, bodyStart);
    // A second opener inside the body means the run spans typed text.
    const reopenAt = text.indexOf(open, bodyStart);
    if (closeAt < 0 || (reopenAt >= 0 && reopenAt < closeAt)) return null;
    pos = closeAt + close.length;
    matches.push({
      start,
      end: pos,
      segment: {
        type: "xml-fold",
        label: tag,
        content: text
          .slice(bodyStart, closeAt)
          .replace(/^\r?\n/, "")
          .replace(/\r?\n$/, ""),
      },
    });
  }
  return position === "tail" && pos + leadingSpace(text, pos) < text.length ? null : matches;
}

/** Parses the text between folded envelopes on its own, so no marker spans a fold. */
function segmentsAroundFolds<S>(
  text: string,
  folds: Match[],
  parseGap: (gap: string) => S[],
): (S | ContentSegment)[] {
  const segments: (S | ContentSegment)[] = [];
  let pos = 0;
  for (const fold of folds) {
    segments.push(...parseGap(text.slice(pos, fold.start)), fold.segment);
    pos = fold.end;
  }
  segments.push(...parseGap(text.slice(pos)));
  return segments;
}

export interface ContentSegment {
  type: SegmentType;
  content: string;
  /** Tool name or code language, when applicable */
  label?: string;
  /** Structured tool call data from the API, when available */
  toolCall?: ToolCall;
}

/** A run of picture lines in a typed prompt; `content` holds the lines themselves. */
export interface ImagesSegment {
  type: "images";
  content: string;
  label?: undefined;
  toolCall?: undefined;
  groups: (string[] | null)[];
}

export type PromptSegment = ContentSegment | ImagesSegment;

/**
 * Marked thinking blocks use explicit [/Thinking] delimiters.
 * Tried first; captures everything between markers.
 */
const THINKING_MARKED_RE = /\[Thinking\]\n?([\s\S]*?)\n?\[\/Thinking\]/g;

/**
 * Legacy thinking blocks without end markers.
 * Used as fallback for old data that predates [/Thinking].
 */
const THINKING_LEGACY_RE = /\[Thinking\]\n?([\s\S]*?)(?=\n\[|\n\n|$)/g;

/**
 * The envelope the parsers write for a skill_invocation row. The body is
 * opaque Markdown, so only the outermost delimiters count: a literal
 * `[/Skill]` inside it, such as in a code example, must not end it early.
 */
const SKILL_INVOCATION_RE = /^\[Skill: ([^\n]*?)\]\n([\s\S]*)\n\[\/Skill\]$/;

/** Reads the whole skill body out of a skill_invocation row's content. */
export function parseSkillInvocation(content: string): ContentSegment | null {
  const m = SKILL_INVOCATION_RE.exec(content.trim());
  if (!m) return null;
  return { type: "skill", content: (m[2] ?? "").trim(), label: m[1] ?? "" };
}

/**
 * Skill blocks use [Skill: name]...[/Skill] delimiters,
 * same pattern as thinking blocks.
 */
const SKILL_RE = /\[Skill: (.+?)\]\n?([\s\S]*?)\n?\[\/Skill\]/g;

const TOOL_NAMES =
  "Tool|Read|Write|Edit|Patch|Bash|Glob|Find|Grep|Other|TaskCreate|TaskUpdate|TaskGet|TaskList|TaskTracker|Task|Agent|Skill|" +
  "SendMessage|Question|Todo List|Entering Plan Mode|" +
  "Exiting Plan Mode|exec_command|shell_command|" +
  "write_stdin|apply_patch|ApplyPatch|shell|parallel|view_image|" +
  "request_user_input|update_plan";

const TOOL_ALIASES: Record<string, string> = {
  Agent: "Task",
  exec_command: "Bash",
  shell_command: "Bash",
  write_stdin: "Bash",
  shell: "Bash",
  apply_patch: "Edit",
  ApplyPatch: "Edit",
  Patch: "Edit",
  // Pi tool names
  str_replace: "Edit",
  run_command: "Bash",
  create_file: "Write",
  read_file: "Read",
  // Lowercase pi/OpenCode bare tool names
  bash: "Bash",
  read: "Read",
  write: "Write",
  edit: "Edit",
  grep: "Grep",
  glob: "Glob",
  find: "Read",
};

const TOOL_RE = new RegExp(
  String.raw`\[(${TOOL_NAMES})\b(?!(?:[^\[\]\n]|\[[^\]\n]*\])*(?<!\\)\][(:\[])((?:\[[^\[\]\n]*\]|[^\]\n])*|[^\]]*)\]([\s\S]*?)(?=\r?\n(?:\[|\r?\n)|$)`,
  "g",
);

/** Returns true if text[from..to) contains a backtick run of
 *  exactly `len` characters. Used to detect a closing inline
 *  code delimiter on the same line as the opener. */
function hasRunBefore(text: string, from: number, to: number, len: number): boolean {
  for (let k = from; k < to; k++) {
    if (text[k] !== "`") continue;
    const s = k;
    while (k < to && text[k] === "`") k++;
    if (k - s === len) return true;
  }
  return false;
}

/**
 * Scan for inline code spans per CommonMark rules: an opening
 * backtick run of length N is closed by the next run of exactly
 * N backticks. Fenced code blocks (triple-backtick at line
 * start followed by a newline) are excluded — those are handled
 * separately by codeBlockMatches.
 */
function scanInlineCodeSpans(text: string): Array<[number, number]> {
  const spans: Array<[number, number]> = [];
  let i = 0;
  while (i < text.length) {
    if (text[i] !== "`") {
      i++;
      continue;
    }
    // Measure opening backtick run length.
    const openStart = i;
    while (i < text.length && text[i] === "`") i++;
    const runLen = i - openStart;

    // Skip fenced code blocks: ≥3 backticks at line start
    // with no closing run of the same length on that line.
    if (runLen >= 3 && (openStart === 0 || text[openStart - 1] === "\n")) {
      const nl = text.indexOf("\n", i);
      if (nl >= 0 && !hasRunBefore(text, i, nl, runLen)) {
        continue;
      }
    }

    // Scan for a closing run of exactly the same length.
    for (let j = i; j < text.length; j++) {
      if (text[j] !== "`") continue;
      const closeStart = j;
      while (j < text.length && text[j] === "`") j++;
      if (j - closeStart === runLen) {
        spans.push([openStart, j]);
        i = j;
        break;
      }
    }
    // If no closing run found, i is already past the
    // unmatched opening run — continue scanning for
    // other valid spans of different lengths.
  }
  return spans;
}

interface Match<S = ContentSegment> {
  start: number;
  end: number;
  segment: S;
}

const toolOnlyCache = new LRUCache<string, boolean>(500);
const segmentCache = new LRUCache<string, ContentSegment[]>(500);

/** Clear both content-parser caches. Call on session switch
 *  to prevent cross-session memory accumulation. */
export function clearContentCaches(): void {
  toolOnlyCache.clear();
  segmentCache.clear();
}

/** Returns true if the message contains only tool calls (no text) */
export function isToolOnly(msg: Message): boolean {
  const len = msg.content_length ?? msg.content.length;
  const key = `${msg.id}:${len}:${msg.has_tool_use ? 1 : 0}`;
  const cached = toolOnlyCache.get(key);
  if (cached !== undefined) return cached;

  if (msg.role !== "assistant") return false;
  if (!msg.has_tool_use) {
    toolOnlyCache.set(key, false);
    return false;
  }
  const stripped = msg.content
    .replace(THINKING_MARKED_RE, "")
    .replace(THINKING_LEGACY_RE, "")
    .replace(TOOL_RE, "")
    .trim();
  const result = stripped.length === 0;
  toolOnlyCache.set(key, result);
  return result;
}

/** Returns true if pos falls inside any inline code span. */
function insideInlineCode(pos: number, spans: Array<[number, number]>): boolean {
  return spans.some(([s, e]) => pos > s && pos < e);
}

function atFenceLineStart(text: string, pos: number): boolean {
  const lineStart = text.lastIndexOf("\n", pos - 1) + 1;
  return /^[ \t]{0,3}$/.test(text.slice(lineStart, pos));
}

function countFenceChars(text: string, pos: number): number {
  let end = pos;
  while (end < text.length && text[end] === text[pos]) end++;
  return end - pos;
}

function closingFence(
  text: string,
  contentStart: number,
  fenceLen: number,
  marker: string,
  limit: number,
): { contentEnd: number; end: number } | undefined {
  let pos = contentStart;
  while (pos < limit) {
    const runStart = text.indexOf(marker, pos);
    if (runStart < 0 || runStart >= limit) return undefined;
    const lineStart = text.lastIndexOf("\n", runStart - 1) + 1;
    const nextLineStart = text.indexOf("\n", runStart);
    const lineEnd = nextLineStart >= 0 ? nextLineStart : text.length;

    const runLength = countFenceChars(text, runStart);
    const rest = text.slice(runStart + runLength, lineEnd);
    if (runLength >= fenceLen && atFenceLineStart(text, runStart) && /^[ \t]*\r?$/.test(rest)) {
      return { contentEnd: lineStart, end: lineEnd };
    }

    pos = runStart + runLength;
  }
  return undefined;
}

function quotedInParagraph(text: string, index: number): boolean {
  const boundary = /\r?\n[ \t]*\r?\n|^[ \t]{0,3}(?:`{3,}[^`\r\n]*|~{3,}.*)\r?\n/m;
  const before = text.slice(0, index).split(boundary).at(-1)!;
  const after = text.slice(index).split(boundary, 1)[0]!;
  return insideInlineCode(before.length, scanInlineCodeSpans(before + after));
}

function unquotedBlocks(text: string, blocks: RegExpExecArray[]): RegExpExecArray[] {
  return blocks.filter((m) => !quotedInParagraph(text, m.index));
}

function codeBlockMatches(text: string, blocks: RegExpExecArray[]): Match[] {
  const matches: Match[] = [];
  const opener = /```|~~~/g;
  let pos = 0;

  while (pos < text.length) {
    opener.lastIndex = pos;
    const opening = opener.exec(text);
    if (!opening) break;
    const start = opening.index;
    const marker = opening[0][0]!;

    if (!atFenceLineStart(text, start)) {
      pos = start + 1;
      continue;
    }

    const fenceLen = countFenceChars(text, start);
    const infoStart = start + fenceLen;
    const lineEnd = text.indexOf("\n", infoStart);
    if (lineEnd < 0) break;

    const info = text.slice(infoStart, lineEnd);
    if (marker === "`" && info.includes("`")) {
      pos = infoStart;
      continue;
    }

    const contentStart = lineEnd + 1;
    // A stray fence in reasoning or a skill cannot close in the reply.
    const block = blocks.find((m) => m.index < start && start < m.index + m[0].length);
    const limit = block ? block.index + block[0].length : text.length;
    const close = closingFence(text, contentStart, fenceLen, marker, limit);
    if (close === undefined) {
      pos = infoStart;
      continue;
    }

    let content = text.slice(contentStart, close.contentEnd);
    if (info.trim().split(/\s/, 1)[0]?.toLowerCase() === "diff") {
      const indent = text.slice(text.lastIndexOf("\n", start - 1) + 1, start);
      content = content.replace(/^[ \t]*/gm, (prefix) => {
        if (prefix.startsWith(indent)) return prefix.slice(indent.length);
        if (/^ *$/.test(indent)) return prefix.replace(new RegExp(`^ {0,${indent.length}}`), "");
        return prefix;
      });
    }

    matches.push({
      start,
      end: close.end,
      segment: {
        type: "code",
        content,
        label: info.trim() || undefined,
      },
    });
    pos = close.end;
  }

  return matches;
}

function extractMatches(text: string, parseTools: boolean, isUser: boolean): Match[] {
  const matches: Match[] = [];

  const thinking = isUser ? [] : [...text.matchAll(THINKING_MARKED_RE)];
  const skills = [...text.matchAll(SKILL_RE)];
  const fences = codeBlockMatches(text, unquotedBlocks(text, [...thinking, ...skills]));
  const codeSpans: Array<[number, number]> = [];
  let offset = 0;
  function scanGap(end: number) {
    for (const [start, stop] of scanInlineCodeSpans(text.slice(offset, end))) {
      codeSpans.push([offset + start, offset + stop]);
    }
  }
  for (const fence of fences) {
    scanGap(fence.start);
    codeSpans.push([fence.start, fence.end]);
    offset = fence.end;
  }
  scanGap(text.length);

  if (!isUser) {
    const marked = new RegExp(THINKING_MARKED_RE);
    let m: RegExpExecArray | null;
    while ((m = marked.exec(text))) {
      const start = m.index;
      if (insideInlineCode(start, codeSpans)) {
        marked.lastIndex = start + 1;
        continue;
      }
      matches.push({
        start,
        end: marked.lastIndex,
        segment: { type: "thinking", content: (m[1] ?? "").trim() },
      });
    }

    // Legacy blocks (no end marker) — skip ranges already matched
    for (const m of text.matchAll(THINKING_LEGACY_RE)) {
      const start = m.index!;
      const end = start + m[0].length;
      if (insideInlineCode(start, codeSpans)) continue;
      const overlaps = matches.some((o) => start >= o.start && start < o.end);
      if (overlaps) continue;
      matches.push({
        start,
        end,
        segment: { type: "thinking", content: (m[1] ?? "").trim() },
      });
    }
  }

  // Skill blocks
  for (const m of skills) {
    const start = m.index!;
    const end = start + m[0].length;
    if (insideInlineCode(start, codeSpans)) continue;
    const overlaps = matches.some((o) => start >= o.start && start < o.end);
    if (overlaps) continue;
    matches.push({
      start,
      end,
      segment: {
        type: "skill",
        content: (m[2] ?? "").trim(),
        label: m[1] ?? "",
      },
    });
  }

  if (parseTools) {
    for (const m of text.matchAll(TOOL_RE)) {
      if (insideInlineCode(m.index!, codeSpans)) continue;
      const toolName = m[1] ?? "";
      const toolArgs = (m[2] ?? "").trim();
      const displayName = TOOL_ALIASES[toolName] ?? toolName;
      const label = toolArgs ? `${displayName} ${toolArgs}` : displayName;
      matches.push({
        start: m.index!,
        end: m.index! + m[0].length,
        segment: {
          type: "tool",
          content: (m[3] ?? "").trim(),
          label,
        },
      });
    }
  }

  for (const m of fences) {
    const idx = m.start;
    const insideOther = matches.some((o) => idx >= o.start && idx < o.end);
    if (insideOther) continue;

    matches.push(m);
  }

  return matches;
}

function resolveOverlaps<S>(matches: Match<S>[]): Match<S>[] {
  matches.sort((a, b) => a.start - b.start);
  const deduped: Match<S>[] = [];
  let lastEnd = 0;
  for (const m of matches) {
    if (m.start < lastEnd) continue;
    deduped.push(m);
    lastEnd = m.end;
  }
  return deduped;
}

function buildSegments(text: string, matches: Match[]): ContentSegment[] {
  const segments: ContentSegment[] = [];
  let pos = 0;

  for (const m of matches) {
    if (m.start > pos) {
      const gap = text
        .slice(pos, m.start)
        .replace(/^\n\n+/, "")
        .trimEnd();
      if (gap) {
        segments.push({ type: "text", content: gap });
      }
    }
    segments.push(m.segment);
    pos = m.end;
  }

  if (pos < text.length) {
    const tail = text
      .slice(pos)
      .replace(/^\n\n+/, "")
      .trimEnd();
    if (tail) {
      segments.push({ type: "text", content: tail });
    }
  }

  return segments;
}

function mergeThinking(segments: ContentSegment[]): ContentSegment[] {
  const result: ContentSegment[] = [];
  for (const seg of segments) {
    const prev = result[result.length - 1];
    if (seg.type === "thinking" && prev?.type === "thinking") {
      prev.content += "\n\n" + seg.content;
    } else {
      result.push({ ...seg });
    }
  }
  return result;
}

/** Parse message content into typed segments.
 *  Pass messageId and contentLength to enable LRU caching
 *  keyed by ID instead of by full text (avoids storing huge
 *  strings as Map keys). contentLength ensures the cache
 *  invalidates when message content grows during streaming. */
export function parseContent(
  text: string,
  hasToolUse = true,
  messageId?: number,
  contentLength?: number,
  isUser = false,
): ContentSegment[] {
  if (!text) return [];

  const cacheKey =
    messageId !== undefined
      ? `${hasToolUse ? "t" : "n"}${isUser ? "f" : ""}:${messageId}:${contentLength ?? text.length}`
      : undefined;

  if (cacheKey) {
    const cached = segmentCache.get(cacheKey);
    if (cached) return cached;
  }

  const folds = isUser ? foldedXmlMatches(text) : [];
  const segments = folds.length
    ? segmentsAroundFolds(text, folds, (gap) =>
        gap.trim() ? parseBody(gap.replace(/^\s*\n/, ""), hasToolUse, true) : [],
      )
    : parseBody(text, hasToolUse, isUser);
  if (cacheKey) segmentCache.set(cacheKey, segments);
  return segments;
}

function parseBody(text: string, hasToolUse: boolean, isUser: boolean): ContentSegment[] {
  const matches = extractMatches(text, hasToolUse, isUser);
  if (!matches.length) return [{ type: "text", content: text.trimEnd() }];
  return mergeThinking(buildSegments(text, resolveOverlaps(matches)));
}

function imageRunMatches(text: string): Match<ImagesSegment>[] {
  const matches: Match<ImagesSegment>[] = [];
  let start = -1;
  let end = 0;
  const close = () => {
    if (start < 0) return;
    const content = text.slice(start, end);
    const { groups } = splitUserImageLines(content);
    matches.push({ start, end, segment: { type: "images", content, groups } });
    start = -1;
  };
  let pos = 0;
  for (const line of text.split("\n")) {
    if (splitUserImageLines(line).groups.length > 0) {
      if (start < 0) start = pos;
      end = pos + line.length;
    } else {
      close();
    }
    pos += line.length + 1;
  }
  close();
  return matches;
}

/** Splits typed text at closed code fences and picture lines, keeping the rest literal. */
function typedSegments(text: string, afterBlock: boolean): PromptSegment[] {
  const blocks = resolveOverlaps<PromptSegment>([
    ...codeBlockMatches(text, []),
    ...imageRunMatches(text),
  ]);
  const segments: PromptSegment[] = [];
  let pos = 0;
  const addText = (end: number, next?: PromptSegment) => {
    let content = text.slice(pos, end);
    // The newline that ends a block's last line is part of the block.
    if (afterBlock || pos > 0) content = content.replace(/^\n/, "");
    // So is the indent of a fence.
    if (next?.type === "code") content = content.replace(/[ \t]+$/, "");
    if (content) segments.push({ type: "text", content });
  };
  for (const block of blocks) {
    addText(block.start, block.segment);
    segments.push(block.segment);
    pos = block.end;
  }
  addText(text.length);
  return segments;
}

/**
 * Parses a prompt someone typed, which shows as written: only closed code
 * fences, folded harness envelopes, and picture lines are blocks.
 */
export function parseTypedPrompt(text: string): PromptSegment[] {
  const folds = foldedXmlMatches(text);
  if (folds.length === 0) return typedSegments(text, false);
  // Whitespace alone between folds belongs to the harness.
  return segmentsAroundFolds(text, folds, (gap) => (gap.trim() ? typedSegments(gap, true) : []));
}

/** Parses a stored message, separating attachments and folding harness envelopes in user turns. */
export function parseMessageContent(msg: Message): ContentSegment[] {
  const isUser = msg.role === "user";
  const segments = parseContent(
    isUser ? splitUserImageLines(msg.content).text : msg.content,
    msg.has_tool_use,
    msg.id,
    msg.content_length,
    isUser,
  );
  if (
    !isUser &&
    msg.thinking_text?.trim() &&
    !segments.some((segment) => segment.type === "thinking")
  ) {
    return [{ type: "thinking", content: msg.thinking_text }, ...segments];
  }
  return segments;
}

/** Attach structured tool_calls data to parsed segments.
 *  For Bash tools with multi-line commands, replaces truncated
 *  regex content with the full command from input_json and
 *  absorbs orphaned text fragments. */
/** Decodes a tool call's input_json; a non-object input has no fields. */
function toolInput(json: string): Record<string, unknown> {
  const input: unknown = JSON.parse(json);
  return isRecord(input) ? input : {};
}

export function enrichSegments(
  segments: ContentSegment[],
  toolCalls?: ToolCall[],
): ContentSegment[] {
  if (!toolCalls?.length) return segments;

  const result: ContentSegment[] = [];
  let tcIdx = 0;

  for (let i = 0; i < segments.length; i++) {
    const seg = segments[i]!;

    if (seg.type === "tool" && tcIdx < toolCalls.length) {
      const tc = toolCalls[tcIdx]!;
      tcIdx++;
      const enriched: ContentSegment = { ...seg, toolCall: tc };

      if (tc.category === "Bash" && tc.input_json) {
        try {
          const input = toolInput(tc.input_json);
          const fullCmd = input.command ?? input.cmd;
          if (typeof fullCmd === "string" && fullCmd.includes("\n")) {
            enriched.content = `$ ${fullCmd}`;
            // Absorb orphaned text segments from truncated command
            while (i + 1 < segments.length) {
              const next = segments[i + 1]!;
              if (next.type !== "text") break;
              if (!next.content.trim() || fullCmd.includes(next.content.trim())) {
                i++;
              } else {
                break;
              }
            }
          }
        } catch {
          /* fallback to regex content */
        }
      }

      result.push(enriched);
    } else {
      result.push(seg);
    }
  }

  // Append any remaining tool calls that weren't paired with text-based
  // tool segments. This covers both structured-only agents (pi/omp) where
  // no text markers exist, and mixed/edge cases where there are more
  // tool calls than text-based segments (e.g. false-positive text matches).
  if (tcIdx < toolCalls.length) {
    while (tcIdx < toolCalls.length) {
      const tc = toolCalls[tcIdx]!;
      tcIdx++;
      let content = "";
      if (tc.category === "Bash" && tc.input_json) {
        try {
          const fullCmd = bashCommandText(toolInput(tc.input_json));
          if (fullCmd) {
            content = `$ ${fullCmd}`;
          }
        } catch {
          /* leave empty, ToolBlock will use fallbackContent */
        }
      } else if (tc.category === "Read" && tc.input_json) {
        try {
          const input = toolInput(tc.input_json);
          const filePath = input.path ?? input.file_path;
          if (typeof filePath === "string" && filePath) {
            content = filePath;
          } else if (typeof input.pattern === "string" && input.pattern) {
            // Pi "find" tool mapped to Read — show the glob pattern
            content = input.pattern;
          }
        } catch {
          /* leave empty */
        }
      }
      result.push({
        type: "tool",
        content,
        label: TOOL_ALIASES[tc.tool_name] ?? tc.tool_name,
        toolCall: tc,
      });
    }
  }

  return result;
}

/**
 * Pure-function equivalent of the component-level visibility check.
 * Returns true when at least one segment of the message would be
 * rendered given the supplied visibility predicate.
 *
 * `isVisible` is called with a BlockType string -- the component
 * passes `ui.isBlockVisible`, but tests can supply any predicate.
 */
export function hasVisibleSegments(msg: Message, isVisible: (type: BlockType) => boolean): boolean {
  // Hook output is a card of its own, so the hook toggle owns its
  // visibility. The generic system toggle and the role toggles must not
  // hide it, and it must not hide the other boundary cards.
  if (isHookSuccessMessage(msg)) return isVisible("hook");
  // A boundary card shows a label and a one-line preview, never the parsed
  // segments of its body, so its own block type owns its visibility. Parsing
  // the body here would let an unrelated toggle hide the card, and would tie
  // every boundary card to the "user" role it carries for analytics.
  if (systemBoundarySubtype(msg)) return isVisible("system");
  // A skill expansion is a system row, so the system toggle owns it rather
  // than the user toggle its role would otherwise select.
  if (isSkillInvocationMessage(msg)) return isVisible("system");
  // Attached output is one tool block, whatever markup the file holds.
  if (msg.role === "tool") return isVisible("tool");
  const role: "user" | "assistant" = msg.role === "user" ? "user" : "assistant";
  const segs: PromptSegment[] = isTypedPrompt(msg)
    ? parseTypedPrompt(splitUserImageLines(msg.content).text)
    : enrichSegments(parseMessageContent(msg), msg.tool_calls);
  // Empty messages (e.g. initial assistant streaming state) should
  // remain visible when their role is not filtered out.
  if (segs.length === 0) return isVisible(role);
  return segs.some((s) => {
    if (s.type === "text") return isVisible(role);
    if (s.type === "skill") return isVisible(role);
    if (s.type === "images") return isVisible(role);
    // Harness text belongs to its user turn, so it needs both filters on.
    if (s.type === "xml-fold") return isVisible("system") && isVisible(role);
    return isVisible(s.type);
  });
}
