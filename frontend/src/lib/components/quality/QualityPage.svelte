<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { formatDayRange, m } from "../../i18n/index.js";
  import { onMount, onDestroy, untrack } from "svelte";
  import { analytics } from "../../stores/analytics.svelte.js";
  import { analyticsPageDates } from "../../stores/analyticsPageDates.js";
  import { router } from "../../stores/router.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { events } from "../../stores/events.svelte.js";
  import {
    yokedDates,
    panelDateState,
    panelStateToRange,
    rangeToInsightParams,
    rangeToPanelDate,
    type PanelDateState,
  } from "../../stores/yokedDates.svelte.js";
  import { rollingRange } from "../../utils/dates.js";
  import { scoreToGrade } from "../../utils/grade.js";
  import { agentLabel } from "../../utils/agents.js";
  import type { AutomatedScope } from "../../api/types.js";
  import { Card, EmptyState, overlayScrollbars, Typeahead } from "@kenn-io/kit-ui";
  import LoadError from "../shared/LoadError.svelte";
  import StatCard from "../analytics/StatCard.svelte";
  import ProjectTypeahead from "../layout/ProjectTypeahead.svelte";
  import FilterChip from "../shared/FilterChip.svelte";
  import RangePicker from "../shared/RangePicker.svelte";
  import RefreshControl from "../shared/RefreshControl.svelte";
  import {
    resolveRange,
    selectionFromWindow,
    type RangeSelection,
  } from "../shared/rangeSelection.js";
  import {
    buildQualityPatterns,
    buildQualitySummary,
    buildRuleBasedRecommendations,
  } from "./qualityPatterns.js";
  import QualityEvidencePanel from "./QualityEvidencePanel.svelte";
  import QualityPatternCard from "./QualityPatternCard.svelte";
  import { SignalEvidence } from "./signalEvidence.svelte.js";

  const QUALITY_WINDOW_PARAM = "window_days";
  const QUALITY_DATE_PARAM_KEYS = [
    QUALITY_WINDOW_PARAM,
    "date_from",
    "date_to",
  ] as const;

  let unsubEvents: (() => void) | undefined;
  let initialFetchPending = $state(false);
  const evidence = new SignalEvidence();
  // A materialized page default is not date intent. Only picker input, a
  // dated URL, or a shared seed may serialize dates back into the URL.
  let qualityDateIntentEstablished = false;

  const signals = $derived(analytics.signals);
  const summary = $derived(buildQualitySummary(signals));
  const patterns = $derived(buildQualityPatterns(signals));
  const recommendations = $derived(
    buildRuleBasedRecommendations(patterns),
  );
  const loading = $derived(analytics.loading.signals);
  const querying = $derived(analytics.querying.signals);
  const error = $derived(analytics.errors.signals);
  const earliestSession = $derived(sync.stats?.earliest_session ?? null);
  const rangeSelection = $derived(
    selectionFromWindow({
      isPinned: analytics.isPinned,
      windowDays: analytics.windowDays,
      from: analytics.from,
      to: analytics.to,
      earliestSession,
    }),
  );
  const hasData = $derived(
    summary.totalSessions > 0 || summary.computedQualitySessions > 0,
  );
  const maxGradeCount = $derived(
    Math.max(
      1,
      ...summary.scoreDistribution.map((bucket) => bucket.count),
    ),
  );
  const agentOptions = $derived.by(() => {
    const opts = [...sessions.agents]
      .sort((a, b) => b.session_count - a.session_count)
      .map((agent) => ({
        name: agent.name,
        label: `${agentLabel(agent.name)} (${formatCount(agent.session_count)})`,
        displayLabel: agentLabel(agent.name),
        count: agent.session_count,
      }));
    return [
      {
        name: "",
        label: m.insights_page_all_agents(),
        displayLabel: m.filter_dropdown_all(),
        count: 0,
      },
      ...opts,
    ];
  });
  const scopeOptions = $derived([
    { name: "", label: m.insights_page_scope_no_automated() },
    {
      name: "all",
      label: m.insights_page_scope_both(),
      displayLabel: m.insights_page_scope_both_chip(),
    },
    { name: "automated", label: m.insights_page_scope_only_automated() },
  ]);

  function applyRange(sel: RangeSelection) {
    let state: PanelDateState | null = null;
    if (sel.mode === "relative" && sel.days > 0) {
      analytics.setRollingWindow(sel.days);
      state = panelDateState(analytics.from, analytics.to, {
        mode: "rolling",
        windowDays: sel.days,
      });
    } else {
      const range = resolveRange(sel, earliestSession);
      analytics.setDateRange(range.from, range.to);
      state = panelDateState(range.from, range.to, { mode: "fixed" });
    }
    updateYokeFromQuality(state);
  }

  function parseQualityWindowDays(raw: string | undefined): number | null {
    if (!raw) return null;
    const n = Number.parseInt(raw, 10);
    if (!Number.isInteger(n) || n <= 0 || String(n) !== raw) {
      return null;
    }
    return n;
  }

  function qualityParamsToPanelDate(
    params: Record<string, string>,
  ): PanelDateState | null {
    const windowDays = parseQualityWindowDays(params[QUALITY_WINDOW_PARAM]);
    if (windowDays !== null) {
      const range = rollingRange(windowDays);
      return panelDateState(range.from, range.to, {
        mode: "rolling",
        windowDays,
      });
    }
    return panelDateState(
      params.date_from ?? "",
      params.date_to ?? "",
      { mode: "fixed" },
    );
  }

  function hasQualityDateParams(
    params: Record<string, string>,
  ): boolean {
    return !!params.date_from || !!params.date_to ||
      !!params[QUALITY_WINDOW_PARAM];
  }

  function applyQualityPanelDate(state: PanelDateState): boolean {
    const before = JSON.stringify({
      from: analytics.from,
      to: analytics.to,
      isPinned: analytics.isPinned,
      windowDays: analytics.windowDays,
    });
    if (state.mode === "rolling" && state.windowDays) {
      analytics.applyRollingWindow(state.windowDays);
    } else {
      analytics.applyDateRange(state.from, state.to);
    }
    const after = JSON.stringify({
      from: analytics.from,
      to: analytics.to,
      isPinned: analytics.isPinned,
      windowDays: analytics.windowDays,
    });
    return before !== after;
  }

  function currentQualityPanelDate(): PanelDateState | null {
    if (!analytics.isPinned) {
      return panelDateState(analytics.from, analytics.to, {
        mode: "rolling",
        windowDays: analytics.windowDays,
      });
    }
    return panelDateState(analytics.from, analytics.to, {
      mode: "fixed",
    });
  }

  function paramsWithQualityDate(
    state: PanelDateState | null = qualityDateIntentEstablished
      ? currentQualityPanelDate()
      : null,
    extra: Record<string, string> = {},
  ): Record<string, string> {
    const nextParams = { ...router.params };
    for (const key of QUALITY_DATE_PARAM_KEYS) {
      delete nextParams[key];
    }
    if (state) {
      const range = panelStateToRange(state, Date.now());
      if (range) {
        Object.assign(nextParams, rangeToInsightParams(range));
      }
    }
    return { ...nextParams, ...extra };
  }

  function writeQualityDateParams(state: PanelDateState): void {
    router.replaceParams(paramsWithQualityDate(state));
  }

  function updateYokeFromQuality(state: PanelDateState | null): void {
    if (!state) return;
    qualityDateIntentEstablished = true;
    yokedDates.updateFromPanel(state);
    writeQualityDateParams(state);
  }

  function seedQualityYoke(): void {
    const urlState = qualityParamsToPanelDate(router.params);
    if (urlState) {
      qualityDateIntentEstablished = true;
      applyQualityPanelDate(urlState);
      yokedDates.updateFromPanel(urlState);
      return;
    }
    if (hasQualityDateParams(router.params)) return;

    const seed = yokedDates.seedForPanel();
    const retained = seed
      ? null
      : analyticsPageDates.restoreWithIntent("quality");
    const state = seed
      ? rangeToPanelDate(seed)
      : retained?.state ?? null;
    if (!state) return;
    if (retained) {
      qualityDateIntentEstablished = retained.explicitDateIntent;
    }
    applyQualityPanelDate(state);
    if (retained?.explicitDateIntent) {
      yokedDates.updateFromPanel(state);
    }
    if (seed || retained?.explicitDateIntent) {
      qualityDateIntentEstablished = true;
      writeQualityDateParams(state);
    }
  }

  function fetchQualitySignals() {
    analytics.fetchSignalsForQuality();
    const state = currentQualityPanelDate();
    if (state?.mode === "rolling" && qualityDateIntentEstablished) {
      if (yokedDates.range !== null) {
        yokedDates.updateFromPanel(state);
      }
      writeQualityDateParams(state);
    }
  }

  function handleProjectChange(value: string) {
    analytics.project = value;
    fetchQualitySignals();
  }

  function handleAgentChange(value: string) {
    analytics.agent = value;
    fetchQualitySignals();
  }

  function handleAutomatedScopeChange(value: string) {
    const scope = (value || "human") as AutomatedScope;
    analytics.automatedScope = scope;
    analytics.includeAutomated = scope !== "human";
    fetchQualitySignals();
  }

  function handleRefresh() {
    fetchQualitySignals();
  }

  function openFrictionLog(event: MouseEvent) {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) {
      return;
    }
    event.preventDefault();
    router.navigate("friction");
  }

  function selectedSignalLabel(): string {
    const selected = evidence.selectedSignalId;
    if (!selected) return m.insights_page_signal_examples();
    for (const pattern of patterns) {
      const found = pattern.drivers.find(
        (driver) => driver.id === selected,
      );
      if (found) return found.label;
    }
    return selected;
  }

  function refreshAfterEvent() {
    sessions.refreshFilterOptions();
    fetchQualitySignals();
  }

  onMount(() => {
    seedQualityYoke();
    sessions.refreshFilterOptions();
    initialFetchPending = sessions.machineFilterPending;
    if (!initialFetchPending) fetchQualitySignals();
    unsubEvents = events.subscribeDebounced(refreshAfterEvent);
  });

  $effect(() => {
    const headerProject = sessions.filters.project;
    const hideUnknownProject = sessions.filters.hideUnknownProject;
    const headerMachine = sessions.filters.machine;
    const headerBranch = sessions.filters.branch;
    const headerAgent = sessions.filters.agent;
    const headerTermination = sessions.filters.termination;
    const headerRecentlyActive = sessions.filters.recentlyActive;
    const headerMinUserMessages =
      sessions.filters.minUserMessages;
    const headerIncludeOneShot =
      sessions.filters.includeOneShot;
    const headerIncludeAutomated =
      sessions.filters.includeAutomated;
    const headerAutomatedScope = headerIncludeAutomated
      ? "all"
      : "human";

    const changed =
      untrack(() => analytics.project) !== headerProject ||
      untrack(() => analytics.hideUnknownProject) !== hideUnknownProject ||
      untrack(() => analytics.machine) !== headerMachine ||
      untrack(() => analytics.branch) !== headerBranch ||
      untrack(() => analytics.agent) !== headerAgent ||
      untrack(() => analytics.termination) !== headerTermination ||
      untrack(() => analytics.recentlyActive) !==
        headerRecentlyActive ||
      untrack(() => analytics.minUserMessages) !==
        (headerMinUserMessages > 0 ? headerMinUserMessages : 0) ||
      untrack(() => analytics.includeOneShot) !==
        headerIncludeOneShot ||
      untrack(() => analytics.includeAutomated) !==
        headerIncludeAutomated ||
      untrack(() => analytics.automatedScope) !==
        headerAutomatedScope;

    if ((changed || initialFetchPending) && !sessions.machineFilterPending) {
      initialFetchPending = false;
      analytics.project = headerProject;
      analytics.hideUnknownProject = hideUnknownProject;
      analytics.machine = headerMachine;
      analytics.branch = headerBranch;
      analytics.agent = headerAgent;
      analytics.termination = headerTermination;
      analytics.recentlyActive = headerRecentlyActive;
      analytics.minUserMessages =
        headerMinUserMessages > 0 ? headerMinUserMessages : 0;
      analytics.includeOneShot = headerIncludeOneShot;
      analytics.includeAutomated = headerIncludeAutomated;
      analytics.automatedScope = headerAutomatedScope;
      untrack(() => fetchQualitySignals());
    }
  });

  onDestroy(() => {
    analytics.cancelInFlightReads();
    const state = currentQualityPanelDate();
    if (state) {
      analyticsPageDates.retain(
        "quality",
        state,
        qualityDateIntentEstablished,
      );
    }
    unsubEvents?.();
  });


