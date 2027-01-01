import { reportSyncFailed } from "../utils/telemetry.js";
import { describe, it, expect, vi, beforeEach, afterEach } from "vite-plus/test";
import { commitsDisagree, sync } from "./sync.svelte.js";
import type { DataChangedEvent } from "../api/client.js";
import type {
  SyncSyncStats as SyncStats,
  UpdateCheckResponse as UpdateCheck,
} from "../api/generated/index.js";

vi.mock("../utils/telemetry.js", () => ({ reportSyncFailed: vi.fn() }));

const api = vi.hoisted(() => ({
  triggerSync: vi.fn(),
  triggerResync: vi.fn(),
  watchSession: vi.fn(),
  getSyncStatus: vi.fn(),
  getStats: vi.fn(),
  getVersion: vi.fn(),
  checkForUpdate: vi.fn(),
  isRemoteConnection: vi.fn(),
  setEventsAvailable: vi.fn(),
  settleStartup: vi.fn(),
  ApiError: class MockGeneratedApiError extends Error {
    status: number;

    constructor(status: number, message: string) {
      super(message);
      this.name = "ApiError";
      this.status = status;
    }
  },
}));

vi.mock("../api/client.js", () => ({
  triggerSync: api.triggerSync,
  triggerResync: api.triggerResync,
  watchSession: api.watchSession,
}));

vi.mock("../api/runtime.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api/runtime.js")>()),
  ApiError: api.ApiError,

  isRemoteConnection: api.isRemoteConnection,
}));

vi.mock("../api/generated/index", () => ({
  ApiError: api.ApiError,
  MetadataService: {
    getApiV1Stats: vi.fn((params) => api.getStats(params)),
    getApiV1Version: vi.fn(() => api.getVersion()),
    getApiV1UpdateCheck: vi.fn(() => api.checkForUpdate()),
  },
  SyncService: {
    getApiV1SyncStatus: vi.fn(() => api.getSyncStatus()),
  },
}));

let listener: ((event: DataChangedEvent) => void) | undefined;
const unsubscribe = vi.fn(() => {
  listener = undefined;
});

vi.mock("./events.svelte.js", () => ({
  events: {
    subscribeDebounced(fn: (event: DataChangedEvent) => void) {
      listener = fn;
      return unsubscribe;
    },
    setAvailable: api.setEventsAvailable,
    settleStartup: api.settleStartup,
  },
}));

const MOCK_STATS: SyncStats = {
  synced: 5,
  skipped: 3,
  failed: 0,
  total_sessions: 8,
};

function mockResyncSuccess(): void {
  vi.mocked(api.triggerResync).mockReturnValue({
    abort: vi.fn(),
    done: Promise.resolve(MOCK_STATS),
  });
  vi.mocked(api.getStats).mockResolvedValue({
    session_count: 8,
    message_count: 100,
    project_count: 3,
    machine_count: 1,
    earliest_session: null,
  });
  // triggerResync schedules loadStatus() as a side effect.
  // loadStatus() reads getSyncStatus and unconditionally sets
  // lastSyncStats from the response, so mirror MOCK_STATS here so
  // the post-resync state matches what the resync just produced.
  vi.mocked(api.getSyncStatus).mockResolvedValue({
    last_sync: "2024-01-01T00:00:00Z",
    stats: MOCK_STATS,
  });
}

function mockResyncFailure(error: Error): void {
  vi.mocked(api.triggerResync).mockReturnValue({
    abort: vi.fn(),
    done: Promise.reject(error),
  });
}

describe("remote API version", () => {
  afterEach(() => {
    sync.serverVersion = null;
    api.isRemoteConnection.mockReset();
    api.getVersion.mockReset();
    vi.clearAllMocks();
  });

  it.each([
    { remote: true, apiVersion: 27, allowed: false },
    { remote: true, apiVersion: 28, allowed: true },
    { remote: false, apiVersion: 27, allowed: true },
  ])(
    "gates session updates for remote=$remote API $apiVersion",
    async ({ remote, apiVersion, allowed }) => {
      api.isRemoteConnection.mockReturnValue(remote);
      api.getVersion.mockResolvedValue({
        api_version: apiVersion,
        version: "test",
        commit: "test",
      });
      await sync.loadVersion();
      expect(sync.remoteLiveAllowed).toBe(allowed);
    },
  );
});

describe("host session actions", () => {
  afterEach(() => {
    sync.serverVersion = null;
  });

  it.each([
    { version: null, allowed: false },
    { version: {}, allowed: true },
    { version: { host_paths_detached: true }, allowed: false },
  ])("allows actions for version $version: $allowed", ({ version, allowed }) => {
    sync.serverVersion = version as typeof sync.serverVersion;
    expect(sync.hostSessionActionsAvailable).toBe(allowed);
  });
});

