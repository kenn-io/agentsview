// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { setLocale } from "../../i18n/index.js";
import { router } from "../../stores/router.svelte.js";
import { sync } from "../../stores/sync.svelte.js";
import type { RecallEntry } from "../../api/types/recall.js";

// @ts-ignore
import RecallCorpusPanel from "./RecallCorpusPanel.svelte";
import { requestUrl } from "../../test-support/request-url.js";

function reviewFixture(overrides: Partial<RecallEntry> = {}): RecallEntry {
  return {
    id: "reviewable",
    type: "fact",
    scope: "project",
    status: "accepted",
    review_state: "unreviewed_auto",
    title: "Reviewable Recall entry",
    body: "This fact is ready for a human decision.",
    project: "agentsview",
    source_session_id: "session-review",
    source_run_id: "generation-active",
    extractor_method: "turns-v1",
    transferable: false,
    provenance_ok: true,
    created_at: "2026-07-23T10:00:00Z",
    updated_at: "2026-07-23T11:00:00Z",
    evidence: [],
    ...overrides,
  };
}

function statusFixture(done: number, entries = done) {
  return {
    configured: true,
    fingerprint: "generation-active",
    source_runs: ["generation-active"],
    generations: [],
    stats: {
      pending: 3 - done,
      partial: 0,
      done,
      failed: 0,
      units_done: 0,
      units_total: 0,
      entries,
    },
    eligible_backlog: 3,
  };
}

function entryList(show: boolean) {
  return {
    entries: show ? [reviewFixture({ id: "recall-first", title: "First distilled entry" })] : [],
    trusted_only: false,
  };
}

