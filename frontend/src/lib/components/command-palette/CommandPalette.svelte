<script lang="ts">
  import { m } from "../../i18n/index.js";
  import {
    Button,
    CopyValue,
    EmptyState,
    foldText,
    IconButton,
    KbdBadge,
    overlayScrollbars,
    SegmentedControl,
    trapFocus,
    type SegmentedControlOption,
  } from "@kenn-io/kit-ui";
  import { EraserIcon, SearchIcon } from "../../icons.js";
  import { tick, onDestroy, untrack } from "svelte";
  import { ui } from "../../stores/ui.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { searchStore } from "../../stores/search.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { supportsLocalDateSearch } from "../../api/remoteVersion.js";
  import { localDateStr } from "../../utils/dates.js";
  import { resolveRange } from "../shared/rangeSelection.js";
  import { ignoreShortcut, protectFindInput } from "../../search/find-input.js";
  import StateNotice from "../shared/StateNotice.svelte";
  import { router } from "../../stores/router.svelte.js";
  import {
    formatRelativeTime,
    truncate,
    sanitizeSnippet, highlightTerms,
    shortenLeadIn,
  } from "../../utils/format.js";
  import { createOccurrenceMatcher, prepareSearchText } from "../../search/dom-text.js";
  import { agentInk, agentLabel } from "../../utils/agents.js";
  import { stripIdPrefix } from "../../utils/resume.js";
  import { normalizeMessagePreview } from "../../utils/messages.js";
  import { EmbeddingsService, type VectorBuildStatus } from "../../api/generated/index.js";
  import SearchByMeaningControl from "../shared/SearchByMeaningControl.svelte";
  import SemanticSetupHelp from "./SemanticSetupHelp.svelte";
  import ProjectTypeahead from "../layout/ProjectTypeahead.svelte";
  import RangePicker from "../shared/RangePicker.svelte";
  import type { Session } from "../../api/types.js";
  import type {
    PaletteSearchResult,
    RetainedSearch,
    SearchMode,
  } from "../../stores/search.svelte.js";

  let paletteEl = $state<HTMLDivElement>();
  let hintStatus = $state<VectorBuildStatus | null>(null);
  $effect(() => {
    if (searchStore.mode !== "fulltext") return;
    hintStatus = null;
    const controller = new AbortController();
    void EmbeddingsService.getApiV1EmbeddingsStatus({}, { signal: controller.signal })
      .then((status) => {
        if (!controller.signal.aborted) hintStatus = status;
      })
      .catch(() => {});
    return () => controller.abort();
  });
  let inputRef: HTMLInputElement | undefined = $state(undefined);
  // Title and snippet widths (percent) of the placeholder rows shown while
  // a search runs; varied so they read as text, not as a striped block.
  const SKELETON_ROWS = [
    { title: 62, snippet: 88 },
    { title: 48, snippet: 80 },
    { title: 70, snippet: 92 },
    { title: 54, snippet: 76 },
    { title: 66, snippet: 84 },
  ];
  // An open after a picked result reopens that search, with the picked
  // result selected. Any other open starts from the sidebar's project.
  const restored = searchStore.restore(sessions.filters.includeAutomated);
  let project = $state(restored?.project ?? sessions.filters.project);
  let selectedIndex: number = $state(restored?.selectedIndex ?? 0);
  // 0: the result itself; 1: its copy-session-ID cell.
  let selectedColumn = $state<0 | 1>(0);
  const composition = { composing: false };
  const uid = $props.id();
  const gridId = `${uid}-results`;
  let inputValue: string = $state(restored?.query ?? "");
  // Set when the palette closes on a picked result.
  let retainOnClose: RetainedSearch | null = null;
  let searchModeOptions = $derived<SegmentedControlOption[]>([
    { value: "fulltext", label: m.command_palette_mode_fulltext() },
    { value: "semantic", label: m.command_palette_mode_semantic() },
    { value: "hybrid", label: m.command_palette_mode_hybrid() },
  ]);

  // Closing on a picked result keeps the search for the next open. Every
  // other close path (Escape key, overlay click, command-palette toggle, or any
  // other mechanism) clears state and resets sort and range on unmount, so
  // stale results and in-flight requests are cancelled even when the caller
  // bypasses close().
  onDestroy(() => {
    searchStore.endSession();
    if (retainOnClose) {
      searchStore.retain(retainOnClose);
      return;
    }
    searchStore.clear();
    searchStore.resetSort();
    searchStore.resetRange();
  });

  // Two characters can form a whole word in unspaced text, such as 消融 or ดี.
  const UNSPACED_TEXT = /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\p{Script=Hangul}\p{Script=Thai}\p{Script=Lao}\p{Script=Khmer}\p{Script=Myanmar}]/u;

  function isServerSearchQuery(query: string): boolean {
    if (UNSPACED_TEXT.test(query)) return Array.from(query).length >= 2;
    return query.length >= 3;
  }

  // Filtered recent sessions (client-side filter)
  let recentSessions = $derived.by(() => {
    if (inputValue.length > 0 && !isServerSearchQuery(inputValue)) {
      const q = foldText(inputValue);
      return sessions.sessions
        .filter(
          (s) =>
            foldText(s.project).includes(q) ||
            foldText(s.display_name ?? "").includes(q) ||
            foldText(sessions.view(s).first_message ?? "").includes(q),
        )
        .slice(0, 10);
    }
    if (!inputValue) {
      return sessions.sessions.slice(0, 10);
    }
    return [];
  });

  // Combined results: server search results once the query is long enough,
  // else recent sessions
  let showSearchResults = $derived(isServerSearchQuery(inputValue));

  // Server search doesn't match project names, so sessions of a matching
  // project are listed after its results, under the same filters.
  let projectMatches = $derived.by(() => {
    if (!showSearchResults) return [];
    const q = foldText(inputValue);
    // As on the server, a value naming one project is not split at its commas.
    const projects = sessions.projects.some((p) => p.name === project)
      ? [project]
      : project.split(",").map((name) => name.trim()).filter(Boolean);
    const { range } = searchStore;
    const dates = range.mode === "relative" && range.days === 0 ? null : resolveRange(range);
    const listed = new Set(searchStore.results.map((r) => r.session_id));
    return sessions.sessions
      .filter((s) => {
        if (listed.has(s.id) || !foldText(s.project).includes(q)) return false;
        if (projects.length && !projects.includes(s.project)) return false;
        if (!dates) return true;
        // As on the server, a session is in range if its activity overlaps it.
        const first = s.started_at ?? s.created_at;
        return (
          localDateStr(new Date(first)) <= dates.to &&
          localDateStr(new Date(s.ended_at ?? first)) >= dates.from
        );
      })
      .slice(0, 10);
  });

  // A bounded Full text search sends the browser timezone. A server known to
  // predate local-day filtering ignores it and filters by UTC; the search still
  // runs, so only warn. An unknown version (not yet loaded) stays quiet.
  let utcDateFilter = $derived(
    showSearchResults &&
      searchStore.mode === "fulltext" &&
      !(searchStore.range.mode === "relative" && searchStore.range.days === 0) &&
      sync.serverVersion !== null &&
      !supportsLocalDateSearch(sync.serverVersion.api_version),
  );

  // A Full text search with more matches than it loaded ends in a row that
  // loads the next page. It is a grid row after the results, so selection
  // reaches it by arrow keys or the pointer like any result.
  function isMoreRowShown(): boolean {
    return showSearchResults && areResultsListed() && searchStore.next > 0;
  }
  let hasMore = $derived(isMoreRowShown());
  let moreIndex = $derived(searchStore.results.length);
  let projectStart = $derived(searchStore.results.length + (hasMore ? 1 : 0));

  let totalItems = $derived(
    showSearchResults
      ? (searchStore.isSearching ? 0 : projectStart + projectMatches.length)
      : recentSessions.length,
  );

  // Whether the results grid is on screen; the input names it only then.
  // Key handling reads it fresh through areResultsListed().
  function areResultsListed(): boolean {
    return showSearchResults
      ? !searchStore.isSearching &&
          !searchStore.error &&
          searchStore.results.length + projectMatches.length > 0
      : recentSessions.length > 0;
  }
  let resultsListed = $derived(areResultsListed());

  // Rows of a search have a copy cell, except the more row.
  function hasCopyCell(row: number): boolean {
    return (
      showSearchResults &&
      row >= 0 &&
      row < totalItems &&
      !(isMoreRowShown() && row === moreIndex)
    );
  }
  let activeColumn = $derived<0 | 1>(
    selectedColumn === 1 && resultsListed && hasCopyCell(selectedIndex) ? 1 : 0,
  );

  // A shorter result list can leave the selection past its end; keep it on
  // a row that exists so the input's active cell and Enter still work.
  $effect.pre(() => {
    const last = Math.max(totalItems - 1, 0);
    if (selectedIndex > last) selectedIndex = last;
  });

  function cellId(row: number, column: 0 | 1): string {
    return `${uid}-cell-${row}-${column}`;
  }

  function handleInput(e: Event) {
    const target = e.target as HTMLInputElement;
    inputValue = target.value;
    selectedIndex = 0;
    selectedColumn = 0;

    if (isServerSearchQuery(inputValue)) {
      searchStore.search(inputValue, project);
    } else {
      searchStore.clear();
    }
  }

  // Starts over, as a fresh open would: no query, the sidebar's project, and
  // the default sort and date range.
  function clearSearch() {
    inputValue = "";
    project = sessions.filters.project;
    selectedIndex = 0;
    selectedColumn = 0;
    searchStore.clear();
    searchStore.resetSort();
    searchStore.resetRange();
    inputRef?.focus();
  }

  // Result rows form a grid the input controls (the ARIA combobox pattern):
  // focus stays in the input, and arrows move the active cell. Column 0
  // opens the result; column 1, in a search, copies its session ID.
  function handleKeydown(e: KeyboardEvent) {
    // While a search runs, the store still holds the previous results, which
    // are not shown; arrows and Enter must not act on those hidden rows.
    const listed = areResultsListed();
    if ((e.key === "ArrowDown" || e.key === "ArrowUp" || e.key === "Enter") && !listed) {
      e.preventDefault();
    } else if (e.key === "ArrowDown") {
      e.preventDefault();
      selectedIndex = Math.max(0, Math.min(selectedIndex + 1, totalItems - 1));
      // The more row has one cell. A copy-cell column carried onto it would
      // return, once its rows load, on the first new result's copy cell.
      if (isMoreRowShown() && selectedIndex === moreIndex) selectedColumn = 0;
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      selectedIndex = Math.max(selectedIndex - 1, 0);
    } else if (
      e.key === "ArrowRight" &&
      activeColumn === 0 &&
      listed &&
      hasCopyCell(selectedIndex)
    ) {
      // Only past the end of the text, so the caret still moves within it.
      const input = e.currentTarget as HTMLInputElement;
      const end = input.value.length;
      if (input.selectionStart === end && input.selectionEnd === end) {
        e.preventDefault();
        selectedColumn = 1;
      }
    } else if (e.key === "ArrowLeft" && activeColumn === 1) {
      e.preventDefault();
      selectedColumn = 0;
    } else if (e.key === "Enter") {
      e.preventDefault();
      if (activeColumn === 1) {
        document
          .getElementById(cellId(selectedIndex, 1))
          ?.querySelector<HTMLElement>('[role="button"]')
          ?.click();
      } else {
        selectCurrent();
      }
    }
  }

  // The copy control inside a cell stays out of the tab order, like the
  // cells themselves: the input drives the grid.
  function untabbable(cell: HTMLElement) {
    const button = cell.querySelector<HTMLElement>('[role="button"]');
    if (button) button.tabIndex = -1;
  }

  // The range picker claims Escape at document level. Handle the outer
  // palette at window level so one keypress dismisses only the top layer.
  function handleEscape(e: KeyboardEvent) {
    if (e.key === "Escape" && !ignoreShortcut(e)) {
      e.preventDefault();
      e.stopPropagation();
      close();
    }
  }

  // Selects the more row's single cell before loading, so a click without a
  // hover still lands on the first new result's open cell.
  function loadMore() {
    selectedIndex = moreIndex;
    selectedColumn = 0;
    void searchStore.loadMore();
  }

  function selectCurrent() {
    if (showSearchResults && searchStore.isSearching) return;
    if (showSearchResults) {
      if (isMoreRowShown() && selectedIndex === moreIndex) {
        loadMore();
        return;
      }
      const result = searchStore.results[selectedIndex];
      if (result) {
        selectSearchResult(result);
        return;
      }
    }
    const session = showSearchResults
      ? projectMatches[selectedIndex - projectStart]
      : recentSessions[selectedIndex];
    if (session) {
      selectSession(session, selectedIndex);
    }
  }

  // Route-first: commit the URL and let App's deep-link effect own
  // selection and hydration, exactly as a direct deep link does.
  // Selecting through the sessions store before the route commits
  // starts hydration under the old route, where it can be cancelled
  // or lost (#1190).
  function selectSession(s: Session, row: number) {
    retainSelection(row);
    router.navigateToSession(s.id);
    close();
  }

  function selectSearchResult(r: PaletteSearchResult) {
    retainSelection(searchStore.results.indexOf(r));
    router.navigateToSession(r.session_id);
    if (r.ordinal !== -1) {
      ui.scrollToOrdinal(r.ordinal, r.session_id);
    } else {
      // Name-only match: clear any stale selection/scroll state so the
      // previously highlighted ordinal is not left active.
      ui.clearScrollState();
    }
    close();
  }

  function retainSelection(index: number) {
    retainOnClose = { query: inputValue, project, selectedIndex: Math.max(index, 0) };
  }

  function close() {
    inputValue = "";
    ui.activeModal = null;
  }

  // A click event targets the common ancestor of its mousedown and mouseup, so a
  // drag crossing the palette edge (selecting the query text, say) targets the
  // overlay. Dismiss only when press and release both land on the overlay.
  let pressedOverlay = false;

  function isOverlay(e: MouseEvent) {
    return (e.target as HTMLElement).classList.contains("palette-overlay");
  }

  function handleOverlayMousedown(e: MouseEvent) {
    pressedOverlay = isOverlay(e);
  }

  function handleOverlayMouseup(e: MouseEvent) {
    const pressed = pressedOverlay;
    pressedOverlay = false;
    if (pressed && isOverlay(e)) {
      close();
    }
  }

  $effect(() => {
    if (inputRef) {
      inputRef.focus();
      if (untrack(() => inputValue)) {
        inputRef.select();
      }
    }
  });

  $effect(() => {
    const _idx = selectedIndex;
    tick().then(() => {
      const el = document.querySelector(
        ".palette-results .palette-item.selected",
      );
      if (el) el.scrollIntoView({ block: "nearest" });
    });
  });