describe("hidden status polling", () => {
  it("leaves a hidden tab quiet and polls again when visible", async () => {
    vi.useFakeTimers();
    const visibility = vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    const load = vi.spyOn(sync, "loadStatus").mockResolvedValue();
    try {
      sync.startPolling();
      sync.startPolling();
      document.dispatchEvent(new Event("visibilitychange"));
      await vi.advanceTimersByTimeAsync(20 * 60 * 1000);
      expect(load).not.toHaveBeenCalled();
      visibility.mockReturnValue(false);
      document.dispatchEvent(new Event("visibilitychange"));
      expect(load).toHaveBeenCalledOnce();
      sync.stopPolling();
      document.dispatchEvent(new Event("visibilitychange"));
      await vi.advanceTimersByTimeAsync(10_000);
      expect(load).toHaveBeenCalledOnce();
    } finally {
      sync.stopPolling();
      visibility.mockRestore();
      load.mockRestore();
      vi.useRealTimers();
    }
  });
});

describe("session watch visibility", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    api.watchSession.mockImplementation(() => Object.assign(new EventTarget(), { close: vi.fn() }));
  });

  afterEach(() => {
    sync.unwatchSession();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it("acknowledges only the latest successful refresh", async () => {
    const acknowledge = vi.fn();
    api.watchSession.mockImplementation((_id, update) => {
      const stream = Object.assign(new EventTarget(), { close: vi.fn(), acknowledge });
      stream.addEventListener("session_updated", update);
      return stream;
    });
    let finish!: (value: boolean) => void;
    const onUpdate = vi
      .fn()
      .mockImplementationOnce(
        () =>
          new Promise<boolean>((resolve) => {
            finish = resolve;
          }),
      )
      .mockResolvedValueOnce(false)
      .mockResolvedValueOnce(true);
    void sync.watchSession("session-a", onUpdate);
    const stream = api.watchSession.mock.results[0]!.value;
    const emit = (receipt: string) =>
      stream.dispatchEvent(Object.assign(new Event("session_updated"), { receipt }));
    emit("old");
    emit("failed");
    finish(true);
    await Promise.resolve();
    expect(acknowledge).not.toHaveBeenCalled();
    emit("current");
    await Promise.resolve();
    expect(acknowledge).toHaveBeenCalledExactlyOnceWith("current");
  });

  it.each(["session_ready", "session_missing", "error", "hidden", "timeout"])(
    "releases the initial read on %s and keeps ready updates",
    async (reason) => {
      vi.useFakeTimers();
      if (reason === "hidden") vi.spyOn(document, "hidden", "get").mockReturnValue(true);
      const onUpdate = vi.fn().mockResolvedValue(true);
      const settled = vi.fn();
      const ready = sync.watchSession("session-a", onUpdate);
      void ready.then(settled);
      const stream = api.watchSession.mock.results[0]?.value;
      if (reason === "session_ready" || reason === "session_missing" || reason === "error") {
        await Promise.resolve();
        expect(settled).not.toHaveBeenCalled();
        stream.dispatchEvent(new Event(reason));
      } else if (reason === "timeout") {
        await vi.advanceTimersByTimeAsync(999);
        expect(settled).not.toHaveBeenCalled();
        await vi.advanceTimersByTimeAsync(1);
      } else {
        expect(api.watchSession).not.toHaveBeenCalled();
      }
      expect(await ready).toBe(reason === "session_ready");
      expect(vi.getTimerCount()).toBe(0);
      if (stream) {
        const initialUpdates = reason === "session_ready" || reason === "session_missing" ? 1 : 0;
        expect(onUpdate).toHaveBeenCalledTimes(initialUpdates);
        stream.dispatchEvent(new Event("session_ready"));
        stream.dispatchEvent(new Event("session_ready"));
        expect(onUpdate).toHaveBeenCalledTimes(initialUpdates + 2);
      }
    },
  );

  it("closes the stream when hidden and refreshes on return", () => {
    const onUpdate = vi.fn().mockResolvedValue(true);
    void sync.watchSession("session-a", onUpdate);
    const first = api.watchSession.mock.results[0]!.value;
    first.dispatchEvent(new Event("session_ready"));
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    expect(first.close).toHaveBeenCalledOnce();
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    expect(api.watchSession).toHaveBeenCalledTimes(2);
    expect(onUpdate).toHaveBeenCalledTimes(2);
    first.dispatchEvent(new Event("session_ready"));
    const second = api.watchSession.mock.results[1]!.value;
    second.dispatchEvent(new Event("session_ready"));
    expect(onUpdate).toHaveBeenCalledTimes(3);
    second.dispatchEvent(new Event("error"));
    second.dispatchEvent(new Event("open"));
    second.dispatchEvent(new Event("session_ready"));
    expect(onUpdate).toHaveBeenCalledTimes(4);
  });

  it("reopens a closed read-only session watch while the tab stays visible", async () => {
    vi.useFakeTimers();
    vi.spyOn(sync, "readOnly", "get").mockReturnValue(true);
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    const onUpdate = vi.fn().mockResolvedValue(true);
    sync.startPolling();
    try {
      void sync.watchSession("session-a", onUpdate);
      const first = api.watchSession.mock.results[0]!.value;
      first.dispatchEvent(new Event("session_ready"));
      first.readyState = 2;
      first.dispatchEvent(new Event("error"));
      await vi.advanceTimersByTimeAsync(10_000);
      expect(api.watchSession).toHaveBeenCalledTimes(2);
      const second = api.watchSession.mock.results[1]!.value;
      second.readyState = 2;
      second.dispatchEvent(new Event("error"));
      await vi.advanceTimersByTimeAsync(10_000);
      expect(api.watchSession).toHaveBeenCalledTimes(3);
      expect(onUpdate).toHaveBeenCalledOnce();
      api.watchSession.mock.results[2]!.value.dispatchEvent(new Event("session_ready"));
      expect(onUpdate).toHaveBeenCalledTimes(2);
    } finally {
      sync.stopPolling();
    }
  });

  it("opens only the latest selected session when a hidden tab returns", () => {
    vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    void sync.watchSession("session-a", vi.fn().mockResolvedValue(true));
    const onUpdate = vi.fn().mockResolvedValue(true);
    const onTiming = vi.fn();
    void sync.watchSession("session-b", onUpdate, onTiming);
    expect(api.watchSession).not.toHaveBeenCalled();
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    expect(api.watchSession).toHaveBeenCalledOnce();
    expect(api.watchSession).toHaveBeenCalledWith("session-b", expect.any(Function), onTiming);
  });
});

