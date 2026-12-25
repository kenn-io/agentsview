/**
 * Turns a session's first-prompt preview into one line of styled runs for the
 * sidebar title. The row is a link, so this never produces HTML: it returns
 * plain text runs with bold, italic, inline-code, and skill-chip styling, and
 * the component renders them as text nodes.
 *
 * marked would emit HTML and follows CommonMark's intraword rules, which bold
 * `__init__.py`, italicize `2*3*4`, and read `Promise<void>` as a tag, so a
 * small splitter that keeps those as typed fits a one-line title better.
 */

export type TitleRun =
  | { kind: "text"; text: string; bold: boolean; italic: boolean }
  | { kind: "code"; text: string }
  /** A skill or command chip, shown as typed (`$review`, `/review-pr`). */
  | { kind: "skill"; token: string };

/** Parsers cut first-message previews to 300 runes and append "..."
 * (`truncate` in internal/parser/claude.go). They keep whole characters, so a
 * cut preview can end an emoji short of 300. */
const PREVIEW_LIMIT_RUNES = 300;
const CUT_SUFFIX = "...";
const ELLIPSIS = "…";

/** Reports whether a stored first message was cut at the server's length limit. */
export function isCutPreview(raw: string | null | undefined): boolean {
  if (!raw?.endsWith(CUT_SUFFIX)) return false;
  const kept = Array.from(raw).length - CUT_SUFFIX.length;
  return kept > PREVIEW_LIMIT_RUNES - 10 && kept <= PREVIEW_LIMIT_RUNES;
}

/** The title as plain text, for hover titles and screen readers. */
export function titleRunsText(runs: readonly TitleRun[]): string {
  return runs.map((run) => (run.kind === "skill" ? run.token : run.text)).join("");
}

