import type { DbMessage as Message, DbToolCall as ToolCall } from "../api/generated/index.js";
import type { BlockType } from "../stores/ui.svelte.js";
import { LRUCache } from "./cache.js";
import { isRecord } from "./is-record.js";
import { bashCommandText } from "./tool-params.js";
import {
  isHookSuccessMessage,
  isSkillInvocationMessage,
  systemBoundarySubtype,
} from "./messages.js";

export type SegmentType = "text" | "thinking" | "tool" | "code" | "skill" | "xml-fold";

/**
 * Harness instruction envelopes that clients inject into user turns. T3 Code
 * writes these around and after the typed request for Antigravity CLI, Copilot,
 * Grok, and Muse sessions. They render folded and stay out of in-session find.
 */
export const FOLDED_XML_TAGS = ["t3_code_instructions", "runtime_info", "pull_request_linking"];

const FOLDED_XML_OPEN_RE = new RegExp(`^<(${FOLDED_XML_TAGS.join("|")})>`);
/** An opening Markdown fence: up to three spaces, then three or more backticks or tildes. */
const FENCE_RE = /^ {0,3}(`{3,}|~{3,})/;

/**
 * Finds folded envelopes line by line. An envelope opens at a line start
 * outside any fence or inline code span, and ends at the first matching
 * closing tag, which must end its line. Any other shape stays text, and
 * scanning resumes on the line after the opener.
 */
function foldedXmlMatches(text: string, codeSpans: Array<[number, number]>): Match[] {
  const matches: Match[] = [];
  let fence = "";
  let pos = 0;
  while (pos < text.length) {
    const nl = text.indexOf("\n", pos);
    const lineEnd = nl < 0 ? text.length : nl;
    const line = text.slice(pos, lineEnd);
    const next = lineEnd + 1;
    const fenceRun = FENCE_RE.exec(line)?.[1];
    if (fence) {
      const closes =
        fenceRun !== undefined &&
        fenceRun[0] === fence[0] &&
        fenceRun.length >= fence.length &&
        line.trim() === fenceRun;
      if (closes) fence = "";
      pos = next;
      continue;
    }
    if (fenceRun) {
      fence = fenceRun;
      pos = next;
      continue;
    }
    const open = FOLDED_XML_OPEN_RE.exec(line);
    if (!open || insideInlineCode(pos, codeSpans)) {
      pos = next;
      continue;
    }
    const tag = open[1]!;
    const close = `</${tag}>`;
    const bodyStart = pos + open[0].length;
    const closeAt = text.indexOf(close, bodyStart);
    const closeEnd = closeAt + close.length;
    const afterNl = text.indexOf("\n", closeEnd);
    const closeLineEnd = afterNl < 0 ? text.length : afterNl;
    if (closeAt < 0 || text.slice(closeEnd, closeLineEnd).trim() !== "") {
      pos = next;
      continue;
    }
    matches.push({
      start: pos,
      end: closeLineEnd,
      segment: {
        type: "xml-fold",
        label: tag,
        content: text.slice(bodyStart, closeAt).replace(/^\n/, "").replace(/\n$/, ""),
      },
    });
    pos = closeLineEnd + 1;
  }
  return matches;
}

export interface ContentSegment {
  type: SegmentType;
  content: string;
  /** Tool name or code language, when applicable */
  label?: string;
  /** Structured tool call data from the API, when available */
  toolCall?: ToolCall;
}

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
  "Tool|Read|Write|Edit|Patch|Bash|Glob|Grep|Other|TaskCreate|TaskUpdate|TaskGet|TaskList|Task|Agent|Skill|" +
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

const TOOL_RE = new RegExp(`\\[(${TOOL_NAMES})([^\\]]*)\\]([\\s\\S]*?)(?=\\n\\[|\\n\\n|$)`, "g");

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

interface Match {
  start: number;
  end: number;
  segment: ContentSegment;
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

function countBackticks(text: string, pos: number): number {
  let end = pos;
  while (end < text.length && text[end] === "`") end++;
  return end - pos;
}

function closingFence(
  text: string,
  contentStart: number,
  fenceLen: number,
): { contentEnd: number; end: number } | undefined {
  let pos = contentStart;
  while (pos < text.length) {
    const tickStart = text.indexOf("`", pos);
    if (tickStart < 0) return undefined;
    const lineStart = text.lastIndexOf("\n", tickStart - 1) + 1;
    const nextLineStart = text.indexOf("\n", tickStart);
    const lineEnd = nextLineStart >= 0 ? nextLineStart : text.length;

    const tickCount = countBackticks(text, tickStart);
    const rest = text.slice(tickStart + tickCount, lineEnd);
    if (tickCount >= fenceLen && atFenceLineStart(text, tickStart) && /^[ \t]*$/.test(rest)) {
      return { contentEnd: lineStart, end: lineEnd };
    }

    pos = tickStart + tickCount;
  }
  return undefined;
}

