// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { flushSync } from "svelte";
import type { Session } from "../../api/types.js";
import { SessionsService } from "../../api/generated/index";
import { ApiError } from "../../api/runtime.js";
import { sessions } from "../../stores/sessions.svelte.js";
import { testMoney } from "../../test/money.js";
import { SessionUsage } from "./sessionUsage.svelte.js";

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...orig,
    SessionsService: {
      getApiV1SessionsById: vi.fn(),
      getApiV1SessionsByIdUsage: vi.fn(),
      patchApiV1SessionsByIdRename: vi.fn(),
    },
  };
});

const sessionsService = SessionsService as unknown as {
  getApiV1SessionsById: ReturnType<typeof vi.fn>;
  getApiV1SessionsByIdUsage: ReturnType<typeof vi.fn>;
  patchApiV1SessionsByIdRename: ReturnType<typeof vi.fn>;
};

function makeSession(id: string): Session {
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
    project: "proj-a",
    machine: "mac",
    agent: "claude",
    first_message: "hello",
    started_at: "2026-02-20T12:30:00Z",
    ended_at: "2026-02-20T12:31:00Z",
    message_count: 2,
    user_message_count: 1,
    total_output_tokens: 0,
    peak_context_tokens: 0,
    is_automated: false,
  } as Session;
}

function usageSignal(call: number): AbortSignal {
  const options: unknown = sessionsService.getApiV1SessionsByIdUsage.mock.calls[call]![2];
  return (options as { signal: AbortSignal }).signal;
}

