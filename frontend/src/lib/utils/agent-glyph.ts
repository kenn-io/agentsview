// Kept apart from agents.ts so modules that only need agent names and
// colors (including Playwright specs) do not load kit-ui.
import { isHarnessIconId, type HarnessIconId } from "@kenn-io/kit-ui";

// Local glyph ids supplied by AgentsView for brands kit-ui does not ship yet.
export type AgentGlyphId = HarnessIconId | "delta";

// Agents whose glyph is a parent brand or product line rather than a
// harness id of the same name. Agents named after their harness (zed,
// cursor, kiro-ide via its suffix) resolve without an entry.
const AGENT_GLYPH_ALIASES: Record<string, AgentGlyphId> = {
  cowork: "claude",
  "claude-ai": "claude",
  openclaude: "claude",
  codex: "openai",
  chatgpt: "openai",
  traex: "trae",
  "vscode-copilot": "vscode",
  "visualstudio-copilot": "visualstudio",
  stepcode: "stepfun",
  "prime-agent": "prime",
  qwenpaw: "qwen",
  qclaw: "tencent",
  cortex: "snowflake",
  vibe: "mistral",
  positron: "posit",
  "posit-assistant": "posit",
  freebuff: "codebuff",
  muse: "meta",
  mimocode: "xiaomi",
  zcode: "zai",
};

// Product suffixes that name a variant of the same brand.
const AGENT_VARIANT_SUFFIX_RE = /-(?:cli|code|desktop|ide|legacy|web|apps|cloud|work|tui|harness)$/;

/** The brand glyph for an agent, or null when it has none. */
export function agentGlyph(agent: string): AgentGlyphId | null {
  for (let name = agent; ;) {
    const alias = AGENT_GLYPH_ALIASES[name];
    if (alias) return alias;
    if (name === "delta") return "delta";
    if (isHarnessIconId(name)) return name;
    const base = name.replace(AGENT_VARIANT_SUFFIX_RE, "");
    if (base === name) return null;
    name = base;
  }
}
