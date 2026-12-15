import { StarredService } from "../api/generated/index";
import { generatedErrorMessage } from "../api/runtime.js";

const STORAGE_KEY = "agentsview-starred-sessions";
const RESTORE_RETRY_DELAY_MS = 250;

type RestoreRefresh = {
  afterReadId: number;
  retryAfterReadId: number | null;
  timer: ReturnType<typeof setTimeout> | null;
};

class StarredStore {
  // Seed from localStorage so legacy stars are visible immediately,
  // before the async server load and migration complete.
  ids: Set<string> = $state(readLocalStorage());
  filterOnly: boolean = $state(false);
  errors: Record<string, string> = $state({});
  private loaded = false;
  private loading: Promise<void> | null = null;
  /** Global mutation counter for load/migration staleness detection. */
  private mutationVersion = 0;
  /** Sequence requests by start time but only advance the applied snapshot on success. */
  private refreshId = 0;
  private appliedRefreshId = 0;
  /** Keep a restore's retry until a read can actually reconcile it. */
  private restoreRefresh: RestoreRefresh | null = null;
  /** Per-session promise chains to serialize server mutations. */
  private queues: Map<string, Promise<void>> = new Map();
  private retryCount = 0;
  private retryTimer: ReturnType<typeof setTimeout> | null = null;
  private reconcileTimer: ReturnType<typeof setTimeout> | null = null;
  private reconcileRetries = 0;

  async load() {
    if (this.loaded) return;
    if (this.loading) return this.loading;
    this.loading = this.doLoad();
    return this.loading;
  }

  private async doLoad() {
    const mutVer = this.mutationVersion;
    const rid = ++this.refreshId;
    try {
      const res = await StarredService.getApiV1Starred();
      this.applyRefresh(res.session_ids, mutVer, rid);
      try {
        await this.migrateLocalStorage();
      } finally {
        // Mark loaded after migration completes (or fails) so
        // concurrent load() callers don't see partially-initialized
        // state. Only set when listStarred succeeded.
        this.loaded = true;
        this.cancelRetry();
      }
    } catch {
      const local = readLocalStorage();
      if (local.size > 0 && this.appliedRefreshId === 0) {
        if (this.mutationVersion === mutVer) {
          // No server snapshot or mutations during load — safe to replace.
          this.ids = local;
        } else {
          // Mutations occurred — merge local stars into current
          // optimistic state so legacy IDs aren't lost, but skip
          // IDs with in-flight mutations to avoid resurrecting
          // explicitly unstarred sessions.
          const merged = new Set(this.ids);
          for (const id of local) {
            if (!this.queues.has(id)) merged.add(id);
          }
          this.ids = merged;
        }
      }
      this.scheduleRetry();
    } finally {
      this.loading = null;
    }
  }

  private cancelRetry() {
    if (this.retryTimer !== null) {
      clearTimeout(this.retryTimer);
      this.retryTimer = null;
    }
    this.retryCount = 0;
  }

