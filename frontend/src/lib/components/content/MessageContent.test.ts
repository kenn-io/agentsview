// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount, type ComponentProps } from "svelte";
import type { Session } from "../../api/types.js";
import type { DbMessage as Message } from "../../api/generated/index.js";
import { setLocale } from "../../i18n/index.js";
import { collectSearchBlocks } from "../../search/block-text.js";
import { domText } from "../../search/dom-text.js";
import { hasVisibleSegments } from "../../utils/content-parser.js";
import { router } from "../../stores/router.svelte.js";
import { sessionTiming } from "../../stores/sessionTiming.svelte.js";
import MessageContent from "./MessageContent.svelte";

const copyMock = vi.hoisted(() => vi.fn().mockResolvedValue(true));
const mermaidMock = vi.hoisted(() => vi.fn(() => ({ renderNow: vi.fn(), disconnect: vi.fn() })));
const forkMock = vi.hoisted(() => vi.fn());
const pinMock = vi.hoisted(() => vi.fn().mockResolvedValue(true));
const state = vi.hoisted(() => ({
  sessions: [] as Session[],
  view: (row: Session) => row,
  activeSession: null as Session | null,
  readOnly: false,
  isDesktop: false,
  remote: false,
  searching: false,
  searchChanged: () => {},
  hostSessionActionsAvailable: true,
}));
vi.mock("../../stores/messages.svelte.js", () => ({ messages: { sessionId: "", mainModel: "" } }));
const uiState = vi.hoisted(() => {
  const hidden = new Set<string>();
  return {
    hidden,
    alwaysShowYear: false,
    isBlockVisible: (type: string) => !hidden.has(type),
    hideBlock: (type: string) => hidden.add(type),
    showAllBlocks: () => hidden.clear(),
  };
});

vi.mock("../../stores/ui.svelte.js", () => ({
  ui: uiState,
}));

vi.mock("../../stores/pins.svelte.js", () => ({
  pins: { isPinned: () => false, togglePin: pinMock },
}));
vi.mock("../../stores/sessions.svelte.js", () => ({ sessions: state }));
vi.mock("../../stores/sync.svelte.js", () => ({ sync: state }));
vi.mock("../../stores/inSessionSearch.svelte.js", async () => {
  const { createSubscriber } = await import("svelte/reactivity");
  // Lets a test open and close find under a mounted message.
  const subscribe = createSubscriber((update) => {
    state.searchChanged = update;
  });
  return {
    inSessionSearch: {
      get isActive() {
        subscribe();
        return state.searching;
      },
      get debouncedQuery() {
        return state.searching ? "SearchTarget" : "";
      },
      navigationRevision: 0,
      isCurrentBlock: () => false,
      countForBlock: () => 0,
      currentOccurrence: () => -1,
    },
  };
});
vi.mock("../../api/runtime.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../api/runtime.js")>()),
  isRemoteConnection: () => state.remote,
}));
vi.mock("../../api/generated/index", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../api/generated/index")>()),
  SessionsService: { postApiV1SessionsByIdResume: forkMock },
}));
vi.mock("../../utils/clipboard.js", () => ({ copyToClipboard: copyMock }));
vi.mock("@kenn-io/kit-ui/utils/clipboard", () => ({ copyToClipboard: copyMock }));
vi.mock("@kenn-io/kit-ui/utils/markdown-mermaid", () => ({
  mermaidCodeFence: (code: string, lang: string) => {
    if (lang !== "mermaid") return undefined;
    const pre = document.createElement("pre");
    pre.className = "mermaid";
    pre.textContent = code;
    return pre.outerHTML;
  },
  initMarkdownMermaidRendering: mermaidMock,
}));
const components: ReturnType<typeof mount>[] = [];
let nextId = 220000;
function message(overrides: Partial<Message> = {}): Message {
  const content = overrides.content ?? "Token summary";
  return {
    has_context_tokens: false,
    has_output_tokens: false,
    id: nextId++,
    session_id: "session-1",
    ordinal: 0,
    role: "assistant",
    content,
    timestamp: "2026-02-20T12:30:00Z",
    has_thinking: false,
    thinking_text: "",
    has_tool_use: false,
    content_length: content.length,
    model: "claude-sonnet",
    token_usage: null,
    context_tokens: 0,
    output_tokens: 0,
    is_system: false,
    ...overrides,
  };
}
function session(overrides: Partial<Session> = {}): Session {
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
    id: "session-1",
    agent: "claude",
    project: "proj-a",
    machine: "test",
    first_message: "hello",
    started_at: "2026-02-20T12:30:00Z",
    ended_at: "2026-02-20T12:31:00Z",
    message_count: 3,
    user_message_count: 2,
    total_output_tokens: 0,
    peak_context_tokens: 0,
    is_automated: false,
    created_at: "2026-02-20T12:30:00Z",
    ...overrides,
  } as Session;
}
async function render(
  source = message(),
  props: Partial<ComponentProps<typeof MessageContent>> = {},
) {
  components.push(
    mount(MessageContent, { target: document.body, props: { message: source, ...props } }),
  );
  await tick();
}
async function click(selector: string) {
  const button = document.querySelector<HTMLButtonElement>(selector);
  expect(button).not.toBeNull();
  button!.click();
  await Promise.resolve();
  await tick();
}
const text = (selector: string) => document.querySelector(selector)?.textContent?.trim() ?? "";
beforeEach(() => {
  forkMock.mockReset();
  setLocale("en");
});
afterEach(async () => {
  for (const component of components.splice(0)) await unmount(component);
  document.body.replaceChildren();
  sessionTiming.reset();
  setLocale("en");
  vi.clearAllMocks();
  vi.unstubAllGlobals();
  state.sessions = [];
  state.activeSession = null;
  state.readOnly = false;
  state.remote = false;
  state.isDesktop = false;
  localStorage.removeItem("agentsview-server-url");
  Reflect.deleteProperty(window, "__KIT_UI_HOST_APP_LINK_BASE__");
  state.searching = false;
  state.hostSessionActionsAvailable = true;
  uiState.showAllBlocks();
  uiState.alwaysShowYear = false;
});