describe("commitsDisagree", () => {
  it.each([
    // Unknown / undefined handling
    { expected: false, hash1: "unknown", hash2: "unknown", scenario: "both are unknown" },
    { expected: false, hash1: "unknown", hash2: "abc1234", scenario: "frontend is unknown" },
    { expected: false, hash1: "abc1234", hash2: "unknown", scenario: "server is unknown" },
    { expected: false, hash1: undefined, hash2: "abc1234", scenario: "first hash is undefined" },
    { expected: false, hash1: "abc1234", hash2: undefined, scenario: "second hash is undefined" },
    { expected: false, hash1: undefined, hash2: undefined, scenario: "both hashes are undefined" },

    // Empty strings
    { expected: false, hash1: "", hash2: "abc1234", scenario: "first hash is empty" },
    { expected: false, hash1: "abc1234", hash2: "", scenario: "second hash is empty" },
    { expected: false, hash1: "", hash2: "", scenario: "both hashes are empty" },

    // Matches
    { expected: false, hash1: "abc1234", hash2: "abc1234", scenario: "identical short hashes" },
    {
      expected: false,
      hash1: "abc1234",
      hash2: "abc1234def5678",
      scenario: "short matches full SHA prefix",
    },
    {
      expected: false,
      hash1: "abc1234aaaaaaaaaaaa",
      hash2: "abc1234aaaaaaaaaaaa",
      scenario: "identical full SHAs",
    },
    {
      expected: false,
      hash1: "abc12",
      hash2: "abc1234def5678",
      scenario: "short abbreviation matching prefix",
    },

    // Mismatches
    { expected: true, hash1: "abc1234", hash2: "def5678", scenario: "different hashes" },
    {
      expected: true,
      hash1: "abc1234aaaaaaaaaaaa",
      hash2: "def5678bbbbbbbbbbb",
      scenario: "full SHAs differ",
    },
    {
      expected: true,
      hash1: "abc1234aaaaaaaaaaaa",
      hash2: "abc1234bbbbbbbbbbb",
      scenario: "full SHAs share 7-char prefix",
    },
    {
      expected: true,
      hash1: "xyz99",
      hash2: "abc1234def5678",
      scenario: "short abbreviation not matching",
    },
  ])("returns $expected when $scenario", ({ expected, hash1, hash2 }) => {
    expect(commitsDisagree(hash1, hash2)).toBe(expected);
  });
});

