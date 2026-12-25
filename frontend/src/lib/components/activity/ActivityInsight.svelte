<script lang="ts">
  import { errorTelemetry } from "../../utils/error-telemetry.js";
  import { EmptyState, Spinner, Typeahead, type TypeaheadOption } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { InsightsService, type DbInsight } from "../../api/generated/index";
  import {
    isAbortError,
  } from "../../api/runtime.js";
  import {
    generateInsight,
    type GenerateInsightHandle,
  } from "../../api/client.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { insights } from "../../stores/insights.svelte.js";
  import { router } from "../../stores/router.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { loadAssetImages, renderMarkdown } from "../../utils/markdown.js";
  import { highlightCodeFences } from "../../utils/highlight-fences.js";
  import type { AgentName } from "../../api/types.js";
  import { AGENT_NAMES } from "../../api/types/insights.js";
  import { agentLabel } from "../../utils/agents.js";
  import { LightbulbIcon, PlusIcon } from "../../icons.js";
  import { LatestRead } from "../../utils/latest-read.js";

  let {
    dateFrom,
    dateTo,
    timezone = "",
  }: { dateFrom: string; dateTo: string; timezone?: string } = $props();

  let insight: DbInsight | null = $state(null);
  let loading = $state(false);
  let generating = $state(false);
  let phase = $state("");
  let error: string | null = $state(null);

  // Guards stale fetch responses when the range changes mid-flight.
  let fetchVersion = 0;
  // Bumped on every generation start and on abort, so a generation that
  // settles after the range changed (or after a newer one started) is
  // ignored instead of clobbering the current handle or panel state.
  let genVersion = 0;
  // The in-flight generation, so we can abort it on range change/unmount.
  let handle: GenerateInsightHandle | null = null;
  const insightListRead = new LatestRead();

  /**
   * Open Generated insights prefilled for this panel's range.
   * Modified or middle clicks fall through to the browser so the href opens in
   * a new tab/window; a plain left click is intercepted for SPA navigation.
   */
  function openGeneratedInsights(e: MouseEvent) {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
      return;
    }
    e.preventDefault();
    insights.setType("daily_activity");
    insights.setDateFrom(dateFrom);
    insights.setDateTo(dateTo);
    insights.setProject("");
    router.navigate("recall", { tab: "generated" });
  }

  const insightGenerationAvailable = $derived(
    sync.serverVersion?.insight_generation_available ??
      (sync.serverVersion?.read_only !== true),
  );
  const generationUnavailable = $derived(
    sync.serverVersion === null || !insightGenerationAvailable,
  );
  const unavailableTitle = $derived(
    sync.serverVersion !== null && !insightGenerationAvailable
      ? m.insights_page_generate_disabled()
      : sync.serverVersion === null
        ? m.activity_insight_waiting_server()
        : m.activity_insight_generate_insight(),
  );
  const agentOptions: TypeaheadOption[] = AGENT_NAMES.map((name) => ({
    name,
    label: agentLabel(name),
    displayLabel: agentLabel(name),
  }));

  function abortGeneration() {
    handle?.abort();
    handle = null;
    // Invalidate the aborted generation so its late settle is a no-op.
    genVersion++;
  }

  $effect(() => {
    // Read both bounds synchronously so the effect re-runs when either
    // changes, and capture them so the closures below stay stable.
    const from = dateFrom;
    const to = dateTo;
    const v = ++fetchVersion;
    const signal = insightListRead.begin();
    abortGeneration();
    error = null;
    generating = false;
    loading = true;

    InsightsService.getApiV1Insights({
        type: "daily_activity",
        date_from: from,
        date_to: to,
      }, { signal })
      .then((res) => {
        if (v !== fetchVersion || !insightListRead.isCurrent(signal)) return;
        // The list endpoint treats date_from/date_to as range BOUNDS, so a
        // multi-day range also returns narrower insights nested inside it
        // (e.g. a single day) and project-scoped ones. This panel shows the
        // global insight for the exact range, so match both bounds and drop
        // project-scoped rows before taking the newest.
        const list = res.insights.filter(
          (i) => !i.project && i.date_from === from && i.date_to === to,
        );
        insight = list[0] ?? null;
        loading = false;
      })
      .catch((e) => {
        if (isAbortError(e) || !insightListRead.isCurrent(signal)) return;
        if (v !== fetchVersion) return;
        insight = null;
        loading = false;
      })
      .finally(() => insightListRead.finish(signal));

    return () => {
      insightListRead.cancel();
      abortGeneration();
    };
  });

  // The agent choice is shared with the Generated insights panel via the
  // insights store, so picking one here and there stays in sync.
  function onAgentChange(value: string) {
    insights.setAgent(value as AgentName);
  }

  function handleGenerate() {
    if (generationUnavailable || generating) return;
    generating = true;
    phase = "starting";
    error = null;

    const v = ++genVersion;
    const current = generateInsight(
      {
        type: "daily_activity",
        date_from: dateFrom,
        date_to: dateTo,
        timezone,
        agent: insights.requestAgent,
      },
      (p) => {
        if (v !== genVersion) return;
        phase = p;
      },
    );
    handle = current;

    current.done
      .then((result) => {
        if (v !== genVersion) return;
        handle = null;
        insight = result;
        generating = false;
      })
      .catch((e) => {
        if (v !== genVersion) return;
        handle = null;
        if (e instanceof DOMException && e.name === "AbortError") {
          return;
        }
        error = e instanceof Error ? e.message : m.activity_insight_generation_failed();
        generating = false;
      });
  }