describe("MessageContent", () => {
  it("shows pasted prompt images and placeholders in attachment order", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise(() => {})),
    );
    const asset = `asset://${"a".repeat(64)}.png`;
    const inline = "data:image/gif;base64,R0lGODlh";
    const filename = `${"b".repeat(64)}.png`;
    const example = `![image](asset://${filename})`;
    const source = message({
      role: "user",
      content:
        `![image](${asset})\n[image unavailable]\n![image](${inline})\n\nReview both screenshots.` +
        "\n\n```md\n" +
        example,
    });
    const searchText = collectSearchBlocks(source)
      .map((block) => block.text)
      .join("\n");
    expect(searchText).toContain("Review both screenshots.");
    expect(searchText).not.toContain(filename);
    expect(searchText).not.toContain("a".repeat(64));
    expect(searchText).not.toContain("[image unavailable]");
    expect(searchText).not.toContain(inline);

    await render(source);
    // In Formatted, the picture line inside the open fence is code.
    await click(".prompt-mode button:nth-child(2)");
    const body = document.querySelector(".message-body")!;
    const images = body.querySelectorAll("img");
    expect(images).toHaveLength(2);
    expect(images[1]?.getAttribute("src")).toBe(inline);
    expect(body.querySelector("code")?.textContent).toContain("![image](");
    expect(body.querySelector("code")?.textContent).toContain(filename);
    const placeholder = body.querySelector(".image-unavailable")!;
    expect(placeholder.textContent).toBe("[image unavailable]");
    expect(images[0]!.compareDocumentPosition(placeholder)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(placeholder.compareDocumentPosition(images[1]!)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  });

  it("labels attached output and shows its text by the tool filter", async () => {
    const show = async () => {
      const target = document.createElement("div");
      components.push(
        mount(MessageContent, {
          target,
          props: { message: message({ role: "tool", content: "rotate the signing key" }) },
        }),
      );
      await tick();
      return target;
    };

    uiState.hideBlock("assistant");
    const shown = await show();
    expect(shown.querySelector(".role-label")?.textContent).toBe("Tool output");
    expect(shown.textContent).toContain("rotate the signing key");
    expect(shown.querySelector(".role-icon")?.textContent).toBe("T");

    uiState.showAllBlocks();
    uiState.hideBlock("tool");
    expect((await show()).textContent).not.toContain("rotate the signing key");
  });

  it("searches the text a file link is shown as", async () => {
    const source = message({ content: "See [tip.py](/home/me/app/tip.py:12)." });
    await render(source);
    const shown = domText(document.querySelector(".text-content")!);
    expect(shown).toContain("tip.py /home/me/app/tip.py:12");
    expect(collectSearchBlocks(source)[0]!.text).toBe(shown);
  });

  it("copies a message link without the current session filters", async () => {
    router.navigate("sessions", { project: "project-a", agent: "claude", desktop: "on" });
    try {
      await render(message({ session_id: "session-1", ordinal: 7 }));
      await click('[aria-label="Copy link to message"]');
      expect(copyMock).toHaveBeenCalledWith(`${window.location.origin}/sessions/session-1?msg=7`);
    } finally {
      window.history.replaceState(null, "", "/");
      window.dispatchEvent(new PopStateEvent("popstate"));
    }
  });

  it("copies a browser link under the configured base path", async () => {
    const base = document.createElement("base");
    base.href = "/app/";
    document.head.appendChild(base);
    try {
      await render(message({ session_id: "session-1", ordinal: 7 }));
      await click('[aria-label="Copy link to message"]');
      expect(copyMock).toHaveBeenCalledWith(
        `${window.location.origin}/app/sessions/session-1?msg=7`,
      );
    } finally {
      base.remove();
    }
  });

  it("copies a local desktop deep link", async () => {
    state.isDesktop = true;
    await render(message({ session_id: "codex:session-1", ordinal: 7 }));
    await click('[aria-label="Copy link to message"]');
    expect(copyMock).toHaveBeenCalledWith("agentsview://sessions/codex%3Asession-1?msg=7");
  });

  it("copies a link to the selected remote server", async () => {
    state.isDesktop = true;
    Object.defineProperty(window, "__KIT_UI_HOST_APP_LINK_BASE__", {
      value: "host://app/",
      configurable: true,
    });
    localStorage.setItem("agentsview-server-url", "https://example.org/archive/");
    const base = document.createElement("base");
    base.href = "/desktop/";
    document.head.appendChild(base);
    try {
      await render(message({ session_id: "session-1", ordinal: 7 }));
      await click('[aria-label="Copy link to message"]');
      expect(copyMock).toHaveBeenCalledWith("https://example.org/archive/sessions/session-1?msg=7");
    } finally {
      base.remove();
    }
  });

  it("copies a host app link when a host app sets a link base", async () => {
    Object.defineProperty(window, "__KIT_UI_HOST_APP_LINK_BASE__", {
      value: "host://app/",
      configurable: true,
    });
    await render(message({ session_id: "codex:session-1", ordinal: 7 }));
    await click('[aria-label="Copy link to message"]');
    expect(copyMock).toHaveBeenCalledWith("host://app/sessions/codex/session-1?msg=7");
  });

  it("copies a host app link", async () => {
    state.isDesktop = true;
    Object.defineProperty(window, "__KIT_UI_HOST_APP_LINK_BASE__", {
      value: "host://app/",
      configurable: true,
    });
    const base = document.createElement("base");
    base.href = "/app/";
    document.head.appendChild(base);
    try {
      await render(message({ session_id: "codex:session-1", ordinal: 7 }));
      await click('[aria-label="Copy link to message"]');
      expect(copyMock).toHaveBeenCalledWith("host://app/sessions/codex/session-1?msg=7");
    } finally {
      base.remove();
    }
  });

  it("offers message links when mutations are disabled", async () => {
    await render(message({ ordinal: 7 }), { allowMutations: false });
    await click('[aria-label="Copy link to message"]');
    expect(copyMock).toHaveBeenCalledWith(`${window.location.origin}/sessions/session-1?msg=7`);
  });

  it("shows the year in message timestamps when enabled", async () => {
    uiState.alwaysShowYear = true;
    await render(message());
    expect(text(".timestamp")).toContain("2026");
  });

  it("shows pin success only after persistence", async () => {
    let resolve!: (saved: boolean) => void;
    pinMock.mockReturnValueOnce(
      new Promise<boolean>((done) => {
        resolve = done;
      }),
    );
    await render(message({ id: 47, session_id: "pin-session", ordinal: 6 }));
    await click(".pin-btn");
    expect(pinMock).toHaveBeenCalledExactlyOnceWith("pin-session", 47, 6);
    expect(text(".pin-feedback")).toBe("");
    resolve(true);
    await Promise.resolve();
    await tick();
    expect(text(".pin-feedback")).toBe("Pinned");
    pinMock.mockRejectedValueOnce(new Error("archive is read-only while it rebuilds"));
    await click(".pin-btn");
    expect(pinMock).toHaveBeenLastCalledWith("pin-session", 47, 6);
    expect(text(".pin-feedback")).toBe("archive is read-only while it rebuilds");
  });

  it("omits duration for legacy calls without stored timing", async () => {
    await render(message({ content: "[Bash]\npwd", has_tool_use: true }));
    expect(document.querySelector(".tool-duration")).toBeNull();
  });

  it.each([
    { duration: 2000, running: false, label: "2.0s" },
    { duration: 0, running: false, label: "0ms" },
    { duration: null, running: false, label: "unknown" },
    { duration: null, running: true, label: "running" },
    { duration: null, running: true, turnDurationMs: 5000, label: "unknown" },
  ])(
    "uses the call evidence for $label, running=$running",
    async ({ duration, running, turnDurationMs, label }) => {
      sessionTiming.timing = {
        session_id: "session-1",
        total_duration_ms: 6000,
        tool_duration_ms: duration ?? 0,
        turn_count: 1,
        tool_call_count: 1,
        subagent_count: 0,
        slowest_call: null,
        by_category: [],
        activity: [],
        activity_totals: {
          tool_ms: duration ?? 0,
          unattributed_ms: 6000 - (duration ?? 0),
        },
        running,
        turns: [
          {
            message_id: 1,
            ordinal: 0,
            started_at: "2026-02-20T12:30:00Z",
            duration_ms: turnDurationMs ?? (running ? null : 5000),
            primary_category: "Bash",
            calls: [
              {
                call_index: 0,
                tool_use_id: "call-1",
                tool_name: "Bash",
                category: "Bash",
                duration_ms: duration,
                is_parallel: false,
                input_preview: "pwd",
              },
            ],
          },
        ],
      };
      await render(
        message({
          id: 1,
          content: "",
          has_tool_use: true,
          tool_calls: [
            {
              call_index: 0,
              tool_use_id: "call-1",
              tool_name: "Bash",
              category: "Bash",
              input_json: '{"command":"pwd"}',
            },
          ],
        }),
      );

      const actual = document.querySelector(".tool-duration")?.textContent?.trim();
      if (label === "running") expect(actual).toMatch(/^running /);
      else if (label === "unknown") expect(actual).toBeUndefined();
      else expect(actual).toBe(label);
    },
  );

  it.each([
    [
      "inline teammate",
      '<teammate-message teammate_id="t">reply</teammate-message>',
      {},
      false,
      "Teammate",
      "T",
    ],
    ["ordinary user", "Please summarize this.", {}, false, "User", "U"],
    [
      "teammate ancestry",
      "ordinary",
      { first_message: "<teammate-message>hello</teammate-message>" },
      false,
      "Teammate",
      "T",
    ],
    [
      "subagent ancestry",
      '<teammate-message teammate_id="t">reply</teammate-message>',
      { relationship_type: "subagent" },
      false,
      "Agent",
      "S",
    ],
    ["embedded subagent", "ordinary", {}, true, "Agent", "S"],
    [
      "quoted XML",
      '```xml\n<teammate-message teammate_id="t">reply</teammate-message>\n```',
      {},
      false,
      "User",
      "U",
    ],
  ] as const)(
    "keeps %s role and icon",
    async (_name, content, overrides, isSubagentContext, label, icon) => {
      state.sessions = [session(overrides)];
      await render(message({ role: "user", content }), { isSubagentContext });
      expect(text(".role-label")).toBe(label);
      expect(text(".role-icon")).toBe(icon);
    },
  );
  it.each([
    ["subagent", "continuation", "Agent"],
    ["subagent", "fork", "Agent"],
    ["teammate", "continuation", "Teammate"],
    ["teammate", "fork", "Teammate"],
  ] as const)("labels a shared %s %s by its ancestry", async (kind, relation, label) => {
    state.sessions = [
      session({ id: "ordinary-parent" }),
      session({
        id: "agent-parent",
        relationship_type: kind === "subagent" ? "subagent" : undefined,
        first_message: kind === "teammate" ? "<teammate-message>hello</teammate-message>" : "hello",
      }),
      session({
        relationship_type: relation,
        parent_session_ids: ["agent-parent", "ordinary-parent"],
      }),
    ];
    await render(message({ role: "user", content: "Continue the work." }));
    expect(text(".role-label")).toBe(label);
  });

  it("uses the contextual parent instead of a different proven parent", async () => {
    state.sessions = [
      session({ id: "subagent-parent", relationship_type: "subagent" }),
      session({
        id: "teammate-parent",
        first_message: "<teammate-message>hello</teammate-message>",
      }),
    ];
    await render(message({ role: "user", content: "Continue the work." }), {
      session: session({
        relationship_type: "continuation",
        parent_session_id: "teammate-parent",
        parent_session_ids: ["subagent-parent", "teammate-parent"],
      }),
    });
    expect(text(".role-label")).toBe("Teammate");
  });

  it("keeps differently classified rows separate in one document", async () => {
    state.sessions = [session(), session({ id: "child", relationship_type: "subagent" })];
    await render(
      message({
        role: "user",
        content: '<teammate-message teammate_id="t">reply</teammate-message>',
      }),
    );
    await render(message({ role: "user", content: "normal" }));
    await render(message({ role: "user", session_id: "child", content: "child" }));
    expect(
      Array.from(document.querySelectorAll(".role-label"), (node) => node.textContent?.trim()),
    ).toEqual(["Teammate", "User", "Agent"]);
  });
  it("localizes controls without translating user content", async () => {
    setLocale("zh-CN");
    await render(message({ role: "user", content: "Do not translate this prompt." }));
    expect(text(".role-label")).toBe("用户");
    expect(document.querySelector(".role-icon")?.getAttribute("style")).toContain(
      "var(--role-user-accent-foreground)",
    );
    expect(document.querySelector('button[aria-label="复制消息"]')?.getAttribute("title")).toBe(
      "复制消息",
    );
    expect(document.querySelector(".pin-btn")?.getAttribute("title")).toBe("固定消息");
    expect(document.body.textContent).toContain("Do not translate this prompt.");
  });
  it("localizes assistant and thinking labels", async () => {
    setLocale("zh-CN");
    await render(
      message({
        content: "[Thinking]\nInternal reasoning.\n[/Thinking]\n\nVisible response.",
        has_thinking: true,
      }),
    );
    expect(text(".role-label")).toBe("助手");
    expect(text(".thinking-label")).toBe("思考");
    expect(document.body.textContent).toContain("Visible response.");
  });
  it("reports compact token totals", async () => {
    await render(
      message({
        context_tokens: 2400,
        output_tokens: 180,
        has_context_tokens: true,
        has_output_tokens: true,
      }),
    );
    expect(text(".message-tokens").replace(/\s+/g, " ")).toBe("2.4K ctx / 180 out");
  });
  it("uses the assistant accent foreground", async () => {
    await render();
    expect(document.querySelector(".role-icon")?.getAttribute("style")).toContain(
      "var(--role-assistant-accent-foreground)",
    );
  });
  it("shows the missing context placeholder", async () => {
    await render(
      message({ output_tokens: 180, has_context_tokens: false, has_output_tokens: true }),
    );
    expect(text(".message-tokens").replace(/\s+/g, " ")).toBe("— ctx / 180 out");
  });
  it("copies exact fenced code, retaining the controlled icon-only button", async () => {
    const code = "const answer = 42;\n";
    await render(message({ content: `Here is code:\n\n\`\`\`ts\n${code}\`\`\`` }));
    await click('button[aria-label="Copy code block"]');
    expect(copyMock).toHaveBeenCalledWith(code);
    const button = document.querySelector('button[aria-label="Copied code block"]');
    expect(button?.querySelector("svg")).not.toBeNull();
    expect(button?.textContent?.trim()).toBe("");
  });
  it("forwards the header copy and updates its labels", async () => {
    await render();
    await click('button[aria-label="Copy message"]');
    expect(copyMock).toHaveBeenCalledTimes(1);
    expect(copyMock.mock.calls[0]?.[0]).toContain("Token summary");
    expect(
      document.querySelector('button[aria-label="Copied message"]')?.getAttribute("title"),
    ).toBe("Copied!");
  });
  it.each([false, true])(
    "forks from the selected ordinal in local read-only=%s",
    async (readOnly) => {
      state.readOnly = readOnly;
      state.sessions = [session()];
      const command = "claude < '/tmp/session-1-ordinal-1.txt'";
      forkMock.mockResolvedValueOnce({ launched: false, command, cwd: "/tmp/project" });
      await render(message({ ordinal: 1 }));
      await click(".fork-btn");
      expect(forkMock).toHaveBeenCalledWith(
        { id: "session-1" },
        {
          ...(readOnly ? { command_only: true } : {}),
          from_ordinal: 1,
          fork_session: true,
        },
      );
      await vi.waitFor(() => expect(copyMock).toHaveBeenCalledWith(command));
      expect(text(".fork-feedback")).not.toBe("");
    },
  );
  it("hides message-point resume when host actions are unavailable", async () => {
    state.hostSessionActionsAvailable = false;
    state.sessions = [session()];
    await render(message({ ordinal: 1 }));
    expect(document.querySelector(".fork-btn")).toBeNull();
  });
  it("hides forking in remote read-only mode", async () => {
    state.readOnly = true;
    state.remote = true;
    state.sessions = [session()];
    await render();
    expect(document.querySelector(".fork-btn")).toBeNull();
  });
  it.each([session({ id: "child", agent: "codex" }), null])(
    "does not borrow parent fork support for embedded metadata %s",
    async (child) => {
      state.activeSession = session();
      await render(message({ session_id: "child" }), { session: child, isSubagentContext: true });
      expect(document.querySelector(".fork-btn")).toBeNull();
    },
  );
  it("routes mermaid source to the diagram renderer normally", async () => {
    await render(message({ content: "Mermaid diagram:\n\n```mermaid\ngraph TD\nA-->B\n```" }));
    await tick();
    expect(text(".mermaid-block pre.mermaid")).toBe("graph TD\nA-->B");
    expect(mermaidMock).toHaveBeenCalledTimes(1);
  });
  it("exposes mermaid source as searchable code during find", async () => {
    state.searching = true;
    await render(message({ content: "```mermaid\ngraph TD\nA-->SearchTarget\n```" }), {
      searchOrdinal: 0,
    });
    expect(mermaidMock).not.toHaveBeenCalled();
    expect(text(".code-content")).toContain("A-->SearchTarget");
    expect(text(".code-lang")).toBe("mermaid");
    expect(document.querySelector("mark")).toBeNull();
  });
});

