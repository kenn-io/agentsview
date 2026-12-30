// @vitest-environment jsdom
import { afterEach, describe, expect, it, onTestFinished, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { fireEvent, screen } from "@testing-library/svelte";
import { analytics } from "./lib/stores/analytics.svelte.js";
import { activity } from "./lib/stores/activity.svelte.js";
import { analyticsPageDates } from "./lib/stores/analyticsPageDates.js";
import { insights } from "./lib/stores/insights.svelte.js";
import { messages } from "./lib/stores/messages.svelte.js";
import { pins } from "./lib/stores/pins.svelte.js";
import { router } from "./lib/stores/router.svelte.js";
import { rollingRange } from "./lib/utils/dates.js";
import { sessionTiming } from "./lib/stores/sessionTiming.svelte.js";
import { sessionActivity } from "./lib/stores/sessionActivity.svelte.js";
import { createSessionsStore, sessions } from "./lib/stores/sessions.svelte.js";
import { sidebarIndexRowToSession } from "./lib/stores/sessionRows.js";
import { settings } from "./lib/stores/settings.svelte.js";
import { starred } from "./lib/stores/starred.svelte.js";
import { sync } from "./lib/stores/sync.svelte.js";
import { events } from "./lib/stores/events.svelte.js";
import { codexCloudStatus } from "./lib/stores/codexCloud.svelte.js";
import { ui } from "./lib/stores/ui.svelte.js";
import { usage } from "./lib/stores/usage.svelte.js";
import { yokedDates } from "./lib/stores/yokedDates.svelte.js";
import { remoteChange } from "./lib/stores/remoteChange.svelte.js";
import { stubPendingDesktopSave } from "./lib/test-support/desktop-save.js";
import type { DbMessage as Message } from "./lib/api/generated/index.js";
import { hasVisibleSegments } from "./lib/utils/content-parser.js";
import { PinsService, SessionsService } from "./lib/api/generated/index.js";
import { dismissFlash } from "@kenn-io/kit-ui";
vi.mock("./lib/feature-flags.js", () => ({
  PROJECT_MAPPING_WORKSPACE_ENABLED: true,
}));
// @ts-ignore
import App from "./App.svelte";
import { buildDisplayItems, findUserPromptOrdinal } from "./lib/utils/display-items.js";
import { msg } from "./lib/utils/test-messages.js";
import { requestUrl } from "./lib/test-support/request-url.js";

let component: ReturnType<typeof mount> | undefined;

async function flushEffects() {
  await tick();
  await Promise.resolve();
  await tick();
}

async function selectRelativeRange(days: number) {
  const trigger = document.querySelector<HTMLButtonElement>(".kit-date-range-picker__trigger");
  expect(trigger).not.toBeNull();
  trigger!.click();
  await flushEffects();

  const preset = [...document.querySelectorAll<HTMLButtonElement>("button")].find(
    (button) => button.textContent?.trim() === `${days}d`,
  );
  expect(preset).not.toBeUndefined();
  preset!.click();
  await flushEffects();
}

it("opens a copied message link with its target hidden by saved filters", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
    sessions.activeSessionId = id;
  });
  onTestFinished(() => {
    ui.showAllBlocks();
    ui.setTranscriptMode("normal");
  });
  const makeMessage = (ordinal: number, role: string): Message => ({
    id: ordinal + 1,
    session_id: "session-1",
    ordinal,
    role,
    content: `msg ${ordinal}`,
    content_length: 5,
    timestamp: "2026-01-01T00:00:00Z",
    has_thinking: false,
    thinking_text: "",
    has_tool_use: false,
    model: "",
    context_tokens: 0,
    output_tokens: 0,
    has_context_tokens: false,
    has_output_tokens: false,
    is_system: false,
  });
  const linked = makeMessage(1, "assistant");
  ui.setBlockVisible("assistant", false);
  ui.setBlockVisible("thinking", false);
  ui.setTranscriptMode("focused");
  sessions.activeSessionId = "session-1";
  router.route = "sessions";
  router.sessionId = "session-1";
  component = mount(App, { target: document.body });
  await flushEffects();
  messages.loading = true;
  window.history.replaceState(null, "", "/sessions/session-1?msg=1");
  window.dispatchEvent(new PopStateEvent("popstate"));
  await flushEffects();
  sessions.activeSessionId = "session-1";
  messages.sessionId = "session-1";
  messages.messages = [makeMessage(0, "user"), linked, makeMessage(2, "user")];
  messages.loading = false;
  await vi.waitFor(() => expect(ui.selectedOrdinal).toBe(1));
  expect(ui.linkedMessage).toEqual({ sessionId: "session-1", ordinal: 1 });
  expect(ui.isBlockVisible("assistant")).toBe(false);
  expect(ui.isBlockVisible("thinking")).toBe(false);
  expect(ui.transcriptMode).toBe("focused");
  expect(router.params.msg).toBe("1");
  ui.toggleBlock("assistant");
  expect(ui.linkedMessage).toBeNull();
  const scroll = vi.spyOn(ui, "scrollToOrdinal");
  router.replaceParams({ ...router.params, project: "other" });
  await flushEffects();
  expect(ui.linkedMessage).toBeNull();
  expect(scroll).not.toHaveBeenCalled();
  router.replaceParams({ ...router.params, call: "0", tool_use_id: "call-1" });
  await flushEffects();
  expect(scroll).toHaveBeenCalledWith(1, "session-1", { index: 0, toolUseId: "call-1" });
});

it("keeps a running publish on screen when the desktop menu asks for About", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  onTestFinished(() => {
    ui.publishPending = false;
    ui.activeModal = null;
  });
  component = mount(App, { target: document.body });
  await flushEffects();
  ui.activeModal = "publish";
  await flushEffects();
  ui.publishPending = true;
  window.dispatchEvent(new Event("show-about"));
  expect(ui.activeModal).toBe("publish");

  ui.publishPending = false;
  window.dispatchEvent(new Event("show-about"));
  expect(ui.activeModal).toBe("about");
});

it("selects the final ordinal for msg=last only after the target session loads", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(sessions, "navigateToSession").mockResolvedValue();
  onTestFinished(() => messages.clear());
  router.navigateToSession("s1", { msg: "last" });
  sessions.activeSessionId = "s1";
  messages.sessionId = "previous";
  messages.messages = [msg({ session_id: "previous", ordinal: 7 })];
  component = mount(App, { target: document.body });
  await flushEffects();
  expect(ui.selectedOrdinal).toBeNull();

  messages.sessionId = "s1";
  messages.loading = true;
  messages.messageCount = 1000;
  messages.messages = Array.from({ length: 1000 }, (_, ordinal) => msg({ id: ordinal, ordinal }));
  await flushEffects();
  expect(ui.selectedOrdinal).toBeNull();

  messages.loadError = "page two failed";
  messages.loading = false;
  await flushEffects();
  expect(ui.selectedOrdinal).toBeNull();
  expect(ui.pendingScrollOrdinal).not.toBeNull();

  // Retrying the failed load replaces the partial transcript with the full one.
  messages.loading = true;
  messages.loadError = null;
  await flushEffects();
  messages.messages = Array.from({ length: 1500 }, (_, ordinal) => msg({ id: ordinal, ordinal }));
  messages.messageCount = 1500;
  messages.historyComplete = true;
  messages.loading = false;
  await flushEffects();
  expect(ui.selectedOrdinal).toBe(1499);
});

it("reveals the final ordinal for msg=last from a newest window with a saved filter", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(sessions, "navigateToSession").mockResolvedValue();
  onTestFinished(() => {
    messages.clear();
    ui.showAllBlocks();
  });
  ui.setBlockVisible("assistant", false);
  router.navigateToSession("s1", { msg: "last" });
  sessions.activeSessionId = "s1";
  messages.sessionId = "s1";
  messages.messages = [msg({ ordinal: 4500 }), msg({ id: 2, ordinal: 5499, role: "assistant" })];
  messages.historyComplete = false;
  messages.hasOlder = true;
  component = mount(App, { target: document.body });
  await flushEffects();
  expect(ui.selectedOrdinal).toBe(5499);
  expect(ui.isBlockVisible("assistant")).toBe(false);
  expect(ui.linkedMessage).toEqual({ sessionId: "s1", ordinal: 5499 });
});

it("keeps a jump into another session until that session loads", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(sessions, "navigateToSession").mockResolvedValue();
  onTestFinished(() => messages.clear());
  router.navigateToSession("previous");
  sessions.activeSessionId = "previous";
  messages.sessionId = "previous";
  messages.messages = [msg({ session_id: "previous", ordinal: 1 })];
  component = mount(App, { target: document.body });
  await flushEffects();

  router.navigateToSession("s1");
  ui.scrollToOrdinal(1, "s1");
  await flushEffects();
  expect(ui.pendingScrollOrdinal).toBe(1);

  sessions.activeSessionId = "s1";
  messages.sessionId = "s1";
  messages.messages = [msg({ session_id: "s1", ordinal: 1 })];
  await vi.waitFor(() => expect(ui.pendingScrollOrdinal).toBeNull());
  expect(ui.selectedOrdinal).toBe(1);
});

it("cancels a pending last-message link when its URL parameter disappears", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(sessions, "navigateToSession").mockResolvedValue();
  onTestFinished(() => messages.clear());
  router.navigateToSession("s1", { msg: "last" });
  sessions.activeSessionId = "s1";
  messages.sessionId = "s1";
  messages.loading = true;
  component = mount(App, { target: document.body });
  await flushEffects();
  expect(ui.selectedOrdinal).toBeNull();

  window.history.replaceState(null, "", "/sessions/s1");
  window.dispatchEvent(new PopStateEvent("popstate"));
  await flushEffects();
  messages.messages = [msg({ ordinal: 0 }), msg({ id: 2, ordinal: 1 })];
  messages.historyComplete = true;
  messages.loading = false;
  await flushEffects();
  expect(ui.selectedOrdinal).toBeNull();
});

