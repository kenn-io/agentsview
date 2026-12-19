import { describe, it, expect } from "vite-plus/test";
import {
  KNOWN_AGENTS,
  agentColor,
  agentForeground,
  agentInk,
  agentLabel,
  entrypointBadge,
} from "./agents.js";

describe("agentColor", () => {
  it("falls back to blue for unknown agents", () => {
    expect(agentColor("unknown")).toBe("var(--accent-blue)");
    expect(agentColor("")).toBe("var(--accent-blue)");
  });

  it("maps Delta to its coral accent", () => {
    expect(agentColor("delta")).toBe("var(--accent-coral)");
  });
});

describe("agentForeground", () => {
  it("returns the matching foreground token for every known agent fill", () => {
    for (const agent of KNOWN_AGENTS) {
      const color = agentColor(agent.name);
      const token = color.match(/^var\(--accent-([a-z]+)\)$/)?.[1];
      expect(token, `${agent.name} color token`).toBeTruthy();
      expect(agentForeground(agent.name)).toBe(`var(--accent-${token}-foreground)`);
    }
  });

  it("uses the accent foreground for unknown fallback agents", () => {
    expect(agentForeground("unknown")).toBe("var(--accent-blue-foreground)");
    expect(agentForeground("")).toBe("var(--accent-blue-foreground)");
  });

  it("uses non-blue accent foregrounds for non-blue agent fills", () => {
    expect(agentForeground("codex")).toBe("var(--accent-green-foreground)");
    expect(agentForeground("opencode")).toBe("var(--accent-purple-foreground)");
    expect(agentForeground("opencodereview")).toBe("var(--accent-indigo-foreground)");
  });
});

describe("agentInk", () => {
  it("writes agent names in their accent's ink, falling back to the accent", () => {
    expect(agentInk("vibe")).toBe("var(--accent-orange-ink, var(--accent-orange))");
    expect(agentInk("copilot")).toBe("var(--accent-amber-ink, var(--accent-amber))");
    expect(agentInk("cursor")).toBe("var(--accent-black-ink, var(--accent-black))");
  });

  it("uses the blue ink for unknown agents", () => {
    expect(agentInk("unknown")).toBe("var(--accent-blue-ink, var(--accent-blue))");
    expect(agentInk("")).toBe("var(--accent-blue-ink, var(--accent-blue))");
  });
});

describe("entrypointBadge", () => {
  it("shows non-default entrypoints and hides the default cli value", () => {
    expect(entrypointBadge("sdk-cli")).toBe("sdk-cli");
    expect(entrypointBadge(" sdk-cli ")).toBe("sdk-cli");
    expect(entrypointBadge("cli")).toBeNull();
    expect(entrypointBadge(" cli ")).toBeNull();
    expect(entrypointBadge("")).toBeNull();
    expect(entrypointBadge("   ")).toBeNull();
    expect(entrypointBadge(null)).toBeNull();
    expect(entrypointBadge(undefined)).toBeNull();
  });

  it("names the codex-cloud origins", () => {
    expect(entrypointBadge("codex-web")).toBe("Codex web");
    expect(entrypointBadge("codex-cloud")).toBe("Codex cloud");
    expect(entrypointBadge("dot")).toBe("dot");
  });
});

describe("agentLabel", () => {
  it("uses a non-empty raw session override and ignores whitespace-only values", () => {
    expect(agentLabel("claude", "triage")).toBe("triage");
    expect(agentLabel("claude", " triage ")).toBe(" triage ");
    expect(agentLabel("claude", "   ")).toBe("Claude");
  });
  it("uses explicit labels when defined on an agent entry", () => {
    expect(agentLabel("vscode-copilot")).toBe("VS Code Copilot");
    expect(agentLabel("qwen")).toBe("Qwen Code");
    expect(agentLabel("iflow")).toBe("iFlow");
    expect(agentLabel("freebuff-desktop")).toBe("Freebuff Desktop");
  });

  it("capitalizes simple agent names", () => {
    expect(agentLabel("claude")).toBe("Claude");
    expect(agentLabel("gemini")).toBe("Gemini");
  });
});