describe("MessageContent typed prompts", () => {
  const typed =
    "Why does __init__.py fail here?\n\ndef load(path):\n    if path:\n        return path\n\n# install deps first";
  const shown = () => document.querySelector(".text-content")!.textContent;
  const control = () => document.querySelector(".prompt-mode");

  it("shows a prompt as typed", async () => {
    await render(message({ role: "user", content: typed }));
    expect(shown()).toBe(typed);
    expect(document.querySelector(".text-content h1, .text-content strong")).toBeNull();
  });

  it("switches a prompt between formatted and raw", async () => {
    await render(message({ role: "user", content: typed }));
    await click(".prompt-mode button:nth-child(2)");
    expect(text(".text-content h1")).toBe("install deps first");
    await click(".prompt-mode button:first-child");
    expect(shown()).toBe(typed);
  });

  it.each([
    ["one line break", "\n", "  then stop"],
    ["a blank line", "\n\n", "\n  then stop"],
  ])("keeps %s typed after a code block", async (_, breaks, after) => {
    const content = `Run\n\`\`\`sh\nls\n\`\`\`${breaks}  then stop`;
    await render(message({ role: "user", content }));
    expect(document.querySelectorAll(".text-content")[1]!.textContent).toBe(after);
  });

  it("shows a picture that follows a fence left open", async () => {
    const picture = "![image](data:image/gif;base64,R0lGODlh)";
    await render(message({ role: "user", content: `\`\`\`\nls\n${picture}` }));
    expect(document.querySelector(".message-body > .tool-images img")).not.toBeNull();
    expect(shown()).toBe("```\nls\n");
  });

  it("keeps pictures before and after the text in the order attached", async () => {
    const first = "data:image/gif;base64,R0lGODlh";
    const second = "data:image/png;base64,iVBORw0KGgo=";
    const content = `![image](${first})\n\nwhich is newer?\n![image](${second})`;
    await render(message({ role: "user", content }));
    const images = [...document.querySelectorAll(".message-body img")];
    expect(images.map((image) => image.getAttribute("src"))).toEqual([first, second]);
    expect(images[0]!.compareDocumentPosition(document.querySelector(".text-content")!)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING,
    );
  });

  it("searches exactly the typed text around pictures", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise(() => {})),
    );
    const picture = `![image](asset://${"a".repeat(64)}.png)`;
    const content = `${picture}\n\nwhat is __this__?\n${picture}\n  and this\n[image unavailable]`;
    const source = message({ role: "user", content });
    state.searching = true;
    await render(source, { searchOrdinal: 0 });
    const searched = [...document.querySelectorAll(".text-content")].map((el) => domText(el));
    expect(searched).toEqual(["what is __this__?\n", "  and this\n"]);
    expect(collectSearchBlocks(source).map((block) => block.text)).toEqual(searched);
    expect(collectSearchBlocks(source).map((block) => block.key)).toEqual(["0:text:0", "0:text:2"]);
    expect(text(".image-unavailable")).toBe("[image unavailable]");
    expect(document.querySelector(".message-body")!.textContent).not.toContain("asset://");
  });

  it("keeps a prompt that looks like hidden thinking, with its switch", async () => {
    uiState.hideBlock("thinking");
    const content = "[Thinking]\nwhy this marker?\n[/Thinking]";
    const source = message({ role: "user", content });
    expect(hasVisibleSegments(source, uiState.isBlockVisible)).toBe(true);
    await render(source);
    await click(".prompt-mode button:nth-child(2)");
    await click(".prompt-mode button:first-child");
    expect(shown()).toBe(content);
  });

  it("keeps Markdown and no control for replies and shell commands", async () => {
    await render(message({ content: typed }));
    expect(text(".text-content h1")).toBe("install deps first");
    expect(control()).toBeNull();
    for (const content of [
      "<bash-input>pwd</bash-input>",
      "<system-reminder>\nContext\n</system-reminder>\n\n<bash-input>pwd</bash-input>",
    ]) {
      document.body.replaceChildren();
      await render(message({ role: "user", content }));
      expect(text(".text-content")).toContain("!pwd");
      expect(control()).toBeNull();
    }
  });

  it("shows a question that only opens with a shell wrapper as typed", async () => {
    const content =
      "<bash-input>pwd</bash-input> or <bash-input>ls</bash-input> for __init__.py?\n# why";
    await render(message({ role: "user", content }));
    expect(shown()).toBe(content);
    expect(control()).not.toBeNull();
  });

  it("shows the indexed raw text during find, then the formatted pick again", async () => {
    const source = message({ role: "user", content: typed });
    await render(source, { searchOrdinal: 0 });
    await click(".prompt-mode button:nth-child(2)");
    const find = async (searching: boolean) => {
      state.searching = searching;
      state.searchChanged();
      await tick();
    };
    await find(true);
    expect(domText(document.querySelector(".text-content")!)).toBe(
      collectSearchBlocks(source)[0]!.text,
    );
    expect(control()).toBeNull();
    await find(false);
    expect(text(".text-content h1")).toBe("install deps first");
  });
});

