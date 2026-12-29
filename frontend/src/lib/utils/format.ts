import { formatCount as kitFormatCount } from "@kenn-io/kit-ui/utils/format";
import { formatDateTime, getLocale, m } from "../i18n/index.js";
import { createOccurrenceMatcher, prepareSearchText } from "../search/dom-text.js";
export { formatMoney as formatCost } from "../money.js";

// Note kit-ui keeps `truncate` in its time module, not format. `formatNumber`
// is for numbers that are not counts, such as turn ordinals; counts use
// `formatCount`.
export { formatNumber } from "@kenn-io/kit-ui/utils/format";
export { truncate } from "@kenn-io/kit-ui/utils/time";

/**
 * The app's one format for counts and token totals, in the app language.
 * Below 1,000 the plain number ("516"); from 1,000 the compact form with
 * exactly one decimal ("7.9K", "18.0K", "1.0M"), so a column of counts
 * lines up and never mixes full and compact forms.
 */
export function formatCount(value: number): string {
  return kitFormatCount(value, getLocale());
}

const fullCountFormats = new Map<string, Intl.NumberFormat>();

/** A count written out in full with the app language's digit grouping
 * ("1,284"), for small inline counts where the exact number matters. */
export function formatFullCount(value: number): string {
  const locale = getLocale();
  let format = fullCountFormats.get(locale);
  if (!format) {
    format = new Intl.NumberFormat(locale, { maximumFractionDigits: 0 });
    fullCountFormats.set(locale, format);
  }
  return format.format(value);
}

const MINUTE = 60;
const HOUR = 3600;
const DAY = 86400;
const WEEK = 604800;

/** Formats an ISO timestamp as a human-friendly relative time */
export function formatRelativeTime(
  isoString: string | null | undefined,
  alwaysShowYear = false,
): string {
  if (!isoString) return "—";
  if (alwaysShowYear) return formatTimestamp(isoString, true);

  const date = new Date(isoString);
  const diffSec = Math.floor((Date.now() - date.getTime()) / 1000);

  if (diffSec < MINUTE) return m.shared_relative_just_now();
  if (diffSec < HOUR) {
    return m.shared_relative_minutes_ago({
      count: Math.floor(diffSec / MINUTE),
    });
  }
  if (diffSec < DAY) {
    return m.shared_relative_hours_ago({
      count: Math.floor(diffSec / HOUR),
    });
  }
  if (diffSec < WEEK) {
    return m.shared_relative_days_ago({
      count: Math.floor(diffSec / DAY),
    });
  }

  return formatDateTime(date, {
    month: "short",
    day: "numeric",
  });
}