it("ignores a malformed message ordinal", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  router.route = "sessions";
  router.sessionId = "session-1";
  router.params = { msg: "3abc" };
  sessions.activeSessionId = "session-1";
  component = mount(App, { target: document.body });
  await flushEffects();
  expect(ui.linkedMessage).toBeNull();
  expect(ui.pendingScrollOrdinal).toBeNull();
});

function stubAppDependencies() {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.spyOn(settings, "load").mockResolvedValue();
  vi.spyOn(starred, "load").mockResolvedValue();
  vi.spyOn(sync, "loadStatus").mockResolvedValue();
  vi.spyOn(sync, "loadStats").mockResolvedValue();
  vi.spyOn(sync, "loadVersion").mockResolvedValue();
  vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
  vi.spyOn(sync, "startPolling").mockImplementation(() => {});
  vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
  vi.spyOn(sync, "watchSession").mockResolvedValue(false);
  vi.spyOn(sessions, "loadProjects").mockResolvedValue();
  vi.spyOn(sessions, "loadAgents").mockResolvedValue();
  vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
  vi.spyOn(sessions, "loadChildSessions").mockResolvedValue(true);
  vi.spyOn(messages, "loadSession").mockResolvedValue(true);
  vi.spyOn(sessionTiming, "load").mockResolvedValue();
  vi.spyOn(pins, "loadForSession").mockResolvedValue();
  vi.spyOn(analytics, "fetchAll").mockResolvedValue();
  vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
  vi.spyOn(insights, "load").mockResolvedValue();
  vi.spyOn(usage, "fetchAll").mockResolvedValue();
}

afterEach(() => {
  if (component) {
    unmount(component);
    component = undefined;
  }
  remoteChange.pending = false;
  sync.serverVersion = null;
  sessions.sessions = [];
  events.setAvailable(false);
  vi.restoreAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  document.body.innerHTML = "";
  localStorage.clear();
  window.history.replaceState(null, "", "/");
  router.route = "sessions";
  router.params = {};
  router.sessionId = null;
  router.isRootPath = false;
  sessions.activeSessionId = null;
  sessions.archiveEmpty = false;
  sessions.filters.date = "";
  sessions.filters.dateFrom = "";
  sessions.filters.dateTo = "";
  sessions.filters.includeOneShot = true;
  sessions.filters.includeAutomated = false;
  starred.filterOnly = false;
  sessions.initFromParams({});
  sessions.filters.project = "";
  analytics.applyRollingWindow(365);
  usage.isPinned = false;
  usage.windowDays = 30;
  usage.from = "";
  usage.to = "";
  analyticsPageDates.clear();
  yokedDates.setEnabled(false);
  ui.clearScrollState();
  settings.needsAuth = false;
  settings.loaded = false;
  settings.readOnly = false;
  settings.error = null;
  sync.serverVersion = null;
  settings.saveError = null;
  dismissFlash();
});

it("keeps labeled sessions before the dashboard's first day for a date_to link", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  window.history.replaceState(null, "", "/sessions?label=bug&date_to=2026-12-10");
  router.params = { label: "bug", date_to: "2026-12-10" };
  component = mount(App, { target: document.body });
  await flushEffects();
  sync.stats = {
    session_count: 1,
    message_count: 5,
    project_count: 1,
    machine_count: 1,
    earliest_session: "2026-12-05T12:00:00Z",
  };
  await flushEffects();
  sync.stats = null;
  expect(sessions.filters.dateFrom).toBe("");
  expect(sessions.filters.dateTo).toBe("2026-12-10");
});

it("loads startup stats with one-shot and automated sessions when both are included", async () => {
  stubAppDependencies();
  router.route = "settings";
  sessions.filters.includeOneShot = true;
  sessions.filters.includeAutomated = true;
  component = mount(App, { target: document.body });
  await flushEffects();
  expect(sync.loadStats).toHaveBeenCalledWith({ include_one_shot: true, include_automated: true });
});

it("shows settings save errors through the app shell", async () => {
  stubAppDependencies();
  router.route = "settings";
  settings.saveError = "settings endpoint unavailable";
  component = mount(App, { target: document.body });
  await flushEffects();

  const flash = document.body.querySelector<HTMLElement>(
    '.kit-flash-banner[data-kit-tone="danger"]',
  );
  expect(flash).not.toBeNull();
  expect(flash?.textContent).toContain("settings endpoint unavailable");
});

it("keeps the first analytics range for a window_days=90 deep link", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-06-20T12:00:00"));
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  sessions.loading = true;
  window.history.replaceState(null, "", "/sessions?window_days=90");
  router.route = "sessions";
  router.params = { window_days: "90" };
  router.isRootPath = false;
  const ranges: string[][] = [];
  vi.mocked(analytics.fetchAll).mockImplementation(async () => {
    ranges.push([analytics.from, analytics.to]);
  });
  component = mount(App, { target: document.body });
  await flushEffects();
  expect(analytics.fetchAll).not.toHaveBeenCalled();
  sessions.loading = false;
  await flushEffects();
  await vi.advanceTimersByTimeAsync(0);
  await flushEffects();
  expect(ranges).toHaveLength(1);
  expect(ranges[0]).toEqual(["2026-03-23", "2026-06-20"]);
  expect(analytics.windowDays).toBe(90);
});

it("preserves msg and deep-link params on an open session across midnight refresh", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(new Date("2026-06-10T23:55:00"));
  stubAppDependencies();
  vi.spyOn(SessionsService, "getApiV1SessionsSidebarIndex").mockResolvedValue({
    sessions: [],
    total: 0,
  });
  const initialParams = {
    window_days: "7",
    date_from: "2026-06-04",
    date_to: "2026-06-10",
    msg: "12",
    call: "1",
    tool_use_id: "tu_1",
    rev: "2",
    fp: "abc",
  };
  window.history.replaceState(
    null,
    "",
    "/sessions/session-1?window_days=7&date_from=2026-06-04&date_to=2026-06-10&msg=12&call=1&tool_use_id=tu_1&rev=2&fp=abc",
  );
  router.route = "sessions";
  router.sessionId = "session-1";
  router.params = { ...initialParams };
  router.isRootPath = false;
  sessions.activeSessionId = "session-1";
  sessions.applyPanelDateFilters({ date_from: "2026-06-04", date_to: "2026-06-10" }, 7);

  component = mount(App, { target: document.body });
  await flushEffects();

  vi.setSystemTime(new Date("2026-06-11T00:05:00"));
  await sessions.load();
  await flushEffects();

  expect(router.params).toMatchObject({
    window_days: "7",
    date_from: "2026-06-05",
    date_to: "2026-06-11",
    msg: "12",
    call: "1",
    tool_use_id: "tu_1",
    rev: "2",
    fp: "abc",
  });
  const qs = new URLSearchParams(window.location.search);
  expect(qs.get("msg")).toBe("12");
  expect(qs.get("call")).toBe("1");
  expect(qs.get("tool_use_id")).toBe("tu_1");
  expect(qs.get("rev")).toBe("2");
  expect(qs.get("fp")).toBe("abc");
  expect(qs.get("date_from")).toBe("2026-06-05");
  expect(qs.get("date_to")).toBe("2026-06-11");
});

function mockAnalyticsPanels() {
  for (const panel of [
    "Summary",
    "Projects",
    "SessionShape",
    "Velocity",
    "Tools",
    "Skills",
    "TopSessions",
    "Signals",
  ] as const) {
    vi.spyOn(analytics, `fetch${panel}`).mockResolvedValue("ok");
  }
}