describe("RecallCorpusPanel", () => {
  let component: ReturnType<typeof mount> | undefined;
  let fetchMock: ReturnType<typeof vi.fn>;

  // Opens the refresh control's timeline and returns its row labels and
  // total duration.
  async function queryTimeline(): Promise<{ names: string[]; total: string }> {
    document
      .querySelector(".kit-tooltip-trigger")!
      .dispatchEvent(new FocusEvent("focusin", { bubbles: true }));
    await tick();
    const tooltip = document.querySelector('[role="tooltip"]')!;
    return {
      names: Array.from(tooltip.querySelectorAll(".query-steps__name")).map(
        (name) => name.textContent ?? "",
      ),
      total: tooltip.querySelector(".query-steps__total")?.textContent ?? "",
    };
  }

  beforeEach(() => {
    setLocale("en");
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        return new Response(
          JSON.stringify({
            configured: true,
            management_available: false,
            progress_available: true,
            fingerprint: "generation-active",
            source_runs: ["generation-active", "generation-retired", "reconcile-only"],
            generations: [
              {
                fingerprint: "generation-active",
                state: "active",
                model: "model-a",
                segmenter: "turns-v1",
                created_at: "2026-07-23T10:00:00Z",
                updated_at: "2026-07-23T11:00:00Z",
              },
              {
                fingerprint: "generation-building",
                state: "building",
                model: "model-b",
                segmenter: "turns-v1",
                created_at: "2026-07-23T09:00:00Z",
                updated_at: "2026-07-23T09:30:00Z",
              },
              {
                fingerprint: "generation-retired",
                state: "retired",
                model: "model-c",
                segmenter: "turns-v1",
                created_at: "2026-07-22T09:00:00Z",
                updated_at: "2026-07-22T09:30:00Z",
              },
            ],
            stats: {
              pending: 2,
              partial: 1,
              done: 8,
              failed: 1,
              units_done: 18,
              units_total: 20,
              entries: 12,
            },
            eligible_backlog: 3,
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      if (url.includes("/recall/extraction/progress")) {
        const failedOnly = url.includes("state=failed");
        return new Response(
          JSON.stringify({
            generation_fingerprint: "generation-active",
            progress: [
              ...(failedOnly
                ? []
                : [
                    {
                      session_id: "session-pending",
                      generation_fingerprint: "generation-active",
                      state: "pending",
                      unit_cursor: 0,
                      units_total: 3,
                      updated_at: "2026-07-23T11:45:00Z",
                      session_title: "Trace the pending extraction",
                      project: "agentsview",
                      agent: "codex",
                    },
                  ]),
              {
                session_id: "session-failed",
                generation_fingerprint: "generation-active",
                state: "failed",
                unit_cursor: 1,
                units_total: 4,
                last_error: "Model response was empty",
                updated_at: "2026-07-23T11:30:00Z",
                session_title: "Diagnose the failed extraction",
                project: "agentsview",
                agent: "codex",
                retry_at: "2026-07-23T12:30:00Z",
                retry_eligible: true,
              },
            ],
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      if (url.includes("/recall/entries?")) {
        if (url.includes("cursor=cursor-2")) {
          return new Response(
            JSON.stringify({
              entries: [
                {
                  id: "recall-2",
                  type: "procedure",
                  scope: "project",
                  status: "accepted",
                  review_state: "human_reviewed",
                  title: "Review the next Recall page",
                  body: "Cursor pagination keeps later entries reachable.",
                  project: "agentsview",
                  source_session_id: "session-2",
                  source_run_id: "generation-active",
                  extractor_method: "turns-v1",
                  transferable: false,
                  provenance_ok: true,
                  created_at: "2026-07-23T09:00:00Z",
                  updated_at: "2026-07-23T10:00:00Z",
                  evidence: [],
                },
              ],
              trusted_only: false,
            }),
            {
              status: 200,
              headers: { "Content-Type": "application/json" },
            },
          );
        }
        return new Response(
          JSON.stringify({
            entries: [
              {
                id: "recall-1",
                type: "decision",
                scope: "project",
                status: "accepted",
                review_state: "unreviewed_auto",
                title: "Keep extraction passes bounded",
                body: "Limit model-backed passes to an explicit session count.",
                trigger: "When proving extraction against a real archive.",
                uncertainty: "Eligibility may reduce the selected session count.",
                project: "agentsview",
                source_session_id: "session-1",
                source_run_id: "generation-active",
                extractor_method: "turns-v1",
                transferable: false,
                provenance_ok: true,
                created_at: "2026-07-23T10:00:00Z",
                updated_at: "2026-07-23T11:00:00Z",
                evidence: [
                  {
                    id: 1,
                    entry_id: "recall-1",
                    session_id: "session-1",
                    message_start_ordinal: 12,
                    message_end_ordinal: 14,
                  },
                ],
              },
            ],
            trusted_only: false,
            next_cursor: "cursor-2",
            result_cap: url.includes("q=") ? 500 : undefined,
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      return new Response("not found", { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);
  });

  afterEach(() => {
    if (component) {
      unmount(component);
      component = undefined;
    }
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    sync.serverVersion = null;
    document.body.innerHTML = "";
  });

  it("shows a failed entries load with Retry instead of an empty corpus", async () => {
    const respond = fetchMock.getMockImplementation() as (
      input: RequestInfo | URL,
    ) => Promise<Response>;
    let failed = false;
    fetchMock.mockImplementation(async (input: RequestInfo | URL) => {
      if (!failed && requestUrl(input).includes("/recall/entries?")) {
        failed = true;
        return new Response(JSON.stringify({ error: "recall index unavailable" }), {
          status: 503,
        });
      }
      return respond(input);
    });

    component = mount(RecallCorpusPanel, { target: document.body });
    const alert = await vi.waitFor(() => {
      const el = document.querySelector('[role="alert"]');
      expect(el).not.toBeNull();
      return el!;
    });

    expect(alert.textContent).toContain("Failed to load");
    expect(alert.textContent).toContain("recall index unavailable");
    expect(document.body.textContent).not.toContain("No Recall entries match these filters.");

    alert.querySelector<HTMLButtonElement>("button")!.click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });
    expect(document.querySelector('[role="alert"]')).toBeNull();
  });

  it("shows corpus entries and extraction coverage", async () => {
    component = mount(RecallCorpusPanel, { target: document.body });
    await tick();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });
    expect(document.querySelector('table[aria-label="Recall entries"]')).not.toBeNull();
    expect(document.querySelector("h2")?.textContent).toBe("Recall");
    expect(document.body.textContent).not.toContain(
      "Limit model-backed passes to an explicit session count.",
    );
    const expand = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Expand Keep extraction passes bounded"]',
    );
    expect(expand).not.toBeNull();
    expect(expand!.getAttribute("aria-expanded")).toBe("false");

    expand!.click();
    await tick();

    expect(document.body.textContent).toContain(
      "Limit model-backed passes to an explicit session count.",
    );
    expect(document.body.textContent).toContain("When proving extraction against a real archive.");
    expect(document.body.textContent).toContain(
      "Eligibility may reduce the selected session count.",
    );
    expect(document.body.textContent).toContain("Messages 12–14");
    expect(expand!.getAttribute("aria-expanded")).toBe("true");
    expect(expand!.getAttribute("aria-label")).toBe("Collapse Keep extraction passes bounded");
    expect(document.body.textContent).toContain("Processing status");
    expect(document.body.textContent).toContain("8 done");
    expect(document.body.textContent).toContain("1 failed");
    expect(document.body.textContent).toContain("3 eligible");
    expect(document.body.textContent).toContain("active");
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("/recall/entries?limit=200"),
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("/recall/extraction/status"),
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
  });

  it("refreshes entries and extraction coverage while the page stays open", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let entryRequests = 0;
    let statusRequests = 0;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/entries?")) {
        entryRequests++;
        if (entryRequests > 1) {
          return new Response(
            JSON.stringify({
              entries: [
                {
                  id: "recall-new",
                  type: "fact",
                  scope: "project",
                  status: "accepted",
                  review_state: "unreviewed_auto",
                  title: "Newly distilled Recall entry",
                  body: "This entry became available after the page opened.",
                  source_session_id: "session-new",
                  source_run_id: "generation-active",
                  extractor_method: "turns-v1",
                  transferable: false,
                  provenance_ok: true,
                  created_at: "2026-07-23T12:00:00Z",
                  updated_at: "2026-07-23T12:00:00Z",
                  evidence: [],
                },
              ],
              trusted_only: false,
            }),
            {
              status: 200,
              headers: { "Content-Type": "application/json" },
            },
          );
        }
      }
      if (url.includes("/recall/extraction/status")) {
        statusRequests++;
        if (statusRequests > 1) {
          return new Response(
            JSON.stringify({
              configured: true,
              fingerprint: "generation-active",
              source_runs: ["generation-active"],
              generations: [],
              stats: {
                pending: 1,
                partial: 0,
                done: 9,
                failed: 1,
                units_done: 20,
                units_total: 20,
                entries: 13,
              },
              eligible_backlog: 0,
            }),
            {
              status: 200,
              headers: { "Content-Type": "application/json" },
            },
          );
        }
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });

    const refresh = document.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]');
    expect(refresh).not.toBeNull();
    refresh!.click();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Newly distilled Recall entry");
      expect(document.body.textContent).toContain("9 done");
      expect(document.body.textContent).toContain("13 entries");
    });
    expect(entryRequests).toBe(2);
    expect(statusRequests).toBe(2);
    // A completed refresh reports both requests in the query timeline.
    expect((await queryTimeline()).names).toEqual(["Entries", "Extraction status"]);
  });

  it("shows extraction progress as it lands without a manual refresh", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let statusRequests = 0;
    let entryRequests = 0;
    const json = (body: unknown) =>
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        statusRequests++;
        return json(statusRequests > 1 ? statusFixture(2, 1) : statusFixture(0));
      }
      if (url.includes("/recall/entries?")) {
        entryRequests++;
        if (entryRequests === 1) return json(entryList(false));
        return json(entryList(true));
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    try {
      component = mount(RecallCorpusPanel, { target: document.body });
      await vi.waitFor(() => {
        expect(document.body.textContent).toContain("0 done");
      });

      await vi.advanceTimersByTimeAsync(15_000);

      await vi.waitFor(() => {
        expect(document.body.textContent).toContain("2 done");
        expect(document.body.textContent).toContain("First distilled entry");
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("refetches entries on a later poll when a list load was in flight as the count changed", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let statusRequests = 0;
    let entryRequests = 0;
    const slowEntries: { release: () => void } = { release: () => {} };
    const json = (body: unknown) =>
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        statusRequests++;
        const done = statusRequests > 1 ? 2 : 0;
        return json(statusFixture(done));
      }
      if (url.includes("/recall/entries?")) {
        entryRequests++;
        if (entryRequests === 1) {
          // Snapshot from before extraction wrote its entries.
          await new Promise<void>((resolve) => {
            slowEntries.release = resolve;
          });
          return json(entryList(false));
        }
        return json(entryList(true));
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    try {
      component = mount(RecallCorpusPanel, { target: document.body });
      await vi.waitFor(() => expect(entryRequests).toBe(1));

      // The poll sees the new count while the list load is still running.
      await vi.advanceTimersByTimeAsync(15_000);
      await vi.waitFor(() => expect(statusRequests).toBe(2));
      expect(entryRequests).toBe(1);

      slowEntries.release();
      await vi.advanceTimersByTimeAsync(15_000);
      await vi.waitFor(() => {
        expect(document.body.textContent).toContain("First distilled entry");
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("reloads entries on a poll when the active generation changes with the same count", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let statusRequests = 0;
    let entryRequests = 0;
    const json = (body: unknown) =>
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        statusRequests++;
        const active = statusRequests > 1 ? "generation-new" : "generation-old";
        return json({
          ...statusFixture(3, 1),
          generations: [{ fingerprint: active, state: "active" }],
        });
      }
      if (url.includes("/recall/entries?")) {
        entryRequests++;
        return json(entryList(entryRequests > 1));
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    try {
      component = mount(RecallCorpusPanel, { target: document.body });
      await vi.waitFor(() => expect(entryRequests).toBe(1));
      await vi.advanceTimersByTimeAsync(15_000);
      await vi.waitFor(() => {
        expect(document.body.textContent).toContain("First distilled entry");
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("retries a failed first page of entries on the next poll", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let entryRequests = 0;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/entries?")) {
        entryRequests++;
        if (entryRequests === 1) return new Response("unavailable", { status: 503 });
        return new Response(JSON.stringify(entryList(true)), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    try {
      component = mount(RecallCorpusPanel, { target: document.body });
      await vi.waitFor(() => expect(entryRequests).toBe(1));
      await vi.advanceTimersByTimeAsync(15_000);
      await vi.waitFor(() => {
        expect(document.body.textContent).toContain("First distilled entry");
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("lets a slow status poll finish instead of cancelling it on the next tick", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let statusRequests = 0;
    const slowPoll: { release: () => void } = { release: () => {} };
    const json = (body: unknown) =>
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        statusRequests++;
        if (statusRequests === 2) {
          await new Promise<void>((resolve) => {
            slowPoll.release = resolve;
          });
        }
        return json(statusFixture(statusRequests === 1 ? 0 : 2));
      }
      if (url.includes("/recall/entries?")) return json(entryList(false));
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    try {
      component = mount(RecallCorpusPanel, { target: document.body });
      await vi.waitFor(() => {
        expect(document.body.textContent).toContain("0 done");
      });

      await vi.advanceTimersByTimeAsync(15_000);
      await vi.waitFor(() => expect(statusRequests).toBe(2));
      // The next tick lands while the slow poll is still in flight.
      await vi.advanceTimersByTimeAsync(15_000);
      expect(statusRequests).toBe(2);

      slowPoll.release();
      await vi.waitFor(() => {
        expect(document.body.textContent).toContain("2 done");
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps the previous query timing when a refresh's status request fails", async () => {
    // The clock stands still during the first load, so it measures 0 ms. It
    // jumps by 500 ms while the refresh's entries request is in flight, so a
    // timeline published from that request alone would read 500 ms.
    let nowMs = 1_000;
    vi.spyOn(performance, "now").mockImplementation(() => nowMs);
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let entryRequests = 0;
    let statusRequests = 0;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/entries?")) {
        entryRequests++;
        if (entryRequests > 1) nowMs += 500;
      }
      if (url.includes("/recall/extraction/status")) {
        statusRequests++;
        if (statusRequests > 1) {
          return new Response("extraction status unavailable", { status: 500 });
        }
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });
    // The initial entries load reports itself on its own.
    expect(await queryTimeline()).toEqual({
      names: ["Entries"],
      total: "0 ms",
    });

    document.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]')!.click();
    await vi.waitFor(() => {
      expect(document.querySelector('[role="alert"]')?.textContent).toContain(
        "extraction status unavailable",
      );
    });
    expect(entryRequests).toBe(2);
    expect(statusRequests).toBe(2);
    // The entries request succeeded, but the pair did not: the timeline still
    // shows the earlier standalone load rather than a fresh partial result.
    expect(await queryTimeline()).toEqual({
      names: ["Entries"],
      total: "0 ms",
    });
  });

  it("does not publish a refresh whose entries request a filter change superseded", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let entryRequests = 0;
    let releaseRefreshEntries: (() => void) | undefined;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/entries?")) {
        entryRequests++;
        // Hold the refresh's entries request open until the test releases it.
        if (entryRequests === 2) {
          await new Promise<void>((resolve) => {
            releaseRefreshEntries = resolve;
          });
        }
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });

    document.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]')!.click();
    await vi.waitFor(() => {
      expect(releaseRefreshEntries).toBeDefined();
    });
    // The search change starts its own entries load, which cancels the
    // refresh's copy while the refresh's status request has already applied.
    const search = document.querySelector<HTMLInputElement>(
      'input[placeholder="Search Recall entries…"]',
    )!;
    search.value = "bounded";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain(
        "Ranked search is limited to the first 500 matches.",
      );
    });
    releaseRefreshEntries!();
    await new Promise((resolve) => setTimeout(resolve, 20));

    // The refresh must not pair the search's entries request with its own
    // status request; the search load's standalone timeline stands.
    expect(entryRequests).toBe(3);
    expect(await queryTimeline()).toEqual(expect.objectContaining({ names: ["Entries"] }));
  });

  it("does not let a slow refresh overwrite a newer filter load's timeline", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let entryRequests = 0;
    let statusRequests = 0;
    let releaseRefreshStatus: (() => void) | undefined;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/entries?")) entryRequests++;
      if (url.includes("/recall/extraction/status")) {
        statusRequests++;
        // Hold the refresh's status request open until the test releases it.
        if (statusRequests === 2) {
          await new Promise<void>((resolve) => {
            releaseRefreshStatus = resolve;
          });
        }
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });

    document.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]')!.click();
    // The refresh's entries request applies while its status request waits.
    await vi.waitFor(() => {
      expect(entryRequests).toBe(2);
      expect(releaseRefreshStatus).toBeDefined();
    });
    await new Promise((resolve) => setTimeout(resolve, 20));
    const search = document.querySelector<HTMLInputElement>(
      'input[placeholder="Search Recall entries…"]',
    )!;
    search.value = "bounded";
    search.dispatchEvent(new Event("input", { bubbles: true }));
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain(
        "Ranked search is limited to the first 500 matches.",
      );
    });
    expect((await queryTimeline()).names).toEqual(["Entries"]);
    releaseRefreshStatus!();
    await new Promise((resolve) => setTimeout(resolve, 20));

    // Both refresh requests applied, but the search load overtook the
    // entries request, so the refresh must not replace the newer timeline.
    expect(entryRequests).toBe(3);
    expect((await queryTimeline()).names).toEqual(["Entries"]);
  });

  it("drills into actionable extraction progress and source sessions", async () => {
    const navigate = vi.spyOn(router, "navigateToSession").mockImplementation(() => {});
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("8 done");
    });

    const showProgress = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Show progress",
    );
    expect(showProgress).toBeDefined();
    showProgress!.click();

    await vi.waitFor(() => {
      expect(document.querySelector('table[aria-label="Extraction sessions"]')).not.toBeNull();
      expect(document.body.textContent).toContain("Trace the pending extraction");
      expect(document.body.textContent).toContain("Model response was empty");
      expect(
        Array.from(document.querySelectorAll(".progress-units")).map((cell) =>
          cell.textContent?.replace(/\s+/g, " ").trim(),
        ),
      ).toContain("1 / 4");
      expect(document.body.textContent).toContain("Retry ready");
    });
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("/recall/extraction/progress?limit=50&generation=generation-active"),
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );

    const sessionLink = Array.from(document.querySelectorAll<HTMLAnchorElement>("a")).find(
      (link) => link.textContent?.trim() === "Diagnose the failed extraction",
    );
    expect(sessionLink).toBeDefined();
    sessionLink!.dispatchEvent(
      new MouseEvent("click", {
        bubbles: true,
        cancelable: true,
        button: 0,
      }),
    );
    expect(navigate).toHaveBeenCalledWith("session-failed");

    const failedFilter = Array.from(
      document.querySelectorAll<HTMLButtonElement>('button[role="radio"]'),
    ).find((button) => button.textContent?.trim() === "Failed");
    expect(failedFilter).toBeDefined();
    failedFilter!.click();
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("state=failed"),
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      );
      expect(document.body.textContent).not.toContain("Trace the pending extraction");
    });
  });

  it("keeps progress pages the user loaded when the status poll returns the same generation", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    const progressUrls: string[] = [];
    let statusRequests = 0;
    const row = (id: string, title: string) => ({
      session_id: id,
      generation_fingerprint: "generation-active",
      state: "pending",
      unit_cursor: 0,
      units_total: 3,
      updated_at: "2026-07-23T11:45:00Z",
      session_title: title,
      project: "agentsview",
      agent: "codex",
    });
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) statusRequests++;
      if (url.includes("/recall/extraction/progress")) {
        progressUrls.push(url);
        const second = url.includes("cursor=page-2");
        return new Response(
          JSON.stringify({
            generation_fingerprint: "generation-active",
            progress: second
              ? [row("s2", "Second page session")]
              : [row("s1", "First page session"), ...Array.from({ length: 49 }, (_, i) => row(`f${i}`, `Filler ${i}`))],
            ...(second ? {} : { next_cursor: "page-2" }),
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    const button = (label: string) =>
      Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
        (candidate) => candidate.textContent?.trim() === label,
      );
    try {
      component = mount(RecallCorpusPanel, { target: document.body });
      await vi.waitFor(() => expect(button("Show progress")).toBeDefined());
      button("Show progress")!.click();
      await vi.waitFor(() => expect(button("Load more progress")).toBeDefined());
      button("Load more progress")!.click();
      await vi.waitFor(() => {
        expect(document.body.textContent).toContain("First page session");
        expect(document.body.textContent).toContain("Second page session");
      });
      const requestsBefore = progressUrls.length;
      const statusBefore = statusRequests;

      await vi.advanceTimersByTimeAsync(15_000);
      await tick();

      expect(statusRequests).toBeGreaterThan(statusBefore);
      expect(progressUrls).toHaveLength(requestsBefore);
      expect(document.body.textContent).toContain("Second page session");
    } finally {
      vi.useRealTimers();
    }
  });

  it("refreshes the first page of progress rows on each status poll", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let progressRequests = 0;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/progress")) {
        progressRequests++;
        return new Response(
          JSON.stringify({
            generation_fingerprint: "generation-active",
            progress: [{
              session_id: "s1",
              generation_fingerprint: "generation-active",
              state: "pending",
              unit_cursor: progressRequests,
              units_total: 3,
              updated_at: "2026-07-23T11:45:00Z",
              session_title: "Polled session",
              project: "agentsview",
              agent: "codex",
            }],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    try {
      component = mount(RecallCorpusPanel, { target: document.body });
      await vi.waitFor(() => {
        const show = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
          (candidate) => candidate.textContent?.trim() === "Show progress",
        );
        expect(show).toBeDefined();
        show!.click();
      });
      await vi.waitFor(() => expect(progressRequests).toBe(1));
      await vi.advanceTimersByTimeAsync(15_000);
      await tick();
      await vi.waitFor(() => expect(progressRequests).toBe(2));
    } finally {
      vi.useRealTimers();
    }
  });

  it("returns refresh to idle when pending progress is hidden", async () => {
    const defaultFetch = fetchMock as unknown as (
      input: RequestInfo | URL,
      init?: RequestInit,
    ) => Promise<Response>;
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input).includes("/recall/extraction/progress")) {
        return await new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener(
            "abort",
            () => {
              reject(new DOMException("Aborted", "AbortError"));
            },
            { once: true },
          );
        });
      }
      return defaultFetch(input, init);
    });
    vi.stubGlobal("fetch", fetchMock);

    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("8 done");
    });

    const refresh = document.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]');
    const showProgress = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Show progress",
    );
    expect(refresh).not.toBeNull();
    expect(showProgress).toBeDefined();

    showProgress!.click();
    await vi.waitFor(() => {
      expect(refresh!.disabled).toBe(true);
    });

    const hideProgress = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Hide progress",
    );
    expect(hideProgress).toBeDefined();
    hideProgress!.click();
    await tick();

    expect(refresh!.disabled).toBe(false);
  });

  it("hides extraction progress when the backend does not support it", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        return new Response(
          JSON.stringify({
            configured: false,
            progress_available: false,
            source_runs: [],
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);

    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });

    expect(
      Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
        (button) => button.textContent?.trim() === "Show progress",
      ),
    ).toBeUndefined();
    expect(fetchMock).not.toHaveBeenCalledWith(
      expect.stringContaining("/recall/extraction/progress"),
      expect.anything(),
    );
  });

  it.each([
    { name: "links", serverVersion: null, shown: true },
    { name: "hides", serverVersion: { read_only: true }, shown: false },
  ])("$name Set up Recall on an unconfigured extraction card", async ({ serverVersion, shown }) => {
    sync.serverVersion = serverVersion as typeof sync.serverVersion;
    const navigate = vi.spyOn(router, "navigate").mockImplementation(() => true);
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        return new Response(JSON.stringify({ configured: false, source_runs: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);

    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Recall extraction is not configured.");
    });
    const button = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (item) => item.textContent?.trim() === "Set up Recall",
    );

    expect(button !== undefined).toBe(shown);
    button?.click();
    expect(navigate.mock.calls).toEqual(shown ? [["settings", { panel: "recall" }]] : []);
  });

  it("activates a configured retired generation and retires an abandoned build", async () => {
    const defaultFetch = fetchMock as unknown as (
      input: RequestInfo | URL,
      init?: RequestInit,
    ) => Promise<Response>;
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        return new Response(
          JSON.stringify({
            configured: true,
            management_available: true,
            progress_available: true,
            fingerprint: "generation-building",
            source_runs: ["generation-active"],
            generations: [
              {
                fingerprint: "generation-active",
                state: "active",
                model: "model-a",
                segmenter: "turns-v1",
                created_at: "2026-07-23T10:00:00Z",
                updated_at: "2026-07-23T11:00:00Z",
              },
              {
                fingerprint: "generation-building",
                state: "retired",
                model: "model-b",
                segmenter: "turns-v1",
                created_at: "2026-07-24T10:00:00Z",
                updated_at: "2026-07-24T11:00:00Z",
              },
              {
                fingerprint: "generation-abandoned",
                state: "building",
                model: "model-c",
                segmenter: "turns-v1",
                created_at: "2026-07-22T10:00:00Z",
                updated_at: "2026-07-22T11:00:00Z",
              },
            ],
            stats: {
              pending: 0,
              partial: 0,
              done: 8,
              failed: 0,
              units_done: 20,
              units_total: 20,
              entries: 12,
            },
            eligible_backlog: 0,
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      if (init?.method === "POST") {
        return new Response(null, { status: 204 });
      }
      return defaultFetch(input, init);
    });
    vi.stubGlobal("fetch", fetchMock);

    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("model-b");
    });

    const activate = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Activate",
    );
    expect(activate).toBeDefined();
    activate!.click();
    await tick();

    const confirmActivate = Array.from(
      document.querySelectorAll<HTMLButtonElement>('[role="dialog"] button'),
    ).find((button) => button.textContent?.trim() === "Activate");
    expect(confirmActivate).toBeDefined();
    confirmActivate!.click();
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        "/api/v1/recall/extraction/activate",
        expect.objectContaining({ method: "POST" }),
      );
      expect(document.querySelector('[role="dialog"]')).toBeNull();
    });

    const retire = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Retire",
    );
    expect(retire).toBeDefined();
    retire!.click();
    await tick();

    const confirmRetire = Array.from(
      document.querySelectorAll<HTMLButtonElement>('[role="dialog"] button'),
    ).find((button) => button.textContent?.trim() === "Retire");
    expect(confirmRetire).toBeDefined();
    confirmRetire!.click();
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        "/api/v1/recall/extraction/generations/generation-abandoned/retire",
        expect.objectContaining({ method: "POST" }),
      );
    });
  });

  it("loads the next cursor page and removes the truncation action", async () => {
    component = mount(RecallCorpusPanel, { target: document.body });

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });
    const loadMore = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Load more",
    );
    expect(loadMore).toBeDefined();

    loadMore!.click();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Review the next Recall page");
    });
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("cursor=cursor-2"),
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
    expect(
      Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
        (button) => button.textContent?.trim() === "Load more",
      ),
    ).toBeUndefined();
  });

  it("shows the ranked result cap for searched entries", async () => {
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });
    const search = document.querySelector<HTMLInputElement>(
      'input[placeholder="Search Recall entries…"]',
    );
    expect(search).not.toBeNull();

    search!.value = "bounded";
    search!.dispatchEvent(new Event("input", { bubbles: true }));

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain(
        "Ranked search is limited to the first 500 matches.",
      );
    });
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("q=bounded"),
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
  });

  it("restarts ranked pagination when the corpus changes", async () => {
    const defaultFetch = fetchMock as unknown as (input: RequestInfo | URL) => Promise<Response>;
    let initialPageRequests = 0;
    fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/entries?") && url.includes("cursor=cursor-2")) {
        return new Response(
          JSON.stringify({
            error: "recall corpus changed; restart pagination",
          }),
          {
            status: 409,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      if (url.includes("/recall/entries?")) {
        initialPageRequests++;
        if (initialPageRequests > 1) {
          return new Response(
            JSON.stringify({
              entries: [
                {
                  id: "recall-refreshed",
                  type: "decision",
                  scope: "project",
                  status: "accepted",
                  review_state: "unreviewed_auto",
                  title: "Refreshed Recall results",
                  body: "The browser restarted from the changed corpus.",
                  source_session_id: "session-refreshed",
                  transferable: false,
                  provenance_ok: true,
                  created_at: "2026-07-23T12:00:00Z",
                  updated_at: "2026-07-23T12:00:00Z",
                  evidence: [],
                },
              ],
              trusted_only: false,
            }),
            {
              status: 200,
              headers: { "Content-Type": "application/json" },
            },
          );
        }
      }
      return defaultFetch(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });

    const loadMore = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
      (button) => button.textContent?.trim() === "Load more",
    );
    expect(loadMore).toBeDefined();
    loadMore!.click();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Refreshed Recall results");
    });
    expect(initialPageRequests).toBe(2);
    expect(document.body.textContent).not.toContain("Keep extraction passes bounded");
  });

  it("offers every source run represented in the served corpus", async () => {
    component = mount(RecallCorpusPanel, { target: document.body });

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("active");
    });
    const generationFilter = document.querySelector<HTMLButtonElement>(
      'button[title="Extraction generation"]',
    );
    expect(generationFilter).not.toBeNull();
    generationFilter!.click();
    await tick();

    expect(document.body.textContent).toContain("generation-active");
    expect(document.body.textContent).not.toContain("generation-building");
    expect(document.body.textContent).toContain("generation-retired");
    expect(document.body.textContent).toContain("reconcile-only");
  });

  it("offers review actions only for automatic entries and gates revoked approval", async () => {
    const defaultFetch = fetchMock as unknown as (
      input: RequestInfo | URL,
      init?: RequestInit,
    ) => Promise<Response>;
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input).includes("/recall/entries?")) {
        return new Response(
          JSON.stringify({
            entries: [
              reviewFixture(),
              reviewFixture({
                id: "revoked",
                title: "Revoked Recall entry",
                provenance_ok: false,
              }),
              reviewFixture({
                id: "reviewed",
                title: "Reviewed Recall entry",
                review_state: "human_reviewed",
              }),
            ],
            trusted_only: false,
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      return defaultFetch(input, init);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Reviewed Recall entry");
    });

    for (const title of [
      "Reviewable Recall entry",
      "Revoked Recall entry",
      "Reviewed Recall entry",
    ]) {
      document.querySelector<HTMLButtonElement>(`button[aria-label="Expand ${title}"]`)!.click();
    }
    await tick();

    const approve = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).filter(
      (button) => button.textContent?.trim() === "Approve",
    );
    const archive = Array.from(document.querySelectorAll<HTMLButtonElement>("button")).filter(
      (button) => button.textContent?.trim() === "Archive",
    );
    expect(approve).toHaveLength(2);
    expect(approve.map((button) => button.disabled)).toEqual([false, true]);
    expect(archive).toHaveLength(2);
    expect(archive.every((button) => !button.disabled)).toBe(true);
    expect(document.body.textContent).toContain(
      "You can't approve this entry because its source messages could not be verified.",
    );
    expect(document.body.textContent).toContain("Human approved");
  });

  it("approves one expanded row in place without refetching or scrolling", async () => {
    const defaultFetch = fetchMock as unknown as (
      input: RequestInfo | URL,
      init?: RequestInit,
    ) => Promise<Response>;
    let entryRequests = 0;
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.includes("/recall/entries?")) entryRequests++;
      if (url.endsWith("/recall/entries/recall-1/review")) {
        return new Response(
          JSON.stringify(
            reviewFixture({
              id: "recall-1",
              title: "Keep extraction passes bounded",
              body: "Limit model-backed passes to an explicit session count.",
              review_state: "human_reviewed",
            }),
          ),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      return defaultFetch(input, init);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });
    document.documentElement.scrollTop = 240;
    document
      .querySelector<HTMLButtonElement>(
        'button[aria-label="Expand Keep extraction passes bounded"]',
      )!
      .click();
    await tick();

    Array.from(document.querySelectorAll<HTMLButtonElement>("button"))
      .find((button) => button.textContent?.trim() === "Approve")!
      .click();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Human approved");
    });
    expect(document.body.textContent).toContain(
      "Limit model-backed passes to an explicit session count.",
    );
    expect(document.documentElement.scrollTop).toBe(240);
    expect(entryRequests).toBe(1);
    expect(fetchMock).toHaveBeenCalledWith(
      "/api/v1/recall/entries/recall-1/review",
      expect.objectContaining({
        method: "POST",
        body: JSON.stringify({ action: "approve" }),
      }),
    );
  });

  it("removes an approved row that no longer matches the review filter", async () => {
    const defaultFetch = fetchMock as unknown as (
      input: RequestInfo | URL,
      init?: RequestInit,
    ) => Promise<Response>;
    let entryRequests = 0;
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.includes("/recall/entries?")) entryRequests++;
      if (url.endsWith("/recall/entries/recall-1/review")) {
        return new Response(
          JSON.stringify(
            reviewFixture({
              id: "recall-1",
              title: "Keep extraction passes bounded",
              review_state: "human_reviewed",
            }),
          ),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      return defaultFetch(input, init);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });

    document.querySelector<HTMLButtonElement>('button[title="Review state"]')!.click();
    await tick();
    const unreviewedOption = Array.from(
      document.querySelectorAll<HTMLElement>('[role="option"]'),
    ).find((option) => option.textContent?.trim() === "Unreviewed automatic")!;
    unreviewedOption.dispatchEvent(
      new MouseEvent("mousedown", {
        bubbles: true,
        cancelable: true,
      }),
    );
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("review_state=unreviewed_auto"),
        expect.anything(),
      );
    });
    const requestsBeforeReview = entryRequests;
    document
      .querySelector<HTMLButtonElement>(
        'button[aria-label="Expand Keep extraction passes bounded"]',
      )!
      .click();
    await tick();
    Array.from(document.querySelectorAll<HTMLButtonElement>("button"))
      .find((button) => button.textContent?.trim() === "Approve")!
      .click();

    await vi.waitFor(() => {
      expect(document.body.textContent).not.toContain("Keep extraction passes bounded");
    });
    expect(entryRequests).toBe(requestsBeforeReview);
  });

  it("requests archived entries for the human-rejected review filter", async () => {
    const defaultFetch = fetchMock as unknown as (
      input: RequestInfo | URL,
      init?: RequestInit,
    ) => Promise<Response>;
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.includes("review_state=human_rejected") && url.includes("status=archived")) {
        return new Response(
          JSON.stringify({
            entries: [
              reviewFixture({
                id: "rejected-entry",
                title: "Rejected Recall entry",
                status: "archived",
                review_state: "human_rejected",
              }),
            ],
            trusted_only: false,
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      return defaultFetch(input, init);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });

    document.querySelector<HTMLButtonElement>('button[title="Review state"]')!.click();
    await tick();
    const rejectedOption = Array.from(
      document.querySelectorAll<HTMLElement>('[role="option"]'),
    ).find((option) => option.textContent?.trim() === "Human rejected")!;
    rejectedOption.dispatchEvent(
      new MouseEvent("mousedown", {
        bubbles: true,
        cancelable: true,
      }),
    );

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Rejected Recall entry");
    });
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("review_state=human_rejected"),
      expect.anything(),
    );
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("status=archived"),
      expect.anything(),
    );
  });

  it("archives only after confirmation and removes the accepted row", async () => {
    const defaultFetch = fetchMock as unknown as (
      input: RequestInfo | URL,
      init?: RequestInit,
    ) => Promise<Response>;
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input).endsWith("/recall/entries/recall-1/review")) {
        return new Response(
          JSON.stringify(
            reviewFixture({
              id: "recall-1",
              title: "Keep extraction passes bounded",
              status: "archived",
              review_state: "human_rejected",
            }),
          ),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      return defaultFetch(input, init);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });
    document
      .querySelector<HTMLButtonElement>(
        'button[aria-label="Expand Keep extraction passes bounded"]',
      )!
      .click();
    await tick();
    const archive = () =>
      Array.from(document.querySelectorAll<HTMLButtonElement>("button")).find(
        (button) => button.textContent?.trim() === "Archive",
      )!;

    archive().click();
    await tick();
    expect(document.body.textContent).toContain("Archive Recall entry");
    expect(fetchMock).not.toHaveBeenCalledWith(
      "/api/v1/recall/entries/recall-1/review",
      expect.anything(),
    );
    Array.from(document.querySelectorAll<HTMLButtonElement>("button"))
      .find((button) => button.textContent?.trim() === "Cancel")!
      .click();
    await tick();
    expect(document.body.textContent).not.toContain("Archive Recall entry");

    archive().click();
    await tick();
    const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
    Array.from(dialog.querySelectorAll<HTMLButtonElement>("button"))
      .find((button) => button.textContent?.trim() === "Archive")!
      .click();

    await vi.waitFor(() => {
      expect(document.body.textContent).not.toContain("Keep extraction passes bounded");
    });
    expect(fetchMock).toHaveBeenCalledWith(
      "/api/v1/recall/entries/recall-1/review",
      expect.objectContaining({
        method: "POST",
        body: JSON.stringify({ action: "archive" }),
      }),
    );
  });

  it("keeps a failed decision local and restores both row actions", async () => {
    const defaultFetch = fetchMock as unknown as (
      input: RequestInfo | URL,
      init?: RequestInit,
    ) => Promise<Response>;
    let resolveReview!: (response: Response) => void;
    fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input).endsWith("/recall/entries/recall-1/review")) {
        return await new Promise<Response>((resolve) => {
          resolveReview = resolve;
        });
      }
      return defaultFetch(input, init);
    });
    vi.stubGlobal("fetch", fetchMock);
    component = mount(RecallCorpusPanel, { target: document.body });
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Keep extraction passes bounded");
    });
    document
      .querySelector<HTMLButtonElement>(
        'button[aria-label="Expand Keep extraction passes bounded"]',
      )!
      .click();
    await tick();
    const rowActions = () =>
      Array.from(document.querySelectorAll<HTMLButtonElement>("button")).filter((button) =>
        ["Approve", "Archive"].includes(button.textContent?.trim() ?? ""),
      );
    rowActions()
      .find((button) => button.textContent?.trim() === "Approve")!
      .click();
    await vi.waitFor(() => {
      expect(rowActions().every((button) => button.disabled)).toBe(true);
    });

    resolveReview(
      new Response(
        JSON.stringify({
          error: "recall review conflict",
        }),
        {
          status: 409,
          headers: { "Content-Type": "application/json" },
        },
      ),
    );

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain(
        "Could not review this Recall entry: recall review conflict",
      );
      expect(rowActions().every((button) => !button.disabled)).toBe(true);
    });
    expect(document.body.textContent).toContain("Keep extraction passes bounded");
  });
});
