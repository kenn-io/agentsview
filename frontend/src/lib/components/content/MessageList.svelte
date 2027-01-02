<script lang="ts">
  import { findToolCallByIndex } from "../../utils/tool-call-index.js";
  import { fileReferences } from "../../stores/file-references.svelte.js";
  import { errorTelemetry } from "../../utils/error-telemetry.js";
  import { onDestroy, tick, untrack } from "svelte";
  import { SvelteMap, SvelteSet } from "svelte/reactivity";
  import { Button, EmptyState, overlayScrollbars } from "@kenn-io/kit-ui";
  // kit-ui-check-ignore: MessageList uses the local TanStack wrapper for pinned-message scroll reconciliation and per-session measurement cache resets; kit-ui VirtualList does not expose those controls yet.
  import { defaultRangeExtractor, type Virtualizer } from "@tanstack/virtual-core";
  import { messages } from "../../stores/messages.svelte.js";
  import { ui, type ScrollCall } from "../../stores/ui.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { settings } from "../../stores/settings.svelte.js";
  import { readProgress } from "../../stores/read-progress.svelte.js";
  import { CircleQuestionMarkIcon, MessageSquareIcon } from "../../icons.js";
  import {
    cancelScrollReconcile,
    createVirtualizer,
  } from "../../virtual/createVirtualizer.svelte.js";
  import MessageContent from "./MessageContent.svelte";
  import CompactBoundaryDivider from "./CompactBoundaryDivider.svelte";
  import EmptyMessagesRow from "./EmptyMessagesRow.svelte";
  import SystemBoundaryCard from "../system/SystemBoundaryCard.svelte";
  import ToolCallGroup from "./ToolCallGroup.svelte";
  import {
    messageToolCount,
    savedShownCalls,
    TOOL_GROUP_PAGE_CALLS,
  } from "../../utils/toolGroupVisibility.js";
  import type { DbMessage as Message } from "../../api/generated/index.js";
  import { primaryOrdinal, type DisplayItem } from "../../utils/display-items.js";
  import { isSystemMessage, systemBoundarySubtype } from "../../utils/messages.js";
  import { resolveMessageLayout } from "../../utils/message-layout.js";
  import { inSessionSearch, linkedOrdinal } from "../../stores/inSessionSearch.svelte.js";
  import { sessionActivity } from "../../stores/sessionActivity.svelte.js";
  import SessionFindView from "./SessionFindView.svelte";
  import LoadError from "../shared/LoadError.svelte";
  import LoadingState from "../shared/LoadingState.svelte";
  import { getLatestDisplayIndex, type ScrollAlign } from "./message-scroll.js";
  import { m } from "../../i18n/index.js";
  import { holdScrollTarget, settleVirtualScroll } from "./staged-scroll.js";
  import { toolCallFingerprint } from "../../utils/tool-call-fingerprint.js";
  import { revealMatch } from "../../search/reveal.js";
  import type { Match } from "../../search/session-index.js";
  import {
    keepsAnswerBeforeTrailingTools,
    projectSessionScope,
  } from "../../search/session-scope.js";

  $effect(() => {
    const id = messages.sessionId;
    const revision = messages.loadedRevision;
    if (fileReferences.enabled) untrack(() => void fileReferences.track(id, revision));
  });

  onDestroy(() => fileReferences.reset());

  let containerRef: HTMLDivElement | undefined = $state(undefined);
  let findViewportRef: HTMLDivElement | undefined = $state(undefined);
  let containerScrollTop = $state(0);
  let scrollRaf: number | null = null;
  let lastScrollRequest = 0;
  let destroyed = false;
  let activeFollowScrollRequest: number | null = null;
  let followingScrollRaf: number | null = null;
  let followSettleTimer: ReturnType<typeof setTimeout> | null = null;
  let visibleProgressSignature: string | null = $state(null);
  let visibleProgressRaf: number | null = null;
  let unreadTraversalKey: string | null = null;
  let unreadBoundarySeen = false;
  let unreadLatestSeen = false;

  let baseMessages: Message[] = $derived.by(() =>
    messages.messages.filter((m) => !isSystemMessage(m)),
  );

  let revealOrdinal = $derived(linkedOrdinal(messages.sessionId));

  // Share transcript row visibility and searchable block filters with the index.
  let sessionScope = $derived(
    projectSessionScope({
      messages: messages.messages,
      transcriptMode: ui.transcriptMode,
      visibleBlocks: ui.visibleBlocks,
      hasBlockFilters: ui.hasBlockFilters,
      keepAnswerBeforeTrailingTools: keepsAnswerBeforeTrailingTools(
        settings.sessionProviders,
        sessions.activeSession?.agent,
      ),
      revealOrdinal,
    }),
  );

  let displayItemsAsc = $derived(sessionScope.items);

  let normalDisplayItemsAsc = $derived(sessionScope.normalItems);

  let displayedOrdinals = $derived.by(() => displayItemsAsc.flatMap((item) => item.ordinals));

  let displayedOrdinalsSignature = $derived(displayedOrdinals.join(","));

  function itemAt(index: number, newestFirst = ui.sortNewestFirst) {
    if (newestFirst) {
      const mapped = displayItemsAsc.length - 1 - index;
      return displayItemsAsc[mapped];
    }
    return displayItemsAsc[index];
  }

  function itemKey(item: DisplayItem, sid: string) {
    if (item.kind === "tool-group")
      return `${sid}-tg-${item.ordinals.find((ordinal) => toolGroupShownCalls.has(ordinal)) ?? item.ordinals[0]}`;
    if (item.kind === "empty-group") return `${sid}-eg-${item.ordinals[0]}`;
    return `${sid}-m-${item.message.ordinal}`;
  }

  // The items can prepend before the virtualizer publishes their new indexes.
  function itemForRow(index: number, key: string | number | bigint) {
    const sid = sessions.activeSessionId ?? "";
    const item = itemAt(index);
    if (item && itemKey(item, sid) === key) return item;
    return displayItemsAsc.find((candidate) => itemKey(candidate, sid) === key);
  }

  const pinned = new Set<number>();
  let pending: { sessionId: string | null; ordinal: number; offset: number } | null = null;
  // The latest older rows own the held rows until their place settles.
  let restoreRun = 0;
  // The scroll request of the latest jump, which may load older rows itself.
  let jumpRequest = -1;
  // The scroll request of the latest find, which needs its rows kept while it scrolls.
  let revealRequest = -1;

  const virtualizer = createVirtualizer(() => {
    const items = displayItemsAsc; // rows and count must come from one list
    const el = containerRef ?? null;
    const sid = sessions.activeSessionId ?? "";
    const newestFirst = ui.sortNewestFirst;
    return {
      count: items.length,
      getScrollElement: () => el,
      estimateSize: () => 120,
      overscan: 5,
      rangeExtractor: (range) => {
        const indexes = defaultRangeExtractor(range);
        if (pinned.size === 0) return indexes;
        items.forEach((item, index) => {
          if (item.ordinals.some((ordinal) => pinned.has(ordinal))) indexes.push(index);
        });
        return [...new Set(indexes)].sort((a, b) => a - b);
      },
      useAnimationFrameWithResizeObserver: true,
      measureCacheKey: sid,
      getItemKey: (index: number) => {
        const item = itemAt(index, newestFirst);
        if (!item) return `${sid}-${index}`;
        return itemKey(item, sid);
      },
    };
  });

  /** Svelte action: measure element for variable-height virtualizer */
  function measureElement(
    node: HTMLElement,
    virt: Virtualizer<HTMLElement, HTMLElement> | undefined,
  ) {
    virt?.measureElement(node);
    return {
      update(nextVirt: Virtualizer<HTMLElement, HTMLElement> | undefined) {
        nextVirt?.measureElement(node);
      },
      destroy() {
        // Cleanup handled by virtualizer
      },
    };
  }

  function publishVisibleTimestamp() {
    const v = virtualizer.instance;
    if (!v) return;
    const items = v.getVirtualItems();
    // Skip overscanned items above the viewport.
    const scrollTop = v.scrollOffset ?? 0;
    for (const vi of items) {
      if (vi.end <= scrollTop) continue;
      const item =
        displayItemsAsc[ui.sortNewestFirst ? displayItemsAsc.length - 1 - vi.index : vi.index];
      if (!item) continue;
      const ts = item.kind === "message" ? item.message.timestamp : item.timestamp;
      if (ts) {
        sessionActivity.firstVisibleTimestamp = ts;
        return;
      }
    }
    sessionActivity.firstVisibleTimestamp = null;
  }

  function recordVisibleProgress() {
    const v = virtualizer.instance;
    const sessionId = messages.sessionId;
    const currentToken = messages.activeSessionToken;
    const marker = sessionId ? readProgress.get(sessionId) : null;
    if (!v || !sessionId || !currentToken || !marker || marker.token === currentToken) {
      return;
    }

    if (baseMessages.length === 0) {
      readProgress.markRead(sessionId, currentToken, latestRawLoadedOrdinal);
      return;
    }

    const latestDisplayedOrdinal = displayedOrdinals.at(-1);
    if (latestDisplayedOrdinal === undefined) {
      readProgress.markRead(sessionId, currentToken, latestLoadedOrdinal);
      return;
    }

    const top = v.scrollOffset ?? containerRef?.scrollTop ?? 0;
    const height = containerRef?.clientHeight || v.scrollRect?.height || 0;
    const bottom = top + height;
    let maxVisibleOrdinal: number | null = null;
    const visibleOrdinals = new Set<number>();

    for (const row of v.getVirtualItems()) {
      if (row.end <= top || row.start >= bottom) continue;
      const item = itemAt(row.index);
      if (!item) continue;
      if (item.kind === "message") {
        // A merged skill card stands for both its rows.
        for (const ordinal of item.ordinals) {
          visibleOrdinals.add(ordinal);
          maxVisibleOrdinal =
            maxVisibleOrdinal === null ? ordinal : Math.max(maxVisibleOrdinal, ordinal);
        }
        continue;
      }

      // A closed empty row stands for all its members; an open one has a
      // card per member, so only cards on screen count as read.
      const groupOrdinals =
        item.kind === "empty-group" && !emptyGroupOpen(item)
          ? item.ordinals
          : visibleToolGroupOrdinals(row.index, item.ordinals);
      for (const ordinal of groupOrdinals) {
        visibleOrdinals.add(ordinal);
        maxVisibleOrdinal =
          maxVisibleOrdinal === null ? ordinal : Math.max(maxVisibleOrdinal, ordinal);
      }
    }

    if (maxVisibleOrdinal === null || latestLoadedOrdinal === null) return;

    const rawUnreadBoundary = unreadBoundaryOrdinal(latestLoadedOrdinal);
    const unreadBoundary =
      displayedOrdinals.find((ordinal) => ordinal >= rawUnreadBoundary) ?? latestDisplayedOrdinal;
    const traversalKey = `${sessionId}|${currentToken}|${unreadBoundary}|${latestDisplayedOrdinal}`;
    if (unreadTraversalKey !== traversalKey) {
      unreadTraversalKey = traversalKey;
      unreadBoundarySeen = false;
      unreadLatestSeen = false;
    }
    if (visibleOrdinals.has(unreadBoundary)) {
      unreadBoundarySeen = true;
    }
    if (visibleOrdinals.has(latestDisplayedOrdinal)) {
      unreadLatestSeen = true;
    }

    if (ui.sortNewestFirst) {
      if (unreadBoundarySeen && unreadLatestSeen) {
        readProgress.markRead(sessionId, currentToken, latestLoadedOrdinal);
      }
      return;
    }

    if (unreadBoundarySeen && maxVisibleOrdinal >= latestDisplayedOrdinal) {
      readProgress.markRead(sessionId, currentToken, latestLoadedOrdinal);
      return;
    }
  }

  function visibleToolGroupOrdinals(rowIndex: number, memberOrdinals: number[]): number[] {
    if (!containerRef) return [];
    const row = containerRef.querySelector<HTMLElement>(`.virtual-row[data-index="${rowIndex}"]`);
    if (!row) return [];
    const rootRect = containerRef.getBoundingClientRect();
    const ordinals: number[] = [];
    const rendered = new Set<number>();
    for (const node of row.querySelectorAll<HTMLElement>("[data-message-ordinal]")) {
      const ordinal = Number(node.dataset.messageOrdinal);
      if (!Number.isInteger(ordinal) || ordinal < 0) continue;
      rendered.add(ordinal);
      const rect = node.getBoundingClientRect();
      if (rect.bottom <= rootRect.top || rect.top >= rootRect.bottom) continue;
      ordinals.push(ordinal);
    }
    // A long tool group's footer on screen stands for the calls it hides,
    // as a closed empty row stands for its members.
    const more = row.querySelector<HTMLElement>(".group-more")?.getBoundingClientRect();
    if (more && more.bottom > rootRect.top && more.top < rootRect.bottom) {
      for (const ordinal of memberOrdinals) if (!rendered.has(ordinal)) ordinals.push(ordinal);
    }
    return ordinals;
  }

  // Recompute visible timestamp when minimap opens or
  // message content changes (e.g. SSE reload).
  $effect(() => {
    if (ui.vitalsOpen) {
      // Track message array so the effect re-runs after
      // content changes while the minimap is open.
      void messages.messages.length;
      publishVisibleTimestamp();
    }
  });

  let latestLoadedOrdinal = $derived(baseMessages[baseMessages.length - 1]?.ordinal ?? null);

  let latestRawLoadedOrdinal = $derived(
    messages.messages[messages.messages.length - 1]?.ordinal ?? null,
  );

  function unreadBoundaryOrdinal(latestOrdinal: number): number {
    const explicit = messages.activeSessionUnreadOrdinal;
    const earliestOrdinal = baseMessages[0]?.ordinal ?? latestOrdinal;
    const boundary = explicit ?? earliestOrdinal;
    return baseMessages.find((message) => message.ordinal >= boundary)?.ordinal ?? latestOrdinal;
  }

  $effect(() => {
    const sessionId = messages.sessionId;
    const currentToken = messages.activeSessionToken;
    const loading = messages.loading;
    const latestOrdinal = latestLoadedOrdinal ?? latestRawLoadedOrdinal;
    if (!sessionId || !currentToken || loading) return;
    readProgress.baseline(sessionId, currentToken, latestOrdinal);
  });

  $effect(() => {
    const sessionId = messages.sessionId;
    const currentToken = messages.activeSessionToken;
    const loading = messages.loading;
    const count = messages.messageCount;
    const latest = latestDisplaySignature();
    const displayed = displayedOrdinalsSignature;
    const unreadOrdinal = messages.activeSessionUnreadOrdinal;
    if (!sessionId || !currentToken || loading || !containerRef) return;
    const signature = `${sessionId}|${currentToken}|${count}|${latest}|${unreadOrdinal}|${displayed}`;
    if (
      visibleProgressSignature === null ||
      !visibleProgressSignature.startsWith(`${sessionId}|`)
    ) {
      visibleProgressSignature = signature;
      scheduleVisibleProgress(sessionId, currentToken);
      return;
    }
    if (visibleProgressSignature === signature) return;
    visibleProgressSignature = signature;
    scheduleVisibleProgress(sessionId, currentToken);
  });

  function scheduleVisibleProgress(sessionId: string, currentToken: string) {
    if (visibleProgressRaf !== null) {
      cancelAnimationFrame(visibleProgressRaf);
    }
    visibleProgressRaf = requestAnimationFrame(() => {
      visibleProgressRaf = null;
      if (
        messages.sessionId !== sessionId ||
        messages.loading ||
        messages.activeSessionToken !== currentToken
      ) {
        return;
      }
      recordVisibleProgress();
    });
  }

  // A tool group anchors on its first rendered card still above the viewport
  // bottom, else its last rendered card, so the anchor always has an element
  // to measure even when only the footer is on screen.
  function anchorOrdinal(index: number, item: DisplayItem): number | undefined {
    if (item.kind !== "tool-group") return item.ordinals[0];
    const row = containerRef?.querySelector<HTMLElement>(`.virtual-row[data-index="${index}"]`);
    const cards = [...(row?.querySelectorAll<HTMLElement>("[data-message-ordinal]") ?? [])];
    const top = containerRef?.getBoundingClientRect().top ?? 0;
    const card =
      cards.find((c) => c.getBoundingClientRect().bottom > top) ?? cards[cards.length - 1];
    const ordinal = Number(card?.dataset.messageOrdinal);
    return Number.isInteger(ordinal) ? ordinal : item.ordinals[0];
  }

  function capture() {
    pending = null;
    pinned.clear();
    const v = virtualizer.instance;
    if (!v) return;
    const rows = v.getVirtualItems();
    for (const row of rows) {
      const rendered = itemAt(row.index);
      if (
        rendered?.kind === "tool-group" &&
        savedShownCalls(toolGroupShownCalls, rendered.messages, ui.sortNewestFirst) === undefined
      ) {
        setToolGroupShownCalls(rendered, TOOL_GROUP_PAGE_CALLS);
      }
    }
    // A jump picks the next place, so there is none to keep while it is on its way.
    const jumping = ordinalJump !== null || jumpRequest === lastScrollRequest;
    if (ui.sortNewestFirst || ui.followLatest || jumping) return;
    const scrollOffset = v.scrollOffset ?? 0;
    const visible = rows.find((row) => row.end > scrollOffset);
    const item = visible && itemAt(visible.index, false);
    const ordinal = item && visible ? anchorOrdinal(visible.index, item) : undefined;
    if (!visible || ordinal === undefined) return;
    const memberOffset = getMemberOffset(visible.index, ordinal);
    pending = {
      sessionId: messages.sessionId,
      ordinal,
      offset: visible.start + memberOffset - scrollOffset,
    };
    for (const row of rows) {
      const rendered = itemAt(row.index, false);
      if (rendered) {
        for (const value of rendered.ordinals) pinned.add(value);
      }
    }
  }

  $effect(() => {
    messages.beforePrepend = () => {
      capture();
      // The store adds the rows right after this call, so the next tick has them.
      void tick().then(restore);
    };
    return () => {
      messages.beforePrepend = null;
    };
  });

  $effect(() => {
    void messages.sessionId;
    return () => {
      pending = null;
      pinned.clear();
    };
  });

  async function restore() {
    const anchor = pending;
    pending = null;
    const run = ++restoreRun;
    // The reader's own scrolling, a jump, or find takes over from here.
    const request = lastScrollRequest;
    // While find is still scrolling, put the place back once so it isn't pulled off its match.
    let scrolls = request === revealRequest ? 1 : Infinity;
    if (anchor) {
      await holdScrollTarget({
        getTarget: () => anchorTarget(anchor),
        getOffset: () => virtualizer.instance?.scrollOffset ?? 0,
        scrollTo: (offset) => (scrolls--, virtualizer.instance?.scrollToOffset(offset)),
        isCurrent: () =>
          scrolls > 0 && run === restoreRun && requestIsCurrent(request, anchor.sessionId),
        nextFrame: raf,
      });
    }
    if (run === restoreRun) pinned.clear();
  }

  function anchorTarget(anchor: NonNullable<typeof pending>): number | undefined {
    if (ui.sortNewestFirst || ui.followLatest || ordinalJump !== null) return;
    const index = displayItemsAsc.findIndex((item) => item.ordinals.includes(anchor.ordinal));
    const v = virtualizer.instance;
    const start = index >= 0 ? v?.getOffsetForIndex(index, "start")?.[0] : undefined;
    if (start === undefined) return;
    return start + getMemberOffset(index, anchor.ordinal) - anchor.offset;
  }

  // A failed older page is asked for again only once the reader scrolls after it. A wheel
  // or drag arrives before the movement it causes, so remember it until then.
  let readerScrolled = false;

  function maybeLoadOlder() {
    const v = virtualizer.instance;
    const items = v?.getVirtualItems() ?? [];
    if (!v || !messages.hasOlder || messages.loadingOlder) return;
    if (messages.loadError !== null && !readerScrolled) return;
    const firstVisible = items[0]?.index;
    const lastVisible = items[items.length - 1]?.index;
    if (
      items.length === 0 ||
      (ui.sortNewestFirst ? lastVisible! >= displayItemsAsc.length - 30 : firstVisible! <= 30)
    ) {
      readerScrolled = false;
      void messages.loadOlder();
    }
  }

  function handleScroll() {
    if (!containerRef) return;
    containerScrollTop = containerRef.scrollTop;
    if (scrollRaf !== null) return;
    scrollRaf = requestAnimationFrame(() => {
      scrollRaf = null;
      if (!containerRef) return;
      maybeLoadOlder();

      if (ui.vitalsOpen) {
        publishVisibleTimestamp();
      }

      recordVisibleProgress();
    });
  }

  function endManualScrollOwnership() {
    endScrollOwnership();
    if (ui.followLatest) {
      cancelFollowLatestWork();
      ui.setFollowLatest(false);
    }
  }

  function handleManualScrollIntent() {
    endManualScrollOwnership();
    readerScrolled = !messages.loadingOlder;
    maybeLoadOlder();
  }

  function manualScrollIntent(node: HTMLElement) {
    const handleKeydown = (event: KeyboardEvent) => {
      if (event.key === " " && event.target !== node) return;
      if (["ArrowDown", "ArrowUp", "End", "Home", "PageDown", "PageUp", " "].includes(event.key)) {
        handleManualScrollIntent();
      }
    };
    node.addEventListener("wheel", handleManualScrollIntent, {
      passive: true,
    });
    node.addEventListener("pointerdown", endManualScrollOwnership);
    node.addEventListener("touchmove", handleManualScrollIntent, {
      passive: true,
    });
    node.addEventListener("keydown", handleKeydown);
    return {
      destroy() {
        node.removeEventListener("wheel", handleManualScrollIntent);
        node.removeEventListener("pointerdown", endManualScrollOwnership);
        node.removeEventListener("touchmove", handleManualScrollIntent);
        node.removeEventListener("keydown", handleKeydown);
      },
    };
  }

  // The overlay scrollbar mounts in the outer `.find-viewport` host beside
  // `.message-list-scroll`, and its thumb/track pointerdown handlers call
  // `stopPropagation()`. Capture scrollbar interactions on the host before
  // kit-ui handles them so dragging or clicking the scrollbar cancels Follow
  // latest just like scrolling directly inside `.message-list-scroll`.
  $effect(() => {
    const host = findViewportRef;
    if (!host) return;
    const isScrollbarTarget = (target: EventTarget | null): boolean =>
      target instanceof Element && target.closest("[data-kit-scrollbar]") !== null;
    const onPointerDown = (event: PointerEvent) => {
      if (event.button === 0 && isScrollbarTarget(event.target)) {
        handleManualScrollIntent();
      }
    };
    const onScrollbarScrollInput = (event: Event) => {
      if (isScrollbarTarget(event.target)) {
        handleManualScrollIntent();
      }
    };
    host.addEventListener("pointerdown", onPointerDown, true);
    host.addEventListener("wheel", onScrollbarScrollInput, {
      capture: true,
      passive: true,
    });
    host.addEventListener("touchmove", onScrollbarScrollInput, {
      capture: true,
      passive: true,
    });
    return () => {
      host.removeEventListener("pointerdown", onPointerDown, true);
      host.removeEventListener("wheel", onScrollbarScrollInput, true);
      host.removeEventListener("touchmove", onScrollbarScrollInput, true);
    };
  });

  onDestroy(() => {
    destroyed = true;
    endScrollOwnership();
    if (visibleProgressRaf !== null) {
      cancelAnimationFrame(visibleProgressRaf);
      visibleProgressRaf = null;
    }
    if (scrollRaf !== null) {
      cancelAnimationFrame(scrollRaf);
      scrollRaf = null;
    }
    if (followingScrollRaf !== null) {
      cancelAnimationFrame(followingScrollRaf);
      followingScrollRaf = null;
    }
    if (followSettleTimer !== null) {
      clearTimeout(followSettleTimer);
      followSettleTimer = null;
    }
  });

  function cancelFollowLatestWork() {
    if (activeFollowScrollRequest !== null && activeFollowScrollRequest === lastScrollRequest) {
      endScrollOwnership(activeFollowScrollRequest);
    }
    activeFollowScrollRequest = null;
    if (followingScrollRaf !== null) {
      cancelAnimationFrame(followingScrollRaf);
      followingScrollRaf = null;
    }
    if (followSettleTimer !== null) {
      clearTimeout(followSettleTimer);
      followSettleTimer = null;
    }
  }

  function requestIsCurrent(reqId: number, sessionId: string | null): boolean {
    return (
      !destroyed &&
      reqId === lastScrollRequest &&
      messages.sessionId === sessionId &&
      sessions.activeSessionId === sessionId
    );
  }

  function scrollToDisplayIndex(
    getIndex: () => number,
    waitFrames = 0,
    scrollRetries = 0,
    reqId = lastScrollRequest,
    align: ScrollAlign = "start",
    stillValid: () => boolean = () => true,
  ): Promise<boolean> {
    const sessionId = messages.sessionId;
    return settleVirtualScroll({
      getIndex,
      align,
      waitFrames,
      scrollRetries,
      getVirtualizer: () => virtualizer.instance,
      getCount: () => displayItemsAsc.length,
      isCurrent: () => requestIsCurrent(reqId, sessionId) && stillValid(),
      nextFrame: raf,
    });
  }

  function raf(): Promise<void> {
    return new Promise((r) => requestAnimationFrame(() => r()));
  }

  // Ordinals of empty messages whose collapsed row is open. Ordinals are
  // per session, so a session change closes every row.
  const openEmptyOrdinals = new SvelteSet<number>();
  // Keep each group's budget and stable row key across older loads and unmounts.
  const toolGroupShownCalls = new SvelteMap<number, number>();
  $effect(() => {
    void messages.sessionId;
    untrack(() => {
      openEmptyOrdinals.clear();
      toolGroupShownCalls.clear();
    });
  });

  function setEmptyGroupOpen(ordinals: number[], open: boolean) {
    for (const ordinal of ordinals) {
      if (open) openEmptyOrdinals.add(ordinal);
      else openEmptyOrdinals.delete(ordinal);
    }
  }

  function setToolGroupShownCalls(item: DisplayItem, calls: number) {
    const key =
      item.ordinals.find((ordinal) => toolGroupShownCalls.has(ordinal)) ?? item.ordinals[0]!;
    const before =
      ui.sortNewestFirst || item.kind !== "tool-group"
        ? 0
        : item.messages
            .slice(0, item.ordinals.indexOf(key))
            .reduce((sum, message) => sum + messageToolCount(message), 0);
    for (const ordinal of item.ordinals) toolGroupShownCalls.delete(ordinal);
    toolGroupShownCalls.set(key, calls - before);
  }

  function emptyGroupOpen(item: DisplayItem): boolean {
    return item.ordinals.some((ordinal) => openEmptyOrdinals.has(ordinal));
  }

  // A click on a card inside an open empty row or a tool group selects that
  // card's message, so opening a call a jump revealed keeps it selected.
  function clickedMemberOrdinal(item: DisplayItem, target: EventTarget | null): number | undefined {
    if (item.kind === "message" || !(target instanceof Element)) return undefined;
    const card = target.closest<HTMLElement>("[data-message-ordinal]");
    const ordinal = Number(card?.dataset.messageOrdinal);
    return item.ordinals.includes(ordinal) ? ordinal : undefined;
  }

  // Distance from the top of a display row to the card of `ordinal` inside an
  // open empty row, so a jump lands on that card instead of the row's top.
  function getMemberOffset(index: number, ordinal: number): number {
    const item = itemAt(index);
    if (!containerRef || (item?.kind !== "empty-group" && item?.kind !== "tool-group")) return 0;
    const row = containerRef.querySelector<HTMLElement>(`.virtual-row[data-index="${index}"]`);
    const card = row?.querySelector<HTMLElement>(`[data-message-ordinal="${ordinal}"]`);
    if (!row || !card) return 0;
    return card.getBoundingClientRect().top - row.getBoundingClientRect().top;
  }

  // A click on a tool group outside its calls selects the call shown first,
  // not the oldest, which newest-first order may have paged out of view.
  function clickedRowOrdinal(item: DisplayItem): number {
    if (item.kind === "tool-group" && ui.sortNewestFirst)
      return item.ordinals[item.ordinals.length - 1]!;
    return primaryOrdinal(item);
  }

  function displayIndexOf(ordinal: number): number {
    const ascIndex = displayItemsAsc.findIndex((item) => item.ordinals.includes(ordinal));
    if (ascIndex < 0) return -1;
    return ui.sortNewestFirst ? displayItemsAsc.length - 1 - ascIndex : ascIndex;
  }

  // Updating until must re-arm the expiry timer, so this object uses deep reactive state.
  let ordinalJump: {
    reqId: number;
    ordinal: number;
    sessionId: string | null;
    until: number;
    offset?: number;
    sawLoadingOlder: boolean;
    targetHolds: () => boolean;
  } | null = $state(null);

  let ordinalJumpIndex = $derived.by(() =>
    ordinalJump ? displayIndexOf(ordinalJump.ordinal) : -1,
  );

  $effect(() => {
    const jump = ordinalJump;
    if (!jump || messages.loadingOlder) return;
    const timer = setTimeout(
      () => {
        if (ordinalJump !== jump) return;
        endScrollOwnership(jump.reqId);
      },
      Math.max(0, jump.until - performance.now()),
    );
    return () => clearTimeout(timer);
  });

  $effect(() => {
    const jump = ordinalJump;
    if (!jump) return;
    // TanStack may not notify when scrolling stays within the same visible rows.
    void containerScrollTop;
    const items = displayItemsAsc;
    const loadingOlder = messages.loadingOlder;
    const instance = virtualizer.instance;
    const now = performance.now();
    const targetHolds = jump.targetHolds();
    if (!requestIsCurrent(jump.reqId, jump.sessionId) || !targetHolds) {
      endScrollOwnership(jump.reqId);
      return;
    }
    if (loadingOlder) {
      jump.sawLoadingOlder = true;
    } else if (jump.sawLoadingOlder) {
      jump.until = now + 5000;
      jump.sawLoadingOlder = false;
    }
    const index = ordinalJumpIndex;
    if (index < 0 || index >= items.length) {
      endScrollOwnership(jump.reqId);
      return;
    }
    if (!instance) return;
    // getOffsetForIndex reads a measurement cache that stays stale after a count change until
    // TanStack's private getMeasurements() rebuilds it; getTotalSize() runs that rebuild publicly.
    // getOffsetForIndex also initializes scrollOffset through TanStack's private getter.
    instance.getTotalSize();
    const rowOffset = instance.getOffsetForIndex(index, "start")?.[0];
    if (rowOffset === undefined) return;
    const memberOffset = getMemberOffset(index, jump.ordinal);
    const offset = rowOffset + memberOffset;
    const previousOffset = untrack(() => jump.offset);
    jump.offset = offset;
    if (Math.abs(offset - (instance.scrollOffset ?? 0)) <= 1) return;
    if (previousOffset === offset) {
      // The viewport moved without a layout change, including focus and browser-find scrolling.
      endScrollOwnership(jump.reqId);
      return;
    }
    if (memberOffset > 0) instance.scrollToOffset(offset);
    else instance.scrollToIndex(index, { align: "start" });
  });

  function endScrollOwnership(reqId = lastScrollRequest): number {
    if (reqId !== lastScrollRequest) return lastScrollRequest;
    cancelScrollReconcile(untrack(() => virtualizer.instance));
    ordinalJump = null;
    return ++lastScrollRequest;
  }

  async function scrollToOrdinalInternal(ordinal: number, call?: ScrollCall) {
    const reqId = (jumpRequest = endScrollOwnership());
    const sessionId = messages.sessionId;
    const isCurrent = () => requestIsCurrent(reqId, sessionId);
    activeFollowScrollRequest = null;
    const abandon = () => {
      if (isCurrent() && ui.selectedOrdinal === ordinal) ui.selectedOrdinal = null;
      return false;
    };
    // A rewrite can renumber messages, so a jump to a tool call stops once its ordinal holds a different message.
    const targetHolds = () => {
      if (call === undefined) return true;
      // Without a tool ID, a position can name another call after a rewrite, so the revision must still match.
      if (
        !call.toolUseId &&
        call.revision !== undefined &&
        messages.loadedRevision !== call.revision
      ) {
        return abandon();
      }
      if (call.index === undefined) return true;
      const message = messages.messages.find((m) => m.ordinal === ordinal);
      if (message === undefined) return true;
      const held = findToolCallByIndex(message.tool_calls, call.index);
      if (held === undefined || (held.tool_use_id ?? "") !== call.toolUseId) return abandon();
      // Some agents derive tool IDs from the call's position, so a rewrite can reuse one for another call.
      return (
        call.fingerprint === undefined ||
        toolCallFingerprint(held.tool_name, held.input_json ?? "") === call.fingerprint ||
        abandon()
      );
    };
    if (!isCurrent() || !targetHolds()) return endScrollOwnership(reqId);

    if (!messages.messages.some((message) => message.ordinal === ordinal)) {
      await messages.ensureOrdinalLoaded(ordinal);
      if (!isCurrent() || !targetHolds()) return endScrollOwnership(reqId);
      // Loading needs one frame for Svelte and another for resize observation.
      await raf();
      if (!isCurrent()) return endScrollOwnership(reqId);
      await raf();
      if (!isCurrent() || !targetHolds()) return endScrollOwnership(reqId);
    }

    // A message inside a collapsed empty row has no card until the row opens.
    const emptyGroup = displayItemsAsc.find(
      (item) => item.kind === "empty-group" && item.ordinals.includes(ordinal),
    );
    if (emptyGroup && !emptyGroupOpen(emptyGroup)) {
      setEmptyGroupOpen(emptyGroup.ordinals, true);
      // Let the opened row render and be measured before the jump scrolls
      // into it. A row that grows above the scroll position makes the
      // virtualizer shift the scroll by the growth, past the target card.
      await tick();
      await raf();
      if (!isCurrent()) return endScrollOwnership(reqId);
      await raf();
      if (!isCurrent() || !targetHolds()) return endScrollOwnership(reqId);
    }

    const settled = await scrollToDisplayIndex(
      () => displayIndexOf(ordinal),
      0,
      0,
      reqId,
      "start",
      targetHolds,
    );
    if (!isCurrent() || !targetHolds() || !settled) return endScrollOwnership(reqId);
    ordinalJump = {
      reqId,
      ordinal,
      sessionId,
      targetHolds,
      until: performance.now() + 5000,
      sawLoadingOlder: false,
    };
  }

  export function scrollToOrdinal(ordinal: number, call?: ScrollCall) {
    void scrollToOrdinalInternal(ordinal, call);
  }

  function scrollToLatestInternal() {
    const reqId = endScrollOwnership();
    activeFollowScrollRequest = reqId;
    const idx = getLatestDisplayIndex(displayItemsAsc.length, ui.sortNewestFirst);
    if (idx < 0) return;
    scrollToDisplayIndex(() => idx, 0, 0, reqId, ui.sortNewestFirst ? "start" : "end");
    startFollowLatestSettle(reqId);
  }

  function forceLatestEdge() {
    if (!containerRef) return;
    containerRef.scrollTop = ui.sortNewestFirst ? 0 : containerRef.scrollHeight;
  }

  function startFollowLatestSettle(reqId: number) {
    if (followSettleTimer !== null) {
      clearTimeout(followSettleTimer);
      followSettleTimer = null;
    }

    const tick = () => {
      followSettleTimer = null;
      if (reqId !== lastScrollRequest || !ui.followLatest || !containerRef) {
        return;
      }

      forceLatestEdge();
      followSettleTimer = setTimeout(tick, 100);
    };

    tick();
  }

  function queueFollowLatestScroll() {
    if (!ui.followLatest) return;
    if (followingScrollRaf !== null) {
      cancelAnimationFrame(followingScrollRaf);
    }
    followingScrollRaf = requestAnimationFrame(() => {
      followingScrollRaf = null;
      if (!ui.followLatest) return;
      scrollToLatestInternal();
    });
  }

  function latestDisplaySignature(): string {
    const item = displayItemsAsc[displayItemsAsc.length - 1];
    if (!item) return "";
    if (item.kind !== "message") {
      return item.messages.map((m) => `${m.ordinal}:${m.content_length}:${m.timestamp}`).join("|");
    }
    const m = item.message;
    return `${m.ordinal}:${m.content_length}:${m.timestamp}`;
  }

  function itemOrdinals(item: DisplayItem): number[] {
    if (item.kind === "message") return [item.message.ordinal];
    const source = ui.sortNewestFirst ? [...item.messages].reverse() : item.messages;
    return source.map((message) => message.ordinal);
  }

  $effect(() => {
    const follow = ui.followLatest;
    if (!follow) {
      cancelFollowLatestWork();
    }
  });

  $effect(() => {
    const follow = ui.followLatest;
    const request = ui.followLatestRequest;
    const count = displayItemsAsc.length;
    const latest = latestDisplaySignature();
    const newestFirst = ui.sortNewestFirst;
    const sessionId = messages.sessionId;
    if (!follow || count === 0 || !sessionId) return;
    void request;
    void latest;
    void newestFirst;
    queueFollowLatestScroll();
  });

  export function scrollToLatest() {
    scrollToLatestInternal();
  }

  export function getDisplayItems(): DisplayItem[] {
    return displayItemsAsc;
  }

  export function getNormalDisplayItems(): DisplayItem[] {
    return normalDisplayItemsAsc;
  }

  let searchRevealKey = $derived.by(() => {
    const match = inSessionSearch.resolvedCurrent;
    return match ? `${match.ordinal}:${match.blockKey}:${match.occurrence}` : "";
  });

  async function revealSearchMatch(
    match: Match,
    sessionId: string,
    reqId: number,
  ): Promise<boolean> {
    return revealMatch({
      ordinal: match.ordinal,
      blockKey: match.blockKey,
      getContainer: () => containerRef,
      isCurrent: () => requestIsCurrent(reqId, sessionId) && inSessionSearch.isActive,
      ensureLoaded: (ordinal) => messages.ensureOrdinalLoaded(ordinal),
      mountMessage: () => scrollToDisplayIndex(() => displayIndexOf(match.ordinal), 0, 0, reqId),
      scrollToOffset: (offset) =>
        virtualizer.instance?.scrollToOffset(Math.round(offset), { align: "start" }),
      afterUpdate: tick,
      nextFrame: raf,
    });
  }

  $effect(() => {
    const request = inSessionSearch.navigationRevision;
    const key = searchRevealKey;
    const sessionId = messages.sessionId;
    const newestFirst = ui.sortNewestFirst;
    if (!inSessionSearch.isActive || !key || !sessionId || !containerRef) return;
    void request;
    void newestFirst;
    // A view or filter change moves the match. Added rows alone do not re-run this.
    void ui.transcriptMode;
    void ui.visibleBlocks;
    return untrack(() => {
      const match = inSessionSearch.resolvedCurrent;
      if (!match) return;
      const reqId = (revealRequest = endScrollOwnership());
      activeFollowScrollRequest = null;
      ui.selectOrdinal(match.ordinal);
      ui.setFollowLatest(false);
      void revealSearchMatch(match, sessionId, reqId)
        .catch((error: unknown) => {
          if (reqId === lastScrollRequest)
            console.warn("Could not reveal search occurrence", error);
        })
        .finally(() => endScrollOwnership(reqId));
      return () => {
        endScrollOwnership(reqId);
      };
    });
  });

  let effectiveLayout = $derived(resolveMessageLayout(ui.messageLayout, inSessionSearch.isActive));

  let readProgressDivider = $derived.by(() => {
    const sessionId = messages.sessionId;
    const currentToken = messages.activeSessionToken;
    const marker = sessionId ? readProgress.get(sessionId) : null;
    const latestOrdinal = latestLoadedOrdinal;
    if (
      !sessionId ||
      !currentToken ||
      !marker ||
      marker.token === currentToken ||
      latestOrdinal === null
    ) {
      return null;
    }

    const unreadBoundary = unreadBoundaryOrdinal(latestOrdinal);

    const items = ui.sortNewestFirst ? [...displayItemsAsc].reverse() : displayItemsAsc;

    if (ui.sortNewestFirst) {
      if (messages.activeSessionUnreadOrdinal === null) {
        return null;
      }
      const dividerBoundary =
        marker.ordinal !== null && unreadBoundary === marker.ordinal + 1
          ? marker.ordinal
          : unreadBoundary;
      for (const item of items) {
        for (const ordinal of itemOrdinals(item)) {
          if (ordinal <= dividerBoundary) {
            return {
              ordinal,
              label: m.read_progress_earlier_messages(),
            };
          }
        }
      }
      return null;
    }

    for (const item of items) {
      for (const ordinal of itemOrdinals(item)) {
        if (ordinal >= unreadBoundary) {
          return {
            ordinal,
            label: m.read_progress_new_messages(),
          };
        }
      }
    }
    return null;
  });
