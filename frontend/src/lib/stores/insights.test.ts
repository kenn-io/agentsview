import { InsightsService } from "../api/generated/index";
import { describe, it, expect, vi, beforeEach } from "vite-plus/test";
import { insights } from "./insights.svelte.js";
import type { Session } from "../api/types.js";
import type { DbInsight as Insight } from "../api/generated/index.js";

const api = vi.hoisted(() => {
  class MockApiError extends Error {
    constructor(
      public readonly status: number,
      message: string,
    ) {
      super(message);
      this.name = "ApiError";
    }
  }
  return {
    listInsights: vi.fn(),
    deleteInsight: vi.fn(),
    generateInsight: vi.fn(),
    ApiError: MockApiError,
  };
});

const ApiError = api.ApiError;

vi.mock("../api/client.js", () => ({
  generateInsight: api.generateInsight,
}));

vi.mock("../api/runtime.js", () => ({
  ApiError: api.ApiError,

  isAbortError: vi.fn(() => false),
}));

vi.mock("../api/generated/index", () => ({
  ApiError: api.ApiError,
  InsightsService: {
    getApiV1Insights: vi.fn(() => api.listInsights()),
    deleteApiV1InsightsById: vi.fn(({ id }) => api.deleteInsight(id)),
  },
}));

function makeInsight(overrides: Partial<Insight> = {}): Insight {
  return {
    id: 1,
    type: "daily_activity",
    date_from: "2025-01-15",
    date_to: "2025-01-15",
    project: null,
    agent: "claude",
    model: "claude-sonnet-4-20250514",
    prompt: null,
    content: "# Summary\nThings happened.",
    created_at: "2025-01-15T12:00:00.000Z",
    ...overrides,
  };
}

function makeSession(overrides: Partial<Session> = {}): Session {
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
    id: "run:session-1",
    project: "proj-a",
    machine: "local",
    agent: "claude",
    first_message: "hello",
    started_at: "2026-07-05T14:30:00Z",
    ended_at: "2026-07-05T14:45:00Z",
    message_count: 2,
    user_message_count: 1,
    total_output_tokens: 0,
    peak_context_tokens: 0,
    is_automated: false,
    created_at: "2026-07-05T14:30:00Z",
    ...overrides,
  };
}

beforeEach(() => {
  vi.clearAllMocks();
  insights.items = [];
  insights.selectedId = null;
  insights.selectedTaskId = null;
  insights.loading = false;
  insights.error = null;
  insights.tasks = [];
  insights.setDateFrom("2025-01-15");
  insights.setDateTo("2025-01-15");
  insights.setType("daily_activity");
  insights.setCannedKind("prompt_maturity_review");
  insights.setProject("");
  insights.setAgent("claude");
  insights.agentChosen = false;
  insights.setSessionAgent("");
  insights.setAutomatedScope("human");
  insights.promptText = "";
});

describe("load", () => {
  it("aborts an obsolete list read without aborting generation", async () => {
    vi.mocked(api.listInsights)
      .mockImplementationOnce(() => new Promise(() => {}))
      .mockResolvedValueOnce({ insights: [] });

    void insights.load();
    await Promise.resolve();
    await insights.load();

    expect(vi.mocked(InsightsService.getApiV1Insights).mock.calls[0]?.[1]?.signal?.aborted).toBe(
      true,
    );
    expect(api.generateInsight).not.toHaveBeenCalled();
  });

  it("aborts the list read on page teardown", async () => {
    vi.mocked(api.listInsights).mockImplementationOnce(() => new Promise(() => {}));

    void insights.load();
    await Promise.resolve();
    insights.cancelInFlightReads();

    expect(vi.mocked(InsightsService.getApiV1Insights).mock.calls[0]?.[1]?.signal?.aborted).toBe(
      true,
    );
  });

  it("fetches insights and updates state", async () => {
    const s1 = makeInsight({ id: 1 });
    const s2 = makeInsight({ id: 2, project: "my-app" });
    vi.mocked(api.listInsights).mockResolvedValueOnce({
      insights: [s2, s1],
    });

    await insights.load();

    expect(api.listInsights).toHaveBeenCalledWith();
    expect(insights.items).toHaveLength(2);
    expect(insights.loading).toBe(false);
  });

  it("reports a failed list read, keeps saved reports, and clears the error on success", async () => {
    const saved = makeInsight({ id: 2 });
    insights.items = [saved];
    vi.mocked(api.listInsights).mockRejectedValueOnce(new Error("insights table missing"));
    await insights.load();

    expect(insights.items).toEqual([saved]);
    expect(insights.error).toBe("insights table missing");

    vi.mocked(api.listInsights).mockResolvedValueOnce({ insights: [makeInsight({ id: 3 })] });
    await insights.load();

    expect(insights.error).toBeNull();
    expect(insights.items).toHaveLength(1);
  });

  it("clears selectedId when insight no longer in list", async () => {
    insights.selectedId = 99;
    vi.mocked(api.listInsights).mockResolvedValueOnce({
      insights: [makeInsight({ id: 1 })],
    });

    await insights.load();

    expect(insights.selectedId).toBeNull();
  });

  it("preserves selectedId when insight is in list", async () => {
    insights.selectedId = 1;
    vi.mocked(api.listInsights).mockResolvedValueOnce({
      insights: [makeInsight({ id: 1 })],
    });

    await insights.load();

    expect(insights.selectedId).toBe(1);
  });
});

