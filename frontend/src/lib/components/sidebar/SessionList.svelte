<script lang="ts">
  import { onDestroy, onMount, tick, untrack } from "svelte";
  import { overlayScrollbars } from "@kenn-io/kit-ui";
  import { oneOf } from "../../utils/settings.js";
  import { desktopSetting } from "../../api/desktopPreferences.js";
  import { m } from "../../i18n/index.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { starred } from "../../stores/starred.svelte.js";
  import SessionItem from "./SessionItem.svelte";
  import SessionFilterControl from "../filters/SessionFilterControl.svelte";
  import SidebarToggleButton from "../layout/SidebarToggleButton.svelte";
  import {
    ChevronDownIcon,
    ChevronRightIcon,
    FolderIcon,
    UserRoundIcon,
    UsersRoundIcon,
  } from "../../icons.js";
  import { TrashIcon, CheckIcon } from "../../icons.js";
  import RemovableFilterChip from "../filters/RemovableFilterChip.svelte";
  import { formatCount } from "../../utils/format.js";
  import { agentColor } from "../../utils/agents.js";
  import { registerSessionList } from "../../utils/arrow-target.js";
  import LoadError from "../shared/LoadError.svelte";
  import {
    type DisplayItem,
    type GroupMode,
    ITEM_HEIGHT,
    OVERSCAN,
    STORAGE_KEY_GROUP,
    getLegacyGroupMode,
    adjacentVisibleSessionId,
    buildGroupSections,
    buildDisplayItems,
    computeTotalSize,
    findStart,
    groupPrimary,
    groupSessionCount,
    subagentDescendantMatcher,
    selectPrimaryId,
  } from "./session-list-utils.js";

  let containerRef: HTMLDivElement | undefined = $state(undefined);
  let listFrameRef: HTMLDivElement | undefined = $state(undefined);
  let scrollTop = $state(0);
  // Suppress infinite-scroll loadMore() at the offset landed by programmatic
  // reveal of an appended deep-linked session so pagination does not insert
  // newer rows above it and push it off screen before the user scrolls.
  let revealScrollTop: number | null = $state(null);
  let viewportHeight = $state(0);
  let scrollRaf: number | null = $state(null);

  const groupSetting = desktopSetting<GroupMode>(
    "groupMode",
    STORAGE_KEY_GROUP,
    getLegacyGroupMode(),
    oneOf(["none", "agent", "project"]),
  );
  let groupMode: GroupMode = $state(groupSetting.value);
  let manualExpanded: Set<string> = $state(new Set());
  // Start all collapsed when grouping is first enabled.
  let collapseAll = $state(groupSetting.value !== "none");
  // Track which continuation chains are expanded.
  let expandedGroups: Set<string> = $state(new Set());
  let detachSidebar: (() => void) | null = null;
  let listNavigationEpoch = $state(0);

  function navigateVisibleSession(delta: number) {
    listNavigationEpoch++;
    const id = adjacentVisibleSessionId(displayItems, sessions.activeSessionId, delta);
    if (id) sessions.selectSession(id);
  }

  onMount(() => {
    detachSidebar = sessions.attachSidebar();
    const element = containerRef;
    if (!element) return;
    return registerSessionList(element, navigateVisibleSession);
  });

  $effect(() => {
    groupSetting.set(groupMode);
  });

  let groups = $derived.by(() => {
    const all = sessions.groupedSessions;
    if (!starred.filterOnly) return all;
    return all
      .map((g) => {
        const filtered = g.sessions.filter((s) => starred.isStarred(s.id));
        // Recompute primarySessionId so it points to a
        // session that survived the filter, using the same
        // recency rule as buildSessionGroups.
        const primaryStillPresent = filtered.some((s) => s.id === g.primarySessionId);
        return {
          ...g,
          sessions: filtered,
          // Preserve full session list so ancestry helpers
          // can still walk the parent chain correctly.
          allSessions: g.sessions,
          primarySessionId: primaryStillPresent
            ? g.primarySessionId
            : selectPrimaryId(filtered, g.key),
        };
      })
      .filter((g) => g.sessions.length > 0);
  });

  // Build grouped structure when groupMode is not "none".
  let groupSections = $derived.by(() => buildGroupSections(groups, groupMode));

  // Derive effective collapsed set synchronously so the first
  // render is already collapsed (no flicker).
  let collapsed = $derived.by(() => {
    if (groupMode === "none") return new Set<string>();
    if (collapseAll) {
      return new Set(groupSections.map((s) => s.label));
    }
    // Invert: all labels minus the manually expanded ones.
    const all = new Set(groupSections.map((s) => s.label));
    for (const a of manualExpanded) all.delete(a);
    return all;
  });

  // Build flat display items for virtual scrolling.
  let displayItems = $derived.by(() =>
    buildDisplayItems(
      groups,
      groupSections,
      groupMode,
      collapsed,
      expandedGroups,
      ui.alwaysShowYear,
    ),
  );

  // When include_children is enabled the API total includes
  // child/subagent sessions.  The header should show the count of
  // root-level groups the user actually sees in the sidebar.
  let totalCount = $derived(
    starred.filterOnly ? groups.reduce((n, g) => n + g.sessions.length, 0) : sessions.total,
  );
  let totalSize = $derived(computeTotalSize(displayItems));
  let visibleItems = $derived.by(() => {
    if (displayItems.length === 0) return [];
    const start = findStart(displayItems, scrollTop);
    const end = scrollTop + viewportHeight + OVERSCAN * ITEM_HEIGHT;
    const result: typeof displayItems = [];
    for (let i = start; i < displayItems.length; i++) {
      const item = displayItems[i]!;
      if (item.top > end) break;
      result.push(item);
    }
    return result;
  });

  function setGroupMode(mode: GroupMode) {
    groupMode = mode;
    collapseAll = mode !== "none";
    manualExpanded = new Set();
  }

  function toggleGroupByAgent() {
    setGroupMode(groupMode === "agent" ? "none" : "agent");
  }

  function toggleGroupByProject() {
    setGroupMode(groupMode === "project" ? "none" : "project");
  }

  function toggleGroup(label: string) {
    if (collapseAll) {
      collapseAll = false;
      manualExpanded = new Set([label]);
    } else {
      const next = new Set(manualExpanded);
      if (next.has(label)) {
        next.delete(label);
      } else {
        next.add(label);
      }
      manualExpanded = next;
    }
  }

  function toggleChainExpand(groupKey: string) {
    const next = new Set(expandedGroups);
    if (next.has(groupKey)) {
      next.delete(groupKey);
      // When collapsing a parent, also remove sub-group keys.
      if (!groupKey.includes(":")) {
        next.delete(`subagent:${groupKey}`);
        next.delete(`team:${groupKey}`);
      }
    } else {
      next.add(groupKey);
      // When expanding a parent, auto-expand sub-groups.
      if (!groupKey.includes(":")) {
        next.add(`subagent:${groupKey}`);
        next.add(`team:${groupKey}`);
      }
    }
    expandedGroups = next;
  }

  function sessionForItem(item: DisplayItem) {
    if (item.type !== "session") return undefined;
    if (item.isChild) return item.session;
    return (
      item.group?.sessions.find((s) => s.id === item.group!.primarySessionId) ??
      item.group?.sessions[0]
    );
  }

  function needsVisibleHydration(item: DisplayItem): boolean {
    const session = sessionForItem(item);
    if (!session?.is_index_only || sessions.details.has(session.id)) return false;
    return !session.display_name;
  }

  function hydrationIdsForItems(items: DisplayItem[]): string[] {
    const ids: string[] = [];
    const seen = new Set<string>();
    for (const item of items) {
      if (!needsVisibleHydration(item)) continue;
      const id = sessionForItem(item)?.id;
      if (!id || seen.has(id)) continue;
      seen.add(id);
      ids.push(id);
    }
    return ids;
  }

  let pendingHydrationIds = $derived(hydrationIdsForItems(visibleItems));
  let sidebarLoaded = $derived(sessions.sidebarIndexVersion > 0 && !sessions.loading);
  let visibleHydrated = $derived(sidebarLoaded && pendingHydrationIds.length === 0);

  function requestHydration(ids: string[], version: number) {
    if (ids.length === 0) return;
    void sessions.hydrateVisibleSessions(ids, version);
  }

  $effect(() => {
    if (!containerRef) return;
    void ui.sidebarOpen;
    viewportHeight = containerRef.clientHeight;
    const ro = new ResizeObserver(() => {
      if (!containerRef) return;
      viewportHeight = containerRef.clientHeight;
    });
    ro.observe(containerRef);
    return () => ro.disconnect();
  });

  // A refresh releases the left-out rows of closed conversations.
  $effect(() => {
    sessions.expandedGroups = expandedGroups;
    return () => (sessions.expandedGroups = new Set());
  });

  let prevRevealedId: string | null = null;

  // The rows a read adds can push a selected left-out session out of view, so
  // let the reveal effect scroll to it again.
  function readTree(rootId: string, runs: string[][], activeId: string | null) {
    void sessions.loadTree(rootId);
    if (sessions.treeLoading && runs.some((run) => run.indexOf(activeId ?? "") > 0)) {
      prevRevealedId = null;
    }
  }

  // Read a shortened conversation once it is open or holds the selected session.
  // Declared before the reveal effect, which waits for the read.
  $effect(() => {
    // Retry can publish identical rows, so follow the list version too.
    void sessions.sidebarIndexVersion;
    const activeId = sessions.activeSessionId;
    for (const group of groups) {
      const open = expandedGroups.has(group.key);
      for (const s of group.sessions) {
        const runs = s.omitted_runs;
        if (!runs) continue;
        if (open || sessions.unlinked(runs, activeId)) {
          untrack(() => readTree(s.id, runs, activeId));
        }
      }
    }
  });

  // Scroll to the active session when it changes (e.g. from
  // the command palette or a direct deep link). Expands
  // collapsed groups and scrolls the item into view. Waits
  // for an in-flight sidebar load and re-runs once the first
  // sidebar index lands so a single-row deep-link fetch does
  // not latch scrollTop = 0 before the full list arrives.
  // Ignores later displayItems rebuilds so collapsing a group
  // containing the active session stays collapsed.
  let prevRevealedIndexed = false;
  $effect(() => {
    const activeId = sessions.activeSessionId;
    if (!activeId) {
      prevRevealedId = null;
      prevRevealedIndexed = false;
      revealScrollTop = null;
      return;
    }
    const indexed = sessions.sidebarIndexVersion > 0;
    // Checked before the marker, so a finished read reruns this effect.
    if (sessions.loading || sessions.treeLoading) return;
    if (activeId === prevRevealedId && (prevRevealedIndexed || !indexed)) {
      return;
    }
    if (!containerRef || !ui.sidebarOpen) return;
    // Track viewportHeight so reopening or resizing from 0px re-runs reveal,
    // while checking the live DOM height so a hidden display:none container
    // never latches prevRevealedId or desyncs virtual scrollTop.
    void viewportHeight;
    const clientHeight = containerRef.clientHeight;
    if (clientHeight <= 0) return;
    // Read displayItems inside the effect so Svelte tracks
    // it — needed to re-run after a group expansion.
    const items = displayItems;
    // Try to find the exact child row first (when expanded).
    let item = items.find(
      (it) => it.type === "session" && it.isChild && it.session?.id === activeId,
    );
    // Fall back to the parent row only if the active session
    // IS the primary (visible as the root row). If it's a
    // child hidden in a collapsed subgroup, fall through to
    // the auto-expand path below instead.
    if (!item) {
      item = items.find(
        (it) => it.type === "session" && !it.isChild && it.group?.primarySessionId === activeId,
      );
    }
    if (!item) {
      // Session may be hidden in a collapsed group section.
      // Expand it — the effect will re-run when displayItems
      // updates, and prevRevealedId is still unset so the
      // second pass will proceed to scroll.
      if (groupMode !== "none") {
        for (const section of groupSections) {
          const owns = section.groups.some((g) => g.sessions.some((s) => s.id === activeId));
          if (owns && collapsed.has(section.label)) {
            toggleGroup(section.label);
            return;
          }
        }
      }
      // Session may be inside a collapsed continuation chain.
      // Auto-expand the parent group and relevant sub-groups.
      for (const g of groups) {
        const match = g.sessions.find((s) => s.id === activeId);
        if (!match) continue;
        if (match.id === g.primarySessionId) break; // already primary
        // Expand the group and sub-groups only when a key is new.
        const keys = [g.key, `subagent:${g.key}`, `team:${g.key}`];
        if (keys.some((key) => !expandedGroups.has(key))) {
          expandedGroups = new Set([...expandedGroups, ...keys]);
        }
        return;
      }
      return;
    }
    // Item found — mark as revealed so subsequent
    // displayItems rebuilds don't re-trigger.
    prevRevealedId = activeId;
    prevRevealedIndexed = indexed;
    const holdRevealScroll = sessions.isAppendedSession(activeId);
    const itemBottom = item.top + item.height;
    const viewTop = containerRef.scrollTop;
    const viewBottom = viewTop + clientHeight;
    if (item.top >= viewTop && itemBottom <= viewBottom) {
      if (!holdRevealScroll) revealScrollTop = null;
      return;
    }
    const maxTop = Math.max(0, totalSize - clientHeight);
    const nextTop = Math.min(maxTop, Math.max(0, item.top - clientHeight / 2 + item.height / 2));
    scrollToReveal(nextTop, holdRevealScroll);
  });

  // A group opened in the same update can leave the list shorter than the
  // target for a moment, so scroll again once it has grown.
  function scrollToReveal(top: number, hold: boolean) {
    const scroll = () => {
      if (!containerRef) return;
      containerRef.scrollTop = top;
      revealScrollTop = hold ? containerRef.scrollTop : null;
      scrollTop = containerRef.scrollTop;
    };
    scroll();
    if (containerRef!.scrollTop < top) void tick().then(scroll);
  }

  // Explicit keyboard navigation (ArrowDown/ArrowUp or ]/[) releases any
  // appended-session reveal hold, including when already at the loaded tail.
  let lastNavigationEpoch: number | null = null;
  let lastListNavigationEpoch = 0;
  $effect(() => {
    const storeEpoch = sessions.navigationEpoch;
    const listEpoch = listNavigationEpoch;
    if (lastNavigationEpoch === null) {
      lastNavigationEpoch = storeEpoch;
      lastListNavigationEpoch = listEpoch;
      return;
    }
    if (storeEpoch !== lastNavigationEpoch || listEpoch !== lastListNavigationEpoch) {
      lastNavigationEpoch = storeEpoch;
      lastListNavigationEpoch = listEpoch;
      clearRevealScrollHold();
    }
  });

  $effect(() => {
    const version = sessions.sidebarIndexVersion;
    requestHydration(pendingHydrationIds, version);
  });

  $effect(() => {
    if (
      !containerRef ||
      !sessions.nextCursor ||
      sessions.loading ||
      scrollTop <= 0 ||
      viewportHeight <= 0 ||
      totalSize <= viewportHeight ||
      (revealScrollTop !== null && Math.abs(scrollTop - revealScrollTop) <= 1)
    ) {
      return;
    }
    const distanceToBottom = totalSize - (scrollTop + viewportHeight);
    if (distanceToBottom < ITEM_HEIGHT * 30) {
      void sessions.loadMore();
    }
  });

  // Clamp stale scrollTop when count shrinks.
  $effect(() => {
    if (!containerRef) return;
    const maxTop = Math.max(0, totalSize - containerRef.clientHeight);
    if (scrollTop > maxTop) {
      scrollTop = maxTop;
      containerRef.scrollTop = maxTop;
      if (revealScrollTop !== null) revealScrollTop = maxTop;
    }
  });

  let batchDeleting = $state(false);

  let allVisibleSessionIds = $derived.by(() => {
    const ids: string[] = [];
    const seen = new Set<string>();
    for (const item of displayItems) {
      const session = sessionForItem(item);
      if (!session || seen.has(session.id)) continue;
      seen.add(session.id);
      ids.push(session.id);
    }
    return ids;
  });

  let allSelected = $derived(
    allVisibleSessionIds.length > 0 &&
      allVisibleSessionIds.every((id) => sessions.selectedIds.has(id)),
  );
  let visibleSelectedSessionIds = $derived(
    allVisibleSessionIds.filter((id) => sessions.selectedIds.has(id)),
  );

  async function handleBatchDelete() {
    if (batchDeleting) return;
    const ids = visibleSelectedSessionIds;
    if (ids.length === 0) return;
    batchDeleting = true;
    try {
      await sessions.batchDeleteSessions(ids);
    } catch {
      // silently fail
    } finally {
      batchDeleting = false;
    }
  }

  function handleSelectAllVisible() {
    if (allSelected) {
      sessions.clearSelection();
    } else {
      sessions.selectAll(allVisibleSessionIds);
    }
  }

  function clearRevealScrollHold() {
    if (revealScrollTop !== null) revealScrollTop = null;
  }

  $effect(() => {
    const el = containerRef;
    if (!el) return;
    el.addEventListener("wheel", clearRevealScrollHold, { passive: true });
    el.addEventListener("pointerdown", clearRevealScrollHold, { passive: true });
    el.addEventListener("touchmove", clearRevealScrollHold, { passive: true });
    return () => {
      el.removeEventListener("wheel", clearRevealScrollHold);
      el.removeEventListener("pointerdown", clearRevealScrollHold);
      el.removeEventListener("touchmove", clearRevealScrollHold);
    };
  });

  function handleScroll() {
    if (!containerRef) return;
    if (scrollRaf !== null) return;
    scrollRaf = requestAnimationFrame(() => {
      scrollRaf = null;
      if (!containerRef) return;
      const next = containerRef.scrollTop;
      if (revealScrollTop !== null && Math.abs(next - revealScrollTop) > 1) {
        revealScrollTop = null;
      }
      scrollTop = next;
    });
  }

  onDestroy(() => {
    detachSidebar?.();
    detachSidebar = null;
    if (scrollRaf !== null) {
      cancelAnimationFrame(scrollRaf);
      scrollRaf = null;
    }
  });

  // Set by the dashboard's Session length bars or a link; the top bar and a
  // hand-written link can carry only one bound.
  const messageCountLabel = $derived.by(() => {
    const { minMessages: min, maxMessages: max } = sessions.filters;
    if (min > 0 && max > 0) return m.sidebar_message_count_range({ min, max });
    if (min > 0) return m.sidebar_message_count_min({ min });
    if (max > 0) return m.sidebar_message_count_max({ max });
    return "";
  });

  function groupToggleLabel(expanded: boolean, name: string): string {
    return expanded ? m.sidebar_collapse_group({ name }) : m.sidebar_expand_group({ name });
  }
