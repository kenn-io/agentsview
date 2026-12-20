import { excludedModelGroups, groupedModelCsv, toggleGroupedModel } from "../utils/model-groups.js";
import { m } from "../i18n/index.js";
import { queryStepFrom, refreshScopeKey, type QueryStep } from "../utils/refresh.js";
import { LiveQuery } from "../utils/liveQuery.svelte.js";
import { panelReads } from "../utils/limit.js";
import type { UsagePairwiseDimension } from "../api/types/usage.js";
import {
  UsageService,
  type DbTopSessionEntry,
  type ServiceUsagePairwiseComparisonResponse,
  type UsageSummaryResponse,
} from "../api/generated/index";
import { ApiError, isAbortError, responseTimingOf } from "../api/runtime.js";
import { sessions } from "./sessions.svelte.js";
import { perf, type PerfEntryStatus } from "./perf.svelte.js";
import { moneyFromMicrodollars, type Money } from "../money.js";
import { rollingRange, today } from "../utils/dates.js";
import { ALL_TOKEN_TYPES, canonicalTokenTypes, type UsageTokenType } from "./usageTokenTypes.js";
import {
  BRANCH_LIST_SEP,
  branchFilterToken,
  branchFilterValue,
  branchLabel,
  branchNameList,
} from "../branchFilters.js";
import type { TreemapScale } from "../components/usage/treemapScale.js";
import {
  loadToggles,
  loadUsageFilters,
  saveToggles,
  saveUsageFilters,
  type AttributionView,
  type GroupBy,
  type TimeSeriesView,
  type Toggles,
} from "./usagePreferences.js";
import { summaryForDateRange } from "./usageRangeSummary.js";
import { DEFAULT_WINDOW_DAYS, joinCsvParts } from "./usageUrl.js";

type UsageParams = NonNullable<Parameters<typeof UsageService.getApiV1UsageSummary>[0]>;
type UsagePairwiseParams = Parameters<typeof UsageService.getApiV1UsagePairwiseComparison>[0];
type UsagePanel = "summary" | "comparison" | "pairwise" | "topSessions" | "zoom" | "hidden";
// Steps of a full refresh in execution order; the breakdown follows it. The
// window summary is the second summary request made while a time range is
// selected on the chart.
type UsageStep = UsagePanel | "contextSummary" | "attributionSummary" | "referenceSummary";
const USAGE_STEP_ORDER: readonly UsageStep[] = [
  "summary",
  "contextSummary",
  "attributionSummary",
  "referenceSummary",
  "topSessions",
  "zoom",
  "comparison",
  "pairwise",
];
type FetchResult = "ok" | "error" | "aborted";
type FetchAllOptions = {
  preserveTimeRange?: boolean;
  refreshTimeSeriesContext?: boolean;
};
type LoadedUsageSummary = {
  version: number;
  summary: UsageSummaryResponse;
  params: UsageParams;
  projectScopeRecovered: boolean;
};
export type UsagePairwiseSide = "left" | "right";
export interface UsagePairwiseSideSelection {
  dimension: UsagePairwiseDimension;
  value: string;
}
export interface UsagePairwiseSelection {
  left: UsagePairwiseSideSelection;
  right: UsagePairwiseSideSelection;
}

export interface UsageProjectFilterItem {
  id: string;
  name: string;
  count?: number;
}

function isUnknownProjectKeyError(error: unknown): boolean {
  return error instanceof ApiError && error.status === 400 && error.code === "unknown_project_key";
}

type Endpoint = "summary" | "pairwise" | "topSessions" | "zoom";

function emptyPairwiseSelection(): UsagePairwiseSelection {
  return {
    left: { dimension: "model", value: "" },
    right: { dimension: "model", value: "" },
  };
}

export type UsageMode = "cost" | "token";

type PanelStep = ReturnType<UsageStore["panelStep"]>;

class UsageStore {
  from: string = $state(rollingRange(DEFAULT_WINDOW_DAYS).from);
  to: string = $state(today());
  isPinned: boolean = $state(false);
  windowDays: number = $state(DEFAULT_WINDOW_DAYS);
  mode: UsageMode = $state("cost");
  selectedTokenTypes: UsageTokenType[] = $state([...ALL_TOKEN_TYPES]);
  selectedTimeRange: { from: string; to: string } | null = $state(null);

  // Picker exclusions and the included branch names persist across tab
  // switches. Branch selection is include-based: an exclusion complement
  // would grow with the branch catalog instead of with the user's selection.
  // selectedGitBranch holds branch names only; a name matches that branch in
  // every project in scope.
  excludedProjects: string = $state("");
  excludedProjectKeys: string = $state("");
  excludedAgents: string = $state("");
  selectedGitBranch: string = $state("");
  excludedModels: string = $state("");
  knownProjects: UsageProjectFilterItem[] = $state([]);
  knownAgents: Array<{ name: string; count?: number }> = $state([]);

  constructor() {
    const saved = loadUsageFilters();
    this.excludedProjects = saved.excludedProjects;
    this.excludedProjectKeys = saved.excludedProjectKeys ?? "";
    this.excludedAgents = saved.excludedAgents;
    this.selectedGitBranch = branchNameList(saved.selectedGitBranch);
    this.excludedModels = saved.excludedModels;
  }

  summary = $state<UsageSummaryResponse | null>(null);
  attributionSummary = $state<UsageSummaryResponse | null>(null);
  selectedProjectKey = $state("");
  selectedModel = $state("");
  // The one (project, branch) pair focused by clicking its row in the
  // attribution panel. Like selectedProjectKey and selectedModel it narrows
  // the page until cleared and is never saved, so its opaque project key
  // stays out of URLs and storage.
  focusedBranch = $state<{ token: string; projectKey: string; label: string } | null>(null);
  // The selected-dimension-free summary over the full unbrushed window.
  referenceSummary = $state<UsageSummaryResponse | null>(null);
  private timeSeriesContextSummary = $state<UsageSummaryResponse | null>(null);
  // A full-window refresh is in flight, so a brush must refetch the window instead of slicing old data.
  private fullWindowPending = false;
  private heldScope = "";
  private catchingUpScope = $state<string | null>(null);
  isTimeRangeSummaryProvisional = $state(false);
  get catchingUp(): boolean {
    return this.catchingUpScope !== null;
  }
  pairwiseComparison = $state<ServiceUsagePairwiseComparisonResponse | null>(null);
  // Whether the summary on screen will have branch breakdowns once pending
  // requests land. Requests ask for them only while Branch is the grouping,
  // so choosing Branch reloads when this is false.
  private summaryHasBranchBreakdowns = false;
  pairwiseSelection = $state<UsagePairwiseSelection>(emptyPairwiseSelection());
  private zoomed = $state(false);

  get zoomedProject(): { key: string; label: string } | null {
    return this.zoomed && this.selectedProjectKey
      ? { key: this.selectedProjectKey, label: this.focusLabel }
      : null;
  }
  get focusLabel(): string {
    return (
      this.knownProjects.find((project) => project.id === this.selectedProjectKey)?.name ??
      this.selectedProjectKey
    );
  }
  zoomRows = $state<DbTopSessionEntry[] | null>(null);
  // The zoom query the current rows (or the request filling them) belong to.
  private zoomScope = "";
  // The sort metric and token types the current rows were ranked by.
  private zoomRanking = "";
  topSessions = $state<DbTopSessionEntry[] | null>(null);
  lastUpdatedAt: number | null = $state(null);
  // Monotonic milliseconds shared by query timings and automatic refreshes.
  lastFetchStartedAt = $state(0);
  // Wall-clock ms of the most recent full refresh, request start to data
  // applied, shown next to the refresh label. null until the first load.
  lastQueryDurationMs: number | null = $state(null);
  // Per-panel timings behind lastQueryDurationMs, in execution order.
  lastQuerySteps: QueryStep[] = $state([]);
  // Latest successful timing per panel, collected while a full refresh runs
  // and snapshotted into lastQuerySteps when it completes. Offsets are
  // relative to lastFetchStartedAt.
  private stepTimings = new Map<UsageStep, QueryStep>();
  // The full refresh running now, drawn live by the refresh control.
  readonly liveQuery = new LiveQuery();
  hasNewData: boolean = $state(false);

