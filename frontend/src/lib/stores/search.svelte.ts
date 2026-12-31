import { debounce, Setting } from "@kenn-io/kit-ui";
import { SearchService } from "../api/generated/index.js";
import { ApiError, getServerUrl, isAbortError, isTransient } from "../api/runtime.js";
import type { DbSearchResult as SearchResult } from "../api/generated/index.js";
import type { GetApiV1SearchParams } from "../api/generated/models/getApiV1SearchParams.js";
import { resolveRange, type RangeSelection } from "../components/shared/rangeSelection.js";
import { oneOf } from "../utils/settings.js";
import { reportErrorShown, reportTelemetry } from "../utils/telemetry.js";

export type SearchMode = "fulltext" | "semantic" | "hybrid";
export type SearchSort = "relevance" | "recency";
export type SnippetFormat = "highlighted-html" | "plain-text";

export interface PaletteSearchResult {
  session_id: string;
  project: string;
  agent: string;
  name?: string;
  ordinal: number;
  timestamp: string;
  snippet: string;
  rank: number;
  snippetFormat: SnippetFormat;
}

/** The palette's state when it closed on a picked result. */
export interface RetainedSearch {
  query: string;
  project: string;
  selectedIndex: number;
}

export interface SearchFailure {
  detail: string | null;
  kind: "generic" | "timeout" | "semantic-unavailable";
}

interface ContentSearchMatch {
  session_id: string;
  project: string;
  agent: string;
  ordinal: number;
  timestamp: string;
  snippet: string;
  score?: number;
}

export const SEARCH_MODE_STORAGE_KEY = "agentsview-search-mode";
const SEARCH_DEBOUNCE_MS = 300;
const PALETTE_RESULT_LIMIT = 30;
const CONTENT_SEARCH_LIMIT = 120;
const SEARCH_MODES: readonly SearchMode[] = ["fulltext", "semantic", "hybrid"];
// Two characters can form a whole word in unspaced text, such as 消融 or ดี.
const UNSPACED_TEXT =
  /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\p{Script=Hangul}\p{Script=Thai}\p{Script=Lao}\p{Script=Khmer}\p{Script=Myanmar}]/u;

// A short query matches so much of an archive that ranking it is slow.
function isShortQuery(query: string): boolean {
  const trimmed = query.trim();
  const length = Array.from(trimmed).length;
  return length > 0 && length <= (UNSPACED_TEXT.test(trimmed) ? 1 : 2);
}

function normalizeFullText(results: SearchResult[]): PaletteSearchResult[] {
  return results.map((result) => ({
    session_id: result.session_id,
    project: result.project,
    agent: result.agent,
    name: result.name || undefined,
    ordinal: result.ordinal,
    timestamp: result.session_ended_at,
    snippet: result.snippet,
    rank: result.rank,
    snippetFormat: "highlighted-html",
  }));
}

function normalizeContent(matches: ContentSearchMatch[]): PaletteSearchResult[] {
  const seenSessions = new Set<string>();
  const results: PaletteSearchResult[] = [];

  for (const [index, match] of matches.entries()) {
    if (seenSessions.has(match.session_id)) continue;
    seenSessions.add(match.session_id);
    results.push({
      session_id: match.session_id,
      project: match.project,
      agent: match.agent,
      ordinal: match.ordinal,
      timestamp: match.timestamp,
      snippet: match.snippet,
      rank: match.score ?? index,
      snippetFormat: "plain-text",
    });
    if (results.length === PALETTE_RESULT_LIMIT) break;
  }

  return results;
}

function errorDetail(error: unknown): string | null {
  if (error instanceof ApiError || error instanceof Error) {
    return error.message || null;
  }
  return null;
}

function isTimeoutDetail(detail: string | null): boolean {
  return detail !== null && /(?:timed out|timeout|deadline exceeded)/i.test(detail);
}

// failureKind classifies semantic/hybrid failures the palette can act on.
// A 501 means semantic search is not serving on this daemon (vector config
// disabled, or no index built yet) — the palette renders setup guidance for
// it instead of the raw backend error string.
function failureKind(
  mode: SearchMode,
  error: unknown,
  detail: string | null,
): SearchFailure["kind"] {
  if (mode === "fulltext") return "generic";
  if (error instanceof ApiError && error.status === 501) {
    return "semantic-unavailable";
  }
  return isTimeoutDetail(detail) ? "timeout" : "generic";
}

/** Retries one transient failure, unless another tab selected a different server meanwhile. */
async function searchFullText(params: GetApiV1SearchParams, signal: AbortSignal) {
  const server = getServerUrl();
  try {
    return await SearchService.getApiV1Search(params, { signal });
  } catch (error: unknown) {
    if ((error instanceof ApiError && error.status === 501) || !isTransient(error)) throw error;
    await new Promise((resolve) => setTimeout(resolve, 300));
    if (getServerUrl() !== server) throw error;
    return SearchService.getApiV1Search(params, { signal });
  }
}

