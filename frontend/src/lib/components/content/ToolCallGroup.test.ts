// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { sessionTiming } from "../../stores/sessionTiming.svelte.js";
import { ui } from "../../stores/ui.svelte.js";
import { mount, tick, unmount } from "svelte";
import type { DbMessage as Message } from "../../api/generated/index.js";
// @ts-ignore
import ToolCallGroup from "./ToolCallGroup.svelte";

const copyMock = vi.hoisted(() => vi.fn().mockResolvedValue(true));
vi.mock("../../utils/clipboard.js", () => ({ copyToClipboard: copyMock }));
vi.mock("@kenn-io/kit-ui/utils/clipboard", () => ({ copyToClipboard: copyMock }));

function makeToolMessage(ordinal: number): Message {
  return {
    id: ordinal + 1,
    session_id: "s1",
    ordinal,
    role: "assistant",
    content: "",
    timestamp: new Date(ordinal * 1000).toISOString(),
    has_thinking: false,
    thinking_text: "",
    has_tool_use: true,
    content_length: 0,
    model: "",
    token_usage: null,
    context_tokens: 0,
    output_tokens: 0,
    has_context_tokens: false,
    has_output_tokens: false,
    tool_calls: [{ call_index: 0, category: "", tool_name: "bash" }],
    is_system: false,
  };
}

function makeParallelMessage(ordinal: number, calls: number): Message {
  const message = makeToolMessage(ordinal);
  message.tool_calls = Array.from({ length: calls }, (_, i) => ({
    call_index: i,
    tool_use_id: `call-${ordinal}-${i}`,
    category: "",
    tool_name: "bash",
  }));
  return message;
}

function shownOrdinals(): number[] {
  return [...document.querySelectorAll<HTMLElement>("[data-message-ordinal]")].map((el) =>
    Number(el.dataset.messageOrdinal),
  );
}

function footerButtons(): string[] {
  return [...document.querySelectorAll<HTMLButtonElement>(".group-more button")].map((button) =>
    button.textContent!.trim(),
  );
}

function clickFooter(label: string) {
  [...document.querySelectorAll<HTMLButtonElement>(".group-more button")]
    .find((button) => button.textContent!.trim() === label)!
    .click();
}

afterEach(() => {
  ui.selectedOrdinal = null;
  sessionTiming.reset();
  document.body.innerHTML = "";
});

