<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { formatDateTime, m } from "../../i18n/index.js";
  import { onMount, untrack } from "svelte";
  import {
    activity,
    localDateStr,
    type Automation,
  } from "../../stores/activity.svelte.js";
  import type { ActivityReportProgress } from "../../api/activity-report.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { router } from "../../stores/router.svelte.js";
  import {
    yokedDates,
    panelDateState,
    rangeToActivityParams,
    type PanelDateState,
  } from "../../stores/yokedDates.svelte.js";
  import ProjectTypeahead from "../layout/ProjectTypeahead.svelte";
  import FilterChip from "../shared/FilterChip.svelte";
  import { Card, EmptyState, overlayScrollbars, Typeahead, type TypeaheadOption } from "@kenn-io/kit-ui";
  import LoadError from "../shared/LoadError.svelte";
  import RefreshControl from "../shared/RefreshControl.svelte";
  import BranchPicker from "../shared/BranchPicker.svelte";
  import { searchBranches } from "../../api/client.js";
  import {
    branchPickerValues,
    branchTokenLabel,
    reconcileBranchFilterValues,
    splitBranchFilterToken,
  } from "../../branchFilters.js";
  import {
    addDays,
    endOfMonth,
    startOfIsoWeek,
    startOfMonth,
  } from "../../utils/dates.js";
  import RangePicker from "../shared/RangePicker.svelte";
  import {
    resolveRange,
    type RangeSelection,
  } from "../shared/rangeSelection.js";
  import SummaryCards from "./SummaryCards.svelte";
  import ConcurrencyTimeline from "./ConcurrencyTimeline.svelte";
  import SessionsTable from "./SessionsTable.svelte";
  import Breakdowns from "./Breakdowns.svelte";
  import { shortenId } from "../../utils/shortId.js";
  import ActivityInsight from "./ActivityInsight.svelte";

  // Date-only (local) bounds for the inline insight panel, derived from the
  // loaded report's resolved range, the authoritative source for the current
  // selection (day/week/month/custom are all resolved server-side). `range_end`
  // is exclusive, so subtract 1ms before formatting to get the inclusive last
  // local day. The panel is gated on a loaded report (below), so these are read
  // only when a report exists; the empty-string fallback never reaches the API.
  const insightFrom = $derived(
    activity.report ? localDateStr(new Date(activity.report.range_start)) : "",
  );
  const insightTo = $derived(
    activity.report
      ? localDateStr(new Date(new Date(activity.report.range_end).getTime() - 1))
      : "",
  );
  // The report's last data point while its period is still in progress, in the
  // report's timezone so it matches the timeline clock labels.
  const inProgressAsOf = $derived.by(() => {
    const report = activity.report;
    if (!report?.partial || !report.as_of) return "";
    const d = new Date(report.as_of);
    if (Number.isNaN(d.getTime())) return "";
    return formatDateTime(d, {
      hour: "2-digit",
      minute: "2-digit",
      hourCycle: "h23",
      timeZone: report.timezone,
    });
  });
  const activityPanelDate = $derived(currentActivityPanelDate());
  const activityDateSignature = $derived(dateSignature(activityPanelDate));
  let activityYokeReady = $state(false);
  let lastActivityDateSignature = "";

  // Page-local drill-down: dragging across Concurrency buckets filters the
  // sessions table to sessions active anywhere in that range. Deliberately not
  // URL-synced; it is a transient selection that resets when the report reloads.
  let rangeFilter = $state<{
    start: number;
    end: number;
    label: string;
  } | null>(null);
  let rangeReportGeneration = -1;

  // Every successful full-report load gets fresh buckets and sessions, even
  // when its deterministic report_id is unchanged. Clear any slot membership
  // captured against the previous generation.
  $effect(() => {
    const generation = activity.reportGeneration;
    if (generation !== rangeReportGeneration) {
      rangeReportGeneration = generation;
      rangeFilter = null;
    }
  });

  // The last sessions request the user started: a time range, a sort, or the
  // next page. Retry repeats it, so a failed sort or range change is retried
  // instead of loading the next page of the list still on screen.
  let retrySessions: (() => void) | null = null;

  async function selectRange(
    sel: { start: number; end: number; label: string } | null,
  ) {
    retrySessions = () => void selectRange(sel);
    const generation = activity.reportGeneration;
    if (
      await activity.loadSessionPage({
        bucketRange: sel ? { start: sel.start, end: sel.end } : null,
      })
      && activity.reportGeneration === generation
    ) {
      rangeFilter = sel;
    }
  }

  async function sortSessions(
    sort: import("../../api/activity-report.js").ActivitySessionSort,
    direction: "asc" | "desc",
  ) {
    retrySessions = () => void sortSessions(sort, direction);
    await activity.loadSessionPage({ sort, direction });
  }

  function loadMoreSessions(cursor: string) {
    retrySessions = () => loadMoreSessions(cursor);
    void activity.loadSessionPage({ cursor });
  }

  function reportProgressLabel(progress: ActivityReportProgress | null): string {
    if (!progress) return m.activity_loading_report();
    switch (progress.phase) {
      case "loading_sessions":
        return m.activity_loading_sessions();
      case "loading_usage":
        return m.activity_loading_usage();
      case "scanning_activity":
        return m.activity_report_progress({
          count: progress.rows_processed ?? 0,
        });
      case "finalizing":
      case "done":
        return m.activity_finalizing_report();
    }
  }

  const refreshStatus = $derived(
    activity.loading ? reportProgressLabel(activity.progress) : undefined,
  );
  // Every progress label at its widest, so the refresh label box fits them
  // with the running duration after them.
  const refreshStatusSamples = [
    m.activity_loading_report(),
    m.activity_loading_sessions(),
    m.activity_loading_usage(),
    m.activity_report_progress({ count: 9_999_999 }),
    m.activity_finalizing_report(),
  ];

  const earliestSession = $derived(sync.stats?.earliest_session ?? null);
  let today = $state(localDateStr(new Date()));
  let todayRolloverTimer: ReturnType<typeof setTimeout> | undefined;

  function scheduleTodayRollover(): void {
    const now = new Date();
    today = localDateStr(now);
    const nextMidnight = new Date(
      now.getFullYear(),
      now.getMonth(),
      now.getDate() + 1,
    );
    todayRolloverTimer = setTimeout(() => {
      today = localDateStr(new Date());
      scheduleTodayRollover();
    }, nextMidnight.getTime() - now.getTime());
  }

  const agentOptions = $derived.by((): TypeaheadOption[] => [
    {
      name: "",
      label: m.activity_all_agents(),
      displayLabel: m.filter_dropdown_all(),
    },
    ...activity.agents.map((agent) => ({
      name: agent.name,
      label: `${agent.name} (${formatCount(agent.session_count)})`,
      displayLabel: agent.name,
      count: agent.session_count,
    })),
  ]);
  // Machines sharing a friendly label get a short ID fragment so they stay
  // distinguishable. Full IDs are non-shrinking meta and would squeeze the
  // label to zero width in the compact menu, so unique labels get no meta.
  const machineOptions = $derived.by((): TypeaheadOption[] => {
    const byLabel = new Map<string, string[]>();
    for (const machine of activity.machines) {
      const label = sessions.machineLabel(machine);
      byLabel.set(label, [...(byLabel.get(label) ?? []), machine]);
    }
    return [
      {
        name: "",
        label: m.activity_all_machines(),
        displayLabel: m.filter_dropdown_all(),
      },
      ...activity.machines.map((machine) => {
        const label = sessions.machineLabel(machine);
        const peers = byLabel.get(label) ?? [];
        const shortId = peers.length > 1 ? shortenId(machine, peers) : undefined;
        return {
          name: machine,
          label,
          displayLabel: shortId ? `${label} (${shortId})` : label,
          meta: shortId,
        };
      }),
    ];
  });
  const branchProjects = $derived(activity.project ? [activity.project] : []);
  const selectedBranchNames = $derived(
    branchPickerValues(activity.branch ? [activity.branch] : []),
  );
  // A link can carry a branch of one project. The picker lists names only,
  // so its trigger names that project; "main" alone would read as main in
  // every project.
  const selectedBranchLabel = $derived(
    splitBranchFilterToken(activity.branch).project
      ? branchTokenLabel(activity.branch, m.shared_no_branch())
      : undefined,
  );

  function searchActivityBranches(params: {
    projects?: string[];
    search: string;
    limit: number;
  }) {
    return searchBranches({
      ...params,
      includeOneShot: true,
      includeAutomated: true,
      scope: "all",
    });
  }
  const automationOptions: TypeaheadOption[] = $derived([
    {
      name: "",
      label: m.activity_all_sessions(),
      displayLabel: m.filter_dropdown_all(),
    },
    {
      name: "interactive",
      label: m.activity_interactive(),
      displayLabel: m.activity_interactive(),
    },
    {
      name: "automated",
      label: m.activity_automated(),
      displayLabel: m.activity_automated(),
    },
  ]);

  // The activity store is the source of truth: day/week/month map to a calendar
  // period anchored on `date`; custom maps to from/to. Relative windows have no
  // native API equivalent here, so applyRange sends concrete dates while the
  // URL keeps `window_days` to preserve rolling intent across reloads.
  const rangeSelection = $derived.by((): RangeSelection => {
    if (activity.preset === "custom") {
      if (activity.rollingWindowDays !== null) {
        return { mode: "relative", days: activity.rollingWindowDays };
      }
      return { mode: "custom", from: activity.from, to: activity.to };
    }
    return { mode: "calendar", unit: activity.preset, anchor: activity.date };
  });

  function applyRange(sel: RangeSelection) {
    let yokeState: PanelDateState | null = null;
    if (sel.mode === "calendar") {
      activity.setPreset(sel.unit);
      activity.setDate(sel.anchor);
    } else {
      const range = resolveRange(sel, earliestSession);
      yokeState = yokeStateForSelection(sel, range);
      activity.setCustomRange(
        range.from,
        range.to,
        yokeState?.mode === "rolling"
          ? yokeState.windowDays ?? null
          : null,
      );
    }
    if (yokeState) {
      yokedDates.updateFromPanel(yokeState);
      lastActivityDateSignature = dateSignature(
        currentActivityPanelDate(),
      );
    }
    activity.load();
  }

  function yokeStateForSelection(
    sel: RangeSelection,
    range: { from: string; to: string },
  ): PanelDateState | null {
    if (sel.mode === "relative" && sel.days > 0) {
      return panelDateState(range.from, range.to, {
        mode: "rolling",
        windowDays: sel.days,
      });
    }
    return panelDateState(range.from, range.to, { mode: "fixed" });
  }

  function currentActivityPanelDate(): PanelDateState | null {
    if (activity.preset === "custom") {
      if (activity.rollingWindowDays !== null) {
        return panelDateState(activity.from, activity.to, {
          mode: "rolling",
          windowDays: activity.rollingWindowDays,
        });
      }
      return panelDateState(activity.from, activity.to, { mode: "fixed" });
    }
    if (activity.preset === "week") {
      const from = startOfIsoWeek(activity.date);
      return panelDateState(from, addDays(from, 6), {
        mode: "fixed",
      });
    }
    if (activity.preset === "month") {
      const from = startOfMonth(activity.date);
      return panelDateState(from, endOfMonth(from), {
        mode: "fixed",
      });
    }
    return panelDateState(activity.date, activity.date, { mode: "fixed" });
  }

  function dateSignature(state: PanelDateState | null): string {
    if (!state) return "";
    return [
      state.mode ?? "fixed",
      state.windowDays ?? "",
      state.from,
      state.to,
    ].join(":");
  }

  function hasActivityDateParams(params: Record<string, string>): boolean {
    return (
      !!params.preset ||
      !!params.date ||
      !!params.from ||
      !!params.to ||
      !!params.window_days
    );
  }

  function applyActivityPanelDate(state: PanelDateState): void {
    activity.setCustomRange(
      state.from,
      state.to,
      state.mode === "rolling" ? state.windowDays ?? null : null,
    );
  }

  function seedActivityYoke(): void {
    if (hasActivityDateParams(router.params)) {
      const state = currentActivityPanelDate();
      if (state) yokedDates.updateFromPanel(state);
      return;
    }

    const seed = yokedDates.seedForPanel();
    const params = seed ? rangeToActivityParams(seed) : {};
    const state = panelDateState(params.from ?? "", params.to ?? "", {
      mode: params.window_days ? "rolling" : "fixed",
      windowDays: params.window_days
        ? Number.parseInt(params.window_days, 10)
        : undefined,
    });
    if (state) applyActivityPanelDate(state);
  }

  function onProjectSelect(value: string) {
    activity.setProject(value);
    activity.load();
  }

  function onAgentChange(value: string) {
    activity.setAgent(value);
    activity.load();
  }

  function onMachineChange(value: string) {
    activity.setMachine(value);
    if (!activity.machines.length) activity.loadFilterOptions();
    activity.load();
  }

  function onBranchChange(values: string[]) {
    activity.setBranch(reconcileBranchFilterValues(
      activity.branch ? [activity.branch] : [],
      values,
    )[0] ?? "");
    activity.load();
  }

  function onAutomationChange(value: string) {
    activity.setAutomation((value || "all") as Automation);
    activity.load();
  }

  onMount(() => {
    scheduleTodayRollover();
    // Register as a consumer so a completed sync refreshes the filter
    // dropdowns while this page is on screen; detach on unmount.
    const detach = activity.attach();
    // Idempotent; loads the activity filter option lists with one-shot
    // and automated sessions included, matching the activity report.
    activity.loadFilterOptions();
    seedActivityYoke();
    lastActivityDateSignature = dateSignature(currentActivityPanelDate());
    activityYokeReady = true;
    // The page owns the initial load. attach() above ran hydrateFromUrl, so the
    // range/filters are set before this first load. RefreshControl handles the
    // periodic refresh after that.
    activity.load();
    return () => {
      activity.cancelInFlightReads();
      if (todayRolloverTimer !== undefined) {
        clearTimeout(todayRolloverTimer);
      }
      detach();
    };
  });

  $effect(() => {
    const state = activityPanelDate;
    const signature = activityDateSignature;
    untrack(() => {
      if (!activityYokeReady || !state) return;
      if (signature === lastActivityDateSignature) return;
      lastActivityDateSignature = signature;
      yokedDates.updateFromPanel(state);
    });
  });
