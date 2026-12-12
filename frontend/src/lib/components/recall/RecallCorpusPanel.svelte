<script lang="ts">
  import { untrack } from "svelte";
  import { formatCount } from "../../utils/format.js";
  import {
    Button,
    Card,
    EmptyState,
    Modal,
    PageHeader,
    SearchInput,
    SegmentedControl,
    Table,
    TableHeaderCell,
    Typeahead,
    type SegmentedControlOption,
    type TypeaheadOption,
  } from "@kenn-io/kit-ui";
  import { RecallService } from "../../api/generated/index.js";
  import type {
    RecallEntry,
    RecallEvidence,
    RecallExtractGeneration,
    RecallExtractProgress,
    RecallExtractProgressState,
    RecallExtractionStatus,
    RecallReviewAction,
  } from "../../api/types/recall.js";
  import { ApiError, isAbortError, responseTimingOf, type ResponseTiming } from "../../api/runtime.js";
  import { formatDateTime, m } from "../../i18n/index.js";
  import { ChevronDownIcon, ChevronRightIcon, SearchIcon } from "../../icons.js";
  import { router } from "../../stores/router.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { LatestRead } from "../../utils/latest-read.js";
  import RefreshControl from "../shared/RefreshControl.svelte";
  import LoadError from "../shared/LoadError.svelte";
  import LoadingState from "../shared/LoadingState.svelte";
  import { failureMessage } from "../../utils/failure.js";
  import { LiveQuery } from "../../utils/liveQuery.svelte.js";
  import { queryStepFrom, type QueryStep } from "../../utils/refresh.js";

  const ENTRY_TYPES = [
    "fact",
    "decision",
    "procedure",
    "debugging_method",
    "warning",
    "preference",
    "open_question",
  ];
  const REVIEW_STATES = [
    "human_reviewed",
    "human_rejected",
    "unreviewed_auto",
    "calibrated_auto",
    "eval_raw",
  ];

  type GenerationAction = {
    kind: "activate" | "retire";
    generation: RecallExtractGeneration;
  };

  const ENTRIES_PAGE = 200;
  let entries = $state<RecallEntry[]>([]);
  let nextCursor = $state("");
  let resultCap = $state(0);
  let status = $state<RecallExtractionStatus | null>(null);
  let entriesLoading = $state(true);
  let entriesError: string | null = $state(null);
  let statusLoading = $state(true);
  let statusError: string | null = $state(null);
  let entriesUpdatedAt = $state<number | null>(null);
  let statusUpdatedAt = $state<number | null>(null);
  // Wall-clock ms of the most recent query, request start to data applied:
  // an entries load on its own, or the entries and status pair on refresh.
  let queryDurationMs = $state<number | null>(null);
  let querySteps = $state<QueryStep[]>([]);
  // The query running now, drawn live by the refresh control.
  const liveQuery = new LiveQuery();
  // What one loader measured when it applied its response. Each loader
  // returns its own record, or null when it failed or a newer load
  // superseded it, so a refresh can only publish the requests it made.
  // `seq` is the loader's start counter at the time, so a refresh can also
  // tell when a later load has overtaken one of its requests.
  interface LoadTiming {
    seq: number;
    startedAt: number;
    appliedAt: number;
    timing: ResponseTiming | undefined;
  }
  let entriesLoadSeq = 0;
  let statusLoadSeq = 0;
  let progress = $state<RecallExtractProgress[]>([]);
  let progressExpanded = $state(false);
  let progressState = $state<"" | RecallExtractProgressState>("");
  let progressNextCursor = $state("");
  let progressLoading = $state(false);
  let progressError: string | null = $state(null);
  let generationAction = $state<GenerationAction | null>(null);
  let generationActionLoading = $state(false);
  let generationActionError = $state("");
  let reviewingEntryIds = $state<string[]>([]);
  let reviewErrors = $state<Record<string, string>>({});
  let archiveEntry = $state<RecallEntry | null>(null);
  let search = $state("");
  let query = $state("");
  let project = $state("");
  let entryType = $state("");
  let generation = $state("");
  let reviewState = $state("");
  let expandedEntryIds = $state<string[]>([]);
  let searchTimer: ReturnType<typeof setTimeout> | undefined;
  const entriesRead = new LatestRead();
  const statusRead = new LatestRead();
  const progressRead = new LatestRead();
  const lastUpdatedAt = $derived(
    entriesUpdatedAt !== null && statusUpdatedAt !== null
      ? Math.min(entriesUpdatedAt, statusUpdatedAt)
      : null,
  );

  const projectOptions = $derived.by((): TypeaheadOption[] => [
    {
      name: "",
      label: m.shared_all_projects(),
      displayLabel: m.shared_all_projects(),
    },
    ...sessions.projects
      .filter((item) => item.name !== "")
      .map((item) => ({
        name: item.name,
        label: item.name,
        displayLabel: item.name,
        count: item.session_count,
      })),
  ]);
  const typeOptions = $derived.by((): TypeaheadOption[] => [
    {
      name: "",
      label: m.recall_page_all_types(),
      displayLabel: m.recall_page_all_types(),
    },
    ...ENTRY_TYPES.map((name) => ({
      name,
      label: name,
      displayLabel: name,
    })),
  ]);
  const generationOptions = $derived.by((): TypeaheadOption[] => [
    {
      name: "",
      label: m.recall_page_all_generations(),
      displayLabel: m.recall_page_all_generations(),
    },
    ...(status?.source_runs ?? [])
      .map((sourceRun) => ({
        name: sourceRun,
        label: sourceRun,
        displayLabel: sourceRun,
      })),
  ]);
  const reviewOptions = $derived.by((): TypeaheadOption[] => [
    {
      name: "",
      label: m.recall_page_all_review_states(),
      displayLabel: m.recall_page_all_review_states(),
    },
    ...REVIEW_STATES.map((name) => ({
      name,
      label: reviewStateLabel(name),
      displayLabel: reviewStateLabel(name),
    })),
  ]);
  const progressStateOptions = $derived<SegmentedControlOption[]>([
    { value: "", label: m.recall_page_progress_all() },
    {
      value: "pending",
      label: m.recall_page_progress_pending(),
    },
    {
      value: "partial",
      label: m.recall_page_progress_partial(),
    },
    {
      value: "failed",
      label: m.recall_page_progress_failed(),
      tone: "danger",
    },
  ]);

  // An entries load on its own (a filter change or the next page) reports
  // itself as the latest query. refreshRecall passes publishTiming=false and
  // reports the entries and status pair together once both have applied.
  async function loadEntries(cursor = "", publishTiming = true): Promise<LoadTiming | null> {
    const seq = ++entriesLoadSeq;
    const startedAt = performance.now();
    const signal = entriesRead.begin();
    const appending = cursor !== "";
    entriesLoading = true;
    entriesError = null;
    const live = publishTiming ? liveQuery.begin(startedAt) : null;
    const liveStep = live === null ? 0 : liveQuery.start("entries", startedAt);
    let load: LoadTiming | null = null;
    try {
      const page = await RecallService.getApiV1RecallEntries({
        limit: ENTRIES_PAGE,
        q: query || undefined,
        project: project || undefined,
        type: entryType || undefined,
        source_run_id: generation || undefined,
        status: reviewState === "human_rejected" ? "archived" : undefined,
        review_state: reviewState || undefined,
        cursor: cursor || undefined,
      }, { signal });
      if (!entriesRead.isCurrent(signal)) return null;
      entries = appending
        ? [...entries, ...page.entries]
        : page.entries;
      nextCursor = page.next_cursor ?? "";
      resultCap = page.result_cap ?? 0;
      entriesUpdatedAt = Date.now();
      load = { seq, startedAt, appliedAt: performance.now(), timing: responseTimingOf(page) };
      if (publishTiming) {
        queryDurationMs = load.appliedAt - startedAt;
        querySteps = [stepOf("entries", load, startedAt)];
      }
      return load;
    } catch (error) {
      if (isAbortError(error) || !entriesRead.isCurrent(signal)) return null;
      if (appending && error instanceof ApiError && error.status === 409) {
        // Awaited so this call's cleanup runs after the retry has
        // reported its own step to the live query.
        return await loadEntries("", publishTiming);
      }
      // A failed next page keeps the rows already shown; Retry asks for
      // that page again.
      if (!appending) {
        entries = [];
        nextCursor = "";
        resultCap = 0;
      }
      entriesError = failureMessage(error);
      return null;
    } finally {
      if (live !== null) {
        settleLive(liveStep, "entries", load, startedAt);
        liveQuery.end(live);
      }
      if (entriesRead.finish(signal)) entriesLoading = false;
    }
  }

  async function loadStatus(): Promise<LoadTiming | null> {
    const seq = ++statusLoadSeq;
    const startedAt = performance.now();
    const signal = statusRead.begin();
    statusLoading = true;
    statusError = null;
    try {
      const next = await RecallService.getApiV1RecallExtractionStatus({ signal });
      if (!statusRead.isCurrent(signal)) return null;
      status = next;
      statusUpdatedAt = Date.now();
      return { seq, startedAt, appliedAt: performance.now(), timing: responseTimingOf(next) };
    } catch (error) {
      if (isAbortError(error) || !statusRead.isCurrent(signal)) return null;
      status = null;
      statusError = failureMessage(error);
      return null;
    } finally {
      if (statusRead.finish(signal)) statusLoading = false;
    }
  }

  // Extraction passes run in the background, so the counts and the first
  // page of entries follow them while the page is open and visible. A
  // failed check keeps what is shown; Refresh reports errors.
  const STATUS_POLL_MS = 15_000;

  async function pollStatus() {
    if (document.hidden || statusRead.pending) return;
    const signal = statusRead.begin();
    try {
      const next = await RecallService.getApiV1RecallExtractionStatus({ signal });
      if (!statusRead.isCurrent(signal)) return;
      // A list load in flight predates this count; keep the old count so the
      // next poll still sees the change and refetches.
      if (entriesLoading) return;
      // Activation swaps the shown corpus without changing the entry count.
      const activeOf = (s: typeof next | null) =>
        s?.generations?.find((item) => item.state === "active")?.fingerprint;
      const entriesChanged =
        next.stats?.entries !== status?.stats?.entries ||
        activeOf(next) !== activeOf(status);
      status = next;
      statusUpdatedAt = Date.now();
      // Leave a list the user paged past its first page alone. A failed first
      // page reloads too, so it recovers once the connection does.
      const firstPageFailed = entriesError !== null && entries.length === 0;
      if ((entriesChanged || firstPageFailed) && entries.length <= ENTRIES_PAGE) {
        void loadEntries();
      }
      // Same rule for progress rows, so a page the user loaded stays.
      if (progressExpanded && !progressLoading && progress.length <= PROGRESS_PAGE) {
        void loadProgress();
      }
    } catch {
      // Refresh shows the reason.
    } finally {
      statusRead.finish(signal);
    }
  }

  const PROGRESS_PAGE = 50;

  async function loadProgress(cursor = "") {
    const signal = progressRead.begin();
    const appending = cursor !== "";
    progressLoading = true;
    progressError = null;
    try {
      const page = await RecallService.getApiV1RecallExtractionProgress({
        limit: PROGRESS_PAGE,
        generation: status?.fingerprint || undefined,
        state: progressState || undefined,
        cursor: cursor || undefined,
      }, { signal });
      if (!progressRead.isCurrent(signal)) return;
      progress = appending
        ? [...progress, ...page.progress]
        : page.progress;
      progressNextCursor = page.next_cursor ?? "";
    } catch (error) {
      if (isAbortError(error) || !progressRead.isCurrent(signal)) return;
      if (!appending) {
        progress = [];
        progressNextCursor = "";
      }
      progressError = failureMessage(error);
    } finally {
      if (progressRead.finish(signal)) progressLoading = false;
    }
  }

  function scheduleSearch() {
    clearTimeout(searchTimer);
    searchTimer = setTimeout(() => {
      query = search.trim();
    }, 250);
  }

  function stepOf(name: string, load: LoadTiming, originMs: number): QueryStep {
    return queryStepFrom(name, load.timing, load.startedAt, load.appliedAt, originMs);
  }

  function settleLive(liveStep: number, name: string, load: LoadTiming | null, originMs: number) {
    if (load === null) liveQuery.abandon(liveStep);
    else liveQuery.settle(liveStep, stepOf(name, load, originMs));
  }

  async function refreshRecall() {
    const startedAt = performance.now();
    const live = liveQuery.begin(startedAt);
    const entriesStep = liveQuery.start("entries", startedAt);
    const statusStep = liveQuery.start("status", startedAt);
    const [entriesLoad, statusLoad] = await Promise.all([
      loadEntries("", false).then((load) => {
        settleLive(entriesStep, "entries", load, startedAt);
        return load;
      }),
      loadStatus().then((load) => {
        settleLive(statusStep, "status", load, startedAt);
        return load;
      }),
    ]);
    liveQuery.end(live);
    // Only a refresh whose own two requests both applied, and were not
    // overtaken by a later load while the other was still in flight, counts
    // as a completed query. Otherwise the previous duration and timeline
    // stay, which after a filter change is that load's own timeline.
    if (
      entriesLoad !== null &&
      statusLoad !== null &&
      entriesLoad.seq === entriesLoadSeq &&
      statusLoad.seq === statusLoadSeq
    ) {
      queryDurationMs = performance.now() - startedAt;
      querySteps = [stepOf("entries", entriesLoad, startedAt), stepOf("status", statusLoad, startedAt)];
    }
    if (progressExpanded) await loadProgress();
  }

  function toggleProgress() {
    progressExpanded = !progressExpanded;
    if (!progressExpanded) {
      progressRead.cancel();
      progressLoading = false;
    }
  }

  function requestGenerationAction(
    kind: GenerationAction["kind"],
    generation: RecallExtractGeneration,
  ) {
    generationActionError = "";
    generationAction = { kind, generation };
  }

  function closeGenerationAction() {
    if (generationActionLoading) return;
    generationAction = null;
    generationActionError = "";
  }

  async function confirmGenerationAction() {
    const action = generationAction;
    if (!action || generationActionLoading) return;
    generationActionLoading = true;
    generationActionError = "";
    try {
      if (action.kind === "activate") {
        await RecallService.postApiV1RecallExtractionActivate();
      } else {
        await RecallService.postApiV1RecallExtractionGenerationsByFingerprintRetire({ fingerprint: action.generation.fingerprint });
      }
      await refreshRecall();
      generationAction = null;
    } catch (error) {
      const detail = error instanceof Error ? error.message : String(error);
      generationActionError = m.recall_page_generation_action_error({
        error: detail,
      });
    } finally {
      generationActionLoading = false;
    }
  }

  function progressStateLabel(state: RecallExtractProgressState): string {
    switch (state) {
      case "pending":
        return m.recall_page_progress_pending();
      case "partial":
        return m.recall_page_progress_partial();
      case "failed":
        return m.recall_page_progress_failed();
    }
  }

  function reviewStateLabel(state: string): string {
    switch (state) {
      case "human_reviewed":
        return m.recall_page_review_state_human_reviewed();
      case "human_rejected":
        return m.recall_page_review_state_human_rejected();
      case "unreviewed_auto":
        return m.recall_page_review_state_unreviewed_auto();
      case "calibrated_auto":
        return m.recall_page_review_state_calibrated_auto();
      case "eval_raw":
        return m.recall_page_review_state_eval_raw();
      default:
        return state;
    }
  }

  function isReviewable(entry: RecallEntry): boolean {
    return entry.status === "accepted" &&
      entry.review_state === "unreviewed_auto";
  }

  function keepAfterReview(entry: RecallEntry): boolean {
    return entry.status === "accepted" &&
      (!reviewState || entry.review_state === reviewState);
  }

  async function submitReview(
    entry: RecallEntry,
    action: RecallReviewAction,
  ) {
    if (reviewingEntryIds.includes(entry.id)) return;
    reviewingEntryIds = [...reviewingEntryIds, entry.id];
    reviewErrors = { ...reviewErrors, [entry.id]: "" };
    try {
      const updated = await RecallService.postApiV1RecallEntriesByIdReview({ id: entry.id }, { action });
      const keep = keepAfterReview(updated);
      entries = keep
        ? entries.map((item) => item.id === updated.id ? updated : item)
        : entries.filter((item) => item.id !== updated.id);
      if (!keep) {
        expandedEntryIds = expandedEntryIds.filter((id) => id !== updated.id);
      }
      archiveEntry = null;
    } catch (error) {
      const detail = error instanceof Error ? error.message : String(error);
      reviewErrors = {
        ...reviewErrors,
        [entry.id]: m.recall_page_review_error({ error: detail }),
      };
    } finally {
      reviewingEntryIds = reviewingEntryIds.filter((id) => id !== entry.id);
    }
  }

  function closeArchiveReview() {
    if (archiveEntry && reviewingEntryIds.includes(archiveEntry.id)) return;
    archiveEntry = null;
  }

  function progressTimestamp(value: string): string {
    return formatDateTime(value, {
      dateStyle: "medium",
      timeStyle: "short",
    });
  }

  function evidenceLabel(evidence: RecallEvidence): string {
    return m.session_recall_evidence_range({
      start: evidence.message_start_ordinal,
      end: evidence.message_end_ordinal,
    });
  }

  function jumpToEvidence(evidence: RecallEvidence) {
    ui.scrollToOrdinal(
      evidence.message_start_ordinal,
      evidence.session_id,
    );
    router.navigateToSession(evidence.session_id);
  }

  function toggleEntry(entryId: string) {
    expandedEntryIds = expandedEntryIds.includes(entryId)
      ? expandedEntryIds.filter((id) => id !== entryId)
      : [...expandedEntryIds, entryId];
  }

  $effect(() => {
    void query;
    void project;
    void entryType;
    void generation;
    void reviewState;
    void loadEntries();
  });

  $effect(() => {
    void loadStatus();
    return () => {
      clearTimeout(searchTimer);
      entriesRead.cancel();
      statusRead.cancel();
      progressRead.cancel();
    };
  });

  const configured = $derived(status?.configured ?? false);
  // A poll that returns the same generation leaves paged progress alone.
  const fingerprint = $derived(status?.fingerprint);
  $effect(() => {
    if (!configured) return;
    const timer = setInterval(() => void pollStatus(), STATUS_POLL_MS);
    return () => clearInterval(timer);
  });

  $effect(() => {
    if (!progressExpanded) return;
    void progressState;
    void fingerprint;
    // loadProgress reads status too; only a new generation or filter reloads.
    untrack(() => void loadProgress());
  });
