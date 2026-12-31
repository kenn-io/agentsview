import { SvelteMap } from "svelte/reactivity";
import { showFlash } from "@kenn-io/kit-ui";
import { m } from "../i18n/index.js";
import { failureMessage } from "../utils/failure.js";
import type { DataChangedEvent } from "../api/client.js";
import {
  DataService,
  MetadataService,
  SessionsService,
  SettingsService,
} from "../api/generated/index";
import { ApiError, isAbortError, isNotFoundError } from "../api/runtime.js";
import type { Session } from "../api/types.js";
import type {
  DbProjectInfo as ProjectInfo,
  DbAgentInfo as AgentInfo,
} from "../api/generated/index.js";
import { BRANCH_LIST_SEP } from "../branchFilters.js";
import { toggleListValue } from "../utils/lists.js";
import { sync } from "./sync.svelte.js";
import { events } from "./events.svelte.js";
import { starred } from "./starred.svelte.js";
import { yokedDates } from "./yokedDates.svelte.js";
import {
  SESSION_ANALYTICS_WINDOW_PARAM,
  normalizeLabelFilters,
  parseWindowDaysParam,
} from "./sessionRouteParams.js";
import { joinCsvParts } from "./usageUrl.js";
import {
  defaultFilters,
  filtersToParams,
  hasDateFilters,
  loadSavedFilters,
  parseFiltersFromParams,
  saveFilters,
  shouldExcludeUnknownProject,
  type Filters,
} from "./sessionFilters.js";
import {
  findPublicRoots,
  groupSessions,
  orderSessionGroups,
  parentIds,
  statusTiers,
  type SessionGroupInput,
} from "./sessionGroups.js";
import {
  indexFields,
  sameField,
  sameSessionFields,
  sidebarIndexRowToSession,
} from "./sessionRows.js";
import { router } from "./router.svelte.js";
import {
  isRawLookupInput,
  resolveRawLookup,
  sessionLookupPartial,
} from "../utils/go-to-session.js";
import { LatestRead } from "../utils/latest-read.js";
import { panelReads } from "../utils/limit.js";
import { rollingRange } from "../utils/dates.js";

type SidebarIndexParams = NonNullable<
  Parameters<typeof SessionsService.getApiV1SessionsSidebarIndex>[0]
>;
type MetadataParams = NonNullable<Parameters<typeof MetadataService.getApiV1Projects>[0]>;
type ClearSessionFiltersOptions = {
  clearDateYoke?: boolean;
  preserveLabelsAndPR?: boolean;
};
type LoadOptions = {
  cursorRetry?: boolean;
  force?: boolean;
};

type MachineResolution = {
  selector: string;
  status: "pending" | "resolved" | "invalid" | "unavailable";
  error?: string;
};

const SESSION_PAGE_SIZE = 500;
// Descendants listed under each conversation until its tree is opened.
const SIDEBAR_MAX_DESCENDANTS = 50;
const LIVE_REFRESH_DEBOUNCE_MS = 300;
const SAFETY_NET_REFRESH_MS = 5 * 60 * 1000;
const RECENTLY_DELETED_TTL_MS = 10_000;

export interface RecentlyDeletedSessions {
  key: number;
  ids: string[];
  timer: ReturnType<typeof setTimeout>;
}

function isInvalidCursor(error: unknown): boolean {
  return error instanceof ApiError && error.status === 400 && error.message === "invalid cursor";
}

// Put a tree read's rows, in their order, where its conversation was listed.
// Rows listed above that place, such as ones shared with an earlier
// conversation, stay there.
function spliceTree<T extends { id: string }>(rows: T[], tree: T[], rootId: string): T[] {
  const ids = new Set(tree.map((row) => row.id));
  // Rows are newest first, so some of the conversation can precede its root.
  let at = rows.findIndex((row) => row.id === rootId);
  while (at > 0 && ids.has(rows[at - 1]!.id)) at--;
  const above = rows.slice(0, at);
  const listed = new Set(above.map((row) => row.id));
  return [
    ...above,
    ...tree.filter((row) => !listed.has(row.id)),
    ...rows.slice(at).filter((row) => !ids.has(row.id)),
  ];
}

