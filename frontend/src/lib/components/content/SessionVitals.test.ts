// @vitest-environment jsdom
import { reportErrorShown } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({ reportErrorShown: vi.fn() }));
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import type { Session } from "../../api/types/core.js";
import type { DbSessionTiming as SessionTiming } from "../../api/generated/index.js";

const mocks = vi.hoisted(() => {
  const timing: SessionTiming = {
    session_id: "sess-1",
    total_duration_ms: 1200,
    tool_duration_ms: 0,
    turn_count: 1,
    tool_call_count: 0,
    subagent_count: 0,
    slowest_call: null,
    by_category: [],
    turns: [],
    activity: [],
    activity_totals: { tool_ms: 0, unattributed_ms: 0 },
    running: false,
  };

  return {
    fetchSessionTiming: vi.fn().mockResolvedValue(timing),
    timing,
  };
});

const traceSession: Session = {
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
  id: "sess-1",
  project: "agentsview",
  machine: "local",
  agent: "codex",
  first_message: "hello",
  started_at: "2026-07-14T12:00:00Z",
  ended_at: "2026-07-14T12:01:00Z",
  message_count: 2,
  user_message_count: 1,
  total_output_tokens: 0,
  peak_context_tokens: 0,
  is_automated: false,
  created_at: "2026-07-14T12:00:00Z",
  cwd: "/repos/agentsview/.worktrees/trace-context",
};

vi.mock("../../api/generated/sessions/sessions.js", () => ({
  getApiV1SessionsByIdTiming: mocks.fetchSessionTiming,
}));

import { ui } from "../../stores/ui.svelte.js";
import { liveTick } from "../../stores/liveTick.svelte.js";
import { sessionTiming } from "../../stores/sessionTiming.svelte.js";
import { m } from "../../i18n/index.js";
// @ts-ignore
import SessionVitals from "./SessionVitals.svelte";
import { requestUrl } from "../../test-support/request-url.js";