describe("SyncStore.loadStats", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    const s = sync as unknown as Record<string, unknown>;
    s.stats = null;
    s.serverVersion = null;
  });

  it.each(["sessions", "messages"] as const)(
    "refreshes totals on a %s event without a status poll",
    async (scope) => {
      api.getStats.mockResolvedValueOnce({ session_count: 200 });
      await sync.loadStats();
      sync.startPolling();
      try {
        api.getStats.mockResolvedValueOnce({ session_count: 1200 });
        listener?.({ scope });
        await vi.waitFor(() => expect(sync.stats?.session_count).toBe(1200));
      } finally {
        sync.stopPolling();
        api.getStats.mockReset();
      }
      expect(unsubscribe).toHaveBeenCalledOnce();
    },
  );

  it("refreshes read-only totals when the last sync time stays unchanged", async () => {
    sync.serverVersion = { read_only: true } as typeof sync.serverVersion;
    api.getSyncStatus.mockResolvedValue({ last_sync: "" });
    api.getStats.mockResolvedValue({ session_count: 200 });
    await sync.loadStatus();
    expect(sync.stats?.session_count).toBe(200);

    api.getStats.mockResolvedValue({ session_count: 1200 });
    await sync.loadStatus();
    expect(sync.stats?.session_count).toBe(1200);
  });

  it("shows read-only totals even when each request takes longer than a poll interval", async () => {
    vi.useFakeTimers();
    const visibility = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    sync.serverVersion = { read_only: true } as typeof sync.serverVersion;
    api.getSyncStatus.mockResolvedValue({ last_sync: "" });
    api.getStats.mockImplementation(
      () => new Promise((resolve) => setTimeout(() => resolve({ session_count: 1200 }), 11_000)),
    );
    try {
      sync.startPolling();
      await vi.advanceTimersByTimeAsync(21_000);
      expect(api.getStats).toHaveBeenCalledTimes(2);
      expect(sync.stats?.session_count).toBe(1200);
    } finally {
      sync.stopPolling();
      api.getStats.mockReset();
      visibility.mockRestore();
      vi.useRealTimers();
    }
  });

  it("keeps the newer totals when an earlier read-only poll finishes last", async () => {
    sync.serverVersion = { read_only: true } as typeof sync.serverVersion;
    api.getSyncStatus.mockResolvedValue({ last_sync: "" });
    let finishOlder!: (stats: { session_count: number }) => void;
    api.getStats
      .mockReturnValueOnce(
        new Promise((resolve) => {
          finishOlder = resolve;
        }),
      )
      .mockResolvedValueOnce({ session_count: 1200 });

    const older = sync.loadStatus();
    await sync.loadStatus();
    expect(sync.stats?.session_count).toBe(1200);
    finishOlder({ session_count: 200 });
    await older;
    expect(sync.stats?.session_count).toBe(1200);
  });

  it("discards stale response when a newer request exists", async () => {
    const older = {
      session_count: 10,
      message_count: 50,
      project_count: 2,
      machine_count: 1,
      earliest_session: null,
    };
    const newer = {
      session_count: 5,
      message_count: 30,
      project_count: 1,
      machine_count: 1,
      earliest_session: null,
    };

    let resolveOlder!: (v: typeof older) => void;
    let resolveNewer!: (v: typeof newer) => void;

    vi.mocked(api.getStats)
      .mockReturnValueOnce(
        new Promise((r) => {
          resolveOlder = r;
        }),
      )
      .mockReturnValueOnce(
        new Promise((r) => {
          resolveNewer = r;
        }),
      );

    // Start first request (include one-shot).
    const p1 = sync.loadStats({ include_one_shot: true });
    // Start second request (exclude one-shot) before first resolves.
    const p2 = sync.loadStats({});

    // Resolve newer first, then older.
    resolveNewer(newer);
    await p2;
    expect(sync.stats).toEqual(newer);

    // Now resolve the older request — it should be discarded.
    resolveOlder(older);
    await p1;
    expect(sync.stats).toEqual(newer);
  });

  it("ignores stale failure when a newer request succeeds", async () => {
    const newer = {
      session_count: 5,
      message_count: 30,
      project_count: 1,
      machine_count: 1,
      earliest_session: null,
    };

    let rejectOlder!: (err: Error) => void;
    let resolveNewer!: (v: typeof newer) => void;

    vi.mocked(api.getStats)
      .mockReturnValueOnce(
        new Promise((_, reject) => {
          rejectOlder = reject;
        }),
      )
      .mockReturnValueOnce(
        new Promise((r) => {
          resolveNewer = r;
        }),
      );

    const p1 = sync.loadStats({ include_one_shot: true });
    const p2 = sync.loadStats({});

    resolveNewer(newer);
    await p2;
    expect(sync.stats).toEqual(newer);
    expect(sync.backendDegraded).toBe(false);

    rejectOlder(new api.ApiError(503, "stale pg outage"));
    await p1;
    expect(sync.stats).toEqual(newer);
    expect(sync.backendDegraded).toBe(false);
  });
});

describe("SyncStore.triggerSync", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    const s = sync as unknown as Record<string, unknown>;
    s.syncing = false;
    s.progress = null;
    s.lastSync = null;
    s.lastSyncStats = null;
    s.serverVersion = null;
    s.statusHydrated = false;
    s.pendingHydration = false;
    s.syncCompleteListeners = [];
  });

  it("refreshes read-only data without starting a sync", async () => {
    const s = sync as unknown as Record<string, unknown>;
    s.serverVersion = {
      build_date: "",
      commit: "unknown",
      read_only: true,
      version: "dev",
    };
    const stats = {
      earliest_session: null,
      machine_count: 1,
      message_count: 100,
      project_count: 3,
      session_count: 8,
    };
    vi.mocked(api.getStats).mockResolvedValue(stats);
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "2024-01-01T00:00:00Z",
      stats: MOCK_STATS,
    });
    const onComplete = vi.fn();
    const listener = vi.fn();
    sync.onSyncComplete(listener);

    sync.triggerSync(onComplete);

    expect(api.triggerSync).not.toHaveBeenCalled();
    await vi.waitFor(() => {
      expect(onComplete).toHaveBeenCalled();
    });
    expect(api.getSyncStatus).toHaveBeenCalled();
    expect(api.getStats).toHaveBeenCalled();
    expect(listener).toHaveBeenCalledTimes(1);
    expect(sync.lastSync).toBe("2024-01-01T00:00:00Z");
    expect(sync.lastSyncStats).toEqual(MOCK_STATS);
    expect(sync.stats).toEqual(stats);
    expect(sync.syncing).toBe(false);
  });
});