describe("App Recall availability", () => {
  it("opens Generated insights without querying the corpus on a read-only backend", async () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    const fetchSpy = vi.fn(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes("/recall/extraction/status")) {
        return new Response(JSON.stringify({ configured: false }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.includes("/api/v1/insights")) {
        return new Response(JSON.stringify({ insights: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({ entries: [] }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });
    vi.stubGlobal("fetch", fetchSpy);
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();

    sync.serverVersion = {
      api_version: 1,
      data_version: 1,
      session_stats_available: false,
      friction_available: false,
      friction_build_allowed: false,
      insight_generation_available: false,
      kata_available: false,
      version: "dev",
      commit: "unknown",
      build_date: "",
      read_only: true,
    };
    router.route = "recall";

    component = mount(App, { target: document.body });
    await flushEffects();

    expect(document.body.textContent).toContain("Generated insights");
    expect(fetchSpy.mock.calls.some(([input]) => requestUrl(input).includes("/recall/"))).toBe(
      false,
    );
  });
});

describe("saved remote API version", () => {
  it("keeps a linked reveal when the remote version arrives after the scroll", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    localStorage.setItem("agentsview-server-url", "https://example.org");
    ui.showAllBlocks();
    ui.setBlockVisible("assistant", false);
    onTestFinished(() => ui.showAllBlocks());
    const makeMessage = (ordinal: number, role: string): Message => ({
      id: ordinal + 1,
      session_id: "session-1",
      ordinal,
      role,
      content: `msg ${ordinal}`,
      content_length: 5,
      timestamp: "2026-01-01T00:00:00Z",
      has_thinking: false,
      thinking_text: "",
      has_tool_use: false,
      model: "",
      context_tokens: 0,
      output_tokens: 0,
      has_context_tokens: false,
      has_output_tokens: false,
      is_system: false,
    });
    sync.serverVersion = null;
    router.route = "sessions";
    router.sessionId = "session-1";
    router.params = { msg: "1" };
    sessions.activeSessionId = "session-1";
    component = mount(App, { target: document.body });
    messages.sessionId = "session-1";
    messages.messages = [
      makeMessage(0, "user"),
      makeMessage(1, "assistant"),
      makeMessage(2, "user"),
    ];
    messages.loading = false;
    await vi.waitFor(() => expect(ui.selectedOrdinal).toBe(1));
    expect(ui.linkedMessage).toEqual({ sessionId: "session-1", ordinal: 1 });
    await vi.waitFor(() => expect(ui.pendingScrollOrdinal).toBeNull());
    sync.serverVersion = {
      api_version: 28,
      build_date: "",
      version: "test",
      commit: "",
      data_version: 1,
      friction_available: false,
      friction_build_allowed: false,
      insight_generation_available: false,
      kata_available: false,
      session_stats_available: false,
    };
    await flushEffects();
    expect(ui.linkedMessage).toEqual({ sessionId: "session-1", ordinal: 1 });
    expect(ui.selectedOrdinal).toBe(1);
  });

  function mountRemoteSession(apiVersion: number) {
    stubAppDependencies();
    vi.mocked(sync.watchSession).mockRestore();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "refreshActiveSession").mockResolvedValue(true);
    sessions.sessions = [
      {
        id: "session-1",
        project: "proj-a",
        machine: "local",
        agent: "claude",
        first_message: "hello",
        started_at: "2026-02-20T12:30:00Z",
        ended_at: "2026-02-20T12:31:00Z",
        message_count: 2,
        user_message_count: 1,
        created_at: "2026-02-20T12:30:00Z",
      } as unknown as (typeof sessions.sessions)[number],
    ];
    const requests: unknown[] = [];
    vi.stubGlobal(
      "SharedWorker",
      class {
        port = {
          onmessage: null,
          postMessage: (value: unknown) => requests.push(value),
          start() {},
          close() {},
        };
      },
    );
    const fetchSpy = vi.fn(
      async (_input: RequestInfo | URL) =>
        new Response("[]", { headers: { "Content-Type": "application/json" } }),
    );
    vi.stubGlobal("fetch", fetchSpy);
    localStorage.setItem("agentsview-server-url", "https://remote.example.test");
    sync.serverVersion = {
      api_version: apiVersion,
      build_date: "",
      version: "test",
      commit: "test",
      data_version: 1,
      friction_available: false,
      friction_build_allowed: false,
      insight_generation_available: false,
      kata_available: false,
      session_stats_available: false,
    };
    events.setAvailable(true);
    router.route = "sessions";
    router.sessionId = "session-1";
    sessions.activeSessionId = "session-1";
    component = mount(App, { target: document.body });
    return { requests, fetchSpy };
  }

  const notice =
    "Sessions won't update live: this server runs API 27. Upgrade it to API 28, or reload to see new messages.";

  it("keeps the archive live on API 27 and warns that the session won't update", async () => {
    const { requests } = mountRemoteSession(27);
    await vi.waitFor(() =>
      expect(document.querySelector(".session-live-notice")?.textContent?.trim()).toBe(notice),
    );
    expect(requests).toContainEqual(expect.objectContaining({ session: undefined }));
    expect(requests).not.toContainEqual(expect.objectContaining({ session: "session-1" }));
  });

  it("watches the selected session on API 28 without the notice", async () => {
    const { requests } = mountRemoteSession(28);
    try {
      await vi.waitFor(() =>
        expect(requests).toContainEqual(expect.objectContaining({ session: "session-1" })),
      );
      expect(document.querySelector(".session-live-notice")).toBeNull();
    } finally {
      sync.unwatchSession();
    }
  });
});

describe("App session URL date state", () => {
  it("drops a reused reply ID when the open transcript changes revision", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.mocked(pins.loadForSession).mockRestore();
    onTestFinished(() => {
      messages.clear();
      pins.clearSession();
    });
    const question = { id: 1, session_id: "s1", message_id: 25, ordinal: 0, created_at: "" };
    const reply = { ...question, id: 2, message_id: 26, ordinal: 1 };
    vi.spyOn(PinsService, "getApiV1SessionsByIdPins")
      .mockResolvedValueOnce({ pins: [question, reply] })
      .mockResolvedValue({ pins: [question] });
    router.navigateToSession("s1");
    sessions.activeSessionId = "s1";
    messages.sessionId = "s1";
    messages.loadedRevision = "branch-a";
    messages.messages = [
      msg({ id: 26, ordinal: 1, role: "assistant", content: "Approved with backup." }),
    ];
    component = mount(App, { target: document.body });
    await flushEffects();
    expect(pins.isPinned(26)).toBe(true);

    messages.loadedRevision = "branch-b";
    messages.messages = [
      msg({ id: 26, ordinal: 1, role: "assistant", content: "Hold for a review." }),
    ];
    await flushEffects();
    expect(pins.isPinned(26)).toBe(false);
    expect(pins.isPinned(25)).toBe(true);
  });

  it("does not acknowledge a failed activity refresh", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(messages, "reload").mockResolvedValue(true);
    vi.spyOn(sessions, "refreshActiveSession").mockResolvedValue(true);
    const activityReload = vi
      .spyOn(sessionActivity, "reload")
      .mockResolvedValueOnce(false)
      .mockResolvedValueOnce(true);
    router.route = "sessions";
    router.isRootPath = false;
    router.sessionId = "session-1";
    sessions.activeSessionId = "session-1";
    component = mount(App, { target: document.body });
    await flushEffects();
    ui.vitalsOpen = true;
    const refresh = vi.mocked(sync.watchSession).mock.calls[0]![1];
    expect(await refresh()).toBe(false);
    expect(await refresh()).toBe(true);
    expect(activityReload).toHaveBeenCalledTimes(2);
    ui.vitalsOpen = false;
  });

  it.each(["selection change", "selection cleared", "route exit", "unmount"])(
    "ignores an old watch's children fallback after %s",
    async (change) => {
      stubAppDependencies();
      vi.spyOn(sessions, "load").mockResolvedValue();
      vi.spyOn(sessions, "navigateToSession").mockResolvedValue();
      const ready = Promise.withResolvers<boolean>();
      vi.mocked(sync.watchSession).mockReturnValueOnce(ready.promise);
      router.route = "sessions";
      router.isRootPath = false;
      router.sessionId = "session-1";
      sessions.activeSessionId = "session-1";
      component = mount(App, { target: document.body });
      await flushEffects();
      expect(sync.watchSession).toHaveBeenCalledWith(
        "session-1",
        expect.any(Function),
        expect.any(Function),
      );
      expect(sessions.loadChildSessions).not.toHaveBeenCalled();

      if (change === "selection change") {
        sessions.activeSessionId = "session-2";
      } else if (change === "selection cleared") {
        sessions.activeSessionId = null;
      } else if (change === "route exit") {
        router.navigate("usage");
      } else {
        await unmount(component);
        component = undefined;
      }
      await flushEffects();
      vi.mocked(sessions.loadChildSessions).mockClear();

      ready.resolve(false);
      await flushEffects();
      expect(sessions.loadChildSessions).not.toHaveBeenCalled();
    },
  );

  it("requests children once when the session watch becomes ready on open", async () => {
    stubAppDependencies();
    vi.mocked(sync.watchSession).mockRestore();
    vi.mocked(sessions.loadChildSessions).mockRestore();
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "navigateToSession").mockResolvedValue();
    vi.spyOn(sessions, "refreshActiveSession").mockResolvedValue(true);
    vi.spyOn(messages, "reload").mockResolvedValue(true);
    let port!: {
      onmessage: ((event: MessageEvent) => void) | null;
      postMessage: ReturnType<typeof vi.fn>;
      start: () => void;
    };
    class Worker {
      port = { onmessage: null, postMessage: vi.fn(), start() {}, close() {} };
      constructor() {
        port = this.port;
      }
    }
    vi.stubGlobal("SharedWorker", Worker);
    const fetchSpy = vi.fn(
      async (_input: RequestInfo | URL) =>
        new Response("[]", { headers: { "Content-Type": "application/json" } }),
    );
    vi.stubGlobal("fetch", fetchSpy);
    router.route = "sessions";
    router.isRootPath = false;
    router.sessionId = "session-1";
    sessions.activeSessionId = "session-1";
    try {
      component = mount(App, { target: document.body });
      await flushEffects();
      expect(port.postMessage).toHaveBeenCalledWith(
        expect.objectContaining({ session: "session-1" }),
      );
      port.onmessage?.(
        new MessageEvent("message", { data: { type: "session_ready", data: "session-1" } }),
      );
      await vi.waitFor(() =>
        expect(
          fetchSpy.mock.calls.some(([input]) =>
            requestUrl(input).endsWith("/api/v1/sessions/session-1/children"),
          ),
        ).toBe(true),
      );
      await flushEffects();
      const childrenRequests = fetchSpy.mock.calls.filter(([input]) =>
        requestUrl(input).endsWith("/api/v1/sessions/session-1/children"),
      );
      expect(childrenRequests).toHaveLength(1);
    } finally {
      sync.unwatchSession();
    }
  });

  it("cancels session reads on route exit and restarts an incomplete load on return", async () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    const ready = Promise.resolve(false);
    vi.spyOn(sync, "watchSession").mockReturnValue(ready);
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(sessions, "loadChildSessions").mockResolvedValue(true);
    const cancelRouteReads = vi.spyOn(sessions, "cancelRouteReads");
    const loadMessages = vi.spyOn(messages, "loadSession").mockResolvedValue(true);
    const cancelMessages = vi.spyOn(messages, "cancelInFlight");
    vi.spyOn(sessionTiming, "load").mockResolvedValue();
    vi.spyOn(pins, "loadForSession").mockResolvedValue();
    vi.spyOn(usage, "fetchAll").mockResolvedValue();

    router.route = "sessions";
    router.sessionId = "session-1";
    sessions.activeSessionId = "session-1";
    component = mount(App, { target: document.body });
    await flushEffects();

    expect(loadMessages).toHaveBeenCalledWith("session-1", ready);
    router.navigate("usage");
    await flushEffects();
    expect(cancelRouteReads).toHaveBeenCalled();
    expect(cancelMessages).toHaveBeenCalled();

    router.navigateToSession("session-1");
    await flushEffects();
    expect(loadMessages).toHaveBeenCalledTimes(2);
  });

  it("retries missing metadata when returning to the same session", async () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sync, "watchSession").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(sessions, "loadChildSessions").mockResolvedValue(true);
    vi.spyOn(messages, "loadSession").mockResolvedValue(true);
    vi.spyOn(sessionTiming, "load").mockResolvedValue();
    vi.spyOn(pins, "loadForSession").mockResolvedValue();
    vi.spyOn(usage, "fetchAll").mockResolvedValue();
    const navigateToSession = vi.spyOn(sessions, "navigateToSession").mockResolvedValue();

    sessions.sessions = [];
    sessions.activeSessionId = "session-1";
    router.route = "sessions";
    router.sessionId = "session-1";
    component = mount(App, { target: document.body });
    await flushEffects();
    expect(navigateToSession).toHaveBeenCalledTimes(1);

    router.navigate("usage");
    await flushEffects();
    router.navigateToSession("session-1");
    await flushEffects();

    expect(navigateToSession).toHaveBeenCalledTimes(2);
  });

  it("clears a stale active session entering /sessions from a non-session page (#1190)", async () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sync, "watchSession").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(sessions, "loadChildSessions").mockResolvedValue(true);
    vi.spyOn(messages, "loadSession").mockResolvedValue(true);
    vi.spyOn(sessionTiming, "load").mockResolvedValue();
    vi.spyOn(pins, "loadForSession").mockResolvedValue();
    vi.spyOn(usage, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "navigateToSession").mockResolvedValue();

    router.route = "sessions";
    router.sessionId = "session-1";
    sessions.activeSessionId = "session-1";
    component = mount(App, { target: document.body });
    await flushEffects();

    // Leave for a non-session page: the URL drops the session id but the
    // deselect guard only clears on the sessions route, so the active
    // session is intentionally preserved here.
    router.navigate("usage");
    await flushEffects();
    expect(sessions.activeSessionId).toBe("session-1");

    // Enter the bare sessions list. The session id stays null across this
    // transition, so a session-id-only dependency would not rerun; tracking
    // the route makes the effect fire and clear the stale selection.
    router.navigate("sessions");
    await flushEffects();
    expect(sessions.activeSessionId).toBeNull();
  });

  it("keeps route-first search scroll intent when entering the sessions route", async () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sync, "watchSession").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(sessions, "loadChildSessions").mockResolvedValue(true);
    vi.spyOn(messages, "loadSession").mockResolvedValue(true);
    vi.spyOn(sessionTiming, "load").mockResolvedValue();
    vi.spyOn(pins, "loadForSession").mockResolvedValue();
    vi.spyOn(usage, "fetchAll").mockResolvedValue();
    const navigateToSession = vi.spyOn(sessions, "navigateToSession").mockResolvedValue();

    router.route = "usage";
    component = mount(App, { target: document.body });
    await flushEffects();

    // Route-first search activation: URL and scroll intent are queued
    // before the deep-link effect selects the target session.
    router.navigateToSession("session-2");
    ui.scrollToOrdinal(7, "session-2");
    await flushEffects();

    expect(navigateToSession).toHaveBeenCalledWith("session-2");
    expect(ui.pendingScrollOrdinal).toBe(7);
    expect(ui.pendingScrollSession).toBe("session-2");
  });

  it("clears stale route-first scroll intent when the user selects another session", async () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sync, "watchSession").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(sessions, "loadChildSessions").mockResolvedValue(true);
    vi.spyOn(messages, "loadSession").mockResolvedValue(true);
    vi.spyOn(sessionTiming, "load").mockResolvedValue();
    vi.spyOn(pins, "loadForSession").mockResolvedValue();
    vi.spyOn(usage, "fetchAll").mockResolvedValue();
    vi.spyOn(sessions, "navigateToSession").mockResolvedValue();

    router.route = "sessions";
    component = mount(App, { target: document.body });
    await flushEffects();

    // Route-first navigation to B queues its scroll intent; B's
    // hydration never lands (mocked), so the URL still names B when
    // the user selects C from the sidebar.
    router.navigateToSession("session-b");
    ui.scrollToOrdinal(7, "session-b");
    await flushEffects();
    expect(ui.pendingScrollOrdinal).toBe(7);

    sessions.activeSessionId = "session-c";
    await flushEffects();

    expect(ui.pendingScrollOrdinal).toBeNull();
    expect(ui.pendingScrollSession).toBeNull();
  });

  it("rehydrates the routed session when a sidebar rebuild drops its row", async () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sync, "watchSession").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(sessions, "loadChildSessions").mockResolvedValue(true);
    vi.spyOn(messages, "loadSession").mockResolvedValue(true);
    vi.spyOn(sessionTiming, "load").mockResolvedValue();
    vi.spyOn(pins, "loadForSession").mockResolvedValue();
    vi.spyOn(usage, "fetchAll").mockResolvedValue();
    const navigateToSession = vi.spyOn(sessions, "navigateToSession").mockResolvedValue();

    sessions.sessions = [
      {
        compaction_count: 0,
        consecutive_failure_max: 0,
        edit_churn_count: 0,
        ended_with_role: "",
        final_failure_streak: 0,
        mid_task_compaction_count: 0,
        outcome: "",
        outcome_confidence: "",
        secret_leak_count: 0,
        tool_failure_signal_count: 0,
        tool_retry_count: 0,
        id: "session-1",
        project: "proj-a",
        machine: "local",
        agent: "claude",
        first_message: "hello",
        started_at: "2026-02-20T12:30:00Z",
        ended_at: "2026-02-20T12:31:00Z",
        message_count: 2,
        user_message_count: 1,
        total_output_tokens: 0,
        peak_context_tokens: 0,
        has_total_output_tokens: false,
        has_peak_context_tokens: false,
        is_automated: false,
        is_teammate: false,
        is_index_only: false,
        created_at: "2026-02-20T12:30:00Z",
      } as unknown as (typeof sessions.sessions)[number],
    ];
    sessions.activeSessionId = "session-1";
    router.route = "sessions";
    router.sessionId = "session-1";
    component = mount(App, { target: document.body });
    await flushEffects();
    expect(navigateToSession).not.toHaveBeenCalled();

    sessions.sessions = [];
    await flushEffects();

    expect(navigateToSession).toHaveBeenCalledWith("session-1");
  });

  it("renders the Data page shell for the data route", async () => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sync, "watchSession").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});

    router.route = "data";
    component = mount(App, { target: document.body });
    await flushEffects();

    const dataPage = document.querySelector(".data-page");
    expect(dataPage).not.toBeNull();
    expect(dataPage?.querySelector("h2")?.textContent).toBe("Projects");
  });

  it("carries rolling intent into the sessions URL write-back", async () => {
    component = mount(App, { target: document.body });
    await tick();
    // Simulates a rolling window restored from localStorage (or applied
    // from a panel): the URL write-back must include window_days, or the
    // next route initialization re-reads the concrete dates as an
    // explicit fixed range and the rolling intent is lost after one
    // reload.
    sessions.applyPanelDateFilters({ date_from: "2026-03-10", date_to: "2026-04-08" }, 30);
    await tick();
    await tick();
    expect(router.params["window_days"]).toBe("30");
    // The route round-trip rematerializes the window against the current
    // date — the intent surviving is the contract, not the exact bounds.
    const range = rollingRange(30);
    expect(router.params["date_from"]).toBe(range.from);
    expect(router.params["date_to"]).toBe(range.to);
  });
});