  loading = $state({
    summary: false,
    pairwise: false,
    topSessions: false,
    zoom: false,
  });
  querying = $state<Record<UsagePanel, boolean>>({
    summary: false,
    comparison: false,
    pairwise: false,
    topSessions: false,
    zoom: false,
    hidden: false,
  });
  errors = $state<Record<Endpoint, string | null>>({
    summary: null,
    pairwise: null,
    topSessions: null,
    zoom: null,
  });

  toggles: Toggles = $state(loadToggles());

  private versions: Record<Endpoint, number> = {
    summary: 0,
    pairwise: 0,
    topSessions: 0,
    zoom: 0,
  };
  private fetchAllVersion = 0;
  private scopedProject = "";

  /** Cost of sessions the list's hide switches leave out of Usage, or, once
   * the user has revealed them, the cost they add. Null when it is zero. */
  hiddenCost = $state<Money | null>(null);
  private hiddenScope = "";
  /** What the user's click on the hidden line switched on, and the automated
   * marker from before it, so Hide restores that state. Null otherwise. */
  private revealed: { automated: boolean; oneShot: boolean; automatedFilterSet: boolean } | null =
    $state(null);

  /** The reveal's switches (both on) are unchanged, so the line offers Hide. */
  get hiddenCounted(): boolean {
    const f = sessions.filters;
    const r = this.revealed;
    return !!r && f.includeAutomated && f.includeOneShot;
  }

  /** The kinds the line is about: the revealed ones once counted, else the
   * ones the switches hide. */
  get hiddenKinds(): { automated: boolean; oneShot: boolean } {
    const f = sessions.filters;
    if (this.revealed && this.hiddenCounted) {
      return { automated: this.revealed.automated, oneShot: this.revealed.oneShot };
    }
    return { automated: !f.includeAutomated, oneShot: !f.includeOneShot };
  }

  countHiddenSessions(): void {
    const f = sessions.filters;
    const kinds = { automated: !f.includeAutomated, oneShot: !f.includeOneShot };
    this.revealed = { ...kinds, automatedFilterSet: f.automatedFilterSet };
    sessions.setSessionKindFilters({
      includeOneShot: true,
      includeAutomated: true,
      automatedFilterSet: f.automatedFilterSet || kinds.automated,
    });
  }

  hideHiddenSessions(): void {
    const r = this.revealed;
    if (!r) return;
    const f = sessions.filters;
    this.revealed = null;
    sessions.setSessionKindFilters({
      includeOneShot: r.oneShot ? false : f.includeOneShot,
      includeAutomated: r.automated ? false : f.includeAutomated,
      automatedFilterSet: r.automated ? r.automatedFilterSet : f.automatedFilterSet,
    });
  }

  /** The request that gives the other side of the comparison, or null when
   * no note is shown: in token mode, or with both kinds on and nothing revealed. */
  private hiddenComparison(params: UsageParams): UsageParams | null {
    const f = sessions.filters;
    if (this.revealed && !this.hiddenCounted) this.revealed = null;
    const r = this.revealed;
    if (this.mode === "token" || (!r && f.includeOneShot && f.includeAutomated)) return null;
    // Compare against the same scope with the revealed kinds hidden again, or
    // with every kind counted.
    return r
      ? {
          ...params,
          include_one_shot: r.oneShot ? false : f.includeOneShot,
          include_automated: r.automated ? undefined : f.includeAutomated || undefined,
        }
      : { ...params, include_one_shot: true, include_automated: true };
  }

  private async fetchHiddenCost(params: UsageParams, shown: Money, fetchVersion: number) {
    const other = this.hiddenComparison(params);
    if (!other) {
      this.hiddenCost = null;
      return;
    }
    const r = this.revealed;
    // Only the total matters, so skip the rest.
    const signal = this.nextAbortSignal("hidden");
    try {
      const data = await panelReads.run(
        () =>
          UsageService.getApiV1UsageSummary(
            { ...other, breakdowns: false, branch_breakdowns: false, session_counts: false },
            { signal },
          ),
        signal,
      );
      if (fetchVersion !== this.fetchAllVersion) return;
      const total = data.totals.totalCost.microdollars;
      const diff = r ? shown.microdollars - total : total - shown.microdollars;
      this.hiddenCost = diff > 0 ? moneyFromMicrodollars(diff) : null;
    } catch {
      // Hide stays usable beside the last amount while counted.
      if (fetchVersion === this.fetchAllVersion && !this.hiddenCounted) this.hiddenCost = null;
    } finally {
      this.clearAbortSignal("hidden", signal);
    }
  }

  private resetHiddenCostForScope(params: UsageParams): void {
    // Counting or hiding changes only the include switches, so they stay out of the scope.
    const scoped = { ...params };
    delete scoped.include_one_shot;
    delete scoped.include_automated;
    const scope = refreshScopeKey(scoped);
    if (scope === this.hiddenScope) return;
    this.hiddenScope = scope;
    this.abortPanel("hidden");
    // The reveal is about the switches and stays; the amount belongs to the old scope.
    this.hiddenCost = null;
  }

  private currentPairwisePromise: Promise<FetchResult> = Promise.resolve("ok");
  private pairwiseScope = "";
  private pairwiseNeedsValidation = false;
  private abortControllers: Partial<Record<UsagePanel, AbortController>> = {};

  private get timezone(): string {
    return Intl.DateTimeFormat().resolvedOptions().timeZone;
  }

  markNewData(): void {
    this.hasNewData = true;
  }

  private baseParams(): UsageParams {
    const sessionFilters = sessions.filters;
    const range = this.selectedTimeRange ?? {
      from: this.from,
      to: this.to,
    };
    const p: UsageParams = {
      from: range.from,
      to: range.to,
      timezone: this.timezone,
      project: sessionFilters.project || undefined,
      machine: sessionFilters.machine || undefined,
      git_branch: sessionFilters.branch || undefined,
      // Rows offered for focus already pass the name filter, so the focused
      // pair alone is the narrower of the two.
      selected_git_branch: this.focusedBranch?.token ?? (this.selectedGitBranch || undefined),
      agent: sessionFilters.agent || undefined,
      termination: sessionFilters.termination || undefined,
      min_user_messages:
        sessionFilters.minUserMessages > 0 ? sessionFilters.minUserMessages : undefined,
      include_one_shot: sessionFilters.includeOneShot,
      include_automated: sessionFilters.includeAutomated || undefined,
      active_since: sessionFilters.recentlyActive
        ? new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString()
        : undefined,
      branch_breakdowns: this.toggles.attribution.groupBy === "branch" ? true : undefined,
    };
    p.exclude_project = this.excludedProjectNames() || undefined;
    if (this.excludedProjectKeys) {
      p.exclude_project_key = this.excludedProjectKeys;
    }
    if (this.excludedAgents) {
      p.exclude_agent = this.excludedAgents;
    }
    if (this.excludedModels) {
      p.exclude_model = this.excludedModels;
    }
    if (this.selectedProjectKey) p.project_key = this.selectedProjectKey;
    if (this.selectedModel) p.model = this.selectedModel;
    return p;
  }

  // Project names the page leaves out, as a comma-separated list.
  private excludedProjectNames(): string {
    const filters = sessions.filters;
    return filters.hideUnknownProject && filters.project !== "unknown"
      ? joinCsvParts(this.excludedProjects, "unknown")
      : this.excludedProjects;
  }