class SessionsStore {
  sessions: Session[] = $state.raw([]);
  details = new SvelteMap<string, Session>();
  byId = $derived(new Map(this.sessions.map((row) => [row.id, row])));
  projects: ProjectInfo[] = $state([]);
  agents: AgentInfo[] = $state([]);
  machines: string[] = $state([]);
  machineLabels: Record<string, string> = $state({});
  activeSessionId: string | null = $state(null);
  // Lets the message pane explain a 404 instead of rendering blank.
  activeSessionNotFound: boolean = $state(false);
  // Bumped when a not-found session recovers; per-session loaders
  // keyed on (activeSessionId, activeSessionLoadVersion) re-run
  // without the id changing.
  activeSessionLoadVersion: number = $state(0);
  activeSessionUsageVersion: number = $state(0);
  navigationEpoch: number = $state(0);
  childSessions: Map<string, Session> = $state(new Map<string, Session>());
  nextCursor: string | null = $state(null);
  total: number = $state(0);
  archiveEmpty: boolean = $state(false);
  loading: boolean = $state(false);
  /** Why the last sidebar read failed, or null. */
  sidebarLoadError: string | null = $state(null);
  // The failure came from a later page, so Retry repeats that page.
  private sidebarPageFailed = false;
  // The filters behind the listed rows, and the pages read for them.
  private listedFilters = "";
  private listedPages = 0;
  // Counts a page still loading, so a refresh that overtakes it reads it.
  private requestedPages = 0;
  // Conversations to read whole on every list load.
  private openedTrees = new Set<string>();
  private treeRequests = new Map<string, { generation: number; promise: Promise<void> }>();
  // Changes when a list load starts, which outdates tree reads begun before it.
  private listGeneration = 0;
  private treeReads = $state(0);
  #savedFilters = loadSavedFilters();
  private filterPersistenceHeld = false;
  filters: Filters = $state(this.#savedFilters.filters);
  /** Rolling window (in days) behind the current date bounds, or null when
   *  the bounds were chosen explicitly. Persisted as intent and
   *  rematerialized on load so the window keeps rolling forward (#1086). */
  dateFiltersWindowDays: number | null = $state(this.#savedFilters.windowDays);
  /** Days selected on a dashboard chart, narrowing the session list. They are a
   *  page selection, so the saved filters and the URL keep their own dates.
   *  Changing or clearing those dates ends it. */
  listDays: { from: string; to: string } | null = $state.raw(null);

  private signalDetailCache = new Map<
    string,
    {
      basis: string[] | null;
      penalties: Record<string, number> | null;
    }
  >();
  private signalDetailInflight = new Map<string, Promise<void>>();
  signalDetailLoading = $state(false);

  private loadVersion: number = 0;
  private projectsLoaded: boolean = false;
  private projectsPromise: Promise<void> | null = null;
  private projectsVersion: number = 0;
  private agentsLoaded: boolean = false;
  private agentsPromise: Promise<void> | null = null;
  private agentsVersion: number = 0;
  private refreshVersion: number = 0;
  private childSessionsVersion: number = 0;
  private machinesLoaded: boolean = false;
  private machinesPromise: Promise<void> | null = null;
  private machineRead = new LatestRead();
  private machineResolution = $state<MachineResolution | null>(null);
  private sidebarHydrationInflightByVersion = new Map<number, Map<string, Promise<void>>>();
  private sidebarHydrationEpochByVersion = new Map<number, number>();
  private sidebarConsumers = 0;
  private sidebarLoadPromise: Promise<void> | null = null;
  private sidebarLoadSignature: string | null = null;
  private sidebarRefreshQueued = false;
  private sidebarAbort: AbortController | null = null;
  // Tracks renames completed while a sidebar-index read is in flight so a
  // stale snapshot cannot revert a newer local rename.
  private inFlightLoadRenames = new Set<Map<string, string | undefined>>();
  private routeAbort: AbortController | null = null;
  private navigateRead = new LatestRead();
  private refreshRead = new LatestRead();
  private childSessionsRead = new LatestRead();

  private liveRefreshStarted = false;
  private unsubEvents: (() => void) | null = null;
  private liveRefreshTimer: ReturnType<typeof setTimeout> | null = null;
  private starredRefreshTimer: ReturnType<typeof setTimeout> | null = null;
  private safetyNetTimer: ReturnType<typeof setInterval> | null = null;

  activeSession = $derived.by(() => {
    const id = this.activeSessionId;
    if (!id) return undefined;
    const row = this.byId.get(id);
    const detail = this.details.get(id);
    return row && (detail ? !detail.is_index_only : !row.is_index_only)
      ? this.view(row)
      : undefined;
  });

  private groups = $derived(groupSessions(this.sessions));
  private tiers = $derived(statusTiers(this.groups));
  groupedSessions = $derived(orderSessionGroups(this.groups, this.tiers));

  view(row: SessionGroupInput): Session {
    const detail = this.details.get(row.id);
    if (!detail) return row as Session;
    return { ...row, ...detail, ...indexFields(row), is_index_only: detail.is_index_only ?? false };
  }

  private reconcileRows(rows: Session[]) {
    const next = rows.map((row) => {
      const previous = this.byId.get(row.id);
      if (!previous) return row;
      return sameSessionFields(previous, row) ? previous : row;
    });
    if (next.length !== this.sessions.length || next.some((row, i) => row !== this.sessions[i])) {
      this.sessions = next;
    }
  }

  private replaceAt(index: number, row: Session) {
    this.sessions = this.sessions.map((current, i) => (i === index ? row : current));
  }

  private sidebarRowWithRenames(
    row: SessionGroupInput,
    renamed: Map<string, string | undefined>,
  ): Session {
    const session = sidebarIndexRowToSession(row);
    if (renamed.has(session.id)) {
      session.display_name = renamed.get(session.id);
    }
    return session;
  }

  private updateActiveIndex(session: Session) {
    const index = this.sessions.findIndex((row) => row.id === session.id);
    if (index < 0) return;
    const current = this.sessions[index]!;
    const row = {
      ...current,
      ...indexFields({
        ...current,
        ...session,
        parent_session_id: session.parent_session_id,
        parent_session_ids: session.parent_session_ids,
        relationship_type: session.relationship_type,
        display_name: session.display_name ?? current.display_name,
        is_teammate: session.is_teammate ?? current.is_teammate,
      }),
    };
    if (!sameSessionFields(current, row)) this.replaceAt(index, row);
  }

  get selectedProjects(): string[] {
    const project = this.filters.project;
    if (this.projects.some((p) => p.name === project)) return [project];
    return project
      .split(",")
      .map((name) => name.trim())
      .filter(Boolean);
  }

  private get apiParams(): SidebarIndexParams {
    const f = this.filters;
    const exclude = joinCsvParts(
      ...f.excludeProjects,
      shouldExcludeUnknownProject(f) ? "unknown" : "",
    );
    return {
      project: f.project || undefined,
      exclude_project: exclude || undefined,
      machine: f.machine || undefined,
      git_branch: f.branch || undefined,
      agent: f.agent || undefined,
      termination: f.termination || undefined,
      date: this.listDays ? undefined : f.date || undefined,
      date_from: this.listDays?.from ?? (f.dateFrom || undefined),
      date_to: this.listDays?.to ?? (f.dateTo || undefined),
      timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
      active_since: f.recentlyActive
        ? new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString()
        : undefined,
      min_messages: f.minMessages > 0 ? f.minMessages : undefined,
      max_messages: f.maxMessages > 0 ? f.maxMessages : undefined,
      min_user_messages: f.minUserMessages > 0 ? f.minUserMessages : undefined,
      include_one_shot: f.includeOneShot,
      include_automated:
        f.includeAutomated || f.automatedFilterSet ? f.includeAutomated : undefined,
      starred: starred.filterOnly || undefined,
      label: f.labels.length > 0 ? [...f.labels] : undefined,
      pr: f.pr || undefined,
    };
  }

  // The starred filter needs every starred descendant, so it lists whole trees.
  private get maxDescendants(): number | undefined {
    return starred.filterOnly ? undefined : SIDEBAR_MAX_DESCENDANTS;
  }

  private resetPagination() {
    this.sessions = [];
    this.sidebarIndexIds = new Set();
    this.sidebarIndexIdsVersion = 0;
    this.invalidateHydratedSessionDetails();
    this.details.clear();
    this.nextCursor = null;
    this.total = 0;
    this.listedFilters = "";
    this.listedPages = 0;
  }

  attachSidebar(): () => void {
    this.sidebarConsumers++;
    this.startLiveRefresh();
    let detached = false;
    return () => {
      if (detached) return;
      detached = true;
      this.sidebarConsumers = Math.max(0, this.sidebarConsumers - 1);
      if (this.sidebarConsumers === 0) {
        this.dispose();
      }
    };
  }

  private hasDefaultSessionFilters(): boolean {
    return (
      Object.keys(filtersToParams(this.filters)).length === 0 &&
      this.dateFiltersWindowDays === null &&
      !starred.filterOnly
    );
  }

  private persistFiltersIfAllowed(): void {
    if (this.filterPersistenceHeld && !this.hasDefaultSessionFilters()) {
      this.filterPersistenceHeld = false;
    }
    if (!this.filterPersistenceHeld) {
      saveFilters(this.filters, this.dateFiltersWindowDays);
    }
  }

  resetFiltersForRoot(): void {
    const previous = this.filters;
    this.resetMachineResolution();
    this.filters = defaultFilters();
    this.dateFiltersWindowDays = null;
    this.listDays = null;
    starred.filterOnly = false;
    this.filterPersistenceHeld = true;
    if (
      previous.includeOneShot !== this.filters.includeOneShot ||
      previous.includeAutomated !== this.filters.includeAutomated ||
      previous.automatedFilterSet !== this.filters.automatedFilterSet
    ) {
      this.invalidateFilterCaches();
    }
    this.setActiveSession(null);
  }

  restoreSavedFilters(): void {
    const previous = this.filters;
    this.#savedFilters = loadSavedFilters();
    this.replaceFilters(this.#savedFilters.filters);
    this.dateFiltersWindowDays = this.#savedFilters.windowDays;
    this.filterPersistenceHeld = false;
    if (
      previous.includeOneShot !== this.filters.includeOneShot ||
      previous.includeAutomated !== this.filters.includeAutomated ||
      previous.automatedFilterSet !== this.filters.automatedFilterSet
    ) {
      this.invalidateFilterCaches();
    }
    void this.loadMachines();
    this.setActiveSession(null);
  }

  /** Set date filters materialized from a panel date state. `windowDays`
   *  carries the rolling intent behind the bounds (null for explicitly
   *  chosen fixed ranges). */
  applyPanelDateFilters(dateParams: Record<string, string>, windowDays: number | null): void {
    const next = {
      date: dateParams["date"] ?? "",
      dateFrom: dateParams["date_from"] ?? "",
      dateTo: dateParams["date_to"] ?? "",
    };
    this.endListDaysOnDateChange(next);
    Object.assign(this.filters, next);
    this.dateFiltersWindowDays = windowDays;
    // Persist immediately: a provenance flip with identical bounds does
    // not register as a filter change, so callers that diff serialized
    // filters may never trigger a load() and its save.
    this.persistFiltersIfAllowed();
  }

  initFromParams(params: Record<string, string>) {
    const prevOneShot = this.filters.includeOneShot;
    const prevAutomated = this.filters.includeAutomated;
    const prevAutomatedSet = this.filters.automatedFilterSet;
    const next = parseFiltersFromParams(params);
    this.replaceFilters(next);
    this.dateFiltersWindowDays = parseWindowDaysParam(params[SESSION_ANALYTICS_WINDOW_PARAM]);
    starred.filterOnly = params["starred"] === "true";
    this.filterPersistenceHeld = false;
    if (
      prevOneShot !== next.includeOneShot ||
      prevAutomated !== next.includeAutomated ||
      prevAutomatedSet !== next.automatedFilterSet
    ) {
      this.invalidateFilterCaches();
    }
    void this.loadMachines();
    this.setActiveSession(null);
  }

  private rollDateFilters(): void {
    if (this.dateFiltersWindowDays === null || this.listDays !== null) return;
    const { from, to } = rollingRange(this.dateFiltersWindowDays);
    this.filters.date = "";
    this.filters.dateFrom = from;
    this.filters.dateTo = to;
  }

  async load(options: LoadOptions = {}) {
    this.rollDateFilters();
    this.persistFiltersIfAllowed();

    const params = {
      ...this.apiParams,
      limit: SESSION_PAGE_SIZE,
      max_descendants: this.maxDescendants,
    };
    const signature = JSON.stringify(params);
    if (
      !options.force &&
      this.sidebarLoadPromise !== null &&
      this.sidebarLoadSignature === signature
    ) {
      return this.sidebarLoadPromise;
    }

    this.sidebarRefreshQueued = false;
    this.sidebarAbort?.abort();
    const controller = new AbortController();
    this.sidebarAbort = controller;
    const promise = this.loadSidebarPage(params, controller.signal, options.cursorRetry);
    this.sidebarLoadPromise = promise;
    this.sidebarLoadSignature = signature;
    try {
      await promise;
    } finally {
      if (this.sidebarLoadPromise === promise) {
        this.sidebarLoadPromise = null;
        this.sidebarLoadSignature = null;
        if (this.sidebarAbort === controller) {
          this.sidebarAbort = null;
        }
        if (this.sidebarRefreshQueued) {
          this.sidebarRefreshQueued = false;
          this.refreshSidebarIfAttached();
        }
      }
    }
  }

  refreshSidebarIfAttached() {
    if (this.sidebarConsumers === 0) return;
    void this.load();
  }

  private firstReadWaiting = false;

  private async loadSidebarPage(params: SidebarIndexParams, signal: AbortSignal, retry = false) {
    const version = ++this.loadVersion;
    this.listGeneration++;
    const indexVersion = this.sidebarIndexVersion + 1;
    const renamedDuringLoad = new Map<string, string | undefined>();
    // active_since follows the clock, so only whether it is set names the list.
    const filters = JSON.stringify({ ...params, active_since: !!params.active_since });
    const depth =
      filters === this.listedFilters ? Math.max(this.listedPages, this.requestedPages) : 1;
    // Keep the existing list visible during reloads, but mark
    // loading=true so large filter expansions expose that more
    // pages are still being fetched after page 1 is published.
    this.loading = true;
    try {
      if (this.sidebarIndexVersion === 0) {
        this.firstReadWaiting = true;
        await events.whenReady(1000);
        this.firstReadWaiting = false;
      }
      this.inFlightLoadRenames.add(renamedDuringLoad);
      let index = await SessionsService.getApiV1SessionsSidebarIndex(params, { signal });
      if (this.loadVersion !== version) return;
      // Reread every listed page before publishing, so the list never
      // shrinks midway. A session can move between pages while they're read.
      const listed = new Map(index.sessions.map((row) => [row.id, row]));
      let pages = 1;
      for (; pages < depth && index.next_cursor; pages++) {
        index = await SessionsService.getApiV1SessionsSidebarIndex(
          { ...params, cursor: index.next_cursor },
          { signal },
        );
        if (this.loadVersion !== version) return;
        for (const row of index.sessions) listed.set(row.id, row);
      }
      // Reread opened trees too, so a refresh never shrinks one. The set can
      // grow while this loop runs.
      const { limit: _limit, max_descendants: _max, ...treeParams } = params;
      let treeError: string | null = null;
      let listedRows = Array.from(listed.values());
      for (const id of this.openedTrees) {
        if (!listed.get(id)?.omitted_descendants) continue;
        try {
          const tree = await SessionsService.getApiV1SessionsSidebarIndex(
            { ...treeParams, session_id: id },
            { signal },
          );
          if (this.loadVersion !== version) return;
          listedRows = spliceTree(listedRows, tree.sessions, id);
        } catch (error) {
          if (signal.aborted || isAbortError(error)) throw error;
          if (this.loadVersion !== version) return;
          // The list still publishes, with this conversation trimmed.
          treeError = failureMessage(error);
        }
      }

      this.sidebarIndexVersion = indexVersion;
      this.hydratedSessionsByVersion.set(indexVersion, new Map());
      this.sidebarHydrationEpochByVersion.set(indexVersion, 0);
      this.pruneSidebarHydrationVersions(indexVersion);
      const rows = listedRows.map((row) => this.sidebarRowWithRenames(row, renamedDuringLoad));
      this.sidebarIndexIds = new Set(rows.map((row) => row.id));
      this.sidebarIndexIdsVersion = indexVersion;
      const activeId = this.activeSessionId;
      const kept = activeId ? this.byId.get(activeId) : undefined;
      if (kept && !this.sidebarIndexIds.has(kept.id) && this.activeSession) rows.push(kept);
      this.reconcileRows(rows);
      for (const id of this.details.keys()) {
        if (!this.sidebarIndexIds.has(id) && id !== activeId) this.details.delete(id);
      }
      this.nextCursor = index.next_cursor ?? null;
      this.total = index.total;
      this.listedFilters = filters;
      this.listedPages = pages;
      this.requestedPages = 0;
      void this.refreshArchiveEmpty(version);
      this.sidebarLoadError = treeError;
      this.sidebarPageFailed = false;
      void this.revealActiveTree();
    } catch (error) {
      if (this.loadVersion !== version) return;
      this.sidebarPageFailed = false;
      if (isInvalidCursor(error) && !retry) return this.load({ force: true, cursorRetry: true });
      // A rejected filter has no matching rows; showing the previous
      // filter's rows under it would mislabel them.
      if (error instanceof ApiError && error.status >= 400 && error.status < 500) {
        this.resetPagination();
        this.sidebarLoadError = error.message;
        return;
      }
      // Any other failure keeps the rows already listed and says the list
      // is out of date until a later load succeeds.
      if (!isAbortError(error)) this.sidebarLoadError = failureMessage(error);
    } finally {
      this.inFlightLoadRenames.delete(renamedDuringLoad);
      if (this.loadVersion === version) {
        this.loading = false;
      }
    }
  }

  private async refreshArchiveEmpty(version: number) {
    let empty = false;
    if (this.total === 0) {
      try {
        empty = (await DataService.getApiV1DataProjects()).total_sessions === 0;
      } catch {
        // Keep the dashboard when inventory is unavailable.
      }
    }
    if (this.loadVersion === version) this.archiveEmpty = empty;
  }

  sidebarIndexVersion: number = $state(0);
  // Session ids supplied by the loaded sidebar index pages; rows in
  // this.sessions outside this set were appended out of position
  // (see loadSidebarPage / loadMore).
  private sidebarIndexIds: Set<string> = new Set();
  private sidebarIndexIdsVersion = 0;
  hydratedSessionsByVersion: Map<number, Map<string, Session>> = $state(
    new Map<number, Map<string, Session>>(),
  );

  /** Whether `id` was appended outside the loaded sidebar index pages. */
  isAppendedSession(id: string): boolean {
    return (
      this.sidebarIndexIdsVersion === this.sidebarIndexVersion &&
      this.sidebarIndexIds.size > 0 &&
      this.byId.has(id) &&
      !this.sidebarIndexIds.has(id)
    );
  }

  private pruneSidebarHydrationVersions(retainVersion: number) {
    for (const version of this.hydratedSessionsByVersion.keys()) {
      if (version !== retainVersion) {
        this.hydratedSessionsByVersion.delete(version);
      }
    }
    for (const version of this.sidebarHydrationInflightByVersion.keys()) {
      if (version !== retainVersion) {
        this.sidebarHydrationInflightByVersion.delete(version);
      }
    }
    for (const version of this.sidebarHydrationEpochByVersion.keys()) {
      if (version !== retainVersion) {
        this.sidebarHydrationEpochByVersion.delete(version);
      }
    }
  }

  /** Visible rows share the background read limit, ahead of dashboard panels. */
  async hydrateVisibleSessions(ids: string[], version: number = this.sidebarIndexVersion) {
    const uniqueIds = [...new Set(ids)];
    const cache = this.hydratedSessionsByVersion.get(version) ?? new Map<string, Session>();
    this.hydratedSessionsByVersion.set(version, cache);
    const inflight =
      this.sidebarHydrationInflightByVersion.get(version) ?? new Map<string, Promise<void>>();
    this.sidebarHydrationInflightByVersion.set(version, inflight);
    const epoch = this.sidebarHydrationEpochByVersion.get(version) ?? 0;
    const signal = this.routeSignal();

    const uncached = uniqueIds.filter((id) => !cache.has(id));
    await Promise.all(
      uncached.map((id) => {
        const existing = inflight.get(id);
        if (existing) return existing;

        const request = async () => {
          if (signal.aborted) return;
          try {
            const hydrated = await SessionsService.getApiV1SessionsById({ id }, { signal });
            if (
              version !== this.sidebarIndexVersion ||
              epoch !== (this.sidebarHydrationEpochByVersion.get(version) ?? 0)
            ) {
              return;
            }
            cache.set(id, hydrated);
            this.details.set(id, { ...this.details.get(id), ...hydrated });
            this.mergeDetailIntoList(id);
            this.markActiveSessionFound(id);
          } catch (err) {
            // Visible hydration is best-effort; the skinny row remains usable.
            // Except a 404 for the selected row: without the not-found
            // flag the message pane would render blank. Version and
            // epoch guards keep a stale 404 from flagging a session a
            // newer fetch already resolved.
            if (
              version === this.sidebarIndexVersion &&
              epoch === (this.sidebarHydrationEpochByVersion.get(version) ?? 0)
            ) {
              this.markActiveSessionMissing(id, err);
            }
          }
        };
        const promise = panelReads
          .run(request, signal, { front: true })
          .catch((err: unknown) => {
            if (!signal.aborted) throw err;
          })
          .finally(() => inflight.delete(id));
        inflight.set(id, promise);
        return promise;
      }),
    );
  }

  private invalidateHydratedSessionDetails() {
    const version = this.sidebarIndexVersion;
    this.hydratedSessionsByVersion.set(version, new Map());
    this.sidebarHydrationInflightByVersion.delete(version);
    this.sidebarHydrationEpochByVersion.set(
      version,
      (this.sidebarHydrationEpochByVersion.get(version) ?? 0) + 1,
    );
    this.signalDetailCache.clear();
    this.signalDetailInflight.clear();
    this.signalDetailLoading = false;
  }

  /** Load the next sidebar page. After a page fails, only Retry asks again. */
  loadMore(): Promise<void> {
    if (this.sidebarPageFailed) return Promise.resolve();
    return this.loadNextPage();
  }

  private async loadNextPage() {
    if (!this.nextCursor || this.loading) return;
    const version = ++this.loadVersion;
    const signal = this.routeSignal();
    const renamedDuringLoad = new Map<string, string | undefined>();
    this.loading = true;
    this.requestedPages = this.listedPages + 1;
    try {
      this.inFlightLoadRenames.add(renamedDuringLoad);
      const index = await SessionsService.getApiV1SessionsSidebarIndex(
        {
          ...this.apiParams,
          cursor: this.nextCursor!,
          limit: SESSION_PAGE_SIZE,
          max_descendants: this.maxDescendants,
        },
        { signal },
      );
      if (this.loadVersion !== version) return;
      // Merge index-page order first, appended rows last. Rows outside
      // sidebarIndexIds were appended out of position (the active
      // session kept by loadSidebarPage, navigateToSession targets);
      // they stay at the tail until pagination reaches their real
      // position, then move to the position supplied by the index.
      const pageIds = new Set(index.sessions.map((row) => row.id));
      for (const row of index.sessions) {
        this.sidebarIndexIds.add(row.id);
      }
      const paged = this.sessions.filter(
        (s) => this.sidebarIndexIds.has(s.id) && !pageIds.has(s.id),
      );
      const appended = this.sessions.filter((s) => !this.sidebarIndexIds.has(s.id));
      this.reconcileRows([
        ...paged,
        ...index.sessions.map((row) => this.sidebarRowWithRenames(row, renamedDuringLoad)),
        ...appended,
      ]);
      this.nextCursor = index.next_cursor ?? null;
      this.total = index.total;
      this.listedPages++;
      if (this.sidebarPageFailed) {
        this.sidebarLoadError = null;
        this.sidebarPageFailed = false;
      }
      // An opened conversation can arrive trimmed on a later page.
      for (const row of index.sessions) {
        if (row.omitted_descendants && this.openedTrees.has(row.id)) void this.loadTree(row.id);
      }
      void this.revealActiveTree();
    } catch (error) {
      if (signal.aborted || isAbortError(error) || this.loadVersion !== version) return;
      this.requestedPages = 0;
      if (error instanceof ApiError && error.code === "invalid_machine_filter") {
        this.resetPagination();
        this.sidebarLoadError = error.message;
        this.sidebarPageFailed = false;
        return;
      }
      if (isInvalidCursor(error)) {
        this.nextCursor = null;
        await this.load({ force: true });
        return;
      }
      // The rows and cursor already loaded stay, so Retry asks for the
      // same page again.
      this.sidebarLoadError = failureMessage(error);
      this.sidebarPageFailed = true;
    } finally {
      this.inFlightLoadRenames.delete(renamedDuringLoad);
      if (this.loadVersion === version) {
        this.loading = false;
      }
    }
  }

  /** Repeat the sidebar read behind sidebarLoadError. */
  retrySidebar(): Promise<void> {
    if (this.sidebarPageFailed && this.nextCursor) return this.loadNextPage();
    return this.load({ force: true });
  }

  get treeLoading(): boolean {
    return this.treeReads > 0;
  }

  /** List a conversation's whole tree, and keep it whole until closeTree. */
  loadTree(id: string): Promise<void> {
    this.openedTrees.add(id);
    if (!this.byId.get(id)?.omitted_descendants) return Promise.resolve();
    const pending = this.treeRequests.get(id);
    if (pending?.generation === this.listGeneration) return pending.promise;
    const request = { generation: this.listGeneration, promise: Promise.resolve() };
    this.treeRequests.set(id, request);
    request.promise = this.readTree(id).finally(() => {
      if (this.treeRequests.get(id) === request) this.treeRequests.delete(id);
    });
    return request.promise;
  }

  closeTree(id: string) {
    this.openedTrees.delete(id);
  }

  private async readTree(id: string) {
    const generation = this.listGeneration;
    const signal = this.routeSignal();
    const renamedDuringLoad = new Map<string, string | undefined>();
    this.treeReads++;
    this.inFlightLoadRenames.add(renamedDuringLoad);
    try {
      const tree = await SessionsService.getApiV1SessionsSidebarIndex(
        { ...this.apiParams, session_id: id },
        { signal },
      );
      if (this.listGeneration !== generation) return;
      this.mergeTree(
        id,
        tree.sessions.map((row) => this.sidebarRowWithRenames(row, renamedDuringLoad)),
      );
    } catch (error) {
      if (signal.aborted || isAbortError(error) || this.listGeneration !== generation) return;
      // Retry reloads the list, which rereads the opened trees.
      this.sidebarLoadError = failureMessage(error);
      this.sidebarPageFailed = false;
    } finally {
      this.inFlightLoadRenames.delete(renamedDuringLoad);
      this.treeReads--;
    }
  }

  private mergeTree(rootId: string, tree: Session[]) {
    if (!this.byId.has(rootId)) return;
    for (const row of tree) this.sidebarIndexIds.add(row.id);
    this.reconcileRows(spliceTree(this.sessions, tree, rootId));
  }

  // Load the conversations of an open session that trimming left off the list:
  // climb every parent path to a listed session, then read the trees above it.
  private async revealActiveTree() {
    const id = this.activeSessionId;
    if (!id || this.sidebarIndexIds.has(id) || !this.byId.has(id)) return;
    if (!this.sessions.some((row) => row.omitted_descendants)) return;
    const generation = this.listGeneration;
    const signal = this.routeSignal();
    const isCurrent = () =>
      !signal.aborted && this.listGeneration === generation && this.activeSessionId === id;
    this.treeReads++;
    try {
      const pending = [id];
      const visited = new Set<string>();
      const roots = new Set<string>();
      while (pending.length) {
        const current = pending.pop()!;
        if (visited.has(current)) continue;
        visited.add(current);
        if (this.sidebarIndexIds.has(current)) {
          for (const root of findPublicRoots(current, this.byId)) roots.add(root);
          continue;
        }
        let session = this.byId.get(current) ?? this.details.get(current);
        if (!session) {
          try {
            session = await SessionsService.getApiV1SessionsById({ id: current }, { signal });
          } catch (error) {
            if (isNotFoundError(error)) continue;
            throw error;
          }
          if (!isCurrent()) return;
        }
        pending.push(...parentIds(session));
      }
      await Promise.all(Array.from(roots, (root) => this.loadTree(root)));
    } catch (error) {
      if (!isCurrent() || isAbortError(error)) return;
      this.sidebarLoadError = failureMessage(error);
      this.sidebarPageFailed = false;
    } finally {
      this.treeReads--;
    }
  }

  /**
   * Load additional pages until the target index is backed by
   * loaded sessions, or until we hit maxPages / end-of-list.
   * Keeps scrollbar jumps from showing placeholders for too long.
   */
  async loadMoreUntil(targetIndex: number, maxPages: number = 5) {
    if (targetIndex < 0) return;
    let pages = 0;
    while (
      this.nextCursor &&
      !this.loading &&
      this.sessions.length <= targetIndex &&
      pages < maxPages
    ) {
      const before = this.sessions.length;
      await this.loadMore();
      pages++;
      if (this.sessions.length <= before) {
        // Defensive: stop if no forward progress.
        break;
      }
    }
  }

  async loadProjects() {
    if (this.projectsLoaded) return;
    if (this.projectsPromise) return this.projectsPromise;
    const ver = this.projectsVersion;
    this.projectsPromise = (async () => {
      try {
        const res = await MetadataService.getApiV1Projects(this.metadataParams);
        if (ver === this.projectsVersion) {
          this.projects = res.projects;
          this.projectsLoaded = true;
        }
      } catch {
        // Non-fatal; projects list stays stale.
      } finally {
        if (ver === this.projectsVersion) {
          this.projectsPromise = null;
        }
      }
    })();
    return this.projectsPromise;
  }

  async loadAgents() {
    if (this.agentsLoaded) return;
    if (this.agentsPromise) return this.agentsPromise;
    const ver = this.agentsVersion;
    this.agentsPromise = (async () => {
      try {
        const res = await MetadataService.getApiV1Agents(this.metadataParams);
        if (ver === this.agentsVersion) {
          this.agents = res.agents;
          this.agentsLoaded = true;
        }
      } catch {
        // Non-fatal; agents list stays stale.
      } finally {
        if (ver === this.agentsVersion) {
          this.agentsPromise = null;
        }
      }
    })();
    return this.agentsPromise;
  }

  async loadMachines() {
    if (this.filters.machine && !this.filters.machine.trim()) {
      this.filters.machine = "";
      this.persistFiltersIfAllowed();
    }
    const selector = this.filters.machine;
    if (this.machineResolution?.selector !== selector) this.resetMachineResolution();
    if (this.machinesPromise) return this.machinesPromise;
    if (
      this.machineResolution?.status === "invalid" ||
      (this.machineResolution?.status === "resolved" && this.machinesLoaded)
    )
      return;
    const signal = this.machineRead.begin();
    this.machineResolution = { selector, status: "pending" };
    this.machinesPromise = this.readMachines(selector, signal);
    return this.machinesPromise;
  }

  private async readMachines(selector: string, signal: AbortSignal) {
    const params = this.metadataParams;
    try {
      const res = await MetadataService.getApiV1Machines({
        ...params,
        machine: selector || undefined,
      });
      if (!this.machineRead.isCurrent(signal) || this.filters.machine !== selector) return;
      this.applyMachineCatalog(res);
      if (selector && !res.resolved_machines?.length) {
        this.machineResolution = { selector, status: "unavailable" };
        return;
      }
      this.filters.machine = selector ? [...new Set(res.resolved_machines)].join(",") : "";
      this.machineResolution = { selector: this.filters.machine, status: "resolved" };
      this.persistFiltersIfAllowed();
    } catch (error) {
      if (!this.machineRead.isCurrent(signal) || this.filters.machine !== selector) return;
      const invalid = error instanceof ApiError && error.code === "invalid_machine_filter";
      this.machineResolution = {
        selector,
        status: invalid ? "invalid" : "unavailable",
        error: error instanceof Error ? error.message : undefined,
      };
      if (invalid) {
        const catalog = await MetadataService.getApiV1Machines(params).catch(() => null);
        if (catalog && this.machineRead.isCurrent(signal)) this.applyMachineCatalog(catalog);
      }
    } finally {
      if (this.machineRead.finish(signal)) this.machinesPromise = null;
    }
  }

  private applyMachineCatalog(res: Awaited<ReturnType<typeof MetadataService.getApiV1Machines>>) {
    this.machines = res.machines;
    this.machineLabels = res.machine_labels ?? {};
    this.machinesLoaded = true;
  }

  // URL write-back re-applies unchanged filters; keep their machine resolution.
  private replaceFilters(next: Filters) {
    if (next.machine !== this.filters.machine) this.resetMachineResolution();
    this.endListDaysOnDateChange(next);
    this.filters = next;
  }

  private endListDaysOnDateChange(next: Pick<Filters, "date" | "dateFrom" | "dateTo">) {
    const { date, dateFrom, dateTo } = this.filters;
    if (next.date !== date || next.dateFrom !== dateFrom || next.dateTo !== dateTo) {
      this.listDays = null;
    }
  }

  private resetMachineResolution() {
    this.machineRead.cancel();
    this.machinesPromise = null;
    this.machineResolution = null;
  }

  get machineFilterPending(): boolean {
    return !!this.filters.machine && this.machineResolution?.status === "pending";
  }
  get machineFilterUpdateFailed(): boolean {
    return this.machineResolution?.status === "unavailable";
  }
  get machineFilterError(): string | null {
    return this.machineResolution?.status === "invalid"
      ? (this.machineResolution.error ?? null)
      : null;
  }
  get machineRowsDisabled(): boolean {
    return (
      !!this.filters.machine &&
      (this.machineFilterPending ||
        this.machineFilterUpdateFailed ||
        this.machineResolution?.selector !== this.filters.machine)
    );
  }

  machineLabel(machine: string): string {
    return this.machineLabels[machine] ?? machine;
  }

  private setActiveSession(id: string | null) {
    if (id === this.activeSessionId) return;
    this.navigateRead.cancel();
    this.refreshRead.cancel();
    this.childSessionsRead.cancel();
    this.activeSessionId = id;
    this.activeSessionNotFound = false;
    this.activeSessionUsageVersion = 0;
    this.refreshVersion++;
    this.childSessionsVersion++;
  }

  selectSession(id: string) {
    this.setActiveSession(id);
    void this.hydrateSelectedIndexOnlySession(id);
  }

  private navigateInFlight: { id: string; promise: Promise<void> } | null = null;

  /**
   * Navigate to a session by ID, loading it into the sessions list if
   * not already present (e.g. subagent sessions filtered from groups).
   * Re-invocations for the same still-active session join the in-flight
   * fetch instead of restarting it, so reactive callers can re-request
   * hydration without duplicating requests.
   */
  async navigateToSession(id: string) {
    if (this.navigateInFlight?.id === id && this.activeSessionId === id) {
      return this.navigateInFlight.promise;
    }
    this.setActiveSession(id);
    const existing = this.byId.get(id);
    if (existing) {
      void this.revealActiveTree();
      await this.hydrateSelectedIndexOnlySession(id);
      return;
    }
    const signal = this.navigateRead.begin();
    const entry = { id, promise: Promise.resolve() };
    entry.promise = (async () => {
      try {
        const session = await SessionsService.getApiV1SessionsById({ id }, { signal });
        if (this.activeSessionId === id && this.navigateRead.isCurrent(signal)) {
          this.details.set(id, session);
          if (!this.byId.has(id)) {
            this.sessions = [...this.sessions, sidebarIndexRowToSession(session)];
          } else {
            this.updateActiveIndex(session);
          }
          this.markActiveSessionFound(id);
          void this.revealActiveTree();
        }
      } catch (err) {
        if (isNotFoundError(err) && isRawLookupInput(id)) {
          try {
            const { ids } = await SessionsService.getApiV1SessionIdsResolve(
              { partial: sessionLookupPartial(id), raw_suffix: true, limit: 2 },
              { signal },
            );
            const result = resolveRawLookup(ids);
            if (
              result.kind === "resolved" &&
              result.id !== id &&
              this.activeSessionId === id &&
              this.navigateRead.isCurrent(signal)
            ) {
              if (router.sessionId === id) router.sessionId = result.id;
              await this.navigateToSession(result.id);
              return;
            }
          } catch {}
        }
        // Selection stands without metadata; flag a not-found
        // response so the message pane can say so.
        if (this.navigateRead.isCurrent(signal)) {
          this.markActiveSessionMissing(id, err);
        }
      } finally {
        this.navigateRead.finish(signal);
        if (this.navigateInFlight === entry) {
          this.navigateInFlight = null;
        }
      }
    })();
    this.navigateInFlight = entry;
    return entry.promise;
  }

  /**
   * Record a failed session-detail fetch: a 404 while the session
   * is still selected marks it not-found so the message pane can
   * offer a retry.
   */
  markActiveSessionMissing(id: string, err: unknown) {
    if (this.activeSessionId === id && isNotFoundError(err)) {
      this.activeSessionNotFound = true;
    }
  }

  private markActiveSessionFound(id: string) {
    if (this.activeSessionId !== id || !this.activeSessionNotFound) return;
    this.activeSessionNotFound = false;
    this.activeSessionLoadVersion++;
  }

  /**
   * Re-attempt loading the active session after a not-found. The
   * flag stays set until a detail fetch succeeds, so a retry that
   * still fails keeps the retryable pane instead of blanking it;
   * a success recovers through markActiveSessionFound.
   */
  async retryActiveSession() {
    const id = this.activeSessionId;
    if (!id) return;
    const existing = this.byId.get(id);
    if (!existing) {
      await this.navigateToSession(id);
    } else if (existing.is_index_only && !this.details.has(id)) {
      await this.hydrateSelectedIndexOnlySession(id);
    } else {
      await this.refreshActiveSession();
    }
  }

  private async hydrateSelectedIndexOnlySession(id: string) {
    const existing = this.byId.get(id);
    if (!existing?.is_index_only || this.details.has(id)) return;
    await this.hydrateVisibleSessions([id]);
    const detail = this.details.get(id);
    const current = this.byId.get(id);
    if (!detail || !current || this.activeSessionId !== id) return;
    // Keep index edits made while the detail request was in flight.
    const previousFields = indexFields(existing);
    const changedFields = Object.entries(indexFields(current)).filter(
      ([key, value]) => !sameField(previousFields[key as keyof typeof previousFields], value),
    );
    this.updateActiveIndex({ ...detail, ...Object.fromEntries(changedFields) });
  }

  deselectSession() {
    this.setActiveSession(null);
    this.childSessions = new Map();
  }

  async refreshActiveSession() {
    const id = this.activeSessionId;
    if (!id) return false;
    const version = ++this.refreshVersion;
    const signal = this.refreshRead.begin();
    try {
      const session = await SessionsService.getApiV1SessionsById({ id }, { signal });
      if (
        this.refreshVersion !== version ||
        this.activeSessionId !== id ||
        !this.refreshRead.isCurrent(signal)
      ) {
        return false;
      }
      if (this.byId.has(id)) {
        this.details.set(id, { ...this.details.get(id), ...session });
        this.updateActiveIndex(session);
      }
      this.markActiveSessionFound(id);
      return this.byId.has(id);
    } catch (err) {
      // Session may have been deleted
      if (this.refreshVersion === version && this.refreshRead.isCurrent(signal)) {
        this.markActiveSessionMissing(id, err);
      }
      return false;
    } finally {
      this.refreshRead.finish(signal);
    }
  }

  async loadChildSessions(parentId: string) {
    const version = ++this.childSessionsVersion;
    const signal = this.childSessionsRead.begin();
    try {
      const children = await SessionsService.getApiV1SessionsByIdChildren(
        { id: parentId },
        { signal },
      );
      if (
        this.childSessionsVersion !== version ||
        this.activeSessionId !== parentId ||
        !this.childSessionsRead.isCurrent(signal)
      ) {
        return false;
      }
      const map = new Map<string, Session>();
      for (const child of children) {
        map.set(child.id, child);
      }
      this.childSessions = map;
      return true;
    } catch {
      if (this.childSessionsVersion !== version || this.activeSessionId !== parentId) {
        return false;
      }
      this.childSessions = new Map();
      return false;
    } finally {
      this.childSessionsRead.finish(signal);
    }
  }

  getSignalDetail(id: string) {
    return this.signalDetailCache.get(id) ?? null;
  }

  async fetchSignalDetail(id: string) {
    if (this.signalDetailCache.has(id)) {
      this.mergeDetailIntoList(id);
      return;
    }
    const inflight = this.signalDetailInflight.get(id);
    if (inflight) return inflight;
    const promise = this.doFetchSignalDetail(id);
    this.signalDetailInflight.set(id, promise);
    try {
      await promise;
    } finally {
      if (this.signalDetailInflight.get(id) === promise) {
        this.signalDetailInflight.delete(id);
      }
      this.signalDetailLoading = this.signalDetailInflight.size > 0;
    }
  }

  private async doFetchSignalDetail(id: string) {
    const signal = this.routeSignal();
    this.signalDetailLoading = true;
    try {
      const session = await SessionsService.getApiV1SessionsById({ id }, { signal });
      if (signal.aborted) return;
      this.signalDetailCache.set(id, {
        basis: session.health_score_basis ?? null,
        penalties: session.health_penalties ?? null,
      });
      this.mergeDetailIntoList(id);
    } catch {
      // Signal detail is non-critical
    }
  }

  private mergeDetailIntoList(id: string) {
    const detail = this.signalDetailCache.get(id);
    if (!detail) return;
    const s = this.byId.has(id) ? this.details.get(id) : undefined;
    if (s && s.health_score_basis === undefined && detail.basis != null) {
      this.details.set(id, {
        ...s,
        health_score_basis: detail.basis,
        health_penalties: detail.penalties ?? undefined,
      });
    }
  }

  /** Step to the previous or next listed session, first loading any trimmed
   *  conversation that the step starts or ends in. */
  navigateSession(delta: number, filter?: (s: Session) => boolean) {
    const epoch = ++this.navigationEpoch;
    const from = this.activeSessionId;
    const to = this.stepTarget(delta, filter);
    const trees = this.trimmedTreesBetween(from, to);
    if (!trees.length) {
      if (to !== undefined) this.selectSession(to);
      return;
    }
    void Promise.all(trees.map((id) => this.loadTree(id))).then(() => {
      if (this.navigationEpoch !== epoch || this.activeSessionId !== from) return;
      // A tree that failed to load, or lost to a newer list load, stays trimmed.
      if (trees.some((id) => this.byId.get(id)?.omitted_descendants)) return;
      const next = this.stepTarget(delta, filter);
      if (next !== undefined) this.selectSession(next);
    });
  }

  // The listed session one step from the open one, if any.
  private stepTarget(delta: number, filter?: (s: Session) => boolean): string | undefined {
    const list = filter ? this.sessions.filter(filter) : this.sessions;
    const idx = list.findIndex((s) => s.id === this.activeSessionId);
    if (idx !== -1) return list[idx + delta]?.id;
    // No active session at all — do nothing (preserve no-op behavior).
    if (this.activeSessionId === null) return undefined;
    // Active session exists but isn't in the filtered list (e.g. viewing
    // an unstarred session while starred-only filter is on) — jump to
    // an edge so the keyboard shortcut doesn't silently fail.
    return list[delta > 0 ? 0 : list.length - 1]?.id;
  }

  // Trimmed conversations that a step between two sessions starts or ends in.
  private trimmedTreesBetween(from: string | null, to: string | undefined): string[] {
    const left = from ? findPublicRoots(from, this.byId) : [];
    const entered = to ? findPublicRoots(to, this.byId) : [];
    return [...left, ...entered].filter((id) => this.byId.get(id)?.omitted_descendants);
  }

  setProjectFilter(project: string) {
    const prev = this.filters;
    this.resetMachineResolution();
    this.filters = { ...defaultFilters(), project, agent: prev.agent };
    this.dateFiltersWindowDays = null;
    this.listDays = null;
    this.setActiveSession(null);
    if (
      prev.includeOneShot !== this.filters.includeOneShot ||
      prev.includeAutomated !== this.filters.includeAutomated ||
      prev.automatedFilterSet !== this.filters.automatedFilterSet
    ) {
      this.invalidateFilterCaches();
    }
    void this.load();
  }

  setMachineFilter(machine: string) {
    this.resetMachineResolution();
    this.filters.machine = this.filters.machine === machine ? "" : machine;
    this.activeSessionId = null;
    void this.load();
  }

  setSelectedMachines(machines: string[]) {
    this.resetMachineResolution();
    this.filters.machine = machines.join(",");
    this.machineResolution = { selector: this.filters.machine, status: "resolved" };
  }

  toggleMachineFilter(machine: string) {
    if (this.machineRowsDisabled) return;
    const current =
      this.machineResolution?.status === "resolved" && this.filters.machine
        ? this.filters.machine.split(",")
        : [];
    const idx = current.indexOf(machine);
    if (idx >= 0) current.splice(idx, 1);
    else current.push(machine);
    this.setSelectedMachines(current);
    this.setActiveSession(null);
    void this.load();
  }

  isMachineSelected(machine: string): boolean {
    return (
      this.machineResolution?.status === "resolved" &&
      this.machineResolution.selector === this.filters.machine &&
      this.filters.machine.split(",").includes(machine)
    );
  }

  get selectedMachines(): string[] {
    if (!this.filters.machine) return [];
    return this.machineResolution?.status === "resolved" &&
      this.machineResolution.selector === this.filters.machine
      ? this.filters.machine.split(",")
      : [this.filters.machine];
  }

  setBranchFilters(values: string[]) {
    this.filters.branch = values.join(BRANCH_LIST_SEP);
    this.setActiveSession(null);
    void this.load();
  }

  toggleBranchFilter(token: string) {
    this.setBranchFilters(
      toggleListValue(this.filters.branch, token, BRANCH_LIST_SEP)
        .split(BRANCH_LIST_SEP)
        .filter(Boolean),
    );
  }

  get selectedBranches(): string[] {
    if (!this.filters.branch) return [];
    return this.filters.branch.split(BRANCH_LIST_SEP);
  }

  setAgentFilter(agent: string) {
    if (this.filters.agent === agent) {
      this.filters.agent = "";
    } else {
      this.filters.agent = agent;
    }
    this.setActiveSession(null);
    void this.load();
  }

  toggleAgentFilter(agent: string) {
    const current = this.filters.agent ? this.filters.agent.split(",") : [];
    const idx = current.indexOf(agent);
    if (idx >= 0) {
      current.splice(idx, 1);
    } else {
      current.push(agent);
    }
    this.filters.agent = current.join(",");
    this.setActiveSession(null);
    void this.load();
  }

  isAgentSelected(agent: string): boolean {
    if (!this.filters.agent) return false;
    return this.filters.agent.split(",").includes(agent);
  }

  get selectedAgents(): string[] {
    if (!this.filters.agent) return [];
    return this.filters.agent.split(",");
  }

  setRecentlyActiveFilter(active: boolean) {
    this.filters.recentlyActive = active;
    this.setActiveSession(null);
    void this.load();
  }

  setMinUserMessagesFilter(n: number) {
    this.filters.minUserMessages = n;
    this.setActiveSession(null);
    void this.load();
  }

  clearMessageCountFilter() {
    this.filters.minMessages = 0;
    this.filters.maxMessages = 0;
    this.setActiveSession(null);
    void this.load();
  }

  setHideUnknownProjectFilter(hide: boolean) {
    this.filters.hideUnknownProject = hide;
    if (hide && this.filters.project === "unknown") {
      this.filters.project = "";
    }
    this.setActiveSession(null);
    void this.load();
  }

  setIncludeOneShotFilter(include: boolean) {
    this.filters.includeOneShot = include;
    this.setActiveSession(null);
    this.invalidateFilterCaches();
    void this.load();
  }

  setIncludeAutomatedFilter(include: boolean) {
    this.filters.includeAutomated = include;
    this.filters.automatedFilterSet = true;
    this.setActiveSession(null);
    this.invalidateFilterCaches();
    void this.load();
  }

  /** Sets the session-kind switches in one list load. */
  setSessionKindFilters(next: {
    includeOneShot: boolean;
    includeAutomated: boolean;
    automatedFilterSet: boolean;
  }) {
    this.filters.includeOneShot = next.includeOneShot;
    this.filters.includeAutomated = next.includeAutomated;
    this.filters.automatedFilterSet = next.automatedFilterSet;
    this.setActiveSession(null);
    this.invalidateFilterCaches();
    void this.load();
  }

  setTerminationFilter(termination: string) {
    this.filters.termination = termination;
    this.setActiveSession(null);
    void this.load();
  }

  /** Add or remove a status from the comma-separated termination
   * filter. Empty list means "no filter". */
  toggleTerminationStatus(status: string) {
    const set = new Set(this.filters.termination.split(",").filter((s) => s.length > 0));
    if (set.has(status)) set.delete(status);
    else set.add(status);
    this.setTerminationFilter([...set].join(","));
  }

  /** Whether the comma-separated termination filter contains
   * the given status. Used by the multi-select pill UI. */
  hasTerminationStatus(status: string): boolean {
    if (!this.filters.termination) return false;
    return this.filters.termination.split(",").includes(status);
  }

  /** Adds an exact-match label filter. Sessions must carry every label. */
  addLabelFilter(label: string) {
    const next = normalizeLabelFilters([...this.filters.labels, label]);
    if (next.length === this.filters.labels.length) return;
    this.filters.labels = next;
    this.setActiveSession(null);
    void this.load();
  }

  removeExcludedProject(project: string) {
    const next = this.filters.excludeProjects.filter((name) => name !== project);
    if (next.length === this.filters.excludeProjects.length) return;
    this.filters.excludeProjects = next;
    this.setActiveSession(null);
    void this.load();
  }

  removeLabelFilter(label: string) {
    const next = this.filters.labels.filter((l) => l !== label);
    if (next.length === this.filters.labels.length) return;
    this.filters.labels = next;
    this.setActiveSession(null);
    void this.load();
  }

  /** Sets the pull request filter; an empty value clears it. */
  setPRFilter(pr: string) {
    const next = pr.trim();
    if (next === this.filters.pr) return;
    this.filters.pr = next;
    this.setActiveSession(null);
    void this.load();
  }

  /** Days selected on a chart, named exclusions, labels, pull requests, and message counts
   *  narrow the session list without being shared filters: the usage page applies
   *  none of them, and analytics applies only its own day selection. */
  get hasSessionListOnlyFilters(): boolean {
    const f = this.filters;
    return (
      !!this.listDays ||
      f.excludeProjects.length > 0 ||
      f.labels.length > 0 ||
      !!f.pr ||
      f.minMessages > 0 ||
      f.maxMessages > 0
    );
  }

  get hasActiveFilters(): boolean {
    return this.hasSharedFilters || this.hasSessionListOnlyFilters;
  }

  /** Filters the session list shares with the usage and analytics pages. */
  get hasSharedFilters(): boolean {
    const f = this.filters;
    return !!(
      f.machine ||
      f.branch ||
      f.agent ||
      f.termination ||
      f.recentlyActive ||
      f.hideUnknownProject ||
      f.dateFrom ||
      f.dateTo ||
      f.date ||
      f.minUserMessages > 0 ||
      !f.includeOneShot ||
      f.includeAutomated ||
      f.automatedFilterSet
    );
  }

  clearSessionFilters(options: ClearSessionFiltersOptions = {}) {
    const project = this.filters.project;
    const wasOneShot = this.filters.includeOneShot;
    const wasAutomated = this.filters.includeAutomated || this.filters.automatedFilterSet;
    if (options.clearDateYoke || hasDateFilters(this.filters)) {
      yokedDates.clear();
    }
    const filters = { ...defaultFilters(), project };
    if (options.preserveLabelsAndPR) {
      filters.excludeProjects = this.filters.excludeProjects;
      filters.labels = this.filters.labels;
      filters.pr = this.filters.pr;
      filters.minMessages = this.filters.minMessages;
      filters.maxMessages = this.filters.maxMessages;
    }
    this.resetMachineResolution();
    this.filters = filters;
    this.dateFiltersWindowDays = null;
    this.listDays = null;
    this.setActiveSession(null);
    if (wasOneShot !== this.filters.includeOneShot || wasAutomated) {
      this.invalidateFilterCaches();
    }
    void this.load();
  }

  /** Recently deleted session batches for undo toast. */
  recentlyDeleted: RecentlyDeletedSessions[] = $state([]);
  private recentlyDeletedNextKey = 0;

  private newRecentlyDeletedTimer(key: number) {
    return setTimeout(() => {
      this.recentlyDeleted = this.recentlyDeleted.filter((d) => d.key !== key);
    }, RECENTLY_DELETED_TTL_MS);
  }

  private addRecentlyDeleted(ids: string[]) {
    if (ids.length === 0) return;
    const key = this.recentlyDeletedNextKey++;
    const timer = this.newRecentlyDeletedTimer(key);
    this.recentlyDeleted = [...this.recentlyDeleted, { key, ids: [...ids], timer }];
  }

  /** Multi-select state for batch operations. */
  selectedIds: Set<string> = $state(new Set());
  selectMode: boolean = $state(false);

  toggleSelectMode() {
    this.selectMode = !this.selectMode;
    if (!this.selectMode) {
      this.selectedIds = new Set();
    }
  }

  toggleSelection(id: string) {
    const next = new Set(this.selectedIds);
    if (next.has(id)) {
      next.delete(id);
    } else {
      next.add(id);
    }
    this.selectedIds = next;
  }

  selectAll(ids: string[]) {
    this.selectedIds = new Set(ids);
  }

  clearSelection() {
    this.selectedIds = new Set();
  }

  /** Close the open session if a delete took it, including as a subagent. */
  private async closeIfDeleted(deleted: Set<string>) {
    const id = this.activeSessionId;
    if (!id) return;
    if (!deleted.has(id)) {
      try {
        await SessionsService.getApiV1SessionsById({ id });
        return;
      } catch (err) {
        if (!isNotFoundError(err)) return;
      }
    }
    if (this.activeSessionId === id) this.setActiveSession(null);
  }

  async deleteSession(id: string) {
    try {
      await SessionsService.deleteApiV1SessionsById({ id });
    } catch (err) {
      showFlash(m.session_delete_failed({ reason: failureMessage(err) }), { tone: "danger" });
      throw err;
    }
    void this.closeIfDeleted(new Set([id]));
    this.addRecentlyDeleted([id]);
    this.invalidateFilterCaches();
    void starred.refresh();
    await this.load({ force: true });
  }

  async batchDeleteSessions(ids: string[]) {
    if (ids.length === 0) return;
    try {
      await SessionsService.postApiV1SessionsBatchDelete({ session_ids: ids });
    } catch (err) {
      showFlash(m.session_delete_failed({ reason: failureMessage(err) }), { tone: "danger" });
      throw err;
    }
    void this.closeIfDeleted(new Set(ids));
    this.addRecentlyDeleted(ids);
    this.selectedIds = new Set();
    this.selectMode = false;
    this.invalidateFilterCaches();
    void starred.refresh();
    await this.load({ force: true });
  }

  async restoreSession(id: string) {
    await SessionsService.postApiV1SessionsByIdRestore({ id });
    this.clearRecentlyDeleted(id);
    // The restore is already committed. A slow refresh must not keep the
    // Trash action pending or turn an already successful restore into a failure.
    void this.reloadAfterRestore(true).catch((error: unknown) => {
      if (!isAbortError(error)) this.sidebarLoadError = failureMessage(error);
    });
  }

  async restoreRecentlyDeleted(deleted: RecentlyDeletedSessions) {
    const ids = [...deleted.ids];
    if (ids.length === 0) return;
    clearTimeout(deleted.timer);
    // Each restore is independent, so they run concurrently.
    const results = await Promise.allSettled(
      ids.map((id) => SessionsService.postApiV1SessionsByIdRestore({ id })),
    );
    // A 404 means the ID already left Trash, for example restored or purged
    // with its parent, so there is nothing left to undo.
    const failed = ids.filter((_, i) => {
      const result = results[i]!;
      return result.status === "rejected" && !isNotFoundError(result.reason);
    });
    this.updateRecentlyDeletedBatch(deleted, failed);
    await this.reloadAfterRestore(failed.length < ids.length);
    if (failed.length > 0) {
      const noun = failed.length === 1 ? "session" : "sessions";
      throw new Error(`Failed to restore ${failed.length} ${noun}`);
    }
  }

  private async reloadAfterRestore(restored: boolean) {
    this.invalidateFilterCaches();
    // Failed IDs are already expiring. Keep Undo retryable during a slow star read.
    if (restored) void starred.refresh();
    await this.load({ force: true });
  }

  get metadataParams(): MetadataParams {
    return {
      include_one_shot: this.filters.includeOneShot || undefined,
      include_automated: this.filters.includeAutomated || undefined,
    };
  }

  invalidateFilterCaches() {
    this.refreshFilterOptions();
    void sync.loadStats(this.metadataParams);
  }

  refreshFilterOptions() {
    this.invalidateProjectCache();
    this.agentsVersion++;
    this.agentsLoaded = false;
    this.agentsPromise = null;
    this.resetMachineCatalog();
    void this.loadAgents();
    void this.loadMachines();
  }

  // Newer metadata can make a previously resolved display name ambiguous.
  private resetMachineCatalog() {
    this.resetMachineResolution();
    this.machinesLoaded = false;
    this.machinesPromise = null;
  }

  invalidateProjectCache() {
    this.projectsVersion++;
    this.projectsLoaded = false;
    this.projectsPromise = null;
    void this.loadProjects();
  }

  /** Remove one or all entries from the undo toast list. */
  clearRecentlyDeleted(id?: string) {
    if (id) {
      this.recentlyDeleted = this.recentlyDeleted.flatMap((d) => {
        if (!d.ids.includes(id)) return [d];
        const ids = d.ids.filter((deletedId) => deletedId !== id);
        if (ids.length === 0) {
          clearTimeout(d.timer);
          return [];
        }
        return [{ ...d, ids }];
      });
    } else {
      for (const d of this.recentlyDeleted) clearTimeout(d.timer);
      this.recentlyDeleted = [];
    }
  }

  private updateRecentlyDeletedBatch(deleted: RecentlyDeletedSessions, ids: string[]) {
    this.recentlyDeleted = this.recentlyDeleted.flatMap((d) => {
      if (d.key !== deleted.key) return [d];
      if (ids.length === 0) {
        clearTimeout(d.timer);
        return [];
      }
      return [
        {
          ...d,
          ids: [...ids],
          timer: this.newRecentlyDeletedTimer(d.key),
        },
      ];
    });
  }

  async renameSession(id: string, displayName: string | null) {
    const updated = await SessionsService.patchApiV1SessionsByIdRename(
      { id },
      { display_name: displayName },
    );
    const cleared = displayName === null && updated.display_name === undefined;
    const nextDisplayName = cleared ? undefined : updated.display_name;
    if (cleared || nextDisplayName !== undefined) {
      for (const pending of this.inFlightLoadRenames) {
        pending.set(id, nextDisplayName);
      }
    }
    const detail = this.details.get(id);
    if (detail) this.details.set(id, { ...detail, ...updated });
    const idx = this.sessions.findIndex((s) => s.id === id);
    if (idx !== -1) {
      const merged = {
        ...this.sessions[idx]!,
        ...indexFields({ ...this.sessions[idx]!, ...updated }),
      };
      // When the caller cleared the rename and the backend found no agent name
      // to restore, display_name is absent from the response (omitempty on nil).
      // Explicitly null it out so the store reflects the cleared state rather
      // than keeping the stale value until the next SSE-triggered refresh.
      if (cleared) {
        merged.display_name = undefined;
      }
      this.replaceAt(idx, merged);
    }
  }

  async assignSessionProject(id: string, project: string) {
    const assignment = await SettingsService.putApiV1SettingsSessionProjectAssignmentsBySessionId(
      {
        sessionId: id,
      },
      { project },
    );
    const idx = this.sessions.findIndex((session) => session.id === id);
    if (idx !== -1) {
      this.replaceAt(idx, {
        ...this.sessions[idx]!,
        project: assignment.project,
        project_assigned: true,
      });
    }
    this.invalidateProjectCache();
    await this.load({ force: true });
    return assignment.project;
  }

  async clearSessionProjectAssignment(id: string) {
    const cleared = await SettingsService.deleteApiV1SettingsSessionProjectAssignmentsBySessionId({
      sessionId: id,
    });
    const idx = this.sessions.findIndex((session) => session.id === id);
    if (idx !== -1) {
      this.replaceAt(idx, {
        ...this.sessions[idx]!,
        project: cleared.project,
        project_assigned: false,
      });
    }
    this.invalidateProjectCache();
    await this.load({ force: true });
    return cleared.project;
  }

  private startLiveRefresh() {
    if (this.liveRefreshStarted) return;
    this.liveRefreshStarted = true;
    this.unsubEvents = events.subscribe((event) => {
      this.handleLiveRefreshEvent(event);
    });
    this.safetyNetTimer = setInterval(() => {
      if (typeof document !== "undefined" && document.hidden) return;
      void this.load();
      void starred.refresh();
      this.refreshActiveChildSessions();
      this.bumpActiveSessionUsageVersion();
    }, SAFETY_NET_REFRESH_MS);
  }

  private handleLiveRefreshEvent(event: DataChangedEvent) {
    if (event.scope === "sync") this.invalidateHydratedSessionDetails();
    if (event.scope === "messages") {
      this.invalidateHydratedSessionDetails();
      this.bumpActiveSessionUsageVersion();
      this.refreshActiveChildSessions();
      return;
    }
    if (event.scope === "sessions" || event.scope === "sync") {
      if (event.scope === "sessions") void this.refreshActiveSession();
      this.scheduleStarredRefresh();
      this.invalidateProjectCache();
      this.scheduleIndexRefresh();
      this.bumpActiveSessionUsageVersion();
      this.refreshActiveChildSessions();
    }
  }

  private scheduleIndexRefresh() {
    // The read waiting on events_ready starts after this event and covers it.
    if (this.sidebarConsumers === 0 || this.firstReadWaiting) return;
    if (this.liveRefreshTimer !== null) {
      clearTimeout(this.liveRefreshTimer);
    }
    this.liveRefreshTimer = setTimeout(() => {
      this.liveRefreshTimer = null;
      if (this.sidebarLoadPromise !== null) {
        this.sidebarRefreshQueued = true;
      } else {
        void this.load();
      }
    }, LIVE_REFRESH_DEBOUNCE_MS);
  }

  private scheduleStarredRefresh() {
    // Lifecycle changes and reconnect catch-up also affect visible stars.
    if (this.starredRefreshTimer !== null) clearTimeout(this.starredRefreshTimer);
    this.starredRefreshTimer = setTimeout(() => {
      this.starredRefreshTimer = null;
      void starred.refresh();
    }, LIVE_REFRESH_DEBOUNCE_MS);
  }

  private refreshActiveChildSessions() {
    const id = this.activeSessionId;
    if (!id) return;
    void this.loadChildSessions(id);
  }

  private bumpActiveSessionUsageVersion() {
    if (!this.activeSessionId) return;
    this.activeSessionUsageVersion++;
  }

  private routeSignal(): AbortSignal {
    if (!this.routeAbort || this.routeAbort.signal.aborted) {
      this.routeAbort = new AbortController();
    }
    return this.routeAbort.signal;
  }

  cancelRouteReads(): void {
    this.sidebarRefreshQueued = false;
    this.requestedPages = 0;
    this.sidebarAbort?.abort();
    this.sidebarAbort = null;
    this.sidebarLoadPromise = null;
    this.sidebarLoadSignature = null;
    this.routeAbort?.abort();
    this.routeAbort = null;
    this.navigateRead.cancel();
    this.refreshRead.cancel();
    this.childSessionsRead.cancel();
    this.loadVersion++;
    this.listGeneration++;
    this.refreshVersion++;
    this.childSessionsVersion++;
    this.loading = false;
    this.signalDetailInflight.clear();
    this.signalDetailLoading = false;
    for (const version of this.sidebarHydrationEpochByVersion.keys()) {
      this.sidebarHydrationEpochByVersion.set(
        version,
        (this.sidebarHydrationEpochByVersion.get(version) ?? 0) + 1,
      );
    }
  }

  dispose() {
    if (this.unsubEvents) {
      this.unsubEvents();
      this.unsubEvents = null;
    }
    if (this.liveRefreshTimer !== null) {
      clearTimeout(this.liveRefreshTimer);
      this.liveRefreshTimer = null;
    }
    if (this.starredRefreshTimer !== null) {
      clearTimeout(this.starredRefreshTimer);
      this.starredRefreshTimer = null;
    }
    if (this.safetyNetTimer !== null) {
      clearInterval(this.safetyNetTimer);
      this.safetyNetTimer = null;
    }
    this.cancelRouteReads();
    this.openedTrees.clear();
    this.liveRefreshStarted = false;
  }
}

export function createSessionsStore(): SessionsStore {
  return new SessionsStore();
}

export const sessions = createSessionsStore();

// Refresh project/agent dropdowns whenever a sync completes
// (local trigger or detected via status polling).
sync.onSyncComplete(() => {
  sessions.invalidateFilterCaches();
  sessions.refreshSidebarIfAttached();
  // A mirror's header Refresh completes here without a live sync event.
  if (sync.readOnly) void starred.refresh();
});