describe("MessageContent folded harness envelopes", () => {
  /** Clicks the summary and waits for the details element's async toggle event. */
  async function toggleFold(fold: HTMLDetailsElement | null) {
    const summary = fold?.querySelector("summary");
    expect(summary).toBeTruthy();
    const toggled = new Promise((resolve) =>
      fold?.addEventListener("toggle", resolve, { once: true }),
    );
    summary?.click();
    await toggled;
    await tick();
  }

  const instructions = "<t3_code_instructions>\nHarness rules body\n</t3_code_instructions>";
  const request = "<user_request>\nPlease fix the bug\n</user_request>";
  const content = `${instructions}\n\n${request}`;

  it("shows the tag folded with the request visible, and expands on click", async () => {
    await render(message({ role: "user", content }));
    const fold = document.querySelector<HTMLDetailsElement>("details.xml-fold");
    const toggle = fold?.querySelector("summary");
    expect(fold?.open).toBe(false);
    expect(toggle?.getAttribute("title")).toBe("Expand <t3_code_instructions>");
    expect(toggle?.getAttribute("aria-label")).toBe("t3 code instructions");
    expect(toggle?.textContent).toContain("<t3_code_instructions ... />");
    expect(document.body.textContent).not.toContain("Harness rules body");
    expect(text(".text-content")).toContain("Please fix the bug");

    await toggleFold(fold);
    expect(fold?.open).toBe(true);
    expect(text(".xml-fold-body")).toBe("Harness rules body");
    expect(toggle?.getAttribute("title")).toBe("Collapse <t3_code_instructions>");
    expect(toggle?.getAttribute("aria-label")).toBe("t3 code instructions");

    await toggleFold(fold);
    expect(fold?.open).toBe(false);
    expect(document.querySelector(".xml-fold-body")).toBeNull();
  });

  it("reads <tag ... /> while folded, and <tag> over the text and </tag> while open", async () => {
    await render(message({ role: "user", content }));
    const fold = document.querySelector<HTMLDetailsElement>("details.xml-fold");
    const tag = () => fold?.querySelector("summary .tag")?.textContent;
    expect(tag()).toBe("<t3_code_instructions ... />");
    expect(fold?.textContent).not.toContain("</t3_code_instructions>");

    await toggleFold(fold);
    expect(tag()).toBe("<t3_code_instructions>");
    expect(text(".xml-fold .closing")).toBe("</t3_code_instructions>");
  });

  it("folds the blocks that end a message after the typed request", async () => {
    const tail =
      "<runtime_info>harness</runtime_info>\n\n<pull_request_linking>\nlinks\n</pull_request_linking>";
    await render(message({ role: "user", content: `${instructions}\n\n${request}\n\n${tail}` }));
    const labels = [...document.querySelectorAll("details.xml-fold summary")].map(
      (summary) => summary.querySelector(".tag")?.textContent,
    );
    expect(labels).toEqual([
      "<t3_code_instructions ... />",
      "<runtime_info ... />",
      "<pull_request_linking ... />",
    ]);
    expect(text(".text-content")).toContain("Please fix the bug");
    expect(document.body.textContent).not.toContain("links");
    const runs = [...document.querySelectorAll(".xml-fold-run")].map(
      (run) => run.querySelectorAll("details.xml-fold").length,
    );
    expect(runs).toEqual([1, 2]);
  });

  it("keeps an expanded fold out of the find highlights", async () => {
    state.searching = true;
    await render(message({ role: "user", content }), { searchOrdinal: 0 });
    await toggleFold(document.querySelector<HTMLDetailsElement>("details.xml-fold"));
    expect(text(".xml-fold-body")).toBe("Harness rules body");
    expect(document.querySelector(".text-content[data-search-block]")).not.toBeNull();
    expect(document.querySelector(".xml-fold [data-search-block]")).toBeNull();
  });

  it("hides the folded tag with its turn when the user filter is off", async () => {
    uiState.hideBlock("user");
    try {
      await render(
        message({
          role: "user",
          content: "![image](data:image/gif;base64,R0lGODlh)\n\n" + content,
        }),
      );
      expect(document.querySelector(".xml-fold")).toBeNull();
      expect(document.querySelector(".tool-images")).toBeNull();
    } finally {
      uiState.showAllBlocks();
    }
  });

  it("does not fold the same block in an assistant answer", async () => {
    await render(message({ role: "assistant", content }));
    expect(document.querySelector(".xml-fold")).toBeNull();
  });

  it("keeps an instructions example the person typed visible with the system filter off", async () => {
    uiState.hideBlock("system");
    try {
      await render(
        message({
          role: "user",
          content:
            "<t3_code_instructions>my example</t3_code_instructions>\nPlease explain this element.",
        }),
      );
      expect(document.querySelector(".xml-fold")).toBeNull();
      expect(text(".text-content")).toContain("my example");
    } finally {
      uiState.showAllBlocks();
    }
  });

  it("hides the folded tag with the system filter", async () => {
    uiState.hideBlock("system");
    try {
      await render(message({ role: "user", content }));
      expect(document.querySelector(".xml-fold")).toBeNull();
      expect(text(".text-content")).toContain("Please fix the bug");
    } finally {
      uiState.showAllBlocks();
    }
  });
});