describe("SyncStore.triggerSync stale archive", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    const s = sync as unknown as Record<string, unknown>;
    s.syncing = false;
    s.progress = null;
    s.serverVersion = null;
    s.archiveStale = false;
    s.lastSyncError = null;
    s.syncCompleteListeners = [];
  });

  afterEach(() => {
    const s = sync as unknown as Record<string, unknown>;
    s.archiveStale = false;
    s.lastSyncError = null;
  });

  it("rebuilds the archive instead of syncing when it is stale", async () => {
    mockResyncSuccess();
    const s = sync as unknown as Record<string, unknown>;
    s.archiveStale = true;
    const onComplete = vi.fn();

    sync.triggerSync(onComplete);

    await vi.waitFor(() => {
      expect(onComplete).toHaveBeenCalled();
    });
    expect(api.triggerSync).not.toHaveBeenCalled();
    expect(api.triggerResync).toHaveBeenCalledTimes(1);
  });

  it("rebuilds the archive when the server rejects a sync as needing one", async () => {
    vi.mocked(api.triggerSync).mockReturnValue({
      abort: vi.fn(),
      done: Promise.reject(new api.ApiError(409, "archive data version changed")),
    });
    mockResyncSuccess();
    const onComplete = vi.fn();

    sync.triggerSync(onComplete);

    await vi.waitFor(() => {
      expect(onComplete).toHaveBeenCalled();
    });
    expect(api.triggerSync).toHaveBeenCalledTimes(1);
    expect(api.triggerResync).toHaveBeenCalledTimes(1);
    expect(sync.lastSyncStats).toEqual(MOCK_STATS);
    expect(sync.lastSyncError).toBeNull();
    expect(reportSyncFailed).not.toHaveBeenCalled();
  });

  it("keeps a sync failure for the status bar until a sync succeeds", async () => {
    const error = new Error("the required archive rebuild did not complete");
    vi.mocked(api.triggerSync).mockReturnValue({ abort: vi.fn(), done: Promise.reject(error) });

    sync.triggerSync();

    await vi.waitFor(() => {
      expect(sync.lastSyncError).toBe(error.message);
    });
    expect(api.triggerResync).not.toHaveBeenCalled();
    expect(sync.syncing).toBe(false);

    vi.mocked(api.triggerSync).mockReturnValue({
      abort: vi.fn(),
      done: Promise.resolve(MOCK_STATS),
    });
    mockResyncSuccess();
    const onComplete = vi.fn();
    sync.triggerSync(onComplete);

    await vi.waitFor(() => {
      expect(onComplete).toHaveBeenCalled();
    });
    expect(sync.lastSyncError).toBeNull();
  });
});

describe("SyncStore.triggerResync", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    // Reset singleton state between tests.
    const s = sync as unknown as Record<string, unknown>;
    s.syncing = false;
    s.progress = null;
    s.serverVersion = null;
    s.syncCompleteListeners = [];
  });

  it("returns false when already syncing", () => {
    mockResyncSuccess();
    const first = sync.triggerResync();
    expect(first).toBe(true);
    expect(sync.syncing).toBe(true);

    const second = sync.triggerResync();
    expect(second).toBe(false);
  });

  it("calls onError on stream failure", async () => {
    const error = new Error("stream failed");
    mockResyncFailure(error);

    const onError = vi.fn();
    sync.triggerResync(undefined, onError);

    await vi.waitFor(() => {
      expect(onError).toHaveBeenCalledWith(error);
      expect(reportSyncFailed).toHaveBeenCalledExactlyOnceWith(error);
    });
    expect(sync.syncing).toBe(false);
  });

  it.each([
    new DOMException("Cancelled", "AbortError"),
    Object.assign(new Error("Cancelled"), { name: "AbortError" }),
  ])("ignores a cancelled resync: %s", async (error) => {
    mockResyncFailure(error);
    sync.triggerResync();
    await expect(api.triggerResync.mock.results[0]!.value.done).rejects.toMatchObject({
      name: "AbortError",
    });
    expect(reportSyncFailed).not.toHaveBeenCalled();
  });

  it("resets syncing on non-Error rejection", async () => {
    vi.mocked(api.triggerResync).mockReturnValue({
      abort: vi.fn(),
      done: Promise.reject("string error"),
    });

    const onError = vi.fn();
    sync.triggerResync(undefined, onError);

    await vi.waitFor(() => {
      expect(onError).toHaveBeenCalled();
    });
    expect(onError).toHaveBeenCalledWith(expect.objectContaining({ message: "Sync failed" }));
    expect(sync.syncing).toBe(false);
  });

  it("allows retry after error", async () => {
    mockResyncFailure(new Error("fail"));
    const onError = vi.fn();
    sync.triggerResync(undefined, onError);

    await vi.waitFor(() => {
      expect(onError).toHaveBeenCalled();
    });

    // Retry should succeed
    mockResyncSuccess();
    const onComplete = vi.fn();
    const started = sync.triggerResync(onComplete);
    expect(started).toBe(true);

    await vi.waitFor(() => {
      expect(onComplete).toHaveBeenCalled();
    });
    expect(sync.syncing).toBe(false);
  });

  it("calls onComplete on success", async () => {
    mockResyncSuccess();
    const onComplete = vi.fn();
    sync.triggerResync(onComplete);

    await vi.waitFor(() => {
      expect(onComplete).toHaveBeenCalled();
    });
    expect(sync.syncing).toBe(false);
    expect(sync.lastSyncStats).toEqual(MOCK_STATS);
  });

  it("does not report a sync failure when onComplete throws after success", async () => {
    mockResyncSuccess();
    api.getVersion.mockResolvedValue({
      build_date: "",
      commit: "abc123",
      read_only: false,
      version: "dev",
    });
    const error = new Error("completion callback failed");
    const onComplete = vi.fn(() => {
      throw error;
    });
    const onError = vi.fn();
    sync.triggerResync(onComplete, onError);

    await vi.waitFor(() => {
      expect(onError).toHaveBeenCalledExactlyOnceWith(error);
    });
    expect(onComplete).toHaveBeenCalledTimes(1);
    expect(sync.syncing).toBe(false);
    expect(sync.lastSyncStats).toEqual(MOCK_STATS);
    expect(reportSyncFailed).not.toHaveBeenCalled();
  });

  it("rejects full resync for read-only backends", () => {
    const s = sync as unknown as Record<string, unknown>;
    s.serverVersion = {
      build_date: "",
      commit: "unknown",
      read_only: true,
      version: "dev",
    };
    const onError = vi.fn();

    const started = sync.triggerResync(undefined, onError);

    expect(started).toBe(false);
    expect(api.triggerResync).not.toHaveBeenCalled();
    expect(onError).toHaveBeenCalledWith(
      expect.objectContaining({
        message: "Full resync is unavailable for read-only backends.",
      }),
    );
  });

  it("blocks sync and resync for an archive-only server", async () => {
    api.getVersion.mockResolvedValue({
      version: "dev",
      commit: "unknown",
      build_date: "",
      archive_only: true,
    });
    await sync.loadVersion();
    sync.triggerSync();
    expect(sync.triggerResync()).toBe(false);
    expect(api.triggerSync).not.toHaveBeenCalled();
    expect(api.triggerResync).not.toHaveBeenCalled();
  });
});