describe("SessionUsage", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    sessionsService.getApiV1SessionsById.mockReset();
    sessionsService.getApiV1SessionsByIdUsage.mockReset();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  async function flushAsync(ms = 0): Promise<void> {
    await vi.advanceTimersByTimeAsync(ms);
    flushSync();
  }

  it("retries 503 data_preparing after Retry-After and populates cost", async () => {
    sessionsService.getApiV1SessionsByIdUsage
      .mockRejectedValueOnce(
        new ApiError(503, "Usage data is still being prepared.", "data_preparing", 7000),
      )
      .mockResolvedValueOnce({
        has_cost: true,
        cost: testMoney(1.25),
        breakdown_count: 3,
      });

    let usage!: SessionUsage;
    const session = makeSession("sess-1");
    const stop = $effect.root(() => {
      usage = new SessionUsage(() => session);
    });
    try {
      await flushAsync(0);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(1);
      expect(usage.loaded).toBe(false);
      expect(usage.cost).toBeNull();

      await flushAsync(6999);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(1);

      await flushAsync(1);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(2);
      expect(usage.loaded).toBe(true);
      expect(usage.cost).toEqual(testMoney(1.25));
      expect(usage.breakdownCount).toBe(3);
    } finally {
      stop();
    }
  });

  it("cancels a pending 503 retry when switching sessions or destroying", async () => {
    let sess2Attempts = 0;
    sessionsService.getApiV1SessionsByIdUsage.mockImplementation(({ id }: { id: string }) => {
      if (id === "sess-1") {
        return Promise.reject(
          new ApiError(503, "Usage data is still being prepared.", "data_preparing", 3000),
        );
      }
      sess2Attempts += 1;
      if (sess2Attempts === 1) {
        return Promise.reject(
          new ApiError(503, "Usage data is still being prepared.", "data_preparing", 10_000),
        );
      }
      return Promise.resolve({
        has_cost: true,
        cost: testMoney(0.5),
        breakdown_count: 1,
      });
    });

    let active = $state<Session | undefined>(makeSession("sess-1"));
    let usage!: SessionUsage;
    const stop = $effect.root(() => {
      usage = new SessionUsage(() => active);
    });
    try {
      await flushAsync(0);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(1);

      // Switching away cancels sess-1's 3s retry timer; sess-2 schedules its own 10s retry.
      active = makeSession("sess-2");
      flushSync();
      await flushAsync(0);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(2);

      // Advancing past sess-1's 3s deadline must not trigger an early retry for sess-2.
      await flushAsync(5000);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(2);

      // sess-2's own 10s retry fires on schedule and populates cost.
      await flushAsync(5000);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(3);
      expect(usage.cost).toEqual(testMoney(0.5));

      // Switching back to sess-1 schedules a 3s retry, and destroying clears the pending timer.
      active = makeSession("sess-1");
      flushSync();
      await flushAsync(0);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(4);
      expect(vi.getTimerCount()).toBe(1);
    } finally {
      stop();
    }

    expect(vi.getTimerCount()).toBe(0);
  });

  it("finishes the pending read across new messages, then reads once more", async () => {
    const first = Promise.withResolvers<unknown>();
    sessionsService.getApiV1SessionsByIdUsage
      .mockReturnValueOnce(first.promise)
      .mockResolvedValue({ has_cost: true, cost: testMoney(2) });

    let active = $state<Session | undefined>(makeSession("sess-1"));
    let usage!: SessionUsage;
    const stop = $effect.root(() => {
      usage = new SessionUsage(() => active);
    });
    try {
      await flushAsync(0);
      for (const message_count of [3, 4]) {
        active = { ...makeSession("sess-1"), message_count };
        await flushAsync(0);
      }
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(1);
      expect(usageSignal(0).aborted).toBe(false);

      const shown: unknown[] = [];
      const stopWatching = $effect.root(() => {
        $effect(() => {
          shown.push(usage.cost);
        });
      });
      first.resolve({ has_cost: true, cost: testMoney(1) });
      await flushAsync(0);
      stopWatching();
      expect(shown).toContainEqual(testMoney(1));
      expect(usage.cost).toEqual(testMoney(2));
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(2);
    } finally {
      stop();
    }
  });

  it("aborts the pending read on a session switch and ignores its answer", async () => {
    const first = Promise.withResolvers<unknown>();
    sessionsService.getApiV1SessionsByIdUsage
      .mockReturnValueOnce(first.promise)
      .mockResolvedValue({ has_cost: true, cost: testMoney(2) });

    let active = $state<Session | undefined>(makeSession("sess-1"));
    let usage!: SessionUsage;
    const stop = $effect.root(() => {
      usage = new SessionUsage(() => active);
    });
    try {
      await flushAsync(0);
      active = makeSession("sess-2");
      await flushAsync(0);
      expect(usageSignal(0).aborted).toBe(true);

      first.resolve({ has_cost: true, cost: testMoney(1) });
      await flushAsync(0);
      expect(usage.cost).toEqual(testMoney(2));
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(2);
    } finally {
      stop();
    }
  });

  it("reads once more after a failed read when a message arrived meanwhile", async () => {
    const first = Promise.withResolvers<unknown>();
    sessionsService.getApiV1SessionsByIdUsage
      .mockReturnValueOnce(first.promise)
      .mockResolvedValue({ has_cost: true, cost: testMoney(2) });

    let active = $state<Session | undefined>(makeSession("sess-1"));
    let usage!: SessionUsage;
    const stop = $effect.root(() => {
      usage = new SessionUsage(() => active);
    });
    try {
      await flushAsync(0);
      active = { ...makeSession("sess-1"), message_count: 3 };
      await flushAsync(0);
      first.reject(new Error("boom"));
      await flushAsync(0);
      expect(usage.cost).toEqual(testMoney(2));
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(2);
    } finally {
      stop();
    }
  });

  it("keeps the 503 retry delay across a rename and a new message", async () => {
    const first = Promise.withResolvers<unknown>();
    sessionsService.getApiV1SessionsByIdUsage
      .mockReturnValueOnce(first.promise)
      .mockResolvedValue({ has_cost: true, cost: testMoney(2) });
    sessionsService.patchApiV1SessionsByIdRename.mockResolvedValue({ display_name: "New name" });
    sessions.sessions = [makeSession("sess-1")];
    sessions.activeSessionId = "sess-1";

    const stop = $effect.root(() => {
      new SessionUsage(() => sessions.activeSession);
    });
    try {
      await flushAsync(0);
      await sessions.renameSession("sess-1", "New name");
      await flushAsync(0);
      first.reject(
        new ApiError(503, "Usage data is still being prepared.", "data_preparing", 7000),
      );
      await flushAsync(0);
      sessions.sessions = [{ ...sessions.sessions[0]!, message_count: 3 }];
      await flushAsync(6999);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(1);

      await flushAsync(1);
      expect(sessionsService.getApiV1SessionsByIdUsage).toHaveBeenCalledTimes(2);
    } finally {
      stop();
      sessions.sessions = [];
      sessions.activeSessionId = null;
    }
  });
});