/** Formats an ISO timestamp as a readable date/time string */
export function formatTimestamp(isoString: string | null | undefined, showYear = false): string {
  if (!isoString) return "—";
  const d = new Date(isoString);
  return formatDateTime(d, {
    year: showYear ? "numeric" : undefined,
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

/** Formats an agent name for display */
export function formatAgentName(agent: string | null | undefined): string {
  if (!agent) return "Unknown";
  // Capitalize first letter
  return agent.charAt(0).toUpperCase() + agent.slice(1);
}

export function formatTokenUsage(
  contextTokens: number,
  hasContextTokens: boolean,
  outputTokens: number,
  hasOutputTokens: boolean,
): string | null {
  if (!hasContextTokens && !hasOutputTokens) return null;

  const contextLabel = hasContextTokens ? `${formatCount(contextTokens)} ctx` : "— ctx";
  const outputLabel = hasOutputTokens ? `${formatCount(outputTokens)} out` : "— out";

  return `${contextLabel} / ${outputLabel}`;
}

let nonceCounter = 0;

/** Reset the nonce counter. Exported for testing only. */
export function _resetNonceCounter(value = 0): void {
  nonceCounter = value;
}

export interface HighlightSegment {
  text: string;
  match: boolean;
}

// Mirrors rewritePhrase in internal/db/search_filter.go.
const searchPhrase = /"(?:[^"]|"")*"|[“„]([^“”„]*)[”“]|«([^«»]*)»|"[^"]*$/g;
const leadingPhrase = new RegExp(`^(?:${searchPhrase.source})(?:\\s|$)`);

/**
 * Split plain snippet text into segments, flagging occurrences, ignoring case
 * and accents, of the query's words (two or more characters). Used to
 * emphasize matches when a backend returns snippets without <mark> tags.
 */
/**
 * Split a search query into terms the way the backend does (see
 * PrepareFTSQuery and FTSTerms in internal/db/searchdb/search.go): a query that starts
 * with a double quote or a standalone “…” or «…» phrase uses FTS syntax, where quoted runs are single terms and
 * a doubled quote inside one is a literal quote; any other query is literal
 * whitespace-separated words, quotes included.
 */
export function searchTerms(raw: string): string[] {
  let query = raw.trim();
  if (leadingPhrase.test(query)) {
    query = query.replace(searchPhrase, (phrase, curly?: string, angled?: string) => {
      const inner = curly ?? angled?.trim();
      return inner === undefined ? phrase : `"${inner.replaceAll('"', '""')}"`;
    });
  }
  if (!query.startsWith('"')) return query.split(/\s+/).filter(Boolean);
  const terms: string[] = [];
  let current = "";
  let inQuote = false;
  let hasTerm = false;
  for (let i = 0; i < query.length; i++) {
    const c = query[i]!;
    if (c === '"') {
      if (inQuote && query[i + 1] === '"') {
        current += '"';
        hasTerm = true;
        i++;
        continue;
      }
      inQuote = !inQuote;
      hasTerm = true;
    } else if (!inQuote && (c === " " || c === "\t" || c === "\n" || c === "\r")) {
      // FTSTerms splits only on ASCII space, tab, newline, and return here.
      if (hasTerm) terms.push(current);
      current = "";
      hasTerm = false;
    } else {
      current += c;
      hasTerm = true;
    }
  }
  if (hasTerm) terms.push(current);
  return terms;
}

export function highlightTerms(text: string, query: string): HighlightSegment[] {
  const terms = [...new Set(searchTerms(query).filter((term) => term.length >= 2))];
  if (terms.length === 0 || text === "") return [{ text, match: false }];
  const prepared = prepareSearchText(text);
  const found = terms
    .flatMap((term) => createOccurrenceMatcher(term)(prepared))
    .sort((a, b) => a.start - b.start);
  const spans: { start: number; end: number }[] = [];
  for (const { start, end } of found) {
    const open = spans.at(-1);
    if (open && start < open.end) open.end = Math.max(open.end, end);
    else spans.push({ start, end });
  }
  const segments: HighlightSegment[] = [];
  let last = 0;
  for (const { start, end } of spans) {
    if (start > last) segments.push({ text: text.slice(last, start), match: false });
    segments.push({ text: text.slice(start, end), match: true });
    last = end;
  }
  if (last < text.length) segments.push({ text: text.slice(last), match: false });
  return segments;
}

/** Characters kept before a snippet's first match; a phone line fits about twice this. */
const SNIPPET_LEAD_IN = 24;
const graphemeSegmenter = new Intl.Segmenter(undefined, { granularity: "grapheme" });

/**
 * Cut the text before a snippet's first match to its last few words, so a
 * one-line snippet still shows the match.
 */
export function shortenLeadIn(leadIn: string): string {
  const chars = Array.from(
    graphemeSegmenter.segment(leadIn.replace(/\s+/g, " ")),
    (s) => s.segment,
  );
  if (chars.length <= SNIPPET_LEAD_IN) return leadIn;
  const tail = chars.slice(-SNIPPET_LEAD_IN).join("");
  return "..." + tail.replace(/^\S* (?=\S)/, "");
}

/**
 * Sanitize an HTML snippet from FTS search results.
 * Only allows <mark> tags for highlighting; strips everything else.
 */
export function sanitizeSnippet(html: string): string {
  let nonce: string;
  do {
    nonce = `\x00${(nonceCounter++).toString(36)}\x00`;
  } while (html.includes(nonce));

  const OPEN = `${nonce}O${nonce}`;
  const CLOSE = `${nonce}C${nonce}`;

  return html
    .replace(/<mark>/gi, OPEN)
    .replace(/<\/mark>/gi, CLOSE)
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replaceAll(OPEN, "<mark>")
    .replaceAll(CLOSE, "</mark>");
}