describe("MessageContent filtered code fences", () => {
  function renderFilteredMessage(content: string, props: Record<string, unknown> = {}) {
    return mount(MessageContent, {
      target: document.body,
      props: {
        message: message({
          id: 9400,
          content,
          content_length: content.length,
        }),
        ...props,
      },
    });
  }

  function normalizedText(node: Element | null | undefined): string {
    return node?.textContent?.replace(/\s+/g, " ").trim() ?? "";
  }

  it("renders an inline collapsed placeholder and preserves prose order", async () => {
    uiState.hideBlock("code");
    const content = [
      "Before the fence.",
      "",
      "```latex",
      "\\subsection{Deployment Considerations}",
      "\\label{subsec:deployment}",
      "```",
      "",
      "After the fence.",
    ].join("\n");

    const component = renderFilteredMessage(content);
    await tick();

    const block = document.querySelector<HTMLElement>(".code-fence-block");
    const toggle = block?.querySelector<HTMLButtonElement>(".code-fence-toggle");
    expect(block).not.toBeNull();
    expect(toggle).not.toBeNull();
    expect(toggle!.getAttribute("aria-expanded")).toBe("false");
    expect(normalizedText(toggle)).toBe("Code block collapsed · latex · Expand");
    expect(block!.querySelector(".code-content")).toBeNull();

    const sequence = Array.from(
      document.querySelectorAll<HTMLElement>(
        ".message-body > .text-content, .message-body > .code-fence-block",
      ),
    ).map((node) =>
      node.classList.contains("code-fence-block") ? "code" : (node.textContent?.trim() ?? ""),
    );
    expect(sequence).toEqual(["Before the fence.", "code", "After the fence."]);

    unmount(component);
  });

  it("omits the language from the placeholder when the fence has none", async () => {
    uiState.hideBlock("code");
    const content = ["```", "plain text", "```"].join("\n");

    const component = renderFilteredMessage(content);
    await tick();

    const toggle = document.querySelector<HTMLButtonElement>(".code-fence-toggle");
    expect(normalizedText(toggle)).toBe("Code block collapsed · Expand");
    expect(normalizedText(toggle)).not.toContain("undefined");

    unmount(component);
  });

  it("expands and collapses only the clicked fence", async () => {
    uiState.hideBlock("code");
    const content = [
      "First:",
      "",
      "```latex",
      "\\alpha",
      "```",
      "",
      "Middle",
      "",
      "```python",
      "print('x')",
      "```",
      "",
      "Last",
    ].join("\n");

    const component = renderFilteredMessage(content);
    await tick();

    let blocks = document.querySelectorAll<HTMLElement>(".code-fence-block");
    expect(blocks).toHaveLength(2);

    blocks[0]!.querySelector<HTMLButtonElement>(".code-fence-toggle")!.click();
    await tick();

    blocks = document.querySelectorAll<HTMLElement>(".code-fence-block");
    expect(blocks[0]!.querySelector(".code-content")?.textContent).toContain("\\alpha");
    expect(normalizedText(blocks[0]!.querySelector(".code-fence-toggle"))).toContain("Collapse");
    expect(blocks[0]!.querySelector(".code-fence-toggle")?.getAttribute("aria-expanded")).toBe(
      "true",
    );
    expect(blocks[1]!.querySelector(".code-content")).toBeNull();

    blocks[1]!.querySelector<HTMLButtonElement>(".code-fence-toggle")!.click();
    await tick();

    blocks = document.querySelectorAll<HTMLElement>(".code-fence-block");
    expect(blocks[1]!.querySelector(".code-content")?.textContent).toContain("print('x')");
    expect(blocks[0]!.querySelector(".code-content")?.textContent).toContain("\\alpha");

    blocks[0]!.querySelector<HTMLButtonElement>(".code-fence-toggle")!.click();
    await tick();

    blocks = document.querySelectorAll<HTMLElement>(".code-fence-block");
    expect(blocks[0]!.querySelector(".code-content")).toBeNull();
    expect(blocks[1]!.querySelector(".code-content")?.textContent).toContain("print('x')");

    unmount(component);
  });

  it("localizes the collapsed placeholder in Simplified Chinese", async () => {
    setLocale("zh-CN");
    uiState.hideBlock("code");
    const content = ["```latex", "\\subsection{Deployment Considerations}", "```"].join("\n");

    const component = renderFilteredMessage(content);
    await tick();

    const toggle = document.querySelector<HTMLButtonElement>(".code-fence-toggle");
    expect(normalizedText(toggle)).toBe("代码块已折叠 · latex · 展开");

    unmount(component);
  });

  it("keeps filtered code excluded from search while allowing manual expansion", async () => {
    state.searching = true;
    uiState.hideBlock("code");
    const content = [
      "Before the fence.",
      "",
      "```latex",
      "\\subsection{Deployment Considerations}",
      "```",
      "",
      "After the fence.",
    ].join("\n");

    const component = renderFilteredMessage(content, {
      searchOrdinal: 0,
    });
    await tick();

    expect(document.querySelector(".code-content")).toBeNull();
    document.querySelector<HTMLButtonElement>(".code-fence-toggle")!.click();
    await tick();
    expect(document.querySelector(".code-fence-block [data-search-block]")).toBeNull();
    expect(document.querySelector(".code-content")?.textContent).toContain(
      "\\subsection{Deployment Considerations}",
    );

    unmount(component);
  });

  it("routes an expanded filtered mermaid fence through MermaidBlock", async () => {
    uiState.hideBlock("code");
    const content = ["Mermaid diagram:", "", "```mermaid", "graph TD", "A-->B", "```"].join("\n");

    const component = renderFilteredMessage(content);
    await tick();

    const toggle = document.querySelector<HTMLButtonElement>(".code-fence-toggle");
    expect(normalizedText(toggle)).toBe("Code block collapsed · mermaid · Expand");

    toggle!.click();
    await tick();
    await tick();

    expect(mermaidMock).toHaveBeenCalledTimes(1);
    expect(document.querySelector(".mermaid-block pre.mermaid")?.textContent).toContain("graph TD");
    expect(document.querySelector(".code-content")).toBeNull();

    unmount(component);
  });

  it("copies the raw fence source after expanding it from the placeholder", async () => {
    uiState.hideBlock("code");
    const code = "const answer = 42;\n";
    const content = ["```ts", code.trimEnd(), "```"].join("\n");

    const component = renderFilteredMessage(content);
    await tick();

    document.querySelector<HTMLButtonElement>(".code-fence-toggle")!.click();
    await tick();

    const copyButton = document.querySelector<HTMLButtonElement>(
      'button.kit-copy-btn[aria-label="Copy code block"]',
    );
    expect(copyButton).not.toBeNull();
    copyButton!.click();
    await Promise.resolve();
    await tick();

    expect(copyMock).toHaveBeenCalledWith(code);

    unmount(component);
  });
});

