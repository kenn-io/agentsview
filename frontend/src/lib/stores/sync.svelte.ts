import { whileVisible } from "@kenn-io/kit-ui";
import { supportsLiveSessionUpdates } from "../api/remoteVersion.js";
import type { LiveSource } from "../api/client.js";
import { triggerResync, triggerSync, watchSession, type SyncHandle } from "../api/client.js";
import { MetadataService, SyncService } from "../api/generated/index";
import { ApiError, isAbortError, isRemoteConnection } from "../api/runtime.js";
import { failureMessage } from "../utils/failure.js";
import { m } from "../i18n/index.js";
import { reportSyncFailed } from "../utils/telemetry.js";
import { fileReferences } from "./file-references.svelte.js";
import { events } from "./events.svelte.js";
import type {
  SyncProgress,
  SyncSyncStats as SyncStats,
  DbStats as Stats,
  VersionInfo,
  RemoteHostStatus,
} from "../api/generated/index.js";
import type { DbSessionTiming as SessionTiming } from "../api/generated/index.js";

type SyncCompleteListener = () => void;

/**
 * Sync, or rebuild the archive when the server says a plain sync cannot bring
 * it current. A daemon with a stale archive answers /sync with 409 until the
 * required full rebuild runs.
 */
function syncOrRebuild(onProgress?: (p: SyncProgress) => void): SyncHandle {
  let current = triggerSync(onProgress);
  const done = current.done.catch((err: unknown) => {
    if (!(err instanceof ApiError && err.status === 409)) throw err;
    current = triggerResync(onProgress);
    return current.done;
  });
  return { abort: () => current.abort(), done };
}

const POLL_INTERVAL_MS = 10_000;

/**
 * Compare two commit hashes, tolerating short vs full SHA.
 * Returns true when both are known and they disagree.
 * Uses prefix comparison only when one hash is shorter
 * than the other (i.e. an abbreviation).
 */
export function commitsDisagree(a: string | undefined, b: string | undefined): boolean {
  if (!a || !b) return false;
  if (a === "unknown" || b === "unknown") return false;
  if (a === b) return false;
  if (a.length === b.length) return true;
  const minLen = Math.min(a.length, b.length);
  return a.slice(0, minLen) !== b.slice(0, minLen);
}

type SyncRead = "status" | "stats" | "version";

class SyncStore {
  collectionOff: boolean | null = $state(null);
  archiveStale: boolean = $state(false);
  syncPending: boolean = $state(false);
  upgradePending: boolean = $state(false);
  writesPaused: boolean = $state(false);

  remoteHosts: RemoteHostStatus[] = $state([]);
  syncing: boolean = $state(false);
  // Message from the last sync or resync that failed, cleared when one
  // succeeds. The header Sync button has no other place to report it.
  lastSyncError: string | null = $state(null);
  progress: SyncProgress | null = $state(null);
  lastSync: string | null = $state(null);
  lastSyncStats: SyncStats | null = $state(null);
  stats: Stats | null = $state(null);
  serverVersion: VersionInfo | null = $state(null);
  versionMismatch: boolean = $state(false);
  // True when connected to a remote server that the browser cannot
  // reach (network error, CSP block, or the server being down).
  // Surfaced in the status bar so the failure is not silent.
  remoteUnreachable: boolean = $state(false);
  // True when the backend process answers but one of its dependencies
  // is not ready yet, such as a PostgreSQL-backed server before PG
  // becomes reachable.
  backendDegraded: boolean = $state(false);
  backendDegradedMessage: string | null = $state(null);
  // Why the status, stats, or version read from a local server last failed,
  // when neither flag above covers it. Each read clears only its own entry
  // when it succeeds, so one read recovering does not hide another that is
  // still failing. Surfaced in the status bar so stale sync times and counts
  // are not silent.
  private failedReads = $state<Record<SyncRead, string | null>>({
    status: null,
    stats: null,
    version: null,
  });

  // What a local daemon is doing before it can serve sessions, such as
  // updating a large archive after an upgrade.
  daemonStarting: string | null = $state(null);
  // The daemon was starting at some point since the last good status read, so
  // it may be another version with other data, even if that start failed.
  private reloadAfterStart = false;