  /** The project scope the page's requests apply, for the branch search. */
  get branchSearchScope(): {
    projects: string[];
    projectKey: string;
    excludeProjects: string[];
    excludeProjectKey: string;
  } {
    const excluded = this.excludedProjectNames();
    return {
      projects: sessions.filters.project ? [sessions.filters.project] : [],
      projectKey: this.selectedProjectKey,
      excludeProjects: excluded ? excluded.split(",") : [],
      excludeProjectKey: this.excludedProjectKeys,
    };
  }

  private attributionParams(): UsageParams | undefined {
    const by = this.toggles.attribution.groupBy;
    if (!this.hasSelection(by)) return undefined;
    const params = this.baseParams();
    if (by === "project") delete params.project_key;
    else if (by === "model") delete params.model;
    // Only the focus is lifted, so sibling rows stay listed. The branch
    // picker's names and the sidebar branch filter still scope the panel.
    else if (by === "branch") params.selected_git_branch = this.selectedGitBranch || undefined;
    else delete params.agent;
    return params;
  }

  get timeSeriesSummary(): UsageSummaryResponse | null {
    return this.timeSeriesContextSummary ?? this.summary;
  }

  // Chart colors and legend rank from this, so selecting never recolors or reorders series.
  // The reference stays until a refresh without a selection lands, so clearing a
  // selection, or failing to refresh after clearing, keeps them still too.
  get colorSummary(): UsageSummaryResponse | null {
    return this.referenceSummary ?? this.timeSeriesSummary;
  }

  get pairwiseModelOptions(): string[] {
    return (this.summary?.modelTotals ?? []).map((entry) => entry.model);
  }

  get pairwiseProjectOptions(): string[] {
    return (this.summary?.projectTotals ?? []).map((entry) => entry.project_key);
  }

  pairwiseProjectLabel(key: string): string {
    return this.summary?.projectTotals.find((entry) => entry.project_key === key)?.project ?? "";
  }

  mergeKnownProjects(
    projects: Array<{ project_key: string; project: string }>,
    counts: Record<string, number>,
  ): void {
    if (projects.length === 0) return;
    const byKey = new Map(this.knownProjects.map((project) => [project.id, project]));
    let changed = false;
    for (const project of projects) {
      if (!project.project_key || !project.project) continue;
      const existing = byKey.get(project.project_key);
      const count = counts[project.project_key];
      if (!existing || existing.name !== project.project || existing.count !== count) {
        byKey.set(project.project_key, {
          id: project.project_key,
          name: project.project,
          count,
        });
        changed = true;
      }
    }
    if (changed) {
      this.knownProjects = [...byKey.values()].sort(
        (a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id),
      );
    }
  }

  private pairwiseOptionsFor(dimension: UsagePairwiseDimension): string[] {
    return dimension === "project" ? this.pairwiseProjectOptions : this.pairwiseModelOptions;
  }

  private preferredPairwiseValue(dimension: UsagePairwiseDimension, fallback: string): string {
    // Usage without a known project has an empty key, which the server cannot compare.
    const options = this.pairwiseOptionsFor(dimension).filter(Boolean);
    for (const option of options) {
      if (option !== fallback) return option;
    }
    return options[0] ?? "";
  }

  private pairwiseSelectionUnavailable(): boolean {
    const { left, right } = this.pairwiseSelection;
    return (
      !!left.value &&
      !!right.value &&
      [left, right].some((side) => !this.pairwiseOptionsFor(side.dimension).includes(side.value))
    );
  }

  private clearPairwiseComparisonState(): void {
    this.pairwiseComparison = null;
    this.errors.pairwise = null;
  }

  applyDateRange(from: string, to: string) {
    if (this.isPinned && this.from === from && this.to === to) return;
    this.selectedTimeRange = null;
    this.timeSeriesContextSummary = null;
    this.isTimeRangeSummaryProvisional = false;
    this.isPinned = true;
    this.from = from;
    this.to = to;
  }

  applyRollingWindow(days: number) {
    const range = rollingRange(days);
    if (
      !this.isPinned &&
      this.windowDays === days &&
      this.from === range.from &&
      this.to === range.to
    )
      return;
    this.selectedTimeRange = null;
    this.timeSeriesContextSummary = null;
    this.isTimeRangeSummaryProvisional = false;
    this.windowDays = days;
    this.isPinned = false;
    this.rollDates();
  }

  setDateRange(from: string, to: string) {
    this.applyDateRange(from, to);
    void this.fetchAll();
  }

  setRollingWindow(days: number) {
    this.applyRollingWindow(days);
    void this.fetchAll();
  }

  setTimeRange(from: string, to: string) {
    if (
      from === to ||
      (this.selectedTimeRange?.from === from && this.selectedTimeRange.to === to)
    ) {
      return;
    }
    if (this.selectedTimeRange === null) {
      this.timeSeriesContextSummary = this.summary;
    }
    this.selectedTimeRange = { from, to };
    if (this.timeSeriesContextSummary) {
      this.summary = summaryForDateRange(this.timeSeriesContextSummary, from, to);
      this.isTimeRangeSummaryProvisional = true;
    }
    if (this.referenceSummary)
      this.attributionSummary = summaryForDateRange(this.referenceSummary, from, to);
    this.topSessions = null;
    this.errors.topSessions = null;
    void this.fetchAll({
      preserveTimeRange: true,
      refreshTimeSeriesContext: this.fullWindowPending,
    });
  }

  clearTimeRange(refresh = true) {
    if (this.selectedTimeRange === null) return;
    this.selectedTimeRange = null;
    this.restoreTimeSeriesContext();
    if (this.referenceSummary) this.attributionSummary = this.referenceSummary;
    this.isTimeRangeSummaryProvisional = false;
    if (refresh) void this.fetchAll();
  }

  private restoreTimeSeriesContext(): void {
    if (!this.timeSeriesContextSummary) return;
    this.summary = this.timeSeriesContextSummary;
    this.timeSeriesContextSummary = null;
  }

  setPairwiseSide(side: UsagePairwiseSide, updates: Partial<UsagePairwiseSideSelection>): void {
    const next: UsagePairwiseSelection = {
      left: { ...this.pairwiseSelection.left },
      right: { ...this.pairwiseSelection.right },
    };
    const prev = next[side];
    const otherSide = side === "left" ? "right" : "left";
    const other = next[otherSide];
    const dimension = updates.dimension ?? prev.dimension;
    const options = this.pairwiseOptionsFor(dimension);
    const value =
      updates.value ??
      (options.includes(prev.value) && prev.dimension === dimension
        ? prev.value
        : this.preferredPairwiseValue(dimension, other.value));

    next[side] = { dimension, value };
    // A picker change can cancel the default-pair recovery, so replace a side
    // that left the current choices instead of resending it.
    if (other.value && !this.pairwiseOptionsFor(other.dimension).includes(other.value)) {
      next[otherSide] = {
        dimension: other.dimension,
        value: this.preferredPairwiseValue(other.dimension, value),
      };
    }
    this.pairwiseSelection = next;
    if (this.summary) {
      this.clearPairwiseComparisonState();
      void this.fetchPairwise(this.baseParams());
    }
  }

  isSelected(by: GroupBy, id: string): boolean {
    if (by === "branch") return this.focusedBranch?.token === id;
    return by === "agent"
      ? sessions.isAgentSelected(id)
      : (by === "project"
          ? this.selectedProjectKey
          : groupedModelCsv(this.selectedModel, this.modelAliases)) === id;
  }

