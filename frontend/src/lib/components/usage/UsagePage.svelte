<script lang="ts">
  import { modelPickerItems } from "../../utils/model-groups.js";
  import { Card, overlayScrollbars } from "@kenn-io/kit-ui";
  import { onDestroy, onMount, tick, untrack } from "svelte";
  import { usage, type UsageMode } from "../../stores/usage.svelte.js";
  import {
    buildUsageUrlParams,
    joinCsvParts,
    mergeUsageAndSessionUrlParams,
    parseWindowDays,
  } from "../../stores/usageUrl.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { filtersToParams, parseFiltersFromParams, splitExcludeProjectParam } from "../../stores/sessionFilters.js";
  import {
    SESSION_LABEL_PARAM,
    SESSION_PR_PARAM,
  } from "../../stores/sessionRouteParams.js";
  import { events } from "../../stores/events.svelte.js";
  import { router } from "../../stores/router.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { settings } from "../../stores/settings.svelte.js";
  import RangePicker from "../shared/RangePicker.svelte";
  import {
    resolveRange,
    selectionFromWindow,
    type RangeSelection,
  } from "../shared/rangeSelection.js";
  import UsageSummaryCards from "./UsageSummaryCards.svelte";
  import UsagePairwiseComparisonPanel from "./UsagePairwiseComparisonPanel.svelte";
  import CostTimeSeriesChart from "./CostTimeSeriesChart.svelte";
  import AttributionPanel from "./AttributionPanel.svelte";
  import TopSessionsTable from "./TopSessionsTable.svelte";
  import CacheEfficiencyPanel from "./CacheEfficiencyPanel.svelte";
  import SessionFilterControl from "../filters/SessionFilterControl.svelte";
  import SessionActiveFilters from "../filters/SessionActiveFilters.svelte";
  import FilterDropdown from "./FilterDropdown.svelte";
  import BranchPicker from "../shared/BranchPicker.svelte";
  import { searchBranches } from "../../api/client.js";
  import { BRANCH_LIST_SEP, branchNameList } from "../../branchFilters.js";
  import RefreshControl from "../shared/RefreshControl.svelte";
  import UsageModePicker from "./UsageModePicker.svelte";
  import TokenTypePicker from "./TokenTypePicker.svelte";
  import {
    usageModeFromParams,
    withUsageMode,
  } from "./usageMode.js";
  import {
    selectedTokenTypesFromParams,
    withSelectedTokenTypes,
    type UsageTokenType,
  } from "../../stores/usageTokenTypes.js";
  import {
    yokedDates,
    panelDateState,
    type PanelDateState,
  } from "../../stores/yokedDates.svelte.js";
  import { m } from "../../i18n/index.js";
  import { usageChartStyleMaps } from "../../utils/usageChartStyles.js";
  import { localDateStr } from "../../utils/dates.js";
  import { resolveRootColor } from "../../utils/calmSeriesColor.js";
  import { ui } from "../../stores/ui.svelte.js";

  let mounted = false;
  let unsubEvents: (() => void) | undefined;
  let pendingRefresh = false;
  let lastRefreshedSignature: string | null = null;
  let visible = $state(!document.hidden);
  let urlInitRan = $state(false);
  let urlWritebackReady = $state(false);
  const refreshReady = $derived(
    visible && urlInitRan && urlWritebackReady && !sessions.machineFilterPending,
  );

  function refreshUsage(): void {
    if (!refreshReady) {
      pendingRefresh = true;
      return;
    }
    pendingRefresh = false;
    void usage.fetchAll({ preserveTimeRange: true });
  }

  function onVisibilityChange(): void {
    visible = !document.hidden;
    if (document.hidden) {
      if (usage.isQuerying) {
        pendingRefresh = true;
        usage.cancelInFlightReads();
      }
    } else {
      if (pendingRefresh) refreshUsage();
      else usage.markNewData();
    }
  }

  $effect(() => {
    if (!usage.hasNewData || !refreshReady || usage.isQuerying) return;
    const timer = setTimeout(refreshUsage, Math.max(0, usage.lastFetchStartedAt + 60_000 - performance.now()));
    return () => clearTimeout(timer);
  });

  // Series colors are calmed per theme, so reading the theme re-resolves
  // the palette variables when it changes. High contrast keeps exact colors.
  const chartStyleMaps = $derived.by(() => {
    void ui.theme;
    void ui.kitTheme;
    return usageChartStyleMaps(usage.colorSummary, settings.chartPalette, {
      resolveColor: resolveRootColor,
      calm: !ui.highContrast,
      dark: ui.theme === "dark",
    });
  });

  // Keep projects already returned by the summary so a project remains
  // available after filtering removes it or the page is remounted.

  $effect(() => {
    const fromSummary = (usage.attributionSummary ?? usage.summary)?.projectTotals ?? [];
    const counts = usage.isTimeRangeSummaryProvisional
      ? {}
      : (usage.attributionSummary ?? usage.summary)?.sessionCounts.byProject ?? {};
    untrack(() => usage.mergeKnownProjects(fromSummary, counts));
  });

  const projectItems = $derived(usage.knownProjects);

  const legacyExcludedProjectCount = $derived(
    usage.excludedProjects
      ? usage.excludedProjects.split(",").filter(Boolean).length
      : 0,
  );

  $effect(() => {
    const summaryAgents = ((usage.attributionSummary ?? usage.summary)?.agentTotals ?? [])
      .map((agent) => ({ name: agent.agent }));
    const sessionAgents = sessions.agents.map((agent) => ({
      name: agent.name, count: agent.session_count,
    }));
    const filteredAgents = [usage.excludedAgents, sessions.filters.agent]
      .flatMap((csv) => csv.split(",").filter(Boolean).map((name) => ({ name })));
    untrack(() => {
      const agents = new Map(usage.knownAgents.map((agent) => [agent.name, agent]));
      for (const agent of [...summaryAgents, ...sessionAgents, ...filteredAgents]) {
        agents.set(agent.name, { ...agents.get(agent.name), ...agent });
      }
      usage.knownAgents = [...agents.values()].sort((a, b) => a.name.localeCompare(b.name));
    });
  });

  // The server applies the page's project scope to the branch search, so a
  // name used only in an excluded project is not offered.
  const branchScope = $derived(usage.branchSearchScope);
  const selectedBranchNames = $derived(
    usage.selectedGitBranch ? usage.selectedGitBranch.split(BRANCH_LIST_SEP) : [],
  );

  function searchUsageBranches(params: {
    projects?: string[];
    search: string;
    limit: number;
  }) {
    return searchBranches({
      ...params,
      projectKey: branchScope.projectKey,
      excludeProjects: branchScope.excludeProjects,
      excludeProjectKey: branchScope.excludeProjectKey,
      includeOneShot: sessions.filters.includeOneShot,
      includeAutomated: sessions.filters.includeAutomated,
      scope: "all",
    });
  }

  const agentItems = $derived(usage.knownAgents);

  const earliestUsage = $derived(
    [sync.stats?.earliest_session, sync.stats?.earliest_account_usage]
      .filter((timestamp): timestamp is string => !!timestamp)
      .map((timestamp) => localDateStr(new Date(timestamp)))
      .sort()[0] ?? null,
  );

  const rangeSelection = $derived(
    selectionFromWindow({
      isPinned: usage.isPinned,
      windowDays: usage.windowDays,
      from: usage.from,
      to: usage.to,
      earliestSession: earliestUsage,
    }),
  );

  function applyRange(sel: RangeSelection) {
    if (sel.mode === "relative" && sel.days > 0) {
      usage.setRollingWindow(sel.days);
      updateYokeFromUsage(panelDateState(usage.from, usage.to, {
        mode: "rolling",
        windowDays: sel.days,
      }));
    } else {
      const range = resolveRange(sel, earliestUsage);
      usage.setDateRange(range.from, range.to);
      updateYokeFromUsage(panelDateState(range.from, range.to, {
        mode: "fixed",
      }));
    }
  }

  // Track models from summary rows and applied filters. This keeps the model
  // dropdown usable when landing on a shared filtered URL.
  let knownModels: string[] = $state([]);

  function mergeIntoKnownModels(names: string[]): void {
    if (names.length === 0) return;
    const set = new Set(knownModels);
    let changed = false;
    for (const m of names) {
      if (m && !set.has(m)) {
        set.add(m);
        changed = true;
      }
    }
    if (changed) {
      knownModels = [...set].sort();
    }
  }

  // Seed from the filtered summary response.
  $effect(() => {
    const fromSummary = ((usage.attributionSummary ?? usage.summary)?.modelTotals ?? [])
      .map((model) => model.model);
    untrack(() => mergeIntoKnownModels(fromSummary));
  });

  $effect(() => {
    const filtered = usage.excludedModels.split(",").filter(Boolean);
    untrack(() => mergeIntoKnownModels(filtered));
  });

  const modelItems = $derived(
    modelPickerItems(knownModels, usage.excludedModels, usage.modelAliases),
  );
  // A failed exact refresh leaves the saved totals on screen, so the toolbar names them rather than claiming progress.
  const refreshStatus = $derived(
    usage.catchingUp
      ? usage.errors.summary ? m.usage_showing_saved_totals() : m.usage_catching_up()
      : undefined,
  );
  const unsupportedUsageMessage = $derived.by(() => {
    const kind = usage.isTimeRangeSummaryProvisional || usage.catchingUp
      ? undefined
      : usage.summary?.unsupportedUsage?.kind;
    if (kind === "copilot-no-token-data") {
      return m.usage_summary_unsupported_copilot_no_token_data();
    }
    if (kind) {
      return m.usage_summary_unsupported_generic();
    }
    return "";
  });
  const sessionUrlParams = $derived(
    filtersToParams({ ...sessions.filters, excludeProjects: [] }),
  );
  const sessionFilterSignature = $derived(
    JSON.stringify(sessionUrlParams),
  );
  function applyUsagePanelDate(state: PanelDateState): boolean {
    const before = JSON.stringify({
      from: usage.from,
      to: usage.to,
      isPinned: usage.isPinned,
      windowDays: usage.windowDays,
    });
    if (state.mode === "rolling" && state.windowDays) {
      usage.applyRollingWindow(state.windowDays);
    } else {
      usage.applyDateRange(state.from, state.to);
    }
    const after = JSON.stringify({
      from: usage.from,
      to: usage.to,
      isPinned: usage.isPinned,
      windowDays: usage.windowDays,
    });
    return before !== after;
  }

  function updateYokeFromUsage(state: PanelDateState | null): void {
    if (state) yokedDates.updateFromPanel(state);
  }

  // URL-init: seed store filters from URL params when landing
  // on /usage with a deep-link. A bare /usage preserves the
  // current store state (restored from localStorage). Only
  // apply params that are actually present in the URL.
  const USAGE_FILTER_KEYS = new Set([
    "from", "to", "window_days",
    "exclude_model", "exclude_agent", "branch",
  ]);
  const SESSION_FILTER_KEYS = new Set([
    "project", "machine", "git_branch", "agent",
    "termination",
    "active_since", "exclude_project",
    "min_messages", "max_messages", "min_user_messages",
    "include_one_shot", "include_automated",
  ]);
  function usageSupportedSessionParams(
    params: Record<string, string>,
  ): Record<string, string> {
    const supported: Record<string, string> = {};
    for (const [key, value] of Object.entries(params)) {
      if (SESSION_FILTER_KEYS.has(key)) {
        supported[key] = value;
      }
    }
    return supported;
  }

  let initialFetchDone = $state(false);

  function selectUsageMode(mode: UsageMode): void {
    if (!usage.setMode(mode)) return;
    router.replaceParams(withSelectedTokenTypes(
      withUsageMode(router.params, mode),
      usage.selectedTokenTypes,
      mode,
    ));
    void usage.fetchTopSessions();
  }

  function selectTokenTypes(selected: UsageTokenType[]): void {
    if (!usage.setSelectedTokenTypes(selected)) return;
    router.replaceParams(withSelectedTokenTypes(
      withUsageMode(router.params, usage.mode),
      usage.selectedTokenTypes,
      usage.mode,
    ));
    void usage.fetchTopSessions();
  }

  // Reset before the URL write-back and hydration below, so the old
  // exclusions never reach the URL that hydration reads back.
  $effect(() => {
    void sessions.filters.project;
    untrack(() => usage.resetExclusionsOnScopeChange());
  });

  $effect(() => {
    const route = router.route;
    const params = router.params;
    untrack(() => {
      if (route === "token-usage") {
        router.replace("usage", withUsageMode(params, "token"));
        return;
      }
      if (route !== "usage") return;
      const nextMode = usageModeFromParams(params);
      const modeChanged = usage.setMode(nextMode);
      const tokenTypesChanged = nextMode === "token"
        ? usage.setSelectedTokenTypes(
            selectedTokenTypesFromParams(params),
          )
        : false;
      if ((modeChanged || tokenTypesChanged) && urlInitRan) {
        void usage.fetchTopSessions();
      }
      const hasDateParam = !!params["from"] || !!params["to"];
      const parsedWindowDays = parseWindowDays(params["window_days"]);
      const supportedSessionParams =
        usageSupportedSessionParams(params);
      const hasSessionFilterKeys =
        Object.keys(supportedSessionParams).length > 0;
      const hasUsageFilterKeys = Object.keys(params).some(
        (k) => USAGE_FILTER_KEYS.has(k),
      );
      const hasFilterKeys =
        hasUsageFilterKeys || hasSessionFilterKeys;

      let changed = false;
      let sessionChanged = false;

      if (!hasDateParam && parsedWindowDays === null) {
        const seed = yokedDates.seedForPanel();
        const state = seed
          ? panelDateState(seed.from, seed.to, {
              mode: seed.mode,
              windowDays: seed.windowDays,
            })
          : null;
        if (state) {
          changed = applyUsagePanelDate(state) || changed;
        } else {
          changed = applyUsagePanelDate({
            from: usage.from,
            to: usage.to,
            mode: "rolling",
            windowDays: usage.windowDays,
          }) || changed;
        }
      }

      // Apply rolling window from URL when present and the URL is
      // not pinning a specific date range.
      if (!hasDateParam && parsedWindowDays !== null) {
        const stateBefore = JSON.stringify({
          from: usage.from,
          to: usage.to,
          isPinned: usage.isPinned,
          windowDays: usage.windowDays,
        });
        usage.applyRollingWindow(parsedWindowDays);
        const stateAfter = JSON.stringify({
          from: usage.from,
          to: usage.to,
          isPinned: usage.isPinned,
          windowDays: usage.windowDays,
        });
        changed = stateBefore !== stateAfter || changed;
        updateYokeFromUsage(panelDateState(usage.from, usage.to, {
          mode: "rolling",
          windowDays: parsedWindowDays,
        }));
      }

      if (!hasFilterKeys) {
        if (changed && urlInitRan) {
          usage.fetchAll();
        }
        urlInitRan = true;
        return;
      }
      const { hideUnknownProject, excludeProjects } = splitExcludeProjectParam(params["exclude_project"]);
      if (hasSessionFilterKeys) {
        const currentSessionParams = filtersToParams(
          sessions.filters,
        );
        // Only the unknown project toggle is shared; Usage owns its named exclusions.
        const hydratedParams = { ...supportedSessionParams };
        hydratedParams["exclude_project"] = joinCsvParts(...sessions.filters.excludeProjects, hideUnknownProject ? "unknown" : "");
        for (const key of [SESSION_LABEL_PARAM, SESSION_PR_PARAM]) {
          const value = currentSessionParams[key];
          if (value) hydratedParams[key] = value;
        }
        const nextSessionParams = filtersToParams(
          parseFiltersFromParams(hydratedParams),
        );
        if (
          JSON.stringify(nextSessionParams) !==
          JSON.stringify(currentSessionParams)
        ) {
          sessions.initFromParams(hydratedParams);
          sessionChanged = true;
        }
      }
      if (hasDateParam) {
        const state = panelDateState(
          params["from"] ?? usage.from,
          params["to"] ?? usage.to,
          { mode: "fixed" },
        );
        if (state) {
          changed = applyUsagePanelDate(state) || changed;
          updateYokeFromUsage(state);
        }
      }
      usage.resetExclusionsOnScopeChange();
      const newExProject = excludeProjects.join(",");
      if (newExProject !== usage.excludedProjects) {
        usage.excludedProjects = newExProject;
        changed = true;
      }
      const newExAgent = params["exclude_agent"] ?? "";
      if (newExAgent !== usage.excludedAgents) {
        usage.excludedAgents = newExAgent;
        changed = true;
      }
      const newBranch = branchNameList(params["branch"] ?? "");
      if (newBranch !== usage.selectedGitBranch) {
        usage.selectedGitBranch = newBranch;
        usage.focusedBranch = null;
        changed = true;
      }
      const newExModel = params["exclude_model"] ?? "";
      if (newExModel !== usage.excludedModels) {
        usage.excludedModels = newExModel;
        changed = true;
      }
      if ((changed || sessionChanged) && urlInitRan) {
        usage.fetchAll();
      }
      urlInitRan = true;
    });
  });

  // URL write-back: keep URL params in sync with filter state
  // so users can share/bookmark the view.
  $effect(() => {
    const state = {
      from: usage.from,
      to: usage.to,
      isPinned: usage.isPinned,
      windowDays: usage.windowDays,
      excludedProjects: usage.excludedProjects,
      excludedProjectKeys: usage.excludedProjectKeys,
      excludedAgents: usage.excludedAgents,
      selectedGitBranch: usage.selectedGitBranch,
      excludedModels: usage.excludedModels,
    };
    const nextParams = withSelectedTokenTypes(
      withUsageMode(
        mergeUsageAndSessionUrlParams(
          buildUsageUrlParams(state),
          sessionUrlParams,
        ),
        usage.mode,
      ),
      usage.selectedTokenTypes,
      usage.mode,
    );
    const ready = urlInitRan && urlWritebackReady;
    untrack(() => {
      if (!ready || router.route !== "usage") return;
      router.replaceParams(nextParams);
    });
  });

  $effect(() => {
    const signature = sessionFilterSignature;
    const ready = urlInitRan && urlWritebackReady && !sessions.machineFilterPending;
    untrack(() => {
      if (!ready || !signature || router.route !== "usage" || !mounted) {
        return;
      }
      if (signature === lastRefreshedSignature) return;
      lastRefreshedSignature = signature;
      if (!initialFetchDone) {
        initialFetchDone = true;
      }
      refreshUsage();
    });
  });

  onMount(() => {
    mounted = true;
    document.addEventListener("visibilitychange", onVisibilityChange);
    // The Agent dropdown reads sessions.agents, which is otherwise loaded
    // lazily by the sidebar filter control; a direct /usage visit needs it too.
    sessions.loadAgents();
    unsubEvents = events.subscribe((event) => {
      if (event.scope === "sessions" || event.scope === "sync") sessions.refreshFilterOptions();
      usage.markNewData();
    });
    tick().then(() => {
      urlWritebackReady = true;
    });
  });

  onDestroy(() => {
    document.removeEventListener("visibilitychange", onVisibilityChange);
    usage.cancelInFlightReads();
    unsubEvents?.();
  });
