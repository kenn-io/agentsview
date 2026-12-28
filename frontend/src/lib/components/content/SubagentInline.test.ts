// @vitest-environment jsdom
import { reportErrorShown } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({ reportErrorShown: vi.fn() }));
import { SessionsService } from "../../api/generated/index";
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import type { Session } from "../../api/types.js";
import { modelAliases } from "../../stores/modelAliases.svelte.js";
import { ui } from "../../stores/ui.svelte.js";
import { msg } from "../../utils/test-messages.js";
import { fileReferences } from "../../stores/file-references.svelte.js";
import { setLocale } from "../../i18n/index.js";
// @ts-ignore
import SubagentInline from "./SubagentInline.svelte";

const { getMessages, getSession, childSessions, childReloads } = await vi.hoisted(async () => {
  // Reactive like the real store, so a changed child reaches the component.
  const { SvelteMap } = await import("svelte/reactivity");
  return {
    getMessages: vi.fn(),
    getSession: vi.fn(),
    childSessions: new SvelteMap<string, Session>(),
    // The real store swaps in a new map on each child list reload.
    childReloads: new SvelteMap<"current", Map<string, Session>>(),
  };
});

vi.mock("../../api/runtime.js", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../api/runtime.js")>();
  return {
    ...actual,
    isAbortError: vi.fn(() => false),
  };
});

vi.mock("../../api/generated/index", () => ({
  SessionsService: {
    getApiV1SessionsByIdMessages: vi.fn(({ id }, params) => getMessages(id, params)),
    getApiV1SessionsById: vi.fn(({ id }) => getSession(id)),
  },
}));

vi.mock("../../stores/sessions.svelte.js", () => ({
  sessions: {
    get childSessions() {
      return childReloads.get("current") ?? childSessions;
    },
    pendingNavTarget: null,
    navigateToSession: vi.fn(),
  },
}));

vi.mock("../../stores/router.svelte.js", () => ({
  getBasePath: () => "",
  router: {
    route: "sessions",
    navigate: vi.fn(() => true),
    buildSessionHref: vi.fn((id: string) => `#/sessions/${id}`),
    // Rendered messages carry a link button that builds this href.
    buildMessageHref: vi.fn((id: string, ordinal: number) => `#/sessions/${id}?msg=${ordinal}`),
  },
}));

function makeSession(overrides: Partial<Session> = {}): Session {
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
    id: "subagent-session-id",
    project: "proj-a",
    machine: "mac",
    agent: "claude",
    first_message: "subagent",
    started_at: "2026-02-20T12:30:00Z",
    ended_at: "2026-02-20T12:31:00Z",
    message_count: 1,
    user_message_count: 0,
    total_output_tokens: 180,
    peak_context_tokens: 0,
    has_total_output_tokens: true,
    has_peak_context_tokens: false,
    is_automated: false,
    created_at: "2026-02-20T12:30:00Z",
    ...overrides,
  };
}

afterEach(() => {
  fileReferences.enabled = false;
  fileReferences.reset();
  setLocale("en");
  childSessions.clear();
  childReloads.clear();
  getMessages.mockReset();
  getSession.mockReset();
  modelAliases.set(undefined);

  document.body.innerHTML = "";
});

async function sessionDetails(total: number | undefined) {
  if (total === undefined) throw new Error("Details failed");
  return makeSession({ message_count: total });
}

// Parsed content is cached by message id, so each reply needs its own.
function reply(content: string, id: number) {
  return {
    messages: [
      msg({ id, session_id: "subagent-session-id", role: "assistant", content, model: "model-a" }),
    ],
    count: 1,
  };
}

const hook = msg({
  is_system: true,
  source_type: "attachment",
  source_subtype: "hook_additional_context",
  content: "Content:\nchild hook context",
});

async function mountExpanded() {
  const component = mount(SubagentInline, {
    target: document.body,
    props: { sessionId: "subagent-session-id" },
  });
  await tick();
  const toggle = document.querySelector<HTMLButtonElement>(".subagent-toggle")!;
  toggle.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain("first step"));
  return { component, toggle };
}