</script>

{#if !sessions.activeSessionId}
  <EmptyState title={m.message_list_empty()}>
    {#snippet icon()}
      <MessageSquareIcon size="36" strokeWidth="1.5" aria-hidden="true" />
    {/snippet}
  </EmptyState>
{:else if messages.loading && messages.messages.length === 0}
  <LoadingState align="center" label={m.message_list_loading()} />
{:else if sessions.activeSessionNotFound && messages.messages.length === 0}
  <div class="missing-session" {@attach errorTelemetry("session")}>
    <EmptyState
      title={m.message_list_session_not_found()}
      description={m.message_list_session_not_found_hint()}
    >
      {#snippet icon()}
        <CircleQuestionMarkIcon size="36" strokeWidth="1.5" aria-hidden="true" />
      {/snippet}
      <Button size="sm" onclick={() => void sessions.retryActiveSession()}>
        {m.message_list_session_not_found_retry()}
      </Button>
    </EmptyState>
  </div>
{:else if messages.loadError && messages.messages.length === 0}
  <LoadError
    class="message-list-error"
    message={messages.loadError}
    onRetry={() => void messages.retryLoad()}
    telemetry="session"
  />
{:else}
  {#if messages.loadError}
    <LoadError
      class="message-list-error"
      message={messages.loadError}
      onRetry={() => void messages.retryLoad()}
      telemetry="session"
    />
  {/if}
  <SessionFindView
    bind:viewport={findViewportRef}
    items={displayItemsAsc}
    totalSize={virtualizer.instance?.getTotalSize() ?? 0}
    newestFirst={ui.sortNewestFirst}
    rowOffset={(index) =>
      virtualizer.instance?.getOffsetForIndex(index, "start")?.[0] ?? index * 120
    }
  >
    <div
      class="message-list-scroll layout-{effectiveLayout}"
      tabindex="-1"
      bind:this={containerRef}
      data-session-id={sessions.activeSessionId}
      data-messages-session-id={messages.sessionId}
      data-loaded={!messages.loading}
      onscroll={handleScroll}
      use:manualScrollIntent
      {@attach overlayScrollbars({ axis: "y", host: findViewportRef })}
    >
      <div
        style="height: {virtualizer.instance?.getTotalSize() ??
        0}px; width: 100%; position: relative;"
      >
        {#each virtualizer.instance?.getVirtualItems() ?? [] as row (row.key)}
          {@const item = itemForRow(row.index, row.key)}
          {#if item}
            {@const boundarySubtype =
              item.kind === "message" ? systemBoundarySubtype(item.message) : undefined}
            <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions (pointer shortcut for message selection; keyboard users select with j/k and the arrow keys, so a tab stop per message would add nothing) -->
            <div
              class="virtual-row"
              class:selected={
                ui.selectedOrdinal !== null && item.ordinals.includes(ui.selectedOrdinal)
              }
              data-index={row.index}
              style="position: absolute; top: 0; left: 0; width: 100%; transform: translateY({row.start}px);"
              use:measureElement={virtualizer.instance}
              onclick={(event) => {
                const sel = window.getSelection();
                if (sel && sel.toString().length > 0) return;
                ui.selectOrdinal(
                  clickedMemberOrdinal(item, event.target) ?? clickedRowOrdinal(item),
                );
              }}
            >
              {#if
                item.kind !== "tool-group" &&
                readProgressDivider !== null &&
                item.ordinals.includes(readProgressDivider.ordinal)
              }
                <div
                  class="read-progress-divider"
                  role="separator"
                  aria-label={m.read_progress_boundary()}
                >
                  {readProgressDivider.label}
                </div>
              {/if}
              {#if item.kind === "tool-group"}
                <ToolCallGroup
                  bind:shownCalls={
                    () =>
                      savedShownCalls(toolGroupShownCalls, item.messages, ui.sortNewestFirst) ??
                      TOOL_GROUP_PAGE_CALLS,
                    (calls) => setToolGroupShownCalls(item, calls)
                  }
                  revealLatest={
                    ui.followLatest &&
                    !ui.sortNewestFirst &&
                    row.index === displayItemsAsc.length - 1
                  }
                  messages={item.messages}
                  timestamp={item.timestamp}
                  searchable={true}
                  sortNewestFirst={ui.sortNewestFirst}
                  divider={
                    readProgressDivider !== null &&
                    item.ordinals.includes(readProgressDivider.ordinal)
                      ? readProgressDivider
                      : undefined
                  }
                />
              {:else if item.kind === "empty-group"}
                <EmptyMessagesRow
                  messages={item.messages}
                  open={emptyGroupOpen(item)}
                  onToggle={(open) => setEmptyGroupOpen(item.ordinals, open)}
                />
              {:else if item.message.is_compact_boundary}
                <CompactBoundaryDivider message={item.message} />
              {:else if boundarySubtype}
                <SystemBoundaryCard
                  subtype={boundarySubtype}
                  content={item.message.content}
                  timestamp={item.message.timestamp}
                  ordinal={item.message.ordinal}
                />
              {:else}
                <MessageContent
                  message={item.message}
                  skillMessage={item.skill}
                  searchOrdinal={item.message.ordinal}
                  revealed={item.message.ordinal === sessionScope.revealedOrdinal}
                />
              {/if}
            </div>
          {/if}
        {/each}
      </div>
    </div>
  </SessionFindView>
{/if}

<style>
  .missing-session {
    display: contents;
  }

  :global(.message-list-error) {
    margin: 8px 12px;
  }

  .message-list-scroll {
    outline: none;
    flex: 1;
    overflow-y: auto;
    overflow-x: hidden;
    padding: 4px 0 8px;
    overflow-anchor: none;
  }

  .virtual-row {
    padding: 5px 12px;
    overflow-anchor: none;
  }

  /* One reading column for every layout: cards, tool rows, and their
     timestamps share both edges. The find bar, SignalPanel, and
     ToolSequencesPanel align their content to the same shared column. */
  .virtual-row > :global(*) {
    max-width: var(--reading-column);
    margin-inline: auto;
  }

  .virtual-row.selected > :global(*) {
    outline: 1px solid color-mix(in srgb, var(--accent-blue) 65%, transparent);
    outline-offset: -1px;
    border-radius: var(--radius-md, 6px);
  }

  .read-progress-divider {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 8px;
    color: var(--accent-blue);
    font-size: 11px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.06em;
  }

  .read-progress-divider::before,
  .read-progress-divider::after {
    content: "";
    height: 1px;
    flex: 1;
    background: color-mix(in srgb, var(--accent-blue) 35%, transparent);
  }

  /* ── Compact layout ── */
  .layout-compact {
    padding: 4px 0;
  }

  .layout-compact .virtual-row {
    padding: 2px 12px;
  }

  .layout-compact :global(.message) {
    padding: 6px 12px;
    border-radius: 0;
  }

  /* Pattern mode keeps the full bar width, which the line patterns need. */
  :global(:root:not([data-message-role-patterns])) .layout-compact :global(.message) {
    border-left-width: 2px;
    border-radius: 0;
  }

  .layout-compact :global(.tool-group) {
    padding-inline: 12px;
  }

  /* Compact packs tool rows 2px tighter than the 24px Default rows (see
     ToolBlock); the copy trim grows to match so the 26px hover button
     still does not set the row height. */
  .layout-compact :global(.tool-group-body),
  .layout-compact :global(.pg-members) {
    --tool-row-pad-block: 2px;
    --tool-row-copy-trim: -2px;
  }

  .layout-compact :global(.message-header) {
    margin-bottom: 4px;
    column-gap: 6px;
  }

  .layout-compact :global(.role-icon) {
    width: 16px;
    height: 16px;
    font-size: 9px;
  }

  .layout-compact :global(.role-label) {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    font-weight: 700;
  }

  /* Token and turn summaries match the timestamp: 11px, the smallest size
     the transcript uses for text that is read, not just scanned. */
  .layout-compact :global(.timestamp),
  .layout-compact :global(.group-timestamp),
  .layout-compact :global(.message-tokens),
  .layout-compact :global(.turn-summary) {
    font-size: 11px;
  }

  .layout-compact :global(.text-content) {
    font-size: 13px;
    line-height: 1.55;
  }

  .layout-compact :global(.message-body) {
    gap: 4px;
  }

  /* ── Stream layout ── */
  /* Rows touch, but the first prompt keeps the same space under the
     header as Default (list 4px + row 5px). */
  .layout-stream {
    padding: 9px 0 0;
  }

  .layout-stream .virtual-row {
    padding: 0;
  }

  .layout-stream :global(.message) {
    border-radius: 0;
    padding: 16px 24px;
  }

  /* Stream hides the role header, so the role rail is the only role
     marker: both roles keep the same thin rule as every other layout, and
     pattern mode keeps its patterned bars. */
  :global(:root:not([data-message-role-patterns])) .layout-stream :global(.message) {
    border-left-width: 2px;
    border-left-style: solid;
    border-start-start-radius: 0;
    border-end-start-radius: 0;
  }

  /* Light takes the Default user card tint, so the prompt reads the same
     across layouts instead of a stronger gray-blue over the page. */
  .layout-stream :global(.message.is-user) {
    background: var(--user-bg) !important;
  }

  :global(:root.dark) .layout-stream :global(.message.is-user) {
    background: color-mix(in srgb, var(--role-user-accent) 9%, transparent) !important;
  }

  .layout-stream :global(.message:not(.is-user)) {
    background: transparent !important;
  }

  .layout-stream :global(.message-header),
  .layout-skim :global(.message-header) {
    display: flex;
    float: right;
    gap: 0;
    min-height: 0;
    margin: 0 0 0 8px;
  }

  .layout-stream :global(.message-header > :not(.pin-btn):not(.message-link-btn)),
  .layout-skim :global(.message-header > :not(.pin-btn):not(.message-link-btn)),
  .layout-stream :global(.message-header > .fork-btn),
  .layout-skim :global(.message-header > .fork-btn) {
    display: none;
  }

  .layout-stream :global(.tool-group) {
    padding-inline: 24px;
  }

  .layout-stream :global(.text-content) {
    font-size: 14px;
    line-height: 1.75;
  }

  /* ── Skim layout ── */
  .layout-skim {
    padding: 0;
  }

  .layout-skim .virtual-row {
    padding: 0;
  }

  /* Skim rows touch, so rounded corners would leave notches between
     neighboring cards; the run reads as one continuous stack. */
  .layout-skim :global(.message) {
    border-radius: 0;
  }

  .layout-skim :global(.tool-block) {
    border-left: none;
    border-radius: 0;
  }

  .layout-skim :global(.tool-chevron) {
    display: none;
  }

  /* Keep the one-line summary, but make the header non-interactive so a
     click cannot silently toggle hidden collapse state (which would
     surprise the user on switching back to a full layout). Row selection
     still works via the virtual-row wrapper behind the header. */
  .layout-skim :global(.tool-header) {
    padding: 1px 12px;
    pointer-events: none;
  }

  /* Every tool row, standalone or inside a message, is one full-width
     band with its name on the prose edge (the message bar plus its 16px
     padding). Rows inside a message bleed through the message's 16px
     padding to its bar, so both kinds share one indent and one fill. */
  .layout-skim .virtual-row > :global(:not(.message) .tool-header) {
    padding-inline-start: calc(var(--role-assistant-bar-width) + 16px);
  }

  .layout-skim :global(.message .tool-block),
  .layout-skim :global(.message .parallel-group) {
    margin-inline: -16px;
  }

  /* A parallel group bleeds as a whole; its members then sit flush in it. */
  .layout-skim :global(.message .parallel-group .tool-block) {
    margin-inline: 0;
  }

  .layout-skim :global(.message .tool-header) {
    padding-inline-start: 16px;
  }

  /* A standalone Thinking row puts its label on the same edge as the tool
     names, with its chevron in the gutter before it. */
  .layout-skim .virtual-row > :global(:not(.message) .thinking-header) {
    padding-inline-start: calc(var(--role-assistant-bar-width) + 16px - 16px);
  }

  /* Skim is read by scanning tool names down the left. They keep the
     calm tool ink and medium weight of the other layouts, so a long MCP
     name is never the loudest text. Names take their own width and show
     in full when they fit; only a name wider than most of the row ends in
     an ellipsis instead of crowding out the command. */
  .layout-skim :global(.tool-label) {
    max-width: 60%;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .layout-skim :global(.tool-meta),
  .layout-skim :global(.tool-content),
  .layout-skim :global(.diff-view),
  .layout-skim :global(.output-header),
  .layout-skim :global(.history-header),
  .layout-skim :global(.result-history),
  .layout-skim :global(.show-more-btn) {
    display: none;
  }

  .layout-skim :global(.tool-group-header),
  .layout-skim :global(.pg-header) {
    display: none;
  }

  /* Only the block margin is reset, so standalone tool runs keep the
     reading column's auto inline margins and line up with the messages. */
  .layout-skim :global(.tool-group),
  .layout-skim :global(.parallel-group) {
    border: none;
    margin-block: 0;
    padding: 0;
    background: transparent;
  }

  .layout-skim :global(.subagent-inline) {
    display: none;
  }
</style>