describe("date range mode switching", () => {
  it("generates with range dates when set", async () => {
    insights.setDateFrom("2025-01-13");
    insights.setDateTo("2025-01-17");
    insights.setType("daily_activity");

    const mockHandle = {
      abort: vi.fn(),
      done: Promise.resolve(makeInsight({ id: 1 })),
    };
    vi.mocked(api.generateInsight).mockReturnValueOnce(mockHandle);

    insights.generate();

    expect(api.generateInsight).toHaveBeenCalledWith(
      expect.objectContaining({
        date_from: "2025-01-13",
        date_to: "2025-01-17",
        type: "daily_activity",
      }),
      expect.any(Function),
      expect.any(Function),
    );
  });
});

describe("select", () => {
  it("sets selectedId and clears selectedTaskId", () => {
    insights.selectedTaskId = "some-task";
    insights.select(42);
    expect(insights.selectedId).toBe(42);
    expect(insights.selectedTaskId).toBeNull();
  });
});

describe("selectTask", () => {
  it("sets selectedTaskId and clears selectedId", () => {
    insights.selectedId = 42;
    insights.selectTask("task-123");
    expect(insights.selectedTaskId).toBe("task-123");
    expect(insights.selectedId).toBeNull();
  });
});

describe("selectedItem", () => {
  it("returns matching insight", () => {
    const s = makeInsight({ id: 5 });
    insights.items = [s];
    insights.selectedId = 5;
    expect(insights.selectedItem).toEqual(s);
  });

  it("returns undefined when no match", () => {
    insights.items = [makeInsight({ id: 1 })];
    insights.selectedId = 99;
    expect(insights.selectedItem).toBeUndefined();
  });
});

