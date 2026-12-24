import { groupedModelCsv, toggleGroupedModel } from "../utils/model-groups.js";
import { m } from "../i18n/index.js";
import { queryStepFrom, refreshScopeKey, type QueryStep } from "../utils/refresh.js";
import { LiveQuery } from "../utils/liveQuery.svelte.js";
import type { AutomatedScope } from "../api/types.js";
import type {
  AnalyticsSummaryResponse as AnalyticsSummary,
  DbActivityResponse as ActivityResponse,
  DbProjectsAnalyticsResponse as ProjectsAnalyticsResponse,
  DbHourOfWeekResponse as HourOfWeekResponse,
  DbSessionShapeResponse as SessionShapeResponse,
  DbVelocityResponse as VelocityResponse,
  DbToolsAnalyticsResponse as ToolsAnalyticsResponse,
  DbSkillsAnalyticsResponse as SkillsAnalyticsResponse,
  DbSignalsAnalyticsResponse as SignalsAnalyticsResponse,
} from "../api/generated/index.js";
import {
  AnalyticsService,
  type DbHeatmapResponse,
  type DbTopSessionsResponse,
} from "../api/generated/index";
import {
  ApiError,
  failureCode,
  type FailureCode,
  isAbortError,
  responseTimingOf,
} from "../api/runtime.js";
import { shouldExcludeUnknownProject } from "./sessionFilters.js";
import { sessions } from "./sessions.svelte.js";
import { perf, type PerfEntryStatus } from "./perf.svelte.js";
import { rollingRange, today } from "../utils/dates.js";
import { panelReads } from "../utils/limit.js";
import { BRANCH_LIST_SEP } from "../branchFilters.js";

export const ANALYTICS_DEFAULT_WINDOW_DAYS = 365;

type AnalyticsParams = NonNullable<Parameters<typeof AnalyticsService.getApiV1AnalyticsSummary>[0]>;
type ActivityParams = NonNullable<Parameters<typeof AnalyticsService.getApiV1AnalyticsActivity>[0]>;
type HeatmapParams = NonNullable<Parameters<typeof AnalyticsService.getApiV1AnalyticsHeatmap>[0]>;
type TopSessionsParams = NonNullable<
  Parameters<typeof AnalyticsService.getApiV1AnalyticsTopSessions>[0]
>;
export type Granularity = NonNullable<ActivityParams["granularity"]>;
export type HeatmapMetric = NonNullable<HeatmapParams["metric"]>;
export type TopSessionsMetric = NonNullable<TopSessionsParams["metric"]>;

type Panel =
  | "summary"
  | "activity"
  | "heatmap"
  | "projects"
  | "hourOfWeek"
  | "sessionShape"
  | "velocity"
  | "tools"
  | "skills"
  | "topSessions"
  | "signals";
type FetchResult = "ok" | "error" | "aborted";
// Execution order of a full refresh; the step breakdown follows it.
const PANEL_ORDER = [
  "velocity",
  "tools",
  "signals",
  "summary",
  "activity",
  "heatmap",
  "projects",
  "hourOfWeek",
  "sessionShape",
  "skills",
  "topSessions",
] as const satisfies readonly Panel[];

class AnalyticsStore {
  from: string = $state(rollingRange(ANALYTICS_DEFAULT_WINDOW_DAYS).from);
  to: string = $state(today());
  isPinned: boolean = $state(false);
  windowDays: number = $state(ANALYTICS_DEFAULT_WINDOW_DAYS);
  granularity: Granularity = $state("day");
  skillsGranularity: Granularity = $state("week");
  private skillsRequestGranularity: Granularity = $state("week");

  metric: HeatmapMetric = $state("messages");
  selectedDate: string | null = $state(null);
  selectedActivityRange: { from: string; to: string } | null = $state(null);
  project: string = $state("");
  hideUnknownProject = $state(false);
  machine: string = $state("");
  branch: string = $state("");
  agent: string = $state("");
  model: string = $state("");
  termination: string = $state("");
  minUserMessages: number = $state(0);
  includeOneShot: boolean = $state(true);
  includeAutomated: boolean = $state(false);
  automatedScope: AutomatedScope = $state("human");
  recentlyActive: boolean = $state(false);
  selectedDow: number | null = $state(null);
  selectedHour: number | null = $state(null);