</script>

{#snippet generationActionFooter()}
  {#if generationAction}
    <span class="generation-modal-actions">
      <Button
        label={m.recall_page_generation_cancel()}
        tone="neutral"
        surface="outline"
        disabled={generationActionLoading}
        onclick={closeGenerationAction}
      />
      <Button
        label={generationAction.kind === "activate"
          ? m.recall_page_generation_activate()
          : m.recall_page_generation_retire()}
        tone={generationAction.kind === "activate" ? "info" : "danger"}
        surface="solid"
        disabled={generationActionLoading}
        onclick={confirmGenerationAction}
      />
    </span>
  {/if}
{/snippet}

{#snippet archiveReviewFooter()}
  {#if archiveEntry}
    {@const busy = reviewingEntryIds.includes(archiveEntry.id)}
    <span class="review-modal-actions">
      <Button
        label={m.recall_page_review_cancel()}
        tone="neutral"
        surface="outline"
        disabled={busy}
        onclick={closeArchiveReview}
      />
      <Button
        label={m.recall_page_review_archive()}
        tone="danger"
        surface="solid"
        disabled={busy}
        onclick={() => submitReview(archiveEntry!, "archive")}
      />
    </span>
  {/if}
{/snippet}

<div class="recall-corpus-panel">
  <div class="recall-corpus-heading">
    <PageHeader
      title={m.recall_page_title()}
      level={2}
    >
      {#snippet actions()}
        {#if !entriesLoading && entriesError === null}
          <span class="entry-count">
            {m.recall_page_entries_shown({
              countLabel: formatCount(entries.length),
            })}
          </span>
        {/if}
        <RefreshControl
          {lastUpdatedAt}
          {queryDurationMs}
          {querySteps}
          {liveQuery}
          busy={entriesLoading || statusLoading || progressLoading}
          onRefresh={refreshRecall}
          label={m.shared_refresh()}
        />
      {/snippet}
    </PageHeader>
  </div>

  <Card level="default" padding="none" class="extraction-card">
    <div class="extraction-content">
      <div class="extraction-heading">
        <h3>{m.recall_page_extraction_title()}</h3>
        <div class="extraction-actions">
          {#if status?.configured && status.generations?.length}
            <span class="generation-state">
              {status.generations.find(
                (item) => item.fingerprint === status?.fingerprint,
              )?.state ?? status.generations[0]?.state}
            </span>
          {/if}
          {#if !statusLoading && statusError === null && status?.progress_available}
            <Button
              size="sm"
              tone="neutral"
              surface="outline"
              label={progressExpanded
                ? m.recall_page_progress_hide()
                : m.recall_page_progress_show()}
              onclick={toggleProgress}
            />
          {/if}
        </div>
      </div>
      {#if statusLoading}
        <p class="status-state">{m.recall_page_loading()}</p>
      {:else if statusError}
        <LoadError class="status-load-error" message={statusError} onRetry={() => void loadStatus()} />
      {:else if !status?.configured}
        <p class="status-state">
          {m.recall_page_extraction_unconfigured()}
        </p>
        {#if !sync.readOnly}
          <Button
            class="status-setup"
            size="sm"
            surface="solid"
            tone="info"
            label={m.recall_page_set_up()}
            onclick={() => router.navigate("settings", { panel: "recall" })}
          />
        {/if}
      {:else if status.stats}
        <div class="status-metrics">
          <span>{m.recall_page_status_done({
            countLabel: formatCount(status.stats.done),
          })}</span>
          <span>{m.recall_page_status_failed({
            countLabel: formatCount(status.stats.failed),
          })}</span>
          <span>{m.recall_page_status_eligible({
            countLabel: formatCount(status.eligible_backlog ?? 0),
          })}</span>
          <span>{m.recall_page_status_pending({
            countLabel: formatCount(status.stats.pending),
          })}</span>
          <span>{m.recall_page_status_partial({
            countLabel: formatCount(status.stats.partial),
          })}</span>
          <span>{m.recall_page_status_units({
            doneLabel: formatCount(status.stats.units_done),
            totalLabel: formatCount(status.stats.units_total),
          })}</span>
          <span>{m.recall_page_status_entries({
            countLabel: formatCount(status.stats.entries),
          })}</span>
        </div>
      {/if}

      {#if status?.management_available && status.generations?.length}
        <section class="generation-management">
          <h4>{m.recall_page_generations_title()}</h4>
          <div class="generation-list">
            {#each status.generations as item (item.fingerprint)}
              <div class="generation-row">
                <div class="generation-identity">
                  <span class="generation-model">{item.model}</span>
                  <code title={item.fingerprint}>
                    {item.fingerprint.slice(0, 12)}
                  </code>
                  <span class="generation-state">{item.state}</span>
                </div>
                {#if item.fingerprint === status.fingerprint &&
                item.state !== "active"}
                  <div class="generation-actions">
                    <Button
                      size="sm"
                      tone="info"
                      surface="outline"
                      label={m.recall_page_generation_activate()}
                      onclick={() => requestGenerationAction("activate", item)}
                    />
                  </div>
                {:else if item.state === "building"}
                  <div class="generation-actions">
                    <Button
                      size="sm"
                      tone="danger"
                      surface="outline"
                      label={m.recall_page_generation_retire()}
                      onclick={() => requestGenerationAction("retire", item)}
                    />
                  </div>
                {/if}
              </div>
            {/each}
          </div>
        </section>
      {/if}

      {#if progressExpanded}
        <div class="progress-panel">
          <SegmentedControl
            options={progressStateOptions}
            value={progressState}
            ariaLabel={m.recall_page_progress_filter_label()}
            onchange={(value) => {
              progressState = value as "" | RecallExtractProgressState;
            }}
          />
          {#if progressLoading && progress.length === 0}
            <p class="progress-state">{m.recall_page_loading()}</p>
          {:else if progressError && progress.length === 0}
            <LoadError message={progressError} onRetry={() => void loadProgress()} />
          {:else if progress.length === 0}
            <p class="progress-state">{m.recall_page_progress_empty()}</p>
          {:else}
            <div class="progress-table-shell">
              <Table unsorted
                ariaLabel={m.recall_page_progress_table_label()}
                stickyHeader={false}
                zebra={false}
                class="progress-table"
              >
                {#snippet header()}
                  <TableHeaderCell
                    label={m.recall_page_progress_session_column()}
                  />
                  <TableHeaderCell
                    label={m.recall_page_progress_state_column()}
                  />
                  <TableHeaderCell
                    label={m.recall_page_progress_units_column()}
                  />
                  <TableHeaderCell
                    label={m.recall_page_progress_updated_column()}
                  />
                {/snippet}
                {#snippet children()}
                  {#each progress as item (`${item.generation_fingerprint}:${item.session_id}`)}
                    <tr>
                      <td class="progress-session-cell">
                        <a
                          class="progress-session-link"
                          href={router.buildSessionHref(item.session_id)}
                          onclick={(event) => {
                            if (
                              event.metaKey || event.ctrlKey ||
                              event.shiftKey || event.altKey ||
                              event.button !== 0
                            ) return;
                            event.preventDefault();
                            router.navigateToSession(item.session_id);
                          }}
                        >{item.session_title}</a>
                        <span class="progress-session-meta">
                          {item.project} · {item.agent}
                        </span>
                        {#if item.last_error}
                          <span class="progress-error">{item.last_error}</span>
                        {/if}
                      </td>
                      <td>
                        <span class="progress-state-label" data-state={item.state}>
                          {progressStateLabel(item.state)}
                        </span>
                        {#if item.retry_eligible}
                          <span class="retry-state">
                            {m.recall_page_progress_retry_ready()}
                          </span>
                        {:else if item.retry_at}
                          <span class="retry-state">
                            {m.recall_page_progress_retry_after({
                              date: progressTimestamp(item.retry_at),
                            })}
                          </span>
                        {/if}
                      </td>
                      <td class="progress-units">
                        {formatCount(item.unit_cursor)} /
                        {formatCount(item.units_total)}
                      </td>
                      <td class="progress-updated">
                        {progressTimestamp(item.updated_at)}
                      </td>
                    </tr>
                  {/each}
                {/snippet}
              </Table>
            </div>
            {#if progressError}
              <LoadError class="next-page-error" message={progressError} onRetry={() => void loadProgress(progressNextCursor)} />
            {:else if progressNextCursor}
              <div class="progress-load-more">
                <Button
                  size="sm"
                  tone="neutral"
                  surface="outline"
                  label={progressLoading
                    ? m.recall_page_progress_loading_more()
                    : m.recall_page_progress_load_more()}
                  disabled={progressLoading}
                  onclick={() => loadProgress(progressNextCursor)}
                />
              </div>
            {/if}
          {/if}
        </div>
      {/if}
    </div>
  </Card>

  {#if generationAction}
    <Modal
      title={generationAction.kind === "activate"
        ? m.recall_page_generation_activate_title()
        : m.recall_page_generation_retire_title()}
      closeLabel={m.recall_page_generation_close()}
      tone={generationAction.kind === "activate" ? "info" : "danger"}
      width="460px"
      closeOnOverlayClick={!generationActionLoading}
      onclose={closeGenerationAction}
      footer={generationActionFooter}
    >
      <p class="generation-modal-copy">
        {generationAction.kind === "activate"
          ? m.recall_page_generation_activate_message({
              model: generationAction.generation.model,
              fingerprint: generationAction.generation.fingerprint,
            })
          : m.recall_page_generation_retire_message({
              model: generationAction.generation.model,
              fingerprint: generationAction.generation.fingerprint,
            })}
      </p>
      {#if generationActionError}
        <p class="generation-action-error">{generationActionError}</p>
      {/if}
    </Modal>
  {/if}

  {#if archiveEntry}
    <Modal
      title={m.recall_page_review_archive_title()}
      closeLabel={m.recall_page_review_close()}
      tone="danger"
      width="460px"
      closeOnOverlayClick={!reviewingEntryIds.includes(archiveEntry.id)}
      onclose={closeArchiveReview}
      footer={archiveReviewFooter}
    >
      <p class="review-modal-copy">
        {m.recall_page_review_archive_message({ title: archiveEntry.title })}
      </p>
    </Modal>
  {/if}

  <div class="recall-toolbar">
    <SearchInput
      class="recall-search"
      bind:value={search}
      oninput={scheduleSearch}
      placeholder={m.recall_page_search_placeholder()}
      ariaLabel={m.recall_page_search_placeholder()}
      clearLabel={m.recall_page_clear_search()}
      block
    />
    <Typeahead
      options={projectOptions}
      value={project}
      fallbackLabel={m.shared_all_projects()}
      placeholder={m.shared_project_filter_placeholder()}
      title={m.shared_select_project()}
      emptyLabel={m.shared_no_matching_projects()}
      onselect={(value) => {
        project = value;
      }}
    />
    <Typeahead
      options={typeOptions}
      value={entryType}
      fallbackLabel={m.recall_page_all_types()}
      placeholder={m.recall_page_type_filter()}
      title={m.recall_page_type_filter()}
      emptyLabel={m.recall_page_all_types()}
      onselect={(value) => {
        entryType = value;
      }}
    />
    <Typeahead
      options={generationOptions}
      value={generation}
      fallbackLabel={m.recall_page_all_generations()}
      placeholder={m.recall_page_generation_filter()}
      title={m.recall_page_generation_filter()}
      emptyLabel={m.recall_page_all_generations()}
      onselect={(value) => {
        generation = value;
      }}
    />
    <Typeahead
      options={reviewOptions}
      value={reviewState}
      fallbackLabel={m.recall_page_all_review_states()}
      placeholder={m.recall_page_review_filter()}
      title={m.recall_page_review_filter()}
      emptyLabel={m.recall_page_all_review_states()}
      onselect={(value) => {
        reviewState = value;
      }}
    />
  </div>

  {#if resultCap > 0}
    <p class="result-cap">
      {m.recall_page_ranked_result_cap({
        countLabel: formatCount(resultCap),
      })}
    </p>
  {/if}

  {#if entriesError && entries.length === 0}
    <LoadError message={entriesError} onRetry={() => void loadEntries()} />
  {:else if entriesLoading && entries.length === 0}
    <LoadingState label={m.recall_page_loading()} />
  {:else if entries.length === 0}
    <EmptyState align="top" title={m.recall_page_empty()}>
      {#snippet icon()}
        <SearchIcon size="24" strokeWidth="1.75" />
      {/snippet}
    </EmptyState>
  {:else}
    <div class="recall-table-shell">
      <Table unsorted
        ariaLabel={m.recall_page_table_label()}
        stickyHeader={false}
        zebra={false}
        class="recall-table"
      >
        {#snippet header()}
          <TableHeaderCell class="expand-column" />
          <TableHeaderCell label={m.recall_page_fact_column()} />
          <TableHeaderCell label={m.recall_page_type_filter()} />
          <TableHeaderCell label={m.recall_page_project_column()} />
          <TableHeaderCell label={m.recall_page_review_filter()} />
        {/snippet}
        {#snippet children()}
          {#each entries as entry (entry.id)}
            {@const expanded = expandedEntryIds.includes(entry.id)}
            <tr class:entry-row-expanded={expanded}>
              <td class="expand-cell">
                <button
                  type="button"
                  class="expand-button"
                  aria-expanded={expanded}
                  aria-label={expanded
                    ? m.recall_page_collapse_entry({ title: entry.title })
                    : m.recall_page_expand_entry({ title: entry.title })}
                  onclick={() => toggleEntry(entry.id)}
                >
                  {#if expanded}
                    <ChevronDownIcon size="14" strokeWidth="2.2" aria-hidden="true" />
                  {:else}
                    <ChevronRightIcon size="14" strokeWidth="2.2" aria-hidden="true" />
                  {/if}
                </button>
              </td>
              <td class="fact-cell">
                <span class="entry-title">{entry.title}</span>
                {#if !entry.provenance_ok}
                  <span class="provenance-revoked">
                    {m.session_recall_provenance_revoked()}
                  </span>
                {/if}
              </td>
              <td><span class="entry-type">{entry.type}</span></td>
              <td class="project-cell">{entry.project ?? "—"}</td>
              <td class="review-cell">{reviewStateLabel(entry.review_state)}</td>
            </tr>
            {#if expanded}
              <tr class="entry-detail-row">
                <td colspan="5">
                  <div class="entry-detail">
                    <p class="entry-body">{entry.body}</p>
                    {#if entry.trigger}
                      <div class="detail-section">
                        <h4>{m.recall_page_trigger_label()}</h4>
                        <p>{entry.trigger}</p>
                      </div>
                    {/if}
                    {#if entry.uncertainty}
                      <div class="detail-section">
                        <h4>{m.recall_page_uncertainty_label()}</h4>
                        <p>{entry.uncertainty}</p>
                      </div>
                    {/if}
                    <div class="entry-meta">
                      <span>{entry.scope}</span>
                      {#if entry.agent}<span>{entry.agent}</span>{/if}
                      {#if entry.extractor_method}
                        <span>{entry.extractor_method}</span>
                      {/if}
                      {#if entry.model}<span>{entry.model}</span>{/if}
                      {#if entry.source_run_id}
                        <span>{m.session_recall_generation()}: {entry.source_run_id}</span>
                      {/if}
                    </div>
                    {#if entry.evidence?.length}
                      <div class="entry-evidence">
                        {#each entry.evidence as evidence (evidence.id)}
                          {#if entry.provenance_ok}
                            <Button
                              class="evidence-button"
                              size="sm"
                              tone="neutral"
                              surface="outline"
                              label={evidenceLabel(evidence)}
                              onclick={() => jumpToEvidence(evidence)}
                              title={m.session_recall_jump_evidence({
                                start: evidence.message_start_ordinal,
                                end: evidence.message_end_ordinal,
                              })}
                            />
                          {:else}
                            <span>{evidenceLabel(evidence)}</span>
                          {/if}
                        {/each}
                      </div>
                    {/if}
                    {#if isReviewable(entry)}
                      {@const busy = reviewingEntryIds.includes(entry.id)}
                      <div class="entry-review">
                        <div class="entry-review-actions">
                          <Button
                            size="sm"
                            tone="info"
                            surface="solid"
                            label={m.recall_page_review_approve()}
                            disabled={busy || !entry.provenance_ok}
                            title={!entry.provenance_ok
                              ? m.recall_page_review_approve_disabled()
                              : undefined}
                            onclick={() => submitReview(entry, "approve")}
                          />
                          <Button
                            size="sm"
                            tone="danger"
                            surface="outline"
                            label={m.recall_page_review_archive()}
                            disabled={busy}
                            onclick={() => {
                              reviewErrors = {
                                ...reviewErrors,
                                [entry.id]: "",
                              };
                              archiveEntry = entry;
                            }}
                          />
                        </div>
                        {#if !entry.provenance_ok}
                          <p class="entry-review-note">
                            {m.recall_page_review_approve_disabled()}
                          </p>
                        {/if}
                        {#if reviewErrors[entry.id]}
                          <p class="entry-review-error">
                            {reviewErrors[entry.id]}
                          </p>
                        {/if}
                      </div>
                    {/if}
                  </div>
                </td>
              </tr>
            {/if}
          {/each}
        {/snippet}
      </Table>
    </div>
    {#if entriesError}
      <LoadError class="next-page-error" message={entriesError} onRetry={() => void loadEntries(nextCursor)} />
    {:else if nextCursor}
      <div class="load-more">
        <Button
          size="sm"
          tone="neutral"
          surface="outline"
          label={entriesLoading
            ? m.recall_page_loading_more()
            : m.recall_page_load_more()}
          disabled={entriesLoading}
          onclick={() => loadEntries(nextCursor)}
        />
      </div>
    {/if}
  {/if}
</div>

<style>
  .recall-corpus-panel {
    max-width: 1400px;
    margin: 0 auto;
    padding: 48px 40px 56px;
  }

  .recall-corpus-heading {
    margin-bottom: var(--space-6);
  }

  h3,
  p {
    margin: 0;
  }

  .entry-count {
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: 10px;
  }

  .extraction-content {
    padding: 18px 20px;
  }

  .extraction-heading {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
  }

  .extraction-actions {
    display: flex;
    align-items: center;
    gap: var(--space-4);
  }

  .extraction-heading h3 {
    color: var(--text-primary);
    font-size: 12px;
    font-weight: 600;
  }

  .generation-state,
  .entry-type {
    color: var(--accent-blue);
    font-family: var(--font-mono);
    font-size: 9px;
    text-transform: uppercase;
  }

  .status-state {
    padding: var(--space-6) 0;
    color: var(--text-muted);
    font-size: 12px;
    text-align: center;
  }

  .status-state {
    padding-bottom: 0;
    text-align: left;
  }

  .extraction-content :global(.status-setup) {
    margin-top: var(--space-3);
  }

  .provenance-revoked {
    color: var(--slow-fg);
  }

  .status-metrics {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-3) var(--space-6);
    margin-top: var(--space-4);
    color: var(--text-secondary);
    font-family: var(--font-mono);
    font-size: 10px;
  }

  .generation-management {
    margin-top: var(--space-5);
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-default);
  }

  .generation-management h4 {
    margin: 0 0 var(--space-3);
    color: var(--text-secondary);
    font-size: 10px;
    font-weight: 600;
  }

  .generation-list {
    display: grid;
    gap: var(--space-2);
  }

  .generation-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
    min-height: 38px;
    padding: var(--space-2) var(--space-3);
    background: var(--bg-inset);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
  }

  .generation-identity,
  .generation-actions {
    display: flex;
    align-items: center;
    gap: var(--space-3);
  }

  .generation-model {
    color: var(--text-primary);
    font-size: 11px;
    font-weight: 600;
  }

  .generation-identity code {
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: 9px;
  }

  .generation-modal-actions {
    display: contents;
  }

  .review-modal-actions {
    display: contents;
  }

  .generation-modal-copy,
  .generation-action-error,
  .review-modal-copy {
    margin: 0;
    color: var(--text-secondary);
    font-size: 12px;
    line-height: 1.55;
    overflow-wrap: anywhere;
  }

  .generation-action-error {
    margin-top: var(--space-4);
    color: var(--slow-fg);
  }

  .progress-panel {
    margin-top: var(--space-6);
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-default);
  }

  .progress-state {
    padding: var(--space-6) 0 var(--space-2);
    color: var(--text-muted);
    font-size: 12px;
    text-align: center;
  }

  .progress-table-shell {
    margin-top: var(--space-4);
    overflow: hidden;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
  }

  :global(.progress-table table) {
    min-width: 680px;
  }

  :global(.progress-table thead th) {
    padding: 9px 12px;
  }

  :global(.progress-table tbody td) {
    padding: 11px 12px;
    vertical-align: top;
  }

  .progress-session-cell {
    width: 52%;
  }

  .progress-session-link {
    display: block;
    color: var(--accent-blue);
    font-size: 11px;
    font-weight: 600;
    text-decoration: none;
  }

  .progress-session-link:hover {
    text-decoration: underline;
  }

  .progress-session-meta,
  .progress-error,
  .retry-state {
    display: block;
    margin-top: var(--space-1);
    color: var(--text-muted);
    font-size: 9px;
  }

  .progress-error {
    color: var(--slow-fg);
    overflow-wrap: anywhere;
  }

  .progress-state-label,
  .progress-units,
  .progress-updated {
    color: var(--text-secondary);
    font-family: var(--font-mono);
    font-size: 9px;
  }

  .progress-state-label[data-state="failed"] {
    color: var(--slow-fg);
  }

  .progress-load-more {
    display: flex;
    justify-content: center;
    margin-top: var(--space-4);
  }

  .recall-toolbar {
    display: grid;
    grid-template-columns: minmax(240px, 2fr) repeat(4, minmax(130px, 1fr));
    gap: var(--space-4);
    margin: var(--space-7) 0;
  }

  .recall-table-shell {
    overflow: hidden;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
  }

  .result-cap {
    margin: calc(-1 * var(--space-3)) 0 var(--space-5);
    color: var(--text-muted);
    font-size: 11px;
  }

  :global(.recall-table table) {
    min-width: 760px;
  }

  :global(.recall-table thead th) {
    padding: 10px 14px;
  }

  :global(.recall-table tbody td) {
    padding: 12px 14px;
    vertical-align: middle;
  }

  :global(.recall-table tbody tr:last-child td) {
    border-bottom: 0;
  }

  :global(.recall-table .expand-column),
  .expand-cell {
    width: 42px;
  }

  :global(.recall-table tbody td.expand-cell) {
    padding-right: 0;
  }

  .expand-button {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 26px;
    height: 26px;
    padding: 0;
    color: var(--text-muted);
    background: transparent;
    border: 0;
    border-radius: var(--radius-sm);
    cursor: pointer;
  }

  .expand-button:hover {
    color: var(--text-primary);
    background: var(--bg-surface-hover);
  }

  .expand-button:focus-visible {
    outline: 2px solid var(--accent-blue);
    outline-offset: 1px;
  }

  .fact-cell {
    width: 52%;
  }

  .project-cell,
  .review-cell {
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: 10px;
  }

  .provenance-revoked {
    display: block;
    margin-top: var(--space-1);
    font-family: var(--font-mono);
    font-size: 9px;
  }

  .entry-title {
    color: var(--text-primary);
    font-size: 12px;
    font-weight: 600;
    line-height: 1.4;
  }

  :global(.recall-table tbody tr.entry-row-expanded td) {
    border-bottom: 0;
    background: var(--bg-surface-hover);
  }

  :global(.recall-table tbody tr.entry-detail-row:hover),
  :global(.recall-table tbody tr.entry-detail-row td) {
    background: var(--bg-surface-hover);
  }

  :global(.recall-table tbody tr.entry-detail-row td) {
    padding: 0 24px 22px 68px;
  }

  .entry-detail {
    max-width: 920px;
  }

  .entry-body,
  .detail-section p {
    color: var(--text-secondary);
    font-size: 12px;
    line-height: 1.65;
    overflow-wrap: anywhere;
  }

  .detail-section {
    margin-top: var(--space-5);
  }

  .detail-section h4 {
    margin: 0 0 var(--space-2);
    color: var(--text-muted);
    font-size: 10px;
    font-weight: 600;
    letter-spacing: 0.04em;
    text-transform: uppercase;
  }

  .entry-meta,
  .entry-evidence {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2) var(--space-4);
    margin-top: var(--space-5);
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: 9px;
  }

  :global(.evidence-button) {
    font-family: var(--font-mono);
    font-size: 9px;
  }

  .entry-review {
    margin-top: var(--space-5);
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-default);
  }

  .entry-review-actions {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-3);
  }

  .entry-review-note,
  .entry-review-error {
    margin-top: var(--space-3);
    color: var(--text-muted);
    font-size: 10px;
    line-height: 1.5;
  }

  .entry-review-error {
    color: var(--slow-fg);
  }

  .recall-corpus-panel :global(.next-page-error),
  .recall-corpus-panel :global(.status-load-error) {
    margin-top: var(--space-4);
  }

  .load-more {
    display: flex;
    justify-content: center;
    margin-top: var(--space-6);
  }

  @media (max-width: 900px) {
    .recall-toolbar {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }

    :global(.recall-search) {
      grid-column: 1 / -1;
    }
  }

  @media (max-width: 640px) {
    .recall-corpus-panel {
      padding: 28px 16px 40px;
    }

    .recall-toolbar {
      grid-template-columns: 1fr;
    }

    :global(.recall-search) {
      grid-column: auto;
    }

    .generation-row,
    .generation-identity {
      align-items: flex-start;
      flex-direction: column;
    }
  }
</style>