describe("generate (multi-task)", () => {
  it.each(["daily_activity", "llm_canned", "agent_analysis"] as const)(
    "leaves the %s agent to the server until the user chooses one",
    (type) => {
      api.generateInsight.mockReturnValue({ abort: vi.fn(), done: new Promise(() => {}) });
      insights.setType(type);
      if (type === "agent_analysis") {
        insights.generateForSession(makeSession());
      } else {
        insights.generate();
      }

      expect(api.generateInsight).toHaveBeenCalledOnce();
      expect(api.generateInsight.mock.lastCall?.[0].agent).toBeUndefined();

      insights.setAgent("gemini");
      insights.generate();
      expect(api.generateInsight.mock.lastCall?.[0].agent).toBe("gemini");
    },
  );

  it("starts independent report and session tasks without crypto.randomUUID", () => {
    // Non-localhost HTTP origins do not expose crypto.randomUUID.
    vi.stubGlobal("crypto", {});
    const abortReport = vi.fn();
    const abortSession = vi.fn();
    vi.mocked(api.generateInsight)
      .mockReturnValueOnce({ abort: abortReport, done: new Promise(() => {}) })
      .mockReturnValueOnce({ abort: abortSession, done: new Promise(() => {}) });

    try {
      insights.setType("llm_canned");
      insights.generate();
      insights.generateForSession(makeSession());

      expect(api.generateInsight).toHaveBeenNthCalledWith(
        1,
        expect.objectContaining({ type: "llm_canned", llm_opt_in: true }),
        expect.any(Function),
        expect.any(Function),
      );
      expect(api.generateInsight).toHaveBeenNthCalledWith(
        2,
        expect.objectContaining({ type: "agent_analysis", session_id: "run:session-1" }),
        expect.any(Function),
        expect.any(Function),
      );
      expect(insights.tasks).toHaveLength(2);
      insights.cancelTask(insights.tasks[0]!.clientId);
      expect(abortReport).toHaveBeenCalledOnce();
      expect(abortSession).not.toHaveBeenCalled();
      insights.cancelTask(insights.tasks[1]!.clientId);
      expect(abortSession).toHaveBeenCalledOnce();
    } finally {
      api.generateInsight.mockReset();
      vi.unstubAllGlobals();
    }
  });

  it("includes the browser timezone so summaries align with the dashboard", () => {
    const mockHandle = {
      abort: vi.fn(),
      done: Promise.resolve(makeInsight({ id: 1 })),
    };
    vi.mocked(api.generateInsight).mockReturnValueOnce(mockHandle);

    insights.generate();

    expect(api.generateInsight).toHaveBeenCalledWith(
      expect.objectContaining({
        timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
      }),
      expect.any(Function),
      expect.any(Function),
    );
  });

  it("adds task to tasks[] and prepends result on completion", async () => {
    const newInsight = makeInsight({ id: 10 });
    const mockHandle = {
      abort: vi.fn(),
      done: Promise.resolve(newInsight),
    };
    vi.mocked(api.generateInsight).mockReturnValueOnce(mockHandle);

    insights.generate();

    expect(insights.tasks).toHaveLength(1);
    expect(insights.tasks[0]!.status).toBe("generating");

    // Wait for the promise chain to settle
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(0);
    expect(insights.items[0]).toEqual(newInsight);
    expect(insights.selectedId).toBe(10);
  });

  it("moves cached result to top without duplicating the id", async () => {
    const existing = makeInsight({ id: 10, content: "old" });
    const cached = makeInsight({
      id: 10,
      content: "cached",
      cache_status: "hit",
    });
    insights.items = [makeInsight({ id: 1 }), existing, makeInsight({ id: 2 })];
    vi.mocked(api.generateInsight).mockReturnValueOnce({
      abort: vi.fn(),
      done: Promise.resolve(cached),
    });

    insights.generate();
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.items.map((s) => s.id)).toEqual([10, 1, 2]);
    expect(insights.items[0]).toEqual(cached);
    expect(insights.selectedId).toBe(10);
  });

  it("sends canned insight fields when generating recommendations", async () => {
    insights.setType("llm_canned");
    insights.setCannedKind("tool_reliability_review");
    insights.promptText = "Focus on retries";
    vi.mocked(api.generateInsight).mockReturnValueOnce({
      abort: vi.fn(),
      done: Promise.resolve(makeInsight({ id: 30 })),
    });

    insights.generate();

    expect(api.generateInsight).toHaveBeenCalledWith(
      expect.objectContaining({
        type: "llm_canned",
        kind: "tool_reliability_review",
        llm_opt_in: true,
        prompt: "Focus on retries",
        filters: { include_one_shot: true },
        automated_scope: "human",
      }),
      expect.any(Function),
      expect.any(Function),
    );
  });

  it("generates agent analysis for a single session", () => {
    vi.mocked(api.generateInsight).mockReturnValueOnce({
      abort: vi.fn(),
      done: Promise.resolve(makeInsight({ id: 32 })),
    });

    insights.generateForSession(makeSession());

    expect(api.generateInsight).toHaveBeenCalledWith(
      expect.objectContaining({
        type: "agent_analysis",
        date_from: "2026-07-05",
        date_to: "2026-07-05",
        project: "proj-a",
        session_id: "run:session-1",
      }),
      expect.any(Function),
      expect.any(Function),
    );
    expect(insights.selectedTaskId).toBe(insights.tasks[0]?.clientId);
  });

  it("generates and retries a tool-effectiveness report for a single session", async () => {
    vi.mocked(api.generateInsight)
      .mockReturnValueOnce({
        abort: vi.fn(),
        done: Promise.reject(new Error("report failed validation")),
      })
      .mockReturnValueOnce({ abort: vi.fn(), done: new Promise(() => {}) });

    insights.generateForSession(makeSession(), "tool_effectiveness");
    const expected = expect.objectContaining({
      type: "tool_effectiveness",
      date_from: "2026-07-05",
      date_to: "2026-07-05",
      session_id: "run:session-1",
    });
    expect(api.generateInsight).toHaveBeenLastCalledWith(
      expected,
      expect.any(Function),
      expect.any(Function),
    );

    const clientId = insights.tasks[0]!.clientId;
    await vi.waitFor(() => expect(insights.tasks[0]!.status).not.toBe("generating"));
    insights.retryTask(clientId);
    expect(api.generateInsight).toHaveBeenCalledTimes(2);
    expect(api.generateInsight).toHaveBeenLastCalledWith(
      expected,
      expect.any(Function),
      expect.any(Function),
    );
  });

  it("sends only visible session scope for canned recommendations", async () => {
    insights.setType("llm_canned");
    insights.setCannedKind("prompt_maturity_review");
    insights.setSessionAgent("codex");
    insights.setAutomatedScope("all");
    vi.mocked(api.generateInsight).mockReturnValueOnce({
      abort: vi.fn(),
      done: Promise.resolve(makeInsight({ id: 31 })),
    });

    insights.generate(false);

    expect(api.generateInsight).toHaveBeenCalledWith(
      expect.objectContaining({
        type: "llm_canned",
        timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
        automated_scope: "all",
        filters: {
          include_one_shot: false,
          agent: "codex",
        },
      }),
      expect.any(Function),
      expect.any(Function),
    );
  });

  it("supports multiple concurrent tasks", async () => {
    const s1 = makeInsight({ id: 10 });
    const s2 = makeInsight({ id: 11 });
    let resolve1!: (s: Insight) => void;
    let resolve2!: (s: Insight) => void;

    vi.mocked(api.generateInsight)
      .mockReturnValueOnce({
        abort: vi.fn(),
        done: new Promise((r) => {
          resolve1 = r;
        }),
      })
      .mockReturnValueOnce({
        abort: vi.fn(),
        done: new Promise((r) => {
          resolve2 = r;
        }),
      });

    insights.generate();
    insights.generate();

    expect(insights.tasks).toHaveLength(2);

    resolve1(s1);
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(1);
    expect(insights.items[0]).toEqual(s1);

    resolve2(s2);
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(0);
    expect(insights.items[0]).toEqual(s2);
  });

  it("sets error on task failure and selects task", async () => {
    const mockHandle = {
      abort: vi.fn(),
      done: Promise.reject(new Error("CLI not found")),
    };
    vi.mocked(api.generateInsight).mockReturnValueOnce(mockHandle);

    insights.generate();
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(1);
    expect(insights.tasks[0]!.status).toBe("error");
    expect(insights.tasks[0]!.error).toBe("CLI not found");
    expect(insights.selectedTaskId).toBe(insights.tasks[0]!.clientId);
    expect(insights.selectedId).toBeNull();
  });

  it("retries a failed task with its original request", async () => {
    const retriedInsight = makeInsight({ id: 77 });
    vi.mocked(api.generateInsight)
      .mockReturnValueOnce({
        abort: vi.fn(),
        done: Promise.reject(new Error("validation failed")),
      })
      .mockReturnValueOnce({
        abort: vi.fn(),
        done: Promise.resolve(retriedInsight),
      });

    insights.setType("llm_canned");
    insights.setCannedKind("model_cost_review");
    insights.setDateFrom("2025-01-01");
    insights.setDateTo("2025-01-31");
    insights.setProject("middleman");
    insights.setAgent("codex");
    insights.setSessionAgent("codex");
    insights.setAutomatedScope("automated");
    insights.promptText = "Focus on cache misses";

    insights.generate();
    await new Promise((r) => setTimeout(r, 0));

    const failedTask = insights.tasks[0]!;
    expect(failedTask.status).toBe("error");

    insights.promptText = "A different current focus";
    insights.setAgent("gemini");
    insights.setSessionAgent("claude");
    insights.retryTask(failedTask.clientId);

    expect(insights.tasks).toHaveLength(1);
    expect(insights.tasks[0]!.clientId).toBe(failedTask.clientId);
    expect(insights.tasks[0]!.status).toBe("generating");
    expect(api.generateInsight).toHaveBeenLastCalledWith(
      {
        type: "llm_canned",
        date_from: "2025-01-01",
        date_to: "2025-01-31",
        project: "middleman",
        prompt: "Focus on cache misses",
        agent: "codex",
        timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
        kind: "model_cost_review",
        llm_opt_in: true,
        automated_scope: "automated",
        filters: {
          include_one_shot: true,
          agent: "codex",
        },
      },
      expect.any(Function),
      expect.any(Function),
    );

    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(0);
    expect(insights.items[0]).toEqual(retriedInsight);
  });

  it("captures streaming logs per task", async () => {
    let doneResolve!: (s: Insight) => void;
    vi.mocked(api.generateInsight).mockImplementationOnce((_req, _onStatus, onLog) => {
      onLog?.({ stream: "stdout", line: '{"type":"system"}' });
      onLog?.({ stream: "stderr", line: "rate limit warning" });
      return {
        abort: vi.fn(),
        done: new Promise<Insight>((resolve) => {
          doneResolve = resolve;
        }),
      };
    });

    insights.generate();

    expect(insights.tasks).toHaveLength(1);
    expect(insights.tasks[0]!.logs).toEqual([
      { stream: "stdout", line: '{"type":"system"}' },
      { stream: "stderr", line: "rate limit warning" },
    ]);

    doneResolve(makeInsight({ id: 111 }));
    await new Promise((r) => setTimeout(r, 0));
    expect(insights.tasks).toHaveLength(0);
  });

  it("caps logs to the most recent 200 lines", async () => {
    let doneResolve!: (s: Insight) => void;
    vi.mocked(api.generateInsight).mockImplementationOnce((_req, _onStatus, onLog) => {
      for (let i = 0; i < 250; i++) {
        onLog?.({
          stream: "stdout",
          line: `line-${i}`,
        });
      }
      return {
        abort: vi.fn(),
        done: new Promise<Insight>((resolve) => {
          doneResolve = resolve;
        }),
      };
    });

    insights.generate();
    expect(insights.tasks).toHaveLength(1);
    expect(insights.tasks[0]!.logs).toHaveLength(200);
    expect(insights.tasks[0]!.logs[0]!.line).toBe("line-50");
    expect(insights.tasks[0]!.logs[199]!.line).toBe("line-249");

    doneResolve(makeInsight({ id: 222 }));
    await new Promise((r) => setTimeout(r, 0));
    expect(insights.tasks).toHaveLength(0);
  });

  it("clears an earlier failed task when the next generation succeeds", async () => {
    const newInsight = makeInsight({ id: 10 });
    vi.mocked(api.listInsights).mockResolvedValue({ insights: [newInsight] });
    vi.mocked(api.generateInsight)
      .mockReturnValueOnce({ abort: vi.fn(), done: Promise.reject(new Error("overloaded")) })
      .mockReturnValueOnce({ abort: vi.fn(), done: Promise.resolve(newInsight) });

    insights.generate();
    await new Promise((r) => setTimeout(r, 0));
    insights.generate();
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.selectedTask).toBeUndefined();
    expect(insights.selectedId).toBe(10);
  });

  it("keeps a new report when an older list read answers after it", async () => {
    const cached = makeInsight({ id: 1 });
    const newInsight = makeInsight({ id: 10 });
    let answerOlder!: (res: { insights: Insight[] }) => void;
    vi.mocked(api.listInsights)
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerOlder = resolve;
          }),
      )
      .mockResolvedValue({ insights: [newInsight, cached] });
    vi.mocked(api.generateInsight).mockReturnValueOnce({
      abort: vi.fn(),
      done: Promise.resolve(newInsight),
    });
    insights.items = [cached];

    const older = insights.load();
    insights.generate();
    await new Promise((r) => setTimeout(r, 0));
    answerOlder({ insights: [cached] });
    await older;

    expect(insights.items.map((s) => s.id)).toEqual([10, 1]);
    expect(insights.selectedId).toBe(10);
  });

  it.each([
    ["older than the saved list reaches", []],
    ["stored as fresh", [makeInsight({ id: 3, cache_status: "fresh" })]],
  ])("keeps a cached result that is %s", async (_, listed) => {
    const cached = makeInsight({ id: 3, cache_status: "hit" });
    vi.mocked(api.listInsights).mockResolvedValue({ insights: listed });
    vi.mocked(api.generateInsight).mockReturnValueOnce({
      abort: vi.fn(),
      done: Promise.resolve(cached),
    });

    insights.generate();
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.selectedItem).toEqual(cached);
    expect(insights.items).toHaveLength(1);
  });

  it("calls load instead of prepend when filters changed", async () => {
    const newInsight = makeInsight({ id: 20 });
    let resolveDone!: (s: Insight) => void;
    const mockHandle = {
      abort: vi.fn(),
      done: new Promise<Insight>((resolve) => {
        resolveDone = resolve;
      }),
    };
    vi.mocked(api.generateInsight).mockReturnValueOnce(mockHandle);
    vi.mocked(api.listInsights).mockResolvedValue({
      insights: [newInsight],
    });

    insights.generate();

    // Change project while generation is in flight.
    insights.project = "other-project";

    resolveDone(newInsight);
    await new Promise((r) => setTimeout(r, 0));

    // Should not have prepended -- should have called load.
    expect(api.listInsights).toHaveBeenCalled();
    expect(insights.selectedId).not.toBe(20);
  });

  it("removes task on abort without error", async () => {
    const abortError = new DOMException("Aborted", "AbortError");
    const mockHandle = {
      abort: vi.fn(),
      done: Promise.reject(abortError),
    };
    vi.mocked(api.generateInsight).mockReturnValueOnce(mockHandle);

    insights.generate();
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(0);
  });
});