describe("SyncStore.checkForUpdate", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    const s = sync as unknown as Record<string, unknown>;
    s.updateAvailable = false;
    s.latestVersion = null;
  });

  it("skips API call when isDesktop is true", async () => {
    const s = sync as unknown as Record<string, unknown>;
    // Temporarily override isDesktop
    const original = s.isDesktop;
    Object.defineProperty(sync, "isDesktop", {
      value: true,
      writable: true,
      configurable: true,
    });

    await sync.checkForUpdate();

    expect(api.checkForUpdate).not.toHaveBeenCalled();
    expect(sync.updateAvailable).toBe(false);

    Object.defineProperty(sync, "isDesktop", {
      value: original,
      writable: true,
      configurable: true,
    });
  });

  it("calls API and sets state when not desktop", async () => {
    const mockResult: UpdateCheck = {
      update_available: true,
      current_version: "v0.9.0",
      latest_version: "v1.0.0",
    };
    vi.mocked(api.checkForUpdate).mockResolvedValue(mockResult);

    const s = sync as unknown as Record<string, unknown>;
    const original = s.isDesktop;
    Object.defineProperty(sync, "isDesktop", {
      value: false,
      writable: true,
      configurable: true,
    });

    await sync.checkForUpdate();

    expect(api.checkForUpdate).toHaveBeenCalled();
    expect(sync.updateAvailable).toBe(true);
    expect(sync.latestVersion).toBe("v1.0.0");

    Object.defineProperty(sync, "isDesktop", {
      value: original,
      writable: true,
      configurable: true,
    });
  });
});