</script>

<div class="quality-page">
  <header class="toolbar">
    <RangePicker
      selection={rangeSelection}
      busy={querying}
      {earliestSession}
      onSelect={applyRange}
    />

    <div class="filter-group">
      <FilterChip active={analytics.project !== ""}>
        <ProjectTypeahead
          projects={sessions.projects}
          value={analytics.project}
          onselect={handleProjectChange}
          triggerPrefix={`${m.analytics_col_project()}:`}
          allLabel={m.filter_dropdown_all()}
        />
      </FilterChip>
      <FilterChip active={analytics.agent !== ""}>
        <Typeahead
          options={agentOptions}
          value={analytics.agent}
          fallbackLabel={analytics.agent
            ? agentLabel(analytics.agent)
            : m.filter_dropdown_all()}
          placeholder={m.insights_page_filter_agents()}
          title={m.insights_page_filter_by_agent()}
          emptyLabel={m.insights_page_no_matching_agents()}
          triggerPrefix={`${m.analytics_col_agent()}:`}
          onselect={handleAgentChange}
        />
      </FilterChip>
      <FilterChip active={analytics.automatedScope !== "human"}>
        <Typeahead
          options={scopeOptions}
          value={analytics.automatedScope === "human"
            ? ""
            : analytics.automatedScope}
          fallbackLabel={m.insights_page_scope_no_automated()}
          placeholder={m.insights_page_filter_scopes()}
          title={m.insights_page_filter_by_scope()}
          emptyLabel={m.insights_page_no_matching_scopes()}
          triggerPrefix={`${m.insights_page_session_scope()}:`}
          onselect={handleAutomatedScopeChange}
        />
      </FilterChip>
    </div>

    <RefreshControl
      lastUpdatedAt={analytics.qualityLastUpdatedAt}
      queryDurationMs={analytics.qualityLastQueryDurationMs}
      querySteps={analytics.qualityLastQuerySteps}
      liveQuery={analytics.qualityLiveQuery}
      busy={querying}
      onRefresh={handleRefresh}
      label={m.quality_page_refresh()}
      title={m.quality_page_refresh()}
    />
  </header>

  <main
    class="content"
    class:querying
    aria-busy={querying}
    {@attach overlayScrollbars({ axis: "y" })}
  >
    {#if querying}
      <div class="query-progress" aria-hidden="true"></div>
    {/if}

    <section class="section-block" aria-labelledby="actions-title">
      <div class="section-heading compact">
        <div>
          <div class="eyebrow">
            <span class="badge rule">{m.insights_page_rule_based()}</span>
            <span>{m.insights_page_next_actions()}</span>
          </div>
          <h2 id="actions-title">{m.insights_page_deterministic_recommendations()}</h2>
        </div>
        <p class="quality-help">
          {m.quality_page_help_intro()}
          <a
            href="https://www.agentsview.io/quality/"
            target="_blank"
            rel="noopener noreferrer"
            class="quality-help-link"
          >
            {m.quality_page_help_docs()}
          </a>
        </p>
      </div>

      {#if !signals}
        <!-- Recommendations come from the quality signals; until they load,
             the Quality patterns section below shows loading or the error. -->
      {:else if recommendations.length === 0}
        <Card level="default" padding="none" class="state-panel compact-state">
          <strong>{m.insights_page_no_rule_actions()}</strong>
          <span>
            {m.insights_page_patterns_clear()}
          </span>
        </Card>
      {:else}
        <div class="recommendation-list">
          {#each recommendations as rec}
            <Card level="default" padding="none" class="recommendation">
              <!-- The section header carries the rule-based badge once for
                   every card below it. -->
              <article class="recommendation-content">
                <strong>{rec.label}</strong>
                <p>{rec.rationale}</p>
              </article>
            </Card>
          {/each}
        </div>
      {/if}
      {#if sync.serverVersion?.friction_readable === true}
        <Card level="default" padding="none" class="friction-link-card">
          <article class="friction-link-content">
            <strong>{m.friction_quality_card_title()}</strong>
            <p>{m.friction_quality_card_body()}</p>
            <a class="friction-link" href={router.buildHref("friction")} onclick={openFrictionLog}>
              {m.friction_quality_card_open()}
            </a>
          </article>
        </Card>
      {/if}
    </section>

    <section class="section-block" aria-labelledby="facts-title">
      <div class="section-heading">
        <div>
          <div class="eyebrow">
            <span class="badge rule">{m.insights_page_rule_based()}</span>
            <span>{m.insights_page_scored_facts()}</span>
          </div>
          <h2 id="facts-title">{m.insights_page_quality_patterns()}</h2>
        </div>
        <p>
          <!-- Non-breaking spaces keep the range from wrapping mid-date. -->
          {m.insights_page_deterministic_counts({
            range: formatDayRange(analytics.from, analytics.to).replace(/ /g, "\u00a0"),
          })}
        </p>
      </div>

      {#if error && !signals}
        <LoadError message={error} onRetry={fetchQualitySignals} telemetry="analytics" />
      {:else if loading && !signals}
        <div class="summary-grid" aria-live="polite">
          {#each Array(4) as _}
            <div class="skeleton-card"></div>
          {/each}
        </div>
        <div class="pattern-grid">
          {#each Array(4) as _}
            <Card level="default" padding="none" class="skeleton-pattern"></Card>
          {/each}
        </div>
      {:else if !hasData && error}
        <!-- The last good read was empty; say the refresh failed rather
             than repeat that empty result. -->
        <LoadError message={error} onRetry={fetchQualitySignals} telemetry="analytics" />
      {:else if !hasData}
        <EmptyState
          align="top"
          title={m.insights_page_no_scored_data()}
          description={m.insights_page_no_scored_data_hint()}
        />
      {:else}
        {#if error}
          <LoadError message={error} onRetry={fetchQualitySignals} telemetry="analytics" />
        {/if}

        <div class="summary-grid">
          <StatCard
            tier="lead"
            label={m.insights_page_average_score()}
            value={summary.avgHealthScore == null
              ? "--"
              : String(Math.round(summary.avgHealthScore))}
            sub={summary.avgHealthScore == null
              ? m.insights_page_no_scored_sessions()
              : m.insights_page_grade_badge({ grade: scoreToGrade(summary.avgHealthScore) })}
          />
          <StatCard
            label={m.insights_page_scored_sessions()}
            value={formatCount(summary.scoredSessions)}
            sub={m.insights_page_unscored_count({ count: formatCount(summary.unscoredSessions) })}
          />
          <StatCard
            label={m.insights_page_low_quality()}
            value={formatCount(summary.lowQualitySessions)}
            sub={m.insights_page_df_graded()}
          />
          <StatCard
            label={m.insights_page_prompt_signals()}
            value={formatCount(summary.computedQualitySessions)}
            sub={m.insights_page_sessions_computed()}
          />
        </div>

        <Card
          level="default"
          padding="none"
          class="distribution-row"
          ariaLabel={m.insights_page_score_distribution()}
        >
          {#each summary.scoreDistribution as bucket}
            <div class="grade-bar">
              <span>{bucket.grade}</span>
              <strong>{formatCount(bucket.count)}</strong>
              <div class="bar-track">
                <div
                  class="bar-fill"
                  style:width={`${(bucket.count / maxGradeCount) * 100}%`}
                ></div>
              </div>
            </div>
          {/each}
        </Card>

        <div class="pattern-grid">
          {#each patterns as pattern}
            <QualityPatternCard
              {pattern}
              calibration={signals?.calibration}
              selectedSignalId={evidence.selectedSignalId}
              onselectsignal={(signal) => void evidence.open(signal)}
            />
          {/each}
        </div>

        {#if evidence.selectedSignalId}
          <QualityEvidencePanel {evidence} label={selectedSignalLabel()} />
        {/if}
      {/if}
    </section>

  </main>
</div>

<style>
  .quality-page {
    flex: 1;
    display: flex;
    flex-direction: column;
    min-height: 0;
    background: var(--bg-primary);
  }

  .toolbar {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 12px;
    padding: 8px 16px;
    background: var(--bg-surface);
    border-bottom: 1px solid var(--border-muted);
    flex-shrink: 0;
    min-height: 45px;
  }

  .filter-group {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 8px;
    flex: 1 1 auto;
    min-width: 0;
  }

  .content {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    padding: 18px;
    display: flex;
    flex-direction: column;
    gap: var(--space-6);
    position: relative;
    transition: opacity 0.12s;
  }

  .content.querying {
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

  .toolbar :global(.kit-refresh-control) {
    margin-left: auto;
  }

  .section-block {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .section-heading {
    display: flex;
    align-items: flex-end;
    justify-content: space-between;
    gap: 16px;
  }

  .section-heading.compact {
    align-items: center;
  }

  .section-heading p.quality-help {
    max-width: 58ch;
    margin: 0;
    display: flex;
    flex-wrap: wrap;
    justify-content: flex-end;
    gap: 4px;
    text-align: right;
    line-height: 1.35;
  }

  .quality-help-link {
    color: var(--accent-blue);
  }

  .quality-help-link:hover {
    color: color-mix(in srgb, var(--accent-blue) 70%, var(--text-primary));
    text-underline-offset: 2px;
  }

  /* Same size and weight as the analytics section titles on the other
     analytics pages (Session health): a clear step above the 14px
     semibold pattern card titles and 13px body. */
  .section-heading h2 {
    margin-top: 2px;
    font-size: 16px;
    font-weight: 700;
    line-height: 1.3;
    color: var(--text-primary);
  }

  .section-heading p {
    color: var(--text-muted);
    font-size: 12px;
    line-height: 1.4;
    text-align: right;
  }

  .eyebrow {
    display: flex;
    align-items: center;
    gap: 8px;
    color: var(--text-muted);
    font-size: 11px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.04em;
  }

  /* Badges fit their text, even inside column layouts that stretch. */
  .badge {
    display: inline-flex;
    align-self: flex-start;
    justify-self: start;
    width: fit-content;
    align-items: center;
    height: 18px;
    padding: 0 6px;
    border-radius: 3px;
    border: 1px solid var(--border-muted);
    font-size: 11px;
    font-weight: 700;
    letter-spacing: 0.03em;
    text-transform: uppercase;
  }

  .badge.rule {
    color: var(--accent-blue);
    background: color-mix(
      in srgb,
      var(--accent-blue) 9%,
      var(--bg-surface)
    );
    border-color: color-mix(
      in srgb,
      var(--accent-blue) 22%,
      var(--border-muted)
    );
  }

  .summary-grid {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    gap: var(--space-5);
  }

  /* Quality has only four headline figures, so they lead the section at
     24px instead of the denser analytics rows' 18-20px. */
  .summary-grid :global(.kit-card.stat-card .card-value) {
    font-size: 24px;
    line-height: 30px;
  }

  /* The grid owns the column count; a card's 120px minimum would make
     tracks overlap when zoom narrows the page above the 900px query. */
  .summary-grid :global(.kit-card.stat-card) {
    min-width: 0;
    padding-block: 8px;
  }

  /* With only four cards and two of them able to show the same compact
     value, the label names the card: a full step larger and in primary
     ink, with the sublabel kept below it. */
  .summary-grid :global(.kit-card.stat-card .card-label) {
    font-size: 12.5px;
    line-height: 17px;
    color: var(--text-primary);
  }

  .summary-grid :global(.kit-card.stat-card .card-sub) {
    font-size: 11.5px;
    line-height: 15px;
  }

  .content :global(.distribution-row) {
    display: grid;
    grid-template-columns: repeat(5, minmax(0, 1fr));
    gap: 8px;
    padding: 10px;
  }

  .content :global(.distribution-row > .kit-card__body) {
    display: contents;
  }

  .grade-bar {
    display: grid;
    grid-template-columns: 12px minmax(36px, auto) 1fr;
    gap: 8px;
    align-items: center;
    color: var(--text-secondary);
    font-size: 12px;
  }

  .grade-bar strong {
    text-align: left;
    color: var(--text-primary);
    font-variant-numeric: tabular-nums;
  }

  .bar-track {
    height: 8px;
    border-radius: 4px;
    background: var(--bg-inset);
    overflow: hidden;
  }

  .bar-fill {
    height: 100%;
    min-width: 2px;
    background: var(--accent-blue);
  }

  .pattern-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 12px;
  }

  .pattern-grid :global(.pattern-card) {
    min-height: 310px;
    padding: 14px;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .pattern-grid :global(.pattern-card > .kit-card__body) {
    display: contents;
  }

  /* QualityPatternCard's severity chip takes its color from the card's
     severity class. The pill's text mixes its tone toward the primary ink,
     as kit-ui's tone chips do, so the 11px label clears 4.5:1 on its tinted
     fill in both themes; the dot keeps the same ink. */
  .pattern-grid :global(.severity-critical .severity),
  .pattern-grid :global(.severity-warning .severity),
  .pattern-grid :global(.severity-watch .severity),
  .pattern-grid :global(.severity-clear .severity) {
    color: color-mix(in srgb, var(--severity-tone) 65%, var(--text-primary));
    background: color-mix(
      in srgb,
      var(--severity-tone) var(--severity-fill),
      transparent
    );
  }

  .pattern-grid :global(.severity-critical .severity) {
    --severity-tone: var(--accent-red);
    --severity-fill: 9%;
  }

  .pattern-grid :global(.severity-warning .severity),
  .pattern-grid :global(.severity-watch .severity) {
    --severity-tone: var(--accent-amber);
    --severity-fill: 11%;
  }

  .pattern-grid :global(.severity-clear .severity) {
    --severity-tone: var(--accent-green);
    --severity-fill: 10%;
  }

  .pattern-grid :global(.severity-unavailable .severity) {
    color: var(--text-muted);
    background: var(--bg-inset);
  }

  .content :global(.evidence-panel) {
    display: grid;
    gap: var(--space-5);
    padding: 12px;
  }

  .content :global(.evidence-panel > .kit-card__body) {
    display: contents;
  }

  .recommendation-list {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: var(--space-5);
  }

  .recommendation-list :global(.recommendation) {
    padding: 12px;
    display: grid;
    gap: var(--space-3);
  }

  .recommendation-list :global(.recommendation > .kit-card__body) {
    display: contents;
  }

  .recommendation-content {
    display: grid;
    gap: var(--space-3);
    min-width: 0;
  }

  .friction-link-content {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
    padding: var(--space-5);
  }

  .friction-link-content p {
    margin: 0;
    color: var(--text-secondary);
  }

  .friction-link {
    color: var(--accent-blue);
    align-self: flex-start;
  }

  .recommendation-list :global(.recommendation strong) {
    color: var(--text-primary);
    font-size: 13px;
    font-weight: var(--font-weight-medium, 500);
  }

  .recommendation-list :global(.recommendation p) {
    color: var(--text-muted);
    font-size: 12px;
    font-weight: 400;
    line-height: 1.45;
  }

  .content :global(.state-panel) {
    padding: 18px;
    display: grid;
    gap: 6px;
    color: var(--text-secondary);
  }

  .content :global(.state-panel > .kit-card__body) {
    display: contents;
  }

  .content :global(.state-panel strong) {
    color: var(--text-primary);
  }

  .content :global(.compact-state) {
    padding: 14px;
  }

  .skeleton-card,
  .pattern-grid :global(.skeleton-pattern) {
    background: linear-gradient(
      90deg,
      var(--bg-surface) 0%,
      var(--bg-surface-hover) 50%,
      var(--bg-surface) 100%
    );
    background-size: 200% 100%;
    animation: shimmer 1.4s ease-in-out infinite;
  }

  /* Matches the loaded summary card so the page does not shift. */
  .skeleton-card {
    border-radius: var(--radius-md);
    border: 1px solid var(--border-muted);
    height: 84px;
  }

  .pattern-grid :global(.skeleton-pattern) {
    height: 310px;
  }

  @keyframes shimmer {
    0% {
      background-position: 200% 0;
    }
    100% {
      background-position: -200% 0;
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

  @media (max-width: 900px) {
    .toolbar,
    .section-heading {
      align-items: stretch;
      flex-direction: column;
    }

    .toolbar :global(.kit-refresh-control) {
      margin-left: 0;
    }

    .filter-group {
      flex: 0 1 auto;
      min-width: 0;
      width: 100%;
    }

    .section-heading p {
      text-align: left;
    }

    .section-heading p.quality-help {
      justify-content: flex-start;
      text-align: left;
    }

    .summary-grid,
    .pattern-grid,
    .recommendation-list {
      grid-template-columns: 1fr;
    }

    .content :global(.distribution-row) {
      grid-template-columns: 1fr;
    }
  }
</style>