// Only a message that opens with a command envelope is a command; a prompt
// that quotes the tags is prose.
const COMMAND_ENVELOPE_RE = /^\s*<command-(?:message|name)>/;
const COMMAND_NAME_RE = /<command-name>\s*\/?([^<\s]+)\s*<\/command-name>/;
// The preview can cut through the arguments, leaving no closing tag.
const COMMAND_ARGS_RE = /<command-args>([\s\S]*?)(?:<\/command-args>|$)/;
// A line holding only a fence marker and its info string. Parsers flatten
// newlines, so a stored preview usually keeps its fences inline, where
// parseCodeSpans handles them.
const FENCE_LINE_RE = /^\s*(?:`{3,}|~{3,})[\w+-]*\s*$/;
const FENCE_INFO_RE = /^[\w+-]*/;
const BLOCK_MARKER_RE = /^\s*(?:#{1,6}\s+|>\s?|[-*+]\s+|\d{1,9}[.)]\s+|\[[ xX]\]\s+)/;
const AUTOLINK_RE = /<((?:https?|mailto):[^\s<>]+)>/g;
const CLOSING_TAG_RE = /<\/[A-Za-z][\w:.-]*\s*>/g;
// A tag right after a word (`Promise<void>`) is a type parameter, not a wrapper.
const OPENING_TAG_RE = /(?<![\p{L}\p{N}_])<[A-Za-z][\w:.-]*(?:\s[^<>]*)?\/?>/gu;
const COMMENT_MARKER_RE = /<!--|-->/g;
// An unclosed tag the cut left at the end of the preview.
const TRAILING_PARTIAL_TAG_RE = /<\/?[A-Za-z!][^<>]*$/;
// A label may hold an image, as in a linked badge: `[![CI](badge.svg)](url)`.
const LINK_RE =
  /!?\[((?:!\[[^\]]*\]\([^()\s]*\)|[^\]])*)\](?:\(([^()\s]*(?:\s+"[^"]*")?)\)|\[[^\]]*\])/y;
// Codex skills: `$skill` or `$plugin:skill`, lowercase like the names it writes.
const SKILL_RE =
  /(^|[\s([{"'])\$([a-z][a-z0-9_-]*(?::[a-z0-9][a-z0-9_-]*)?)(?=$|[\s.,;:!?)\]}"'])/g;
// Code spans and unmatched backtick runs stand in the text as one
// private-use character each, so links and emphasis can wrap them and
// nothing inside them is parsed as Markdown.
const TOKEN_BASE = 0xe000;
const TOKEN_CHARS_RE = /[-]/g;
const TOKEN_SPLIT_RE = /([-])/;
const WORD_CHAR_RE = /[\p{L}\p{N}]/u;
const PUNCT_RE = /[.,;:!?)\]}"']/;

interface Style {
  bold: boolean;
  italic: boolean;
}

type Piece = TitleRun | { kind: "stray"; text: string; style: Style };
type Token = { kind: "code"; text: string } | { kind: "stray"; text: string };

export function parseSessionTitle(input: string, options: { cut?: boolean } = {}): TitleRun[] {
  const cut = options.cut === true;
  let text = cut && input.endsWith(CUT_SUFFIX) ? input.slice(0, -CUT_SUFFIX.length) : input;

  const pieces: Piece[] = [];
  const command = COMMAND_ENVELOPE_RE.test(text) ? COMMAND_NAME_RE.exec(text) : null;
  if (command) {
    pieces.push({ kind: "skill", token: `/${command[1]!}` });
    const args = COMMAND_ARGS_RE.exec(text)?.[1]?.trim() ?? "";
    text = args;
  }

  if (cut) text = dropPartialWord(text);
  text = flattenBlocks(text);
  // A space keeps the chip apart from its arguments in the plain-text title.
  const { text: body, tokens } = parseCodeSpans(command && text ? ` ${text}` : text);
  parseInline(stripTags(body), { bold: false, italic: false }, pieces, tokens);

  let runs = cut
    ? pieces.filter((piece): piece is TitleRun => piece.kind !== "stray")
    : pieces.map((piece): TitleRun =>
        piece.kind === "stray" ? { kind: "text", text: piece.text, ...piece.style } : piece,
      );
  runs = tidy(runs);
  if (cut) {
    const last = runs.at(-1);
    if (last?.kind === "text") last.text += ELLIPSIS;
    else runs.push({ kind: "text", text: ELLIPSIS, bold: false, italic: false });
  }
  return runs;
}

/** Ends a cut preview at its last whole word, dropping a half-written tag. */
function dropPartialWord(text: string): string {
  const withoutTag = text.replace(TRAILING_PARTIAL_TAG_RE, "");
  const lastSpace = withoutTag.search(/\s\S*$/);
  if (lastSpace <= 0 || !withoutTag.slice(0, lastSpace).trim()) return withoutTag;
  return withoutTag.slice(0, lastSpace);
}

/** Joins lines and drops heading, quote, list, and fence markers so every
 * title has the same size and reads as one line. */
function flattenBlocks(text: string): string {
  return text
    .split(/\r?\n/)
    .filter((line) => !FENCE_LINE_RE.test(line))
    .map((line) => {
      let rest = line;
      for (
        let next = rest.replace(BLOCK_MARKER_RE, "");
        next !== rest;
        next = rest.replace(BLOCK_MARKER_RE, "")
      ) {
        rest = next;
      }
      return rest.trim();
    })
    .filter(Boolean)
    .join(" ");
}

/** Replaces each code span and unmatched backtick run with a token
 * character. An unmatched fence (three or more backticks, as in a preview
 * the parsers flattened or cut) is dropped with its info string, and the
 * code after it stays. */
function parseCodeSpans(input: string): { text: string; tokens: Token[] } {
  const text = input.replace(TOKEN_CHARS_RE, "");
  const tokens: Token[] = [];
  let out = "";
  let i = 0;
  while (i < text.length) {
    if (text[i] !== "`") {
      out += text[i];
      i++;
      continue;
    }
    const run = /^`+/.exec(text.slice(i))![0];
    const close = findBacktickClose(text, i + run.length, run.length);
    if (close < 0 && run.length >= 3) {
      i += run.length + FENCE_INFO_RE.exec(text.slice(i + run.length))![0].length;
      out += " ";
      continue;
    }
    if (close < 0) {
      tokens.push({ kind: "stray", text: run });
      i += run.length;
    } else {
      let body = text.slice(i + run.length, close);
      // A flattened fenced block keeps its info string right after the marker.
      if (run.length >= 3) body = body.replace(/^[\w+-]+(?=\s)/, "");
      i = close + run.length;
      if (!body.trim()) continue;
      tokens.push({ kind: "code", text: /^ .*\S.* $/.test(body) ? body.slice(1, -1) : body });
    }
    out += String.fromCharCode(TOKEN_BASE + tokens.length - 1);
  }
  return { text: out, tokens };
}

function findBacktickClose(text: string, from: number, length: number): number {
  for (let i = from; i < text.length;) {
    if (text[i] !== "`") {
      i++;
      continue;
    }
    const run = /^`+/.exec(text.slice(i))![0];
    if (run.length === length) return i;
    i += run.length;
  }
  return -1;
}

function stripTags(text: string): string {
  return text
    .replace(COMMENT_MARKER_RE, " ")
    .replace(AUTOLINK_RE, "$1")
    .replace(CLOSING_TAG_RE, " ")
    .replace(OPENING_TAG_RE, " ");
}

function parseInline(text: string, style: Style, out: Piece[], tokens: Token[]): void {
  let buffer = "";
  const flush = () => {
    if (buffer) pushText(buffer, style, out, tokens);
    buffer = "";
  };
  let i = 0;
  while (i < text.length) {
    const ch = text[i]!;
    if (ch === "*" || ch === "_") {
      const width = text[i + 1] !== ch ? 1 : text[i + 2] === ch ? 3 : 2;
      const delim = ch.repeat(width);
      if (canOpen(text, i, delim)) {
        const close = findEmphasisClose(text, i + delim.length, delim);
        flush();
        if (close < 0) {
          out.push({ kind: "stray", text: delim, style });
        } else {
          const inner = {
            bold: style.bold || width >= 2,
            italic: style.italic || width !== 2,
          };
          parseInline(text.slice(i + delim.length, close), inner, out, tokens);
        }
        i = close < 0 ? i + delim.length : close + delim.length;
        continue;
      }
      buffer += delim;
      i += delim.length;
      continue;
    }
    if (ch === "[" || (ch === "!" && text[i + 1] === "[")) {
      LINK_RE.lastIndex = i;
      const link = LINK_RE.exec(text);
      if (link) {
        // The recursive parse below reuses LINK_RE and resets its lastIndex.
        const end = LINK_RE.lastIndex;
        flush();
        parseInline(link[1]!, style, out, tokens);
        i = end;
        continue;
      }
      if (ch === "[" && !text.includes("]", i + 1)) {
        flush();
        out.push({ kind: "stray", text: ch, style });
        i++;
        continue;
      }
    }
    buffer += ch;
    i++;
  }
  flush();
}

/** An emphasis opener starts a word: nothing word-like before it and a
 * non-space after it, so `snake_case` and `2*3*4` stay as typed. */
function canOpen(text: string, i: number, delim: string): boolean {
  const before = text[i - 1];
  const after = text[i + delim.length];
  if (before !== undefined && (WORD_CHAR_RE.test(before) || before === delim[0])) return false;
  return after !== undefined && !/\s/.test(after) && after !== delim[0];
}

/** A closer ends a word: no space before it and a word boundary after it.
 * Punctuation counts as a boundary only when no word follows it, so the
 * closing `__` in `__init__.py` does not end a bold span. */
function findEmphasisClose(text: string, from: number, delim: string): number {
  for (let k = text.indexOf(delim, from); k >= 0; k = text.indexOf(delim, k + 1)) {
    if (k === from) continue;
    const before = text[k - 1]!;
    const after = text[k + delim.length];
    if (/\s/.test(before) || before === delim[0] || after === delim[0]) continue;
    if (after === undefined || /\s/.test(after)) return k;
    if (PUNCT_RE.test(after)) {
      const next = text[k + delim.length + 1];
      if (next === undefined || !WORD_CHAR_RE.test(next)) return k;
    }
  }
  return -1;
}

function pushText(text: string, style: Style, out: Piece[], tokens: Token[]): void {
  for (const part of text.split(TOKEN_SPLIT_RE)) {
    const token = part.length === 1 ? tokens[part.charCodeAt(0) - TOKEN_BASE] : undefined;
    if (token?.kind === "code") out.push(token);
    else if (token) out.push({ kind: "stray", text: token.text, style });
    else if (part) pushSkills(part, style, out);
  }
}

function pushSkills(text: string, style: Style, out: Piece[]): void {
  let last = 0;
  for (const match of text.matchAll(SKILL_RE)) {
    const start = match.index + match[1]!.length;
    if (start > last) out.push({ kind: "text", text: text.slice(last, start), ...style });
    const token = `$${match[2]!}`;
    out.push({ kind: "skill", token });
    last = start + token.length;
  }
  if (last < text.length) out.push({ kind: "text", text: text.slice(last), ...style });
}

/** Collapses whitespace, trims the line's ends, and merges neighbouring runs
 * that share a style. */
function tidy(runs: TitleRun[]): TitleRun[] {
  const merged: TitleRun[] = [];
  for (const run of runs) {
    if (run.kind !== "text") {
      merged.push(run.kind === "code" ? { ...run, text: run.text.replace(/\s+/g, " ") } : run);
      continue;
    }
    const text = run.text.replace(/\s+/g, " ");
    const prev = merged.at(-1);
    if (prev?.kind === "text" && prev.bold === run.bold && prev.italic === run.italic) {
      prev.text += text;
    } else {
      merged.push({ ...run, text });
    }
  }
  // Drop a doubled space where a run boundary meets whitespace on both sides.
  for (let i = 1; i < merged.length; i++) {
    const prev = merged[i - 1]!;
    const run = merged[i]!;
    if (
      prev.kind === "text" &&
      run.kind === "text" &&
      prev.text.endsWith(" ") &&
      run.text.startsWith(" ")
    ) {
      run.text = run.text.slice(1);
    }
  }
  const first = merged[0];
  if (first?.kind === "text") first.text = first.text.trimStart();
  const last = merged.at(-1);
  if (last?.kind === "text") last.text = last.text.trimEnd();
  return merged.filter((run) => run.kind !== "text" || run.text !== "");
}
