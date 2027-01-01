import { describe, it, expect, vi, beforeEach, onTestFinished } from "vite-plus/test";
import { messages } from "./messages.svelte.js";
import { InSessionSearchStore } from "./inSessionSearch.svelte.js";
import { reactiveView } from "./__fixtures__/search-state.svelte.js";
import { modelAliases } from "./modelAliases.svelte.js";
import { readProgress } from "./read-progress.svelte.js";
import { parseContent } from "../utils/content-parser.js";
import type { Session } from "../api/types.js";
import type { DbMessage as Message } from "../api/generated/index.js";
import type { ServiceMessageList as MessagesResponse } from "../api/generated/index.js";
import { ApiError, setServerUrl, TransportError } from "../api/runtime.js";
import { SessionsService } from "../api/generated/index";

const api = vi.hoisted(() => ({
  changes: vi.fn(),
  getMessages: vi.fn(),
  getSession: vi.fn(),
}));

const runtimeMocks = vi.hoisted(() => ({
  signals: [] as AbortSignal[],
}));

vi.mock("../api/runtime.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api/runtime.js")>()),
  isAbortError: (err: unknown) => {
    if (err instanceof DOMException && err.name === "AbortError") {
      return true;
    }
    if (err === null || typeof err !== "object") {
      return false;
    }
    const candidate = err as {
      isCancelled?: unknown;
      name?: unknown;
    };
    return candidate.isCancelled === true || candidate.name === "CancelError";
  },
}));

const sessionsStore = vi.hoisted(() => ({
  markActiveSessionMissing: vi.fn(),
}));

vi.mock("./sessions.svelte.js", () => ({
  sessions: sessionsStore,
}));

vi.mock("../api/generated/index", () => ({
  SessionsService: {
    postApiV1SessionsByIdMessagesChanges: api.changes,
    getApiV1SessionsById: vi.fn(({ id }, options) => api.getSession(id, options)),
    getApiV1SessionsByIdMessages: vi.fn((path, params, options) =>
      api.getMessages(
        path.id,
        {
          from: params.from,
          limit: params.limit,
          direction: params.direction,
          ...(params.expected_revision ? { expected_revision: params.expected_revision } : {}),
        },
        options,
      ),
    ),
  },
}));

