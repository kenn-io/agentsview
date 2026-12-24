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

const { getMessages, getSession, childSessions } = await vi.hoisted(async () => {
  // Reactive like the real store, so a changed child reaches the component.
  const { SvelteMap } = await import("svelte/reactivity");
  return {
    getMessages: vi.fn(),
    getSession: vi.fn(),
    childSessions: new SvelteMap<string, Session>(),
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
    childSessions,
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
  getMessages.mockReset();
  getSession.mockReset();
  modelAliases.set(undefined);

  document.body.innerHTML = "";
});

describe("SubagentInline", () => {
  it("routes child hooks to cards only when Hooks is visible", async () => {
    const original = new Set(ui.visibleBlocks);
    getMessages.mockResolvedValue({
      messages: [
        msg({
          is_system: true,
          source_type: "attachment",
          source_subtype: "hook_additional_context",
          content: "Content:\nchild hook context",
        }),
      ],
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
    getMessages.mockImplementationOnce(() => new Promise(() => {}));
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
      // Parsed content is cached by message id, so each reply needs its own.
      const reply = (content: string, id: number) => ({
        messages: [msg({ id, session_id: "subagent-session-id", role: "assistant", content })],
        count: 1,
      });
      childSessions.set("subagent-session-id", makeSession({ transcript_revision: "1" }));
      getMessages.mockResolvedValueOnce(reply("first step", 101));
      getSession.mockResolvedValue(makeSession());
      const component = mount(SubagentInline, {
        target: document.body,
        props: { sessionId: "subagent-session-id" },
      });
      await tick();
      const toggle = document.querySelector<HTMLButtonElement>(".subagent-toggle")!;
      toggle.click();
      await vi.waitFor(() => expect(document.body.textContent).toContain("first step"));

      let arrive!: (value: ReturnType<typeof reply>) => void;
      getMessages.mockImplementationOnce(() => new Promise((resolve) => (arrive = resolve)));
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

      arrive(reply("final answer", 102));
      await vi.waitFor(() => expect(document.body.textContent).toContain("final answer"));
      expect(document.querySelector(".subagent-toggle")?.textContent).toContain("2 messages");
      unmount(component);
    },
  );
});
