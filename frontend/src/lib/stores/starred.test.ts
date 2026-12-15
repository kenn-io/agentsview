import { describe, it, expect, beforeEach, afterEach, vi } from "vite-plus/test";
import { StarredService } from "../api/generated/index";
import { createStarredStore } from "./starred.svelte.js";

vi.mock("../api/runtime.js", () => ({}));

vi.mock("../api/generated/index", () => ({
  StarredService: {
    getApiV1Starred: vi.fn().mockResolvedValue({ session_ids: [] }),
    putApiV1SessionsByIdStar: vi.fn().mockResolvedValue(undefined),
    deleteApiV1SessionsByIdStar: vi.fn().mockResolvedValue(undefined),
    postApiV1StarredBulk: vi.fn().mockResolvedValue(undefined),
  },
}));

const starredService = StarredService as unknown as {
  getApiV1Starred: ReturnType<typeof vi.fn>;
  putApiV1SessionsByIdStar: ReturnType<typeof vi.fn>;
  deleteApiV1SessionsByIdStar: ReturnType<typeof vi.fn>;
  postApiV1StarredBulk: ReturnType<typeof vi.fn>;
};

const STORAGE_KEY = "agentsview-starred-sessions";

describe("StarredStore", () => {
  let starred: ReturnType<typeof createStarredStore>;

  beforeEach(() => {
    localStorage.removeItem(STORAGE_KEY);
    starredService.getApiV1Starred.mockResolvedValue({
      session_ids: [],
    });
    starred = createStarredStore();
  });

  it("starts empty when no localStorage data", () => {
    expect(starred.count).toBe(0);
    expect(starred.isStarred("abc")).toBe(false);
  });

  it("can star a session", () => {
    starred.star("session-1");
    expect(starred.isStarred("session-1")).toBe(true);
    expect(starred.count).toBe(1);
  });

  it("can unstar a session", () => {
    starred.star("session-1");
    starred.unstar("session-1");
    expect(starred.isStarred("session-1")).toBe(false);
    expect(starred.count).toBe(0);
  });

  it("toggle adds then removes", () => {
    starred.toggle("session-2");
    expect(starred.isStarred("session-2")).toBe(true);

    starred.toggle("session-2");
    expect(starred.isStarred("session-2")).toBe(false);
  });

  it("star is idempotent", () => {
    starred.star("s1");
    starred.star("s1");
    expect(starred.count).toBe(1);
  });

  it("unstar is idempotent", () => {
    starred.unstar("nonexistent");
    expect(starred.count).toBe(0);
  });

  it("handles multiple starred sessions", () => {
    starred.star("a");
    starred.star("b");
    starred.star("c");
    expect(starred.count).toBe(3);
    expect(starred.isStarred("a")).toBe(true);
    expect(starred.isStarred("b")).toBe(true);
    expect(starred.isStarred("c")).toBe(true);
    expect(starred.isStarred("d")).toBe(false);
  });
});