  get statusError(): string | null {
    return this.failedReads.status ?? this.failedReads.stats ?? this.failedReads.version;
  }
  updateAvailable: boolean = $state(false);
  latestVersion: string | null = $state(null);
  readonly buildCommit: string = import.meta.env.VITE_BUILD_COMMIT;
  readonly isDesktop: boolean =
    typeof window !== "undefined" && new URLSearchParams(window.location.search).has("desktop");

  get remoteLiveAllowed(): boolean {
    return (
      !isRemoteConnection() ||
      (this.serverVersion !== null && supportsLiveSessionUpdates(this.serverVersion.api_version))
    );
  }

  get readOnly(): boolean {
    return this.serverVersion?.read_only === true;
  }

  get archiveOnly(): boolean {
    return this.serverVersion?.archive_only === true;
  }

  // False until version metadata arrives, so a copied archive never
  // offers host actions while it loads.
  get hostSessionActionsAvailable(): boolean {
    return this.serverVersion !== null && this.serverVersion.host_paths_detached !== true;
  }

  private watchEventSource: LiveSource | null = null;
  private stopWatching?: () => void;
  private recoverSession?: () => void;
  private pollVisibilityHandler: (() => void) | null = null;
  private pollTimer: ReturnType<typeof setInterval> | null = null;
  private unsubscribeStats: (() => void) | null = null;
  private lastStatsParams: {
    include_one_shot?: boolean;
    include_automated?: boolean;
  } = { include_one_shot: true };
  private statsRequest = 0;
  private appliedStatsRequest = 0;
  private syncCompleteListeners: SyncCompleteListener[] = [];
  private statusHydrated = false;
  private pendingHydration = false;
  private statusProgressActive = false;

  /** Register a callback invoked after any sync completes. */
  onSyncComplete(listener: SyncCompleteListener) {
    this.syncCompleteListeners.push(listener);
  }

  private notifySyncComplete() {
    for (const fn of this.syncCompleteListeners) {
      fn();
    }
  }

  /** Record whether the backend process responded. Only flags a
   * failure when a remote server is configured — local failures are
   * handled by the visibility health check, which reloads the page.
   * A successful liveness-style response does not prove PG-backed
   * reads are healthy, so it must not clear backendDegraded. */
  private markRemoteReachable(reachable: boolean) {
    if (reachable) {
      this.remoteUnreachable = false;
      return;
    }
    this.clearBackendDegraded();
    if (isRemoteConnection()) {
      this.remoteUnreachable = true;
    }
  }

  markBackendDegraded(message = m.status_bar_sync_not_ready()) {
    this.remoteUnreachable = false;
    this.backendDegraded = true;
    this.backendDegradedMessage = message;
  }

  clearBackendDegraded() {
    this.backendDegraded = false;
    this.backendDegradedMessage = null;
  }

  private markBackendFailure(error: unknown, read: SyncRead) {
    if (error instanceof ApiError && error.code === "daemon_starting") {
      this.clearBackendDegraded();
      this.failedReads = { status: null, stats: null, version: null };
      this.daemonStarting = error.message;
      this.reloadAfterStart = true;
      return;
    }
    this.daemonStarting = null;
    if (error instanceof ApiError && error.status >= 500) {
      this.markBackendDegraded();
      return;
    }
    this.markRemoteReachable(false);
    if (!isRemoteConnection()) this.failedReads[read] = failureMessage(error);
  }

  /** Re-read every source of the status bar after a failure it reported. */
  async retryStatus(): Promise<void> {
    if (this.failedReads.version !== null) await this.loadVersion();
    await this.loadStatus();
    await this.loadStats();
  }