</script>

<svelte:window onkeydown={handleEscape} />

<!-- A snippet is one line, so it starts near its first match to keep it in view. -->
{#snippet snippetText(result: PaletteSearchResult)}
  {#if result.snippetFormat !== "plain-text" && /<mark>/i.test(result.snippet)}
    {@const mark = result.snippet.search(/<mark>/i)}
    {@html sanitizeSnippet(shortenLeadIn(result.snippet.slice(0, mark)) + result.snippet.slice(mark))}
  {:else}
    <!-- Backends without match markers get the query words emphasized here. -->
    {@const segments = highlightTerms(result.snippet, inputValue)}
    {#each segments as segment, i}{#if segment.match}<mark>{segment.text}</mark>{:else}{i === 0 && segments.length > 1 ? shortenLeadIn(segment.text) : segment.text}{/if}{/each}
  {/if}
{/snippet}

<!-- Marks why a project name matched. A match past the usual cut moves to the
     front so it stays visible. -->
{#snippet matchedProject(name: string)}
  {@const match = createOccurrenceMatcher(inputValue)(prepareSearchText(name))[0]}
  {#if match}
    {@const from = match.end < 20 ? 0 : match.start}
    {@const lead = from ? "…" : ""}
    {@const start = lead.length + match.start - from}
    {@const end = lead.length + match.end - from}
    {@const shown = truncate(lead + name.slice(from), Math.max(20, end + 1))}
    {shown.slice(0, start)}<mark>{shown.slice(start, end)}</mark>{shown.slice(end)}
  {:else}
    {truncate(name, 20)}
  {/if}
{/snippet}

<!-- Shows the eight characters after any agent prefix and copies the canonical
     ID; the indent scrolls the prefix out of view. -->
{#snippet copyCell(sessionId: string, agent: string, row: number)}
  {@const displayId = stripIdPrefix(sessionId, agent)}
  <div
    role="gridcell"
    id={cellId(row, 1)}
    tabindex="-1"
    class="item-id"
    class:active={row === selectedIndex && activeColumn === 1}
    aria-selected={row === selectedIndex && activeColumn === 1}
    aria-label={m.command_palette_copy_session_id_value({ id: sessionId })}
    style:--id-prefix="{sessionId.length - displayId.length}ch"
    onmousedown={(e) => e.preventDefault()}
    onmouseenter={() => (selectedIndex = row)}
    {@attach untabbable}
  >
    <CopyValue
      value={sessionId}
      label={m.command_palette_copy_session_id()}
      ariaLabel={m.command_palette_copy_session_id_value({ id: sessionId })}
      copiedLabel={m.common_copied()}
      failedLabel={m.common_copy_failed()}
    />
  </div>
{/snippet}

{#snippet sessionRow(session: Session, row: number, inSearch: boolean)}
  {@const preview = session.display_name ?? normalizeMessagePreview(sessions.view(session).first_message)}
  <div class="palette-row" role="row">
    <button
      type="button"
      role="gridcell"
      id={cellId(row, 0)}
      tabindex="-1"
      class="palette-item"
      class:has-copy={inSearch}
      class:selected={row === selectedIndex}
      aria-selected={row === selectedIndex && activeColumn === 0}
      onmousedown={(e) => e.preventDefault()}
      onclick={() => selectSession(session, row)}
      onmouseenter={() => {
        selectedIndex = row;
        selectedColumn = 0;
      }}
    >
      <span class="item-body">
        <span class="item-name">{preview
          ? truncate(preview, 60)
          : session.project}</span>
      </span>
      <span class="item-agent" style:--agent-ink={agentInk(session.agent)}>{agentLabel(session.agent, session.agent_label)}</span>
      {#if inSearch}
        <span class="item-meta search-meta">
          <span class="item-project">{@render matchedProject(session.project)}</span>
          <span class="item-date">{'\u00a0· '}{formatRelativeTime(session.ended_at ?? session.started_at, ui.alwaysShowYear)}</span>
        </span>
      {:else}
        <span class="item-meta">
          {formatRelativeTime(session.ended_at ?? session.started_at, ui.alwaysShowYear)}
        </span>
      {/if}
    </button>
    {#if inSearch}{@render copyCell(session.id, session.agent, row)}{/if}
  </div>
{/snippet}

<!-- The backdrop: a press that starts and ends on it closes the palette;
     keyboard users close it with Escape (handled on the window). -->
<div
  class="palette-overlay"
  role="presentation"
  onmousedown={handleOverlayMousedown}
  onmouseup={handleOverlayMouseup}
>
  <!-- trapFocus keeps Tab inside the modal and restores focus on close. -->
  <div
    class="palette"
    bind:this={paletteEl}
    role="dialog"
    aria-modal="true"
    aria-label={m.command_palette_dialog_label()}
    tabindex="-1"
    {@attach trapFocus}
  >
    <div class="palette-input-wrap" use:protectFindInput={composition}>
      <SearchIcon class="search-icon" size="14" strokeWidth="2" aria-hidden="true" />
      <input
        bind:this={inputRef}
        type="text"
        class="palette-input"
        role="combobox" /* kit-ui-check-ignore: the ARIA combobox pattern for a search launcher; kit-ui dropdowns pick a value instead. */
        aria-label={m.command_palette_input_label()}
        aria-autocomplete="list"
        aria-haspopup="grid"
        aria-expanded={resultsListed}
        aria-controls={resultsListed ? gridId : undefined}
        aria-activedescendant={resultsListed && selectedIndex >= 0
          ? cellId(selectedIndex, activeColumn)
          : undefined}
        placeholder={m.command_palette_placeholder()}
        value={inputValue}
        oninput={handleInput}
        onkeydown={handleKeydown}
      />
      {#if inputValue}
        <IconButton
          size="sm"
          ariaLabel={m.command_palette_clear_search()}
          onclick={clearSearch}
        >
          <EraserIcon size="14" aria-hidden="true" />
        </IconButton>
      {/if}
      <KbdBadge keys={["Esc"]} joiner="compact" ariaLabel="Escape" />
    </div>

    <div class="palette-controls">
      <SegmentedControl
        options={searchModeOptions}
        value={searchStore.mode}
        onchange={(value) => {
          searchStore.setMode(value as SearchMode);
          selectedIndex = 0;
          selectedColumn = 0;
        }}
        ariaLabel={m.command_palette_search_mode_label()}
      />
      {#if showSearchResults}
        <ProjectTypeahead
          projects={sessions.projects}
          value={project}
          onselect={(value) => {
            project = value;
            searchStore.search(inputValue, project);
            selectedIndex = 0;
            selectedColumn = 0;
          }}
        />
        <RangePicker
          selection={searchStore.range}
          onSelect={(selection) => {
            searchStore.setRange(selection);
            selectedIndex = 0;
            selectedColumn = 0;
          }}
          align="right"
        />
      {/if}
      {#if showSearchResults && searchStore.mode === "fulltext"}
        <div class="palette-sort">
          <button
            type="button"
            class="sort-btn"
            class:active={searchStore.sort === "relevance"}
            aria-pressed={searchStore.sort === "relevance"}
            onmousedown={(e: MouseEvent) => e.preventDefault()}
            onclick={() => { searchStore.setSort("relevance"); selectedIndex = 0; selectedColumn = 0; }}
          >{m.command_palette_relevance()}</button>
          <button
            type="button"
            class="sort-btn"
            class:active={searchStore.sort === "recency"}
            aria-pressed={searchStore.sort === "recency"}
            onmousedown={(e: MouseEvent) => e.preventDefault()}
            onclick={() => { searchStore.setSort("recency"); selectedIndex = 0; selectedColumn = 0; }}
          >{m.command_palette_recency()}</button>
        </div>
      {/if}
      {#if searchStore.mode !== "fulltext" && !searchStore.error}
        <a class="palette-server-settings" href="https://agentsview.io/docs/semantic-search/#named-embeddings-servers" target="_blank" rel="noreferrer">{m.command_palette_semantic_setup_local_link()}</a>
      {/if}
    </div>

    {#if utcDateFilter}
      <div class="palette-date-note">
        <StateNotice role="status" description={m.command_palette_local_date_unsupported()} />
      </div>
    {/if}

    <!-- Always mounted and outside the busy results, so screen readers
         announce "Searching..." when the text appears. -->
    <div class="kit-sr-only palette-search-status" role="status">
      {showSearchResults && (searchStore.isSearching || searchStore.isLoadingMore)
        ? m.command_palette_searching()
        : ""}
    </div>

    <div
      class="palette-results"
      aria-busy={showSearchResults && searchStore.isSearching}
      {@attach overlayScrollbars({ axis: "y", host: paletteEl })}
    >
      {#if showSearchResults}
        {#if searchStore.isSearching}
          <!-- Placeholder rows shaped like results keep the palette at a
               result-list size instead of a large empty box. -->
          <div class="palette-loading" aria-hidden="true">
            {#each SKELETON_ROWS as row, i (i)}
              <div class="skeleton-row" aria-hidden="true">
                <span class="skeleton-body">
                  <span class="skeleton-bar" style:width="{row.title}%"></span>
                  <span class="skeleton-bar skeleton-snippet" style:width="{row.snippet}%"></span>
                </span>
                <span class="skeleton-bar skeleton-meta"></span>
                <span class="skeleton-bar skeleton-id"></span>
              </div>
            {/each}
          </div>
        {:else if searchStore.error?.kind === "semantic-unavailable"}
          <SemanticSetupHelp
            onResolved={() => searchStore.retry()}
            searchDetail={searchStore.error.detail}
          />
        {:else if searchStore.error}
          <div class="palette-error" role="alert">
            {#if searchStore.error.kind === "timeout"}
              <strong>{m.command_palette_search_timeout_title()}</strong>
              <span>{m.command_palette_search_timeout_detail()}</span>
            {:else}
              <strong>{m.command_palette_search_error()}</strong>
              <span>{searchStore.error.detail ?? m.command_palette_search_failed()}</span>
            {/if}
            <div class="palette-error-action">
              <Button
                size="sm"
                tone="info"
                surface="soft"
                label={m.shared_retry()}
                onclick={() => {
                  inputRef?.focus();
                  selectedIndex = 0;
                  selectedColumn = 0;
                  searchStore.retry();
                }}
              />
            </div>
          </div>
        {:else if searchStore.results.length + projectMatches.length === 0}
          <EmptyState
            align="top"
            class="palette-empty"
            title={m.command_palette_no_results()}
            description={m.command_palette_no_results_hint()}
          />
        {:else}
          <!-- Cells are virtual-focus targets of the input (aria-activedescendant),
               so they stay out of the tab order and keep focus in the input
               when pressed. -->
          <div role="grid" id={gridId} aria-label={m.command_palette_search_results()}>
            {#each searchStore.results as result, i}
              <div class="palette-row" role="row">
                <button
                  type="button"
                  role="gridcell"
                  id={cellId(i, 0)}
                  tabindex="-1"
                  class="palette-item has-copy"
                  class:selected={i === selectedIndex}
                  aria-selected={i === selectedIndex && activeColumn === 0}
                  onmousedown={(e) => e.preventDefault()}
                  onclick={() => selectSearchResult(result)}
                  onmouseenter={() => {
                    selectedIndex = i;
                    selectedColumn = 0;
                  }}
                >
                  <span class="item-body">
                    {#if result.name}
                      <span class="item-name">{truncate(result.name, 60)}</span>
                    {/if}
                    {#if result.snippet && result.snippet.replace(/<\/?mark>/g, '') !== result.name}
                      <span class="item-snippet">
                        {@render snippetText(result)}
                      </span>
                    {/if}
                  </span>
                  <span class="item-agent" style:--agent-ink={agentInk(result.agent)}>{agentLabel(result.agent)}</span>
                  <span class="item-meta search-meta">
                    <span class="item-project">{truncate(result.project, 20)}</span>
                    {#if result.timestamp}<span class="item-date">{'\u00a0· '}{formatRelativeTime(result.timestamp, ui.alwaysShowYear)}</span>{/if}
                  </span>
                </button>
                {@render copyCell(result.session_id, result.agent, i)}
              </div>
            {/each}
            {#if hasMore}
              {@const moreSelected = selectedIndex === moreIndex}
              <div class="palette-row" role="row">
                <button
                  type="button"
                  role="gridcell"
                  id={cellId(moreIndex, 0)}
                  tabindex="-1"
                  class="palette-item palette-more"
                  class:selected={moreSelected}
                  aria-selected={moreSelected}
                  aria-disabled={searchStore.isLoadingMore}
                  onmousedown={(e) => e.preventDefault()}
                  onclick={loadMore}
                  onmouseenter={() => {
                    selectedIndex = moreIndex;
                    selectedColumn = 0;
                  }}
                >
                  {#if searchStore.isLoadingMore}
                    {m.command_palette_searching()}
                  {:else if searchStore.moreFailed}
                    {m.command_palette_search_failed()}
                  {:else}
                    {m.command_palette_show_more()}
                  {/if}
                </button>
              </div>
            {/if}
            {#each projectMatches as session, i (session.id)}
              {@render sessionRow(session, projectStart + i, true)}
            {/each}
          </div>
        {/if}
      {:else}
        <div class="palette-section-label" id="{uid}-recent-label">{m.command_palette_recent_sessions()}</div>
        {#if recentSessions.length > 0}
          <div role="grid" id={gridId} aria-labelledby="{uid}-recent-label">
            {#each recentSessions as session, i}
              {@render sessionRow(session, i, false)}
            {/each}
          </div>
        {/if}
      {/if}
      {#if showSearchResults && !searchStore.isSearching && !searchStore.error && searchStore.mode === "fulltext"}
        <div class="meaning-hint"><SearchByMeaningControl status={hintStatus} hint onchange={() => { hintStatus = null; searchStore.setMode("semantic"); }} /></div>
      {/if}
    </div>
  </div>
</div>

<style>
  .meaning-hint { padding: 8px 16px; }
  .palette-date-note {
    padding: 6px 14px;
    border-bottom: 1px solid var(--border-default);
    font-size: 12px;
  }
  .palette-date-note :global(.state-notice__body) { font-size: 12px; }
  .palette-overlay {
    position: fixed;
    /* kit-ui-check-ignore: top-aligned command-palette overlay with palette-owned focus handling; kit-ui Modal's centered dialog chrome does not apply — adopting kit-ui CommandPalette wholesale is tracked as a follow-up */
    inset: 0;
    background: var(--overlay-bg);
    display: flex;
    /* The palette sizes to its content (up to its max height) instead of
       stretching, so short states stay short. */
    align-items: flex-start;
    justify-content: center;
    padding-top: 14vh;
    z-index: var(--z-overlay);
  }

  .palette {
    width: min(720px, calc(100vw - 32px));
    max-height: min(560px, 72vh);
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-lg);
    box-shadow: var(--shadow-lg);
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }

  .palette-input-wrap {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 10px 14px;
    border-bottom: 1px solid var(--border-default);
  }

  :global(.search-icon) {
    flex-shrink: 0;
    color: var(--text-muted);
  }

  .palette-input {
    flex: 1;
    background: none;
    border: none;
    font-size: 14px;
    color: var(--text-primary);
    outline: none;
  }

  .palette-input::placeholder {
    color: var(--text-muted);
  }

  /* Rows vary in height, so the list cannot always end on a whole row.
     A short fade marks the cut row as "more below"; the matching bottom
     padding lets the real last row scroll fully clear of the fade, and
     scroll-padding keeps keyboard selection out of it. */
  .palette-results {
    --palette-fade: 28px;
    /* The eight-character ID box with its copy icon showing (touch screens
       and the keyboard-selected cell). */
    --palette-id-width: 90px;
    overflow-y: auto;
    flex: 1;
    padding: 4px 0 var(--palette-fade);
    scroll-padding-bottom: var(--palette-fade);
    mask-image: linear-gradient(
      to bottom,
      #000 calc(100% - var(--palette-fade)),
      transparent
    );
  }

  .palette-controls {
    --kit-control-font-size: 12px;
    --typeahead-min-width: 120px;
    --typeahead-max-width: 120px;
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 6px 14px;
    border-bottom: 1px solid var(--border-default);
  }

  /* The project filter takes the date filter's field chrome (white
     surface, default edge, primary ink, same height), so the two filters
     read as the same kind of enabled control. kit-ui's grey raised
     trigger made the project filter look unavailable beside it. */
  .palette-controls {
    --typeahead-control-height: 28px;
    --typeahead-control-font-size: var(--font-size-sm);
  }

  .palette-controls :global(.kit-typeahead__trigger:not(:disabled)) {
    background: var(--bg-surface);
    border-radius: var(--radius-md);
    color: var(--text-primary);
  }

  .palette-controls :global(.kit-typeahead__trigger:not(:disabled):not(:focus)) {
    border-color: var(--border-default);
  }

  .palette-controls :global(.kit-typeahead__trigger:not(:disabled):hover) {
    background: var(--bg-surface-hover);
  }

  .palette-section-label {
    padding: 6px 14px 4px;
    font-size: 10px;
    font-weight: 600;
    color: var(--text-muted);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }

  /* The copy-ID cell is a sibling of the result cell, laid over the
     gutter the result reserves for it, so the row reads as one line. */
  .palette-row {
    position: relative;
  }

  /* Metadata sits on the title baseline instead of floating between the
     title and the snippet. */
  .palette-item {
    display: flex;
    align-items: flex-start;
    gap: var(--space-4);
    width: 100%;
    padding: 7px 14px;
    text-align: left;
    font-size: 13px;
    color: var(--text-primary);
    transition: background 0.05s;
  }

  .palette-item.has-copy {
    padding-right: calc(14px + var(--palette-id-width) + var(--space-4));
  }

  .palette-more {
    font-size: 12.5px;
    color: var(--text-secondary);
  }

:global(:root.dark) .item-snippet :global(mark),
  :global(:root.dark) .item-project mark {
    background: color-mix(in srgb, var(--accent-amber) 35%, transparent);
    color: var(--text-primary);
  }

  :global(:root.dark) .palette-item.selected {
    --selected-result-tint: 16%;
  }

  /* Muted ink sits just under 4.5:1 on the stronger dark selection tint. */
  :global(:root.dark) .palette-item.selected .item-snippet {
    color: var(--text-secondary);
  }

  .palette-row:hover .palette-item:not(.selected) {
    background: var(--bg-surface-hover);
  }

  .palette-item.selected {
    background: color-mix(in srgb, var(--accent-blue) var(--selected-result-tint, 9%), var(--bg-surface));
    box-shadow: inset 3px 0 0 var(--accent-blue);
    /* Square the stripe's edge so the bar stays straight. */
    border-start-start-radius: 0;
    border-end-start-radius: 0;
  }

  /* The agent is named in its color, as in the sidebar, instead of an
     unlabeled dot. A touch of the text color keeps it legible. */
  .item-agent {
    flex-shrink: 0;
    padding-top: 2px;
    font-size: 12px;
    font-weight: 500;
    color: color-mix(in srgb, var(--agent-ink, var(--text-muted)) 82%, var(--text-primary));
    white-space: nowrap;
  }

  .item-body {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 1px;
  }

  .item-name {
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    font-size: 13px;
    font-weight: 500;
    color: var(--text-primary);
  }

  .item-snippet {
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    font-size: 12.5px;
    /* Muted so the result titles carry the list; matches stay highlighted. */
    color: var(--text-muted);
  }

  .item-meta {
    font-size: 12px;
    color: var(--text-secondary);
    white-space: nowrap;
    flex-shrink: 0;
    min-width: 108px;
    padding-top: 2px;
    text-align: right;
    font-variant-numeric: tabular-nums;
  }

  .search-meta {
    display: flex;
    justify-content: flex-end;
  }

  .item-project {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .item-date {
    flex-shrink: 0;
  }

  /* Laid out like .palette-item, so rows land about where results will.
     "Searching..." stays for screen readers only; the rows carry the
     state visually. */
  .skeleton-row {
    display: flex;
    align-items: flex-start;
    gap: var(--space-5);
    padding: 9px 14px;
  }

  .skeleton-body {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: var(--space-4);
  }

  .skeleton-bar {
    display: block;
    height: 10px;
    border-radius: 4px;
    background: var(--bg-inset);
    animation: palette-skeleton-pulse 1.6s ease-in-out infinite alternate;
  }

  :global(:root.dark) .skeleton-bar {
    background: color-mix(in srgb, var(--text-primary) 8%, var(--bg-surface));
  }

  .skeleton-snippet {
    height: 8px;
  }

  .skeleton-meta {
    flex-shrink: 0;
    width: 108px;
  }

  .skeleton-id {
    flex-shrink: 0;
    width: 56px;
  }

  @keyframes palette-skeleton-pulse {
    from {
      opacity: 1;
    }
    to {
      opacity: 0.45;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .skeleton-bar {
      animation: none;
    }
  }

  /* The meaning-search hint follows, so kit-ui's page-sized top gap is too big. */
  :global(.kit-empty-state.palette-empty) {
    padding: var(--space-6) var(--space-4);
  }

  .palette-error {
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 16px;
    text-align: center;
    color: var(--text-muted);
    font-size: 13px;
  }

  .palette-error strong {
    color: var(--text-primary);
  }

  .palette-error-action {
    display: flex;
    justify-content: center;
    margin-top: 8px;
  }

  .palette-server-settings {
    font-size: 11px;
    color: var(--text-secondary);
  }

  /* Matches the shared segmented-control look: an inset track with a
     raised selected option. */
  .palette-sort {
    display: flex;
    gap: 2px;
    margin-left: auto;
    padding: 2px;
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }

  .sort-btn {
    min-height: 24px;
    padding: 3px 10px;
    font-size: 12px;
    border: none;
    border-radius: var(--radius-sm);
    background: none;
    color: var(--text-muted);
    cursor: pointer;
    font-family: var(--font-sans);
    font-weight: 500;
  }

  .sort-btn:hover:not(.active) {
    color: var(--text-secondary);
  }

  .sort-btn.active {
    background: var(--selected-strong-bg);
    box-shadow: var(--selected-strong-edge);
    color: var(--text-primary);
    font-weight: var(--selected-strong-weight);
  }

  .item-snippet :global(mark),
  .item-project mark {
    padding: 0 1px;
    border-radius: 2px;
    background: color-mix(in srgb, var(--accent-amber) 26%, transparent);
    color: var(--text-primary);
  }

  .item-id {
    position: absolute;
    top: 5px;
    right: 14px;
    display: flex;
    justify-content: flex-end;
    min-width: var(--palette-id-width);
  }

  .item-id :global(.kit-copy-value__value) {
    max-width: 8ch;
    text-overflow: clip;
    text-indent: calc(-1 * var(--id-prefix, 0ch));
  }

  .item-id.active :global(.kit-copy-value) {
    background: var(--bg-surface-hover);
  }

  .item-id.active :global(.kit-copy-value__icon) {
    visibility: visible;
  }

  /* Phones: the agent, metadata, and ID would leave the title and snippet
     no room, so each result wraps. The title and snippet take the first
     line; the agent and metadata shorten beside the ID on the second. */
  .palette-results {
    container-type: inline-size;
  }

  @container (max-width: 520px) {
    .skeleton-meta {
      width: 64px;
    }

    .skeleton-id {
      display: none;
    }

    .palette-item {
      flex-wrap: wrap;
      row-gap: 2px;
    }

    .item-body {
      flex: 1 0 100%;
    }

    .item-agent {
      flex: 0 1 auto;
      min-width: 0;
      max-width: 40%;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .item-meta {
      flex: 1 1 auto;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      text-align: left;
    }

    /* The ID moves to the second line, beside the agent and metadata. */
    .palette-item.has-copy {
      padding-right: 14px;
    }

    .palette-item.has-copy .item-meta {
      margin-right: calc(var(--palette-id-width) + var(--space-4));
    }

    .item-id {
      top: auto;
      bottom: 7px;
    }

    .search-meta {
      justify-content: flex-start;
    }
  }
</style>
