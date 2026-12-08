import { describe, expect, it } from "vite-plus/test";
import type { DbMessage as Message } from "../api/generated/index.js";
import { savedShownCalls, visibleToolGroupMessages } from "./toolGroupVisibility.js";

function toolMessage(ordinal: number, calls: number): Message {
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
    tool_calls: Array.from({ length: calls }, (_, i) => ({
      call_index: i,
      category: "",
      tool_name: "bash",
    })),
    is_system: false,
  };
}

describe("visibleToolGroupMessages", () => {
  it.each([
    { calls: [1, 1, 1], limit: 2, want: [0, 1] },
    { calls: [3, 3, 3], limit: 4, want: [0, 1] },
    { calls: [3, 3, 3], limit: 6, want: [0, 1] },
    { calls: [3, 3, 3], limit: 7, want: [0, 1, 2] },
    { calls: [2, 2], limit: 8, want: [0, 1] },
  ])("shows $want for calls $calls within $limit", ({ calls, limit, want }) => {
    const messages = calls.map((count, ordinal) => toolMessage(ordinal, count));
    expect(visibleToolGroupMessages(messages, limit).map((m) => m.ordinal)).toEqual(want);
  });
});

describe("savedShownCalls", () => {
  it("returns nothing for a group that was never paged", () => {
    expect(savedShownCalls(new Map(), [toolMessage(5, 1)], false)).toBeUndefined();
  });

  it("adds the calls of older members loaded in front of the saved ordinal", () => {
    // The reader opened 12 calls of a group starting at ordinal 10; loading
    // older history then put ordinals 8 (2 calls) and 9 (3 calls) in front.
    const group = [toolMessage(8, 2), toolMessage(9, 3), toolMessage(10, 1), toolMessage(11, 1)];
    expect(savedShownCalls(new Map([[10, 12]]), group, false)).toBe(17);
  });

  it("keeps the budget when older members display last", () => {
    const group = [toolMessage(8, 2), toolMessage(9, 3), toolMessage(10, 1)];
    expect(savedShownCalls(new Map([[10, 12]]), group, true)).toBe(12);
  });
});