  hasSelection(by: GroupBy): boolean {
    if (by === "branch") return this.focusedBranch !== null;
    return (
      (by === "agent"
        ? sessions.filters.agent
        : by === "project"
          ? this.selectedProjectKey
          : this.selectedModel) !== ""
    );
  }

  clearSelection(by: GroupBy): void {
    if (by === "agent") {
      sessions.filters.agent = "";
      return;
    }
    if (by === "branch") this.focusedBranch = null;
    else if (by === "project") {
      this.selectedProjectKey = "";
      this.backToProjects();
    } else this.selectedModel = "";
    void this.fetchAll({ preserveTimeRange: true });
  }

  toggleSelection(by: GroupBy, id: string): void {
    const clear = this.isSelected(by, id);
    if (by === "branch") {
      this.focusedBranch = clear ? null : this.branchFocusFor(id);
      void this.fetchAll({ preserveTimeRange: true });
      return;
    }
    if (by === "agent") {
      sessions.filters.agent = clear
        ? sessions.filters.agent
            .split(",")
            .filter((agent) => agent !== id)
            .join(",")
        : id;
      return;
    }
    if (by === "project") {
      this.selectedProjectKey = clear ? "" : id;
      if (clear) this.backToProjects();
    } else this.selectedModel = clear ? "" : id;
    void this.fetchAll({ preserveTimeRange: true });
  }

  /** Records the header project as seen, so a scope the URL itself set
   * (a shared link or a history entry) keeps the exclusions it carries. */
  adoptScopedProject(): void {
    this.scopedProject = sessions.filters.project;
  }

  resetExclusionsOnScopeChange(): void {
    if (sessions.filters.project === this.scopedProject) return;
    this.adoptScopedProject();
    this.excludedProjects = "";
    this.excludedProjectKeys = "";
  }

  private dropExcludedSelection(): void {
    this.resetExclusionsOnScopeChange();
    sessions.filters.agent = sessions.filters.agent
      .split(",")
      .filter((agent) => !this.isAgentExcluded(agent))
      .join(",");
    if (this.selectedProjectKey && this.isProjectKeyExcluded(this.selectedProjectKey)) {
      this.selectedProjectKey = "";
      this.backToProjects();
    }
    if (this.focusedBranch && this.isProjectKeyExcluded(this.focusedBranch.projectKey))
      this.focusedBranch = null;
    if (
      this.selectedModel &&
      (this.isModelExcluded(this.selectedModel) ||
        this.isModelExcluded(groupedModelCsv(this.selectedModel, this.modelAliases)))
    )
      this.selectedModel = "";
  }

  // Toggle an item's exclusion. Clicking an included item
  // excludes it; clicking an excluded item re-includes it.
  toggleProject(name: string): void {
    this.excludedProjects = this.toggleCsv(this.excludedProjects, name);
    void this.fetchAll();
  }

  toggleProjectKey(key: string, options: { preserveTimeRange?: boolean } = {}): void {
    const previous = this.excludedProjectKeys;
    const hadSelectedTimeRange = options.preserveTimeRange && this.selectedTimeRange !== null;
    this.excludedProjectKeys = this.toggleCsv(this.excludedProjectKeys, key);
    const changed = this.excludedProjectKeys;
    void this.fetchAllWithResult(options).then((result) => {
      if (result !== "error" || !hadSelectedTimeRange || this.excludedProjectKeys !== changed)
        return;
      this.excludedProjectKeys = previous;
      void this.fetchAll({ preserveTimeRange: true });
    });
  }

  toggleAgent(name: string, options: { preserveTimeRange?: boolean } = {}): void {
    const previous = this.excludedAgents;
    const hadSelectedTimeRange = options.preserveTimeRange && this.selectedTimeRange !== null;
    this.excludedAgents = this.toggleCsv(this.excludedAgents, name);
    const changed = this.excludedAgents;
    void this.fetchAllWithResult(options).then((result) => {
      if (result !== "error" || !hadSelectedTimeRange || this.excludedAgents !== changed) return;
      this.excludedAgents = previous;
      void this.fetchAll({ preserveTimeRange: true });
    });
  }

  get modelAliases(): Record<string, string> {
    return this.summary?.model_aliases ?? {};
  }

  get displayedModels(): string {
    return excludedModelGroups(this.excludedModels, this.modelAliases).csv;
  }

  get partlyExcludedModelCount(): number {
    return excludedModelGroups(this.excludedModels, this.modelAliases).partial;
  }

  toggleModel(name: string, options: { preserveTimeRange?: boolean } = {}): void {
    const previous = this.excludedModels;
    const hadSelectedTimeRange = options.preserveTimeRange && this.selectedTimeRange !== null;
    this.excludedModels = toggleGroupedModel(this.excludedModels, name, this.modelAliases, true);
    const changed = this.excludedModels;
    void this.fetchAllWithResult(options).then((result) => {
      if (result !== "error" || !hadSelectedTimeRange || this.excludedModels !== changed) return;
      this.excludedModels = previous;
      void this.fetchAll({ preserveTimeRange: true });
    });
  }

  // The row a click focused, found in whichever loaded summary lists it. A
  // row left over from before the picker's names changed is outside them and
  // cannot be focused: the focus is sent in place of the names.
  private branchFocusFor(
    token: string,
  ): { token: string; projectKey: string; label: string } | null {
    const names = this.selectedGitBranch ? this.selectedGitBranch.split(BRANCH_LIST_SEP) : [];
    for (const summary of [this.attributionSummary, this.summary, this.referenceSummary]) {
      const row = summary?.branchTotals.find(
        (total) => branchFilterToken(total.project_key, total.branch) === token,
      );
      if (row && names.length > 0 && !names.includes(branchFilterValue(row.branch))) return null;
      if (row)
        return {
          token,
          projectKey: row.project_key,
          label: branchLabel(
            row.project || m.insights_page_unassigned_project(),
            row.branch,
            m.shared_no_branch(),
          ),
        };
    }
    return null;
  }

  /** Replaces the branch picker's names. Editing the names drops the focus. */
  setBranchNames(names: string[]): void {
    this.selectedGitBranch = branchNameList(names.join(BRANCH_LIST_SEP));
    this.focusedBranch = null;
    void this.fetchAll();
  }

  private toggleCsv(csv: string, name: string): string {
    const current = csv ? csv.split(",") : [];
    const idx = current.indexOf(name);
    if (idx >= 0) {
      current.splice(idx, 1);
    } else {
      current.push(name);
    }
    return current.join(",");
  }

  // An item is "excluded" if it appears in the excluded CSV.
  // The UI shows a check for items NOT excluded (i.e., visible).
  isProjectExcluded(name: string): boolean {
    if (!this.excludedProjects) return false;
    return this.excludedProjects.split(",").includes(name);
  }

  isProjectKeyExcluded(key: string): boolean {
    if (!this.excludedProjectKeys) return false;
    return this.excludedProjectKeys.split(",").includes(key);
  }

  isAgentExcluded(name: string): boolean {
    if (!this.excludedAgents) return false;
    return this.excludedAgents.split(",").includes(name);
  }

  isModelExcluded(name: string): boolean {
    if (!this.excludedModels) return false;
    return this.excludedModels.split(",").includes(name);
  }

  selectAllProjects(): void {
    this.excludedProjects = "";
    this.excludedProjectKeys = "";
    void this.fetchAll();
  }

  deselectAllProjectKeys(all: string[]): void {
    const excluded = new Set(
      this.excludedProjectKeys ? this.excludedProjectKeys.split(",").filter(Boolean) : [],
    );
    for (const key of all) excluded.add(key);
    this.excludedProjectKeys = [...excluded].join(",");
    void this.fetchAll();
  }

  selectAllAgents(): void {
    this.excludedAgents = "";
    void this.fetchAll();
  }

  deselectAllAgents(all: string[]): void {
    this.excludedAgents = all.join(",");
    void this.fetchAll();
  }