describe("cancelTask", () => {
  it("aborts a specific task", async () => {
    const abortFn = vi.fn();
    let rejectDone!: (err: Error) => void;
    const mockHandle = {
      abort: abortFn,
      done: new Promise<Insight>((_resolve, reject) => {
        rejectDone = reject;
      }),
    };
    vi.mocked(api.generateInsight).mockReturnValueOnce(mockHandle);

    insights.generate();
    const clientId = insights.tasks[0]!.clientId;

    insights.cancelTask(clientId);
    expect(abortFn).toHaveBeenCalled();

    rejectDone(new DOMException("Aborted", "AbortError"));
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(0);
  });
});

describe("dismissTask", () => {
  it("removes an errored task", async () => {
    const mockHandle = {
      abort: vi.fn(),
      done: Promise.reject(new Error("fail")),
    };
    vi.mocked(api.generateInsight).mockReturnValueOnce(mockHandle);

    insights.generate();
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(1);
    const clientId = insights.tasks[0]!.clientId;

    insights.dismissTask(clientId);

    expect(insights.tasks).toHaveLength(0);
  });
});

describe("deleteItem", () => {
  it("removes item and clears selection", async () => {
    const s = makeInsight({ id: 5 });
    insights.items = [s];
    insights.selectedId = 5;
    vi.mocked(api.deleteInsight).mockResolvedValueOnce(undefined);

    await insights.deleteItem(5);

    expect(api.deleteInsight).toHaveBeenCalledWith(5);
    expect(insights.items).toHaveLength(0);
    expect(insights.selectedId).toBeNull();
  });

  it("keeps selection if deleting non-selected item", async () => {
    const s1 = makeInsight({ id: 1 });
    const s2 = makeInsight({ id: 2 });
    insights.items = [s1, s2];
    insights.selectedId = 1;
    vi.mocked(api.deleteInsight).mockResolvedValueOnce(undefined);

    await insights.deleteItem(2);

    expect(insights.items).toHaveLength(1);
    expect(insights.selectedId).toBe(1);
  });

  it("does not remove on non-404 API error", async () => {
    const s = makeInsight({ id: 5 });
    insights.items = [s];
    insights.selectedId = 5;
    vi.mocked(api.deleteInsight).mockRejectedValueOnce(new ApiError(500, "internal error"));

    await insights.deleteItem(5);

    expect(insights.items).toHaveLength(1);
    expect(insights.selectedId).toBe(5);
  });

  it("removes item locally when server returns 404", async () => {
    const s = makeInsight({ id: 5 });
    insights.items = [s];
    insights.selectedId = 5;
    vi.mocked(api.deleteInsight).mockRejectedValueOnce(new ApiError(404, "not found"));

    await insights.deleteItem(5);

    expect(insights.items).toHaveLength(0);
    expect(insights.selectedId).toBeNull();
  });
});