describe("SubagentInline", () => {
  it("routes child hooks to cards only when Hooks is visible", async () => {
    const original = new Set(ui.visibleBlocks);
    getMessages.mockResolvedValue({
      messages: [hook],
      count: 1,
    });
    getSession.mockResolvedValue(makeSession());
    try {
      for (const visible of [true, false]) {
        ui.setBlockVisible("hook", visible);
        const component = mount(SubagentInline, {
          target: document.body,
          props: { sessionId: "subagent-session-id" },
        });
        try {
          await tick();
          document.querySelector<HTMLButtonElement>(".subagent-toggle")!.click();
          await vi.waitUntil(
            () =>
              document.querySelector(".subagent-messages") &&
              !document.querySelector(".subagent-status"),
          );
          expect(!!document.querySelector(".system-boundary")).toBe(visible);
        } finally {
          await unmount(component);
        }
      }
    } finally {
      ui.visibleBlocks = original;
    }
  });

  it.each([true, false])(
    "explains file matches when expanded with Docbank enabled=%s",
    async (enabled) => {
      fileReferences.enabled = enabled;
      getMessages.mockResolvedValueOnce({ messages: [], count: 0 });
      getSession.mockResolvedValueOnce(makeSession());
      const component = mount(SubagentInline, {
        target: document.body,
        props: { sessionId: "subagent-session-id" },
      });
      await tick();
      expect(document.body.textContent).not.toContain(
        "File matches appear when opened as a session.",
      );
      document.querySelector<HTMLButtonElement>(".subagent-toggle")!.click();
      await vi.waitFor(() => expect(document.body.textContent).toContain("No messages"));
      expect(
        document.body.textContent?.includes("File matches appear when opened as a session."),
      ).toBe(enabled);
      await unmount(component);
    },
  );

  it("shows the cut-off when a child grows past the limit while loading", async () => {
    let total = 1000;
    childSessions.set("subagent-session-id", makeSession({ message_count: total }));
    getSession.mockImplementation(() => sessionDetails(total));
    getMessages.mockImplementation(async () => {
      await tick();
      total++;
      const hooks = Array.from({ length: 999 }, (_, i) => ({
        ...hook,
        id: 2000 + i,
        ordinal: i + 1,
      }));
      return { messages: [...reply("first step", 604).messages, ...hooks], count: 1000 };
    });
    const { component } = await mountExpanded();
    try {
      expect(document.querySelector(".subagent-cut-off")?.textContent).toBe(
        "First 1,000 of 1,001 messages",
      );
    } finally {
      await unmount(component);
    }
  });

  it.each([
    { total: 1200, status: "First 1,000 of 1,200 messages" },
    { total: 1000, status: undefined },
    // A nested subagent whose details request fails has no total.
    { total: undefined, status: "First 1,000 messages" },
  ])(
    "sets the cut-off notice for 1,000 loaded messages and a total of $total",
    async ({ total, status }) => {
      const original = new Set(ui.visibleBlocks);
      ui.setBlockVisible("hook", false);
      try {
        const hooks = Array.from({ length: 999 }, (_, i) => ({
          ...hook,
          id: 1000 + i,
          ordinal: i + 1,
        }));
        getMessages.mockResolvedValue({
          messages: [...reply("first step", 603).messages, ...hooks],
          count: 1000,
        });
        getSession.mockImplementation(() => sessionDetails(total));
        const { component } = await mountExpanded();
        expect(document.querySelector(".subagent-status")?.textContent?.trim()).toBe(status);
        await unmount(component);
      } finally {
        ui.visibleBlocks = original;
      }
    },
  );

  it("omits the cut-off line when a short list has fewer messages than reported", async () => {
    getMessages.mockResolvedValue({
      messages: [...reply("first step", 601).messages, ...reply("final answer", 602).messages],
      count: 2,
    });
    getSession.mockResolvedValue(makeSession({ message_count: 3 }));
    const { component, toggle } = await mountExpanded();

    expect(document.querySelector(".subagent-status")).toBeNull();
    expect(toggle.textContent).toContain("3 messages");
    await unmount(component);
  });

  it("reports the session kind when expanded messages fail", async () => {
    getMessages.mockRejectedValueOnce(new Error("Messages failed"));
    getSession.mockResolvedValueOnce(makeSession());
    const component = mount(SubagentInline, {
      target: document.body,
      props: { sessionId: "subagent-session-id" },
    });
    await tick();
    document.querySelector<HTMLButtonElement>(".subagent-toggle")!.click();
    await vi.waitFor(() => expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("session"));
    unmount(component);
  });

  it("aborts the nested read when collapsed", async () => {
    getMessages.mockResolvedValueOnce(reply("first step", 605));
    getSession.mockImplementationOnce(() => new Promise(() => {}));
    const component = mount(SubagentInline, {
      target: document.body,
      props: { sessionId: "subagent-session-id" },
    });
    await tick();
    const toggle = document.querySelector<HTMLButtonElement>(".subagent-toggle")!;

    toggle.click();
    await tick();
    toggle.click();
    await tick();

    expect([
      ...vi
        .mocked(SessionsService.getApiV1SessionsByIdMessages)
        .mock.calls.map((call) => call[2]?.signal),
      ...vi.mocked(SessionsService.getApiV1SessionsById).mock.calls.map((call) => call[1]?.signal),
    ]).toHaveLength(2);
    expect(
      [
        ...vi
          .mocked(SessionsService.getApiV1SessionsByIdMessages)
          .mock.calls.map((call) => call[2]?.signal),
        ...vi
          .mocked(SessionsService.getApiV1SessionsById)
          .mock.calls.map((call) => call[1]?.signal),
      ].every((signal) => signal?.aborted),
    ).toBe(true);
    unmount(component);
  });

  it("renders subagent controls in Simplified Chinese", async () => {
    setLocale("zh-CN");
    childSessions.set("subagent-session-id", makeSession({ message_count: 2 }));
    getMessages.mockResolvedValue({
      messages: [],
      count: 0,
    });
    getSession.mockResolvedValue(makeSession({ message_count: 2 }));

    const component = mount(SubagentInline, {
      target: document.body,
      props: { sessionId: "subagent-session-id" },
    });

    await tick();
    expect(document.body.textContent).toContain("Subagent 会话");
    expect(document.body.textContent).toContain("2 条消息");
    const openLink = document.querySelector<HTMLAnchorElement>(".open-session-link");
    expect(openLink?.textContent).toContain("打开会话");
    expect(openLink?.getAttribute("title")).toBe("作为完整会话打开");

    document.querySelector<HTMLButtonElement>(".subagent-toggle")?.click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("无消息");
    });

    unmount(component);
  });

  it("prefers fetched session metadata for the token summary when available", async () => {
    childSessions.set("subagent-session-id", makeSession());
    getMessages.mockResolvedValue({
      messages: [],
      count: 0,
    });
    getSession.mockResolvedValue(
      makeSession({
        peak_context_tokens: 2400,
        has_peak_context_tokens: true,
      }),
    );

    const component = mount(SubagentInline, {
      target: document.body,
      props: { sessionId: "subagent-session-id" },
    });

    await tick();
    expect(document.querySelector(".toggle-tokens")?.textContent).toContain("— ctx / 180 out");

    document.querySelector<HTMLButtonElement>(".subagent-toggle")?.click();
    await vi.waitFor(() => {
      expect(document.querySelector(".toggle-tokens")?.textContent).toContain("2.4K ctx / 180 out");
    });

    unmount(component);
  });
  it("badges a fully loaded subagent with its model group", async () => {
    modelAliases.set({ "m-00000000a1": "vendor/group" });
    childSessions.set("subagent-session-id", makeSession());
    getMessages.mockResolvedValue({
      messages: [
        msg({ session_id: "subagent-session-id", role: "assistant", model: "m-00000000a1" }),
      ],
      count: 1,
    });
    getSession.mockResolvedValue(makeSession());

    const component = mount(SubagentInline, {
      target: document.body,
      props: { sessionId: "subagent-session-id" },
    });

    await tick();
    document.querySelector<HTMLButtonElement>(".subagent-toggle")?.click();
    await vi.waitFor(() => {
      expect(document.querySelector(".toggle-model")?.textContent).toBe("vendor/group");
    });

    unmount(component);
  });

  it.each(["expanding again", "the child session changes"])(
    "refreshes on %s, keeping the old rows until the new ones arrive",
    async (trigger) => {
      childSessions.set("subagent-session-id", makeSession({ transcript_revision: "1" }));
      getMessages.mockResolvedValueOnce(reply("first step", 101));
      getSession.mockResolvedValue(makeSession());
      const { component, toggle } = await mountExpanded();

      const next = Promise.withResolvers<ReturnType<typeof reply>>();
      getMessages.mockReturnValueOnce(next.promise);
      getSession.mockResolvedValue(makeSession({ message_count: 2 }));
      if (trigger === "expanding again") {
        toggle.click();
        await tick();
        toggle.click();
      } else {
        childSessions.set("subagent-session-id", makeSession({ transcript_revision: "2" }));
      }
      await vi.waitFor(() => expect(getMessages).toHaveBeenCalledTimes(2));
      await tick();
      expect(document.body.textContent).toContain("first step");

      next.resolve(reply("final answer", 102));
      await vi.waitFor(() => expect(document.body.textContent).toContain("final answer"));
      expect(document.querySelector(".subagent-toggle")?.textContent).toContain("2 messages");
      unmount(component);
    },
  );

  it.each([
    ["the old rows", reply("first step", 201), "first step"],
    ["no empty-state text", { messages: [], count: 0 }, ""],
  ])("shows the error and %s when a refresh fails", async (_, first, rows) => {
    childSessions.set("subagent-session-id", makeSession({ transcript_revision: "1" }));
    getMessages.mockResolvedValueOnce(first);
    getSession.mockResolvedValue(makeSession());
    const component = mount(SubagentInline, {
      target: document.body,
      props: { sessionId: "subagent-session-id" },
    });
    await tick();
    document.querySelector<HTMLButtonElement>(".subagent-toggle")!.click();
    await vi.waitFor(() => expect(document.body.textContent).toContain(rows || "No messages"));

    getMessages.mockRejectedValueOnce(new Error("Messages failed"));
    childSessions.set("subagent-session-id", makeSession({ transcript_revision: "2" }));

    await vi.waitFor(() => expect(document.body.textContent).toContain("Messages failed"));
    expect(document.body.textContent).toContain(rows);
    expect(document.body.textContent).not.toContain("No messages");
    unmount(component);
  });

  it("shows the labels and the newer count when a metadata refresh fails", async () => {
    childSessions.set("subagent-session-id", makeSession({ transcript_revision: "1" }));
    getMessages.mockResolvedValueOnce(reply("first step", 301));
    getSession.mockResolvedValueOnce(makeSession());
    const { component, toggle } = await mountExpanded();

    const grown = [...reply("first step", 301).messages, ...reply("final answer", 302).messages];
    getMessages.mockResolvedValueOnce({ messages: grown, count: 2 });
    getSession.mockRejectedValueOnce(new Error("Metadata failed"));
    childSessions.set(
      "subagent-session-id",
      makeSession({ transcript_revision: "2", message_count: 2 }),
    );
    await vi.waitFor(() => expect(document.body.textContent).toContain("final answer"));

    expect([...toggle.querySelectorAll(".toggle-meta")].map((e) => e.textContent)).toEqual([
      "claude",
      "2 messages",
    ]);
    expect(toggle.querySelector(".toggle-model")?.textContent).toBe("model-a");
    unmount(component);
  });

  it("keeps the fetched counts after collapsing without a row change", async () => {
    childSessions.set("subagent-session-id", makeSession({ transcript_revision: "1" }));
    getMessages.mockResolvedValueOnce(reply("first step", 401));
    getSession.mockResolvedValue(makeSession({ message_count: 2, total_output_tokens: 950 }));
    const { component, toggle } = await mountExpanded();
    await vi.waitFor(() => expect(toggle.textContent).toContain("2 messages"));
    toggle.click();
    await tick();

    expect(toggle.textContent).toContain("2 messages");
    expect(toggle.querySelector(".toggle-tokens")?.textContent).toContain("950 out");
    unmount(component);
  });

  it("updates the header counts when the row changes while collapsed", async () => {
    childSessions.set("subagent-session-id", makeSession({ transcript_revision: "1" }));
    getMessages.mockResolvedValueOnce(reply("first step", 401));
    getSession.mockResolvedValue(makeSession());
    const { component, toggle } = await mountExpanded();
    toggle.click();
    await tick();

    childSessions.set(
      "subagent-session-id",
      makeSession({ transcript_revision: "2", message_count: 3, total_output_tokens: 950 }),
    );
    await tick();

    expect(toggle.textContent).toContain("3 messages");
    expect(toggle.querySelector(".toggle-tokens")?.textContent).toContain("950 out");
    unmount(component);
  });

  it("drops the older fetched counts when collapsed before a refresh replies", async () => {
    childSessions.set("subagent-session-id", makeSession({ transcript_revision: "1" }));
    getMessages.mockResolvedValueOnce(reply("first step", 401));
    getSession.mockResolvedValue(makeSession());
    const { component, toggle } = await mountExpanded();

    getMessages.mockReturnValueOnce(new Promise(() => {}));
    childSessions.set(
      "subagent-session-id",
      makeSession({ transcript_revision: "2", message_count: 3, total_output_tokens: 950 }),
    );
    await vi.waitFor(() => expect(getMessages).toHaveBeenCalledTimes(2));
    toggle.click();
    await tick();

    expect(toggle.textContent).toContain("3 messages");
    expect(toggle.querySelector(".toggle-tokens")?.textContent).toContain("950 out");
    unmount(component);
  });

  it("refreshes an expanded subagent that is not in the child list when the list reloads", async () => {
    getMessages.mockResolvedValueOnce(reply("first step", 501));
    getSession.mockResolvedValue(makeSession());
    const { component } = await mountExpanded();

    getMessages.mockResolvedValueOnce(reply("final answer", 502));
    childReloads.set("current", new Map());

    await vi.waitFor(() => expect(document.body.textContent).toContain("final answer"));
    unmount(component);
  });
});