  selectAllModels(): void {
    this.excludedModels = "";
    void this.fetchAll();
  }

  deselectAllModels(all: string[]): void {
    this.excludedModels = joinCsvParts(this.excludedModels, all.join(","));
    void this.fetchAll();
  }

  clearFilters(refresh = true): void {
    this.selectedProjectKey = "";
    this.selectedModel = "";
    this.focusedBranch = null;
    this.backToProjects();
    this.excludedProjects = "";
    this.excludedProjectKeys = "";
    this.excludedAgents = "";
    this.selectedGitBranch = "";
    this.excludedModels = "";
    if (refresh) void this.fetchAll();
  }

  get hasActiveFilters(): boolean {
    return (
      this.selectedProjectKey !== "" ||
      this.selectedModel !== "" ||
      this.focusedBranch !== null ||
      this.excludedProjects !== "" ||
      this.excludedProjectKeys !== "" ||
      this.excludedAgents !== "" ||
      this.selectedGitBranch !== "" ||
      this.excludedModels !== ""
    );
  }

  get isQuerying(): boolean {
    // The hidden-spend read is a side note and never gates the page.
    return Object.entries(this.querying).some(([panel, busy]) => busy && panel !== "hidden");
  }

  setMode(mode: UsageMode): boolean {
    if (this.mode === mode) return false;
    this.mode = mode;
    this.hiddenCost = null;
    if (mode === "cost" && this.summary) {
      void this.fetchHiddenCost(
        this.baseParams(),
        this.summary.totals.totalCost,
        this.fetchAllVersion,
      );
    }
    if (this.zoomedProject?.key) void this.fetchZoom();
    this.invalidatePanel("topSessions");
    this.topSessions = null;
    this.errors.topSessions = null;
    this.loading.topSessions = false;
    return true;
  }

  setSelectedTokenTypes(selected: readonly UsageTokenType[]): boolean {
    const canonical = canonicalTokenTypes(selected);
    if (canonical.length === 0) return false;
    if (
      canonical.length === this.selectedTokenTypes.length &&
      canonical.every((tokenType, index) => tokenType === this.selectedTokenTypes[index])
    ) {
      return false;
    }
    this.selectedTokenTypes = canonical;
    if (this.zoomedProject?.key) void this.fetchZoom();
    this.invalidatePanel("topSessions");
    this.topSessions = null;
    this.errors.topSessions = null;
    this.loading.topSessions = false;
    return true;
  }

  setTimeSeriesGroupBy(g: GroupBy) {
    this.setGroupBy(g);
  }

  setTimeSeriesView(v: TimeSeriesView) {
    this.toggles.timeSeries.view = v;
    saveToggles(this.toggles);
  }

  setAttributionGroupBy(g: GroupBy) {
    this.setGroupBy(g);
  }

  private setGroupBy(g: GroupBy): void {
    const previous = this.toggles.attribution.groupBy;
    if (g === previous) return;
    this.toggles.timeSeries.groupBy = g;
    this.toggles.attribution.groupBy = g;
    saveToggles(this.toggles);
    this.backToProjects();
    if (this.hasSelection(previous) || this.hasSelection(g))
      void this.fetchAll({ preserveTimeRange: true });
    else if (g === "branch" && !this.summaryHasBranchBreakdowns)
      void this.fetchAll({ preserveTimeRange: true });
  }

  setAttributionView(v: AttributionView) {
    this.toggles.attribution.view = v;
    saveToggles(this.toggles);
  }

  setAttributionTileScale(scale: TreemapScale) {
    this.toggles.attribution.tileScale = scale;
    saveToggles(this.toggles);
  }

  private rollDates(): void {
    if (this.isPinned) return;
    const { from, to } = rollingRange(this.windowDays);
    this.from = from;
    this.to = to;
  }

  async fetchAll(options: FetchAllOptions = {}): Promise<void> {
    await this.fetchAllWithResult(options);
  }

  private async fetchAllWithResult(options: FetchAllOptions = {}): Promise<FetchResult> {
    // A failed read waits for another event or poll; events during this read mark pending again.
    this.hasNewData = false;
    this.dropExcludedSelection();
    const startedAt = performance.now();
    this.lastFetchStartedAt = startedAt;
    this.stepTimings.clear();
    const live = this.liveQuery.begin(startedAt);
    try {
      return await this.fetchAllSteps(startedAt, options);
    } finally {
      this.liveQuery.end(live);
    }
  }

  private async fetchAllSteps(startedAt: number, options: FetchAllOptions): Promise<FetchResult> {
    const hadSelectedRange = this.selectedTimeRange !== null;
    if (!options.preserveTimeRange && this.selectedTimeRange !== null) {
      this.selectedTimeRange = null;
      this.restoreTimeSeriesContext();
      this.isTimeRangeSummaryProvisional = false;
    }
    const fetchVersion = ++this.fetchAllVersion;
    this.invalidatePanel("pairwise");
    this.invalidatePanel("zoom");
    this.invalidatePanel("topSessions");
    this.rollDates();
    saveUsageFilters(this);
    const params = this.baseParams();
    this.resetHiddenCostForScope(params);
    const contextParams =
      options.preserveTimeRange && options.refreshTimeSeriesContext !== false && hadSelectedRange
        ? { ...params, from: this.from, to: this.to }
        : undefined;
    if (contextParams || this.selectedTimeRange === null) this.fullWindowPending = true;
    const summaryPromise = this.fetchSummary({
      loadComparison: false,
      params,
      contextParams,
    });
    const comparisonPromise = this.fetchComparison(this.versions.summary, params, summaryPromise);
    void this.fetchPairwise(
      params,
      refreshScopeKey(params) !== this.pairwiseScope || this.pairwiseComparison === null,
    );
    const topSessionsPromise = this.fetchTopSessions(params);
    const zoomPromise = this.fetchZoom(params);
    const loadedSummary = await summaryPromise;
    if (fetchVersion !== this.fetchAllVersion) {
      await Promise.all([topSessionsPromise, zoomPromise]);
      return "aborted";
    }
    const rangeRestored = options.preserveTimeRange && hadSelectedRange && !this.selectedTimeRange;
    const scopeRecovered =
      loadedSummary?.projectScopeRecovered ||
      rangeRestored ||
      (params.project_key && !this.selectedProjectKey) ||
      (params.exclude_project_key && !this.excludedProjectKeys);
    const recoveredParams = loadedSummary?.params ?? (scopeRecovered ? this.baseParams() : params);
    if (scopeRecovered) void this.fetchPairwise(recoveredParams, true);
    if (loadedSummary) {
      const selection = this.pairwiseSelection;
      if (!!selection.left.value !== !!selection.right.value) {
        const side = selection.left.value ? "right" : "left";
        const value = this.preferredPairwiseValue(
          selection[side].dimension,
          selection[side === "left" ? "right" : "left"].value,
        );
        if (value) this.setPairwiseSide(side, { value });
      }
    }
    if (!loadedSummary) {
      this.abortPanel("comparison");
      await Promise.all([topSessionsPromise, zoomPromise]);
      if (fetchVersion !== this.fetchAllVersion) return "aborted";
      if (rangeRestored) {
        this.invalidatePanel("topSessions");
        this.topSessions = null;
        this.errors.topSessions = null;
        await Promise.all([
          this.fetchTopSessions(recoveredParams),
          this.fetchZoom(recoveredParams),
        ]);
      }
      await this.awaitPairwise();
      return "error";
    }
    void this.fetchHiddenCost(
      loadedSummary.params,
      loadedSummary.summary.totals.totalCost,
      fetchVersion,
    );
    const currentTopSessionsPromise = loadedSummary.projectScopeRecovered
      ? topSessionsPromise.then(() => {
          if (fetchVersion !== this.fetchAllVersion) return "aborted";
          return this.fetchTopSessions(loadedSummary.params);
        })
      : topSessionsPromise;
    const currentZoomPromise = loadedSummary.projectScopeRecovered
      ? zoomPromise.then(() => {
          if (fetchVersion !== this.fetchAllVersion) return "aborted";
          return this.fetchZoom(loadedSummary.params);
        })
      : zoomPromise;
    const currentComparisonPromise = loadedSummary.projectScopeRecovered
      ? comparisonPromise.then(() => {
          if (fetchVersion !== this.fetchAllVersion) return "aborted";
          return this.fetchComparison(
            loadedSummary.version,
            loadedSummary.params,
            Promise.resolve(loadedSummary),
          );
        })
      : comparisonPromise;
    const [topSessionsResult, loadedZoomResult, comparisonResult] = await Promise.all([
      currentTopSessionsPromise,
      currentZoomPromise,
      currentComparisonPromise,
    ]);
    let pairwiseResult = await this.awaitPairwise();
    if (
      fetchVersion === this.fetchAllVersion &&
      this.pairwiseNeedsValidation &&
      this.pairwiseSelectionUnavailable()
    ) {
      this.clearPairwiseComparisonState();
      void this.fetchPairwise(loadedSummary.params, true);
      pairwiseResult = await this.awaitPairwise();
    }
    const zoomResult = this.zoomedProject === null ? "ok" : loadedZoomResult;
    if (
      fetchVersion === this.fetchAllVersion &&
      topSessionsResult === "ok" &&
      zoomResult === "ok" &&
      comparisonResult === "ok" &&
      pairwiseResult === "ok"
    ) {
      this.markRefreshComplete(startedAt);
      return "ok";
    }
    if (
      fetchVersion !== this.fetchAllVersion ||
      topSessionsResult === "aborted" ||
      zoomResult === "aborted" ||
      comparisonResult === "aborted" ||
      pairwiseResult === "aborted"
    ) {
      return "aborted";
    }
    return "error";
  }