export class SearchStore {
  query: string = $state("");
  project: string = $state("");
  // The chosen order. effectiveSort is what a search sends.
  sort: SearchSort = $state("relevance");
  mode: SearchMode = $state("fulltext");
  range: RangeSelection = $state({ mode: "relative", days: 0 });
  results: PaletteSearchResult[] = $state([]);
  isSearching: boolean = $state(false);
  next = $state(0);
  isLoadingMore = $state(false);
  moreFailed = $state(false);
  note: string | null = $state(null);
  error: SearchFailure | null = $state(null);
  // Keep relative date bounds and the selected archive fixed across pages.
  private firstPage: { params: GetApiV1SearchParams; server: string } | null = null;
  // Telemetry counts per palette open: search_run once per mode, and search_empty
  // once when the open ends on an accepted empty result. endSession() closes it.
  private reportedModes = new Set<SearchMode>();
  private endedEmpty = false;

  private modeSetting = new Setting<SearchMode>(
    SEARCH_MODE_STORAGE_KEY,
    "fulltext",
    oneOf(SEARCH_MODES),
  );
  private abortController: AbortController | null = null;
  private requestVersion = 0;
  // A query waiting out the debounce, which has no request in flight yet.
  private queued = false;
  // Set by retain() and taken by the next palette open through restore().
  private retained: RetainedSearch | null = null;
  // The retained results belong to an earlier query than the retained one.
  private retainedStale = false;
  private includeAutomated = false;

  private debouncedSearch = debounce((query: string, project: string) => {
    this.queued = false;
    void this.executeSearch(query, project);
  }, SEARCH_DEBOUNCE_MS);

  constructor() {
    this.mode = this.modeSetting.value;
  }

  /** Short queries list the newest matches first, whatever the chosen order. */
  get sortForced(): boolean {
    return isShortQuery(this.query);
  }

  get effectiveSort(): SearchSort {
    return this.sortForced ? "recency" : this.sort;
  }

  search(query: string, project?: string) {
    this.query = query;
    if (project !== undefined) this.project = project;

    this.cancelInFlight();
    this.clearContinuation();
    if (!query.trim()) {
      this.cancelQueued();
      this.results = [];
      this.error = null;
      this.note = null;
      this.isSearching = false;
      return;
    }

    this.queued = true;
    this.isSearching = true;
    this.debouncedSearch(query, this.project);
  }

  async loadMore() {
    if (!this.firstPage || this.next <= 0 || this.isLoadingMore) return;
    const { params, server } = this.firstPage;
    if (getServerUrl() !== server) {
      void this.executeSearch(this.query, this.project);
      return;
    }
    const requestVersion = this.requestVersion;
    this.abortController = new AbortController();
    const { signal } = this.abortController;
    this.isLoadingMore = true;
    this.moreFailed = false;
    try {
      const response = await searchFullText({ ...params, cursor: this.next }, signal);
      if (requestVersion !== this.requestVersion || signal.aborted) return;
      if (getServerUrl() !== server) {
        void this.executeSearch(this.query, this.project);
        return;
      }
      this.results.push(...normalizeFullText(response.results ?? []));
      this.next = response.next;
    } catch (error: unknown) {
      if (requestVersion !== this.requestVersion || signal.aborted || isAbortError(error)) return;
      this.moreFailed = true;
    } finally {
      if (requestVersion === this.requestVersion && !signal.aborted) {
        this.isLoadingMore = false;
        this.abortController = null;
      }
    }
  }

  setMode(mode: SearchMode) {
    if (mode === this.mode) return;
    this.mode = mode;
    this.modeSetting.set(mode);

    this.cancelQueued();
    this.cancelInFlight();
    if (this.query.trim()) {
      void this.executeSearch(this.query, this.project);
    }
  }

  setSort(sort: SearchSort) {
    this.sort = sort;
    if (this.query.trim()) {
      this.cancelQueued();
      this.cancelInFlight();
      void this.executeSearch(this.query, this.project);
    }
  }

  retry() {
    if (!this.query.trim() || !this.error) return;
    this.cancelQueued();
    this.cancelInFlight();
    void this.executeSearch(this.query, this.project);
  }

  setRange(range: RangeSelection) {
    this.range = range;
    this.cancelQueued();
    this.cancelInFlight();
    if (this.query.trim()) {
      void this.executeSearch(this.query, this.project);
    }
  }

  resetRange() {
    this.range = { mode: "relative", days: 0 };
  }

