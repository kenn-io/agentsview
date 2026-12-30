export interface AgentMeta {
  name: string;
  color: string;
  label?: string;
}

export const KNOWN_AGENTS: readonly AgentMeta[] = [
  { name: "claude", color: "var(--accent-blue)" },
  { name: "cowork", color: "var(--accent-sky)", label: "Claude Cowork" },
  { name: "codex", color: "var(--accent-green)" },
  { name: "codex-cloud", color: "var(--accent-red)", label: "Codex Cloud" },
  { name: "traex", color: "var(--accent-coral)", label: "TraeX" },
  { name: "augure-code", color: "var(--accent-lime)", label: "Augure Code" },
  {
    name: "open-interpreter",
    color: "var(--accent-pink)",
    label: "Open Interpreter",
  },
  {
    name: "augure-desktop",
    color: "var(--accent-violet)",
    label: "Augure Desktop",
  },
  { name: "copilot", color: "var(--accent-amber)" },
  { name: "devin", color: "var(--accent-red)", label: "Devin" },
  { name: "evener", color: "var(--accent-teal)", label: "Evener" },
  { name: "gemini", color: "var(--accent-rose)" },
  { name: "gemini-apps", color: "var(--accent-rose)", label: "Gemini Apps" },
  { name: "opencode", color: "var(--accent-purple)" },
  {
    name: "opencodereview",
    color: "var(--accent-indigo)",
    label: "Open Code Review",
  },
  { name: "kilo", color: "var(--accent-purple)", label: "Kilo" },
  { name: "kilo-legacy", color: "var(--accent-purple)", label: "Kilo (legacy)" },
  { name: "cline", color: "var(--accent-violet)", label: "Cline" },
  { name: "openhands", color: "var(--accent-teal)", label: "OpenHands" },
  { name: "cursor", color: "var(--accent-black)" },
  { name: "cursor-ide", color: "var(--accent-black)", label: "Cursor IDE" },
  { name: "amp", color: "var(--accent-coral)", label: "Amp" },
  { name: "zencoder", color: "var(--accent-red)", label: "Zencoder" },
  { name: "zed", color: "var(--accent-green)", label: "Zed" },
  {
    name: "vscode-copilot",
    color: "var(--accent-teal)",
    label: "VS Code Copilot",
  },
  {
    name: "visualstudio-copilot",
    color: "var(--accent-blue)",
    label: "Visual Studio Copilot",
  },
  { name: "pi", color: "var(--accent-indigo)", label: "Pi" },
  { name: "pi-roam", color: "var(--accent-indigo)", label: "Pi Roam" },
  { name: "stepcode", color: "var(--accent-indigo)", label: "StepCode" },
  { name: "direct-api", color: "var(--accent-indigo)", label: "Direct API" },
  { name: "fx", color: "var(--accent-sky)", label: "fx" },
  { name: "tau", color: "var(--accent-amber)", label: "Tau" },
  {
    name: "prime-agent",
    color: "var(--accent-indigo)",
    label: "Prime Agent",
  },
  { name: "qwen", color: "var(--accent-cyan)", label: "Qwen Code" },
  { name: "qwenpaw", color: "var(--accent-cyan)", label: "QwenPaw" },
  {
    name: "deepseek-tui",
    color: "var(--accent-cyan)",
    label: "DeepSeek TUI",
  },
  {
    name: "deepseek-harness",
    color: "var(--accent-cyan)",
    label: "DeepSeek Harness",
  },
  {
    name: "openclaw",
    color: "var(--accent-orange)",
    label: "OpenClaw",
  },
  {
    name: "qclaw",
    color: "var(--accent-orange)",
    label: "QClaw",
  },
  { name: "iflow", color: "var(--accent-sky)", label: "iFlow" },
  { name: "junie", color: "var(--accent-lime)", label: "Junie" },
  { name: "factory", color: "var(--accent-orange)", label: "Factory Droid" },
  { name: "kimi", color: "var(--accent-pink)", label: "Kimi" },
  {
    name: "kimi-work",
    color: "var(--accent-pink)",
    label: "Kimi Work",
  },
  { name: "claude-ai", color: "var(--accent-violet)", label: "Claude.ai" },
  { name: "chatgpt", color: "var(--accent-lime)", label: "ChatGPT" },
  { name: "grok-web", color: "var(--accent-black)", label: "Grok Web" },
  { name: "kiro", color: "var(--accent-lime)", label: "Kiro" },
  { name: "kiro-ide", color: "var(--accent-lime)", label: "Kiro IDE" },
  { name: "cortex", color: "var(--accent-cyan)", label: "Cortex Code" },
  { name: "workbuddy", color: "var(--accent-violet)", label: "WorkBuddy" },
  { name: "codebuddy", color: "var(--accent-blue)", label: "CodeBuddy" },
  { name: "qoder", color: "var(--accent-cyan)", label: "Qoder" },
  { name: "piebald", color: "var(--accent-orange)", label: "Piebald" },
  {
    name: "antigravity",
    color: "var(--accent-violet)",
    label: "Antigravity",
  },
  {
    name: "antigravity-cli",
    color: "var(--accent-violet)",
    label: "Antigravity CLI",
  },
  { name: "vibe", color: "var(--accent-orange)", label: "Mistral Vibe" },
  {
    name: "posit-assistant",
    color: "var(--accent-indigo)",
    label: "Posit Assistant",
  },
  { name: "roocode", color: "var(--accent-rose)", label: "RooCode" },
  { name: "poolside", color: "var(--accent-cyan)", label: "Poolside" },
  { name: "omnigent", color: "var(--accent-teal)", label: "Omnigent" },
  { name: "codebuff", color: "var(--accent-amber)", label: "Codebuff" },
  { name: "freebuff", color: "var(--accent-sky)", label: "Freebuff" },
  {
    name: "freebuff-desktop",
    color: "var(--accent-pink)",
    label: "Freebuff Desktop",
  },
  {
    name: "crush",
    color: "var(--accent-coral)",
    label: "Charm Crush",
  },
  { name: "muse", color: "var(--accent-sky)", label: "Muse Code" },
  { name: "muse-personal", color: "var(--accent-teal)", label: "Muse Personal" },
  { name: "alma", color: "var(--accent-rose)", label: "Alma" },
  { name: "octop", color: "var(--accent-blue)", label: "Octop" },
  { name: "rovo", color: "var(--accent-blue)", label: "Rovo CLI" },
];