  async fetchSummary(
    options: {
      loadComparison?: boolean;
      params?: UsageParams;
      contextParams?: UsageParams;
      recoverProjectScope?: boolean;
    } = {},
  ): Promise<LoadedUsageSummary | null> {
    const loadComparison = options.loadComparison ?? true;
    const recoverProjectScope = options.recoverProjectScope ?? true;
    const attributionParams = this.attributionParams();
    const v = ++this.versions.summary;
    this.abortPanel("comparison");
    const signal = this.nextAbortSignal("summary");
    const getSummary = (step: PanelStep, params: UsageParams, partial = false) =>
      step.send(
        () =>
          UsageService.getApiV1UsageSummary({ ...params, group_models: true, partial }, { signal }),
        signal,
      );
    // Only show the skeleton when we don't already have data to
    // display. Refetches triggered by live events or filter changes
    // replace data in place instead of flashing to loading state.
    const isFirstLoad = this.summary === null;
    if (isFirstLoad) this.loading.summary = true;
    // Clear errors only on first load; on refetch, keep any prior
    // error state in place until we have a definitive result.
    if (isFirstLoad) this.errors.summary = null;
    const started = performance.now();
    const summaryStep = this.panelStep("summary");
    const contextStep = this.panelStep("contextSummary");
    const attributionStep = this.panelStep("attributionSummary");
    const referenceStep = this.panelStep("referenceSummary");
    // Unbrushed, the attribution request already covers the full window.
    const referenceParams =
      attributionParams && options.contextParams
        ? { ...attributionParams, from: options.contextParams.from, to: options.contextParams.to }
        : undefined;
    let status: Extract<PerfEntryStatus, "ok" | "error" | "aborted"> = "ok";
    const params = options.params ?? this.baseParams();
    // A request without breakdowns will replace a summary that has them, so
    // choosing Branch while it is pending must still reload.
    if (params.branch_breakdowns !== true) this.summaryHasBranchBreakdowns = false;
    const scope = refreshScopeKey(params);
    const heldParams: UsageParams = { ...params, from: this.from, to: this.to };
    const heldScope = refreshScopeKey(heldParams);
    if (this.catchingUpScope !== scope) this.catchingUpScope = null;
    try {
      const contextParams = options.contextParams;
      let data: UsageSummaryResponse;
      let contextData: UsageSummaryResponse | null = null;
      let attributionData: UsageSummaryResponse | null = null;
      let referenceData: UsageSummaryResponse | null = null;
      const firstPromise = getSummary(summaryStep, params, true);
      const rest = Promise.all([
        contextParams ? getSummary(contextStep, contextParams, true) : null,
        attributionParams ? getSummary(attributionStep, attributionParams, true) : null,
        referenceParams ? getSummary(referenceStep, referenceParams, true) : null,
      ]);
      void rest.catch(() => {});
      data = await firstPromise;
      if (!data.catchingUp) [contextData, attributionData, referenceData] = await rest;
      if (this.versions.summary !== v) return null;
      if (
        data.catchingUp ||
        [contextData, attributionData, referenceData].some((result) => result?.catchingUp)
      ) {
        if (this.heldScope !== heldScope) {
          this.attributionSummary = null;
          this.referenceSummary = null;
          this.timeSeriesContextSummary = null;
          this.fullWindowPending = true;
        }
        this.heldScope = heldScope;
        this.summary = data;
        this.catchingUpScope = scope;
        this.isTimeRangeSummaryProvisional = false;
        this.loading.summary = false;
        this.errors.summary = null;
        [data, contextData, attributionData, referenceData] = await Promise.all([
          getSummary(summaryStep, params),
          contextParams ? getSummary(contextStep, contextParams) : null,
          attributionParams ? getSummary(attributionStep, attributionParams) : null,
          referenceParams ? getSummary(referenceStep, referenceParams) : null,
        ]);
      }
      if (this.versions.summary === v) {
        this.summary = data;
        this.summaryHasBranchBreakdowns = params.branch_breakdowns === true;
        this.heldScope = heldScope;
        this.catchingUpScope = null;
        if (contextData !== null || this.selectedTimeRange === null) this.fullWindowPending = false;
        this.attributionSummary = attributionData;
        if (!attributionParams) this.referenceSummary = null;
        else if (referenceData || !this.selectedTimeRange)
          this.referenceSummary = referenceData ?? attributionData;
        // Both responses are applied together, so each request's apply
        // phase starts once the later body has arrived; the earlier one
        // shows a gap while it waited for its sibling.
        const bodies = [data, contextData, attributionData, referenceData]
          .map((body) => responseTimingOf(body)?.bodyAt)
          .filter((at): at is number => at !== undefined);
        const applyStartedAt = bodies.length > 0 ? Math.max(...bodies) : undefined;
        this.noteStep("summary", summaryStep.id, started, data, applyStartedAt);
        if (contextData !== null) {
          this.noteStep("contextSummary", contextStep.id, started, contextData, applyStartedAt);
        }
        if (attributionData)
          this.noteStep(
            "attributionSummary",
            attributionStep.id,
            started,
            attributionData,
            applyStartedAt,
          );
        if (referenceData)
          this.noteStep(
            "referenceSummary",
            referenceStep.id,
            started,
            referenceData,
            applyStartedAt,
          );
        this.isTimeRangeSummaryProvisional = false;
        if (contextData !== null) {
          this.timeSeriesContextSummary = contextData;
        } else if (this.selectedTimeRange === null) {
          this.timeSeriesContextSummary = null;
        }
        this.errors.summary = null;
        const loaded = {
          version: v,
          summary: data,
          params,
          projectScopeRecovered: false,
        };
        if (loadComparison) {
          void this.fetchComparison(v, params, Promise.resolve(loaded));
          void this.fetchPairwise(params, this.pairwiseSelectionUnavailable());
        }
        return loaded;
      }
      return null;
    } catch (e) {
      if (isAbortError(e)) {
        status = "aborted";
        return null;
      }
      status = "error";
      if (
        recoverProjectScope &&
        this.versions.summary === v &&
        (this.excludedProjectKeys !== "" ||
          this.selectedProjectKey !== "" ||
          this.focusedBranch !== null) &&
        isUnknownProjectKeyError(e)
      ) {
        // The API does not say which opaque key failed, so every one goes.
        this.excludedProjectKeys = "";
        this.focusedBranch = null;
        if (this.selectedProjectKey) {
          this.selectedProjectKey = "";
          this.backToProjects();
        }
        this.invalidatePanel("pairwise");
        this.abortPanel("topSessions");
        const recoveredParams = this.baseParams();
        const loaded = await this.fetchSummary({
          loadComparison,
          params: recoveredParams,
          contextParams: options.contextParams
            ? {
                ...recoveredParams,
                from: options.contextParams.from,
                to: options.contextParams.to,
              }
            : undefined,
          recoverProjectScope: false,
        });
        return loaded === null ? null : { ...loaded, projectScopeRecovered: true };
      }
      if (this.versions.summary === v) {
        // Rejected machine filters invalidate every cached scope.
        if (e instanceof ApiError && e.code === "invalid_machine_filter") {
          this.catchingUpScope = null;
          this.summary = null;
          this.attributionSummary = null;
          this.referenceSummary = null;
          this.timeSeriesContextSummary = null;
          this.isTimeRangeSummaryProvisional = false;
          this.topSessions = null;
          this.errors.summary = e.message;
        } else if (
          this.isTimeRangeSummaryProvisional &&
          this.selectedTimeRange !== null &&
          this.timeSeriesContextSummary !== null
        ) {
          this.invalidatePanel("pairwise");
          this.restoreTimeSeriesContext();
          this.selectedTimeRange = null;
          this.isTimeRangeSummaryProvisional = false;
          this.errors.summary = e instanceof Error ? e.message : m.shared_failed_to_load();
          this.attributionSummary = this.referenceSummary;
          const restoredAttributionParams = this.attributionSummary
            ? undefined
            : this.attributionParams();
          if (restoredAttributionParams) {
            try {
              const restoredAttribution = await getSummary(
                attributionStep,
                restoredAttributionParams,
              );
              if (this.versions.summary === v) {
                this.attributionSummary = restoredAttribution;
                this.referenceSummary = restoredAttribution;
              }
            } catch (attributionError) {
              if (!isAbortError(attributionError))
                console.warn("usage attribution restore failed:", attributionError);
            }
          }
        } else {
          // The last good summary stays loaded so the charts keep their
          // colors. It may answer other filters or dates, so while this error
          // stands the summary cards show no totals and no panel claims the
          // period is empty.
          this.errors.summary = e instanceof Error ? e.message : m.shared_failed_to_load();
        }
      }
    } finally {
      this.recordStep("summary", started, status);
      summaryStep.end();
      contextStep.end();
      attributionStep.end();
      referenceStep.end();
      // A failed or provisional load can leave reads under this signal queued or in flight.
      if (this.abortControllers.summary?.signal === signal) this.abortPanel("summary");
      if (this.versions.summary === v) {
        this.loading.summary = false;
      }
    }
    return null;
  }