describe("SessionVitals", () => {
  let component: ReturnType<typeof mount> | undefined;

  beforeEach(() => {
    vi.mocked(reportErrorShown).mockClear();
    mocks.fetchSessionTiming.mockReset().mockResolvedValue(mocks.timing);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.includes("/api/v1/recall/entries?")) {
          return new Response(JSON.stringify({ entries: [], trusted_only: false }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        return new Response(JSON.stringify({ error: "not mocked" }), {
          status: 500,
          headers: { "Content-Type": "application/json" },
        });
      }),
    );
    sessionTiming.reset();
    ui.vitalsOpen = true;
    ui.vitalsCallsExpanded = true;
  });

  afterEach(() => {
    if (component) {
      unmount(component);
      component = undefined;
    }
    sessionTiming.reset();
    ui.vitalsOpen = false;
    cleanup();
    document.body.innerHTML = "";
    vi.unstubAllGlobals();
  });

  it("keeps a 0ms reading in Time spent with its category filter", async () => {
    const timing = timingWithCall();
    timing.tool_duration_ms = 0;
    timing.turns[0]!.calls[0]!.duration_ms = 0;
    timing.by_category = [{ category: "Bash", duration_ms: 0, call_count: 1 }];
    mocks.fetchSessionTiming.mockResolvedValue(timing);
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: traceSession },
    });
    await tick();
    await tick();

    expect(document.querySelectorAll(".stat-grid .val")[1]?.textContent?.trim()).toBe("0ms");
    const category = [...document.querySelectorAll<HTMLButtonElement>(".agg-row")].find(
      (row) => row.querySelector(".agg-name")?.textContent?.trim() === "Bash",
    );
    expect(category?.querySelector(".agg-val")?.textContent).toContain("0ms");
    category!.click();
    await tick();
    expect(document.querySelector(".filter-chip")?.textContent).toContain("Bash");
  });

  it("clears the category filter when the panel switches sessions", async () => {
    const timed = timingWithCall();
    timed.by_category = [{ category: "Bash", duration_ms: 400, call_count: 1 }];
    const untimed = timingWithCall();
    untimed.session_id = "sess-2";
    untimed.tool_duration_ms = 0;
    untimed.turns[0]!.calls[0]!.duration_ms = null;
    untimed.turns[0]!.calls[0]!.category = "Read";
    untimed.by_category = [{ category: "Read", duration_ms: 0, call_count: 1 }];
    mocks.fetchSessionTiming.mockImplementation(async ({ id }: { id: string }) =>
      id === "sess-2" ? untimed : timed,
    );
    const view = render(SessionVitals, { sessionId: "sess-1", session: traceSession });
    await vi.waitFor(() => expect(document.querySelector(".agg-row")).not.toBeNull());
    const bash = [...document.querySelectorAll<HTMLButtonElement>(".agg-row")].find(
      (row) => row.querySelector(".agg-name")?.textContent?.trim() === "Bash",
    );
    await fireEvent.click(bash!);
    expect(document.querySelector(".filter-chip")?.textContent).toContain("Bash");

    await view.rerender({ sessionId: "sess-2", session: { ...traceSession, id: "sess-2" } });
    await vi.waitFor(() =>
      expect(document.querySelector(".calls .call .cn")?.textContent).toBe("Read"),
    );
    expect(document.querySelector(".filter-chip")).toBeNull();
    expect(document.querySelectorAll(".calls .call.dimmed")).toHaveLength(0);
  });

  it("hides Time spent when no tool call has timing", async () => {
    const timing = timingWithCall();
    timing.tool_duration_ms = 0;
    timing.turns[0]!.calls[0]!.duration_ms = null;
    timing.by_category = [{ category: "Bash", duration_ms: 0, call_count: 1 }];
    mocks.fetchSessionTiming.mockResolvedValue(timing);
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: traceSession },
    });
    await tick();
    await tick();

    const headings = [...document.querySelectorAll(".v-section .v-h")].map((h) =>
      h.textContent?.trim(),
    );
    expect(headings.some((h) => h?.startsWith("Time spent"))).toBe(false);
    // The Calls list still shows the untimed call.
    expect(document.querySelector(".call .cn")?.textContent).toBe("Bash");
  });

  it.each([
    { name: "some calls have durations", durations: [400, null], running: false },
    { name: "no call has a duration", durations: [null, null], running: false },
    { name: "the last call is running", durations: [null, null], running: true },
  ])("shows call timing columns only when needed: $name", async ({ durations, running }) => {
    const timing = timingWithCall();
    timing.running = running;
    timing.turns[0]!.duration_ms = running ? null : 400;
    timing.turns[0]!.started_at = new Date(Date.now() - 3000).toISOString();
    timing.turns[0]!.calls = durations.map((duration_ms, i) => ({
      call_index: i,
      tool_use_id: `call-${i}`,
      tool_name: "Bash",
      category: "Bash",
      duration_ms,
      is_parallel: true,
      input_preview: "pwd",
    }));
    timing.tool_call_count = durations.length;
    mocks.fetchSessionTiming.mockResolvedValue(timing);
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: traceSession },
    });
    await tick();
    await tick();

    const labels = [...document.querySelectorAll(".calls .cd")].map((el) => el.textContent?.trim());
    expect(document.querySelector(".calls")?.textContent).not.toContain("unknown");
    if (running) {
      expect(labels[0]).toBe("");
      expect(labels[1]).toMatch(/^running /);
      expect(document.querySelector(".scale-axis")).not.toBeNull();
    } else if (durations.some((d) => d != null)) {
      expect(labels).toEqual(["400ms", ""]);
      expect(document.querySelector(".scale-axis")).not.toBeNull();
    } else {
      expect(labels).toEqual([]);
      expect(document.querySelectorAll(".calls .cbar-wrap")).toHaveLength(0);
      expect(document.querySelectorAll(".calls .call.untimed")).toHaveLength(2);
      expect(document.querySelector(".scale-axis")).toBeNull();
    }
  });

  it("renders measured activity and unattributed time and jumps to the prompt", async () => {
    const timing = timingWithCall();
    timing.total_duration_ms = 6000;
    timing.tool_duration_ms = 2000;
    timing.activity_totals = {
      tool_ms: 2000,
      unattributed_ms: 4000,
    };
    timing.activity = [
      {
        message_id: 10,
        ordinal: 4,
        started_at: "2026-07-14T12:00:00Z",
        duration_ms: 6000,
        tool_ms: 2000,
        unattributed_ms: 4000,
        running: false,
      },
    ];
    timing.turns[0]!.duration_ms = 5000;
    timing.turns[0]!.calls[0]!.duration_ms = 2000;
    timing.turns[0]!.calls.push({
      call_index: 1,
      tool_use_id: "unknown",
      tool_name: "Read",
      category: "Read",
      duration_ms: null,
      is_parallel: true,
      input_preview: "main.go",
    });
    timing.by_category = [
      { category: "Bash", duration_ms: 2000, call_count: 1 },
      { category: "Read", duration_ms: 0, call_count: 1 },
    ];
    timing.tool_call_count = 2;
    mocks.fetchSessionTiming.mockResolvedValue(timing);
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: undefined },
    });
    await tick();
    await tick();

    const row = document.querySelector<HTMLButtonElement>(".activity-row");
    expect(row?.getAttribute("aria-label")).toBe("Turn 1 · 6.0s");
    expect(
      [...row!.querySelectorAll(".activity-track > span")].map((el) => el.getAttribute("title")),
    ).toEqual(["Tool execution · 2.0s", "Unattributed · 4.0s"]);
    expect(
      parseFloat(row!.querySelector<HTMLElement>('[data-activity-kind="tool"]')!.style.width),
    ).toBeCloseTo(33.3333);
    expect(
      parseFloat(
        row!.querySelector<HTMLElement>('[data-activity-kind="unattributed"]')!.style.width,
      ),
    ).toBeCloseTo(66.6667);
    expect(document.querySelector(".activity-totals")?.textContent).toContain(
      "Unattributed · 4.0s",
    );
    expect([...document.querySelectorAll(".cd")].map((el) => el.textContent?.trim())).toEqual([
      "2.0s",
      "",
    ]);
    expect(
      [...document.querySelectorAll<HTMLElement>(".cbar")].map((el) => el.style.width),
    ).toEqual(["100%", "0%"]);
    // Read has no timed call, so Time spent lists only Bash; the untimed
    // category gets no row and no "Not measured" note.
    const timeSpent = [...document.querySelectorAll(".v-section")].find((section) =>
      section.querySelector(".v-h")?.textContent?.trim().startsWith("Time spent"),
    );
    expect(
      [...timeSpent!.querySelectorAll(".agg-row .agg-name")].map((el) => el.textContent?.trim()),
    ).toEqual(["Bash"]);
    expect(document.body.textContent).not.toContain("Not measured");
    const readLane = [...document.querySelectorAll(".lane-row")].find(
      (row) => row.querySelector(".lane-label")?.textContent?.trim() === "Read",
    );
    expect(readLane?.querySelector(".lane-mark")).not.toBeNull();
    const scroll = vi.spyOn(ui, "scrollToOrdinal");
    row!.click();
    expect(scroll).toHaveBeenCalledWith(4);
    scroll.mockRestore();
  });

  it("keeps a running unsupported window fully unattributed", async () => {
    mocks.fetchSessionTiming.mockResolvedValue({
      ...mocks.timing,
      total_duration_ms: 6000,
      running: true,
      activity_totals: { tool_ms: 0, unattributed_ms: 6000 },
      activity: [
        {
          message_id: 1,
          ordinal: 0,
          started_at: "2026-07-14T12:00:00Z",
          duration_ms: 6000,
          tool_ms: 0,
          unattributed_ms: 6000,
          running: true,
        },
      ],
    });
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: undefined },
    });
    await tick();
    await tick();

    expect(
      document.querySelector<HTMLElement>('[data-activity-kind="unattributed"]')?.style.width,
    ).toBe("100%");
    expect(document.querySelector<HTMLElement>('[data-activity-kind="tool"]')?.style.width).toBe(
      "0%",
    );
  });

  it("updates a running activity from live time", async () => {
    const startMs = Date.now() - 1000;
    mocks.fetchSessionTiming.mockResolvedValue({
      ...mocks.timing,
      total_duration_ms: 1000,
      running: true,
      activity_totals: { tool_ms: 1000, unattributed_ms: 0 },
      activity: [
        {
          message_id: 1,
          ordinal: 0,
          started_at: new Date(startMs).toISOString(),
          duration_ms: 1000,
          tool_ms: 1000,
          unattributed_ms: 0,
          running: true,
        },
      ],
    });
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: undefined },
    });
    await tick();
    await tick();

    liveTick.now = startMs + 5000;
    await tick();

    const row = document.querySelector<HTMLButtonElement>(".activity-row");
    expect(row?.getAttribute("aria-label")).toBe("Turn 1 · 5.0s");
    expect(
      [...row!.querySelectorAll(".activity-track > span")].map((el) => el.getAttribute("title")),
    ).toEqual(["Tool execution · 1.0s", "Unattributed · 4.0s"]);
    expect(row!.querySelector<HTMLElement>('[data-activity-kind="tool"]')!.style.width).toBe("20%");
    expect(
      row!.querySelector<HTMLElement>('[data-activity-kind="unattributed"]')!.style.width,
    ).toBe("80%");
    expect(document.querySelector(".activity-totals")?.textContent).toContain(
      "Unattributed · 4.0s",
    );
  });

  it("has an obvious close control inside the analysis pane", async () => {
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: undefined },
    });
    await tick();
    await tick();

    const closeButton = document.querySelector<HTMLButtonElement>(
      `button[aria-label="${m.session_vitals_close()}"]`,
    );

    expect(closeButton).not.toBeNull();
    expect(closeButton?.title).toBe(m.session_vitals_close());

    closeButton!.click();
    await tick();

    expect(ui.vitalsOpen).toBe(false);
  });

  it("shows the repository and worktree recorded by the trace", async () => {
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: traceSession.id, session: traceSession },
    });
    await tick();
    await tick();

    const rows = document.querySelectorAll(".context-row");
    expect(rows).toHaveLength(2);
    expect(rows[0]?.querySelector(".context-label")?.textContent?.trim()).toBe(
      m.session_vitals_repository(),
    );
    expect(rows[0]?.querySelector(".kit-copy-value__value")?.textContent?.trim()).toBe(
      traceSession.project,
    );
    expect(rows[1]?.querySelector(".context-label")?.textContent?.trim()).toBe(
      m.session_vitals_worktree(),
    );
    expect(rows[1]?.querySelector(".kit-copy-value__value")?.textContent?.trim()).toBe(
      traceSession.cwd,
    );
    expect(document.querySelector('[title="agentsview"]')).not.toBeNull();
  });

  it("links pull requests in a new tab", async () => {
    const session: Session = {
      ...traceSession,
      pr_links: [
        {
          url: "https://github.com/acme/widgets/pull/42",
          host: "github.com",
          repository: "acme/widgets",
          number: 42,
        },
      ],
    };
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: session.id, session },
    });
    await tick();

    const link = screen.getByRole("link", { name: "acme/widgets#42" });
    expect(link.getAttribute("href")).toBe("https://github.com/acme/widgets/pull/42");
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  });

  it.each([true, false])("renders labels with a filter handler %s", async (interactive) => {
    const onFilterLabel = interactive ? vi.fn() : undefined;
    const session: Session = { ...traceSession, labels: ["ticket=example"] };
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: session.id, session, onFilterLabel },
    });
    await tick();

    expect(document.body.textContent).toContain("ticket=example");
    if (onFilterLabel) {
      await fireEvent.click(screen.getByRole("button", { name: "ticket=example" }));
      expect(onFilterLabel).toHaveBeenCalledWith("ticket=example");
    } else {
      expect(screen.queryByRole("button", { name: "ticket=example" })).toBeNull();
    }
  });

  it("keeps trace context visible when timing fails to load", async () => {
    mocks.fetchSessionTiming.mockRejectedValueOnce(new Error("timing unavailable"));
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: traceSession.id, session: traceSession },
    });
    await tick();
    await Promise.resolve();
    await tick();

    expect(document.querySelector(".session-context")).not.toBeNull();
    expect(document.body.textContent).toContain(traceSession.project);
    expect(document.body.textContent).toContain(traceSession.cwd);
    expect(document.body.textContent).toContain("timing unavailable");
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("session");
  });

  it("reports a failed copy for only the chosen trace context value", async () => {
    vi.stubGlobal("navigator", {
      clipboard: { writeText: vi.fn().mockRejectedValue(new Error("denied")) },
    });
    const execDescriptor = Object.getOwnPropertyDescriptor(document, "execCommand");
    Object.defineProperty(document, "execCommand", {
      configurable: true,
      value: vi.fn().mockReturnValue(false),
    });
    onTestFinished(() => {
      if (execDescriptor) Object.defineProperty(document, "execCommand", execDescriptor);
      else Reflect.deleteProperty(document, "execCommand");
    });
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: traceSession.id, session: traceSession },
    });
    await tick();
    await tick();

    const worktreeCopy = screen.getByRole("button", {
      name: m.session_vitals_copy_worktree({ value: traceSession.cwd! }),
    });
    worktreeCopy.click();
    await vi.waitFor(() =>
      expect(
        worktreeCopy.closest(".context-row")!.querySelector('[role="status"]')?.textContent,
      ).toBe("Couldn't copy"),
    );
    const repositoryCopy = screen.getByRole("button", {
      name: m.session_vitals_copy_repository({ value: traceSession.project }),
    });
    expect(
      repositoryCopy.closest(".context-row")!.querySelector('[role="status"]')?.textContent,
    ).toBe("");
  });

  it("copies the full repository and worktree values", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: traceSession.id, session: traceSession },
    });
    await tick();
    await tick();

    screen
      .getByRole("button", {
        name: m.session_vitals_copy_repository({ value: traceSession.project }),
      })
      .click();
    await vi.waitFor(() => expect(writeText).toHaveBeenNthCalledWith(1, traceSession.project));
    screen
      .getByRole("button", { name: m.session_vitals_copy_worktree({ value: traceSession.cwd! }) })
      .click();
    await vi.waitFor(() => expect(writeText).toHaveBeenNthCalledWith(2, traceSession.cwd));
  });

  it("shows distilled recall and jumps to its transcript evidence", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          entries: [
            {
              id: "recall-1",
              type: "fact",
              scope: "project",
              status: "accepted",
              review_state: "unreviewed_auto",
              title: "Retry bounded background work",
              body: "Background retries stop after one delayed attempt.",
              source_session_id: "sess-1",
              source_run_id: "generation-2026-07-23",
              extractor_method: "turns-v1",
              transferable: false,
              provenance_ok: true,
              created_at: "2026-07-23T10:00:00Z",
              updated_at: "2026-07-23T10:00:00Z",
              evidence: [
                {
                  id: 1,
                  entry_id: "recall-1",
                  session_id: "sess-1",
                  message_start_ordinal: 12,
                  message_end_ordinal: 14,
                  snippet: "Bound the retry lifecycle.",
                },
              ],
            },
          ],
          trusted_only: false,
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    vi.stubGlobal("fetch", fetchMock);
    const scroll = vi.spyOn(ui, "scrollToOrdinal");
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: traceSession },
    });

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("/api/v1/recall/entries?source_session_id=sess-1"),
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      );
    });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Retry bounded background work");
    });
    expect(document.body.textContent).toContain(
      "Background retries stop after one delayed attempt.",
    );
    expect(document.body.textContent).toContain("fact");
    expect(document.body.textContent).toContain("unreviewed_auto");
    expect(document.body.textContent).toContain("generation-2026-07-23");

    const evidenceButton = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.includes("12–14"),
    );
    expect(evidenceButton).toBeDefined();
    evidenceButton!.click();

    expect(scroll).toHaveBeenCalledWith(12, "sess-1");
    scroll.mockRestore();
  });

  it("labels revoked recall provenance and does not link its evidence", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          entries: [
            {
              id: "recall-revoked",
              type: "fact",
              scope: "project",
              status: "accepted",
              review_state: "unreviewed_auto",
              title: "Outdated transcript claim",
              body: "This entry no longer has valid source provenance.",
              source_session_id: "sess-1",
              source_run_id: "generation-revoked",
              extractor_method: "turns-v1",
              transferable: false,
              provenance_ok: false,
              created_at: "2026-07-23T10:00:00Z",
              updated_at: "2026-07-23T10:00:00Z",
              evidence: [
                {
                  id: 2,
                  entry_id: "recall-revoked",
                  session_id: "sess-1",
                  message_start_ordinal: 21,
                  message_end_ordinal: 23,
                  snippet: "This source range was revoked.",
                },
              ],
            },
          ],
          trusted_only: false,
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    vi.stubGlobal("fetch", fetchMock);
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: traceSession },
    });

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Outdated transcript claim");
    });
    expect(document.body.textContent).toContain("Source messages could not be verified");
    expect(document.body.textContent).toContain("Messages 21–23");
    const evidenceButton = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.includes("21–23"),
    );
    expect(evidenceButton).toBeUndefined();
  });

  it("reports the session kind when distilled recall fails", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new Error("Recall failed")));
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: traceSession.id, session: traceSession },
    });
    await vi.waitFor(() => expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("session"));
  });

  it("shows an empty Recall state for a session without distilled entries", async () => {
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: traceSession },
    });

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain(m.session_recall_empty());
    });
  });

  it("collapses and restores the Calls detail while keeping its summary", async () => {
    mocks.fetchSessionTiming.mockResolvedValue(timingWithCall());
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: undefined },
    });
    await tick();
    await tick();

    const disclosure = document.querySelector<HTMLButtonElement>('button[aria-expanded="true"]');
    expect(disclosure).not.toBeNull();
    expect(disclosure?.textContent).toContain(m.session_vitals_calls());
    expect(document.querySelector(".scale-axis")).not.toBeNull();
    expect(document.querySelector(".calls")).not.toBeNull();

    disclosure!.click();
    await tick();

    expect(disclosure?.getAttribute("aria-expanded")).toBe("false");
    expect(disclosure?.textContent).toContain(
      m.session_vitals_calls_summary({
        count: 1,
        countLabel: "1",
        runningCount: 0,
      }),
    );
    expect(document.querySelector(".scale-axis")).toBeNull();
    expect(document.querySelector(".calls")).toBeNull();

    disclosure!.click();
    await tick();

    expect(disclosure?.getAttribute("aria-expanded")).toBe("true");
    expect(document.querySelector(".scale-axis")).not.toBeNull();
    expect(document.querySelector(".calls")).not.toBeNull();
  });

  it("aborts a pending sub-agent timing read when collapsed", async () => {
    const signals: AbortSignal[] = [];
    mocks.fetchSessionTiming.mockImplementation(
      ({ id: sessionId }: { id: string }, { signal }: { signal?: AbortSignal }) => {
        if (sessionId === "sess-1") return Promise.resolve(mocks.timing);
        if (signal) signals.push(signal);
        return new Promise<SessionTiming>(() => {});
      },
    );
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: undefined },
    });
    await tick();
    await Promise.resolve();
    await tick();
    sessionTiming.applyEvent(parentTimingWithSubagent());
    await tick();

    const toggle = document.querySelector<HTMLButtonElement>(
      `button[aria-label="${m.call_row_toggle_subagent_calls()}"]`,
    );
    expect(toggle).not.toBeNull();
    toggle!.click();
    await tick();
    expect(signals).toHaveLength(1);

    toggle!.click();
    await tick();

    expect(signals[0]?.aborted).toBe(true);
  });

  it("aborts a pending sub-agent timing read when unmounted", async () => {
    const signals: AbortSignal[] = [];
    mocks.fetchSessionTiming.mockImplementation(
      ({ id: sessionId }: { id: string }, { signal }: { signal?: AbortSignal }) => {
        if (sessionId === "sess-1") return Promise.resolve(mocks.timing);
        if (signal) signals.push(signal);
        return new Promise<SessionTiming>(() => {});
      },
    );
    component = mount(SessionVitals, {
      target: document.body,
      props: { sessionId: "sess-1", session: undefined },
    });
    await tick();
    await Promise.resolve();
    await tick();
    sessionTiming.applyEvent(parentTimingWithSubagent());
    await tick();

    document
      .querySelector<HTMLButtonElement>(
        `button[aria-label="${m.call_row_toggle_subagent_calls()}"]`,
      )!
      .click();
    await tick();
    expect(signals).toHaveLength(1);

    unmount(component);
    component = undefined;

    expect(signals[0]?.aborted).toBe(true);
  });

  it("aborts a pending sub-agent timing read when the parent changes", async () => {
    const signals: AbortSignal[] = [];
    mocks.fetchSessionTiming.mockImplementation(
      ({ id: sessionId }: { id: string }, { signal }: { signal?: AbortSignal }) => {
        if (sessionId.startsWith("sess-")) {
          return Promise.resolve(mocks.timing);
        }
        if (signal) signals.push(signal);
        return new Promise<SessionTiming>(() => {});
      },
    );
    const view = render(SessionVitals, {
      sessionId: "sess-1",
      session: undefined,
    });
    await tick();
    await Promise.resolve();
    await tick();
    sessionTiming.applyEvent(parentTimingWithSubagent());
    await tick();

    document
      .querySelector<HTMLButtonElement>(
        `button[aria-label="${m.call_row_toggle_subagent_calls()}"]`,
      )!
      .click();
    await tick();
    expect(signals).toHaveLength(1);

    await view.rerender({ sessionId: "sess-2" });
    await tick();

    expect(signals[0]?.aborted).toBe(true);
  });
});

function timingWithCall(): SessionTiming {
  return {
    ...mocks.timing,
    tool_duration_ms: 400,
    tool_call_count: 1,
    turns: [
      {
        message_id: 1,
        ordinal: 1,
        started_at: "2026-07-14T12:00:00Z",
        duration_ms: 400,
        primary_category: "Bash",
        calls: [
          {
            call_index: 0,
            tool_use_id: "call-1",
            tool_name: "Bash",
            category: "Bash",
            duration_ms: 400,
            is_parallel: false,
            input_preview: "go test ./...",
          },
        ],
      },
    ],
  };
}

function parentTimingWithSubagent(): SessionTiming {
  return {
    ...mocks.timing,
    tool_duration_ms: 400,
    tool_call_count: 1,
    subagent_count: 1,
    turns: [
      {
        message_id: 1,
        ordinal: 1,
        started_at: "2026-07-14T12:00:00Z",
        duration_ms: 400,
        primary_category: "task",
        calls: [
          {
            call_index: 0,
            tool_use_id: "call-1",
            tool_name: "Task",
            category: "task",
            subagent_session_id: "child-1",
            duration_ms: 400,
            is_parallel: false,
            input_preview: "delegate",
          },
        ],
      },
    ],
  };
}