describe("SyncStore.remoteUnreachable", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    const s = sync as unknown as Record<string, unknown>;
    s.remoteUnreachable = false;
    s.backendDegraded = false;
    s.backendDegradedMessage = null;
    s.statusHydrated = false;
    s.syncPending = false;
    s.upgradePending = false;
    s.writesPaused = false;
  });

  it("hydrates freshness, writer pause, and remote hosts", async () => {
    const host = { host: "alpha", last_sync: "", last_error: "timeout" };
    sync.serverVersion = {
      api_version: 31,
      build_date: "",
      commit: "abc123",
      data_version: 1,
      friction_available: false,
      friction_build_allowed: false,
      insight_generation_available: false,
      kata_available: false,
      read_only: false,
      session_stats_available: false,
      version: "dev",
    };
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "",
      stats: MOCK_STATS,
      upgrade_pending: true,
      writes_paused: true,
      collection_off: true,
      remote_hosts: [host],
    });

    await sync.loadStatus();
    expect(sync.upgradePending).toBe(true);
    expect(sync.writesPaused).toBe(true);
    expect(sync.collectionOff).toBe(true);
    expect(sync.remoteHosts).toEqual([host]);

    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "",
      stats: MOCK_STATS,
      upgrade_pending: true,
      writes_paused: false,
      collection_off: false,
      remote_hosts: [],
    });
    await sync.loadStatus();
    expect(sync.upgradePending).toBe(true);
    expect(sync.writesPaused).toBe(false);
    expect(sync.collectionOff).toBe(false);
    expect(sync.remoteHosts).toEqual([]);
  });

  it("flags unreachable when a remote load fails", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    vi.mocked(api.getSyncStatus).mockRejectedValue(new TypeError("Failed to fetch"));

    await sync.loadStatus();

    expect(sync.remoteUnreachable).toBe(true);
  });

  it("clears the flag when a remote load succeeds", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    const s = sync as unknown as Record<string, unknown>;
    s.remoteUnreachable = true;
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "",
      stats: MOCK_STATS,
    });

    await sync.loadStatus();

    expect(sync.remoteUnreachable).toBe(false);
  });

  it("adopts in-flight progress from sync status polling", async () => {
    const s = sync as unknown as Record<string, unknown>;
    s.syncing = false;
    s.progress = null;
    s.serverVersion = {
      build_date: "",
      commit: "abc123",
      read_only: false,
      version: "dev",
    };
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "",
      stats: MOCK_STATS,
      progress: {
        phase: "rebuilding_search",
        detail: "Rebuilding search index",
        hint: "Rebuilding the search index may take a while on large archives.",
        resync: true,
        current_project: "",
        projects_total: 0,
        projects_done: 0,
        sessions_total: 0,
        sessions_done: 0,
        messages_indexed: 0,
      },
    });

    await sync.loadStatus();

    expect(sync.syncing).toBe(true);
    expect(sync.progress?.phase).toBe("rebuilding_search");
    expect(sync.progress?.detail).toBe("Rebuilding search index");
    expect(sync.progress?.hint).toContain("may take a while");
  });

  it("does not notify completion while status polling still reports progress", async () => {
    const s = sync as unknown as Record<string, unknown>;
    s.syncing = false;
    s.progress = null;
    s.lastSync = "2024-01-01T00:01:00Z";
    s.statusHydrated = true;
    s.pendingHydration = false;
    s.syncCompleteListeners = [];
    s.serverVersion = {
      build_date: "",
      commit: "abc123",
      read_only: false,
      version: "dev",
    };
    const listener = vi.fn();
    sync.onSyncComplete(listener);
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "2024-01-01T00:01:00Z",
      stats: MOCK_STATS,
      progress: {
        phase: "rebuilding_search",
        detail: "Rebuilding search index",
        hint: "Rebuilding the search index may take a while on large archives.",
        resync: true,
        projects_total: 0,
        projects_done: 0,
        sessions_total: 0,
        sessions_done: 0,
        messages_indexed: 0,
      },
    });

    await sync.loadStatus();

    expect(api.getStats).not.toHaveBeenCalled();
    expect(listener).not.toHaveBeenCalled();
    expect(sync.syncing).toBe(true);
  });

  it("clears status-driven progress when polling reports no active sync", async () => {
    const s = sync as unknown as Record<string, unknown>;
    s.syncing = true;
    s.progress = {
      phase: "rebuilding_search",
      detail: "Rebuilding search index",
      hint: "Rebuilding the search index may take a while on large archives.",
      resync: true,
      projects_total: 0,
      projects_done: 0,
      sessions_total: 0,
      sessions_done: 0,
      messages_indexed: 0,
    };
    s.statusProgressActive = true;
    s.serverVersion = {
      build_date: "",
      commit: "abc123",
      read_only: false,
      version: "dev",
    };
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "2024-01-01T00:00:00Z",
      stats: MOCK_STATS,
    });

    await sync.loadStatus();

    expect(sync.syncing).toBe(false);
    expect(sync.progress).toBeNull();
  });

  it("notifies completion when status-driven progress clears", async () => {
    const s = sync as unknown as Record<string, unknown>;
    s.syncing = true;
    s.progress = {
      phase: "rebuilding_search",
      detail: "Rebuilding search index",
      hint: "Rebuilding the search index may take a while on large archives.",
      resync: true,
      projects_total: 0,
      projects_done: 0,
      sessions_total: 0,
      sessions_done: 0,
      messages_indexed: 0,
    };
    s.statusProgressActive = true;
    s.lastSync = "2024-01-01T00:01:00Z";
    s.statusHydrated = true;
    s.pendingHydration = false;
    s.syncCompleteListeners = [];
    s.serverVersion = {
      build_date: "",
      commit: "abc123",
      read_only: false,
      version: "dev",
    };
    const stats = {
      earliest_session: null,
      machine_count: 1,
      message_count: 100,
      project_count: 3,
      session_count: 8,
    };
    vi.mocked(api.getStats).mockResolvedValue(stats);
    const listener = vi.fn();
    sync.onSyncComplete(listener);
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "2024-01-01T00:01:00Z",
      stats: MOCK_STATS,
    });

    await sync.loadStatus();

    expect(api.getStats).toHaveBeenCalled();
    expect(listener).toHaveBeenCalledTimes(1);
    expect(sync.syncing).toBe(false);
    expect(sync.progress).toBeNull();
  });

  it("does not flag unreachable for local connections", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(false);
    vi.mocked(api.getSyncStatus).mockRejectedValue(new TypeError("Failed to fetch"));

    await sync.loadStatus();

    expect(sync.remoteUnreachable).toBe(false);
  });

  it("flags backend degraded instead of unreachable on 5xx", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    vi.mocked(api.getSyncStatus).mockRejectedValue(new api.ApiError(503, "pg unavailable"));

    await sync.loadStatus();

    expect(sync.remoteUnreachable).toBe(false);
    expect(sync.backendDegraded).toBe(true);
    expect(sync.backendDegradedMessage).toBe("Session data unavailable. Click to retry.");
  });

  it("keeps backend degraded when status recovers", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    const s = sync as unknown as Record<string, unknown>;
    s.backendDegraded = true;
    s.backendDegradedMessage = "Session data unavailable. Click to retry.";
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "",
      stats: MOCK_STATS,
    });
    vi.mocked(api.getStats).mockRejectedValue(new api.ApiError(503, "pg unavailable"));

    await sync.loadStatus();

    expect(sync.remoteUnreachable).toBe(false);
    expect(sync.backendDegraded).toBe(true);
    expect(sync.backendDegradedMessage).toBe("Session data unavailable. Click to retry.");
  });

  it("retries stats when status loads while backend is degraded", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    const s = sync as unknown as Record<string, unknown>;
    s.backendDegraded = true;
    s.backendDegradedMessage = "Session data unavailable. Click to retry.";
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "",
      stats: MOCK_STATS,
    });
    vi.mocked(api.getStats).mockResolvedValue({
      earliest_session: null,
      machine_count: 1,
      message_count: 100,
      project_count: 3,
      session_count: 8,
    });

    await sync.loadStatus();

    expect(api.getStats).toHaveBeenCalled();
    expect(sync.backendDegraded).toBe(false);
    expect(sync.backendDegradedMessage).toBeNull();
  });

  it("keeps backend degraded when version loads", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    const s = sync as unknown as Record<string, unknown>;
    s.backendDegraded = true;
    s.backendDegradedMessage = "Session data unavailable. Click to retry.";
    vi.mocked(api.getVersion).mockResolvedValue({
      build_date: "",
      commit: "abc123",
      version: "dev",
    });

    await sync.loadVersion();

    expect(sync.remoteUnreachable).toBe(false);
    expect(sync.backendDegraded).toBe(true);
    expect(sync.backendDegradedMessage).toBe("Session data unavailable. Click to retry.");
  });

  it("retries version mode detection after status recovers", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(false);
    const s = sync as unknown as Record<string, unknown>;
    s.serverVersion = null;
    vi.mocked(api.getVersion)
      .mockRejectedValueOnce(new Error("version temporarily unavailable"))
      .mockResolvedValueOnce({
        build_date: "",
        commit: "abc123",
        read_only: false,
        version: "dev",
      });
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "",
      stats: MOCK_STATS,
    });

    await sync.loadVersion();

    expect(api.setEventsAvailable).not.toHaveBeenCalled();
    expect(api.settleStartup).toHaveBeenCalledTimes(1);

    await sync.loadStatus();

    expect(api.getVersion).toHaveBeenCalledTimes(2);
    expect(api.setEventsAvailable).toHaveBeenCalledWith(true);
  });

  it("keeps status health when opportunistic version retry fails", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    const s = sync as unknown as Record<string, unknown>;
    s.serverVersion = null;
    s.remoteUnreachable = true;
    s.backendDegraded = false;
    s.backendDegradedMessage = null;
    vi.mocked(api.getSyncStatus).mockResolvedValue({
      last_sync: "",
      stats: MOCK_STATS,
    });
    vi.mocked(api.getVersion).mockRejectedValue(new Error("version still unavailable"));

    await sync.loadStatus();

    expect(sync.remoteUnreachable).toBe(false);
    expect(sync.backendDegraded).toBe(false);
    expect(sync.backendDegradedMessage).toBeNull();
  });

  it("clears backend degraded when stats load succeeds", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    const s = sync as unknown as Record<string, unknown>;
    s.backendDegraded = true;
    s.backendDegradedMessage = "Session data unavailable. Click to retry.";
    vi.mocked(api.getStats).mockResolvedValue({
      earliest_session: null,
      machine_count: 1,
      message_count: 100,
      project_count: 3,
      session_count: 8,
    });

    await sync.loadStats();

    expect(sync.backendDegraded).toBe(false);
    expect(sync.backendDegradedMessage).toBeNull();
  });

  it("clears backend degraded when the remote becomes unreachable", async () => {
    vi.mocked(api.isRemoteConnection).mockReturnValue(true);
    const s = sync as unknown as Record<string, unknown>;
    s.backendDegraded = true;
    s.backendDegradedMessage = "Session data unavailable. Click to retry.";
    vi.mocked(api.getSyncStatus).mockRejectedValue(new TypeError("Failed to fetch"));

    await sync.loadStatus();

    expect(sync.backendDegraded).toBe(false);
    expect(sync.backendDegradedMessage).toBeNull();
    expect(sync.remoteUnreachable).toBe(true);
  });
});