function createDeferred<T>() {
  let resolve!: (value: T | PromiseLike<T>) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function generatedCancelError(): Error & { isCancelled: true } {
  const err = new Error("Request aborted") as Error & {
    isCancelled: true;
  };
  err.name = "CancelError";
  err.isCancelled = true;
  return err;
}

function makeSession(id: string, messageCount: number): Session {
  return {
    compaction_count: 0,
    consecutive_failure_max: 0,
    edit_churn_count: 0,
    ended_with_role: "",
    final_failure_streak: 0,
    has_peak_context_tokens: false,
    has_total_output_tokens: false,
    mid_task_compaction_count: 0,
    outcome: "",
    outcome_confidence: "",
    secret_leak_count: 0,
    tool_failure_signal_count: 0,
    tool_retry_count: 0,
    id,
    project: "project-alpha",
    machine: "test-machine",
    agent: "test-agent",
    first_message: null,
    started_at: null,
    ended_at: null,
    message_count: messageCount,
    user_message_count: messageCount,
    total_output_tokens: 0,
    peak_context_tokens: 0,
    is_automated: false,
    created_at: new Date(0).toISOString(),
  };
}

function makeMessage(ordinal: number): Message {
  return {
    id: ordinal + 1,
    session_id: "s1",
    ordinal,
    role: ordinal % 2 === 0 ? "user" : "assistant",
    content: `msg ${ordinal}`,
    timestamp: new Date(ordinal * 1000).toISOString(),
    has_thinking: false,
    thinking_text: "",
    has_tool_use: false,
    content_length: 6,
    model: "",
    token_usage: null,
    context_tokens: 0,
    output_tokens: 0,
    has_context_tokens: false,
    has_output_tokens: false,
    is_system: false,
  };
}

function makeMessagesResponse(rows: Message[]): MessagesResponse {
  return {
    messages: rows,
    count: rows.length,
  };
}

async function setupSession(sessionId: string, messageCount: number, msgs: Message[] = []) {
  vi.mocked(api.getSession).mockResolvedValue(makeSession(sessionId, messageCount));
  vi.mocked(api.getMessages).mockResolvedValue(makeMessagesResponse(msgs));
  await messages.loadSession(sessionId);
}

describe("MessagesStore", () => {
  beforeEach(() => {
    messages.clear();
    readProgress.reset();
    vi.clearAllMocks();
    runtimeMocks.signals.length = 0;
  });

  it("reuses unchanged rows when a tool finishes and a reply arrives", async () => {
    const rows = [0, 1, 2].map(makeMessage);
    const pending = { call_index: 0, category: "Read", tool_name: "Read", tool_use_id: "call-1" };
    rows[1] = { ...rows[1]!, has_tool_use: true, tool_calls: [pending] };
    const digests = ["a", "b", "c"];
    api.getSession.mockResolvedValue(makeSession("s1", 3));
    api.getMessages.mockResolvedValueOnce({ ...makeMessagesResponse(rows), digests });
    await messages.loadSession("s1");

    const requests = vi.mocked(SessionsService.getApiV1SessionsByIdMessages).mock.calls;
    expect(requests[0]?.[1]).toMatchObject({ include_digests: true });

    const changed = { ...rows[1]!, tool_calls: [{ ...pending, result_content: "done" }] };
    api.getSession.mockResolvedValue(makeSession("s1", 4));
    api.changes.mockResolvedValueOnce({
      messages: [changed, makeMessage(3)],
      digests: ["d", "e"],
      unchanged: [0, 2],
    });
    await messages.reload();

    expect(api.changes).toHaveBeenCalledOnce();
    expect(api.changes.mock.calls[0]).toContainEqual({ known: digests });
    expect(messages.messages).toEqual([rows[0], changed, rows[2], makeMessage(3)]);
    expect(messages.messages[0]).toBe(rows[0]);
    expect(messages.messages[2]).toBe(rows[2]);
  });

  it("keeps the second page's digests across a full reload", async () => {
    const rows = Array.from({ length: 1002 }, (_, i) => makeMessage(i));
    api.getSession.mockResolvedValue(makeSession("s1", 1002));
    api.getMessages
      .mockResolvedValueOnce({
        messages: rows.slice(0, 1000),
        digests: rows.slice(0, 1000).map((m) => String(m.ordinal)),
      })
      .mockResolvedValueOnce({ messages: rows.slice(1000), digests: ["1000", "1001"] });
    await messages.loadSession("s1");
    api.getSession.mockResolvedValue(makeSession("s1", 1001));
    api.changes
      .mockResolvedValueOnce({ messages: [], unchanged: rows.slice(0, 1000).map((m) => m.ordinal) })
      .mockResolvedValueOnce({ messages: [], unchanged: [1000] });
    await messages.reload();
    expect(api.changes.mock.calls.map((call) => call[1].known.length)).toEqual([1000, 2]);
    expect(api.changes.mock.calls[1]?.[1]).toEqual({ known: ["1000", "1001"] });
    expect(messages.messages).toHaveLength(1001);
    expect(messages.messages[1000]).toBe(rows[1000]);
  });

  it("reports a failed transcript load and recovers through retryLoad", async () => {
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 2));
    vi.mocked(api.getMessages).mockRejectedValueOnce(new Error("database is locked"));
    await messages.loadSession("s1");

    expect(messages.messages).toEqual([]);
    expect(messages.loadError).toBe("database is locked");

    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(0), makeMessage(1)]),
    );
    await messages.retryLoad();

    expect(messages.messages.map((m) => m.ordinal)).toEqual([0, 1]);
    expect(messages.loadError).toBeNull();
  });

  it("keeps loadError stable during background transient reload and lets retryLoad preempt it", async () => {
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 2));
    let bgSignal: AbortSignal | undefined;
    let bgStarted!: () => void;
    const bgInFlight = new Promise<void>((resolve) => {
      bgStarted = resolve;
    });
    vi.mocked(api.getMessages)
      .mockRejectedValueOnce(new ApiError(500, "injected read failure"))
      .mockImplementationOnce(
        (_id: string, _params: unknown, opts?: { signal?: AbortSignal }) =>
          new Promise((_resolve, reject) => {
            bgSignal = opts?.signal;
            bgStarted();
            opts?.signal?.addEventListener("abort", () => {
              reject(new DOMException("aborted", "AbortError"));
            });
          }),
      )
      .mockResolvedValueOnce(makeMessagesResponse([makeMessage(0), makeMessage(1)]));

    await messages.loadSession("s1");
    await bgInFlight;

    expect(messages.loadError).toBe("injected read failure");
    expect(messages.loading).toBe(false);

    await messages.retryLoad();

    expect(bgSignal?.aborted).toBe(true);
    expect(messages.messages.map((m) => m.ordinal)).toEqual([0, 1]);
    expect(messages.loadError).toBeNull();
    expect(messages.loading).toBe(false);
  });

  it.each(["retryLoad", "loadOlder"] as const)(
    "retries a failed older page with %s",
    async (retry) => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 3_001));
      vi.mocked(api.getMessages).mockResolvedValueOnce(
        makeMessagesResponse(Array.from({ length: 100 }, (_, i) => makeMessage(3_000 - i))),
      );
      await messages.loadSession("s1");
      expect(messages.loadError).toBeNull();

      vi.mocked(api.getMessages).mockRejectedValueOnce(new Error("older page failed"));
      await messages.loadOlder();
      expect(messages.loadError).toBe("older page failed");
      expect(messages.messages).toHaveLength(100);

      vi.mocked(api.getMessages).mockResolvedValueOnce(
        makeMessagesResponse(Array.from({ length: 101 }, (_, i) => makeMessage(2_901 - i))),
      );
      await messages[retry]();

      expect(messages.loadError).toBeNull();
      expect(messages.messages).toHaveLength(200);
      expect(messages.messages[0]!.ordinal).toBe(2_801);
    },
  );

  it("publishes the read-progress token when Retry completes a partial first load", async () => {
    const all = Array.from({ length: 1500 }, (_, ordinal) => makeMessage(ordinal));
    let failPageTwo = true;
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", 1500),
      transcript_revision: "rev-1",
    } as Session);
    vi.mocked(api.getMessages).mockImplementation(
      async (_id: string, params: { from?: number; limit?: number; direction?: string }) => {
        const limit = params.limit ?? 1000;
        const direction = params.direction ?? "asc";
        const from = params.from ?? (direction === "desc" ? all.length - 1 : 0);
        if (failPageTwo && direction === "asc" && from === 1000) {
          throw new Error("page two failed");
        }
        const rows =
          direction === "desc"
            ? all.slice(Math.max(0, from - limit + 1), from + 1).reverse()
            : all.slice(from, from + limit);
        return makeMessagesResponse(rows);
      },
    );
    await messages.loadSession("s1");
    expect(messages.loadError).toBe("page two failed");
    expect(messages.activeSessionToken).toBeNull();

    failPageTwo = false;
    await messages.retryLoad();

    expect(messages.messages).toHaveLength(1500);
    expect(messages.loadError).toBeNull();
    expect(messages.activeSessionToken).toBe("rev-1");
  });

  it("shows find as loading, not as having no results, while a reread runs", async () => {
    await setupSession("s1", 1, [makeMessage(0)]);
    const view = reactiveView({
      selectedOrdinal: null,
      sortNewestFirst: false,
      selectOrdinal: vi.fn(),
      setFollowLatest: vi.fn(),
    });
    const search = new InSessionSearchStore(messages, view);
    onTestFinished(() => search.destroy());
    search.open();
    search.query = "edited";
    await vi.waitFor(() => expect(search.isActive).toBe(true));
    expect(search.loadingHistory).toBe(false);

    const read = createDeferred<MessagesResponse>();
    api.getSession.mockResolvedValue(makeSession("s1", 2));
    api.getMessages.mockReturnValue(read.promise);
    const reread = messages.reload();
    await vi.waitFor(() => expect(api.getMessages).toHaveBeenCalledTimes(2));
    expect(search.total).toBe(0);
    expect(search.loadingHistory).toBe(true);

    read.resolve(makeMessagesResponse([{ ...makeMessage(0), content: "edited" }, makeMessage(1)]));
    await reread;
    await vi.waitFor(() => expect(search.total).toBe(1));
    expect(search.loadingHistory).toBe(false);

    // An empty search box has nothing to wait for.
    search.query = "";
    await vi.waitFor(() => expect(search.isActive).toBe(false));
    const second = createDeferred<MessagesResponse>();
    api.getSession.mockResolvedValue(makeSession("s1", 3));
    api.getMessages.mockReturnValue(second.promise);
    const again = messages.reload();
    await vi.waitFor(() => expect(messages.reloading).toBe(true));
    expect(search.loadingHistory).toBe(false);
    second.resolve(makeMessagesResponse([makeMessage(2)]));
    await again;
  });

  it("keeps a partial first-load failure through session search until Retry reloads", async () => {
    const all = Array.from({ length: 1500 }, (_, ordinal) => makeMessage(ordinal));
    let failPageTwo = true;
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", 1500),
      transcript_revision: "rev-1",
    } as Session);
    vi.mocked(api.getMessages).mockImplementation(
      async (_id: string, params: { from?: number; limit?: number; direction?: string }) => {
        const limit = params.limit ?? 1000;
        const from = params.from ?? 0;
        if (failPageTwo && from === 1000) throw new Error("page two failed");
        return makeMessagesResponse(all.slice(from, from + limit));
      },
    );
    await messages.loadSession("s1");
    expect(messages.loadError).toBe("page two failed");
    expect(messages.activeSessionToken).toBeNull();

    failPageTwo = false;
    await messages.ensureHistoryLoaded();

    expect(messages.messages).toHaveLength(1500);
    expect(messages.loadError).toBe("page two failed");
    expect(messages.activeSessionToken).toBeNull();

    await messages.retryLoad();

    expect(messages.loadError).toBeNull();
    expect(messages.activeSessionToken).toBe("rev-1");
  });

  it("keeps a transcript failure through a failed search read until Retry reloads", async () => {
    const all = Array.from({ length: 1500 }, (_, ordinal) => makeMessage(ordinal));
    let failPageTwo = true;
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", 1500),
      transcript_revision: "rev-1",
    } as Session);
    vi.mocked(api.getMessages).mockImplementation(
      async (_id: string, params: { from?: number; limit?: number }) => {
        const limit = params.limit ?? 1000;
        const from = params.from ?? 0;
        if (failPageTwo && from === 1000) throw new Error("page two failed");
        return makeMessagesResponse(all.slice(from, from + limit));
      },
    );
    await messages.loadSession("s1");
    await messages.ensureHistoryLoaded();
    expect(messages.loadError).toBe("page two failed");

    failPageTwo = false;
    await messages.retryLoad();

    expect(messages.loadError).toBeNull();
    expect(messages.activeSessionToken).toBe("rev-1");
  });

  it("keeps a failed first page through session search until Retry reloads", async () => {
    const all = Array.from({ length: 1500 }, (_, ordinal) => makeMessage(ordinal));
    let failFirstPage = true;
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", 1500),
      transcript_revision: "rev-1",
    } as Session);
    vi.mocked(api.getMessages).mockImplementation(
      async (_id: string, params: { from?: number; limit?: number }) => {
        const limit = params.limit ?? 1000;
        const from = params.from ?? 0;
        if (failFirstPage) throw new Error("first page failed");
        return makeMessagesResponse(all.slice(from, from + limit));
      },
    );
    await messages.loadSession("s1");
    expect(messages.messages).toEqual([]);
    expect(messages.loadError).toBe("first page failed");
    expect(messages.activeSessionToken).toBeNull();

    failFirstPage = false;
    await messages.ensureHistoryLoaded();

    expect(messages.messages).toHaveLength(1500);
    expect(messages.loadError).toBe("first page failed");
    expect(messages.activeSessionToken).toBeNull();

    await messages.retryLoad();

    expect(messages.loadError).toBeNull();
    expect(messages.activeSessionToken).toBe("rev-1");
  });

  it("fetches metadata immediately, then gates multi-page reads and folds ready reloads", async () => {
    for (const [count, metadataPending] of [
      [1001, false],
      [1001, true],
      [20, false],
      [1000, false],
    ] as const) {
      messages.clear();
      vi.clearAllMocks();
      const ready = createDeferred<void>();
      const metadata = createDeferred<Session>();
      const rows = Array.from({ length: count === 1001 && !metadataPending ? 1001 : 1 }, (_, i) =>
        makeMessage(i),
      );
      api.getSession.mockResolvedValue(makeSession("s1", count));
      if (metadataPending) api.getSession.mockReturnValueOnce(metadata.promise);
      api.getMessages.mockImplementation(async (_id, params) =>
        makeMessagesResponse(rows.slice(params.from, params.from + params.limit)),
      );
      const load = messages.loadSession("s1", ready.promise);
      expect(api.getSession).toHaveBeenCalledTimes(1);
      if (!metadataPending) await new Promise((resolve) => setTimeout(resolve, 0));
      const reload = rows.length === 1001 ? messages.reload() : undefined;
      expect(api.getMessages).not.toHaveBeenCalled();
      ready.resolve();
      const readyReload = rows.length === 1001 ? undefined : messages.reload();
      expect(api.getMessages).not.toHaveBeenCalled();
      metadata.resolve(makeSession("s1", count));
      await Promise.all([load, reload, readyReload]);
      expect(api.getMessages).toHaveBeenCalledTimes(rows.length === 1001 ? 2 : 1);
      expect(messages.messages).toEqual(rows);

      if (rows.length === 1001) {
        await messages.reload();
        expect(api.getMessages).toHaveBeenCalledTimes(4);
      }
    }
  });

  it.each([1, 3])(
    "uses the completed transcript count when metadata reports %i messages",
    async (count) => {
      api.getSession.mockResolvedValue(makeSession("s1", count));
      api.getMessages.mockResolvedValue(makeMessagesResponse([makeMessage(0), makeMessage(1)]));

      await messages.loadSession("s1");

      expect(messages.messages.map((row) => row.content)).toEqual(["msg 0", "msg 1"]);
      expect(messages.historyComplete).toBe(true);
      expect(messages.messageCount).toBe(2);
    },
  );

  it("recovers from a transient first read after the watch becomes ready", async () => {
    const ready = createDeferred<void>();
    api.getSession.mockResolvedValue(makeSession("s1", 1001));
    api.getMessages
      .mockRejectedValueOnce(new ApiError(503, "unavailable"))
      .mockResolvedValue(makeMessagesResponse([makeMessage(0)]));

    const load = messages.loadSession("s1", ready.promise);
    expect(api.getMessages).not.toHaveBeenCalled();
    // The watch settles readiness and invokes its reload callback in the same turn.
    ready.resolve();
    const reload = messages.reload();
    await Promise.all([load, reload]);

    await vi.waitFor(() => {
      expect(messages.messages.map((row) => row.content)).toEqual(["msg 0"]);
    });
  });

  it("recovers all rows after a transient second-page failure with an unchanged revision", async () => {
    const rows = Array.from({ length: 1500 }, (_, i) => makeMessage(i));
    api.getSession.mockResolvedValue(makeSession("s1", 1500));
    api.getMessages
      .mockResolvedValueOnce({
        ...makeMessagesResponse(rows.slice(0, 1000)),
        transcript_revision: "r1",
      })
      .mockRejectedValueOnce(new ApiError(503, "unavailable"))
      .mockImplementation(async (_id, params) => ({
        ...makeMessagesResponse(rows.slice(params.from, params.from + params.limit)),
        transcript_revision: "r1",
      }));

    await messages.loadSession("s1", Promise.resolve());
    await messages.reload();

    expect(api.getMessages.mock.calls[1]).toEqual([
      "s1",
      { from: 1000, limit: 1000, direction: "asc", expected_revision: "r1" },
      expect.anything(),
    ]);
    expect(messages.messages).toHaveLength(1500);
    expect(messages.messages).toEqual(rows);
    expect(messages.messageCount).toBe(1500);
    expect(messages.historyComplete).toBe(true);
    expect(messages.hasOlder).toBe(false);
  });

  it("keeps catch-up reloads once the initial read starts", async () => {
    const firstRead = createDeferred<MessagesResponse>();
    const started = createDeferred<void>();
    api.getSession.mockResolvedValue(makeSession("s1", 1));
    api.getMessages
      .mockImplementationOnce(() => {
        started.resolve();
        return firstRead.promise;
      })
      .mockResolvedValue(makeMessagesResponse([makeMessage(0)]));
    const load = messages.loadSession("s1", Promise.resolve());
    await started.promise;
    const reload = messages.reload();
    firstRead.resolve(makeMessagesResponse([makeMessage(0)]));
    await Promise.all([load, reload]);
    expect(api.getMessages).toHaveBeenCalledTimes(2);
  });

  it("keeps reloads for a newer selection while an old watch is pending", async () => {
    const ready = createDeferred<void>();
    api.getSession.mockResolvedValueOnce(makeSession("s1", 1001));
    const oldLoad = messages.loadSession("s1", ready.promise);
    await new Promise((resolve) => setTimeout(resolve, 0));
    api.getSession.mockResolvedValue(makeSession("s2", 1));
    api.getMessages.mockResolvedValue(
      makeMessagesResponse([{ ...makeMessage(0), session_id: "s2" }]),
    );
    const newLoad = messages.loadSession("s2");
    const reload = messages.reload();
    await Promise.all([newLoad, reload]);
    expect(api.getMessages).toHaveBeenCalledTimes(2);
    expect(api.getMessages.mock.calls.every(([id]) => id === "s2")).toBe(true);
    api.getMessages.mockRejectedValueOnce(generatedCancelError());
    ready.resolve();
    await oldLoad;
    expect(messages.sessionId).toBe("s2");
  });

  it.each(["recover", "exhaust", "switch", "permanent", "bug"])(
    "reload retry %s",
    async (outcome) => {
      vi.useFakeTimers();
      try {
        await setupSession("s1", 1, [makeMessage(0)]);
        vi.mocked(api.getSession).mockClear();
        vi.mocked(api.getSession).mockRejectedValue(
          outcome === "bug"
            ? new TypeError("Cannot read properties of undefined")
            : new ApiError(outcome === "permanent" ? 404 : 503, "unavailable"),
        );
        if (outcome === "recover") {
          vi.mocked(api.getSession)
            .mockRejectedValueOnce(new ApiError(503, "unavailable"))
            .mockResolvedValue(makeSession("s1", 2));
          vi.mocked(api.getMessages)
            .mockRejectedValueOnce(new TransportError(new TypeError("Failed to fetch")))
            .mockResolvedValue(makeMessagesResponse([makeMessage(0), makeMessage(1)]));
        }
        const reload = messages.reload();
        await vi.advanceTimersByTimeAsync(0);
        expect(api.getSession).toHaveBeenCalledTimes(1);
        expect(messages.messages.map((row) => row.content)).toEqual(["msg 0"]);
        if (outcome === "switch") {
          await setupSession("s2", 1, [
            { ...makeMessage(0), session_id: "s2", content: "new selection" },
          ]);
        }
        await vi.advanceTimersByTimeAsync(1000);
        await reload;
        expect(api.getSession).toHaveBeenCalledTimes(
          outcome === "recover" || outcome === "exhaust" ? 3 : outcome === "switch" ? 2 : 1,
        );
        if (outcome === "recover") {
          expect(messages.messages.map((row) => row.content)).toEqual(["msg 0", "msg 1"]);
          expect(messages.messageCount).toBe(2);
        } else if (outcome === "switch") {
          expect(messages.sessionId).toBe("s2");
          expect(messages.messages.map((row) => row.content)).toEqual(["new selection"]);
        } else {
          expect(messages.messages.map((row) => row.content)).toEqual(["msg 0"]);
        }
      } finally {
        vi.useRealTimers();
      }
    },
  );

  it("reports a failed metadata fetch to the sessions store", async () => {
    const err = new Error("session not found");
    vi.mocked(api.getSession).mockRejectedValue(err);
    vi.mocked(api.getMessages).mockResolvedValue(makeMessagesResponse([]));

    await messages.loadSession("s1");

    expect(sessionsStore.markActiveSessionMissing).toHaveBeenCalledWith("s1", err);
  });

  it("does not report aborted metadata fetches", async () => {
    vi.mocked(api.getSession).mockRejectedValue(generatedCancelError());

    await messages.loadSession("s1");

    expect(sessionsStore.markActiveSessionMissing).not.toHaveBeenCalled();
  });

  it("does not report a stale metadata 404 after a newer load for the same session", async () => {
    const staleProbe = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValueOnce(staleProbe.promise);
    const staleLoad = messages.loadSession("s1");
    await Promise.resolve();
    messages.cancelInFlight();

    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 1));
    vi.mocked(api.getMessages).mockResolvedValue(makeMessagesResponse([makeMessage(0)]));
    await messages.loadSession("s1");
    expect(messages.messages).toHaveLength(1);

    staleProbe.reject(new Error("session not found"));
    await staleLoad;

    expect(sessionsStore.markActiveSessionMissing).not.toHaveBeenCalled();
  });

  it("does not report a stale message-load failure after a newer load for the same session", async () => {
    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 1));
    const stalePage = createDeferred<MessagesResponse>();
    vi.mocked(api.getMessages).mockReturnValueOnce(
      stalePage.promise as ReturnType<typeof api.getMessages>,
    );
    const staleLoad = messages.loadSession("s1");
    await vi.waitFor(() => {
      expect(vi.mocked(api.getMessages)).toHaveBeenCalledTimes(1);
    });
    messages.cancelInFlight();

    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 1));
    vi.mocked(api.getMessages).mockResolvedValue(makeMessagesResponse([makeMessage(0)]));
    await messages.loadSession("s1");
    expect(messages.messages).toHaveLength(1);

    stalePage.reject(new Error("session not found"));
    await staleLoad;

    expect(sessionsStore.markActiveSessionMissing).not.toHaveBeenCalled();
  });

  it("aborts in-flight reads without clearing cached messages", async () => {
    await setupSession("s1", 1, [makeMessage(0)]);
    const cached = messages.messages;
    const pending = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValueOnce(pending.promise);

    void messages.reload();
    await Promise.resolve();
    const signal = vi.mocked(api.getMessages).mock.lastCall?.[2]?.signal;
    messages.cancelInFlight();

    expect(signal?.aborted).toBe(true);
    expect(messages.messages).toBe(cached);

    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 1));
    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse([makeMessage(0)]));
    const resumed = messages.loadSession("s1");
    expect(messages.messages).toBe(cached);
    await resumed;
    expect(messages.messages).toHaveLength(1);
  });

  it("should clear reload state when loading a new session", async () => {
    await setupSession("s1", 10);
    expect(messages.sessionId).toBe("s1");

    // Trigger a reload that hangs
    const { promise: pendingReload, resolve: resolveReload } = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValue(pendingReload);

    const p1 = messages.reload();

    // Switch to session s2
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s2", 5));
    await messages.loadSession("s2");

    expect(messages.sessionId).toBe("s2");

    // A new reload should create a fresh promise, not reuse p1
    const { promise: s2Reload, resolve: resolveS2 } = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValue(s2Reload);
    const p2 = messages.reload();
    expect(p2).not.toBe(p1);

    // Resolve dangling promises to clean up
    resolveReload(makeSession("s1", 10));
    resolveS2(makeSession("s2", 5));
    await Promise.all([p1, p2]);
  });

  it("updates mainModel when older messages supply the model", async () => {
    const tail = Array.from({ length: 1_000 }, (_, i) => makeMessage(3_999 - i));
    await setupSession("s1", 4_000, tail);
    expect(messages.mainModel).toBe("");

    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([
        makeMessage(3_000),
        { ...makeMessage(2_999), model: "claude-3-opus" },
        makeMessage(2_998),
      ]),
    );
    await messages.loadOlder();

    expect(messages.mainModel).toBe("claude-3-opus");
  });

  it("should retain mainModel during reload", async () => {
    const msgs = Array.from({ length: 5 }, (_, i) => ({
      ...makeMessage(i),
      model: "claude-3-opus",
      reasoning_effort: i < 3 ? "high" : "medium",
    }));
    await setupSession("s1", 5, msgs);

    expect(messages.mainModel).toBe("claude-3-opus");
    expect(messages.mainModelInfo).toEqual({
      model: "claude-3-opus",
      reasoningEffort: "high",
    });

    // A smaller transcript triggers a full reload and its stable model state.
    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 2));
    const { promise: hang, resolve: resolveHang } = createDeferred<MessagesResponse>();
    vi.mocked(api.getMessages).mockReturnValueOnce(hang);

    const p = messages.reload();
    await vi.waitFor(() => expect(messages.loading).toBe(true));

    expect(messages.mainModel).toBe("claude-3-opus");
    expect(messages.mainModelInfo).toEqual({
      model: "claude-3-opus",
      reasoningEffort: "high",
    });

    resolveHang(makeMessagesResponse(msgs.slice(0, 2)));
    await p;

    expect(messages.mainModel).toBe("claude-3-opus");
  });

  it("groups the displayed main model but resumes with the reported one", async () => {
    modelAliases.set({ "m-00000000a1": "vendor/group" });
    try {
      await setupSession("s1", 2, [makeMessage(0), { ...makeMessage(1), model: "m-00000000a1" }]);

      expect(messages.displayMainModel).toBe("vendor/group");
      expect(messages.mainModel).toBe("m-00000000a1");
      expect(messages.resumeModelFor("s1")).toBe("m-00000000a1");
    } finally {
      modelAliases.set(undefined);
    }
  });

  it("keeps the grouped main model while a reload is in flight", async () => {
    try {
      // Two keys with two messages each form a group of four, which beats
      // the three messages of "solo". The raw winner alone is "solo".
      const models = [
        "m-00000000a1",
        "m-00000000a1",
        "m-00000000a2",
        "m-00000000a2",
        "solo",
        "solo",
        "solo",
      ];
      const msgs = models.map((model, i) => ({
        ...makeMessage(i),
        role: "assistant",
        model,
        reasoning_effort: model === "solo" ? "low" : "high",
      }));
      await setupSession("s1", msgs.length, msgs);
      // The session page usually gets the alias map from the usage response,
      // after the transcript has loaded.
      modelAliases.set({ "m-00000000a1": "vendor/group", "m-00000000a2": "vendor/group" });
      expect(messages.mainModel).toBe("solo");
      expect(messages.displayMainModelInfo).toEqual({
        model: "vendor/group",
        reasoningEffort: "high",
      });

      vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 2));
      const { promise: hang, resolve: resolveHang } = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages).mockReturnValueOnce(hang);
      const p = messages.reload();
      await vi.waitFor(() => expect(messages.loading).toBe(true));

      expect(messages.displayMainModelInfo).toEqual({
        model: "vendor/group",
        reasoningEffort: "high",
      });
      expect(messages.mainModel).toBe("solo");

      resolveHang(makeMessagesResponse(msgs.slice(0, 2)));
      await p;
    } finally {
      modelAliases.set(undefined);
    }
  });

  it("gates resume models through an in-flight, failed, and recovered reload", async () => {
    const modelMessage = {
      ...makeMessage(1),
      model: "claude sonnet",
    };
    await setupSession("s1", 2, [makeMessage(0), modelMessage]);
    expect(messages.resumeModelFor("s1")).toBe("claude sonnet");

    const pendingSession = createDeferred<Session>();
    const pendingMessages = createDeferred<MessagesResponse>();
    vi.mocked(api.getSession).mockReturnValueOnce(pendingSession.promise);
    vi.mocked(api.getMessages).mockReturnValueOnce(pendingMessages.promise);
    const inFlight = messages.reload();
    expect(messages.resumeModelFor("s1")).toBe("");

    pendingSession.resolve(makeSession("s1", 2));
    await vi.waitFor(() => {
      expect(vi.mocked(api.getMessages)).toHaveBeenCalledTimes(2);
    });
    pendingMessages.resolve(makeMessagesResponse([makeMessage(0), modelMessage]));
    await inFlight;
    expect(messages.resumeModelFor("s1")).toBe("claude sonnet");

    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 2));
    vi.mocked(api.getMessages).mockRejectedValueOnce(new Error("reload failed"));
    await messages.reload();
    expect(messages.resumeModelFor("s1")).toBe("");

    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 2));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(0), modelMessage]),
    );
    await messages.reload();
    expect(messages.resumeModelFor("s1")).toBe("claude sonnet");
  });

  it("keeps partial history ineligible through page failure and pagination recovery", async () => {
    const modelMessage = {
      ...makeMessage(999),
      model: "claude sonnet",
    };
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 3_001));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse(
        Array.from({ length: 100 }, (_, i) => ({
          ...makeMessage(999 - i),
          model: i === 0 ? modelMessage.model : "",
        })),
      ),
    );
    await messages.loadSession("s1");
    expect(messages.resumeModelFor("s1")).toBe("");

    vi.mocked(api.getMessages).mockRejectedValueOnce(new Error("older page failed"));
    await messages.loadOlder();
    expect(messages.resumeModelFor("s1")).toBe("");

    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse(
        Array.from({ length: 901 }, (_, i) => ({
          ...makeMessage(900 - i),
          model: i === 1 ? modelMessage.model : "",
        })),
      ),
    );
    await messages.loadOlder();
    expect(messages.resumeModelFor("s1")).toBe("claude sonnet");
  });

  it("coalesces reloads and resets eligibility on session replacement and clear", async () => {
    const s1Message = { ...makeMessage(1), model: "claude sonnet" };
    await setupSession("s1", 2, [makeMessage(0), s1Message]);

    const pendingSession = createDeferred<Session>();
    const pendingMessages = createDeferred<MessagesResponse>();
    vi.mocked(api.getSession).mockReturnValueOnce(pendingSession.promise);
    vi.mocked(api.getMessages).mockReturnValueOnce(pendingMessages.promise);
    const first = messages.reload();
    expect(messages.reload()).toBe(first);
    expect(messages.resumeModelFor("s1")).toBe("");

    pendingSession.resolve(makeSession("s1", 2));
    await vi.waitFor(() => {
      expect(vi.mocked(api.getMessages)).toHaveBeenCalledTimes(2);
    });
    pendingMessages.resolve(makeMessagesResponse([makeMessage(0), s1Message]));
    await first;
    expect(messages.resumeModelFor("s1")).toBe("claude sonnet");

    const replacementSession = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValueOnce(replacementSession.promise);
    const replacementReload = messages.reload();
    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s2", 1));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([
        {
          ...makeMessage(0),
          role: "assistant",
          model: "o3-mini",
        },
      ]),
    );
    await messages.loadSession("s2");
    expect(messages.resumeModelFor("s1")).toBe("");
    expect(messages.resumeModelFor("s2")).toBe("o3-mini");
    replacementSession.resolve(makeSession("s1", 2));
    await replacementReload;

    messages.clear();
    expect(messages.resumeModelFor("s2")).toBe("");
  });

  it("ignores a deferred old-session page after the replacement session loads", async () => {
    const s1Page = createDeferred<MessagesResponse>();
    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 1));
    vi.mocked(api.getMessages).mockReturnValueOnce(s1Page.promise);
    const s1Load = messages.loadSession("s1");
    await vi.waitFor(() => {
      expect(vi.mocked(api.getMessages)).toHaveBeenCalledTimes(1);
    });

    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s2", 1));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([
        {
          ...makeMessage(0),
          role: "assistant",
          model: "o3-mini",
        },
      ]),
    );
    await messages.loadSession("s2");
    expect(messages.resumeModelFor("s2")).toBe("o3-mini");

    s1Page.resolve(
      makeMessagesResponse([
        {
          ...makeMessage(0),
          role: "assistant",
          model: "claude sonnet",
        },
      ]),
    );
    await s1Load;

    expect(messages.sessionId).toBe("s2");
    expect(messages.mainModel).toBe("o3-mini");
    expect(messages.resumeModelFor("s2")).not.toBe("claude sonnet");
    expect(messages.resumeModelFor("s2")).toBe("o3-mini");
  });

  it("publishes a new transcript token only after refreshed messages arrive", async () => {
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", 2),
      transcript_revision: "old",
    });
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(0), makeMessage(1)]),
    );
    await messages.loadSession("s1");
    expect(messages.activeSessionToken).toBe("old");

    vi.mocked(api.getSession).mockResolvedValueOnce({
      ...makeSession("s1", 2),
      transcript_revision: "new",
    });
    const refreshed = createDeferred<MessagesResponse>();
    vi.mocked(api.getMessages).mockReturnValueOnce(refreshed.promise);

    const reload = messages.reload();
    await vi.waitFor(() => {
      expect(vi.mocked(api.getMessages)).toHaveBeenCalledTimes(2);
    });
    expect(messages.activeSessionToken).toBe("old");

    refreshed.resolve(makeMessagesResponse([makeMessage(0), makeMessage(1)]));
    await reload;
    expect(messages.activeSessionToken).toBe("new");
  });

  it("publishes the earliest changed ordinal with a revised token", async () => {
    const original = [makeMessage(0), makeMessage(1), makeMessage(2)];
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", original.length),
      transcript_revision: "old",
    });
    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse(original));
    await messages.loadSession("s1");

    vi.mocked(api.getSession).mockResolvedValueOnce({
      ...makeSession("s1", original.length),
      transcript_revision: "new",
    });
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([
        { ...makeMessage(0), content: "edited earlier message" },
        makeMessage(1),
        makeMessage(2),
      ]),
    );

    await messages.reload();

    expect(messages.activeSessionToken).toBe("new");
    expect(messages.activeSessionUnreadOrdinal).toBe(0);
  });

  it("ignores replacement row IDs when locating changed transcript content", async () => {
    const original = [makeMessage(0), makeMessage(1)];
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", original.length),
      transcript_revision: "old",
    });
    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse(original));
    await messages.loadSession("s1");

    vi.mocked(api.getSession).mockResolvedValueOnce({
      ...makeSession("s1", original.length),
      transcript_revision: "new",
    });
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse(
        original.map((message) => ({
          ...message,
          id: message.id + 100,
        })),
      ),
    );

    await messages.reload();

    expect(messages.activeSessionToken).toBe("new");
    expect(messages.activeSessionUnreadOrdinal).toBeNull();
  });

  it("keeps a revised token pending until progressively loaded history is visible", async () => {
    const count = 4_000;
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", count),
      transcript_revision: "old",
    });
    const tail = Array.from({ length: 1_000 }, (_, i) => makeMessage(count - 1 - i));
    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse(tail));
    await messages.loadSession("s1");
    expect(messages.hasOlder).toBe(true);
    expect(messages.activeSessionToken).toBe("old");

    vi.mocked(api.getSession).mockResolvedValueOnce({
      ...makeSession("s1", count),
      transcript_revision: "new",
    });
    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse([...tail].reverse()));
    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse([makeMessage(3999)]));
    await messages.reload();
    expect(messages.activeSessionToken).toBe("old");

    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(3000), makeMessage(1), makeMessage(0)]),
    );
    await messages.loadOlder();
    expect(messages.hasOlder).toBe(false);
    expect(messages.activeSessionToken).toBe("new");
    expect(messages.activeSessionUnreadOrdinal).toBe(0);
  });

  it("publishes an already-current token for progressively loaded history", async () => {
    const count = 4_000;
    readProgress.baseline("s1", "current", count - 1);
    vi.mocked(api.getSession).mockResolvedValue({
      ...makeSession("s1", count),
      transcript_revision: "current",
    });
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse(Array.from({ length: 1_000 }, (_, i) => makeMessage(count - 1 - i))),
    );

    await messages.loadSession("s1");

    expect(messages.hasOlder).toBe(true);
    expect(messages.activeSessionToken).toBe("current");
  });

  it("should not carry over mainModel to a different session", async () => {
    const s1Msgs = Array.from({ length: 3 }, (_, i) => ({
      ...makeMessage(i),
      model: "claude-3-opus",
    }));
    await setupSession("s1", 3, s1Msgs);
    expect(messages.mainModel).toBe("claude-3-opus");

    // Switch to s2 with a different model.
    const s2Msgs = Array.from({ length: 3 }, (_, i) => ({
      ...makeMessage(i),
      model: "claude-3-sonnet",
    }));
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s2", 3));
    vi.mocked(api.getMessages).mockResolvedValue(makeMessagesResponse(s2Msgs));
    await messages.loadSession("s2");

    // Must show s2's model, not s1's.
    expect(messages.mainModel).toBe("claude-3-sonnet");
  });

  it("should not reuse reload promise from different session", async () => {
    await setupSession("s1", 10);

    // Start reload for s1
    const { promise: s1Promise, resolve: resolveS1 } = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValue(s1Promise);

    const p1 = messages.reload();

    // Switch to s2
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s2", 5));
    await messages.loadSession("s2");

    // Start reload for s2 — must be a new promise
    const { promise: s2Promise, resolve: resolveS2 } = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValue(s2Promise);

    const p2 = messages.reload();

    expect(p2).not.toBe(p1);

    resolveS1(makeSession("s1", 10));
    resolveS2(makeSession("s2", 5));
    await Promise.all([p1, p2]);
  });

  it("should no-op ensureOrdinalLoaded when full session is already loaded", async () => {
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 20));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse(Array.from({ length: 20 }, (_, i) => makeMessage(i))),
    );

    await messages.loadSession("s1");

    expect(messages.messages.length).toBe(20);
    expect(messages.messages[0]).toBeDefined();
    expect(messages.messages[0]!.ordinal).toBe(0);
    expect(messages.hasOlder).toBe(false);

    await messages.ensureOrdinalLoaded(5);

    expect(vi.mocked(api.getMessages)).toHaveBeenCalledTimes(1);
    expect(messages.messages.length).toBe(20);
    expect(messages.messages[0]).toBeDefined();
    expect(messages.messages[0]!.ordinal).toBe(0);
  });

  it("should not clear pending reload of a new session when old session reload finishes", async () => {
    // 1. Setup Session A
    await setupSession("s1", 10);

    // 2. Start Reload for Session A (P1) — hangs
    const { promise: p1Promise, resolve: resolveP1 } = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValue(p1Promise);

    const p1 = messages.reload();

    // 3. Switch to Session B
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s2", 5));
    await messages.loadSession("s2");

    // 4. Start Reload for Session B (P2) — hangs
    const { promise: p2Promise, resolve: resolveP2 } = createDeferred<Session>();
    vi.mocked(api.getSession).mockReturnValue(p2Promise);

    const p2 = messages.reload();

    // 5. Coalesced reload for Session B
    const p3 = messages.reload();
    expect(p3).toBe(p2); // Should reuse P2

    // 6. Resolve P1 (Session A).
    // This should NOT interfere with Session B's pending reload.
    const callsBeforeP1 = vi.mocked(api.getSession).mock.calls.length;
    resolveP1(makeSession("s1", 10));
    await p1;

    // P1 completing must not trigger an auto-reload for
    // Session B — getSession call count should be unchanged
    expect(vi.mocked(api.getSession).mock.calls.length).toBe(callsBeforeP1);

    // 7. Resolve P2 (Session B).
    // The pending reload should trigger automatically and
    // update state with the new count (6).
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s2", 6));
    vi.mocked(api.getMessages).mockResolvedValue(
      makeMessagesResponse(
        Array.from({ length: 6 }, (_, i) => ({ ...makeMessage(i), session_id: "s2" })),
      ),
    );
    const callsBeforeP2 = vi.mocked(api.getSession).mock.calls.length;
    resolveP2(makeSession("s2", 5));

    // Wait for the automatic pending reload to fire and
    // call getSession again
    await vi.waitFor(() => {
      expect(vi.mocked(api.getSession).mock.calls.length).toBeGreaterThan(callsBeforeP2);
    });

    // The auto-reload fetched session with count=6,
    // confirming it actually ran and updated state
    expect(messages.messageCount).toBe(6);
  });

  it("should fallback to full reload if incremental fetch is out of sync", async () => {
    // 1. Initial State: Session 's1' with 2 messages
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 2));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(0), makeMessage(1)]),
    );

    await messages.loadSession("s1");
    expect(messages.messageCount).toBe(2);

    // 2. Prepare for Reload
    // New state on server: count=4.
    // Incremental fetch returns only [2], missing [3].
    // This mismatch should trigger full reload.

    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 4));

    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse([makeMessage(2)]));

    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(1), makeMessage(0), makeMessage(2), makeMessage(3)]),
    );

    await messages.reload();

    expect(messages.messageCount).toBe(4);
    expect(messages.messages.length).toBe(4);
    expect(messages.messages[3]!.ordinal).toBe(3);

    expect(vi.mocked(api.getMessages)).toHaveBeenLastCalledWith(
      "s1",
      expect.objectContaining({
        from: 0,
        limit: 1000,
        direction: "asc",
      }),
      expect.objectContaining({
        signal: expect.any(AbortSignal),
      }),
    );
  });

  it("should refresh the loaded window when reload count is unchanged", async () => {
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 3));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(0), makeMessage(1), makeMessage(2)]),
    );

    await messages.loadSession("s1");
    expect(messages.messages[0]!.content).toBe("msg 0");

    const updated = {
      ...makeMessage(0),
      content: "msg 0 rewritten content",
      content_length: "msg 0 rewritten content".length,
    };
    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 3));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([updated, makeMessage(1), makeMessage(2)]),
    );

    await messages.reload();

    expect(messages.messageCount).toBe(3);
    expect(messages.messages).toHaveLength(3);
    expect(messages.messages[0]!.content).toBe("msg 0 rewritten content");
    expect(vi.mocked(api.getMessages)).toHaveBeenLastCalledWith(
      "s1",
      expect.objectContaining({
        from: 0,
        limit: 1000,
        direction: "asc",
      }),
      expect.objectContaining({
        signal: expect.any(AbortSignal),
      }),
    );
  });

  it("should clear parser caches for same-length rewritten messages on same-count reload", async () => {
    const original = {
      ...makeMessage(0),
      content: "alpha1",
      content_length: 6,
    };
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 1));
    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse([original]));

    await messages.loadSession("s1");
    expect(
      parseContent(original.content, original.has_tool_use, original.id, original.content_length),
    ).toEqual([{ type: "text", content: "alpha1" }]);

    const rewritten = {
      ...original,
      content: "bravo2",
    };
    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 1));
    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse([rewritten]));

    await messages.reload();

    expect(messages.messages[0]!.content).toBe("bravo2");
    expect(
      parseContent(
        messages.messages[0]!.content,
        messages.messages[0]!.has_tool_use,
        messages.messages[0]!.id,
        messages.messages[0]!.content_length,
      ),
    ).toEqual([{ type: "text", content: "bravo2" }]);
  });

  it("should refresh the loaded tail when appending new messages", async () => {
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 2));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(0), makeMessage(1)]),
    );

    await messages.loadSession("s1");
    expect(messages.messages[1]!.content).toBe("msg 1");
    expect(
      parseContent(
        messages.messages[1]!.content,
        messages.messages[1]!.has_tool_use,
        messages.messages[1]!.id,
        messages.messages[1]!.content_length,
      ),
    ).toEqual([{ type: "text", content: "msg 1" }]);

    const updatedTail = {
      ...makeMessage(1),
      content: "tail!!",
      content_length: 6,
    };
    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 3));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([updatedTail, makeMessage(2)]),
    );

    await messages.reload();

    expect(messages.messageCount).toBe(3);
    expect(messages.messages.map((m) => m.ordinal)).toEqual([0, 1, 2]);
    expect(messages.messages[1]!.content).toBe("tail!!");
    expect(
      parseContent(
        messages.messages[1]!.content,
        messages.messages[1]!.has_tool_use,
        messages.messages[1]!.id,
        messages.messages[1]!.content_length,
      ),
    ).toEqual([{ type: "text", content: "tail!!" }]);
    expect(vi.mocked(api.getMessages)).toHaveBeenLastCalledWith(
      "s1",
      expect.objectContaining({
        from: 0,
        limit: 1000,
        direction: "asc",
      }),
      expect.objectContaining({
        signal: expect.any(AbortSignal),
      }),
    );
  });

  it("should refresh earlier loaded messages when appending new messages", async () => {
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 2));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(0), makeMessage(1)]),
    );

    await messages.loadSession("s1");
    expect(messages.messages[0]!.content).toBe("msg 0");

    const updatedEarlier = {
      ...makeMessage(0),
      content: "msg 0 rewritten",
      content_length: "msg 0 rewritten".length,
    };
    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 3));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([updatedEarlier, makeMessage(1), makeMessage(2)]),
    );

    await messages.reload();

    expect(messages.messageCount).toBe(3);
    expect(messages.messages.map((m) => m.ordinal)).toEqual([0, 1, 2]);
    expect(messages.messages[0]!.content).toBe("msg 0 rewritten");
    expect(vi.mocked(api.getMessages)).toHaveBeenLastCalledWith(
      "s1",
      expect.objectContaining({
        from: 0,
        limit: 1000,
        direction: "asc",
      }),
      expect.objectContaining({
        signal: expect.any(AbortSignal),
      }),
    );
  });

  it("should not update messageCount prematurely if incremental fetch fails and triggers full reload", async () => {
    // 1. Initial State: Session 's1' with 2 messages
    vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 2));
    vi.mocked(api.getMessages).mockResolvedValueOnce(
      makeMessagesResponse([makeMessage(0), makeMessage(1)]),
    );

    await messages.loadSession("s1");
    expect(messages.messageCount).toBe(2);

    vi.mocked(api.getSession).mockResolvedValueOnce(makeSession("s1", 4));

    vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse([makeMessage(2)]));

    // Full reload — delayed via deferred
    const { promise: fullReload, resolve: resolveFullReload } = createDeferred<MessagesResponse>();
    vi.mocked(api.getMessages).mockReturnValueOnce(
      fullReload as ReturnType<typeof api.getMessages>,
    );

    const reloadPromise = messages.reload();

    // Wait for the full reload call to be initiated
    await vi.waitFor(() => {
      expect(vi.mocked(api.getMessages)).toHaveBeenCalledTimes(3);
    });

    // messageCount should still be 2 until full reload
    // completes
    expect(messages.messageCount).toBe(2);

    resolveFullReload(
      makeMessagesResponse([makeMessage(0), makeMessage(1), makeMessage(2), makeMessage(3)]),
    );

    await reloadPromise;

    expect(messages.messageCount).toBe(4);
  });

  describe("transcript revision", () => {
    function page(ordinals: number[], revision: string, content = "msg"): MessagesResponse {
      return {
        messages: ordinals.map((ordinal) => ({
          ...makeMessage(ordinal),
          content: `${content} ${ordinal}`,
        })),
        count: ordinals.length,
        transcript_revision: revision,
      };
    }
    const range = (from: number, to: number) =>
      Array.from({ length: to - from }, (_, i) => from + i);

    function transcript(count: number, prefix = "") {
      const rows = range(0, count).map(makeMessage);
      const server = {
        revision: 9,
        rows,
        growing: false,
        read(
          {
            from,
            limit,
            direction,
            expected_revision,
          }: {
            from?: number;
            limit: number;
            direction: string;
            expected_revision?: string;
          },
          known: string[] = [],
        ) {
          if (server.growing) {
            rows.push(makeMessage(rows.length));
            server.revision++;
          }
          const revision = prefix + server.revision;
          if (expected_revision && expected_revision !== revision) throw new ApiError(409, "moved");
          const selected =
            direction === "desc"
              ? rows.filter((row) => from === undefined || row.ordinal <= from).reverse()
              : rows.filter((row) => row.ordinal >= (from ?? 0));
          const response: MessagesResponse = {
            messages: [],
            count: 0,
            transcript_revision: revision,
            digests: [],
            unchanged: [],
          };
          const held = new Set(known);
          for (const row of selected.slice(0, limit)) {
            const digest = row.id + ":" + row.content;
            if (held.has(digest)) response.unchanged!.push(row.ordinal);
            else {
              response.messages.push({ ...row });
              response.digests!.push(digest);
            }
          }
          response.count = response.messages.length;
          return response;
        },
      };
      api.getSession.mockImplementation(async () => makeSession("s1", rows.length));
      api.getMessages.mockImplementation(async (_, query) => server.read(query));
      api.changes.mockImplementation(async (_, body, query) => server.read(query, body.known));
      return server;
    }

    it.each(["scroll", "find"])(
      "keeps paging by %s while every page races an append",
      async (reader) => {
        const server = transcript(5000);
        await messages.loadSession("s1");
        server.growing = true;
        if (reader === "find") await messages.ensureHistoryLoaded();
        else for (let i = 0; i < 3 && messages.hasOlder; i++) await messages.loadOlder();
        server.growing = false;
        const first = reader === "find" ? 0 : 1003;
        expect(messages.messages.map((m) => m.ordinal)).toEqual(
          range(first, first + messages.messages.length),
        );
        expect(messages.messages.length).toBeGreaterThanOrEqual(5000 - first);
        expect(messages.historyComplete).toBe(reader === "find");
        await vi.waitFor(() => expect(messages.messages).toHaveLength(server.rows.length - first));
      },
    );

    it("ends scrolling at a shared row above zero after an exact page", async () => {
      const server = transcript(3999);
      server.rows.shift();
      server.rows.splice(50, 1);
      await messages.loadSession("s1");
      for (let i = 0; i < 4; i++) await messages.loadOlder();
      expect(messages.messages.map((m) => m.ordinal)).toEqual(server.rows.map((m) => m.ordinal));
      expect(messages.hasOlder).toBe(false);
      expect(messages.historyComplete).toBe(true);
      expect(api.changes.mock.calls.at(-1)?.[2].from).toBe(1);
    });

    it("publishes the partial batch on failure and retries only the missing pages", async () => {
      const server = transcript(4500);
      await messages.loadSession("s1");
      let failed = false;
      api.changes.mockImplementation(async (_, body, query) => {
        if (query.from === 1502 && !failed) {
          failed = true;
          throw new Error("page three failed");
        }
        return server.read(query, body.known);
      });
      await messages.ensureHistoryLoaded();
      expect(messages.loadError).toBe("page three failed");
      expect(messages.messages[0]?.ordinal).toBe(1502);
      await messages.retryLoad();
      expect(api.changes.mock.calls.map((call) => call[2].from)).toEqual([
        3500, 2501, 1502, 1502, 503,
      ]);
      expect(messages.messages).toEqual(server.rows);
      expect(messages.historyComplete).toBe(true);
    });

    it("shows a live reply before rechecking edits in older pages added by find", async () => {
      const server = transcript(4001);
      await messages.loadSession("s1");
      const lastPage = createDeferred<void>();
      const refreshPage = createDeferred<void>();
      const recheck = createDeferred<void>();
      api.changes.mockImplementation(async (_, body, query) => {
        const page = server.read(query, body.known);
        if (query.direction === "desc" && query.from === 4) await lastPage.promise;
        if (query.direction === "asc" && query.from === 3001) await refreshPage.promise;
        if (query.direction === "asc" && query.from === 0) await recheck.promise;
        return page;
      });
      const find = messages.ensureHistoryLoaded();
      await vi.waitFor(() => expect(api.changes.mock.calls.at(-1)?.[2].from).toBe(4));
      server.rows[1]!.content = "corrected";
      server.rows.push(makeMessage(4001));
      server.revision++;
      const refresh = messages.reload();
      await vi.waitFor(() => expect(api.changes.mock.calls.at(-1)?.[2].direction).toBe("asc"));
      lastPage.resolve();
      await find;
      expect(messages.messages[1]!.content).toBe("msg 1");
      refreshPage.resolve();
      await vi.waitFor(() => expect(api.changes.mock.calls.at(-1)?.[2].from).toBe(0));
      expect(messages.messages.at(-1)!.ordinal).toBe(4001);
      expect(messages.activeSessionUnreadOrdinal).toBe(4001);
      expect(messages.messages[0]!.ordinal).toBe(0);
      recheck.resolve();
      await refresh;
      expect(messages.messages[1]!.content).toBe("corrected");
      expect(messages.historyComplete).toBe(true);
    });

    it.each([2002, 4])(
      "rechecks an edit when a live refresh lands during find's read from %i",
      async (from) => {
        const server = transcript(4001, "hash-");
        await messages.loadSession("s1");
        api.changes.mockImplementation(async (_, body, query) => {
          if (query.direction === "desc" && query.from === from) {
            server.rows[3000]!.content = "corrected";
            server.revision++;
            await messages.reload();
          }
          return server.read(query, body.known);
        });
        await messages.ensureHistoryLoaded();
        await vi.waitFor(() => expect(messages.messages[3000]?.content).toBe("corrected"));
        expect(api.getSession).toHaveBeenCalledTimes(3);
      },
    );

    it.each(["refresh first", "rewritten join"])(
      "keeps older rows across a concurrent refresh: %s",
      async (order) => {
        const server = transcript(5000);
        await messages.loadSession("s1");
        const waiting = createDeferred<MessagesResponse>();
        api.changes.mockReturnValueOnce(waiting.promise);
        const olderFirst = order !== "refresh first";
        const pending = olderFirst ? messages.reload() : messages.loadOlder();
        await vi.waitFor(() => expect(api.changes).toHaveBeenCalledOnce());
        const [, body, query] = api.changes.mock.calls[0]!;
        if (olderFirst) await messages.loadOlder();
        server.revision++;
        if (olderFirst) {
          server.rows[4000]!.content = "changed join";
          server.rows[3010]!.content = "changed prefix";
        }
        if (!olderFirst) await messages.reload();
        waiting.resolve(server.read(query, body.known));
        await pending;
        expect(messages.messages).toEqual(server.rows.slice(3001));
        expect(api.getSession).toHaveBeenCalledTimes(3);
      },
    );

    it("accepts a replacement row ID without refreshing after find", async () => {
      const server = transcript(5000);
      await messages.loadSession("s1");
      server.rows[4000]!.id++;
      await messages.ensureHistoryLoaded();
      expect(api.getSession).toHaveBeenCalledTimes(1);
      expect(messages.messages[4000]!.id).toBe(4001);
    });

    it("find picks up an edit to an earlier refresh page without remote live updates", async ({
      onTestFinished,
    }) => {
      setServerUrl("https://example.test");
      onTestFinished(() => setServerUrl(""));
      const server = transcript(5000);
      await messages.loadSession("s1", Promise.resolve(false));
      server.revision++;
      api.changes.mockImplementation(async (_, body, query) => {
        const page = server.read(query, body.known);
        if (query.direction === "asc" && query.from === 0 && server.revision === 10) {
          server.rows[10]!.content = "new match";
          server.revision++;
        }
        return page;
      });
      await messages.ensureHistoryLoaded();
      await vi.waitFor(() => expect(messages.messages[10]!.content).toBe("new match"));
      expect(messages.historyComplete).toBe(true);
      expect(messages.loadedRevision).toBe("11");
    });

    it("finishes one multi-page refresh during continuous appends", async () => {
      const server = transcript(5000);
      await messages.loadSession("s1");
      await messages.ensureHistoryLoaded();
      server.growing = true;
      await messages.reload();
      expect(messages.messages).toEqual(server.rows);
      expect(api.getSession).toHaveBeenCalledTimes(2);
      expect(messages.loadedRevision).toBe("10");
    });

    it("finishes find when all older pages arrive while the refresh is still pending", async () => {
      const server = transcript(5000, "hash-");
      await messages.loadSession("s1");
      server.revision++;
      const resume = createDeferred<void>();
      api.changes.mockImplementation(async (_, body, query) => {
        if (query.direction === "asc" && query.from === 0 && server.revision === 10) {
          await resume.promise;
          server.rows[10]!.content = "new match";
          server.revision++;
        }
        return server.read(query, body.known);
      });
      const find = messages.ensureHistoryLoaded();
      await vi.waitFor(() => expect(messages.messages).toHaveLength(5000));
      expect(messages.historyComplete).toBe(true);
      expect(messages.loadingOlder).toBe(false);
      await find;
      resume.resolve();
      await vi.waitFor(() => expect(messages.messages[10]!.content).toBe("new match"));
      expect(messages.loadedRevision).toBe("hash-11");
      expect(api.getSession).toHaveBeenCalledTimes(2);
    });

    it("clears a jump timeout when the target loads with older pages still unread", async () => {
      transcript(5000);
      await messages.loadSession("s1");
      api.changes.mockRejectedValueOnce(new Error("request timed out"));
      await messages.ensureOrdinalLoaded(3500);
      expect(messages.loadError).toBe("request timed out");

      await messages.ensureOrdinalLoaded(3500);
      expect(messages.messages.some((row) => row.ordinal === 3500)).toBe(true);
      expect(messages.hasOlder).toBe(true);
      expect(messages.loadError).toBeNull();
    });

    it("keeps a failed find through live updates and clears the error when Retry starts", async () => {
      const server = transcript(5000);
      await messages.loadSession("s1");
      server.revision++;
      api.changes
        .mockImplementationOnce(async (_, body, query) => server.read(query, body.known))
        .mockRejectedValueOnce(new Error("lost page"));
      await messages.ensureHistoryLoaded();
      await messages.reload();
      expect(messages.loadError).toBe("lost page");
      const retry = messages.retryLoad();
      expect(messages.loadError).toBeNull();
      await retry;
      expect(messages.loadError).toBeNull();
      expect(messages.messages).toEqual(server.rows);
    });

    it("records the revision of the pages it accepted and binds later pages to it", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 1500));
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page(range(0, 1000), "r1"))
        .mockResolvedValueOnce(page(range(1000, 1500), "r1"));

      await messages.loadSession("s1");

      expect(messages.messages).toHaveLength(1500);
      expect(messages.loadedRevision).toBe("r1");
      expect(vi.mocked(api.getMessages).mock.calls[0]![1]).not.toHaveProperty("expected_revision");
      expect(vi.mocked(api.getMessages).mock.calls[1]![1]).toMatchObject({
        from: 1000,
        expected_revision: "r1",
      });
    });

    it("starts over when a sync lands between pages, so every row shares one revision", async () => {
      vi.mocked(api.getSession).mockResolvedValue({
        ...makeSession("s1", 1500),
        transcript_revision: "r1",
      });
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page(range(0, 1000), "r1", "old"))
        .mockRejectedValueOnce(new ApiError(409, "transcript revision does not match"))
        .mockResolvedValueOnce(page(range(0, 1000), "r2", "new"))
        .mockResolvedValueOnce(page(range(1000, 1500), "r2", "new"));

      await messages.loadSession("s1");

      expect(messages.loadedRevision).toBe("r2");
      expect(messages.messages).toHaveLength(1500);
      expect(messages.messages.every((message) => message.content.startsWith("new"))).toBe(true);
      // Read progress names the revision on screen, not the one the metadata read saw.
      expect(messages.activeSessionToken).toBe("r2");
      expect(vi.mocked(api.getMessages).mock.calls[3]![1]).toMatchObject({
        from: 1000,
        expected_revision: "r2",
      });
    });

    it("drops parsed content from an attempt a sync interrupted", async () => {
      const first = page(range(0, 1000), "r1");
      first.messages[0] = { ...first.messages[0]!, content: "alpha1", content_length: 6 };
      const rewritten = page(range(0, 1000), "r2");
      rewritten.messages[0] = { ...rewritten.messages[0]!, content: "bravo2", content_length: 6 };
      const gate = createDeferred<MessagesResponse>();
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 1500));
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(first)
        .mockReturnValueOnce(gate.promise as ReturnType<typeof api.getMessages>)
        .mockImplementationOnce(async () => {
          // The old row is parsed again while the restarted page is in flight.
          parseContent(shown.content, shown.has_tool_use, shown.id, shown.content_length);
          return rewritten;
        })
        .mockResolvedValueOnce(page(range(1000, 1500), "r2"));

      let shown = first.messages[0]!;
      const load = messages.loadSession("s1");
      await vi.waitFor(() => expect(messages.messages).toHaveLength(1000));
      shown = messages.messages[0]!;
      expect(
        parseContent(shown.content, shown.has_tool_use, shown.id, shown.content_length),
      ).toEqual([{ type: "text", content: "alpha1" }]);
      gate.reject(new ApiError(409, "transcript revision does not match"));
      await load;

      const row = messages.messages[0]!;
      expect(messages.loadedRevision).toBe("r2");
      expect(parseContent(row.content, row.has_tool_use, row.id, row.content_length)).toEqual([
        { type: "text", content: "bravo2" },
      ]);
    });

    it("waits for an initial continuation page before reloading", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 1500));
      const second = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page(range(0, 1000), "r1", "old"))
        .mockReturnValueOnce(second.promise as ReturnType<typeof api.getMessages>);
      const load = messages.loadSession("s1");
      await vi.waitFor(() => expect(messages.messages).toHaveLength(1000));

      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page(range(0, 1000), "r2", "new"))
        .mockResolvedValueOnce(page(range(999, 1500), "r2", "new"));
      const reload = messages.reload();
      expect(api.getSession).toHaveBeenCalledTimes(1);
      second.resolve(page(range(1000, 1500), "r1", "old"));
      await load;
      await reload;
      expect(messages.loadedRevision).toBe("r2");
      expect(messages.messages.every((message) => message.content.startsWith("new"))).toBe(true);
    });

    it("waits for an initial metadata read before reloading", async () => {
      const metadata = createDeferred<Session>();
      vi.mocked(api.getSession).mockReturnValueOnce(metadata.promise);
      const load = messages.loadSession("s1");

      vi.mocked(api.getSession).mockResolvedValue({
        ...makeSession("s1", 3),
        transcript_revision: "r2",
      });
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page([2, 1, 0], "r1", "old"))
        .mockResolvedValueOnce(page([0, 1, 2], "r2", "new"));
      const reload = messages.reload();
      expect(api.getSession).toHaveBeenCalledTimes(1);
      metadata.resolve({ ...makeSession("s1", 5_000), transcript_revision: "r1" });
      await load;
      await reload;
      expect(messages.loadedRevision).toBe("r2");
      expect(messages.activeSessionToken).toBe("r2");
      expect(messages.messages.every((message) => message.content.startsWith("new"))).toBe(true);
    });

    it("serializes overlapping jumps into older history without duplicating rows", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 5_000));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page(range(4000, 5000).reverse(), "r1"));
      await messages.loadSession("s1");

      vi.mocked(api.getMessages).mockImplementation(async (_id, params) => {
        const from = params.from as number;
        return page(range(Math.max(0, from - 999), from + 1).reverse(), "r1");
      });
      await Promise.all([
        messages.ensureOrdinalLoaded(3500),
        messages.ensureOrdinalLoaded(2500),
        messages.ensureOrdinalLoaded(1500),
      ]);

      const ordinals = messages.messages.map((message) => message.ordinal);
      expect(new Set(ordinals).size).toBe(ordinals.length);
      expect(ordinals[0]).toBeLessThanOrEqual(1500);
    });

    it.each(["new", "current"])(
      "preserves the %s read baseline when readiness reloads during progressive initialization",
      async (marker) => {
        if (marker === "current") readProgress.baseline("s1", "r1", 3_999);
        vi.mocked(api.getSession)
          .mockResolvedValueOnce({ ...makeSession("s1", 4_000), transcript_revision: "r1" })
          .mockResolvedValue({ ...makeSession("s1", 4_000), transcript_revision: "r2" });
        const first = createDeferred<MessagesResponse>();
        vi.mocked(api.getMessages).mockReturnValueOnce(
          first.promise as ReturnType<typeof api.getMessages>,
        );
        const load = messages.loadSession("s1");
        await vi.waitFor(() => expect(api.getMessages).toHaveBeenCalledTimes(1));

        vi.mocked(api.getMessages)
          .mockResolvedValueOnce(page(range(3000, 4000), "r2", "new"))
          .mockResolvedValueOnce(page([3999], "r2", "new"));
        const reload = messages.reload();
        expect(api.getSession).toHaveBeenCalledTimes(1);
        first.resolve(page(range(3000, 4000).reverse(), "r1", "old"));
        await load;
        expect(messages.activeSessionToken).toBe("r1");
        await reload;
        expect(messages.loadedRevision).toBe("r2");
        expect(messages.hasOlder).toBe(true);
        expect(messages.historyComplete).toBe(false);
        expect(messages.messages.every((message) => message.content.startsWith("new"))).toBe(true);
        expect(messages.activeSessionToken).toBe("r1");

        vi.mocked(api.getMessages)
          .mockResolvedValueOnce(page(range(2001, 3001).reverse(), "r2", "new"))
          .mockResolvedValueOnce(page(range(1002, 2002).reverse(), "r2", "new"))
          .mockResolvedValueOnce(page(range(3, 1003).reverse(), "r2", "new"))
          .mockResolvedValueOnce(page([3, 2, 1, 0], "r2", "new"));
        await messages.ensureOrdinalLoaded(0);
        expect(messages.activeSessionToken).toBe("r2");
        expect(messages.activeSessionUnreadOrdinal).toBe(0);
      },
    );

    it("keeps a complete sparse history across an append and a second refresh", async () => {
      const rows = range(1, 3004).filter((ordinal) => ordinal !== 3000);
      let revision = "r1";
      vi.mocked(api.getSession).mockImplementation(async () => makeSession("s1", rows.length));
      const reads = vi.mocked(api.getMessages);
      reads.mockImplementation(async (_id, { from, limit, direction }) => {
        const ordinals =
          direction === "desc"
            ? rows.filter((n) => from === undefined || n <= from).reverse()
            : rows.filter((n) => n >= (from ?? 0));
        return page(ordinals.slice(0, limit), revision);
      });
      await messages.loadSession("s1");
      await messages.ensureOrdinalLoaded(1);
      await messages.loadOlder();
      expect(messages.messages).toHaveLength(3002);
      expect(messages.hasOlder).toBe(false);

      reads.mockClear();
      rows.unshift(0);
      rows.push(3004);
      revision = "r2";
      for (let i = 0; i < 2; i++) {
        await messages.reload();
        expect(messages.messages.map((m) => m.ordinal)).toEqual(rows);
        expect(messages.messageCount).toBe(3005);
        expect(messages.historyComplete).toBe(true);
        expect(messages.hasOlder).toBe(false);
      }
      for (const [, params] of reads.mock.calls) expect(params.direction).toBe("asc");
    });

    it("replaces the window rather than merging rows from a new revision", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 3));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page([0, 1, 2], "r1", "old"));
      await messages.loadSession("s1");

      // A resync rewrote the transcript in place; the new revision has no row 2.
      vi.mocked(api.getMessages).mockResolvedValueOnce(page([0, 1], "r2", "new"));
      await messages.reload();

      expect(api.getMessages).toHaveBeenCalledTimes(2);
      expect(messages.loadedRevision).toBe("r2");
      expect(messages.messages.map((message) => message.content)).toEqual(["new 0", "new 1"]);
    });

    it("keeps the loaded revision while a refresh is delayed and after it fails", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 3));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page([0, 1, 2], "r1", "old"));
      await messages.loadSession("s1");
      vi.spyOn(console, "warn").mockImplementation(() => {});

      const delayed = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages).mockReturnValueOnce(
        delayed.promise as ReturnType<typeof api.getMessages>,
      );
      const reload = messages.reload();
      await Promise.resolve();
      expect(messages.loadedRevision).toBe("r1");

      delayed.reject(new Error("offline"));
      await reload;
      expect(messages.loadedRevision).toBe("r1");
      expect(messages.messages.map((message) => message.content)).toEqual([
        "old 0",
        "old 1",
        "old 2",
      ]);
    });

    it("reloads a rewritten boundary before retrying a scroll", async () => {
      const server = transcript(5000);
      await messages.loadSession("s1");
      server.revision++;
      server.rows[4000]!.content = "rewritten";
      await messages.loadOlder();
      expect(messages.messages).toEqual(server.rows.slice(3001));
      expect(messages.loadedRevision).toBe("10");
      expect(api.getSession).toHaveBeenCalledTimes(2);
    });

    it("gives a later reload request its own passes after a busy burst used them up", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 1500));
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page(range(0, 1000), "r1"))
        .mockResolvedValueOnce(page(range(1000, 1500), "r1"));
      await messages.loadSession("s1");
      vi.spyOn(console, "warn").mockImplementation(() => {});
      const sessionReads = api.getSession.mock.calls.length;
      for (let revision = 2; revision <= 8; revision += 2) {
        api.getMessages
          .mockResolvedValueOnce(page(range(0, 1000), `r${revision}`))
          .mockResolvedValueOnce(page(range(999, 1500), `r${revision + 1}`, "edited"));
      }
      await messages.reload();
      expect(api.getSession.mock.calls.length - sessionReads).toBe(3);
      expect(messages.loadedRevision).toBe("r1");
      expect(messages.messages).toHaveLength(1500);

      // One more interrupted pass precedes a clean one.
      api.getMessages
        .mockResolvedValueOnce(page(range(0, 1000), "r10"))
        .mockResolvedValueOnce(page(range(999, 1500), "r10"));
      await messages.reload();
      expect(messages.loadedRevision).toBe("r10");
      expect(messages.messages).toHaveLength(1500);
    });

    it("reloads an empty session without another message read", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 0));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page([], "r1"));
      await messages.loadSession("s1");
      const messageReads = vi.mocked(api.getMessages).mock.calls.length;

      const reload = messages.reload();
      await Promise.resolve();
      expect(messages.loading).toBe(false);
      await reload;

      expect(vi.mocked(api.getMessages).mock.calls.length).toBe(messageReads);
      expect(messages.messages).toEqual([]);
      expect(messages.loading).toBe(false);
    });

    it("clears rows when an unchanged count hides a transcript emptied under the window", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 3));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page([0, 1, 2], "r1"));
      await messages.loadSession("s1");

      // The session read still reports three rows, but the transcript empties before the page read.
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page([], "r2"))
        .mockResolvedValueOnce(page([], "r2"));
      await messages.reload();

      expect(messages.messages).toEqual([]);
      expect(messages.loadedRevision).toBe("r2");

      // The rows come back while the count still matches the stale one.
      vi.mocked(api.getMessages).mockResolvedValueOnce(page([0, 1, 2], "r3"));
      await messages.reload();
      expect(messages.messages).toHaveLength(3);
      expect(messages.loadedRevision).toBe("r3");
    });

    it("recovers the latest page after a failed refill", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 5_000));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page(range(4000, 5000).reverse(), "r1"));
      await messages.loadSession("s1");

      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 4_001));
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page([4000], "r2"))
        .mockRejectedValueOnce(new Error("refill failed"))
        .mockResolvedValueOnce(page([4000], "r2"))
        .mockResolvedValueOnce(page(range(3001, 4001).reverse(), "r2"));
      await messages.reload();
      await messages.reload();

      expect(messages.messages).toHaveLength(1000);
      expect(messages.messages[0]!.ordinal).toBe(3001);
    });

    it("refills the latest page when a rewrite leaves one visible row", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 5_000));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page(range(4000, 5000).reverse(), "r1"));
      await messages.loadSession("s1");

      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 4_001));
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(page([4000], "r2"))
        .mockResolvedValueOnce(page(range(3001, 4001).reverse(), "r2"));
      await messages.reload();

      expect(messages.messages).toHaveLength(1000);
      expect(messages.messages[0]!.ordinal).toBe(3001);
      expect(messages.messages.at(-1)!.ordinal).toBe(4000);
    });

    it("clears rows when a full reload finds the session emptied", async () => {
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 3));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page([0, 1, 2], "r1"));
      await messages.loadSession("s1");

      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", 0));
      vi.mocked(api.getMessages).mockResolvedValueOnce(page([], "r2"));
      await messages.reload();

      expect(messages.messages).toEqual([]);
      expect(messages.loadedRevision).toBe("r2");
    });
  });

  describe("loadOlder abort handling", () => {
    async function setupProgressiveSession() {
      // Progressive loading triggers when count > 20_000.
      // The first desc page returns ordinals 900..999 (reversed
      // to 900..999 ascending). hasOlder is true because
      // oldest ordinal (900) > 0.
      const count = 25_000;
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s1", count));
      const descPage = Array.from({ length: 100 }, (_, i) => makeMessage(999 - i));
      vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse(descPage));

      await messages.loadSession("s1");
      expect(messages.hasOlder).toBe(true);
      expect(messages.messages[0]!.ordinal).toBe(900);
    }

    it("should not surface abort error as unhandled rejection from loadOlder", async () => {
      await setupProgressiveSession();

      // Make getMessages hang until aborted
      const { promise: hang, reject: rejectHang } = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages).mockReturnValue(hang as ReturnType<typeof api.getMessages>);

      const olderPromise = messages.loadOlder();
      expect(messages.loadingOlder).toBe(true);

      // Simulate session switch which aborts in-flight requests
      rejectHang(generatedCancelError());
      messages.clear();

      // Should resolve without throwing
      await expect(olderPromise).resolves.toBeUndefined();
    });

    it("should serialize concurrent loadOlder and ensureOrdinalLoaded", async () => {
      await setupProgressiveSession();

      // First loadOlder call — hangs
      const { promise: firstHang, resolve: resolveFirst } = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages).mockReturnValueOnce(
        firstHang as ReturnType<typeof api.getMessages>,
      );

      const p1 = messages.loadOlder();

      // ensureOrdinalLoaded should wait for the in-flight
      // loadOlder before starting its own fetch. After
      // loadOlder resolves (800-899), ensureOrdinal needs
      // data further back (700-799).
      const ensureChunk = Array.from({ length: 101 }, (_, i) => makeMessage(800 - i));
      vi.mocked(api.getMessages)
        .mockResolvedValueOnce(makeMessagesResponse(ensureChunk))
        .mockResolvedValueOnce(makeMessagesResponse([makeMessage(700)]));

      const p2 = messages.ensureOrdinalLoaded(0);

      // p1 still pending — getMessages should only have been
      // called once so far (the loadOlder call)
      expect(vi.mocked(api.getMessages)).toHaveBeenCalledTimes(2); // 1 from loadSession + 1 from loadOlder

      // Resolve the first loadOlder
      const loadOlderChunk = Array.from({ length: 101 }, (_, i) => makeMessage(900 - i));
      resolveFirst(makeMessagesResponse(loadOlderChunk));

      await p1;
      await p2;

      // Both completed without errors; loadingOlder is reset
      expect(messages.loadingOlder).toBe(false);

      // Ordinals should be strictly ascending with no duplicates
      const ordinals = messages.messages.map((m) => m.ordinal);
      for (let i = 1; i < ordinals.length; i++) {
        expect(ordinals[i]).toBeGreaterThan(ordinals[i - 1]!);
      }
      expect(new Set(ordinals).size).toBe(ordinals.length);
    });

    it("should not allow overlapping loadOlder calls", async () => {
      await setupProgressiveSession();
      const callsBefore = vi.mocked(api.getMessages).mock.calls.length;

      const { promise: hang, resolve: resolveHang } = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages).mockReturnValueOnce(hang as ReturnType<typeof api.getMessages>);

      const p1 = messages.loadOlder();
      // Second call while first is in-flight should not start
      // another fetch
      const p2 = messages.loadOlder();

      // Only one additional getMessages call was made
      expect(vi.mocked(api.getMessages).mock.calls.length - callsBefore).toBe(1);

      const olderChunk = Array.from({ length: 101 }, (_, i) => makeMessage(900 - i));
      resolveHang(makeMessagesResponse(olderChunk));
      await Promise.all([p1, p2]);

      expect(messages.loadingOlder).toBe(false);

      // Ordinals should be strictly ascending with no duplicates
      const ordinals = messages.messages.map((m) => m.ordinal);
      for (let i = 1; i < ordinals.length; i++) {
        expect(ordinals[i]).toBeGreaterThan(ordinals[i - 1]!);
      }
      expect(new Set(ordinals).size).toBe(ordinals.length);
    });

    it("should not let stale loadOlder promise clear a newer session loadOlderPromise", async () => {
      await setupProgressiveSession();

      // Start loadOlder for session A — hangs
      const { promise: s1Hang, resolve: resolveS1 } = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages).mockReturnValueOnce(s1Hang as ReturnType<typeof api.getMessages>);

      const p1 = messages.loadOlder();

      // Switch to session B (progressive)
      const s2Count = 25_000;
      vi.mocked(api.getSession).mockResolvedValue(makeSession("s2", s2Count));
      const s2DescPage = Array.from({ length: 100 }, (_, i) => makeMessage(999 - i));
      vi.mocked(api.getMessages).mockResolvedValueOnce(makeMessagesResponse(s2DescPage));
      await messages.loadSession("s2");
      expect(messages.hasOlder).toBe(true);

      // Start loadOlder for session B — hangs
      const { promise: s2Hang, resolve: resolveS2 } = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages).mockReturnValueOnce(s2Hang as ReturnType<typeof api.getMessages>);

      const p2 = messages.loadOlder();

      // Resolve the stale session A promise — this must NOT
      // clear loadOlderPromise, which now belongs to session B
      const s1Chunk = Array.from({ length: 101 }, (_, i) => makeMessage(900 - i));
      resolveS1(makeMessagesResponse(s1Chunk));
      await p1;

      // Session B's loadOlder should still be recognized as
      // in-flight: a third loadOlder call should return the
      // existing promise, not start a new one
      const callsBefore = vi.mocked(api.getMessages).mock.calls.length;
      const p3 = messages.loadOlder();
      expect(vi.mocked(api.getMessages).mock.calls.length).toBe(callsBefore);

      // Resolve session B's loadOlder
      const s2Chunk = Array.from({ length: 101 }, (_, i) => makeMessage(900 - i));
      resolveS2(makeMessagesResponse(s2Chunk));
      await Promise.all([p2, p3]);

      expect(messages.loadingOlder).toBe(false);

      // Ordinals should be strictly ascending with no duplicates
      const ordinals = messages.messages.map((m) => m.ordinal);
      for (let i = 1; i < ordinals.length; i++) {
        expect(ordinals[i]).toBeGreaterThan(ordinals[i - 1]!);
      }
      expect(new Set(ordinals).size).toBe(ordinals.length);
    });

    it("should not surface abort error from ensureOrdinalLoaded on session switch", async () => {
      await setupProgressiveSession();

      const { promise: hang, reject: rejectHang } = createDeferred<MessagesResponse>();
      vi.mocked(api.getMessages).mockReturnValue(hang as ReturnType<typeof api.getMessages>);

      const p = messages.ensureOrdinalLoaded(0);

      rejectHang(generatedCancelError());
      messages.clear();

      await expect(p).resolves.toBeUndefined();
    });
  });
});