</script>

<section class="activity-insight">
  <header class="panel-header">
    <span class="panel-title">
      <LightbulbIcon size="13" strokeWidth="1.8" aria-hidden="true" />
      <span>{m.activity_insight_title()}</span>
      {#if !loading && insight?.model}
        <span class="insight-model">{insight.model}</span>
      {/if}
    </span>
    <a
      class="insights-link"
      href={router.buildHref("recall", { tab: "generated" })}
      onclick={openGeneratedInsights}
    >
      {m.activity_insight_open_generated()}
    </a>
  </header>

  {#snippet agentPicker()}
    <div class="agent-typeahead">
      <Typeahead
        options={agentOptions}
        value={insights.agent}
        disabled={generationUnavailable}
        title={m.activity_insight_agent_cli_title()}
        fallbackLabel={insights.agent}
        placeholder={m.activity_insight_insight_agent()}
        emptyLabel={m.activity_insight_no_matching_agents()}
        onselect={onAgentChange}
      />
    </div>
  {/snippet}

  {#if loading}
    <div class="state muted">{m.activity_insight_loading()}</div>
  {:else if generating}
    <div class="state generating">
      <span aria-hidden="true"><Spinner size={12} /></span>
      <span>{m.activity_insight_generating_phase({ phase })}</span>
    </div>
  {:else if error}
    <div class="state error" {@attach errorTelemetry("insight")}>
      <span>{error}</span>
      <div class="gen-row">
        {@render agentPicker()}
        <button
          class="generate-btn"
          onclick={handleGenerate}
          disabled={generationUnavailable}
          title={unavailableTitle}
        >
          {m.activity_insight_retry()}
        </button>
      </div>
    </div>
  {:else if insight}
    <article
      class="markdown-body"
      use:highlightCodeFences={{ content: insight.content }}
      use:loadAssetImages={insight.content}
    >
      {@html renderMarkdown(insight.content, {
        renderUnknownXmlBlocksAsPreformatted: ui.renderUnknownXmlBlocksAsPreformatted,
      })}
    </article>
  {:else}
    <EmptyState title={m.activity_insight_empty_text()}>
      {@render agentPicker()}
      <button
        class="generate-btn"
        onclick={handleGenerate}
        disabled={generationUnavailable}
        title={unavailableTitle}
      >
        <PlusIcon size="12" strokeWidth="2.2" aria-hidden="true" />
        {m.activity_insight_generate()}
      </button>
    </EmptyState>
  {/if}
</section>

<style>
  .activity-insight {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .panel-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  .panel-title {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 11px;
    font-weight: 600;
    color: var(--text-muted);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }

  .insight-model {
    font-family: var(--font-mono);
    font-size: 11px;
    font-weight: 400;
    opacity: 0.7;
    text-transform: none;
    letter-spacing: 0;
  }

  .insights-link {
    font-size: 11px;
    font-weight: 600;
    color: var(--accent-blue);
    text-decoration: none;
    letter-spacing: 0.01em;
  }

  .insights-link:hover {
    text-decoration: underline;
  }

  .state {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    font-size: 12px;
    color: var(--text-muted);
  }

  .state.error {
    flex-direction: column;
    align-items: flex-start;
    color: var(--accent-red);
  }
  .state.error > span {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .gen-row {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .agent-typeahead {
    --typeahead-min-width: 96px;
    --typeahead-max-width: 112px;
    --typeahead-control-height: 28px;
    --typeahead-control-padding: 0 6px;
  }

  .generate-btn {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    height: 28px;
    padding: 0 12px;
    border-radius: var(--radius-sm);
    font-size: 11px;
    font-weight: 600;
    background: var(--accent-blue);
    color: var(--accent-blue-foreground);
    letter-spacing: 0.01em;
    transition: opacity 0.12s, transform 0.1s, box-shadow 0.12s;
    box-shadow: 0 1px 2px color-mix(in srgb, var(--accent-blue) 20%, transparent);
  }

  .generate-btn:hover:not(:disabled) {
    opacity: 0.92;
    box-shadow: 0 2px 6px color-mix(in srgb, var(--accent-blue) 30%, transparent);
  }

  .generate-btn:active:not(:disabled) {
    transform: var(--press-transform);
    box-shadow: none;
  }

  .generate-btn:disabled {
    opacity: var(--opacity-disabled);
    box-shadow: none;
    cursor: default;
  }

  /* ── Markdown Content ── */
  .markdown-body {
    font-size: 14px;
    line-height: 1.7;
    color: var(--text-primary);
    max-width: 720px;
  }

  .markdown-body :global(h1) {
    font-size: 20px;
    font-weight: 700;
    margin: 0 0 14px;
    padding-bottom: 8px;
    border-bottom: 1px solid var(--border-muted);
    letter-spacing: -0.02em;
  }

  .markdown-body :global(h2) {
    font-size: 16px;
    font-weight: 600;
    margin: 28px 0 10px;
    letter-spacing: -0.015em;
  }

  .markdown-body :global(h3) {
    font-size: 14px;
    font-weight: 600;
    margin: 20px 0 6px;
    letter-spacing: -0.01em;
  }

  .markdown-body :global(p) {
    margin: 0 0 10px;
  }

  .markdown-body :global(ul),
  .markdown-body :global(ol) {
    margin: 0 0 10px;
    padding-left: 20px;
  }

  .markdown-body :global(li) {
    margin: 3px 0;
  }

  .markdown-body :global(li + li) {
    margin-top: 4px;
  }

  .markdown-body :global(code) {
    font-family: var(--font-mono);
    font-size: 12px;
    padding: 2px 5px;
    background: var(--bg-inset);
    border-radius: var(--radius-sm);
  }

  .markdown-body :global(pre:not(.unknown-xml-block)) {
    background: var(--bg-inset);
    padding: 10px 14px;
    border-radius: var(--radius-md);
    overflow-x: auto;
    margin: 0 0 10px;
    border: 1px solid var(--border-muted);
  }

  .markdown-body :global(pre code) {
    padding: 0;
    background: transparent;
    border: none;
  }

  .markdown-body :global(blockquote) {
    margin: 0 0 10px;
    padding: 6px 14px;
    border-left: 3px solid var(--accent-blue);
    color: var(--text-secondary);
    background: color-mix(
      in srgb,
      var(--accent-blue) 4%,
      transparent
    );
    border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  }

  .markdown-body :global(strong) {
    font-weight: 600;
    color: var(--text-primary);
  }

  .markdown-body :global(a) {
    color: var(--accent-blue);
    text-decoration: none;
  }

  .markdown-body :global(a:hover) {
    text-decoration: underline;
  }

  .markdown-body :global(hr) {
    border: none;
    border-top: 1px solid var(--border-muted);
    margin: 20px 0;
  }

  .markdown-body :global(table) {
    width: 100%;
    border-collapse: collapse;
    margin: 0 0 10px;
    font-size: 12px;
  }

  .markdown-body :global(th),
  .markdown-body :global(td) {
    padding: 6px 10px;
    border: 1px solid var(--border-muted);
    text-align: left;
  }

  .markdown-body :global(th) {
    background: var(--bg-inset);
    font-weight: 600;
  }
</style>