describe("ToolCallGroup", () => {
  it("copies full Write and Edit inputs in a group", async () => {
    copyMock.mockClear();
    const content = [
      ...Array.from({ length: 249 }, (_, i) => `option_${i} = true`),
      "default_locale = fr",
    ].join("\n");
    const messages = [makeToolMessage(1), makeToolMessage(2)];
    messages[0]!.tool_calls = [
      {
        call_index: 0,
        tool_name: "Write",
        category: "Write",
        input_json: JSON.stringify({ content }),
      },
    ];
    messages[1]!.tool_calls = [
      {
        call_index: 0,
        tool_name: "Edit",
        category: "Edit",
        input_json: JSON.stringify({ old_string: "default_locale = en", new_string: content }),
      },
    ];
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    document.querySelector<HTMLButtonElement>('[aria-label="Copy tool calls"]')!.click();
    await tick();
    const copied = copyMock.mock.calls[0]![0] as string;
    expect(copied.match(/default_locale = fr/g)).toHaveLength(2);
    expect(copied).not.toContain("lines total");
    unmount(component);
  });
  it("copies links for each member and still copies the group", async () => {
    copyMock.mockClear();
    const messages = [makeToolMessage(7), makeToolMessage(9)];
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    for (const ordinal of [7, 9]) {
      document
        .querySelector<HTMLButtonElement>(
          `[data-message-ordinal="${ordinal}"] [aria-label="Copy link to message"]`,
        )!
        .click();
      await tick();
      expect(copyMock).toHaveBeenLastCalledWith(
        `${window.location.origin}/sessions/s1?msg=${ordinal}`,
      );
    }
    document.querySelector<HTMLButtonElement>('[aria-label="Copy tool calls"]')!.click();
    await tick();
    expect(copyMock).toHaveBeenCalledTimes(3);
    expect(copyMock.mock.calls[2]![0]).not.toContain("?msg=");
    unmount(component);
  });

  it("omits duration for legacy calls without stored timing", async () => {
    const message = makeToolMessage(1);
    message.tool_calls = [];
    message.content = "[Bash]\npwd";
    message.content_length = message.content.length;
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages: [message], timestamp: message.timestamp },
    });
    await tick();
    expect(document.querySelector(".tool-duration")).toBeNull();
    unmount(component);
  });

  it.each([
    { duration: 2000, running: false, label: "2.0s" },
    { duration: null, running: false, label: "unknown" },
    { duration: null, running: true, label: "running" },
    { duration: null, running: true, turnDurationMs: 5000, label: "unknown" },
  ])(
    "uses call evidence for $label, running=$running",
    async ({ duration, running, turnDurationMs, label }) => {
      const message = makeToolMessage(1);
      message.tool_calls = [
        {
          call_index: 0,
          tool_use_id: "call-1",
          tool_name: "Bash",
          category: "Bash",
          input_json: '{"command":"pwd"}',
        },
      ];
      sessionTiming.timing = {
        session_id: "s1",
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
            message_id: 2,
            ordinal: 1,
            started_at: message.timestamp,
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
      const component = mount(ToolCallGroup, {
        target: document.body,
        props: { messages: [message], timestamp: message.timestamp },
      });
      await tick();

      const actual = document.querySelector(".tool-duration")?.textContent?.trim();
      if (label === "running") expect(actual).toMatch(/^running /);
      else if (label === "unknown") expect(actual).toBeUndefined();
      else expect(actual).toBe(label);
      expect(document.querySelector(".group-label")?.textContent).toContain("1 tool call");
      unmount(component);
    },
  );

  it("renders the read-progress divider inside grouped tool rows", async () => {
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: {
        messages: [makeToolMessage(1), makeToolMessage(2)],
        timestamp: "2026-07-11T12:00:00Z",
        divider: {
          ordinal: 2,
          label: "New messages",
        },
      },
    });

    await tick();

    const divider = document.querySelector(".read-progress-divider");
    expect(divider?.textContent).toContain("New messages");
    expect(document.querySelector('[data-message-ordinal="2"]')).not.toBeNull();

    unmount(component);
  });

  it("shows the first 8 calls of a long group and pages through the rest", async () => {
    const messages = Array.from({ length: 12 }, (_, i) => makeToolMessage(i));
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    expect(shownOrdinals()).toEqual([0, 1, 2, 3, 4, 5, 6, 7]);
    expect(document.querySelector(".group-label")?.textContent).toBe("12 tool calls");
    expect(footerButtons()).toEqual(["show 4 more calls", "show all 12 calls"]);

    clickFooter("show 4 more calls");
    await tick();
    expect(shownOrdinals()).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11]);
    expect(footerButtons()).toEqual(["show fewer"]);

    clickFooter("show fewer");
    await tick();
    expect(shownOrdinals()).toEqual([0, 1, 2, 3, 4, 5, 6, 7]);

    clickFooter("show all 12 calls");
    await tick();
    expect(shownOrdinals()).toHaveLength(12);
    unmount(component);
  });

  it("pages the newest calls first when sorted newest first", async () => {
    const messages = Array.from({ length: 10 }, (_, i) => makeToolMessage(i));
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp, sortNewestFirst: true },
    });
    await tick();
    expect(shownOrdinals()).toEqual([9, 8, 7, 6, 5, 4, 3, 2]);
    unmount(component);
  });

  it("keeps a parallel batch whole when it crosses the limit", async () => {
    const messages = [1, 2, 3, 4].map((ordinal) => makeParallelMessage(ordinal, 3));
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    // 3 + 3 + 3 = 9 calls shown: the third batch is not split at 8.
    expect(shownOrdinals()).toEqual([1, 2, 3]);
    expect(document.querySelectorAll(".tool-block")).toHaveLength(9);
    expect(footerButtons()).toEqual(["show 3 more calls", "show all 12 calls"]);
    unmount(component);
  });

  it("shows no footer for a group at the limit", async () => {
    const messages = Array.from({ length: 8 }, (_, i) => makeToolMessage(i));
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    expect(shownOrdinals()).toHaveLength(8);
    expect(document.querySelector(".group-more")).toBeNull();
    unmount(component);
  });

  it("reveals a selected message past the limit", async () => {
    const messages = Array.from({ length: 12 }, (_, i) => makeToolMessage(i));
    ui.selectedOrdinal = 10;
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    expect(shownOrdinals()).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10]);
    expect(footerButtons()).toEqual(["show 1 more call", "show all 12 calls", "show fewer"]);
    unmount(component);
  });

  it("puts each member's link button in its first tool row", async () => {
    const messages = [makeToolMessage(1), makeParallelMessage(2, 2)];
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    for (const ordinal of [1, 2]) {
      const rows = document.querySelectorAll(
        `[data-message-ordinal="${ordinal}"] .tool-header-row`,
      );
      expect(rows[0]!.querySelectorAll('[aria-label="Copy link to message"]')).toHaveLength(1);
      expect(
        document.querySelectorAll(
          `[data-message-ordinal="${ordinal}"] [aria-label="Copy link to message"]`,
        ),
      ).toHaveLength(1);
    }
    unmount(component);
  });

  it("offers show fewer after a partial expansion of a very long group", async () => {
    const messages = Array.from({ length: 20 }, (_, i) => makeToolMessage(i));
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    clickFooter("show 8 more calls");
    await tick();
    expect(shownOrdinals()).toHaveLength(16);
    expect(footerButtons()).toEqual(["show 4 more calls", "show all 20 calls", "show fewer"]);
    clickFooter("show fewer");
    await tick();
    expect(shownOrdinals()).toHaveLength(8);
    unmount(component);
  });

  it("collapses a group held open by a selected call and drops that selection", async () => {
    const messages = Array.from({ length: 12 }, (_, i) => makeToolMessage(i));
    ui.selectedOrdinal = 10;
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    clickFooter("show fewer");
    await tick();
    expect(ui.selectedOrdinal).toBeNull();
    expect(shownOrdinals()).toEqual([0, 1, 2, 3, 4, 5, 6, 7]);
    unmount(component);
  });

  it("keeps a selection on the first page when collapsing", async () => {
    const messages = Array.from({ length: 12 }, (_, i) => makeToolMessage(i));
    ui.selectedOrdinal = 3;
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    clickFooter("show all 12 calls");
    await tick();
    clickFooter("show fewer");
    await tick();
    expect(ui.selectedOrdinal).toBe(3);
    unmount(component);
  });

  it("shows every call of the group holding the latest message while following", async () => {
    const messages = Array.from({ length: 12 }, (_, i) => makeToolMessage(i));
    const component = mount(ToolCallGroup, {
      target: document.body,
      props: { messages, timestamp: messages[0]!.timestamp, revealLatest: true },
    });
    await tick();
    expect(shownOrdinals()).toHaveLength(12);
    expect(footerButtons()).toEqual(["show fewer"]);
    unmount(component);
  });

  it("keeps footer clicks from reaching the row's selection handler", async () => {
    const messages = Array.from({ length: 12 }, (_, i) => makeToolMessage(i));
    // Svelte delegates clicks to the mount target, so mount below the
    // listener the way MessageList's row sits above the group.
    const rowClick = vi.fn();
    document.body.addEventListener("click", rowClick);
    const host = document.body.appendChild(document.createElement("div"));
    const component = mount(ToolCallGroup, {
      target: host,
      props: { messages, timestamp: messages[0]!.timestamp },
    });
    await tick();
    clickFooter("show 4 more calls");
    await tick();
    expect(rowClick).not.toHaveBeenCalled();
    document.querySelector<HTMLButtonElement>('[data-message-ordinal="0"] .tool-header')!.click();
    expect(rowClick).toHaveBeenCalledTimes(1);
    document.body.removeEventListener("click", rowClick);
    unmount(component);
  });
});