</script>

<div class="activity-page">
  <div class="activity-toolbar">
    <RangePicker
      selection={rangeSelection}
      busy={activity.loading}
      {earliestSession}
      maxDate={today}
      onSelect={applyRange}
    />

    <FilterChip active={activity.project !== ""}>
      <ProjectTypeahead
        projects={activity.projects}
        value={activity.project}
        onselect={onProjectSelect}
        triggerPrefix={`${m.analytics_col_project()}:`}
        allLabel={m.filter_dropdown_all()}
      />
    </FilterChip>

    <FilterChip active={activity.agent !== ""}>
      <Typeahead
        options={agentOptions}
        value={activity.agent}
        fallbackLabel={m.filter_dropdown_all()}
        placeholder={m.activity_filter_agents_placeholder()}
        title={m.activity_filter_by_agent()}
        emptyLabel={m.activity_no_matching_agents()}
        triggerPrefix={`${m.analytics_col_agent()}:`}
        onselect={onAgentChange}
      />
    </FilterChip>

    <FilterChip active={activity.machine !== ""}>
      <Typeahead
        options={machineOptions}
        value={activity.machine}
        fallbackLabel={activity.machine || m.filter_dropdown_all()}
        placeholder={m.activity_filter_machines_placeholder()}
        title={m.activity_filter_by_machine()}
        emptyLabel={m.activity_no_matching_machines()}
        triggerPrefix={`${m.sidebar_filters_machine()}:`}
        onselect={onMachineChange}
      />
    </FilterChip>

    <BranchPicker
      mode="single"
      selected={selectedBranchNames}
      projects={branchProjects}
      search={searchActivityBranches}
      label={m.activity_filter_by_branch()}
      allLabel={m.activity_all_branches()}
      idleLabel={m.activity_branch()}
      selectedLabel={selectedBranchLabel}
      placeholder={m.activity_filter_branches_placeholder()}
      clearSearchLabel={m.shared_branch_clear_search()}
      loadingLabel={m.shared_branch_loading()}
      emptyLabel={m.shared_branch_no_match()}
      refineLabel={m.shared_branch_refine()}
      noBranchLabel={m.shared_no_branch()}
      onChange={onBranchChange}
    />

    <FilterChip active={activity.automation !== "all"}>
      <Typeahead
        options={automationOptions}
        value={activity.automation === "all" ? "" : activity.automation}
        fallbackLabel={m.filter_dropdown_all()}
        placeholder={m.activity_filter_automation_placeholder()}
        title={m.activity_filter_by_automation()}
        emptyLabel={m.activity_no_automation_filters()}
        triggerPrefix={`${m.analytics_col_sessions()}:`}
        onselect={onAutomationChange}
      />
    </FilterChip>

    <div class="activity-refresh" aria-live="polite">
      <RefreshControl
        lastUpdatedAt={activity.lastUpdatedAt}
        queryDurationMs={activity.lastQueryDurationMs}
        querySteps={activity.lastQuerySteps}
        liveQuery={activity.liveQuery}
        busy={activity.loading}
        status={refreshStatus}
        statusWidthSamples={refreshStatusSamples}
        onRefresh={() => activity.load({ background: true })}
        label={m.activity_refresh()}
      />
    </div>

    {#if inProgressAsOf}
      <div class="activity-partial-note">
        {m.activity_in_progress_as_of({ time: inProgressAsOf })}
      </div>
    {/if}
  </div>

  <div class="activity-content" {@attach overlayScrollbars({ axis: "y" })}>
    <!-- Report-first ordering: once a report is loaded it stays mounted through
         every background refresh, so a periodic/SSE-driven reload updates props
         in place instead of swapping in the full-screen "Loading" state and
         remounting the charts (which read as a blank flash). The loading and
         error states only show before the first report exists; a failed
         refresh shows its error above the report it kept. -->
    {#if activity.report}
      {#if activity.error}
        <!-- A background retry keeps the report if it fails again. -->
        <LoadError
          message={activity.error}
          onRetry={() => activity.load({ background: true })}
          telemetry="analytics"
        />
      {/if}
      <SummaryCards report={activity.report} />
      <Card level="default" padding="none" class="chart-panel">
        <ConcurrencyTimeline
          report={activity.report}
          selectedRange={rangeFilter}
          onSelectRange={selectRange}
        />
      </Card>
      <Card level="default" padding="none" class="chart-panel">
        <SessionsTable
          report={activity.report}
          filterActive={rangeFilter !== null}
          filterLabel={rangeFilter?.label ?? ""}
          loading={activity.sessionsLoading}
          error={activity.sessionsError}
          sortKey={activity.sessionsSort}
          sortDir={activity.sessionsDirection}
          listVersion={activity.sessionsListVersion}
          onClearFilter={() => selectRange(null)}
          onSort={sortSessions}
          onLoadMore={loadMoreSessions}
          onRetry={() => retrySessions?.()}
        />
      </Card>
      <Card level="default" padding="none" class="chart-panel">
        <Breakdowns report={activity.report} />
      </Card>
    {:else if activity.loading}
      <!-- First load only: placeholders in the loaded layout (stat cards,
           chart, sessions table) so the page does not jump when the report
           lands. The toolbar's refresh status carries the live progress. -->
      <div class="activity-skeleton" role="status">
        <span class="kit-sr-only">{m.activity_loading_report()}</span>
        <div class="skeleton-stats" aria-hidden="true">
          {#each Array(7) as _, i (i)}
            <Card level="default" padding="none" class="skeleton-stat">
              <span class="skeleton-bar skeleton-value"></span>
              <span class="skeleton-bar skeleton-label"></span>
            </Card>
          {/each}
        </div>
        <Card level="default" padding="none" class="chart-panel skeleton-chart">
          <div class="skeleton-row" aria-hidden="true">
            <span class="skeleton-bar skeleton-tabs"></span>
            <span class="skeleton-bar skeleton-control"></span>
          </div>
          <span class="skeleton-bar skeleton-plot" aria-hidden="true"></span>
        </Card>
        <Card level="default" padding="none" class="chart-panel skeleton-table">
          <span class="skeleton-bar skeleton-heading" aria-hidden="true"></span>
          {#each Array(5) as _, i (i)}
            <div class="skeleton-row" aria-hidden="true">
              <span class="skeleton-bar skeleton-cell-wide"></span>
              <span class="skeleton-bar skeleton-cell"></span>
              <span class="skeleton-bar skeleton-cell"></span>
            </div>
          {/each}
        </Card>
      </div>
    {:else if activity.error}
      <LoadError message={activity.error} onRetry={() => activity.load()} telemetry="analytics" />
    {:else}
      <EmptyState align="top" title={m.shared_no_data_for_period()} />
    {/if}

    <!-- Range-scoped, not report-filter-scoped: kept outside the loading/error
         chain so it stays visible across filter reloads and only refetches when
         the resolved range changes. Gated on a loaded report so its bounds come
         from the authoritative resolved range, never a stale or pre-load
         single-day fallback (a deep link to a week/month/custom range would
         otherwise fetch an insight for the wrong span while the report loads). -->
    {#if activity.report}
      <Card level="default" padding="none" class="chart-panel">
        <ActivityInsight
          dateFrom={insightFrom}
          dateTo={insightTo}
          timezone={activity.timezone}
        />
      </Card>
    {/if}
  </div>

</div>

<style>
  .activity-page {
    flex: 1;
    display: flex;
    flex-direction: column;
    min-height: 0;
  }

  .activity-toolbar {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    padding: 8px 16px;
    background: var(--bg-surface);
    border-bottom: 1px solid var(--border-muted);
    flex-shrink: 0;
  }

  /* The control reserves its own text widths (see shared/RefreshControl),
   * so it needs no clamp here: the age box clips a long progress status
   * instead of pushing the toolbar around. */
  .activity-refresh {
    flex: 0 0 auto;
    max-width: 100%;
    min-width: 0;
  }

  /* Pinned to the right end of the toolbar, or of the wrapped last row. */
  .activity-partial-note {
    margin-left: auto;
    font-size: 11px;
    /* Amber mixed toward the primary ink keeps the 11px note above 4.5:1;
       plain light amber is about 3.2:1 on white. */
    color: color-mix(in srgb, var(--accent-amber) 65%, var(--text-primary));
    white-space: nowrap;
  }

  .activity-content {
    flex: 1;
    overflow-y: auto;
    padding: 16px;
    display: flex;
    flex-direction: column;
    gap: 16px;
  }

  .activity-content :global(.chart-panel) {
    padding: 12px;
    min-width: 0;
  }

  /* ── First-load skeleton ──
   * Neutral blocks sized like the loaded report. A slow opacity pulse
   * (no sweep) signals progress; reduced motion holds it still. */
  .activity-skeleton {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }

  .skeleton-stats {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }

  .skeleton-stats :global(.skeleton-stat) {
    flex: 1;
    min-width: 120px;
    min-height: 78px;
    padding: 10px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .skeleton-stats :global(.skeleton-stat > .kit-card__body) {
    display: contents;
  }

  .activity-content :global(.skeleton-chart),
  .activity-content :global(.skeleton-table) {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .activity-content :global(.skeleton-chart > .kit-card__body),
  .activity-content :global(.skeleton-table > .kit-card__body) {
    display: contents;
  }

  .skeleton-row {
    display: flex;
    align-items: center;
    gap: 16px;
  }

  .skeleton-bar {
    display: block;
    border-radius: var(--radius-sm);
    background: color-mix(in srgb, var(--text-primary) 7%, transparent);
    animation: skeleton-pulse 1.8s ease-in-out infinite alternate;
  }

  .skeleton-value { width: 44px; height: 18px; }
  .skeleton-label { width: 72px; height: 10px; }
  .skeleton-tabs { width: 300px; height: 22px; }
  .skeleton-control { width: 140px; height: 22px; margin-left: auto; }
  .skeleton-plot { height: 190px; }
  .skeleton-heading { width: 80px; height: 12px; }
  .skeleton-cell-wide { flex: 2; height: 10px; }
  .skeleton-cell { flex: 1; height: 10px; }

  @keyframes skeleton-pulse {
    from { opacity: 1; }
    to { opacity: 0.5; }
  }

  @media (prefers-reduced-motion: reduce) {
    .skeleton-bar {
      animation: none;
    }
  }




</style>