it("dismisses the undo popup without restoring", async () => {
  stubAppDependencies();
  vi.spyOn(sessions, "load").mockResolvedValue();
  const restore = vi.spyOn(sessions, "restoreRecentlyDeleted");
  sessions.recentlyDeleted = [{ key: 1, ids: ["gone"], timer: setTimeout(() => {}, 0) }];
  onTestFinished(() => sessions.clearRecentlyDeleted());
  component = mount(App, { target: document.body });
  await flushEffects();
  document.querySelector<HTMLButtonElement>('.undo-toast button[aria-label="Dismiss"]')!.click();
  await flushEffects();
  expect(document.querySelector(".undo-toast")).toBeNull();
  expect(restore).not.toHaveBeenCalled();
});

describe("App root Sessions landing", () => {
  function setRootUrl(params: Record<string, string> = {}) {
    const query = new URLSearchParams(params).toString();
    window.history.replaceState(null, "", query ? `/?${query}` : "/");
    router.route = "sessions";
    router.params = params;
    router.sessionId = null;
    router.isRootPath = true;
  }

  it("shows populated sessions without a getting started card", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    localStorage.clear();
    sessions.archiveEmpty = false;
    sessions.sessions = ["one", "two"].map((id) =>
      sidebarIndexRowToSession({
        id,
        project: "demo",
        machine: "local",
        agent: "codex",
        first_message: `Session ${id}`,
        started_at: null,
        ended_at: null,
        created_at: "2026-01-01T00:00:00Z",
        message_count: 1,
      }),
    );
    setRootUrl();
    component = mount(App, { target: document.body });
    await flushEffects();
    expect(document.querySelector(".analytics-page")).not.toBeNull();
    expect(document.body.textContent).toContain("Session one");
    expect(document.body.textContent).toContain("Session two");
    expect(document.querySelector(".getting-started")).toBeNull();
  });

  it.each([true, false])("renders the landing view for archive empty %s", async (empty) => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    sessions.archiveEmpty = empty;
    router.navigate("sessions");

    component = mount(App, { target: document.body });
    await flushEffects();

    expect(document.body.querySelector(".empty-archive-panel") !== null).toBe(empty);
    expect(document.body.querySelector(".analytics-page") !== null).toBe(!empty);
  });

  it("resets filters without changing the bare root URL or saved value", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();

    expect(sessions.filters.project).toBe("");
    expect(sessions.filters.agent).toBe("");
    expect(window.location.pathname).toBe("/");
    expect(window.location.search).toBe("");
    expect(localStorage.getItem("session-filters")).toBe(saved);
  });

  it("clears starred-only filtering when entering the root landing", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    starred.filterOnly = true;
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();

    expect(starred.filterOnly).toBe(false);
    expect(window.location.pathname).toBe("/");
    expect(window.location.search).toBe("");
  });

  it("promotes a starred-only toggle from root to Sessions", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();

    starred.filterOnly = true;
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(window.location.search).toBe("?starred=true");
    expect(router.isRootPath).toBe(false);
  });

  it("normalizes a starred-only root deep link to Sessions", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    setRootUrl({ starred: "true" });

    component = mount(App, { target: document.body });
    await flushEffects();

    expect(starred.filterOnly).toBe(true);
    expect(window.location.pathname).toBe("/sessions");
    expect(window.location.search).toBe("?starred=true");
    expect(router.isRootPath).toBe(false);
  });

  it("persists defaults after starred-only is toggled in a root-derived detail", async () => {
    stubAppDependencies();
    vi.spyOn(SessionsService, "getApiV1SessionsSidebarIndex").mockResolvedValue({
      sessions: [],
      total: 0,
      next_cursor: null,
    } as never);
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    router.navigateToSession("session-a");
    await flushEffects();

    starred.filterOnly = true;
    await flushEffects();
    expect(router.params.starred).toBe("true");

    starred.filterOnly = false;
    await flushEffects();
    expect(router.params.starred).toBeUndefined();

    sessions.deselectSession();
    await flushEffects();
    expect(window.location.pathname).toBe("/sessions");

    const reloaded = createSessionsStore();
    expect(reloaded.filters.project).toBe("");
    expect(reloaded.filters.agent).toBe("");
  });

  it("keeps sticky parameters on the root landing URL", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    setRootUrl({ desktop: "1" });

    component = mount(App, { target: document.body });
    await flushEffects();

    expect(router.isRootPath).toBe(true);
    expect(window.location.pathname).toBe("/");
    expect(window.location.search).toBe("?desktop=1");
  });

  it("preserves the shared date yoke while resetting root session filters", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    sessions.initFromParams({
      date_from: "2026-06-01",
      date_to: "2026-06-30",
    });
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();

    expect(sessions.filters.dateFrom).toBe("");
    expect(sessions.filters.dateTo).toBe("");
    expect(yokedDates.range).toMatchObject({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    expect(JSON.parse(localStorage.getItem("yoked-dates") ?? "{}").range).toMatchObject({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
  });

  it("keeps root URL, yoke, and saved filters through analytics refresh", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();

    const refresh = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Refresh analytics"]',
    );
    expect(refresh).not.toBeNull();
    refresh!.click();
    await flushEffects();

    expect(window.location.pathname).toBe("/");
    expect(window.location.search).toBe("");
    expect(yokedDates.range).toMatchObject({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    expect(localStorage.getItem("session-filters")).toBe(saved);
    expect(JSON.parse(localStorage.getItem("yoked-dates") ?? "{}").range).toMatchObject({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
  });

  it("treats filter-bearing root URLs as explicit deep links", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    setRootUrl({ project: "explicit-project" });

    component = mount(App, { target: document.body });
    await flushEffects();

    expect(sessions.filters.project).toBe("explicit-project");
    expect(window.location.pathname).toBe("/sessions");
    expect(window.location.search).toBe("?project=explicit-project");
    expect(router.isRootPath).toBe(false);
  });

  it("restores saved filters on direct root-to-list navigation", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    expect(sessions.filters.project).toBe("");

    router.navigate("sessions");
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(sessions.filters.project).toBe("saved-project");
    expect(sessions.filters.agent).toBe("codex");
  });

  it("restores saved filters after visiting another route from root", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    expect(sessions.filters.project).toBe("");

    router.navigate("usage");
    await flushEffects();
    router.navigate("sessions");
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(sessions.filters.project).toBe("saved-project");
    expect(sessions.filters.agent).toBe("codex");
  });

  it("restores saved filters after root detail visits another route", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    expect(sessions.filters.project).toBe("");

    router.navigateToSession("session-a");
    await flushEffects();
    router.navigate("usage");
    await flushEffects();
    router.navigate("sessions");
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(sessions.filters.project).toBe("saved-project");
    expect(sessions.filters.agent).toBe("codex");
  });

  it("restores saved filters when opening a session from Usage after root", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    expect(sessions.filters.project).toBe("");

    router.navigate("usage");
    await flushEffects();
    router.navigateToSession("session-a");
    await flushEffects();
    sessions.deselectSession();
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(sessions.filters.project).toBe("saved-project");
    expect(sessions.filters.agent).toBe("codex");
  });

  it("keeps root unfiltered when returning from Usage with a shared date range", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    window.history.replaceState(null, "", "/usage");
    router.route = "usage";
    router.params = {};
    router.sessionId = null;
    router.isRootPath = false;
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });

    component = mount(App, { target: document.body });
    await flushEffects();

    window.history.replaceState(null, "", "/");
    window.dispatchEvent(new PopStateEvent("popstate"));
    await flushEffects();

    expect(router.isRootPath).toBe(true);
    expect(window.location.pathname).toBe("/");
    expect(sessions.filters.dateFrom).toBe("");
    expect(sessions.filters.dateTo).toBe("");
  });

  it("keeps root restoration pending through non-session URL parameters", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    expect(sessions.filters.project).toBe("");

    router.navigate("usage", { window_days: "30" });
    await flushEffects();
    router.navigate("sessions");
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(sessions.filters.project).toBe("saved-project");
    expect(sessions.filters.agent).toBe("codex");
  });

  it("promotes divergent root filters and resets them on root popstate", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    const historyLength = window.history.length;

    sessions.filters.project = "chosen-project";
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(window.location.search).toBe("?project=chosen-project");
    expect(window.history.length).toBeGreaterThan(historyLength);
    expect(router.isRootPath).toBe(false);

    window.history.replaceState(null, "", "/");
    window.dispatchEvent(new PopStateEvent("popstate"));
    await flushEffects();

    expect(router.isRootPath).toBe(true);
    expect(sessions.filters.project).toBe("");
    expect(localStorage.getItem("session-filters")).toBe(saved);
  });

  it("pushes date-filter promotion from root and restores the unfiltered root on Back", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-04-25T12:00:00"));
    stubAppDependencies();
    const analyticsFetchRanges: Array<{
      from: string;
      to: string;
      isPinned: boolean;
      windowDays: number;
    }> = [];
    vi.mocked(analytics.fetchAll).mockImplementation(() => {
      analyticsFetchRanges.push({
        from: analytics.from,
        to: analytics.to,
        isPinned: analytics.isPinned,
        windowDays: analytics.windowDays,
      });
      return Promise.resolve();
    });
    vi.spyOn(sessions, "load").mockResolvedValue();
    yokedDates.setEnabled(true);
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    const historyLength = window.history.length;

    await selectRelativeRange(30);

    expect(window.location.pathname).toBe("/sessions");
    expect(router.params.window_days).toBe("30");
    expect(window.history.length).toBeGreaterThan(historyLength);
    const preservedYoke = { ...yokedDates.range! };
    analyticsFetchRanges.length = 0;

    window.history.replaceState(null, "", "/");
    window.dispatchEvent(new PopStateEvent("popstate"));
    await flushEffects();

    expect(router.isRootPath).toBe(true);
    expect(sessions.filters.dateFrom).toBe("");
    expect(sessions.filters.dateTo).toBe("");
    expect(document.querySelector(".kit-date-range-picker__trigger-label")?.textContent).toBe(
      "Last year",
    );
    expect(analyticsFetchRanges).toEqual([
      {
        from: "2025-04-26",
        to: "2026-04-25",
        isPinned: false,
        windowDays: 365,
      },
    ]);
    expect(yokedDates.range).toEqual(preservedYoke);
  });

  it.each(["/", "/sessions?window_days=30"])(
    "keeps a heatmap day out of the URL and saved dates from %s",
    async (url) => {
      vi.useFakeTimers({ toFake: ["Date"] });
      vi.setSystemTime(new Date("2026-04-25T12:00:00"));
      stubAppDependencies();
      vi.spyOn(sessions, "load").mockResolvedValue();
      mockAnalyticsPanels();
      if (url === "/") setRootUrl();
      else {
        window.history.replaceState(null, "", url);
        router.route = "sessions";
        router.params = { window_days: "30" };
        router.isRootPath = false;
      }
      component = mount(App, { target: document.body });
      await flushEffects();
      const range = [analytics.from, analytics.to];
      const location = window.location.pathname + window.location.search;
      const shared = yokedDates.range;

      analytics.selectDate("2026-04-10");
      await flushEffects();

      expect(window.location.pathname + window.location.search).toBe(location);
      expect(yokedDates.range).toEqual(shared);
      expect([analytics.from, analytics.to]).toEqual(range);
      expect(analytics.selectedDate).toBe("2026-04-10");
      expect(sessions.listDays).toEqual({ from: "2026-04-10", to: "2026-04-10" });

      sessions.activeSessionId = "session-1";
      await flushEffects();
      expect(router.sessionId).toBe("session-1");
      sessions.activeSessionId = null;
      await flushEffects();

      expect(analytics.selectedDate).toBe("2026-04-10");
      expect(sessions.listDays).toEqual({ from: "2026-04-10", to: "2026-04-10" });
    },
  );

  it("returns to the page's period after a selected date range is cleared", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    mockAnalyticsPanels();
    setRootUrl();
    component = mount(App, { target: document.body });
    await flushEffects();
    const period = [analytics.from, analytics.to];
    const location = window.location.pathname + window.location.search;

    analytics.setActivitySelection("2026-04-10", "2026-04-12");
    await flushEffects();
    expect(sessions.listDays).toEqual({ from: "2026-04-10", to: "2026-04-12" });
    expect(analytics.selectedActivityRange).toEqual({ from: "2026-04-10", to: "2026-04-12" });

    analytics.clearActivitySelection();
    await flushEffects();
    expect([analytics.from, analytics.to]).toEqual(period);
    expect(window.location.pathname + window.location.search).toBe(location);
  });

  it("loads the session list once when the range changes with a heatmap day selected", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-04-25T12:00:00"));
    stubAppDependencies();
    mockAnalyticsPanels();
    const index = { sessions: [], total: 1 };
    const list = vi.spyOn(SessionsService, "getApiV1SessionsSidebarIndex").mockResolvedValue(index);
    window.history.replaceState(null, "", "/sessions?window_days=30");
    router.route = "sessions";
    router.params = { window_days: "30" };
    router.isRootPath = false;
    component = mount(App, { target: document.body });
    await flushEffects();
    analytics.selectDate("2026-04-10");
    await vi.waitFor(() => expect(sessions.loading).toBe(false));
    expect(list.mock.lastCall?.[0]).toEqual(expect.objectContaining({ date_from: "2026-04-10" }));
    let release!: () => void;
    list.mockClear();
    list.mockReturnValue(
      new Promise((resolve) => {
        release = () => resolve(index);
      }),
    );

    await selectRelativeRange(7);

    expect(list.mock.calls.map(([params]) => [params?.date_from, params?.date_to])).toEqual([
      ["2026-04-19", "2026-04-25"],
    ]);
    release();
    await vi.waitFor(() => expect(sessions.loading).toBe(false));
  });

  it("shows no filter bar on Usage after a heatmap day is selected", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    mockAnalyticsPanels();
    setRootUrl();
    component = mount(App, { target: document.body });
    await flushEffects();
    analytics.selectDate("2026-04-10");
    await flushEffects();

    router.navigate("usage");
    await flushEffects();

    expect(sessions.listDays).toEqual({ from: "2026-04-10", to: "2026-04-10" });
    expect(document.querySelector(".usage-page")).not.toBeNull();
    expect(document.querySelector(".active-filters")).toBeNull();
  });

  it("restores shared dates after Back returns a root detail to the landing", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();

    router.navigateToSession("session-a");
    await flushEffects();
    expect(window.location.pathname).toBe("/sessions/session-a");

    window.history.back();
    await vi.waitFor(() => {
      expect(router.isRootPath).toBe(true);
    });
    await flushEffects();
    expect(window.location.pathname).toBe("/");
    expect(sessions.filters.dateFrom).toBe("");
    expect(sessions.filters.dateTo).toBe("");

    sessions.filters.project = "chosen-project";
    await flushEffects();

    const params = new URLSearchParams(window.location.search);
    expect(window.location.pathname).toBe("/sessions");
    expect(params.get("project")).toBe("chosen-project");
    expect(params.get("date_from")).toBe("2026-06-01");
    expect(params.get("date_to")).toBe("2026-06-30");
    expect(sessions.filters.dateFrom).toBe("2026-06-01");
    expect(sessions.filters.dateTo).toBe("2026-06-30");
  });

  it("restores shared dates when a filter changes in a root-derived detail", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    router.navigateToSession("session-a");
    await flushEffects();

    sessions.filters.project = "chosen-project";
    await flushEffects();

    const params = new URLSearchParams(window.location.search);
    expect(window.location.pathname).toBe("/sessions/session-a");
    expect(params.get("project")).toBe("chosen-project");
    expect(params.get("date_from")).toBe("2026-06-01");
    expect(params.get("date_to")).toBe("2026-06-30");
    expect(sessions.filters.dateFrom).toBe("2026-06-01");
    expect(sessions.filters.dateTo).toBe("2026-06-30");
  });

  it("restores shared dates when a filter changes after a root detail closes", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    router.navigateToSession("session-a");
    await flushEffects();
    sessions.deselectSession();
    await flushEffects();
    expect(window.location.pathname).toBe("/sessions");
    expect(window.location.search).toBe("");

    sessions.filters.project = "chosen-project";
    await flushEffects();

    const params = new URLSearchParams(window.location.search);
    expect(window.location.pathname).toBe("/sessions");
    expect(params.get("project")).toBe("chosen-project");
    expect(params.get("date_from")).toBe("2026-06-01");
    expect(params.get("date_to")).toBe("2026-06-30");
    expect(sessions.filters.dateFrom).toBe("2026-06-01");
    expect(sessions.filters.dateTo).toBe("2026-06-30");
  });

  it("preserves starred-only filtering when selecting a session date range", async () => {
    stubAppDependencies();
    vi.spyOn(sessions, "load").mockResolvedValue();
    window.history.replaceState(null, "", "/sessions?starred=true");
    router.route = "sessions";
    router.params = { starred: "true" };
    router.sessionId = null;
    router.isRootPath = false;

    component = mount(App, { target: document.body });
    await flushEffects();
    expect(starred.filterOnly).toBe(true);

    await selectRelativeRange(30);

    const params = new URLSearchParams(window.location.search);
    expect(window.location.pathname).toBe("/sessions");
    expect(params.get("starred")).toBe("true");
    expect(params.get("window_days")).toBe("30");
    expect(starred.filterOnly).toBe(true);
  });

  it("keeps saved filters through consecutive root-derived detail exits", async () => {
    stubAppDependencies();
    const actualAttachSidebar = sessions.attachSidebar.bind(sessions);
    const sidebarIndex = vi
      .spyOn(SessionsService, "getApiV1SessionsSidebarIndex")
      .mockImplementation(
        () =>
          Promise.resolve({
            sessions: [],
            total: 0,
            next_cursor: null,
          }) as never,
      );
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    const saved = JSON.stringify({
      version: 2,
      project: "saved-project",
      agent: "codex",
    });
    localStorage.setItem("session-filters", saved);
    sessions.initFromParams({ project: "saved-project", agent: "codex" });
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    setRootUrl();

    component = mount(App, { target: document.body });
    await flushEffects();
    expect(localStorage.getItem("session-filters")).toBe(saved);
    expect(window.location.search).toBe("");
    const detach = actualAttachSidebar();

    sidebarIndex.mockClear();
    router.navigateToSession("session-a");
    await flushEffects();
    expect(localStorage.getItem("session-filters")).toBe(saved);
    expect(window.location.search).toBe("");
    sessions.refreshSidebarIfAttached();
    await vi.waitFor(() => {
      expect(sidebarIndex).toHaveBeenCalled();
    });
    expect(localStorage.getItem("session-filters")).toBe(saved);

    sessions.deselectSession();
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(window.location.search).toBe("");
    expect(sessions.filters.project).toBe("");
    expect(yokedDates.range).toMatchObject({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    expect(localStorage.getItem("session-filters")).toBe(saved);

    const refresh = document.querySelector<HTMLButtonElement>(
      'button[aria-label="Refresh analytics"]',
    );
    expect(refresh).not.toBeNull();
    refresh!.click();
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(window.location.search).toBe("");
    expect(yokedDates.range).toMatchObject({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    expect(localStorage.getItem("session-filters")).toBe(saved);

    router.navigateToSession("session-b");
    await flushEffects();
    expect(window.location.search).toBe("");
    expect(localStorage.getItem("session-filters")).toBe(saved);

    sessions.deselectSession();
    await flushEffects();

    expect(window.location.pathname).toBe("/sessions");
    expect(window.location.search).toBe("");
    expect(sessions.filters.project).toBe("");
    expect(yokedDates.range).toMatchObject({
      from: "2026-06-01",
      to: "2026-06-30",
      mode: "fixed",
    });
    expect(localStorage.getItem("session-filters")).toBe(saved);
    detach();
  });
});

function message(ordinal: number, role: Message["role"], isSystem = false) {
  return {
    kind: "message" as const,
    ordinals: [ordinal],
    message: { ordinal, role, content: "", is_system: isSystem } as Message,
  };
}

describe("findUserPromptOrdinal", () => {
  const items = [
    message(1, "user"),
    message(2, "assistant"),
    { kind: "tool-group" as const, ordinals: [3], messages: [], timestamp: "" },
    message(4, "user"),
  ];

  it("skips shell output and tool results stored on the user role, as the prompt picker does", () => {
    const shell = buildDisplayItems([
      msg({ ordinal: 0, role: "user", content: "<bash-input>pwd</bash-input>" }),
      msg({ ordinal: 1, role: "user", content: "<bash-stdout>/demo</bash-stdout>" }),
      msg({ ordinal: 2, role: "user", source_subtype: "tool_result", content: "output" }),
      msg({ ordinal: 3, role: "user", content: "Explain the output." }),
    ]);
    expect(findUserPromptOrdinal(shell, 0, 1, true)).toBe(3);
    expect(findUserPromptOrdinal(shell, 3, -1, true)).toBe(0);
  });

  it("moves among visible user messages in chronological order", () => {
    expect(findUserPromptOrdinal(items, 1, 1, true)).toBe(4);
    expect(findUserPromptOrdinal(items, 2, 1, true)).toBe(4);
    expect(findUserPromptOrdinal(items, 3, -1, true)).toBe(1);
    expect(findUserPromptOrdinal(items, null, 1, true)).toBe(1);
    expect(findUserPromptOrdinal(items, null, -1, true)).toBe(4);
    expect(findUserPromptOrdinal(items, 99, 1, true)).toBe(1);
    expect(findUserPromptOrdinal(items, 99, -1, true)).toBe(4);
    expect(findUserPromptOrdinal(items.slice(1, 3), 2, 1, true)).toBeUndefined();
  });

  it("treats a merged skill card as one stop at its prompt ordinal", () => {
    const merged = {
      kind: "message" as const,
      ordinals: [5, 6],
      skill: { id: 5, ordinal: 5, role: "user", is_system: true } as Message,
      message: { id: 6, ordinal: 6, role: "user", content: "", is_system: false } as Message,
    };
    const withSkill = [message(1, "user"), merged, message(9, "user")];
    expect(findUserPromptOrdinal(withSkill, 6, 1, true)).toBe(9);
    expect(findUserPromptOrdinal(withSkill, 6, -1, true)).toBe(1);
    expect(findUserPromptOrdinal(withSkill, 9, -1, true)).toBe(6);
  });

  it("keeps chronological directions when newest-first reorders rows", () => {
    expect(findUserPromptOrdinal(items, 1, 1, true)).toBe(4);
    expect(findUserPromptOrdinal(items, 4, -1, true)).toBe(1);
  });

  it("skips user rows when only their code segment is visible", () => {
    const codeOnlyUser = {
      id: 5,
      role: "user",
      content: "```ts\nconst hiddenPrompt = true;\n```",
      has_tool_use: false,
      content_length: 36,
    } as Message;
    expect(hasVisibleSegments(codeOnlyUser, (type) => type === "code")).toBe(true);

    expect(
      findUserPromptOrdinal(
        [message(1, "assistant"), { kind: "message", ordinals: [5], message: codeOnlyUser }],
        1,
        1,
        false,
      ),
    ).toBeUndefined();
  });

  it("stops on each empty prompt inside an empty group", () => {
    const empty = (ordinal: number, role: Message["role"]) =>
      ({ ordinal, role, content: "", is_system: false }) as Message;
    const group = {
      kind: "empty-group" as const,
      ordinals: [2, 3, 4],
      messages: [empty(2, "assistant"), empty(3, "user"), empty(4, "user")],
      timestamp: "",
    };
    const withGroup = [message(1, "user"), group, message(5, "user")];
    expect(findUserPromptOrdinal(withGroup, 1, 1, true)).toBe(3);
    expect(findUserPromptOrdinal(withGroup, 3, 1, true)).toBe(4);
    expect(findUserPromptOrdinal(withGroup, 4, 1, true)).toBe(5);
    expect(findUserPromptOrdinal(withGroup, 5, -1, true)).toBe(4);
    expect(findUserPromptOrdinal(withGroup, 2, -1, true)).toBe(1);
  });

  it("skips system boundaries with a user role", () => {
    expect(
      findUserPromptOrdinal(
        [message(1, "user"), message(2, "user", true), message(3, "user")],
        1,
        1,
        true,
      ),
    ).toBe(3);
  });
});

describe("App analytics date navigation", () => {
  it("materializes and publishes rolling detail dates before loading", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-07-10T12:00:00"));
    const datesAtSessionLoad: Array<{
      shared: { from: string; to: string } | null;
      filters: { from: string; to: string };
    }> = [];
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sync, "watchSession").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockImplementation(() => {
      const shared = yokedDates.seedForPanel();
      datesAtSessionLoad.push({
        shared: shared ? { from: shared.from, to: shared.to } : null,
        filters: {
          from: sessions.filters.dateFrom,
          to: sessions.filters.dateTo,
        },
      });
      return Promise.resolve();
    });
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(sessions, "loadChildSessions").mockResolvedValue(true);
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    vi.spyOn(messages, "loadSession").mockResolvedValue(true);
    vi.spyOn(sessionTiming, "load").mockResolvedValue();
    vi.spyOn(pins, "loadForSession").mockResolvedValue();
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
    vi.spyOn(insights, "load").mockResolvedValue();
    vi.spyOn(usage, "fetchAll").mockResolvedValue();

    window.history.replaceState(null, "", "/quality");
    router.route = "quality";
    router.params = {};
    router.sessionId = null;
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-05-01",
      to: "2026-05-31",
      mode: "fixed",
    });

    component = mount(App, { target: document.body });
    await flushEffects();

    router.navigateToSession("session-1", {
      msg: "42",
      window_days: "30",
      date_from: "2026-01-01",
      date_to: "2026-01-30",
    });
    await flushEffects();

    expect(datesAtSessionLoad[0]).toEqual({
      shared: { from: "2026-06-11", to: "2026-07-10" },
      filters: { from: "2026-06-11", to: "2026-07-10" },
    });
    expect(yokedDates.seedForPanel()).toMatchObject({
      from: "2026-06-11",
      to: "2026-07-10",
      mode: "rolling",
      windowDays: 30,
    });
    expect(router.params).toMatchObject({
      msg: "42",
      window_days: "30",
      date_from: "2026-06-11",
      date_to: "2026-07-10",
    });
    expect(ui.selectedOrdinal).toBe(42);

    router.navigate("usage");
    await flushEffects();

    expect(usage.isPinned).toBe(false);
    expect(usage.windowDays).toBe(30);
    expect(usage.from).toBe("2026-06-11");
    expect(usage.to).toBe("2026-07-10");
  });

  it("applies an enabled shared range when entering session detail", async () => {
    const sessionLoadDates: Array<{
      dateFrom: string;
      dateTo: string;
    }> = [];
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sync, "watchSession").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockImplementation(() => {
      sessionLoadDates.push({
        dateFrom: sessions.filters.dateFrom,
        dateTo: sessions.filters.dateTo,
      });
      return Promise.resolve();
    });
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id) => {
      sessions.activeSessionId = id;
    });
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
    vi.spyOn(insights, "load").mockResolvedValue();

    window.history.replaceState(null, "", "/quality");
    router.route = "quality";
    router.params = {};
    router.sessionId = null;
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-05-01",
      to: "2026-05-31",
      mode: "fixed",
    });

    component = mount(App, { target: document.body });
    await flushEffects();
    sessionLoadDates.length = 0;

    router.navigateToSession("session-1");
    await flushEffects();

    expect(sessionLoadDates[0]).toEqual({
      dateFrom: "2026-05-01",
      dateTo: "2026-05-31",
    });
    expect(router.sessionId).toBe("session-1");
    expect(router.params.date_from).toBe("2026-05-01");
    expect(router.params.date_to).toBe("2026-05-31");
  });

  it("applies an enabled shared range to the first Sessions load", async () => {
    const sessionLoadFilters: Array<{
      project: string;
      dateFrom: string;
      dateTo: string;
    }> = [];
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sessions, "load").mockImplementation(() => {
      sessionLoadFilters.push({
        project: sessions.filters.project,
        dateFrom: sessions.filters.dateFrom,
        dateTo: sessions.filters.dateTo,
      });
      return Promise.resolve();
    });
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
    vi.spyOn(insights, "load").mockResolvedValue();

    window.history.replaceState(null, "", "/quality");
    router.route = "quality";
    router.params = {};
    router.sessionId = null;
    analyticsPageDates.retain(
      "sessions",
      {
        from: "2026-01-01",
        to: "2026-01-31",
        mode: "fixed",
      },
      true,
    );
    yokedDates.setEnabled(true);
    yokedDates.updateFromPanel({
      from: "2026-05-01",
      to: "2026-05-31",
      mode: "fixed",
    });

    component = mount(App, { target: document.body });
    await flushEffects();
    sessionLoadFilters.length = 0;

    router.navigate("sessions", { project: "project-alpha" });
    await flushEffects();

    expect(sessionLoadFilters[0]).toEqual({
      project: "project-alpha",
      dateFrom: "2026-05-01",
      dateTo: "2026-05-31",
    });
  });

  it("restores a retained rolling Sessions range without pinning it", async () => {
    const sessionLoadDates: Array<{
      dateFrom: string;
      dateTo: string;
    }> = [];
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-07-10T12:00:00"));
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sessions, "load").mockImplementation(() => {
      sessionLoadDates.push({
        dateFrom: sessions.filters.dateFrom,
        dateTo: sessions.filters.dateTo,
      });
      return Promise.resolve();
    });
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
    vi.spyOn(insights, "load").mockResolvedValue();

    window.history.replaceState(null, "", "/sessions");
    router.route = "sessions";
    router.params = {};
    router.sessionId = null;
    analytics.applyRollingWindow(365);
    yokedDates.setEnabled(false);

    component = mount(App, { target: document.body });
    await flushEffects();
    await selectRelativeRange(30);

    router.navigate("quality");
    await flushEffects();
    sessionLoadDates.length = 0;
    const dateFiltersAtRouteReplace: Array<{
      dateFrom: string;
      dateTo: string;
    }> = [];
    const replaceParams = router.replaceParams.bind(router);
    vi.spyOn(router, "replaceParams").mockImplementation((params) => {
      if (params.window_days === "30") {
        dateFiltersAtRouteReplace.push({
          dateFrom: sessions.filters.dateFrom,
          dateTo: sessions.filters.dateTo,
        });
      }
      replaceParams(params);
    });
    window.history.replaceState(null, "", "/sessions");
    window.dispatchEvent(new PopStateEvent("popstate"));
    await flushEffects();

    expect(dateFiltersAtRouteReplace[0]).toEqual({
      dateFrom: "2026-06-11",
      dateTo: "2026-07-10",
    });
    expect(sessionLoadDates[0]).toEqual({
      dateFrom: "2026-06-11",
      dateTo: "2026-07-10",
    });
    expect(analytics.isPinned).toBe(false);
    expect(analytics.windowDays).toBe(30);
    expect(router.params.window_days).toBe("30");
    expect(router.params.date_from).toBe("2026-06-11");
    expect(router.params.date_to).toBe("2026-07-10");

    sessions.filters.date = "";
    sessions.filters.dateFrom = "";
    sessions.filters.dateTo = "";
    // Clearing dates now also means clearing the rolling intent — the
    // store-level clear paths (clearSessionFilters, setProjectFilter) do
    // both, and the URL write-back re-adds window_days otherwise.
    sessions.dateFiltersWindowDays = null;
    router.params = {};
    await flushEffects();

    expect(router.params).toEqual({});
  });

  it("shares a retained Quality range after linking is enabled", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-07-10T12:00:00"));
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.spyOn(settings, "load").mockResolvedValue();
    vi.spyOn(starred, "load").mockResolvedValue();
    vi.spyOn(sync, "loadStatus").mockResolvedValue();
    vi.spyOn(sync, "loadStats").mockResolvedValue();
    vi.spyOn(sync, "loadVersion").mockResolvedValue();
    vi.spyOn(sync, "checkForUpdate").mockResolvedValue();
    vi.spyOn(sync, "startPolling").mockImplementation(() => {});
    vi.spyOn(codexCloudStatus, "load").mockResolvedValue();
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadProjects").mockResolvedValue();
    vi.spyOn(sessions, "loadAgents").mockResolvedValue();
    vi.spyOn(sessions, "attachSidebar").mockReturnValue(() => {});
    vi.spyOn(analytics, "fetchAll").mockResolvedValue();
    vi.spyOn(analytics, "fetchSignalsForQuality").mockResolvedValue();
    vi.spyOn(insights, "load").mockResolvedValue();
    vi.spyOn(usage, "fetchAll").mockResolvedValue();

    window.history.replaceState(null, "", "/quality");
    router.route = "quality";
    router.params = {};
    router.sessionId = null;
    analytics.applyRollingWindow(365);
    yokedDates.setEnabled(false);

    component = mount(App, { target: document.body });
    await flushEffects();
    await selectRelativeRange(90);

    router.navigate("settings");
    await flushEffects();
    yokedDates.setEnabled(true);
    router.navigate("quality");
    await flushEffects();
    router.navigate("usage");
    await flushEffects();

    expect(usage.isPinned).toBe(false);
    expect(usage.windowDays).toBe(90);
    expect(usage.from).toBe("2026-04-12");
    expect(usage.to).toBe("2026-07-10");
  });
});