  clear() {
    this.query = "";
    this.results = [];
    this.error = null;
    this.note = null;
    this.isSearching = false;
    this.retained = null;
    this.retainedStale = false;
    this.cancelQueued();
    this.cancelInFlight();
    this.clearContinuation();
  }

  /**
   * Keeps the query, project, sort, range and results for the next palette
   * open, so a picked result that turns out wrong is one Cmd+K away from the
   * list it came from. The palette calls this instead of clear() when it
   * closes on a picked result.
   */
  retain(search: RetainedSearch) {
    this.retainedStale = this.queued || this.isSearching;
    this.cancelQueued();
    this.cancelInFlight();
    this.isSearching = false;
    this.query = search.query;
    this.project = search.project;
    this.retained = search;
  }

  /**
   * Hands the retained search to a new palette open, once. Returns null when
   * nothing was retained. A pending query or changed hybrid filter reruns
   * the search and starts the selection from the top.
   */
  restore(includeAutomated = false): RetainedSearch | null {
    const search = this.retained;
    const stale =
      this.retainedStale || (this.mode === "hybrid" && this.includeAutomated !== includeAutomated);
    this.includeAutomated = includeAutomated;
    this.retained = null;
    this.retainedStale = false;
    if (search === null) return null;
    if (stale && this.query.trim()) {
      void this.executeSearch(this.query, this.project);
      return { ...search, selectedIndex: 0 };
    }
    return search;
  }

  resetSort() {
    this.sort = "relevance";
  }

  /** Ends a palette open. Call it before clear(), which discards the outcome. */
  endSession() {
    if (this.endedEmpty) reportTelemetry("search_empty");
    this.endedEmpty = false;
    this.reportedModes.clear();
  }

  private cancelQueued() {
    this.queued = false;
    this.debouncedSearch.cancel();
  }

  private cancelInFlight() {
    this.endedEmpty = false;
    this.isLoadingMore = false;
    this.requestVersion += 1;
    this.abortController?.abort();
    this.abortController = null;
  }

  private clearContinuation() {
    this.next = 0;
    this.firstPage = null;
    this.moreFailed = false;
  }

  private async executeSearch(query: string, project: string) {
    this.cancelInFlight();
    this.clearContinuation();
    const requestVersion = this.requestVersion;
    const controller = new AbortController();
    const { signal } = controller;
    this.abortController = controller;
    this.isSearching = true;
    this.error = null;
    this.note = null;
    const mode = this.mode;
    if (!this.reportedModes.has(mode)) {
      this.reportedModes.add(mode);
      reportTelemetry("search_run", { query_type: mode === "fulltext" ? "text" : mode });
    }
    // All time must omit both bounds, rather than use the picker's fallback
    // start date when the earliest archived session is unknown.
    const range =
      this.range.mode === "relative" && this.range.days === 0 ? null : resolveRange(this.range);
    try {
      const dates = range
        ? {
            date_from: range.from,
            date_to: range.to,
            timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
          }
        : {};
      let results: PaletteSearchResult[];
      if (mode === "fulltext") {
        const params = {
          q: query,
          project: project || undefined,
          limit: PALETTE_RESULT_LIMIT,
          sort: this.effectiveSort,
          ...dates,
        };
        const server = getServerUrl();
        const response = await searchFullText(params, signal);
        if (requestVersion !== this.requestVersion || signal.aborted) return;
        results = normalizeFullText(response.results ?? []);
        this.firstPage = { params, server };
        this.next = response.next;
      } else {
        const response = await SearchService.getApiV1SearchContent(
          {
            pattern: query.trim(),
            mode,
            ...(mode === "hybrid" ? { allow_keyword_fallback: true } : {}),
            project: project || undefined,
            limit: CONTENT_SEARCH_LIMIT,
            include_one_shot: true,
            include_automated: mode === "semantic" || this.includeAutomated,
            ...dates,
          },
          {
            signal,
            headers: { "X-AgentsView-Search-Intent": "semantic" },
          },
        );
        if (requestVersion !== this.requestVersion || signal.aborted) return;
        results = normalizeContent(response.matches ?? []);
        this.note = response.note ?? null;
      }

      this.results = results;
      this.endedEmpty = results.length === 0;
      this.error = null;
    } catch (error: unknown) {
      if (requestVersion !== this.requestVersion || signal.aborted || isAbortError(error)) {
        return;
      }
      this.results = [];
      const detail = errorDetail(error);
      this.error = { detail, kind: failureKind(mode, error, detail) };
      reportErrorShown("search");
    } finally {
      if (requestVersion === this.requestVersion && !signal.aborted) {
        this.isSearching = false;
        this.abortController = null;
      }
    }
  }
}

export function createSearchStore(): SearchStore {
  return new SearchStore();
}

export const searchStore = createSearchStore();