const agentColorMap = new Map(KNOWN_AGENTS.map((a) => [a.name, a.color]));

const defaultFillColor = "var(--accent-blue)";
const accentForegroundMap = new Map([
  ["var(--accent-blue)", "var(--accent-blue-foreground)"],
  ["var(--accent-rose)", "var(--accent-rose-foreground)"],
  ["var(--accent-purple)", "var(--accent-purple-foreground)"],
  ["var(--accent-amber)", "var(--accent-amber-foreground)"],
  ["var(--accent-green)", "var(--accent-green-foreground)"],
  ["var(--accent-coral)", "var(--accent-coral-foreground)"],
  ["var(--accent-black)", "var(--accent-black-foreground)"],
  ["var(--accent-teal)", "var(--accent-teal-foreground)"],
  ["var(--accent-red)", "var(--accent-red-foreground)"],
  ["var(--accent-indigo)", "var(--accent-indigo-foreground)"],
  ["var(--accent-orange)", "var(--accent-orange-foreground)"],
  ["var(--accent-sky)", "var(--accent-sky-foreground)"],
  ["var(--accent-pink)", "var(--accent-pink-foreground)"],
  ["var(--accent-lime)", "var(--accent-lime-foreground)"],
  ["var(--accent-cyan)", "var(--accent-cyan-foreground)"],
  ["var(--accent-violet)", "var(--accent-violet-foreground)"],
]);

export function agentColor(agent: string): string {
  return agentColorMap.get(agent) ?? defaultFillColor;
}

function accentForeground(color: string): string {
  return accentForegroundMap.get(color) ?? "var(--accent-blue-foreground)";
}

/**
 * The color an agent's name is written in: its accent's ink token
 * (--accent-*-ink in app.css), which darkens light-theme accents too faint
 * for text. Falls back to the accent itself if an accent has no ink yet.
 */
export function agentInk(agent: string): string {
  const color = agentColor(agent);
  const accent = /^var\((--accent-[a-z]+)\)$/.exec(color)?.[1];
  return accent ? `var(${accent}-ink, ${color})` : color;
}

export function agentForeground(agent: string): string {
  return accentForeground(agentColor(agent));
}

export function agentLabel(agent: string, override?: string | null): string {
  if (override?.trim()) return override;
  const meta = KNOWN_AGENTS.find((a) => a.name === agent);
  if (meta?.label) return meta.label;
  return agent.charAt(0).toUpperCase() + agent.slice(1);
}

// Ordinary Claude CLI transcripts record entrypoint "cli" on nearly every
// session, so badging it would tag the whole sidebar with noise. Only
// non-default entrypoints (sdk-cli, sdk-py, ...) are worth surfacing.
const DEFAULT_ENTRYPOINT = "cli";

// codex-cloud records where a thread started in the entrypoint; these are
// the product names for the values it writes ("dot" is already its name).
const ENTRYPOINT_LABELS: Record<string, string> = {
  "codex-web": "Codex web",
  "codex-cloud": "Codex cloud",
};

export function entrypointBadge(entrypoint?: string | null): string | null {
  const value = entrypoint?.trim();
  if (!value || value === DEFAULT_ENTRYPOINT) return null;
  return ENTRYPOINT_LABELS[value] ?? value;
}
