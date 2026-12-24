<script lang="ts">
  import {
    Card,
    EmptyState,
    MEDIA,
    Notice,
    SearchInput,
    TableHeaderCell,
    VirtualTable,
    type ColumnResize,
  } from "@kenn-io/kit-ui";
  import { MediaQuery } from "svelte/reactivity";
  import { PencilIcon, RefreshCwIcon, XIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";
  import {
    RecentFileActivityService,
    SessionsService,
    type DbFileActivity,
    type DbFileToolCall,
  } from "../../api/generated/index";
  import { isAbortError } from "../../api/runtime.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { router } from "../../stores/router.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { formatCount, formatRelativeTime } from "../../utils/format.js";
  import { findToolCallByIndex } from "../../utils/tool-call-index.js";
  import { toolCallFingerprint } from "../../utils/tool-call-fingerprint.js";
  import { isAbsolutePath } from "../../utils/tool-params.js";
  import ProjectTypeahead from "../layout/ProjectTypeahead.svelte";
  import LibraryPageHeader from "../shared/LibraryPageHeader.svelte";
  import LoadError from "../shared/LoadError.svelte";
  import LoadingState from "../shared/LoadingState.svelte";
  import { failureMessage } from "../../utils/failure.js";
  import { LatestRead } from "../../utils/latest-read.js";
  import { loadColumnWidths, saveColumnWidths } from "./columnWidths.js";

  const PAGE = 50;
  let files = $state<DbFileActivity[]>([]);
  let hasMore = $state(false);
  let loadError: string | null = $state(null);
  let loading = $state(true);
  let expanded = $state<Set<string>>(new Set());
  let lastProject = $state<string | null>(null);
  let search = $state("");
  // Monotonic request id: only the latest in-flight load() applies its
  // response. Plain (non-reactive) — it gates control flow, not rendering.
  let requestSeq = 0;
  // Debounce timer for the file-path search box; plain, gates control flow.
  let searchTimer: ReturnType<typeof setTimeout> | undefined;
  const pageRead = new LatestRead();
  // The edit whose call no longer matches the saved list, and the check that
  // reads the transcript's current call before jumping.
  const jumpRead = new LatestRead();
  let changed = $state.raw<DbFileToolCall | null>(null);

  // Phones (kit-ui's compact breakpoint) stack the project above the path
  // in one File column, so the file name keeps the row's width.
  const stacked = new MediaQuery(MEDIA.compact);
  const columns = $derived(
    stacked.current
      ? ["file", "edits", "time"]
      : ["project", "file", "edits", "time"],
  );
  // Starting widths for columns nobody resized. The project column takes a
  // quarter of the list up to 220px; the file column fills what is left.
  const DEFAULT_WIDTHS: Record<string, number> = { edits: 84, time: 104 };
  const STACKED_WIDTHS: Record<string, number> = { edits: 52, time: 76 };
  // Widths the user set by dragging or fitting a column edge, kept across
  // visits. The file column fills, so a stored file width is ignored.
  let keptWidths = loadColumnWidths();

  // The toolbar spans the list's width, and it is laid out before the
  // first rows arrive. kit-ui refits columns nobody resized when this
  // width changes.
  let listWidth = $state(0);

  function columnWidth(column: string): number | undefined {
    if (stacked.current) return STACKED_WIDTHS[column];
    const widths: Record<string, number> = {
      ...DEFAULT_WIDTHS,
      project: Math.round(Math.min(220, Math.max(100, listWidth * 0.25))),
      ...keptWidths,
    };
    return widths[column];
  }

  // kit-ui reports only widths a person set: a drag, an arrow key, or a
  // fit. It names the column by its translated label, so the position
  // picks the stored key.
  function keepWidth({ index, width }: ColumnResize) {
    const column = columns[index];
    // Phone widths fit the phone; they are not kept for wider windows.
    if (stacked.current || column === undefined) return;
    keptWidths = { ...keptWidths, [column]: Math.round(width) };
    saveColumnWidths(keptWidths);
  }

  type ListRow =
    | { kind: "file"; file: DbFileActivity }
    | { kind: "edits"; file: DbFileActivity };

  // An expanded file's edits render as a full-width row right below it.
  const rows = $derived(
    files.flatMap((file): ListRow[] =>
      expanded.has(key(file))
        ? [{ kind: "file", file }, { kind: "edits", file }]
        : [{ kind: "file", file }],
    ),
  );

  // The last few characters of a long project name, kept visible when the
  // name truncates, so date-prefixed names stay distinguishable.
  const PROJECT_TAIL_CHARS = 8;
  function projectTail(project: string): string {
    const chars = Array.from(project);
    return chars.length > PROJECT_TAIL_CHARS * 2
      ? chars.slice(-PROJECT_TAIL_CHARS).join("")
      : "";
  }

  function key(f: DbFileActivity) {
    return JSON.stringify([f.project, f.file_path]);
  }

  function shortPath(p: string) {
    const sep = isAbsolutePath(p) && !p.startsWith("/") ? /([\\/])/ : /(\/)/;
    return p.split(sep).slice(-3).join("");
  }

  async function load(reset = false) {
    const seq = ++requestSeq;
    const signal = pageRead.begin();
    if (reset) dropJump();
    const project = sessions.filters.project || undefined;
    const searchTerm = search.trim() || undefined;
    // Derive the page offset from what is already loaded so a failed page
    // never advances past unfetched groups; each page returns exactly PAGE
    // groups while has_more holds.
    const requestOffset = reset ? 0 : files.length;
    loading = true;
    loadError = null;
    if (reset) {
      files = [];
    }
    try {
      const res = (await RecentFileActivityService.getApiV1RecentEdits({
          limit: PAGE,
          offset: requestOffset,
          project,
          search: searchTerm,
        }, { signal }));
      // A newer project change, refresh, or load-more supersedes this one.
      if (seq !== requestSeq || !pageRead.isCurrent(signal)) return;
      files = reset
        ? (res.files ?? [])
        : [...files, ...(res.files ?? [])];
      hasMore = res.has_more ?? false;
    } catch (e) {
      if (isAbortError(e) || !pageRead.isCurrent(signal)) return;
      // Rows from earlier pages stay; the error shows where the next page
      // would have gone, and Retry asks for that page again.
      loadError = failureMessage(e);
    } finally {
      if (pageRead.finish(signal)) loading = false;
    }
  }

  function toggle(f: DbFileActivity) {
    const k = key(f);
    const next = new Set(expanded);
    if (next.has(k)) {
      next.delete(k);
    } else {
      next.add(k);
    }
    expanded = next;
  }

  function completion(f: DbFileActivity) {
    if (!f.last_completed_session_id) return m.recent_edits_none_completed();
    return m.recent_edits_last_completed({
      time: f.last_completed_at ? formatRelativeTime(f.last_completed_at) : f.last_completed_session_id,
    });
  }

  // Forget a pending check and the notice it may have raised.
  function dropJump() {
    jumpRead.cancel();
    changed = null;
  }

  function open(e: DbFileToolCall) {
    // The transcript rejects the selection if the call changed while it loads.
    ui.scrollToOrdinal(e.ordinal, e.session_id, {
      index: e.call_index,
      toolUseId: e.tool_use_id ?? "",
      fingerprint: e.call_fingerprint,
    });
    router.navigateToSession(e.session_id);
  }

  // The list is a snapshot, so a rescan can move or replace the call. Read
  // the message now at the saved ordinal and open the session only when it
  // still holds the same call.
  async function jump(e: DbFileToolCall) {
    const signal = jumpRead.begin();
    changed = null;
    let holds: boolean;
    try {
      const res = await SessionsService.getApiV1SessionsByIdMessages(
        { id: e.session_id },
        { from: e.ordinal, limit: 1, direction: "asc" },
        { signal },
      );
      if (!jumpRead.isCurrent(signal)) return;
      // The read starts at the ordinal and returns the next message when
      // that one is gone.
      const msg = res.messages[0];
      const held =
        msg?.ordinal === e.ordinal ? findToolCallByIndex(msg.tool_calls, e.call_index) : undefined;
      holds =
        held !== undefined &&
        (held.tool_use_id ?? "") === (e.tool_use_id ?? "") &&
        toolCallFingerprint(held.tool_name, held.input_json ?? "") === e.call_fingerprint;
    } catch (err) {
      if (isAbortError(err) || !jumpRead.isCurrent(signal)) return;
      // No answer; the transcript still rejects a changed call.
      holds = true;
    }
    jumpRead.finish(signal);
    if (holds) open(e);
    else changed = e;
  }

  function loadMore() {
    load(false);
  }

  function refresh() {
    dropJump();
    load(true);
  }

  // Debounce the file-path search box: collapse rapid keystrokes into one
  // reset load so paging restarts from the top of the filtered results.
  function scheduleSearch() {
    clearTimeout(searchTimer);
    dropJump();
    searchTimer = setTimeout(() => load(true), 250);
  }

  // Drop a pending debounced search if the page unmounts mid-typing.
  $effect(() => () => {
    clearTimeout(searchTimer);
    pageRead.cancel();
    jumpRead.cancel();
  });

  // Initial load, and reload when the header's project filter changes.
  // No SSE subscription: feed only reloads on open, explicit refresh,
  // project change, or load-more.
  $effect(() => {
    const proj = sessions.filters.project;
    if (proj !== lastProject) {
      lastProject = proj;
      dropJump();
      load(true);
    }
  });
</script>

<!-- Long names truncate in the middle: the head shrinks with an ellipsis
     and the distinguishing tail stays visible. -->
{#snippet projectName(project: string, tail: string)}
  <span class="re-project" title={project}
    ><span class="re-project-head">{project.slice(0, project.length - tail.length)}</span
    ><span class="re-project-tail">{tail}</span></span
  >
{/snippet}

<div class="recent-edits-page">
  <LibraryPageHeader title={m.recent_edits_title()}>
    {#snippet actions()}
      <button
        class="re-refresh"
        onclick={refresh}
        disabled={loading}
        title={m.recent_edits_refresh()}
      >
        <RefreshCwIcon size="12" aria-hidden="true" />
        {m.recent_edits_refresh()}
      </button>
    {/snippet}
  </LibraryPageHeader>

  <div class="re-toolbar" bind:clientWidth={listWidth}>
    <ProjectTypeahead
      projects={sessions.projects}
      value={sessions.filters.project}
      onselect={(v) => sessions.setProjectFilter(v)}
    />
    <SearchInput
      class="re-search"
      bind:value={search}
      oninput={scheduleSearch}
      placeholder={m.recent_edits_search_placeholder()}
      ariaLabel={m.recent_edits_search_placeholder()}
      clearLabel={m.recent_edits_clear_search()}
      block
    />
  </div>

  {#if loadError && files.length === 0}
    <LoadError message={loadError} onRetry={refresh} />
  {:else if loading && files.length === 0}
    <LoadingState label={m.recent_edits_loading()} />
  {:else if files.length === 0}
    <EmptyState align="top" title={m.recent_edits_empty()}>
      {#snippet icon()}
        <PencilIcon size="24" strokeWidth="1.75" />
      {/snippet}
    </EmptyState>
  {:else}
    <Card level="default" padding="none" class="re-list">
      <!-- The phone layout has other columns and defaults, so crossing the
           breakpoint starts a fresh table: a width set in one layout must
           not carry into the other. Within a layout the table stays, so
           row heights and sideways scroll survive a window resize. -->
      {#key stacked.current}
      <VirtualTable
        items={rows}
        rowKey={(row) => `${row.kind}:${key(row.file)}`}
        scroll="page"
        zebra={false}
        unsorted
        estimateRowHeight={33}
        aria-label={m.recent_edits_title()}
        oncolumnresize={keepWidth}
      >
        {#snippet header()}
          {#if !stacked.current}
            <TableHeaderCell
              class="re-project-col"
              label={m.recent_edits_col_project()}
              resizeLabel={m.recent_edits_resize_column({ column: m.recent_edits_col_project() })}
              width={columnWidth("project")}
              minWidth={80}
              maxWidth={640}
            />
          {/if}
          <TableHeaderCell
            class="re-file-col"
            label={m.recent_edits_col_file()}
            fill
            minWidth={120}
          />
          <TableHeaderCell
            class="re-count-col"
            numeric
            label={m.recent_edits_col_edits()}
            resizeLabel={m.recent_edits_resize_column({ column: m.recent_edits_col_edits() })}
            width={columnWidth("edits")}
            minWidth={48}
            maxWidth={200}
          />
          <TableHeaderCell
            class="re-time-col"
            numeric
            label={m.recent_edits_col_last_edit()}
            resizeLabel={m.recent_edits_resize_column({ column: m.recent_edits_col_last_edit() })}
            width={columnWidth("time")}
            minWidth={64}
            maxWidth={240}
          />
        {/snippet}
        {#snippet row(item: ListRow)}
          {@const f = item.file}
          {#if item.kind === "file"}
            {@const tail = projectTail(f.project)}
            {@const open = expanded.has(key(f))}
            <tr class="re-file-row" class:open onclick={() => toggle(f)}>
              {#if !stacked.current}
                <td>{@render projectName(f.project, tail)}</td>
              {/if}
              <td>
                {#if stacked.current}{@render projectName(f.project, tail)}{/if}
                <!-- The row toggles on click; the button gives keyboard
                     and screen reader users the same toggle. -->
                <button
                  type="button"
                  class="re-path"
                  title={f.file_path}
                  aria-expanded={open}
                >{shortPath(f.file_path)}</button>
              </td>
              <td class="re-num"><span class="re-count">{formatCount(f.call_count)}</span></td>
              <td class="re-num">
                <span class="re-when">
                  {#if f.last_outcome === "errored"}
                    {@const label = m.recent_edits_latest_failed({ completion: completion(f) })}
                    <span class="re-failed" role="img" title={label} aria-label={label}>
                      <XIcon size="11" aria-hidden="true" />
                    </span>
                  {:else if f.last_outcome === "unknown"}
                    {@const label = m.recent_edits_no_outcome()}
                    <span class="re-unknown" role="img" title={label} aria-label={label}>?</span>
                  {/if}
                  {#if f.last_activity_at}
                    <span class="re-time">{formatRelativeTime(f.last_activity_at)}</span>
                  {/if}
                </span>
              </td>
            </tr>
          {:else}
            <tr class="re-edits-row">
              <td colspan={columns.length}>
                <div class="re-edits">
                  {#if f.last_outcome !== "completed"}
                    <div class="re-completion">
                      {completion(f)}
                      {#if f.last_completed_session_id && f.last_completed_at}
                        ·
                        <span class="re-edit-session">{f.last_completed_session_id}</span>
                      {/if}
                    </div>
                  {/if}
                  {#each f.calls as e}
                    <button class="re-edit" onclick={() => jump(e)}>
                      <span class="re-edit-tool">{e.tool_name}</span>
                      {#if e.outcome === "errored"}
                        <span class="re-outcome re-failed">
                          <XIcon size="11" aria-hidden="true" />
                          {m.recent_edits_failed()}
                        </span>
                      {:else if e.outcome === "unknown"}
                        <span class="re-outcome">{m.recent_edits_no_outcome()}</span>
                      {/if}
                      <span class="re-edit-session">{e.session_id}</span>
                      {#if e.timestamp}
                        <span class="re-edit-time"
                          >{formatRelativeTime(e.timestamp)}</span
                        >
                      {/if}
                    </button>
                    {#if changed === e}
                      <div class="re-changed">
                        <Notice
                          tone="warning"
                          toneLabel={m.recent_edits_changed()}
                          actionLabel={m.recent_edits_refresh()}
                          onaction={refresh}
                        />
                      </div>
                    {/if}
                  {/each}
                  {#if f.calls_truncated}
                    <div class="re-truncated">
                      {m.recent_edits_truncated({
                        shown: f.calls.length,
                        total: f.call_count,
                      })}
                    </div>
                  {/if}
                </div>
              </td>
            </tr>
          {/if}
        {/snippet}
      </VirtualTable>
      {/key}
    </Card>
    {#if loadError}
      <LoadError class="re-page-error" message={loadError} onRetry={loadMore} />
    {:else if hasMore}
      <button class="re-load-more" onclick={loadMore} disabled={loading}>
        {m.recent_edits_load_more()}
      </button>
    {/if}
  {/if}
</div>

<style>
  /* Shared library page frame: a 1040px content column. */
  .recent-edits-page {
    max-width: 1088px;
    margin: 0 auto;
    padding: 28px 24px;
  }

  /* Same refresh glyph as the top bar and page refresh controls. */
  .re-refresh {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    font-size: 11px;
    font-weight: 500;
    color: var(--text-muted);
    background: none;
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
    padding: 4px 12px;
    cursor: pointer;
    transition: background 0.12s, color 0.12s;
  }

  .re-refresh:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .re-refresh:disabled {
    opacity: var(--opacity-disabled);
    cursor: default;
  }

  .re-toolbar {
    display: flex;
    align-items: center;
    gap: var(--space-5);
    margin-bottom: 12px;
  }

  .re-toolbar :global(.re-search) {
    flex: 1;
    min-width: 0;
  }


  /* One table with hairline rows in a kit-ui Card frame. kit-ui's
     VirtualTable owns the column widths: the File column takes the spare
     width, and the others resize by dragging a header edge (double-click it
     to fit the content). Wider columns than the page scroll sideways. Clip,
     not hidden, so the sticky header still follows the page scroll; the
     table's last row border tucks under the frame's own edge. */
  .recent-edits-page :global(.re-list) {
    overflow: clip;
  }

  .recent-edits-page :global(.re-list .kit-table) {
    margin-bottom: -1px;
  }

  .recent-edits-page :global(.re-list tbody td) {
    padding: 7px 14px;
    vertical-align: middle;
    white-space: nowrap;
    overflow: hidden;
  }

  .recent-edits-page :global(.re-list .kit-th) {
    padding-inline: 14px;
  }

  .re-file-row {
    cursor: pointer;
  }

  /* Project names sit in a muted column and truncate before the path
     does. */
  .re-project {
    display: flex;
    min-width: 0;
    font-size: 12px;
    color: var(--text-muted);
    white-space: nowrap;
    overflow: hidden;
  }

  .re-project-head {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .re-project-tail {
    flex-shrink: 0;
  }

  .re-path {
    display: block;
    width: 100%;
    min-width: 0;
    padding: 0;
    border: 0;
    background: none;
    text-align: left;
    cursor: pointer;
    font-size: 12.5px;
    font-weight: 400;
    color: var(--text-primary);
    font-family: var(--font-mono);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .re-num {
    text-align: right;
  }

  .re-count,
  .re-when,
  .re-time {
    font-size: 12px;
    color: var(--text-muted);
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }

  /* The edits of an expanded file span the whole row. */
  .recent-edits-page :global(.re-list tbody tr.re-edits-row td) {
    padding: 0;
    white-space: normal;
  }

  .recent-edits-page :global(.re-list tbody tr.re-edits-row:hover) {
    background: none;
  }

  /* Phones: the project moves above the path inside the File column. */
  @media (max-width: 640px) {
    .recent-edits-page {
      padding: 20px 12px;
    }

    .recent-edits-page :global(.re-list tbody td),
    .recent-edits-page :global(.re-list .kit-th) {
      padding-inline: 10px;
    }

    .re-project {
      margin-bottom: 2px;
    }

    /* The Last edit column stays narrow so the file name keeps its width, so
       the outcome marker sits above the time instead of beside it. */
    .re-when {
      flex-direction: column;
      align-items: flex-end;
      gap: 2px;
    }
  }

  .re-edits {
    background: var(--bg-inset);
    display: flex;
    flex-direction: column;
  }

  .re-edit {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    width: 100%;
    padding: 8px 14px 8px 24px;
    text-align: left;
    background: none;
    border: none;
    border-top: 1px solid var(--border-muted);
    cursor: pointer;
    transition: background 0.12s;
  }

  .re-edit:first-child {
    border-top: none;
  }

  .re-edit:hover {
    background: var(--bg-surface-hover);
  }

  .re-edit-tool,
  .re-outcome {
    font-size: 10px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.03em;
    flex-shrink: 0;
  }

  .re-edit-tool {
    color: var(--accent-amber);
  }

  .re-outcome {
    color: var(--text-muted);
  }

  .re-when,
  .re-failed {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
  }

  .re-failed {
    color: color-mix(in srgb, var(--accent-red) 75%, var(--text-primary));
  }

  .re-edit-session {
    flex: 1;
    font-size: 11px;
    color: var(--text-secondary);
    font-family: var(--font-mono);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .re-edit-time {
    font-size: 11px;
    color: var(--text-muted);
    flex-shrink: 0;
    white-space: nowrap;
  }

  /* Same inset as the edit buttons, so the notice lines up under its edit. */
  .re-changed {
    padding: 8px 14px 8px 24px;
  }

  .re-completion,
  .re-truncated {
    padding: 6px 14px 6px 24px;
    color: var(--text-muted);
  }

  .re-completion {
    font-size: 11px;
    overflow-wrap: anywhere;
  }

  .re-completion .re-edit-session {
    white-space: normal;
  }

  .re-truncated {
    font-size: 10px;
    font-style: italic;
    border-top: 1px solid var(--border-muted);
  }

  .recent-edits-page :global(.re-page-error) {
    margin-top: 20px;
  }

  .re-load-more {
    display: block;
    margin: 20px auto 0;
    padding: 8px 24px;
    font-size: 12px;
    font-weight: 500;
    color: var(--accent-blue);
    background: none;
    border: 1px solid var(--accent-blue);
    border-radius: var(--radius-sm);
    cursor: pointer;
    transition: background 0.12s;
  }

  .re-load-more:hover:not(:disabled) {
    background: color-mix(in srgb, var(--accent-blue) 8%, transparent);
  }

  .re-load-more:disabled {
    opacity: var(--opacity-disabled);
    cursor: default;
  }
</style>