  summary = $state<AnalyticsSummary | null>(null);
  summaryFilterParams = $state<AnalyticsParams | null>(null);
  // Server-wide model groups, kept when a date-scoped summary read fails.
  private loadedModelAliases = $state<Record<string, string>>({});
  activity = $state<ActivityResponse | null>(null);
  heatmap = $state<DbHeatmapResponse | null>(null);
  projects = $state<ProjectsAnalyticsResponse | null>(null);
  hourOfWeek = $state<HourOfWeekResponse | null>(null);
  sessionShape = $state<SessionShapeResponse | null>(null);
  velocity = $state<VelocityResponse | null>(null);
  tools = $state<ToolsAnalyticsResponse | null>(null);
  toolsFilterParams = $state<AnalyticsParams | null>(null);
  skills = $state<SkillsAnalyticsResponse | null>(null);
  topSessions = $state<DbTopSessionsResponse | null>(null);
  signals = $state<SignalsAnalyticsResponse | null>(null);
  topMetric: TopSessionsMetric = $state("messages");
  lastUpdatedAt: number | null = $state(null);
  qualityLastUpdatedAt: number | null = $state(null);
  // Wall-clock ms of the most recent refresh, request start to data applied,
  // shown next to each page's refresh label. null until the first load.
  lastQueryDurationMs: number | null = $state(null);
  qualityLastQueryDurationMs: number | null = $state(null);
  // Per-panel timings behind the durations above, in PANEL_ORDER.
  lastQuerySteps: QueryStep[] = $state([]);
  qualityLastQuerySteps: QueryStep[] = $state([]);
  // Latest successful timing per panel, collected while a refresh runs and
  // snapshotted into lastQuerySteps when the refresh completes. Offsets are
  // relative to refreshStartedAt.
  private stepTimings = new Map<Panel, QueryStep>();
  private refreshStartedAt = 0;
  // The refresh each page is running now, drawn live by its refresh
  // control. Panel fetches report into whichever one began last.
  readonly liveQuery = new LiveQuery();
  readonly qualityLiveQuery = new LiveQuery();
  private currentLiveQuery: LiveQuery = this.liveQuery;
  hasNewData: boolean = $state(false);

  loading = $state({
    summary: false,
    activity: false,
    heatmap: false,
    projects: false,
    hourOfWeek: false,
    sessionShape: false,
    velocity: false,
    tools: false,
    skills: false,
    topSessions: false,
    signals: false,
  });

  querying = $state({
    summary: false,
    activity: false,
    heatmap: false,
    projects: false,
    hourOfWeek: false,
    sessionShape: false,
    velocity: false,
    tools: false,
    skills: false,
    topSessions: false,
    signals: false,
  });

  errors = $state<Record<Panel, string | null>>({
    summary: null,
    activity: null,
    heatmap: null,
    projects: null,
    hourOfWeek: null,
    sessionShape: null,
    velocity: null,
    tools: null,
    skills: null,
    topSessions: null,
    signals: null,
  });

  /** The code of each panel's failure; read only where errors[panel] is set. */
  errorCodes = $state<Partial<Record<Panel, FailureCode>>>({});

  /** Every panel failed the way the summary did and none has data to show. */
  get allPanelsFailed(): boolean {
    const error = this.errors.summary;
    return (
      error !== null &&
      PANEL_ORDER.every(
        (panel) =>
          this.errors[panel] === error &&
          this.errorCodes[panel] === this.errorCodes.summary &&
          this[panel] === null,
      )
    );
  }

  private versions: Record<Panel, number> = {
    summary: 0,
    activity: 0,
    heatmap: 0,
    projects: 0,
    hourOfWeek: 0,
    sessionShape: 0,
    velocity: 0,
    tools: 0,
    skills: 0,
    topSessions: 0,
    signals: 0,
  };
  private fetchAllVersion = 0;
  private scopes: Partial<Record<Panel, string>> = {};
  private abortControllers: Partial<Record<Panel, AbortController>> = {};
  private fetchStartHandler: (() => void) | undefined;
  private filterChangeHandler: (() => void) | undefined;