  async loadStatus(refreshStats = false) {
    try {
      const status = await SyncService.getApiV1SyncStatus();
      this.markRemoteReachable(true);
      this.failedReads.status = null;
      const restarted = this.reloadAfterStart;
      this.reloadAfterStart = false;
      this.daemonStarting = null;
      if (this.serverVersion === null || restarted) {
        await this.loadVersion({ updateBackendHealth: false });
      }
      const newLastSync = status.last_sync || null;
      const isInitial = !this.statusHydrated;
      this.statusHydrated = true;
      const changed = newLastSync !== null && newLastSync !== this.lastSync;
      this.lastSync = newLastSync;
      this.remoteHosts = status.remote_hosts ?? [];
      this.lastSyncStats = status.stats ?? null;
      this.collectionOff = status.collection_off ?? null;
      this.archiveStale = status.archive_stale === true;
      this.syncPending = status.sync_pending === true;
      this.upgradePending = status.upgrade_pending === true;
      this.writesPaused = status.writes_paused === true;
      const statusProgress = status.progress ?? null;
      let statusProgressCompleted = false;
      if (statusProgress) {
        this.statusProgressActive = true;
        this.syncing = true;
        this.progress = statusProgress;
      } else if (this.statusProgressActive) {
        this.statusProgressActive = false;
        this.syncing = false;
        this.progress = null;
        statusProgressCompleted = true;
      }
      const shouldRetryStats = this.backendDegraded;
      // Suppress notifications on initial hydration and
      // when a local sync just completed (pendingHydration).
      if (this.pendingHydration) {
        this.pendingHydration = false;
      } else if (statusProgress) {
        return;
      } else if (statusProgressCompleted || restarted) {
        await this.loadStats();
        this.notifySyncComplete();
      } else if (changed && !isInitial) {
        await this.loadStats();
        this.notifySyncComplete();
      } else if (shouldRetryStats || refreshStats) {
        await this.loadStats();
      }
    } catch (error) {
      this.markBackendFailure(error, "status");
      this.pendingHydration = false;
    }
  }

  startPolling() {
    this.stopPolling();
    // Remote imports can change totals without advancing the local sync time.
    this.unsubscribeStats = events.subscribeDebounced(() => void this.loadStats());
    this.pollVisibilityHandler = () => {
      if (!document.hidden) void this.loadStatus(this.readOnly);
    };
    document.addEventListener("visibilitychange", this.pollVisibilityHandler);
    this.pollTimer = setInterval(() => {
      this.recoverSession?.();
      this.pollVisibilityHandler?.();
    }, POLL_INTERVAL_MS);
  }

  stopPolling() {
    this.unsubscribeStats?.();
    this.unsubscribeStats = null;
    if (this.pollVisibilityHandler) {
      document.removeEventListener("visibilitychange", this.pollVisibilityHandler);
      this.pollVisibilityHandler = null;
    }
    if (this.pollTimer) {
      clearInterval(this.pollTimer);
      this.pollTimer = null;
    }
  }

  async loadStats(params = this.lastStatsParams) {
    this.lastStatsParams = params;
    const request = ++this.statsRequest;
    try {
      const result = await MetadataService.getApiV1Stats(params);
      if (params !== this.lastStatsParams || request < this.appliedStatsRequest) return;
      this.appliedStatsRequest = request;
      this.stats = result;
      this.clearBackendDegraded();
      this.failedReads.stats = null;
    } catch (error) {
      if (params !== this.lastStatsParams || request < this.appliedStatsRequest) return;
      this.appliedStatsRequest = request;
      this.markBackendFailure(error, "stats");
    }
  }

  async loadVersion(opts: { updateBackendHealth?: boolean } = {}) {
    const updateBackendHealth = opts.updateBackendHealth ?? true;
    try {
      this.serverVersion = await MetadataService.getApiV1Version();
      fileReferences.enabled = this.serverVersion.docbank_enabled === true;
      events.setAvailable(this.serverVersion.read_only !== true);
      this.markRemoteReachable(true);
      this.failedReads.version = null;
      this.versionMismatch = commitsDisagree(this.buildCommit, this.serverVersion.commit);
    } catch (error) {
      events.settleStartup();
      if (updateBackendHealth) {
        this.markBackendFailure(error, "version");
      }
      console.warn("Failed to load version info:", error);
    }
  }

  async checkForUpdate() {
    // Desktop app uses the native Tauri updater; the
    // Go backend endpoint checks upstream releases which
    // is irrelevant and potentially wrong for forks.
    if (this.isDesktop) return;
    try {
      const result = await MetadataService.getApiV1UpdateCheck();
      this.updateAvailable = result.update_available;
      this.latestVersion = result.latest_version ?? null;
    } catch (error) {
      console.warn("Failed to check for updates:", error);
    }
  }

  triggerSync(onComplete?: () => void) {
    if (this.archiveOnly) return;
    if (this.readOnly) {
      void this.refreshReadOnly(onComplete);
      return;
    }
    // A stale archive only becomes current through a full rebuild, which a
    // plain sync does not run on a daemon with a sync engine.
    this.runSync(this.archiveStale ? triggerResync : syncOrRebuild, onComplete);
  }

