import { describe, it, expect } from "vite-plus/test";
import {
  computeMainModel,
  computeMainModelInfo,
  formatModelEffort,
  groupModelName,
} from "./model.js";
import type { DbMessage as Message } from "../api/generated/index.js";

function msg(role: string, model: string, reasoning_effort?: string): Message {
  return {
    has_context_tokens: false,
    has_output_tokens: false,
    id: 0,
    session_id: "",
    ordinal: 0,
    role,
    content: "",
    timestamp: "",
    has_thinking: false,
    thinking_text: "",
    has_tool_use: false,
    content_length: 0,
    model,
    reasoning_effort,
    context_tokens: 0,
    output_tokens: 0,
    is_system: false,
  };
}

describe("computeMainModel", () => {
  it("returns empty string for empty array", () => {
    expect(computeMainModel([])).toBe("");
  });

  it("returns the single model", () => {
    expect(computeMainModel([msg("assistant", "claude-sonnet-4.6")])).toBe("claude-sonnet-4.6");
  });

  it("returns most frequent model", () => {
    expect(
      computeMainModel([
        msg("assistant", "claude-sonnet-4.6"),
        msg("assistant", "claude-sonnet-4.6"),
        msg("assistant", "claude-haiku-4.5"),
      ]),
    ).toBe("claude-sonnet-4.6");
  });

  it("breaks ties alphabetically", () => {
    expect(computeMainModel([msg("assistant", "b-model"), msg("assistant", "a-model")])).toBe(
      "a-model",
    );
  });

  it("matches the resume mixed-model selection boundary", () => {
    expect(
      computeMainModel([
        msg("assistant", "mixed-model-tie-z"),
        msg("assistant", "mixed-model-tie-a"),
      ]),
    ).toBe("mixed-model-tie-a");
  });

  it("matches UTF-16 tie ordering for astral and BMP models", () => {
    expect(computeMainModel([msg("assistant", "\uE000"), msg("assistant", "\u{10000}")])).toBe(
      "\u{10000}",
    );
  });

  it("ignores user messages", () => {
    expect(
      computeMainModel([msg("user", "some-model"), msg("assistant", "claude-sonnet-4.6")]),
    ).toBe("claude-sonnet-4.6");
  });

  it("ignores empty model strings", () => {
    expect(computeMainModel([msg("assistant", ""), msg("assistant", "claude-sonnet-4.6")])).toBe(
      "claude-sonnet-4.6",
    );
  });

  it("ignores synthetic-only histories", () => {
    expect(
      computeMainModel([msg("assistant", "<synthetic>"), msg("assistant", "<synthetic>")]),
    ).toBe("");
  });

  it("ignores synthetic models when real models are present", () => {
    expect(
      computeMainModel([
        msg("assistant", "<synthetic>"),
        msg("assistant", "claude-sonnet-4.6"),
        msg("assistant", "claude-sonnet-4.6"),
      ]),
    ).toBe("claude-sonnet-4.6");
  });

  it("returns empty when no model data", () => {
    expect(computeMainModel([msg("assistant", ""), msg("user", "")])).toBe("");
  });
});

describe("computeMainModelInfo", () => {
  it("returns an empty pair when there are no messages", () => {
    expect(computeMainModelInfo([])).toEqual({
      model: "",
      reasoningEffort: "",
    });
  });

  it("selects effort only from the winning assistant model", () => {
    expect(
      computeMainModelInfo([
        msg("assistant", "winning", "medium"),
        msg("assistant", "winning", "medium"),
        msg("assistant", "other", "high"),
        msg("user", "winning", "high"),
      ]),
    ).toEqual({ model: "winning", reasoningEffort: "medium" });
  });

  it("keeps the empty effort bucket as the alphabetical tie winner", () => {
    expect(
      computeMainModelInfo([msg("assistant", "model", "high"), msg("assistant", "model")]),
    ).toEqual({ model: "model", reasoningEffort: "" });
  });

  it("counts gateway keys toward their model group", () => {
    const aliases = { "m-00000000a1": "vendor/group", "m-00000000a2": "vendor/group" };
    expect(
      computeMainModelInfo(
        [
          msg("assistant", "m-00000000a1", "high"),
          msg("assistant", "m-00000000a2", "high"),
          msg("assistant", "other", "low"),
        ],
        aliases,
      ),
    ).toEqual({ model: "vendor/group", reasoningEffort: "high" });
    // Without the map, the single "other" message wins the alphabetical tie
    // against each one-message key.
    expect(
      computeMainModel([
        msg("assistant", "m-00000000a1"),
        msg("assistant", "m-00000000a2"),
        msg("assistant", "other"),
      ]),
    ).toBe("m-00000000a1");
  });

  it("formats absent effort as model only", () => {
    expect(formatModelEffort({ model: "model", reasoningEffort: "" })).toBe("model");
    expect(formatModelEffort({ model: "model", reasoningEffort: "high" })).toBe("model high");
  });

  it("formats an empty model as an empty label", () => {
    expect(formatModelEffort({ model: "", reasoningEffort: "high" })).toBe("");
  });
});

describe("groupModelName", () => {
  it("never resolves a reported name to an inherited object property", () => {
    expect(groupModelName({}, "constructor")).toBe("constructor");
    expect(groupModelName({}, "toString")).toBe("toString");
    expect(computeMainModel([msg("assistant", "constructor")])).toBe("constructor");
  });

  it("applies an alias configured for such a name", () => {
    expect(groupModelName({ constructor: "vendor/group" }, "constructor")).toBe("vendor/group");
  });
});

it("counts an executor and excludes advisor votes even within an alias", () => {
  const executor = { ...msg("assistant", "sonnet", "medium"), is_system: false };
  const advisor = {
    ...msg("assistant", "opus", "high"),
    is_system: true,
    claude_request_id: "/advisor/1",
  };
  expect(computeMainModel([executor, advisor])).toBe("sonnet");
  expect(computeMainModelInfo([executor, advisor], { opus: "sonnet" })).toEqual({
    model: "sonnet",
    reasoningEffort: "medium",
  });
});