  get requestedSkillsGranularity(): Granularity {
    return this.skillsRequestGranularity;
  }

  get timezone(): string {
    return Intl.DateTimeFormat().resolvedOptions().timeZone;
  }

  get isQuerying(): boolean {
    return Object.values(this.querying).some(Boolean);
  }

  markNewData(): void {
    if (this.lastUpdatedAt === null) return;
    this.hasNewData = true;
  }

  setFetchStartHandler(handler: (() => void) | undefined): void {
    this.fetchStartHandler = handler;
  }

  /** Lets a page that shows one panel reload only that when a filter chip changes. */
  setFilterChangeHandler(handler: (() => void) | undefined): void {
    this.filterChangeHandler = handler;
  }

  private refetchAfterFilterChange(): void {
    if (this.filterChangeHandler) this.filterChangeHandler();
    else void this.fetchAll();
  }

  private get effectiveAutomatedScope(): AutomatedScope {
    if (!this.includeAutomated) return "human";
    if (this.automatedScope === "human") return "all";
    return this.automatedScope;
  }

  // Whether the project, agent, or scope in effect is the Sessions one rather
  // than a pick made on the page.
  get projectMatchesSessions(): boolean {
    return this.project === sessions.filters.project;
  }

  get agentMatchesSessions(): boolean {
    return this.agent === sessions.filters.agent;
  }

  get scopeMatchesSessions(): boolean {
    return this.automatedScope === (sessions.filters.includeAutomated ? "all" : "human");
  }