const docbankLookup = vi.hoisted(() =>
  vi.fn().mockResolvedValue({ integration: "disabled", occurrences: [] }),
);
vi.mock("../../api/generated/sessions/sessions.js", () => ({
  getApiV1SessionsByIdFileReferences: docbankLookup,
}));

it("shows tracked Docbank evidence under the matching message", async () => {
  const { imageOccurrence, trackDocbank } = await import("./docbankTestHelpers.js");
  await trackDocbank({ integration: "enabled", occurrences: [imageOccurrence] });
  await render(message({ content: "What does this image show?" }), { session: session() });
  expect(document.querySelectorAll(".docbank-matches")).toHaveLength(1);
});

it("passes session, ordinal, and archive call index through parallel tools", async () => {
  const { imageOccurrence, trackDocbank } = await import("./docbankTestHelpers.js");
  await trackDocbank({
    integration: "enabled",
    occurrences: [
      {
        ...imageOccurrence,
        size: 3,
        tool_name: "Read",
        tool_use_id: "",
        call_index: 0,
        media_type: "image/png",
      },
      {
        ...imageOccurrence,
        size: 3,
        tool_name: "Read",
        tool_use_id: "",
        call_index: 1,
        media_type: "image/jpeg",
      },
    ],
  });
  await render(
    message({
      has_tool_use: true,
      tool_calls: [
        { tool_name: "Read", category: "read", result_content: "first", call_index: 0 },
        { tool_name: "Read", category: "read", result_content: "second", call_index: 1 },
      ],
    }),
    { session: session() },
  );
  for (const header of document.querySelectorAll<HTMLButtonElement>(".tool-header")) header.click();
  await tick();
  const rows = [...document.querySelectorAll(".docbank-matches")];
  expect(rows).toHaveLength(2);
  expect(rows[0]!.textContent).toContain("image/png");
  expect(rows[1]!.textContent).toContain("image/jpeg");
});
