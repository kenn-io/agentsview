import { describe, expect, it } from "vite-plus/test";
import { agentGlyph } from "./agent-glyph.js";

describe("agentGlyph", () => {
  it.each([
    ["claude", "claude"],
    ["delta", "delta"],
    ["delta-cli", "delta"],
    ["codex", "openai"],
    ["codex-cloud", "openai"],
    ["antigravity-cli", "antigravity"],
    ["augure-desktop", "augure"],
    ["freebuff-desktop", "codebuff"],
    ["cursor-ide", "cursor"],
    ["gemini-apps", "gemini"],
    ["vscode-copilot", "vscode"],
  ])("draws %s with the %s glyph", (agent, glyph) => {
    expect(agentGlyph(agent)).toBe(glyph);
  });

  it("has no glyph for an agent kit-ui does not draw", () => {
    expect(agentGlyph("direct-api")).toBeNull();
    expect(agentGlyph("unknown-cli")).toBeNull();
  });
});