  /**
   * A page with its own pickers passes false: the model stays, and the project,
   * agent, and scope are cleared only where they match the Sessions filters.
   */
  clearAllFilters(includePageFilters = true) {
    const clearUnknown = includePageFilters || this.excludeUnknownProject;
    const hadActivityRange = this.selectedActivityRange !== null;
    this.forgetSelectedDay();
    this.selectedActivityRange = null;
    this.machine = "";
    this.branch = "";
    this.termination = "";
    this.minUserMessages = 0;
    this.includeOneShot = true;
    this.recentlyActive = false;
    this.selectedDow = null;
    this.selectedHour = null;
    if (clearUnknown) {
      this.hideUnknownProject = false;
      sessions.filters.hideUnknownProject = false;
    }
    if (includePageFilters || this.projectMatchesSessions) {
      this.project = "";
      sessions.filters.project = "";
    }
    if (includePageFilters || this.agentMatchesSessions) {
      this.agent = "";
      sessions.filters.agent = "";
    }
    if (includePageFilters || this.scopeMatchesSessions) {
      this.includeAutomated = false;
      this.automatedScope = "human";
      sessions.filters.includeAutomated = false;
    }
    if (includePageFilters) this.model = "";
    sessions.setSelectedMachines([]);
    sessions.filters.branch = "";
    sessions.filters.termination = "";
    sessions.filters.minUserMessages = 0;
    sessions.filters.includeOneShot = true;
    sessions.filters.recentlyActive = false;
    if (hadActivityRange) this.applySessionsParentRange();
    sessions.activeSessionId = null;
    sessions.invalidateFilterCaches();
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  clearAgent() {
    this.agent = "";
    sessions.filters.agent = "";
    sessions.activeSessionId = null;
    void sessions.load();
    void this.fetchAll();
  }

  clearModel() {
    this.model = "";
    void this.fetchAll();
  }

  toggleAgent(agent: string) {
    const current = this.agent ? this.agent.split(",") : [];
    const idx = current.indexOf(agent);
    if (idx >= 0) {
      current.splice(idx, 1);
    } else {
      current.push(agent);
    }
    this.agent = current.join(",");
    sessions.filters.agent = this.agent;
    sessions.activeSessionId = null;
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  get modelAliases(): Record<string, string> {
    return this.summary?.model_aliases ?? this.loadedModelAliases;
  }

  get displayedModels(): string {
    return groupedModelCsv(this.model, this.modelAliases);
  }

  toggleModel(model: string) {
    this.model = toggleGroupedModel(this.model, model, this.modelAliases);
    void this.fetchAll();
  }

  clearMinUserMessages() {
    this.minUserMessages = 0;
    sessions.filters.minUserMessages = 0;
    sessions.activeSessionId = null;
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  clearIncludeOneShot() {
    this.includeOneShot = true;
    sessions.filters.includeOneShot = true;
    sessions.activeSessionId = null;
    sessions.invalidateFilterCaches();
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  clearIncludeAutomated() {
    this.includeAutomated = false;
    this.automatedScope = "human";
    sessions.filters.includeAutomated = false;
    sessions.activeSessionId = null;
    sessions.invalidateFilterCaches();
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  setAutomatedScope(scope: AutomatedScope) {
    this.automatedScope = scope;
    this.includeAutomated = scope !== "human";
    void this.fetchSignalsForQuality();
  }

  clearRecentlyActive() {
    this.recentlyActive = false;
    sessions.filters.recentlyActive = false;
    sessions.activeSessionId = null;
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  clearDate() {
    this.selectedDate = null;
    this.showSessionsDay(null);
    void this.fetchSummary();
    void this.fetchProjects();
    void this.fetchSessionShape();
    void this.fetchVelocity();
    void this.fetchTools();
    void this.fetchSkills();
    void this.fetchTopSessions();
    void this.fetchSignals();
  }

  clearProject() {
    this.project = "";
    sessions.filters.project = "";
    sessions.activeSessionId = null;
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  clearMachine() {
    this.machine = "";
    sessions.setSelectedMachines([]);
    sessions.activeSessionId = null;
    void sessions.load();
    void this.fetchAll();
  }

  removeMachine(machine: string) {
    const remaining = sessions.selectedMachines.filter((m) => m !== machine);
    sessions.setSelectedMachines(remaining);
    this.machine = sessions.filters.machine;
    sessions.activeSessionId = null;
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  removeBranch(token: string) {
    const current = this.branch ? this.branch.split(BRANCH_LIST_SEP) : [];
    this.branch = current.filter((t) => t !== token).join(BRANCH_LIST_SEP);
    sessions.filters.branch = this.branch;
    sessions.activeSessionId = null;
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  clearTermination() {
    this.termination = "";
    sessions.filters.termination = "";
    sessions.activeSessionId = null;
    void sessions.load();
    void this.fetchAll();
  }

  toggleTerminationStatus(status: string) {
    const set = new Set(this.termination.split(",").filter((s) => s.length > 0));
    if (set.has(status)) set.delete(status);
    else set.add(status);
    const next = [...set].join(",");
    this.termination = next;
    sessions.filters.termination = next;
    sessions.activeSessionId = null;
    void sessions.load();
    this.refetchAfterFilterChange();
  }

  clearTimeFilter() {
    this.selectedDow = null;
    this.selectedHour = null;
    void this.fetchSummary();
    void this.fetchActivity();
    void this.fetchHeatmap();
    void this.fetchProjects();
    void this.fetchSessionShape();
    void this.fetchVelocity();
    void this.fetchTools();
    void this.fetchSkills();
    void this.fetchTopSessions();
    void this.fetchSignals();
  }

  get excludeUnknownProject(): boolean {
    return shouldExcludeUnknownProject(this);
  }

  private baseParams(
    opts: {
      includeProject?: boolean;
      includeTime?: boolean;
      includeModel?: boolean;
    } = {},
  ): AnalyticsParams {
    const includeProject = opts.includeProject ?? true;
    const includeTime = opts.includeTime ?? true;
    const includeModel = opts.includeModel ?? true;
    const p: AnalyticsParams = {
      from: this.from,
      to: this.to,
      timezone: this.timezone,
    };
    if (includeProject && this.project) {
      p.project = this.project;
    }
    if (this.excludeUnknownProject) p.exclude_project = "unknown";
    if (this.machine) p.machine = this.machine;
    if (this.branch) p.git_branch = this.branch;
    if (this.agent) p.agent = this.agent;
    if (includeModel && this.model) p.model = this.model;
    if (this.termination) p.termination = this.termination;
    if (this.minUserMessages > 0) {
      p.min_user_messages = this.minUserMessages;
    }
    if (this.includeOneShot) {
      p.include_one_shot = true;
    }
    p.automated_scope = this.effectiveAutomatedScope;
    if (this.recentlyActive) {
      p.active_since = new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString();
    }
    if (includeTime) {
      if (this.selectedDow !== null) p.dow = this.selectedDow;
      if (this.selectedHour !== null) {
        p.hour = this.selectedHour;
      }
    }
    return p;
  }

  filterParams(
    opts: {
      includeProject?: boolean;
      includeTime?: boolean;
      includeModel?: boolean;
    } = {},
  ): AnalyticsParams {
    const p = this.baseParams(opts);
    if (this.selectedDate) {
      p.from = this.selectedDate;
      p.to = this.selectedDate;
    } else if (this.selectedActivityRange) {
      p.from = this.selectedActivityRange.from;
      p.to = this.selectedActivityRange.to;
    }
    return p;
  }

  signalEvidenceParams(): AnalyticsParams {
    // Quality-only drilldown: omit the Analytics model filter so signal
    // evidence matches the unscoped Quality signal facts (the Quality page
    // has no model control).
    return this.filterParams({ includeModel: false });
  }

  private async executeFetch<T>(
    panel: Panel,
    params: AnalyticsParams,
    fetchRequest: (options?: { signal?: AbortSignal }) => Promise<T>,
    onSuccess: (data: T) => void,
    hasExistingData: () => boolean = () => false,
  ): Promise<FetchResult> {
    const v = ++this.versions[panel];
    const signal = this.nextAbortSignal(panel);
    const scope = refreshScopeKey(params);
    if (this.scopes[panel] !== scope) {
      this.clearPanel(panel);
      this.errors[panel] = null;
    }
    this.scopes[panel] = scope;
    this.querying[panel] = true;
    this.loading[panel] = !hasExistingData();
    const started = performance.now();
    const liveQuery = this.currentLiveQuery;
    let liveStep = 0;
    let status: Extract<PerfEntryStatus, "ok" | "error" | "aborted"> = "ok";
    try {
      const data = await panelReads.run(() => {
        liveStep = liveQuery.start(panel, performance.now());
        return fetchRequest({ signal });
      }, signal);
      if (this.versions[panel] === v) {
        onSuccess(data);
        this.errors[panel] = null;
        const step = queryStepFrom(
          panel,
          responseTimingOf(data),
          started,
          performance.now(),
          this.refreshStartedAt,
        );
        this.stepTimings.set(panel, step);
        liveQuery.settle(liveStep, step);
        return "ok";
      }
      return "aborted";
    } catch (e) {
      if (isAbortError(e)) {
        status = "aborted";
        return "aborted";
      }
      status = "error";
      if (this.versions[panel] === v) {
        if (e instanceof ApiError && e.code === "invalid_machine_filter") {
          this.clearPanel(panel);
          this.signals = null;
        }
        this.errors[panel] = e instanceof Error ? e.message : m.shared_failed_to_load();
        this.errorCodes[panel] = failureCode(e);
      }
      return "error";
    } finally {
      const durationMs = performance.now() - started;
      perf.recordPanel({
        route: "analytics",
        name: panel,
        durationMs,
        status,
      });
      this.clearAbortSignal(panel, signal);
      liveQuery.abandon(liveStep);
      if (this.versions[panel] === v) {
        this.querying[panel] = false;
        this.loading[panel] = false;
      }
    }
  }

  private clearPanel(panel: Panel): void {
    this[panel] = null;
    if (panel === "summary") this.summaryFilterParams = null;
    if (panel === "tools") this.toolsFilterParams = null;
  }

  private nextAbortSignal(panel: Panel): AbortSignal {
    this.abortControllers[panel]?.abort();
    const controller = new AbortController();
    this.abortControllers[panel] = controller;
    return controller.signal;
  }

  private clearAbortSignal(panel: Panel, signal: AbortSignal): void {
    if (this.abortControllers[panel]?.signal === signal) {
      delete this.abortControllers[panel];
    }
  }

  cancelInFlightReads(): void {
    this.fetchAllVersion++;
    this.liveQuery.end();
    this.qualityLiveQuery.end();
    for (const panel of Object.keys(this.abortControllers) as Panel[]) {
      this.versions[panel]++;
      this.abortControllers[panel]?.abort();
      delete this.abortControllers[panel];
      this.querying[panel] = false;
      this.loading[panel] = false;
    }
  }

  private markRefreshComplete(startedAt: number): void {
    this.lastUpdatedAt = Date.now();
    this.lastQueryDurationMs = performance.now() - startedAt;
    this.lastQuerySteps = this.snapshotSteps();
    this.hasNewData = false;
  }

  private snapshotSteps(): QueryStep[] {
    return PANEL_ORDER.flatMap((name) => this.stepTimings.get(name) ?? []);
  }

  private rollDates(): void {
    if (this.isPinned) return;
    const { from, to } = rollingRange(this.windowDays);
    this.from = from;
    this.to = to;
  }

  async fetchAll() {
    this.fetchStartHandler?.();
    const startedAt = performance.now();
    this.stepTimings.clear();
    this.refreshStartedAt = startedAt;
    this.currentLiveQuery = this.liveQuery;
    const live = this.liveQuery.begin(startedAt);
    const fetchVersion = ++this.fetchAllVersion;
    this.rollDates();
    const results = await Promise.all([
      this.fetchVelocity(),
      this.fetchTools(),
      this.fetchSignals(),
      this.fetchSummary(),
      this.fetchActivity(),
      this.fetchHeatmap(),
      this.fetchProjects(),
      this.fetchHourOfWeek(),
      this.fetchSessionShape(),
      this.fetchSkills(),
      this.fetchTopSessions(),
    ]);
    if (fetchVersion === this.fetchAllVersion && results.every((result) => result === "ok")) {
      this.markRefreshComplete(startedAt);
    }
    this.liveQuery.end(live);
  }

  async fetchSummary(): Promise<FetchResult> {
    const params = { ...this.filterParams(), group_models: true };
    return await this.executeFetch(
      "summary",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsSummary(params, options),
      (data) => this.applySummary(data, params),
      () => this.summary !== null,
    );
  }

  private applySummary(data: AnalyticsSummary, params: AnalyticsParams): void {
    this.summary = data;
    this.summaryFilterParams = params;
    this.loadedModelAliases = data.model_aliases ?? {};
  }

  // Activity always uses the full date range so the timeline
  // stays visible as context when a date is selected (the
  // selected bar is highlighted instead of re-fetching).
  async fetchActivity(): Promise<FetchResult> {
    const params = { ...this.baseParams(), granularity: this.granularity };
    return await this.executeFetch(
      "activity",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsActivity(params, options),
      (data) => {
        this.activity = data;
      },
      () => this.activity !== null,
    );
  }

  async fetchHeatmap(): Promise<FetchResult> {
    const params = { ...this.baseParams(), metric: this.metric };
    return await this.executeFetch(
      "heatmap",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsHeatmap(params, options),
      (data) => {
        this.heatmap = data;
      },
      () => this.heatmap !== null,
    );
  }

  // Projects chart always shows all projects (no project
  // filter) so the selected project can be highlighted in
  // context rather than shown in isolation.
  async fetchProjects(): Promise<FetchResult> {
    const params = this.filterParams({ includeProject: false });
    return await this.executeFetch(
      "projects",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsProjects(params, options),
      (data) => {
        this.projects = data;
      },
      () => this.projects !== null,
    );
  }

  async fetchHourOfWeek(params: AnalyticsParams | null = null): Promise<FetchResult> {
    let requestParams = params;
    if (requestParams === null) {
      requestParams = this.baseParams({ includeTime: false });
      if (this.selectedActivityRange) {
        requestParams.from = this.selectedActivityRange.from;
        requestParams.to = this.selectedActivityRange.to;
      }
    }
    return await this.executeFetch(
      "hourOfWeek",
      requestParams,
      (options) => AnalyticsService.getApiV1AnalyticsHourOfWeek(requestParams, options),
      (data) => {
        this.hourOfWeek = data;
      },
      () => this.hourOfWeek !== null,
    );
  }

  async fetchSessionShape(): Promise<FetchResult> {
    const params = this.filterParams();
    return await this.executeFetch(
      "sessionShape",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsSessions(params, options),
      (data) => {
        this.sessionShape = data;
      },
      () => this.sessionShape !== null,
    );
  }

  async fetchVelocity(): Promise<FetchResult> {
    const params = this.filterParams();
    return await this.executeFetch(
      "velocity",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsVelocity(params, options),
      (data) => {
        this.velocity = data;
      },
      () => this.velocity !== null,
    );
  }

  async fetchTools(): Promise<FetchResult> {
    const params = this.filterParams();
    return await this.executeFetch(
      "tools",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsTools(params, options),
      (data) => {
        this.tools = data;
        this.toolsFilterParams = params;
      },
      () => this.tools !== null,
    );
  }

  async fetchSkills(
    granularity: Granularity = this.requestedSkillsGranularity,
  ): Promise<FetchResult> {
    this.skillsRequestGranularity = granularity;
    const scopeParams = this.filterParams();
    const params = { ...scopeParams, granularity };
    return await this.executeFetch(
      "skills",
      scopeParams,
      (options) => AnalyticsService.getApiV1AnalyticsSkills(params, options),
      (data) => {
        this.skills = data;
        this.skillsGranularity = granularity;
      },
      () => this.skills !== null,
    );
  }

  async fetchTopSessions(): Promise<FetchResult> {
    const params = { ...this.filterParams(), metric: this.topMetric };
    return await this.executeFetch(
      "topSessions",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsTopSessions(params, options),
      (data) => {
        this.topSessions = data;
      },
      () => this.topSessions !== null,
    );
  }

  async fetchSignals(opts: { includeModel?: boolean } = {}): Promise<FetchResult> {
    const includeModel = opts.includeModel ?? true;
    const params = this.filterParams({ includeModel });
    return await this.executeFetch(
      "signals",
      params,
      (options) => AnalyticsService.getApiV1AnalyticsSignals(params, options),
      (data) => {
        this.signals = data;
      },
      () => this.signals !== null,
    );
  }

  async fetchSignalsForQuality() {
    this.rollDates();
    this.forgetSelectedDay();
    if (this.selectedActivityRange !== null) {
      this.selectedActivityRange = null;
      this.restoreSessionsParentRange();
    }
    this.selectedDow = null;
    this.selectedHour = null;
    // The Quality page has no model control and the model filter is an
    // Analytics-only scope; omit it so a model selected on Analytics does not
    // silently narrow the Quality signal facts.
    const startedAt = performance.now();
    this.refreshStartedAt = startedAt;
    this.currentLiveQuery = this.qualityLiveQuery;
    const live = this.qualityLiveQuery.begin(startedAt);
    const result = await this.fetchSignals({ includeModel: false });
    if (result === "ok") {
      this.qualityLastUpdatedAt = Date.now();
      const durationMs = performance.now() - startedAt;
      this.qualityLastQueryDurationMs = durationMs;
      this.qualityLastQuerySteps = [
        this.stepTimings.get("signals") ?? { name: "signals", startMs: 0, durationMs },
      ];
    }
    this.qualityLiveQuery.end(live);
  }

  setTopMetric(m: TopSessionsMetric) {
    this.topMetric = m;
    void this.fetchTopSessions();
  }

  applyDateRange(from: string, to: string) {
    if (
      this.selectedActivityRange &&
      (this.selectedActivityRange.from !== from || this.selectedActivityRange.to !== to)
    ) {
      this.selectedActivityRange = null;
    }
    this.isPinned = true;
    if (this.from !== from || this.to !== to) this.forgetSelectedDay();
    this.from = from;
    this.to = to;
    this.selectedDow = null;
    this.selectedHour = null;
  }

  applyRollingWindow(days: number) {
    const next = rollingRange(days);
    if (this.from !== next.from || this.to !== next.to) this.forgetSelectedDay();
    this.windowDays = days;
    this.isPinned = false;
    this.selectedDow = null;
    this.selectedHour = null;
    this.selectedActivityRange = null;
    this.rollDates();
  }

  setActivitySelection(from: string, to: string) {
    this.forgetSelectedDay();
    this.selectedActivityRange = { from, to };
    sessions.applyPanelDateFilters({ date_from: from, date_to: to }, null);
    sessions.activeSessionId = null;
    void sessions.load();
    void this.fetchSummary();
    void this.fetchProjects();
    void this.fetchHourOfWeek();
    void this.fetchSessionShape();
    void this.fetchVelocity();
    void this.fetchTools();
    void this.fetchSkills();
    void this.fetchTopSessions();
    void this.fetchSignals();
  }

  clearActivitySelection() {
    if (this.selectedActivityRange === null) return;
    this.selectedActivityRange = null;
    this.restoreSessionsParentRange();
    void this.fetchSummary();
    void this.fetchProjects();
    void this.fetchHourOfWeek();
    void this.fetchSessionShape();
    void this.fetchVelocity();
    void this.fetchTools();
    void this.fetchSkills();
    void this.fetchTopSessions();
    void this.fetchSignals();
  }

  setDateRange(from: string, to: string) {
    this.applyDateRange(from, to);
    void this.fetchAll();
  }

  setRollingWindow(days: number) {
    this.applyRollingWindow(days);
    void this.fetchAll();
  }

  selectDate(date: string) {
    const hadActivityRange = this.selectedActivityRange !== null;
    this.selectedActivityRange = null;
    this.selectedDate = this.selectedDate === date ? null : date;
    if (hadActivityRange) this.applySessionsParentRange();
    this.showSessionsDay(this.selectedDate);
    void this.fetchSummary();
    void this.fetchProjects();
    if (hadActivityRange) void this.fetchHourOfWeek(this.baseParams({ includeTime: false }));
    void this.fetchSessionShape();
    void this.fetchVelocity();
    void this.fetchTools();
    void this.fetchSkills();
    void this.fetchTopSessions();
    void this.fetchSignals();
  }

  private restoreSessionsParentRange() {
    this.applySessionsParentRange();
    sessions.activeSessionId = null;
    void sessions.load();
  }

  private applySessionsParentRange() {
    sessions.applyPanelDateFilters(
      { date_from: this.from, date_to: this.to },
      this.isPinned ? null : this.windowDays,
    );
  }

  private showSessionsDay(day: string | null) {
    sessions.listDay = day;
    sessions.activeSessionId = null;
    void sessions.load();
  }

  private forgetSelectedDay() {
    this.selectedDate = null;
    sessions.listDay = null;
  }

  setGranularity(g: Granularity) {
    this.granularity = g;
    void this.fetchActivity();
  }

  async setSkillsGranularity(g: Granularity): Promise<FetchResult> {
    return await this.fetchSkills(g);
  }

  setMetric(m: HeatmapMetric) {
    this.metric = m;
    void this.fetchHeatmap();
  }

  selectHourOfWeek(dow: number | null, hour: number | null) {
    // Toggle off if clicking the same selection
    if (this.selectedDow === dow && this.selectedHour === hour) {
      this.selectedDow = null;
      this.selectedHour = null;
    } else {
      this.selectedDow = dow;
      this.selectedHour = hour;
    }
    void this.fetchSummary();
    void this.fetchActivity();
    void this.fetchHeatmap();
    void this.fetchProjects();
    void this.fetchSessionShape();
    void this.fetchVelocity();
    void this.fetchTools();
    void this.fetchSkills();
    void this.fetchTopSessions();
    void this.fetchSignals();
  }

  setProject(name: string) {
    if (this.project === name) {
      this.project = "";
    } else {
      this.project = name;
    }
    void this.fetchAll();
  }
}

export const analytics = new AnalyticsStore();