</script>

<div class="usage-page">
  <div class="usage-toolbar">
    <div class="toolbar-controls">
      <UsageModePicker
        value={usage.mode}
        onChange={selectUsageMode}
      />

      {#if usage.mode === "token"}
        <TokenTypePicker
          value={usage.selectedTokenTypes}
          onChange={selectTokenTypes}
        />
      {/if}

      <div class="usage-filter-anchor">
        <SessionFilterControl
          showDisplay={false}
          showStarred={false}
          showLabelFilters={false}
          align="left"
          extraActive={usage.hasActiveFilters || !!sessions.filters.project}
          onClearExtra={() => {
            sessions.filters.project = "";
            usage.clearFilters();
          }}
        />
      </div>

      <RangePicker
        selection={rangeSelection}
        busy={usage.isQuerying}
        earliestSession={earliestUsage}
        onSelect={applyRange}
      />

      <FilterDropdown
        label={m.analytics_col_project()}
        selectedLabel={usage.selectedProjectKey ? usage.focusLabel : ""}
        items={projectItems}
        excludedCsv={usage.excludedProjectKeys}
        unlistedExcludedCount={legacyExcludedProjectCount}
        onToggle={(key) => usage.toggleProjectKey(key)}
        onSelectAll={() => usage.selectAllProjects()}
        onDeselectAll={() =>
          usage.deselectAllProjectKeys(projectItems.map((p) => p.id))}
      />

      <FilterDropdown
        label={m.analytics_col_agent()}
        items={agentItems}
        excludedCsv={usage.excludedAgents}
        onToggle={(name) => usage.toggleAgent(name)}
        onSelectAll={() => usage.selectAllAgents()}
        onDeselectAll={() =>
          usage.deselectAllAgents(agentItems.map((a) => a.name))}
      />

      <FilterDropdown
        label={m.usage_model()}
        selectedLabel={usage.selectedModel}
        items={modelItems}
        excludedCsv={usage.displayedModels}
        unlistedExcludedCount={usage.partlyExcludedModelCount}
        onToggle={(name) => usage.toggleModel(name)}
        onSelectAll={() => usage.selectAllModels()}
        onDeselectAll={() =>
          usage.deselectAllModels(modelItems.map((m) => m.name))}
      />

      <BranchPicker
        mode="multi"
        selected={selectedBranchNames}
        projects={branchScope.projects}
        scopeKey={`${branchScope.projectKey}|${branchScope.excludeProjects.join(",")}|${branchScope.excludeProjectKey}`}
        search={searchUsageBranches}
        label={m.usage_branch()}
        allLabel={m.activity_all_branches()}
        idleLabel={m.usage_filter_all({ label: m.usage_branch() })}
        selectedLabel={usage.focusedBranch?.label}
        placeholder={m.activity_filter_branches_placeholder()}
        clearSearchLabel={m.shared_branch_clear_search()}
        loadingLabel={m.shared_branch_loading()}
        emptyLabel={m.shared_branch_no_match()}
        refineLabel={m.shared_branch_refine()}
        noBranchLabel={m.shared_no_branch()}
        onChange={(names) => usage.setBranchNames(names)}
      />

      <RefreshControl
        lastUpdatedAt={usage.lastUpdatedAt}
        queryDurationMs={usage.lastQueryDurationMs}
        querySteps={usage.lastQuerySteps}
        liveQuery={usage.liveQuery}
        status={refreshStatus}
        statusWidthSamples={[m.usage_catching_up(), m.usage_showing_saved_totals()]}
        busy={usage.isQuerying}
        onRefresh={(reason) => reason === "manual" ? refreshUsage() : usage.markNewData()}
        label={m.usage_refresh()}
        title={m.shared_refresh()}
      />

    </div>
  </div>

  <!-- Clear all also resets session filters, whose change effect does the one refresh. -->
  <SessionActiveFilters
    onClearProjects={() => {
      usage.clearTimeRange(false);
      usage.clearFilters(false);
    }}
  />

  <div
    class="usage-content"
    class:querying={usage.isQuerying}
    aria-busy={usage.isQuerying}
    {@attach overlayScrollbars({ axis: "y" })}
  >
    {#if usage.isQuerying}
      <div class="query-progress" aria-hidden="true"></div>
    {/if}

    {#if unsupportedUsageMessage}
      <Card level="default" padding="none" class="usage-note">
        <div role="status">
          {unsupportedUsageMessage}
        </div>
      </Card>
    {/if}

    <UsageSummaryCards />

    <Card level="default" padding="none" class="chart-panel wide">
      <CostTimeSeriesChart
        styleMap={chartStyleMaps[usage.toggles.timeSeries.groupBy]}
      />
    </Card>

    <Card level="default" padding="none" class="chart-panel wide">
      <AttributionPanel
        styleMap={chartStyleMaps[usage.toggles.attribution.groupBy]}
      />
    </Card>

    <div class="bottom-grid">
      <Card level="default" padding="none" class="chart-panel bounded">
        <!-- svelte-ignore a11y_no_noninteractive_tabindex (scrollable region needs keyboard access) -->
        <div
          class="bounded-scroll"
          role="region"
          tabindex="0"
          aria-label={m.analytics_top_sessions_title()}
          {@attach overlayScrollbars({ axis: "both" })}
        >
          <TopSessionsTable />
        </div>
      </Card>
      <Card level="default" padding="none" class="chart-panel bounded">
        <!-- svelte-ignore a11y_no_noninteractive_tabindex (scrollable region needs keyboard access) -->
        <div
          class="bounded-scroll"
          role="region"
          tabindex="0"
          aria-label={m.usage_cache_efficiency_title()}
          {@attach overlayScrollbars({ axis: "both" })}
        >
          <CacheEfficiencyPanel />
        </div>
      </Card>
    </div>

    <Card level="default" padding="none" class="chart-panel wide">
      <UsagePairwiseComparisonPanel />
    </Card>
  </div>
</div>

<style>
  .usage-page {
    flex: 1;
    display: flex;
    flex-direction: column;
    min-height: 0;
  }

  .usage-toolbar {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 8px 16px;
    background: var(--bg-surface);
    border-bottom: 1px solid var(--border-muted);
    flex-shrink: 0;
  }

  .toolbar-controls {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    flex: 1;
  }

  .usage-filter-anchor {
    position: relative;
    display: flex;
    align-items: center;
  }

  /* In this chip row the filter button is the one funnel for the group,
     so it gets the same framing as the Project/Agent/Model chips beside
     it instead of floating as a bare glyph. */
  .usage-filter-anchor :global(.filter-btn) {
    width: var(--filter-chip-height);
    height: var(--filter-chip-height);
    background: var(--bg-raised, var(--bg-inset));
    border: var(--border-width, 1px) solid var(--border-muted);
    box-shadow: var(--shadow-raised, none);
    border-radius: var(--kit-control-radius, var(--radius-sm));
  }

  .usage-content {
    flex: 1;
    overflow-y: auto;
    padding: 16px;
    display: flex;
    flex-direction: column;
    gap: 16px;
    position: relative;
    transition: opacity 0.12s;
  }

  .usage-content :global(.usage-note) {
    padding: 12px 14px;
    border-left: 4px solid var(--accent-blue);
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    color: var(--text-secondary);
  }

  .usage-content.querying {
    opacity: 0.88;
  }

  .query-progress {
    position: absolute;
    top: 0;
    left: 0;
    right: 0;
    z-index: 4;
    height: 2px;
    overflow: hidden;
    background: color-mix(
      in srgb,
      var(--accent-blue) 16%,
      transparent
    );
  }

  .query-progress::before {
    content: "";
    display: block;
    width: 38%;
    height: 100%;
    background: var(--accent-blue);
    border-radius: 999px;
    animation: query-progress 1s ease-in-out infinite;
  }

  .usage-content :global(.chart-panel) {
    padding: 12px;
    min-width: 0;
  }

  .usage-content :global(.chart-panel.wide) {
    width: 100%;
  }

  .bottom-grid {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 12px;
    align-items: start;
  }

  .usage-content :global(.chart-panel.bounded) {
    display: flex;
    flex-direction: column;
    max-height: min(420px, 48vh);
    padding: 0;
    overflow: hidden;
  }

  .usage-content :global(.chart-panel.bounded > .kit-card__body) {
    display: flex;
    flex-direction: column;
    flex: 1;
    min-height: 0;
  }

  .bounded-scroll {
    flex: 1;
    min-height: 0;
    padding: 12px;
    overflow: auto;
    border-radius: inherit;
  }

  @media (max-width: 760px) {
    .toolbar-controls {
      min-width: 0;
      --branch-picker-min-width: 100%;
      --branch-picker-max-width: 100%;
    }

    .toolbar-controls > :global(.filter-chip-dropdown),
    .toolbar-controls > :global(.branch-picker) {
      width: 100%;
    }

    .bottom-grid {
      grid-template-columns: 1fr;
    }
  }

  @keyframes query-progress {
    0% {
      transform: translateX(-105%);
    }
    100% {
      transform: translateX(265%);
    }
  }
</style>
