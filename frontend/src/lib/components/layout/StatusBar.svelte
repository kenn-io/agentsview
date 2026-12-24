<script lang="ts">
  import { onMount } from "svelte";
  import {
    StatusBar,
    Tooltip,
    autoReposition,
    dismissable,
    floatingPopoverStyle,
  } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { perf } from "../../stores/perf.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { router } from "../../stores/router.svelte.js";
  import { codexCloudStatus } from "../../stores/codexCloud.svelte.js";
  import { SERVER_URL_CHANGE_EVENT } from "../../api/runtime.js";
  import { codexCloudStatusLine } from "../../utils/codexCloudStatus.js";
  import { ActivityIcon } from "../../icons.js";
  import {
    formatCount,
    formatRelativeTime,
    formatTimestamp,
  } from "../../utils/format.js";

  const RELATIVE_TIME_REFRESH_MS = 10_000;
  const CODEX_CLOUD_STATUS_REFRESH_MS = 10_000;
  const isMac = navigator.platform.toUpperCase().includes("MAC");
  const mod = isMac ? "⌘" : "Ctrl";
  let relativeTimeTick = $state(0);

  let progressText = $derived.by(() => {
    if (!sync.syncing || !sync.progress) return null;
    const p = sync.progress;
    if (p.detail) {
      if (p.sessions_total > 0) {
        return `${p.detail}:`;
      }
      return p.detail;
    }
    if (p.phase === "discovering" || p.phase === "scan") {
      return m.status_bar_scanning({
        project: p.current_project || "",
      });
    }
    if (p.phase === "syncing" || p.phase === "parse") {
      const pct = p.sessions_total > 0
        ? Math.round((p.sessions_done / p.sessions_total) * 100)
        : 0;
      return m.status_bar_syncing_percent({
        percent: pct,
        done: p.sessions_done,
        total: p.sessions_total,
      });
    }
    return m.status_bar_syncing();
  });

  // Separate from the description, so a narrow bar can shorten the words
  // and keep the count.
  let progressCount = $derived.by(() => {
    const p = sync.progress;
    if (!sync.syncing || !p?.detail || p.sessions_total <= 0) return null;
    const pct = Math.round((p.sessions_done / p.sessions_total) * 100);
    return `${pct}% (${p.sessions_done}/${p.sessions_total})`;
  });

  let progressTitle = $derived.by(() => {
    if (!sync.syncing || !sync.progress) return null;
    return sync.progress.hint || sync.progress.detail || null;
  });

  let lastSyncText = $derived.by(() => {
    // eslint-disable-next-line @typescript-eslint/no-unused-expressions -- reactive dependency: recompute relative time when the tick advances
    relativeTimeTick;
    return sync.lastSync
      ? formatRelativeTime(sync.lastSync)
      : null;
  });

  let lastSyncTimestamp = $derived(
    sync.lastSync ? formatTimestamp(sync.lastSync) : null,
  );

  let codexCloudLine = $derived(codexCloudStatusLine(codexCloudStatus.rows));

  // Read-only and archive-only backends cannot rebuild the archive.
  let canRebuildArchive = $derived(!sync.syncing && !sync.readOnly && !sync.archiveOnly);

  let failedRemoteHosts = $derived.by(() => {
    // eslint-disable-next-line @typescript-eslint/no-unused-expressions -- refresh relative times
    relativeTimeTick;
    return sync.remoteHosts.filter((host) => host.last_error).map((host) => ({
      ...host,
      text: host.last_sync
        ? m.status_bar_remote_sync_failed({ host: host.host, reason: host.last_error, time: formatRelativeTime(host.last_sync) })
        : m.status_bar_remote_sync_failed_never({ host: host.host, reason: host.last_error }),
    }));
  });

  // A remote failure opens its full text on click, tap or Enter and stays
  // open until dismissed; a hover tooltip closes right after a touch tap.
  const REMOTE_PANEL_ID = "remote-sync-detail";
  let openRemoteHost = $state<string | null>(null);
  let remotePanelEl = $state<HTMLElement>();
  let remotePanelStyle = $state("");
  const remoteTriggers: Record<string, HTMLButtonElement | undefined> = {};
  let openRemote = $derived(
    failedRemoteHosts.find((host) => host.host === openRemoteHost) ?? null,
  );
  $effect(() => {
    if (openRemoteHost && !openRemote) openRemoteHost = null;
  });

  $effect(() => {
    const host = openRemote?.host;
    const panel = remotePanelEl;
    const trigger = host ? remoteTriggers[host] : undefined;
    if (!host || !panel || !trigger) return;
    const place = () => {
      remotePanelStyle = floatingPopoverStyle({
        trigger: trigger.getBoundingClientRect(),
        viewportWidth: window.innerWidth,
        viewportHeight: window.innerHeight,
        popoverWidth: panel.offsetWidth,
        popoverHeight: panel.offsetHeight,
        align: "end",
        placement: "above",
        triggerGap: 8,
      });
    };
    place();
    const stopRepositioning = autoReposition(() => [panel, trigger], place);
    const stopDismiss = dismissable({
      owners: () => [panel, trigger],
      dismiss: () => (openRemoteHost = null),
      escapeFocus: () => trigger,
    });
    return () => {
      stopRepositioning();
      stopDismiss();
    };
  });

  let showSyncError = $derived(!sync.syncing && sync.lastSyncError !== null);
  let showArchiveNotice = $derived(
    sync.archiveStale || sync.syncPending || sync.upgradePending || sync.writesPaused,
  );

  onMount(() => {
    const interval = window.setInterval(() => {
      relativeTimeTick = Date.now();
    }, RELATIVE_TIME_REFRESH_MS);
    const loadCodexCloudStatus = () => {
      if (!document.hidden) void codexCloudStatus.load();
    };
    loadCodexCloudStatus();
    const codexCloudInterval = window.setInterval(
      loadCodexCloudStatus,
      CODEX_CLOUD_STATUS_REFRESH_MS,
    );
    // Some server switches skip the page reload; load at once so the
    // previous server's rows do not linger until the next poll.
    window.addEventListener(SERVER_URL_CHANGE_EVENT, loadCodexCloudStatus);
    return () => {
      window.clearInterval(interval);
      window.clearInterval(codexCloudInterval);
      window.removeEventListener(SERVER_URL_CHANGE_EVENT, loadCodexCloudStatus);
    };
  });