describe("applyDefaultAgent", () => {
  it("adopts the configured default until the picker chooses an agent", () => {
    insights.applyDefaultAgent("codex");
    expect(insights.agent).toBe("codex");

    insights.applyDefaultAgent("gemini");
    expect(insights.agent).toBe("gemini");

    insights.setAgent("kiro");
    insights.applyDefaultAgent("codex");
    expect(insights.agent).toBe("kiro");
  });

  it("keeps the current agent for unknown or absent values", () => {
    insights.applyDefaultAgent("claude-code");
    expect(insights.agent).toBe("claude");

    insights.applyDefaultAgent(undefined);
    expect(insights.agent).toBe("claude");
  });
});

describe("cancelAll", () => {
  it("aborts all generating tasks", async () => {
    const abort1 = vi.fn();
    const abort2 = vi.fn();
    let reject1!: (err: Error) => void;
    let reject2!: (err: Error) => void;

    vi.mocked(api.generateInsight)
      .mockReturnValueOnce({
        abort: abort1,
        done: new Promise<Insight>((_r, rej) => {
          reject1 = rej;
        }),
      })
      .mockReturnValueOnce({
        abort: abort2,
        done: new Promise<Insight>((_r, rej) => {
          reject2 = rej;
        }),
      });

    insights.generate();
    insights.generate();

    expect(insights.tasks).toHaveLength(2);

    insights.cancelAll();

    expect(abort1).toHaveBeenCalled();
    expect(abort2).toHaveBeenCalled();

    const abortErr = new DOMException("Aborted", "AbortError");
    reject1(abortErr);
    reject2(abortErr);
    await new Promise((r) => setTimeout(r, 0));

    expect(insights.tasks).toHaveLength(0);
  });
});