describe("App telemetry", () => {
  let posted: Array<{ event: string; properties?: Record<string, string> }> = [];

  function hydratedSession(
    id: string,
    agent: string,
    extra: Record<string, unknown> = {},
  ): (typeof sessions.sessions)[number] {
    return {
      compaction_count: 0,
      consecutive_failure_max: 0,
      edit_churn_count: 0,
      ended_with_role: "",
      final_failure_streak: 0,
      mid_task_compaction_count: 0,
      outcome: "",
      outcome_confidence: "",
      secret_leak_count: 0,
      tool_failure_signal_count: 0,
      tool_retry_count: 0,
      id,
      project: "proj-a",
      machine: "local",
      agent,
      first_message: "hello",
      started_at: "2026-02-20T12:30:00Z",
      ended_at: "2026-02-20T12:31:00Z",
      message_count: 2,
      user_message_count: 1,
      total_output_tokens: 0,
      peak_context_tokens: 0,
      has_total_output_tokens: false,
      has_peak_context_tokens: false,
      is_automated: false,
      is_teammate: false,
      is_index_only: false,
      created_at: "2026-02-20T12:30:00Z",
      ...extra,
    } as unknown as (typeof sessions.sessions)[number];
  }

  function setup() {
    stubAppDependencies();
    vi.spyOn(activity, "load").mockResolvedValue(false);
    vi.spyOn(activity, "loadFilterOptions").mockResolvedValue(false);
    vi.spyOn(sessions, "load").mockResolvedValue();
    // Selects without fetching, as the real store does before hydration lands.
    vi.spyOn(sessions, "navigateToSession").mockImplementation(async (id: string) => {
      sessions.activeSessionId = id;
    });
    posted = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const headers = { "Content-Type": "application/json" };
        if (requestUrl(input).includes("/api/v1/telemetry/events")) {
          if (typeof init?.body !== "string") throw new Error("telemetry body is not a string");
          posted.push(JSON.parse(init.body));
          return new Response('{"status":"queued"}', { status: 202, headers });
        }
        return new Response("{}", { status: 200, headers });
      }),
    );
  }

  it("updates the tab title as the screen changes", async () => {
    setup();
    router.route = "activity";
    component = mount(App, { target: document.body });
    await flushEffects();
    expect(document.title).toBe("Activity · AgentsView");
    router.navigate("usage");
    await flushEffects();
    expect(document.title).toBe("Usage · AgentsView");
    router.navigateToSession("hostA~abc");
    await flushEffects();
    expect(document.title).toContain("Session (");
  });

  it("keeps the session tab title while loading, loaded, and missing", async () => {
    setup();
    const originalSessions = sessions.sessions;
    const originalNotFound = sessions.activeSessionNotFound;
    try {
      sessions.sessions = [];
      sessions.activeSessionNotFound = false;
      component = mount(App, { target: document.body });
      await flushEffects();
      router.navigateToSession("hostA~abc");
      await flushEffects();
      expect(sessions.activeSession).toBeUndefined();
      expect(document.title).toBe("Session (8e9ac634) · AgentsView");

      sessions.sessions = [
        hydratedSession("hostA~abc", "codex", {
          display_name: "Private title",
          first_message: "Private prompt",
        }),
      ];
      await flushEffects();
      expect(sessions.activeSession?.display_name).toBe("Private title");
      expect(document.title).toBe("Session (8e9ac634) · AgentsView");

      sessions.sessions = [];
      sessions.activeSessionNotFound = true;
      await flushEffects();
      expect(sessions.activeSessionNotFound).toBe(true);
      expect(document.title).toBe("Session (8e9ac634) · AgentsView");
    } finally {
      sessions.sessions = originalSessions;
      sessions.activeSessionNotFound = originalNotFound;
    }
  });

  function postedFor(event: string) {
    return posted.filter((p) => p.event === event).map((p) => p.properties);
  }

  it("reports visible visit time after mounting and stops on unmount", async () => {
    setup();
    let now = 0;
    vi.spyOn(performance, "now").mockImplementation(() => now);
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    component = mount(App, { target: document.body });
    await flushEffects();
    now = 120_000;
    window.dispatchEvent(new Event("pagehide"));
    await flushEffects();
    expect(postedFor("visit_ended")).toHaveLength(1);
    window.dispatchEvent(new Event("pageshow"));
    await unmount(component);
    component = undefined;
    now = 240_000;
    window.dispatchEvent(new Event("pagehide"));
    await flushEffects();
    expect(postedFor("visit_ended")).toHaveLength(1);
  });

  it("reports authenticated route changes and the usage alias", async () => {
    setup();
    router.replace("recall");
    settings.needsAuth = true;
    component = mount(App, { target: document.body });
    await flushEffects();
    expect(postedFor("screen_viewed")).toEqual([]);
    settings.needsAuth = false;
    await flushEffects();
    for (const route of ["sessions", "token-usage"] as const) {
      router.navigate(route);
      await flushEffects();
    }
    await vi.waitFor(() =>
      expect(postedFor("screen_viewed")).toEqual([
        { screen: "recall", surface: "web" },
        { screen: "sessions", surface: "web" },
        { screen: "usage", surface: "web" },
      ]),
    );
  });
  async function open(id: string | null) {
    router.route = "sessions";
    router.sessionId = id;
    sessions.activeSessionId = id;
    await flushEffects();
  }

  afterEach(() => {
    sessions.sessions = [];
  });

  it("reports one session_viewed per visit when the session hydrates", async () => {
    setup();
    sessions.sessions = [hydratedSession("session-1", "codex")];
    router.route = "sessions";
    component = mount(App, { target: document.body });
    await flushEffects();
    expect(postedFor("session_viewed")).toEqual([]);

    await open("session-1");
    await vi.waitFor(() => expect(postedFor("session_viewed")).toEqual([{ agent: "codex" }]));

    sessions.sessions = [hydratedSession("session-1", "codex", { message_count: 3 })];
    await flushEffects();
    await vi.waitFor(() => expect(postedFor("session_viewed")).toHaveLength(1));

    await open(null);
    await open("session-1");
    await vi.waitFor(() =>
      expect(postedFor("session_viewed")).toEqual([{ agent: "codex" }, { agent: "codex" }]),
    );

    router.route = "usage";
    router.sessionId = null;
    await flushEffects();
    await open("session-1");
    await vi.waitFor(() => expect(postedFor("session_viewed")).toHaveLength(3));
  });

  it("reports analytics_viewed once per analytics page and never for the sessions landing page", async () => {
    setup();
    window.history.replaceState(null, "", "/");
    router.route = "sessions";
    component = mount(App, { target: document.body });
    await vi.waitFor(() => expect(postedFor("app_opened")).toHaveLength(1));
    expect(postedFor("analytics_viewed")).toEqual([]);

    router.route = "usage";
    await vi.waitFor(() => expect(postedFor("analytics_viewed")).toEqual([{ page: "usage" }]));
    for (const route of ["token-usage", "activity"] as const) {
      router.route = route;
      await flushEffects();
    }
    await open(null);
    await vi.waitFor(() =>
      expect(postedFor("analytics_viewed")).toEqual([{ page: "usage" }, { page: "activity" }]),
    );
  });
});