</script>

<StatusBar>
  {#snippet left()}
    {#if sync.stats}
      <span class="counts">
        <span>{m.status_bar_sessions({
          count: sync.stats.session_count,
          countLabel: formatCount(sync.stats.session_count),
        })}</span>
        <span class="sep">&middot;</span>
        <span>{m.status_bar_messages({
          count: sync.stats.message_count,
          countLabel: formatCount(sync.stats.message_count),
        })}</span>
        <span class="sep">&middot;</span>
        <span>{m.status_bar_projects({
          count: sync.stats.project_count,
          countLabel: formatCount(sync.stats.project_count),
        })}</span>
      </span>
    {/if}
  {/snippet}

  {#snippet right()}
    <button
      class="perf-toggle"
      class:active={perf.panelOpen}
      onclick={() => perf.togglePanel()}
      title={m.status_bar_open_performance_debug()}
    >
      <ActivityIcon size="12" strokeWidth="2" aria-hidden="true" />
      <span>{m.status_bar_perf()}</span>
    </button>
    <span class="sep">&middot;</span>
    {#if sync.remoteUnreachable}
      <button
        class="remote-warn"
        onclick={() => router.navigate("settings")}
        title={m.status_bar_remote_unreachable_title()}
      >
        {m.status_bar_remote_unreachable()}
      </button>
      <span class="sep">&middot;</span>
      <button class="remote-retry" onclick={() => void sync.retryStatus()}>
        {m.shared_retry()}
      </button>
      <span class="sep">&middot;</span>
    {/if}
    {#if sync.statusError}
      <button
        class="backend-warn"
        onclick={() => void sync.retryStatus()}
        title={sync.statusError}
      >
        {m.status_bar_status_unavailable()}
      </button>
      <span class="sep">&middot;</span>
    {/if}
    {#if sync.backendDegraded}
      <button
        class="backend-warn"
        onclick={() => sync.loadStats()}
        title={sync.backendDegradedMessage ?? m.status_bar_sync_not_ready()}
      >
        {m.status_bar_sync_not_ready()}
      </button>
      <span class="sep">&middot;</span>
    {/if}
    {#if codexCloudLine}
      {@const detail = codexCloudLine.detail}
      <!-- The tooltip class opts the bubble into the fixed overlay zoom
           compensation in app.css. -->
      <Tooltip focusable align="end" class="tooltip">
        {#snippet content()}
          <span class="codex-cloud-detail">{detail}</span>
        {/snippet}
        <span
          class="codex-cloud-status"
          class:codex-cloud-status--warn={codexCloudLine.warn}
        >
          {codexCloudLine.summary}
        </span>
      </Tooltip>
      <span class="sep">&middot;</span>
    {/if}
    {#if sync.isDesktop}
      <div class="zoom-controls">
        <button
          class="zoom-btn"
          onclick={() => ui.zoomOut()}
          disabled={ui.zoomLevel <= 67}
          title={m.status_bar_zoom_out({ shortcut: mod })}
        >
          &minus;
        </button>
        <button
          class="zoom-level"
          onclick={() => ui.resetZoom()}
          title={m.status_bar_reset_zoom({ shortcut: mod })}
        >
          {ui.zoomLevel}%
        </button>
        <button
          class="zoom-btn"
          onclick={() => ui.zoomIn()}
          disabled={ui.zoomLevel >= 200}
          title={m.status_bar_zoom_in({ shortcut: mod })}
        >
          +
        </button>
      </div>
      <span class="sep">&middot;</span>
    {/if}
    {#if sync.updateAvailable && !sync.isDesktop}
      {@const latestVersion = sync.latestVersion ?? ""}
      <button
        class="update-available"
        onclick={() => (ui.activeModal = "update")}
        title={m.status_bar_update_available_title({ version: latestVersion })}
      >
        {m.status_bar_update_available()}
      </button>
      <span class="sep">&middot;</span>
    {/if}
    {#if sync.versionMismatch}
      <button
        class="version-warn"
        onclick={() => window.location.reload()}
        title={m.status_bar_version_mismatch_title()}
      >
        {m.status_bar_version_mismatch()}
      </button>
    {/if}
    {#if showArchiveNotice}
      {#if sync.versionMismatch}<span class="sep">&middot;</span>{/if}
      {#if sync.archiveStale && sync.syncing && sync.progress?.resync}
        <span class="archive-warn" role="status">{m.status_bar_archive_rebuilding()}</span>
      {:else if sync.archiveStale && canRebuildArchive}
        <button class="archive-warn archive-rebuild" onclick={() => sync.triggerSync()}>
          {m.status_bar_archive_stale_rebuild()}
        </button>
      {:else if sync.upgradePending}
        <span class="archive-warn" role="status">{m.status_bar_upgrade_pending()}</span>
        {#if sync.writesPaused}<span class="sep">&middot;</span><span class="archive-warn" role="status">{m.status_bar_writes_paused()}</span>{/if}
      {:else if sync.writesPaused}
        <span class="archive-warn" role="status">{m.status_bar_writes_paused()}</span>
      {:else}
        <span class="archive-warn" role="status">{m.status_bar_archive_stale()}</span>
      {/if}
    {/if}
    {#if showSyncError}
      {#if sync.versionMismatch || showArchiveNotice}<span class="sep">&middot;</span>{/if}
      <span class="sync-error" role="alert" title={sync.lastSyncError ?? undefined}>
        {m.status_bar_sync_failed()}
      </span>
    {/if}
    {#each failedRemoteHosts as host, index (host.host)}
      {#if sync.versionMismatch || showArchiveNotice || showSyncError || index > 0}<span class="sep">&middot;</span>{/if}
      <button
        class="remote-sync-trigger"
        bind:this={remoteTriggers[host.host]}
        aria-expanded={openRemote?.host === host.host}
        aria-controls={openRemote?.host === host.host ? REMOTE_PANEL_ID : undefined}
        onclick={() => (openRemoteHost = openRemoteHost === host.host ? null : host.host)}
      >
        <span class="sync-error remote-sync-label">{m.status_bar_sync_failed()}</span>
        <span class="sep remote-sync-label">&middot;</span>
        <span class="sync-error remote-sync-error">{host.text}</span>
      </button>
    {/each}
    {#if openRemote}
      <!-- Fixed, so the scrolling right group does not clip it; the tooltip
           class opts it into the overlay zoom compensation in app.css. -->
      <div
        id={REMOTE_PANEL_ID}
        class="kit-popover-card tooltip remote-sync-detail"
        style={remotePanelStyle}
        bind:this={remotePanelEl}
      >
        <span>{openRemote.text}</span>
      </div>
    {/if}
    {#if progressText}
      {#if sync.versionMismatch || showArchiveNotice || showSyncError || failedRemoteHosts.length}<span class="sep">&middot;</span>{/if}
      <span class="sync-progress" title={progressTitle ?? undefined}>
        {#if progressCount}
          <span class="sync-progress-description">{progressText}</span>
          <span>{progressCount}</span>
        {:else}
          {progressText}
        {/if}
      </span>
    {:else if lastSyncText}
      {#if sync.versionMismatch || showArchiveNotice || showSyncError || failedRemoteHosts.length}<span class="sep">&middot;</span>{/if}
      <span title={lastSyncTimestamp ?? undefined}>
        {m.status_bar_synced_ago({ time: lastSyncText })}
      </span>
    {/if}
    {#if sync.serverVersion}
      {#if sync.versionMismatch || showArchiveNotice || showSyncError || failedRemoteHosts.length || progressText || sync.lastSync}
        <span class="sep">&middot;</span>
      {/if}
      <button
        class="version"
        title={m.status_bar_build({ commit: sync.serverVersion.commit })}
        onclick={() => {
          if (ui.activeModal === "resync" && sync.syncing) return;
          ui.activeModal = "about";
        }}
      >
        {sync.serverVersion.version}
      </button>
    {/if}
  {/snippet}
</StatusBar>

<style>
  .counts {
    display: flex;
    align-items: center;
    gap: 4px;
    min-width: 0;
    overflow: hidden;
    white-space: nowrap;
  }

  .sep {
    color: var(--border-default);
  }

  .archive-warn {
    color: var(--accent-orange);
  }

  .archive-rebuild:hover {
    text-decoration: underline;
  }

  .sync-error {
    color: var(--accent-red);
    font-weight: 500;
  }

  /* While a remote host is failing or the archive has a warning, the counts
     keep only their own width, so the right group, where these sit, gets the
     rest of the bar.
     Below 760px the counts are hidden and the empty section would otherwise
     hold half the bar. The extra class outranks kit-ui's scoped rule. */
  :global(.kit-status-bar:has(.remote-sync-trigger, .remote-retry, .archive-warn) .kit-status-bar__section.kit-status-bar__section--left) {
    flex: 0 1 auto;
  }

  /* When the right group does not fit, it overflows at its end rather than
     its start: the warnings and errors that come first stay in view, and
     the rest scrolls in by swipe or keyboard focus instead of being cut off
     out of reach. The Perf toggle's auto margin keeps the group
     right-aligned whenever it fits. */
  :global(.kit-status-bar .kit-status-bar__section.kit-status-bar__section--right:has(.remote-sync-trigger, .remote-retry, .archive-warn)) {
    justify-content: flex-start;
    overflow-x: auto;
    scrollbar-width: none;
  }

  /* A remote failure shrinks to its minimum before the version does. Its
     width is capped so a long reason ellipsizes on one line after the host
     instead of filling the bar; the full text opens in the panel. */
  .remote-sync-trigger {
    display: inline-flex;
    flex-shrink: 1000;
    min-width: 5.5em;
    max-width: min(28rem, 40vw);
  }

  .remote-sync-trigger:hover {
    box-shadow: inset 0 -1px var(--accent-red);
  }

  .remote-sync-label {
    display: none;
  }

  @media (max-width: 760px) {
    .remote-sync-trigger {
      gap: var(--space-2);
      min-width: 14em;
      max-width: none;
    }

    .remote-sync-label {
      display: inline;
      flex: none;
    }
  }

  .remote-sync-detail {
    position: fixed;
    z-index: var(--z-popover);
    width: max-content;
    max-width: min(24rem, calc(100vw - 16px));
    box-shadow: var(--shadow-sm);
    padding: var(--space-4) var(--space-5);
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    line-height: 1.45;
    white-space: normal;
    overflow-wrap: anywhere;
  }

  .remote-sync-error {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* Plain accent green is about 3:1 on the light status bar; mixing toward
     primary ink keeps the hue and clears 4.5:1 in both themes. */
  .sync-progress {
    display: contents;
    color: color-mix(in srgb, var(--accent-green) 65%, var(--text-primary));
  }

  .sync-progress-description {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .codex-cloud-status {
    font-size: 10px;
    white-space: nowrap;
    cursor: default;
  }

  .codex-cloud-status--warn {
    color: var(--accent-red);
    font-weight: 500;
  }

  /* The detail is one line per fact; long home paths break anywhere to
   * stay inside the bubble. */
  .codex-cloud-detail {
    white-space: pre-line;
    overflow-wrap: anywhere;
  }

  :global(.kit-status-bar__section--right:has(.remote-sync-trigger, .remote-retry, .archive-warn)) .perf-toggle {
    margin-left: auto;
  }

  .perf-toggle {
    height: 18px;
    display: flex;
    align-items: center;
    gap: var(--space-2);
    padding: 0 5px;
    border-radius: var(--radius-sm);
    color: var(--text-muted);
    font-size: 10px;
    cursor: pointer;
  }

  .perf-toggle:hover,
  .perf-toggle.active {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .update-available {
    color: var(--accent-blue);
    font-size: 10px;
    cursor: pointer;
    font-weight: 500;
  }

  .update-available:hover {
    text-decoration: underline;
  }

  .version-warn {
    color: var(--accent-red);
    font-size: 10px;
    cursor: pointer;
    font-weight: 500;
  }

  .version-warn:hover {
    text-decoration: underline;
  }

  .remote-warn {
    color: var(--accent-red);
    font-size: 10px;
    cursor: pointer;
    font-weight: 500;
  }

  .backend-warn {
    color: var(--accent-red);
    font-size: 10px;
    cursor: pointer;
    font-weight: 500;
  }

  .remote-warn:hover,
  .backend-warn:hover {
    text-decoration: underline;
  }

  /* Retry reads as the bar's muted link, apart from the red warning. */
  .remote-retry {
    flex-shrink: 0;
    color: var(--text-muted);
    font-size: 10px;
    font-weight: 500;
    cursor: pointer;
  }

  .remote-retry:hover {
    color: var(--text-primary);
    text-decoration: underline;
  }

  .version {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--text-muted);
    cursor: pointer;
  }

  /* Ellipsize rather than cut a glyph at the bar's edge; the About dialog
     has the full version. */
  :global(.kit-status-bar__section--right:has(.remote-sync-trigger)) .version {
    min-width: 2.5em;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .version:hover {
    color: var(--text-secondary);
  }

  .zoom-controls {
    display: flex;
    align-items: center;
    gap: 1px;
  }

  .zoom-btn {
    width: 18px;
    height: 16px;
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 11px;
    font-weight: 500;
    color: var(--text-muted);
    border-radius: var(--radius-sm);
    line-height: 1;
  }

  .zoom-btn:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .zoom-level {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--text-muted);
    padding: 0 2px;
    min-width: 32px;
    text-align: center;
    border-radius: var(--radius-sm);
  }

  .zoom-level:hover {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }

  @media (max-width: 760px) {
    .counts {
      display: none;
    }
  }
</style>