</script>

<div class="session-list-header">
  <span class="session-count">
    {m.sidebar_session_count({
      count: totalCount,
      countLabel: formatCount(totalCount),
    })}
  </span>
  <div class="header-actions">
    {#if sessions.loading || sessions.treeLoading}
      <span class="loading-indicator">{m.sidebar_loading()}</span>
    {/if}
    <button
      class="select-toggle-btn"
      class:active={sessions.selectMode}
      onclick={() => sessions.toggleSelectMode()}
      title={sessions.selectMode ? m.sidebar_exit_multi_select() : m.sidebar_multi_select()}
      aria-label={sessions.selectMode ? m.sidebar_exit_multi_select() : m.sidebar_multi_select()}
    >
      <CheckIcon size="12" strokeWidth="2" aria-hidden="true" />
    </button>
    <SessionFilterControl
      {groupMode}
      onToggleGroupByAgent={toggleGroupByAgent}
      onToggleGroupByProject={toggleGroupByProject}
      onClearGroupMode={() => setGroupMode("none")}
      onClearExtra={() => sessions.setTerminationFilter("")}
      extraSections={statusFilterSection}
    />
    {#if !ui.isMobileViewport}
      <SidebarToggleButton placement="sidebar" />
    {/if}
    {#snippet statusFilterSection()}
      <div class="filter-section">
        <div class="filter-section-label">{m.sidebar_status()}</div>
        <div class="pill-buttons">
          <button
            class="pill-btn pill-btn--status-active"
            class:active={sessions.hasTerminationStatus("active")}
            onclick={() => sessions.toggleTerminationStatus("active")}
            title={m.sidebar_active_title()}
          >
            {m.sidebar_active()}
          </button>
          <button
            class="pill-btn pill-btn--status-stale"
            class:active={sessions.hasTerminationStatus("stale")}
            onclick={() => sessions.toggleTerminationStatus("stale")}
            title={m.sidebar_stale_title()}
          >
            {m.sidebar_stale()}
          </button>
          <button
            class="pill-btn pill-btn--status-unclean"
            class:active={sessions.hasTerminationStatus("unclean")}
            onclick={() => sessions.toggleTerminationStatus("unclean")}
            title={m.sidebar_unclean_title()}
          >
            {m.sidebar_unclean()}
          </button>
        </div>
      </div>
    {/snippet}
  </div>
</div>

{#if messageCountLabel}
  <div class="list-filters">
    <RemovableFilterChip
      title={m.sidebar_clear_message_count_filter()}
      onclick={() => sessions.clearMessageCountFilter()}
    >
      {messageCountLabel}
    </RemovableFilterChip>
  </div>
{/if}

{#if sessions.sidebarLoadError}
  <LoadError
    class="sidebar-load-error"
    message={sessions.sidebarLoadError}
    onRetry={() => void sessions.retrySidebar()}
  />
{/if}

{#if sessions.selectMode}
  <div class="batch-toolbar">
    <button
      class="batch-select-all-btn"
      onclick={handleSelectAllVisible}
      title={allSelected ? m.sidebar_clear_selection() : m.sidebar_select_all_visible()}
    >
      {allSelected ? m.sidebar_batch_clear() : m.sidebar_batch_all()}
    </button>
    <span class="batch-count">
      {m.sidebar_selected_count({
        countLabel: formatCount(visibleSelectedSessionIds.length),
      })}
    </span>
    <button
      class="batch-delete-btn"
      onclick={handleBatchDelete}
      disabled={visibleSelectedSessionIds.length === 0 || batchDeleting}
      title={m.sidebar_move_selected_to_trash()}
    >
      <TrashIcon size="11" strokeWidth="2" aria-hidden="true" />
      {batchDeleting ? m.sidebar_deleting() : m.sidebar_delete()}
    </button>
    <button
      class="batch-cancel-btn"
      onclick={() => sessions.toggleSelectMode()}
      title={m.sidebar_exit_multi_select()}
    >
      {m.sidebar_cancel()}
    </button>
  </div>
{/if}

<div class="session-list-frame" bind:this={listFrameRef}>
  <div
    class="session-list-scroll"
    bind:this={containerRef}
    data-sidebar-loaded={sidebarLoaded}
    data-visible-hydrated={visibleHydrated}
    onscroll={handleScroll}
    {@attach overlayScrollbars({ axis: "y", host: listFrameRef })}
  >
    <div style="height: {totalSize}px; width: 100%; position: relative;">
      {#each visibleItems as item (item.id)}
        <div
          style="position: absolute; top: 0; left: 0; width: 100%; height: {item.height}px; transform: translateY({item.top}px);"
        >
          {#if item.type === "header"}
            <button
              class="group-header"
              onclick={() => toggleGroup(item.label)}
              title={groupToggleLabel(!collapsed.has(item.label), item.label)}
              aria-label={groupToggleLabel(!collapsed.has(item.label), item.label)}
            >
              {#if collapsed.has(item.label)}
                <ChevronRightIcon class="chevron" size="10" strokeWidth="2.5" aria-hidden="true" />
              {:else}
                <ChevronDownIcon class="chevron" size="10" strokeWidth="2.5" aria-hidden="true" />
              {/if}
              {#if groupMode === "agent"}
                <span class="group-dot" style:background={agentColor(item.label)}></span>
              {:else}
                <FolderIcon class="project-icon" size="11" strokeWidth="1.8" aria-hidden="true" />
              {/if}
              <span class="group-name">{item.label}</span>
              <span class="group-count">{formatCount(item.count)}</span>
            </button>
          {:else if item.type === "subagent-group" && item.group}
            {@const subKey = `subagent:${item.group.key}`}
            {@const subExpanded = expandedGroups.has(subKey)}
            <button
              class="sub-group-header"
              style:padding-left="{8 + (item.depth ?? 1) * 16}px"
              onclick={() => toggleChainExpand(subKey)}
              title={groupToggleLabel(subExpanded, m.sidebar_subagents())}
              aria-label={groupToggleLabel(subExpanded, m.sidebar_subagents())}
            >
              {#if subExpanded}
                <ChevronDownIcon
                  class="sub-group-arrow"
                  size="10"
                  strokeWidth="2.5"
                  aria-hidden="true"
                />
              {:else}
                <ChevronRightIcon
                  class="sub-group-arrow"
                  size="10"
                  strokeWidth="2.5"
                  aria-hidden="true"
                />
              {/if}
              <UserRoundIcon class="sub-group-icon" size="10" strokeWidth="2" aria-hidden="true" />
              <span class="sub-group-label">{m.sidebar_subagents()}</span>
              <span class="sub-group-count">({formatCount(item.count)})</span>
            </button>
          {:else if item.type === "team-group" && item.group}
            {@const teamKey = `team:${item.group.key}`}
            {@const teamExpanded = expandedGroups.has(teamKey)}
            <button
              class="sub-group-header"
              style:padding-left="{8 + (item.depth ?? 1) * 16}px"
              onclick={() => toggleChainExpand(teamKey)}
              title={groupToggleLabel(teamExpanded, m.sidebar_team())}
              aria-label={groupToggleLabel(teamExpanded, m.sidebar_team())}
            >
              {#if teamExpanded}
                <ChevronDownIcon
                  class="sub-group-arrow"
                  size="10"
                  strokeWidth="2.5"
                  aria-hidden="true"
                />
              {:else}
                <ChevronRightIcon
                  class="sub-group-arrow"
                  size="10"
                  strokeWidth="2.5"
                  aria-hidden="true"
                />
              {/if}
              <UsersRoundIcon class="sub-group-icon" size="12" strokeWidth="2" aria-hidden="true" />
              <span class="sub-group-label">{m.sidebar_team()}</span>
              <span class="sub-group-count">({formatCount(item.count)})</span>
            </button>
          {:else if item.isChild && item.session}
            <SessionItem
              session={item.session}
              continuationCount={1}
              sectionAgent={
                groupMode === "agent" && item.group ? groupPrimary(item.group)?.agent : undefined
              }
              hideProject={groupMode === "project"}
              compact
              depth={item.depth ?? 1}
              isLastChild={item.isLastChild ?? false}
              selectMode={sessions.selectMode}
              selected={sessions.selectedIds.has(item.session.id)}
            />
          {:else if item.group}
            {@const primary = groupPrimary(item.group)}
            {@const children = item.group.sessions.filter(
              (s) => s.id !== item.group!.primarySessionId,
            )}
            {@const groupHasSubagents = children.some(
              subagentDescendantMatcher(item.group!.sessions),
            )}
            {@const groupHasTeammates = children.some(
              (s) =>
                s.is_teammate ??
                sessions.view(s).first_message?.includes("<teammate-message") ??
                false,
            )}
            {#if primary}
              <SessionItem
                session={primary}
                continuationCount={groupSessionCount(item.group)}
                groupSessionIds={
                  item.group.sessions.length > 1 ? item.group.sessions.map((s) => s.id) : undefined
                }
                groupSessions={item.group.sessions.length > 1 ? item.group.sessions : undefined}
                sectionAgent={groupMode === "agent" ? primary.agent : undefined}
                hideProject={groupMode === "project"}
                expanded={expandedGroups.has(item.group.key)}
                onToggleExpand={
                  item.group.sessions.length > 1
                    ? () => toggleChainExpand(item.group!.key)
                    : undefined
                }
                depth={0}
                hasSubagents={groupHasSubagents}
                hasTeammates={groupHasTeammates}
                selectMode={sessions.selectMode}
                selected={primary ? sessions.selectedIds.has(primary.id) : false}
              />
            {/if}
          {/if}
        </div>
      {/each}
    </div>
  </div>
</div>

<style>
  .session-list-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 8px 14px;
    font-size: 10px;
    color: var(--text-muted);
    border-bottom: 1px solid var(--border-muted);
    flex-shrink: 0;
    letter-spacing: 0.02em;
    text-transform: uppercase;
    position: relative;
  }

  .list-filters {
    display: flex;
    padding: 6px 14px;
    border-bottom: 1px solid var(--border-muted);
    flex-shrink: 0;
  }

  /* The filter popover spans the sidebar at any width, inset 8px from
     both edges, so no clipped row text shows beside it. */
  .session-list-header :global(.filter-dropdown) {
    top: 100%;
    left: 8px;
    right: 8px;
    width: auto;
  }

  /* While the popover is open, the rows under it fade back, so the row its
     bottom edge lands on reads as background instead of a sliced row. The
     veil ignores the pointer and the sidebar clips it. */
  .session-list-header:has(:global(.filter-dropdown))::after {
    content: "";
    position: absolute;
    top: 100%;
    left: 0;
    right: 0;
    height: 100vh;
    background: color-mix(in srgb, var(--bg-primary) 62%, transparent);
    pointer-events: none;
    z-index: calc(var(--z-popover) - 1);
  }

  .session-count {
    font-weight: 600;
  }

  .header-actions {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .loading-indicator {
    color: var(--accent-green);
  }

  :global(.sidebar-load-error) {
    margin: 4px 8px;
  }

  /* Snippet rendered inside SessionFilterControl carries this
     component's CSS scope, so it doesn't see SessionFilterControl's
     own .filter-section / .pill-* base styles. Re-declare them
     here so the Status section's buttons render as pills with
     proper section spacing. */
  .filter-section {
    padding: 4px 0;
    border-top: 1px solid var(--border-muted);
    margin-top: 4px;
    padding-top: 8px;
  }

  .filter-section-label {
    font-size: 9px;
    font-weight: 600;
    color: var(--text-muted);
    text-transform: uppercase;
    letter-spacing: 0.04em;
    margin-bottom: 6px;
  }

  .pill-buttons {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
  }

  .pill-btn {
    display: flex;
    align-items: center;
    gap: 4px;
    padding: 2px 8px;
    font-size: 10px;
    color: var(--text-secondary);
    border: 1px solid var(--border-muted);
    border-radius: 4px;
    transition:
      background 0.1s,
      border-color 0.1s,
      color 0.1s;
  }

  .pill-btn:hover {
    background: var(--bg-surface-hover);
    border-color: var(--border-default);
  }

  /* Status filter pills mirror the dot indicators: green = active,
     amber = stale, red = unclean. Inactive state shows a faint
     colored border so the colors are recognizable without selection. */
  .pill-btn--status-active {
    color: color-mix(in srgb, var(--accent-green) 75%, var(--text-secondary));
    border-color: color-mix(in srgb, var(--accent-green) 35%, transparent);
  }
  .pill-btn--status-active:hover {
    border-color: color-mix(in srgb, var(--accent-green) 65%, transparent);
  }
  .pill-btn--status-active.active {
    background: color-mix(in srgb, var(--accent-green) 12%, transparent);
    border-color: var(--accent-green);
    color: var(--accent-green);
  }

  .pill-btn--status-stale {
    color: color-mix(in srgb, var(--accent-amber) 75%, var(--text-secondary));
    border-color: color-mix(in srgb, var(--accent-amber) 35%, transparent);
  }
  .pill-btn--status-stale:hover {
    border-color: color-mix(in srgb, var(--accent-amber) 65%, transparent);
  }
  .pill-btn--status-stale.active {
    background: color-mix(in srgb, var(--accent-amber) 12%, transparent);
    border-color: var(--accent-amber);
    color: var(--accent-amber);
  }

  .pill-btn--status-unclean {
    color: color-mix(in srgb, var(--accent-red) 75%, var(--text-secondary));
    border-color: color-mix(in srgb, var(--accent-red) 35%, transparent);
  }
  .pill-btn--status-unclean:hover {
    border-color: color-mix(in srgb, var(--accent-red) 65%, transparent);
  }
  .pill-btn--status-unclean.active {
    background: color-mix(in srgb, var(--accent-red) 12%, transparent);
    border-color: var(--accent-red);
    color: var(--accent-red);
  }

  .session-list-frame {
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }

  .session-list-scroll {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    overflow-x: hidden;
  }

  /* Group headers (agent and project) */
  .group-header {
    display: flex;
    align-items: center;
    gap: 6px;
    width: 100%;
    height: 28px;
    padding: 0 10px;
    font-size: 10px;
    font-weight: 600;
    color: var(--text-muted);
    text-transform: none;
    letter-spacing: 0.02em;
    background: var(--bg-inset);
    border-bottom: 1px solid var(--border-muted);
    cursor: pointer;
    transition:
      color 0.1s,
      background 0.1s;
    user-select: none;
  }

  :global(:root.dark[data-kit-theme][data-kit-host]) .group-header:not(:hover) {
    background: color-mix(
      in srgb,
      var(--bg-sidebar, var(--bg-surface)) 85%,
      var(--bg-surface-hover)
    );
  }

  .group-header:hover {
    color: var(--text-secondary);
    background: var(--bg-surface-hover);
  }

  :global(.chevron) {
    flex-shrink: 0;
  }

  .group-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    flex-shrink: 0;
  }

  :global(.project-icon) {
    flex-shrink: 0;
    color: var(--text-muted);
  }

  .group-name {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .group-count {
    flex-shrink: 0;
    font-size: 9px;
    font-weight: 500;
    color: var(--text-muted);
    background: var(--bg-surface);
    padding: 0 5px;
    border-radius: 8px;
    line-height: 16px;
  }

  /* Sub-group headers (Subagents, Team) at depth 1 */
  .sub-group-header {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    width: 100%;
    height: 28px;
    font-size: 11px;
    color: var(--text-muted);
    cursor: pointer;
    user-select: none;
    background: transparent;
    border: none;
    transition: background 0.1s;
  }

  .sub-group-header:hover {
    background: var(--bg-surface-hover);
  }

  :global(.sub-group-arrow) {
    flex-shrink: 0;
    color: var(--text-muted);
    opacity: 0.5;
  }

  :global(.sub-group-icon) {
    flex-shrink: 0;
    color: var(--text-muted);
    opacity: 0.6;
  }

  .sub-group-label {
    font-weight: 600;
    font-size: 10px;
    letter-spacing: 0.02em;
    text-transform: uppercase;
  }

  .sub-group-count {
    font-size: 9px;
    color: var(--text-muted);
    font-weight: 500;
  }

  .select-toggle-btn {
    all: unset;
    display: flex;
    align-items: center;
    justify-content: center;
    width: 20px;
    height: 20px;
    border-radius: var(--radius-sm);
    color: var(--text-muted);
    cursor: pointer;
    transition:
      color 0.1s,
      background 0.1s;
  }

  .select-toggle-btn:hover {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }

  .select-toggle-btn.active {
    color: var(--accent-blue);
    background: color-mix(in srgb, var(--accent-blue) 12%, transparent);
  }

  .batch-toolbar {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 5px 10px;
    border-bottom: 1px solid var(--border-muted);
    background: color-mix(in srgb, var(--accent-blue) 5%, var(--bg-inset));
    flex-shrink: 0;
  }

  .batch-select-all-btn {
    all: unset;
    font-size: 10px;
    font-weight: 600;
    color: var(--text-secondary);
    cursor: pointer;
    padding: 2px 6px;
    border-radius: var(--radius-sm);
    text-transform: uppercase;
    letter-spacing: 0.03em;
  }

  .batch-select-all-btn:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .batch-count {
    flex: 1;
    font-size: 10px;
    color: var(--text-muted);
    font-weight: 500;
  }

  .batch-delete-btn {
    all: unset;
    display: flex;
    align-items: center;
    gap: 4px;
    font-size: 10px;
    font-weight: 600;
    color: var(--bg-surface);
    background: var(--accent-red, #d32f2f);
    padding: 3px 8px;
    border-radius: var(--radius-sm);
    cursor: pointer;
  }

  .batch-delete-btn:hover:not(:disabled) {
    opacity: 0.9;
  }

  .batch-delete-btn:disabled {
    opacity: var(--opacity-disabled);
    cursor: default;
  }

  .batch-cancel-btn {
    all: unset;
    font-size: 10px;
    font-weight: 500;
    color: var(--text-secondary);
    cursor: pointer;
    padding: 2px 6px;
    border-radius: var(--radius-sm);
  }

  .batch-cancel-btn:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
</style>