  private async fetchComparison(
    summaryVersion: number,
    params: UsageParams,
    summary: Promise<LoadedUsageSummary | null>,
  ): Promise<FetchResult> {
    if (this.versions.summary !== summaryVersion) return "aborted";
    const signal = this.nextAbortSignal("comparison");
    const started = performance.now();
    const step = this.panelStep("comparison");
    let status: Extract<PerfEntryStatus, "ok" | "error" | "aborted"> = "ok";
    try {
      const [comparison, loaded] = await Promise.all([
        // The card uses the summary total and priorTotalCost for its percentage, so this request needn't wait for Summary.
        step.send(
          () =>
            UsageService.getApiV1UsageComparison(
              { ...params, current_microdollars: 0 },
              { signal },
            ),
          signal,
        ),
        summary,
      ]);
      if (loaded && this.versions.summary === summaryVersion) {
        const applyStartedAt = performance.now();
        this.summary = { ...loaded.summary, comparison };
        this.noteStep("comparison", step.id, started, comparison, applyStartedAt);
        return "ok";
      }
      return "aborted";
    } catch (e) {
      if (isAbortError(e)) {
        status = "aborted";
        return "aborted";
      }
      status = "error";
      if (this.versions.summary === summaryVersion) {
        console.warn("usage.fetchComparison failed:", e);
      }
      return "error";
    } finally {
      this.recordStep("comparison", started, status);
      step.end();
      this.clearAbortSignal("comparison", signal);
    }
  }

  private currentPairwiseParams(params: UsageParams): UsagePairwiseParams | null {
    const selection = this.pairwiseSelection;
    if (!selection.left.value || !selection.right.value) {
      return null;
    }
    return {
      ...params,
      left_dimension: selection.left.dimension,
      left_value: selection.left.value,
      right_dimension: selection.right.dimension,
      right_value: selection.right.value,
    };
  }

  private async awaitPairwise(): Promise<FetchResult> {
    const current = this.currentPairwisePromise;
    const result = await current;
    return current === this.currentPairwisePromise ? result : this.awaitPairwise();
  }

  private fetchPairwise(params: UsageParams, fallbackToDefault = false): Promise<FetchResult> {
    const scope = refreshScopeKey(params);
    if (scope !== this.pairwiseScope) this.clearPairwiseComparisonState();
    this.pairwiseScope = scope;
    this.currentPairwisePromise = this.loadPairwise(params, fallbackToDefault);
    return this.currentPairwisePromise;
  }

  private async loadPairwise(
    params: UsageParams,
    fallbackToDefault: boolean,
  ): Promise<FetchResult> {
    const pairwiseVersion = ++this.versions.pairwise;
    const request = this.currentPairwiseParams(params);
    this.pairwiseNeedsValidation = !!request && !fallbackToDefault;
    if (request && fallbackToDefault) request.fallback_to_default = true;
    const useDefault = !this.pairwiseSelection.left.value && !this.pairwiseSelection.right.value;
    if (!request && !useDefault) {
      this.pairwiseComparison = null;
      this.errors.pairwise = null;
      this.loading.pairwise = false;
      this.abortPanel("pairwise");
      return "ok";
    }
    const signal = this.nextAbortSignal("pairwise");
    const isFirstLoad = this.pairwiseComparison === null;
    if (isFirstLoad) this.loading.pairwise = true;
    if (isFirstLoad) this.errors.pairwise = null;
    const started = performance.now();
    const step = this.panelStep("pairwise");
    let status: Extract<PerfEntryStatus, "ok" | "error" | "aborted"> = "ok";
    try {
      const comparison = await step.send(
        () =>
          UsageService.getApiV1UsagePairwiseComparison(
            { ...(request ?? params), group_models: true },
            { signal },
          ),
        signal,
      );
      if (this.versions.pairwise === pairwiseVersion) {
        if (
          (comparison.left.dimension === "model" || comparison.left.dimension === "project") &&
          (comparison.right.dimension === "model" || comparison.right.dimension === "project")
        ) {
          this.pairwiseSelection = {
            left: { dimension: comparison.left.dimension, value: comparison.left.value ?? "" },
            right: { dimension: comparison.right.dimension, value: comparison.right.value ?? "" },
          };
        } else if (!request || fallbackToDefault) {
          this.pairwiseSelection = emptyPairwiseSelection();
        }
        this.pairwiseComparison = comparison;
        this.errors.pairwise = null;
        this.noteStep("pairwise", step.id, started, comparison);
        return "ok";
      }
      return "aborted";
    } catch (e) {
      if (isAbortError(e)) {
        status = "aborted";
        return "aborted";
      }
      status = "error";
      if (this.versions.pairwise === pairwiseVersion) {
        if (e instanceof ApiError && e.code === "invalid_machine_filter")
          this.pairwiseComparison = null;
        // A comparison from an earlier load stays on screen with the error above it.
        this.errors.pairwise = e instanceof Error ? e.message : m.shared_failed_to_load();
      }
      return "error";
    } finally {
      this.recordStep("pairwise", started, status);
      step.end();
      this.clearAbortSignal("pairwise", signal);
      if (this.versions.pairwise === pairwiseVersion) {
        this.loading.pairwise = false;
      }
    }
  }