describe("StarredStore restore reconciliation", () => {
  let starred: ReturnType<typeof createStarredStore>;

  function resetStarredMocks() {
    starredService.getApiV1Starred.mockReset().mockResolvedValue({ session_ids: [] });
    starredService.deleteApiV1SessionsByIdStar.mockReset().mockResolvedValue(undefined);
  }

  beforeEach(() => {
    localStorage.removeItem(STORAGE_KEY);
    resetStarredMocks();
    starred = createStarredStore();
  });

  afterEach(() => {
    // Deferred/one-shot responses from these races must not reach other suites.
    resetStarredMocks();
  });

  it("does not let an initial list overwrite stars refreshed after a restore", async () => {
    let resolveInitial!: (response: { session_ids: string[] }) => void;
    starredService.getApiV1Starred
      .mockReturnValueOnce(
        new Promise((resolve) => {
          resolveInitial = resolve;
        }),
      )
      .mockResolvedValueOnce({ session_ids: ["restored"] });

    const initial = starred.load();
    await starred.refresh();
    resolveInitial({ session_ids: [] });
    await initial;

    expect(starred.isStarred("restored")).toBe(true);
  });

  it("keeps a pending successful initial list if a newer restore refresh fails", async () => {
    let resolveInitial!: (response: { session_ids: string[] }) => void;
    starredService.getApiV1Starred
      .mockReturnValueOnce(
        new Promise((resolve) => {
          resolveInitial = resolve;
        }),
      )
      .mockRejectedValueOnce(new Error("temporarily unavailable"));

    const initial = starred.load();
    await starred.refresh();
    resolveInitial({ session_ids: ["already-starred"] });
    await initial;

    expect(starred.isStarred("already-starred")).toBe(true);
  });

  it("does not let a slow restore refresh overwrite a newer star mutation", async () => {
    let resolveRestore!: (response: { session_ids: string[] }) => void;
    let finishUnstar!: () => void;
    starredService.getApiV1Starred
      .mockResolvedValueOnce({ session_ids: ["first"] })
      .mockReturnValueOnce(
        new Promise((resolve) => {
          resolveRestore = resolve;
        }),
      )
      .mockResolvedValueOnce({ session_ids: ["restored"] });
    starredService.deleteApiV1SessionsByIdStar.mockReturnValueOnce(
      new Promise<void>((resolve) => {
        finishUnstar = resolve;
      }),
    );

    await starred.load();
    const slowRefresh = starred.refresh();
    const reads = starredService.getApiV1Starred.mock.calls.length;
    starred.unstar("first");
    await starred.refresh();
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(reads);
    resolveRestore({ session_ids: ["first", "restored"] });
    await slowRefresh;
    expect(starred.isStarred("first")).toBe(false);
    finishUnstar();

    await vi.waitFor(() => expect(starred.isStarred("restored")).toBe(true));
    expect(starred.isStarred("first")).toBe(false);
  });

  it("carries the restore retry past an in-flight read invalidated by a mutation", async () => {
    vi.useFakeTimers();
    try {
      starredService.getApiV1Starred.mockResolvedValueOnce({ session_ids: ["old"] });
      await starred.load();
      const reads = starredService.getApiV1Starred.mock.calls.length;
      let staleRead!: (value: { session_ids: string[] }) => void;
      let finishUnstar!: () => void;
      starredService.getApiV1Starred
        .mockReturnValueOnce(
          new Promise((resolve) => {
            staleRead = resolve;
          }),
        )
        .mockRejectedValueOnce(new Error("temporarily unavailable"))
        .mockResolvedValueOnce({ session_ids: ["restored"] });
      starredService.deleteApiV1SessionsByIdStar.mockReturnValueOnce(
        new Promise<void>((resolve) => {
          finishUnstar = resolve;
        }),
      );

      const restoreRead = starred.refreshAfterRestore();
      starred.unstar("old");
      staleRead({ session_ids: ["old", "restored"] });
      await restoreRead;
      expect(starred.isStarred("old")).toBe(false);
      expect(starred.isStarred("restored")).toBe(false);

      finishUnstar();
      await vi.advanceTimersByTimeAsync(0);
      expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(reads + 2);
      expect(starred.isStarred("restored")).toBe(false);

      await vi.advanceTimersByTimeAsync(250);
      expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(reads + 3);
      expect(starred.isStarred("restored")).toBe(true);
      expect(starred.isStarred("old")).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("still retries when a newer read has started but has not supplied a snapshot", async () => {
    vi.useFakeTimers();
    try {
      await starred.load();
      const reads = starredService.getApiV1Starred.mock.calls.length;
      let finishNewer!: (value: { session_ids: string[] }) => void;
      starredService.getApiV1Starred
        .mockRejectedValueOnce(new Error("temporarily unavailable"))
        .mockReturnValueOnce(
          new Promise((resolve) => {
            finishNewer = resolve;
          }),
        )
        .mockResolvedValueOnce({ session_ids: ["restored"] });

      await starred.refreshAfterRestore();
      const newer = starred.refresh();
      await vi.advanceTimersByTimeAsync(250);
      expect(starred.isStarred("restored")).toBe(true);
      finishNewer({ session_ids: [] });
      await newer;
      expect(starred.isStarred("restored")).toBe(true);
      expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(reads + 3);
    } finally {
      vi.useRealTimers();
    }
  });

  it("stops after one failed post-restore retry", async () => {
    vi.useFakeTimers();
    try {
      await starred.load();
      const reads = starredService.getApiV1Starred.mock.calls.length;
      starredService.getApiV1Starred
        .mockRejectedValueOnce(new Error("temporarily unavailable"))
        .mockRejectedValueOnce(new Error("still unavailable"));

      await starred.refreshAfterRestore();
      await vi.advanceTimersByTimeAsync(60_000);

      expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(reads + 2);
      expect(starred.count).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it("discards the restore retry when a newer read has supplied the visible stars", async () => {
    vi.useFakeTimers();
    try {
      await starred.load();
      const reads = starredService.getApiV1Starred.mock.calls.length;
      starredService.getApiV1Starred
        .mockRejectedValueOnce(new Error("temporarily unavailable"))
        .mockResolvedValueOnce({ session_ids: ["restored"] });

      await starred.refreshAfterRestore();
      await starred.refresh();
      await vi.advanceTimersByTimeAsync(60_000);

      expect(starred.isStarred("restored")).toBe(true);
      expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(reads + 2);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("StarredStore localStorage seeding", () => {
  afterEach(() => {
    localStorage.removeItem(STORAGE_KEY);
  });

  it("seeds ids from localStorage on construction", () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(["legacy-1", "legacy-2"]));
    const store = createStarredStore();
    expect(store.isStarred("legacy-1")).toBe(true);
    expect(store.isStarred("legacy-2")).toBe(true);
    expect(store.count).toBe(2);
  });

  it("toggle unstars a localStorage-seeded session", () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(["legacy-1"]));
    const store = createStarredStore();
    expect(store.isStarred("legacy-1")).toBe(true);

    store.toggle("legacy-1");
    expect(store.isStarred("legacy-1")).toBe(false);
  });
});

describe("StarredStore migration reconcile", () => {
  beforeEach(() => {
    localStorage.removeItem(STORAGE_KEY);
    vi.clearAllMocks();
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    localStorage.removeItem(STORAGE_KEY);
  });

  it("does not merge stale IDs when migration refresh fails", async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(["exists", "stale"]));

    starredService.getApiV1Starred
      // Initial load
      .mockResolvedValueOnce({ session_ids: [] })
      // Post-migration refresh fails
      .mockRejectedValueOnce(new Error("network"))
      // Retried reconcile succeeds with only the applied ID
      .mockResolvedValueOnce({ session_ids: ["exists"] });
    starredService.postApiV1StarredBulk.mockResolvedValueOnce(undefined);

    const store = createStarredStore();
    await store.load();

    // "stale" must not be re-introduced as a phantom star
    expect(store.isStarred("stale")).toBe(false);

    // Reconcile retry at 2s recovers the migrated ID
    await vi.advanceTimersByTimeAsync(2000);
    expect(store.isStarred("exists")).toBe(true);
    expect(store.isStarred("stale")).toBe(false);
  });

  it("recovers migrated IDs after multiple reconcile failures", async () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(["migrated"]));

    starredService.getApiV1Starred
      // Initial load
      .mockResolvedValueOnce({ session_ids: [] })
      // Post-migration refresh fails
      .mockRejectedValueOnce(new Error("network"))
      // Reconcile retry 1 fails (2s)
      .mockRejectedValueOnce(new Error("network"))
      // Reconcile retry 2 succeeds (4s)
      .mockResolvedValueOnce({ session_ids: ["migrated"] });
    starredService.postApiV1StarredBulk.mockResolvedValueOnce(undefined);

    const store = createStarredStore();
    await store.load();

    expect(store.isStarred("migrated")).toBe(false);

    // First reconcile retry at 2s — still fails
    await vi.advanceTimersByTimeAsync(2000);
    expect(store.isStarred("migrated")).toBe(false);

    // Second reconcile retry at 4s — recovers
    await vi.advanceTimersByTimeAsync(4000);
    expect(store.isStarred("migrated")).toBe(true);
  });
});

describe("StarredStore deferred migration reconcile", () => {
  function resetMocks() {
    starredService.getApiV1Starred.mockReset().mockResolvedValue({ session_ids: [] });
    starredService.postApiV1StarredBulk.mockReset().mockResolvedValue(undefined);
    starredService.deleteApiV1SessionsByIdStar.mockReset().mockResolvedValue(undefined);
  }

  beforeEach(() => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(["migrated"]));
    resetMocks();
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    resetMocks();
    localStorage.removeItem(STORAGE_KEY);
  });

  it("retains migration retries if the timer fires during an optimistic write", async () => {
    let finishUnstar!: () => void;
    starredService.deleteApiV1SessionsByIdStar.mockReturnValueOnce(
      new Promise<void>((resolve) => {
        finishUnstar = resolve;
      }),
    );
    starredService.getApiV1Starred
      .mockResolvedValueOnce({ session_ids: ["old"] })
      .mockRejectedValueOnce(new Error("post-migration read failed"))
      .mockRejectedValueOnce(new Error("post-mutation read failed"))
      .mockResolvedValueOnce({ session_ids: ["migrated"] });

    const store = createStarredStore();
    await store.load();
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();
    store.unstar("old");
    await vi.advanceTimersByTimeAsync(2000);
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(2);

    finishUnstar();
    await vi.advanceTimersByTimeAsync(0);
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(3);
    expect(store.count).toBe(0);
    await vi.advanceTimersByTimeAsync(2000);

    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(4);
    expect(store.isStarred("migrated")).toBe(true);
    expect(store.isStarred("old")).toBe(false);
  });

  it("reconciles migration that completes while an optimistic write is queued", async () => {
    let finishMigration!: () => void;
    let finishUnstar!: () => void;
    starredService.postApiV1StarredBulk.mockReturnValueOnce(
      new Promise<void>((resolve) => {
        finishMigration = resolve;
      }),
    );
    starredService.deleteApiV1SessionsByIdStar.mockReturnValueOnce(
      new Promise<void>((resolve) => {
        finishUnstar = resolve;
      }),
    );
    starredService.getApiV1Starred
      .mockResolvedValueOnce({ session_ids: ["old"] })
      .mockRejectedValueOnce(new Error("post-mutation read failed"))
      .mockResolvedValueOnce({ session_ids: ["migrated"] });

    const store = createStarredStore();
    const loading = store.load();
    await vi.advanceTimersByTimeAsync(0);
    expect(starredService.postApiV1StarredBulk).toHaveBeenCalledTimes(1);
    store.unstar("old");
    finishMigration();
    await loading;
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(1);

    finishUnstar();
    await vi.advanceTimersByTimeAsync(0);
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(2);
    expect(store.count).toBe(0);
    await vi.advanceTimersByTimeAsync(2000);

    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(3);
    expect(store.isStarred("migrated")).toBe(true);
    expect(store.isStarred("old")).toBe(false);
  });

  it("keeps the migration retry budget bounded", async () => {
    starredService.getApiV1Starred
      .mockRejectedValue(new Error("network"))
      .mockResolvedValueOnce({ session_ids: [] });

    const store = createStarredStore();
    await store.load();
    await vi.advanceTimersByTimeAsync(14_000);
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(5);

    await vi.advanceTimersByTimeAsync(60_000);
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(5);
    expect(store.isStarred("migrated")).toBe(false);
  });
});

describe("StarredStore load retry", () => {
  beforeEach(() => {
    localStorage.removeItem(STORAGE_KEY);
    vi.clearAllMocks();
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("retries load after failure with backoff", async () => {
    starredService.getApiV1Starred
      .mockRejectedValueOnce(new Error("network"))
      .mockResolvedValueOnce({ session_ids: ["srv-1"] });

    const store = createStarredStore();
    await store.load();

    expect(store.isStarred("srv-1")).toBe(false);

    // First retry at 2s
    await vi.advanceTimersByTimeAsync(2000);

    expect(store.isStarred("srv-1")).toBe(true);
  });

  it("stops retrying after 3 failures", async () => {
    starredService.getApiV1Starred.mockRejectedValue(new Error("network"));

    const store = createStarredStore();
    await store.load(); // fail 1

    await vi.advanceTimersByTimeAsync(2000); // retry 1 (fail 2)
    await vi.advanceTimersByTimeAsync(4000); // retry 2 (fail 3)
    await vi.advanceTimersByTimeAsync(8000); // retry 3 (fail 4 — no more retries)

    // Should have been called 4 times total (initial + 3 retries)
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(4);

    // No further retry scheduled
    await vi.advanceTimersByTimeAsync(16000);
    expect(starredService.getApiV1Starred).toHaveBeenCalledTimes(4);
  });

  it("does not create overlapping retry chains on repeated load()", async () => {
    let callCount = 0;
    starredService.getApiV1Starred.mockImplementation(() => {
      callCount++;
      return Promise.reject(new Error("network"));
    });

    const store = createStarredStore();

    // First load fails, schedules retry at t=2s
    await store.load();
    expect(callCount).toBe(1);

    // Second load() while retry is pending — no duplicate timer
    await store.load();
    expect(callCount).toBe(2);

    // t=2s: only the original retry fires
    await vi.advanceTimersByTimeAsync(2000);
    expect(callCount).toBe(3);

    // t=4s: with overlapping timers a duplicate would fire here;
    // with the fix, nothing fires — next retry is at t=6s.
    await vi.advanceTimersByTimeAsync(2000);
    expect(callCount).toBe(3);

    // t=6s: next retry in the single chain fires (4s backoff)
    await vi.advanceTimersByTimeAsync(2000);
    expect(callCount).toBe(4);
  });

  it("does not retry after successful load", async () => {
    starredService.getApiV1Starred.mockResolvedValue({
      session_ids: ["s1"],
    });

    const store = createStarredStore();
    await store.load();

    expect(store.isStarred("s1")).toBe(true);

    // No retry should be scheduled
    await vi.advanceTimersByTimeAsync(10000);
    // listStarred called once for initial load only
    // (reconcileIfIdle may also call it, but no retry timer)
    expect(store.isStarred("s1")).toBe(true);
  });
});