function codeBlockMatches(text: string): Match[] {
  const matches: Match[] = [];
  let pos = 0;

  while (pos < text.length) {
    const start = text.indexOf("```", pos);
    if (start < 0) break;

    if (!atFenceLineStart(text, start)) {
      pos = start + 1;
      continue;
    }

    const fenceLen = countBackticks(text, start);
    const infoStart = start + fenceLen;
    const lineEnd = text.indexOf("\n", infoStart);
    if (lineEnd < 0) break;

    const info = text.slice(infoStart, lineEnd);
    if (info.includes("`")) {
      pos = infoStart;
      continue;
    }

    const contentStart = lineEnd + 1;
    const close = closingFence(text, contentStart, fenceLen);
    if (close === undefined) {
      pos = infoStart;
      continue;
    }

    matches.push({
      start,
      end: close.end,
      segment: {
        type: "code",
        content: text.slice(contentStart, close.contentEnd),
        label: info.trim() || undefined,
      },
    });
    pos = close.end;
  }

  return matches;
}

function extractMatches(text: string, parseTools = true, foldHarness = false): Match[] {
  const matches: Match[] = [];

  // Pre-compute inline code spans so we can skip
  // false-positive marker matches inside backtick-quoted
  // text (e.g. `` `[Thinking]` `` in prose).
  const codeSpans = scanInlineCodeSpans(text);
  const codeBlocks = codeBlockMatches(text);

  // Folded envelopes first, so markers inside their bodies stay folded.
  if (foldHarness) matches.push(...foldedXmlMatches(text, codeSpans));

  // Marked blocks (explicit [/Thinking] delimiters)
  for (const m of text.matchAll(THINKING_MARKED_RE)) {
    if (insideInlineCode(m.index!, codeSpans)) continue;
    matches.push({
      start: m.index!,
      end: m.index! + m[0].length,
      segment: {
        type: "thinking",
        content: (m[1] ?? "").trim(),
      },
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
      segment: {
        type: "thinking",
        content: (m[1] ?? "").trim(),
      },
    });
  }

  // Skill blocks
  for (const m of text.matchAll(SKILL_RE)) {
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

  for (const m of codeBlocks) {
    const idx = m.start;
    const insideOther = matches.some((o) => idx >= o.start && idx < o.end);
    if (insideOther) continue;

    matches.push(m);
  }

  return matches;
}

function resolveOverlaps(matches: Match[]): Match[] {
  matches.sort((a, b) => a.start - b.start);
  const deduped: Match[] = [];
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
  foldHarness = false,
): ContentSegment[] {
  if (!text) return [];

  const cacheKey =
    messageId !== undefined
      ? `${hasToolUse ? "t" : "n"}${foldHarness ? "f" : ""}:${messageId}:${contentLength ?? text.length}`
      : undefined;

  if (cacheKey) {
    const cached = segmentCache.get(cacheKey);
    if (cached) return cached;
  }

  const matches = extractMatches(text, hasToolUse, foldHarness);

  if (matches.length === 0) {
    const onlyText: ContentSegment[] = [{ type: "text", content: text.trimEnd() }];
    if (cacheKey) segmentCache.set(cacheKey, onlyText);
    return onlyText;
  }

  const deduped = resolveOverlaps(matches);
  const segments = mergeThinking(buildSegments(text, deduped));

  if (cacheKey) segmentCache.set(cacheKey, segments);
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
  const role: "user" | "assistant" = msg.role === "user" ? "user" : "assistant";
  const segs = enrichSegments(
    parseContent(msg.content, msg.has_tool_use, msg.id, msg.content_length, msg.role === "user"),
    msg.tool_calls,
  );
  // Empty messages (e.g. initial assistant streaming state) should
  // remain visible when their role is not filtered out.
  if (segs.length === 0) return isVisible(role);
  return segs.some((s) => {
    if (s.type === "text") return isVisible(role);
    if (s.type === "skill") return isVisible(role);
    if (s.type === "xml-fold") return isVisible("system");
    return isVisible(s.type);
  });
}