  backToProjects(): void {
    this.invalidatePanel("zoom");
    this.zoomed = false;
    this.zoomRows = null;
    this.errors.zoom = null;
  }

  setOpenProject(key: string | null): void {
    if (key === null) {
      this.backToProjects();
      return;
    }
    const needsFocus = !this.isSelected("project", key);
    this.selectedProjectKey = key;
    this.zoomed = true;
    if (needsFocus) void this.fetchAll({ preserveTimeRange: true });
    else void this.fetchZoom();
  }

  async fetchZoom(params: UsageParams = this.baseParams()): Promise<FetchResult> {
    const projectKey = this.zoomedProject?.key;
    if (!projectKey) return "ok";
    return this.fetchRanking("zoom", { ...params, group_by: "group", limit: 100 });
  }

  async fetchTopSessions(params: UsageParams | null = null): Promise<FetchResult> {
    return this.fetchRanking("topSessions", params ?? this.baseParams());
  }

  private async fetchRanking(
    panel: "topSessions" | "zoom",
    query: UsageParams & { group_by?: "group"; limit?: number },
  ): Promise<FetchResult> {
    const version = ++this.versions[panel];
    const signal = this.nextAbortSignal(panel);
    const ranking = {
      sort: this.mode === "token" ? "tokens" : "cost",
      token_types:
        this.mode === "token" && this.selectedTokenTypes.length < ALL_TOKEN_TYPES.length
          ? this.selectedTokenTypes.join(",")
          : undefined,
    } as const;
    if (panel === "zoom") {
      // Rows from another range or scope are wrong, so clear them. A metric or
      // token-type change, a refresh, or a remount keeps them, even if it fails,
      // unless the server cut the list at the limit: the new metric can pick
      // other rows out of the remainder.
      const scope = refreshScopeKey(query);
      const rankingKey = JSON.stringify(ranking);
      const cut = this.zoomRows?.some((row) => !row.groupKey && !row.sessionId) ?? false;
      if (scope !== this.zoomScope || (cut && rankingKey !== this.zoomRanking))
        this.zoomRows = null;
      this.zoomScope = scope;
      this.zoomRanking = rankingKey;
    }
    const isFirstLoad = (panel === "zoom" ? this.zoomRows : this.topSessions) === null;
    if (isFirstLoad) {
      this.loading[panel] = true;
      this.errors[panel] = null;
    }
    const started = performance.now();
    const step = this.panelStep(panel);
    let status: Extract<PerfEntryStatus, "ok" | "error" | "aborted"> = "ok";
    try {
      const data = await step.send(
        () => UsageService.getApiV1UsageTopSessions({ ...query, ...ranking }, { signal }),
        signal,
      );
      if (this.versions[panel] !== version) return "aborted";
      if (panel === "zoom") this.zoomRows = data;
      else this.topSessions = data;
      this.errors[panel] = null;
      this.noteStep(panel, step.id, started, data);
      return "ok";
    } catch (error) {
      status = isAbortError(error) ? "aborted" : "error";
      if (status === "error" && this.versions[panel] === version) {
        if (error instanceof ApiError && error.code === "invalid_machine_filter") {
          if (panel === "zoom") this.zoomRows = null;
          else this.topSessions = null;
          this.errors[panel] = error.message;
        } else {
          // Zoom rows from an earlier load stay under the error; the top
          // sessions table shows the error in place of its rows.
          this.errors[panel] = error instanceof Error ? error.message : m.shared_failed_to_load();
        }
      }
      return status;
    } finally {
      this.recordStep(panel, started, status);
      step.end();
      this.clearAbortSignal(panel, signal);
      if (this.versions[panel] === version) this.loading[panel] = false;
    }
  }

  private invalidatePanel(panel: Endpoint): void {
    this.versions[panel]++;
    this.abortPanel(panel);
  }

  private abortPanel(panel: UsagePanel): void {
    this.abortControllers[panel]?.abort();
    delete this.abortControllers[panel];
    this.querying[panel] = false;
    if (panel === "pairwise" || panel === "zoom") {
      this.loading[panel] = false;
    }
  }

  private nextAbortSignal(panel: UsagePanel): AbortSignal {
    this.abortControllers[panel]?.abort();
    const controller = new AbortController();
    this.abortControllers[panel] = controller;
    this.querying[panel] = true;
    return controller.signal;
  }

  private clearAbortSignal(panel: UsagePanel, signal: AbortSignal): boolean {
    if (this.abortControllers[panel]?.signal === signal) {
      delete this.abortControllers[panel];
      this.querying[panel] = false;
      return true;
    }
    return false;
  }

  cancelInFlightReads(): void {
    this.fetchAllVersion++;
    this.liveQuery.end();
    this.versions.summary++;
    this.versions.pairwise++;
    this.versions.topSessions++;
    this.versions.zoom++;
    for (const panel of Object.keys(this.abortControllers) as UsagePanel[]) {
      this.abortControllers[panel]?.abort();
      delete this.abortControllers[panel];
      this.querying[panel] = false;
    }
    this.loading.summary = false;
    this.loading.pairwise = false;
    this.loading.topSessions = false;
    this.loading.zoom = false;
  }

  private markRefreshComplete(startedAt: number): void {
    this.lastUpdatedAt = Date.now();
    this.lastQueryDurationMs = performance.now() - startedAt;
    this.lastQuerySteps = USAGE_STEP_ORDER.flatMap((name) => this.stepTimings.get(name) ?? []);
  }

  private recordStep(
    panel: UsagePanel,
    startedAt: number,
    status: "ok" | "error" | "aborted",
  ): void {
    perf.recordPanel({
      route: "usage",
      name: panel,
      durationMs: performance.now() - startedAt,
      status,
    });
  }

  // A panel's reads under the shared read limit. Its live step starts when the
  // first one is sent, and a read sent after `end` starts no step.
  private panelStep(name: UsageStep) {
    let id = 0;
    let ended = false;
    return {
      get id() {
        return id;
      },
      send: <T>(read: () => Promise<T>, signal: AbortSignal): Promise<T> =>
        panelReads.run(() => {
          if (!ended) id ||= this.liveQuery.start(name, performance.now());
          return read();
        }, signal),
      end: () => {
        ended = true;
        this.liveQuery.abandon(id);
      },
    };
  }

  // Called once a request's data is applied: the step spans request sent to
  // data applied and carries the request's wait/download/apply phases.
  // `liveStep` is the handle the live query gave the request when it began.
  private noteStep(
    step: UsageStep,
    liveStep: number,
    startedAt: number,
    data: unknown,
    applyStartedAt?: number,
  ): void {
    const timing = queryStepFrom(
      step,
      responseTimingOf(data),
      startedAt,
      performance.now(),
      this.lastFetchStartedAt,
      applyStartedAt,
    );
    this.stepTimings.set(step, timing);
    this.liveQuery.settle(liveStep, timing);
  }
}

export const usage = new UsageStore();