  triggerResync(onComplete?: () => void, onError?: (err: Error) => void): boolean {
    if (this.archiveOnly) return false;
    if (this.readOnly) {
      onError?.(new Error("Full resync is unavailable for read-only backends."));
      return false;
    }
    return this.runSync(triggerResync, onComplete, onError);
  }

  private async refreshReadOnly(onComplete?: () => void): Promise<boolean> {
    if (this.syncing) return false;
    this.syncing = true;
    this.progress = null;
    this.statusProgressActive = false;
    try {
      this.pendingHydration = true;
      await Promise.all([this.loadStatus(), this.loadStats()]);
      this.notifySyncComplete();
      onComplete?.();
      return true;
    } finally {
      this.syncing = false;
      this.progress = null;
    }
  }

  private runSync(
    syncFn: (onProgress?: (p: SyncProgress) => void) => SyncHandle,
    onComplete?: () => void,
    onError?: (err: Error) => void,
  ): boolean {
    if (this.syncing) return false;
    this.syncing = true;
    this.progress = null;
    this.statusProgressActive = false;

    const finalizeSync = () => {
      this.syncing = false;
      this.progress = null;
    };

    const handle = syncFn((p: SyncProgress) => {
      this.progress = p;
    });

    handle.done
      .then((s: SyncStats) => {
        this.lastSyncError = null;
        this.lastSyncStats = s;
        void this.loadStats();
        finalizeSync();
        this.notifySyncComplete();
        // Hydrate the authoritative server timestamp.
        // pendingHydration suppresses the notification so
        // the poll path won't double-fire.
        this.pendingHydration = true;
        void this.loadStatus();
        onComplete?.();
      })
      .catch((err: unknown) => {
        if (isAbortError(err)) {
          return;
        }
        finalizeSync();
        if (err instanceof Error) {
          onError?.(err);
        } else {
          onError?.(new Error("Sync failed"));
        }
      });

    handle.done.catch((err: unknown) => {
      if (isAbortError(err)) return;
      this.lastSyncError = err instanceof Error ? err.message : "Sync failed";
      reportSyncFailed(err);
    });

    return true;
  }

  watchSession(
    sessionId: string,
    onUpdate: () => Promise<boolean>,
    onTiming?: (t: SessionTiming) => void,
  ) {
    this.unwatchSession();
    let settle!: (seen: boolean) => void;
    const ready = new Promise<boolean>((resolve) => {
      const timer = setTimeout(() => settle(false), 1000);
      settle = (seen) => {
        clearTimeout(timer);
        resolve(seen);
      };
    });
    const open = () => {
      this.closeSessionStream();
      let generation = 0;
      const refresh = (event?: Event) => {
        const current = ++generation;
        const receipt = (event as (Event & { receipt?: string }) | undefined)?.receipt;
        void onUpdate().then((success) => {
          if (
            success &&
            receipt !== undefined &&
            current === generation &&
            this.watchEventSource === es
          )
            es.acknowledge(receipt);
        });
      };
      this.watchEventSource = watchSession(sessionId, refresh, onTiming);
      const es = this.watchEventSource;
      es.addEventListener("error", () => {
        if (this.watchEventSource !== es) return;
        settle(false);
      });
      es.addEventListener("session_missing", () => {
        if (this.watchEventSource !== es) return;
        settle(false);
        refresh();
      });
      es.addEventListener("session_ready", (event) => {
        if (this.watchEventSource !== es) return;
        settle(true);
        refresh(event);
      });
    };
    if (typeof document === "undefined") {
      open();
      this.stopWatching = () => this.closeSessionStream();
      return ready;
    }
    let initial = true;
    this.stopWatching = whileVisible(() => {
      open();
      if (!initial) void onUpdate();
      return () => this.closeSessionStream();
    });
    initial = false;
    if (!this.watchEventSource) settle(false);

    // A stream can fail without the tab ever becoming hidden.
    this.recoverSession = () => {
      if (this.watchEventSource?.readyState === 2) open();
    };
    return ready;
  }

  unwatchSession() {
    this.recoverSession = undefined;
    this.stopWatching?.();
    this.stopWatching = undefined;
  }

  private closeSessionStream() {
    if (this.watchEventSource) {
      this.watchEventSource.close();
      this.watchEventSource = null;
    }
  }
}

export const sync = new SyncStore();