describe("load error handling", () => {
  it("does not bring back a report deleted while a list read was in flight", async () => {
    const kept = makeInsight({ id: 1 });
    const deleted = makeInsight({ id: 2 });
    insights.items = [kept, deleted];
    let resolveList!: (value: { insights: Insight[] }) => void;
    vi.mocked(api.listInsights).mockImplementationOnce(
      () => new Promise((resolve) => (resolveList = resolve)),
    );
    const listing = insights.load();

    await insights.deleteItem(2);
    resolveList({ insights: [kept, deleted] });
    await listing;

    expect(insights.items.map((item) => item.id)).toEqual([1]);
    expect(insights.loading).toBe(false);
  });

  it("keeps items and reports the error on API error", async () => {
    insights.items = [makeInsight({ id: 1 })];
    vi.mocked(api.listInsights).mockRejectedValueOnce(new Error("network error"));

    await insights.load();

    expect(insights.items).toHaveLength(1);
    expect(insights.error).toBe("network error");
    expect(insights.loading).toBe(false);
  });

  it("discards stale responses", async () => {
    let resolve1!: (v: { insights: Insight[] }) => void;
    vi.mocked(api.listInsights)
      .mockImplementationOnce(
        () =>
          new Promise((r) => {
            resolve1 = r;
          }),
      )
      .mockResolvedValueOnce({
        insights: [makeInsight({ id: 2 })],
      });

    // Start first load (will be slow)
    const p1 = insights.load();
    // Start second load (resolves immediately)
    const p2 = insights.load();
    await p2;

    // First response arrives late
    resolve1({ insights: [makeInsight({ id: 1 })] });
    await p1;

    // Stale response should be ignored
    expect(insights.items).toHaveLength(1);
    expect(insights.items[0]!.id).toBe(2);
  });
});

describe("generatingCount", () => {
  it("counts active generating tasks", async () => {
    vi.mocked(api.generateInsight)
      .mockReturnValueOnce({
        abort: vi.fn(),
        done: new Promise(() => {}),
      })
      .mockReturnValueOnce({
        abort: vi.fn(),
        done: Promise.reject(new Error("fail")),
      });

    insights.generate();
    insights.generate();
    await new Promise((r) => setTimeout(r, 0));

    // One still generating, one errored
    expect(insights.generatingCount).toBe(1);
  });
});