describe("remote authentication", () => {
  const serverUrl = "https://remote.example.test";

  function openPrompt(route: "sessions" | "settings") {
    stubAppDependencies();
    router.route = route;
    settings.needsAuth = true;
    settings.loaded = true;
    localStorage.setItem("agentsview-server-url", serverUrl);
    const desktop = stubPendingDesktopSave();
    component = mount(App, { target: document.body });
    return desktop;
  }

  it("lets the user retry a failed save and keeps the retry pending across views", async () => {
    const { invoke, finishSave, reload } = openPrompt("settings");
    const input = await screen.findByLabelText<HTMLInputElement>("Paste auth token");
    await fireEvent.input(input, { target: { value: "fresh-token" } });
    const submit = screen.getByRole("button", { name: "Authenticate" });
    invoke.mockRejectedValueOnce(new Error("disk full"));
    await fireEvent.click(submit);
    await screen.findByText(/Couldn't save the server choice/);
    invoke.mockClear();
    expect(reload).not.toHaveBeenCalled();

    await fireEvent.click(submit);
    router.route = "sessions";
    await flushEffects();
    const other = screen.getByLabelText<HTMLInputElement>("Paste auth token");
    expect(other.value).toBe("fresh-token");
    const reset = screen.getByRole<HTMLButtonElement>("button", { name: "Disconnect and reset" });
    expect(reset.disabled).toBe(true);
    other.form!.requestSubmit();
    expect(invoke).toHaveBeenCalledExactlyOnceWith("persist_remote_selection", {
      selection: { serverUrl, token: "fresh-token" },
    });
    expect(reload).not.toHaveBeenCalled();
    finishSave();
    await vi.waitFor(() => expect(reload).toHaveBeenCalledOnce());
  });

  it("saves a disconnect before reloading the archive after a remote 401", async () => {
    const { invoke, finishSave, reload } = openPrompt("sessions");
    await fireEvent.click(await screen.findByRole("button", { name: "Disconnect and reset" }));
    expect(invoke).toHaveBeenCalledWith("persist_remote_selection", {
      selection: { serverUrl: "", token: "" },
    });
    expect(reload).not.toHaveBeenCalled();
    finishSave();
    await vi.waitFor(() => expect(reload).toHaveBeenCalledOnce());
  });
});
