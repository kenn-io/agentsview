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
  | { kind: "skill"; name: string; token: string };

/** Parsers cut first-message previews to 300 runes and append "..."
 * (`truncate` in internal/parser/claude.go). */
const PREVIEW_LIMIT_RUNES = 300;
const CUT_SUFFIX = "...";
const ELLIPSIS = "…";

/** Reports whether a stored first message was cut at the server's length limit. */
export function isCutPreview(raw: string | null | undefined): boolean {
  if (!raw?.endsWith(CUT_SUFFIX)) return false;
  return Array.from(raw).length === PREVIEW_LIMIT_RUNES + CUT_SUFFIX.length;
}

/** The title as plain text, for hover titles and screen readers. */
export function titleRunsText(runs: readonly TitleRun[]): string {
  return runs.map((run) => (run.kind === "skill" ? run.token : run.text)).join("");
}

const COMMAND_NAME_RE = /<command-name>\s*\/?([^<\s]+)\s*<\/command-name>/;
// The preview can cut through the arguments, leaving no closing tag.
const COMMAND_ARGS_RE = /<command-args>([\s\S]*?)(?:<\/command-args>|$)/;
const FENCE_LINE_RE = /^\s*(?:`{3,}|~{3,})[^`]*$/;
const BLOCK_MARKER_RE = /^\s*(?:#{1,6}\s+|>\s?|[-*+]\s+|\d{1,9}[.)]\s+|\[[ xX]\]\s+)/;
const AUTOLINK_RE = /<((?:https?|mailto):[^\s<>]+)>/g;
const CLOSING_TAG_RE = /<\/[A-Za-z][\w:.-]*\s*>/g;
// A tag right after a word (`Promise<void>`) is a type parameter, not a wrapper.
const OPENING_TAG_RE = /(?<![\p{L}\p{N}_])<[A-Za-z][\w:.-]*(?:\s[^<>]*)?\/?>/gu;
const COMMENT_MARKER_RE = /<!--|-->/g;
// An unclosed tag the cut left at the end of the preview.
const TRAILING_PARTIAL_TAG_RE = /<\/?[A-Za-z!][^<>]*$/;
const LINK_RE = /!?\[([^\]]*)\](?:\(([^()\s]*(?:\s+"[^"]*")?)\)|\[[^\]]*\])/y;
// Codex skills: `$skill` or `$plugin:skill`, lowercase like the names it writes.
const SKILL_RE =
  /(^|[\s([{"'])\$([a-z][a-z0-9_-]*(?::[a-z0-9][a-z0-9_-]*)?)(?=$|[\s.,;:!?)\]}"'])/g;
const WORD_CHAR_RE = /[\p{L}\p{N}]/u;
const PUNCT_RE = /[.,;:!?)\]}"']/;

interface Style {
  bold: boolean;
  italic: boolean;
}

type Piece = TitleRun | { kind: "stray"; text: string; style: Style };

export function parseSessionTitle(input: string, options: { cut?: boolean } = {}): TitleRun[] {
  const cut = options.cut === true;
  let text = cut && input.endsWith(CUT_SUFFIX) ? input.slice(0, -CUT_SUFFIX.length) : input;

  const pieces: Piece[] = [];
  const command = COMMAND_NAME_RE.exec(text);
  if (command) {
    const name = command[1]!;
    pieces.push({ kind: "skill", name, token: `/${name}` });
    const args = COMMAND_ARGS_RE.exec(text)?.[1]?.trim() ?? "";
    text = args;
  }

  if (cut) text = dropPartialWord(text);
  text = flattenBlocks(text);
  // A space keeps the chip apart from its arguments in the plain-text title.
  pieces.push(...parseSegments(command && text ? ` ${text}` : text));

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

/** Splits out code spans, then strips tags and parses inline styling in the
 * text between them. */
function parseSegments(text: string): Piece[] {
  const pieces: Piece[] = [];
  const plain = { bold: false, italic: false };
  let start = 0;
  let i = 0;
  while (i < text.length) {
    if (text[i] !== "`") {
      i++;
      continue;
    }
    const run = /^`+/.exec(text.slice(i))![0];
    const close = findBacktickClose(text, i + run.length, run.length);
    if (close < 0) {
      parseInline(stripTags(text.slice(start, i)), plain, pieces);
      pieces.push({ kind: "stray", text: run, style: plain });
      i += run.length;
      start = i;
      continue;
    }
    parseInline(stripTags(text.slice(start, i)), plain, pieces);
    const body = text.slice(i + run.length, close);
    const code = /^ .*\S.* $/.test(body) ? body.slice(1, -1) : body;
    if (code.trim()) pieces.push({ kind: "code", text: code });
    i = close + run.length;
    start = i;
  }
  parseInline(stripTags(text.slice(start)), plain, pieces);
  return pieces;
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

function parseInline(text: string, style: Style, out: Piece[]): void {
  let buffer = "";
  const flush = () => {
    if (buffer) pushText(buffer, style, out);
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
          parseInline(text.slice(i + delim.length, close), inner, out);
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
        flush();
        parseInline(link[1]!, style, out);
        i = LINK_RE.lastIndex;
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

function pushText(text: string, style: Style, out: Piece[]): void {
  let last = 0;
  for (const match of text.matchAll(SKILL_RE)) {
    const start = match.index + match[1]!.length;
    if (start > last) out.push({ kind: "text", text: text.slice(last, start), ...style });
    const name = match[2]!;
    out.push({ kind: "skill", name, token: `$${name}` });
    last = start + name.length + 1;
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