  private scheduleRetry() {
    if (this.retryTimer !== null) return;
    if (this.retryCount >= 3) return;
    const delay = 2000 * 2 ** this.retryCount;
    this.retryCount++;
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null;
      void this.load();
    }, delay);
  }

  private async migrateLocalStorage() {
    const local = readLocalStorage();
    if (local.size === 0) return;

    const toMigrate = [...local].filter((id) => !this.ids.has(id));
    if (toMigrate.length > 0) {
      try {
        await StarredService.postApiV1StarredBulk({ session_ids: toMigrate });
      } catch {
        // Bulk star failed — merge into memory and preserve
        // localStorage for retry on next page reload.
        const merged = new Set(this.ids);
        for (const id of toMigrate) merged.add(id);
        this.ids = merged;
        return;
      }
      // Server has the data — clear localStorage immediately so
      // stale IDs are never re-migrated on a later reload.
      clearLocalStorage();
      if (this.queues.size > 0) return;
      const mutVer = this.mutationVersion;
      const rid = ++this.refreshId;
      try {
        const refreshed = await StarredService.getApiV1Starred();
        this.applyRefresh(refreshed.session_ids, mutVer, rid);
      } catch {
        // Refresh failed — don't merge toMigrate IDs because
        // the server silently skips stale session IDs during
        // bulk star. Merging unverified IDs would introduce
        // phantom stars. Schedule retried reconciliation so
        // the correct server state is fetched once connectivity
        // recovers.
        this.scheduleReconcile();
      }
    } else {
      clearLocalStorage();
    }
  }

  isStarred(sessionId: string): boolean {
    return this.ids.has(sessionId);
  }

  toggle(sessionId: string) {
    if (this.ids.has(sessionId)) {
      this.unstar(sessionId);
    } else {
      this.star(sessionId);
    }
  }

  star(sessionId: string) {
    if (this.ids.has(sessionId)) return;
    const next = new Set(this.ids);
    next.add(sessionId);
    this.ids = next;
    this.mutationVersion++;
    this.enqueue(sessionId, () => {
      return StarredService.putApiV1SessionsByIdStar({
        id: sessionId,
      });
    });
  }

  unstar(sessionId: string) {
    if (!this.ids.has(sessionId)) return;
    const next = new Set(this.ids);
    next.delete(sessionId);
    this.ids = next;
    this.mutationVersion++;
    // Mirror into localStorage while the legacy key exists so
    // a migration retry doesn't re-star this session.
    removeFromLocalStorage(sessionId);
    this.enqueue(sessionId, () => {
      return StarredService.deleteApiV1SessionsByIdStar({
        id: sessionId,
      });
    });
  }

  private enqueue(sessionId: string, op: () => Promise<unknown>) {
    delete this.errors[sessionId];
    const prev = this.queues.get(sessionId) ?? Promise.resolve();
    const chain: Promise<void> = prev
      .then(
        () => op(),
        () => op(),
      )
      .then(
        () => {
          delete this.errors[sessionId];
        },
        (error) => {
          this.errors[sessionId] = generatedErrorMessage(error);
        },
      )
      .then(() => {
        if (this.queues.get(sessionId) === chain) {
          this.queues.delete(sessionId);
        }
        void this.refresh();
      });
    this.queues.set(sessionId, chain);
  }

  refreshAfterRestore(): Promise<void> {
    this.clearRestoreRefresh();
    this.restoreRefresh = { afterReadId: this.refreshId, retryAfterReadId: null, timer: null };
    return this.refresh();
  }

  /**
   * Refresh visible stars after a restore or a completed star mutation.
   * If a mutation is still pending, its completion will refresh instead.
   */
  async refresh(): Promise<void> {
    if (this.queues.size > 0) return;
    const mutVer = this.mutationVersion;
    const rid = ++this.refreshId;
    try {
      const res = await StarredService.getApiV1Starred();
      this.applyRefresh(res.session_ids, mutVer, rid);
    } catch {
      this.retryRestoreRefresh(mutVer, rid);
    }
  }

  private retryRestoreRefresh(mutationVersion: number, readId: number) {
    const restore = this.restoreRefresh;
    if (!restore || readId <= restore.afterReadId || this.mutationVersion !== mutationVersion) {
      return;
    }

    if (restore.retryAfterReadId !== null) {
      // Only a usable failure from a read started after the timer ends the retry.
      if (readId > restore.retryAfterReadId) this.clearRestoreRefresh();
      return;
    }
    if (restore.timer !== null) return;
    restore.timer = setTimeout(() => {
      if (this.restoreRefresh !== restore) return;
      restore.timer = null;
      restore.retryAfterReadId = this.refreshId;
      // A queued mutation will read on completion if it blocks this attempt.
      void this.refresh();
    }, RESTORE_RETRY_DELAY_MS);
  }

  private clearRestoreRefresh() {
    const timer = this.restoreRefresh?.timer;
    if (timer != null) clearTimeout(timer);
    this.restoreRefresh = null;
  }

  private applyRefresh(ids: string[], mutationVersion: number, refreshId: number) {
    if (this.mutationVersion !== mutationVersion || refreshId <= this.appliedRefreshId) return;
    this.appliedRefreshId = refreshId;
    this.ids = new Set(ids);
    if (this.restoreRefresh && refreshId > this.restoreRefresh.afterReadId) {
      this.clearRestoreRefresh();
    }
  }

  /**
   * Retried reconciliation for post-migration refresh failures.
   * Unlike refresh (a single read), this retries
   * with backoff so migrated IDs eventually appear even if the
   * server is still temporarily unavailable.
   */
  private scheduleReconcile() {
    if (this.reconcileTimer !== null) return;
    if (this.reconcileRetries >= 3) return;
    const delay = 2000 * 2 ** this.reconcileRetries;
    this.reconcileRetries++;
    this.reconcileTimer = setTimeout(() => {
      this.reconcileTimer = null;
      if (this.queues.size > 0) {
        // The last queued mutation will refresh once it settles.
        this.reconcileRetries = 0;
        return;
      }
      const mutVer = this.mutationVersion;
      const rid = ++this.refreshId;
      StarredService.getApiV1Starred()
        .then((res) => {
          this.applyRefresh(res.session_ids, mutVer, rid);
          this.reconcileRetries = 0;
        })
        .catch(() => {
          this.scheduleReconcile();
        });
    }, delay);
  }

  get count(): number {
    return this.ids.size;
  }
}

function readLocalStorage(): Set<string> {
  try {
    const raw = localStorage?.getItem(STORAGE_KEY);
    if (raw) {
      const arr: unknown = JSON.parse(raw);
      if (Array.isArray(arr)) {
        return new Set(arr.filter((id): id is string => typeof id === "string"));
      }
    }
  } catch {
    // ignore
  }
  return new Set();
}

function clearLocalStorage() {
  try {
    localStorage?.removeItem(STORAGE_KEY);
  } catch {
    // ignore
  }
}

/** Remove a single ID from localStorage (if the key exists). */
function removeFromLocalStorage(id: string) {
  try {
    const raw = localStorage?.getItem(STORAGE_KEY);
    if (!raw) return;
    const arr: unknown = JSON.parse(raw);
    if (!Array.isArray(arr)) return;
    const filtered = arr.filter((v: unknown) => v !== id);
    if (filtered.length === arr.length) return;
    if (filtered.length === 0) {
      localStorage?.removeItem(STORAGE_KEY);
    } else {
      localStorage?.setItem(STORAGE_KEY, JSON.stringify(filtered));
    }
  } catch {
    // ignore
  }
}

export function createStarredStore(): StarredStore {
  return new StarredStore();
}

export const starred = createStarredStore();
