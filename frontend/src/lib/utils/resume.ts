import { showFlash } from "@kenn-io/kit-ui";
import { ApiError } from "../api/runtime.js";
import { m } from "../i18n/index.js";

// Codex stores a thread/revert page as <thread>_<rollout>; its CLI and app open the thread.
const CODEX_REVERT_PAGE_ID =
  /^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** Map a stored Codex session key to the thread id the Codex CLI and app accept. */
export function codexThreadId(id: string): string {
  return CODEX_REVERT_PAGE_ID.exec(id)?.[1] ?? id;
}

// Claude forks are stored as <session>-<entry>; Claude Code only knows the session.
const CLAUDE_FORK_ID = /^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})-.+$/i;

/** Codex and its forks, whose CLIs share Codex's resume flags. */
const CODEX_FORMAT_AGENTS = new Set(["codex", "traex", "augure-code", "open-interpreter"]);

/** Agent types that support CLI session resumption. */
const RESUME_AGENTS: Record<string, (sessionId: string) => string> = Object.create(null) as Record<
  string,
  (sessionId: string) => string
>;
RESUME_AGENTS["claude"] = (id) =>
  `claude --resume ${shellQuote(CLAUDE_FORK_ID.exec(id)?.[1] ?? id)}`;
RESUME_AGENTS["codex"] = (id) => `codex resume ${shellQuote(codexThreadId(id))}`;
// TraeX ships the traex, traecli, and trae-cli aliases; use the shortest.
RESUME_AGENTS["traex"] = (id) => `traex resume ${shellQuote(codexThreadId(id))}`;
// The Augure Code agent's command is the vendor's own `augure` CLI.
RESUME_AGENTS["augure-code"] = (id) => `augure resume ${shellQuote(codexThreadId(id))}`;
// Open Interpreter installs its Codex fork as the `interpreter` command.
RESUME_AGENTS["open-interpreter"] = (id) => `interpreter resume ${shellQuote(codexThreadId(id))}`;
RESUME_AGENTS["copilot"] = (id) => `copilot --resume=${shellQuote(id.split(":subagent:")[0]!)}`;
RESUME_AGENTS["cursor"] = (id) => `cursor agent --resume ${shellQuote(id)}`;
RESUME_AGENTS["opencode"] = (id) => `opencode --session ${shellQuote(id)}`;
RESUME_AGENTS["amp"] = (id) => `amp --resume ${shellQuote(id)}`;
RESUME_AGENTS["kiro"] = (id) => `kiro-cli chat --resume-id ${shellQuote(id)}`;
RESUME_AGENTS["pi"] = (id) => `pi --session ${shellQuote(id)}`;

/**
 * Agents whose resume commands require server-resolved parameters
 * (e.g. --workspace, cwd) that the client cannot compute locally.
 * buildResumeCommand returns null for these agents so callers
 * don't produce incomplete fallback commands.
 */
const SERVER_ONLY_RESUME = new Set(["antigravity-cli", "cursor", "gemini", "pi"]);

/** Flags available for Claude Code resume. */
export interface ClaudeResumeFlags {
  skipPermissions?: boolean;
  forkSession?: boolean;
  print?: boolean;
  model?: string;
}

/** Minimal shape of a backend resume response used for clipboard copy. */
export interface ResumeCommandResponse {
  command: string;
  cwd?: string;
}

/**
 * POSIX-safe shell quoting using single quotes.
 * Any embedded single quotes are escaped as '"'"'.
 * Skips quoting for IDs that are purely alphanumeric + hyphens.
 */
function shellQuote(s: string): string {
  if (/^[a-zA-Z0-9_][\w-]*$/.test(s)) return s;
  return "'" + s.replace(/'/g, "'\"'\"'") + "'";
}

/** Enter cwd in the recording machine's shell: PowerShell for a drive or UNC path. */
function commandWithCwd(cmd: string, cwd?: string): string {
  if (!cwd) return cmd;
  if (/^[a-zA-Z]:[\\/]|^\\\\/.test(cwd)) {
    return `Set-Location -LiteralPath '${cwd.replace(/['\u2018-\u201B]/g, "$&$&")}' -ErrorAction Stop; ${cmd}`;
  }
  return `cd ${shellQuote(cwd)} && ${cmd}`;
}

/**
 * Strip the agent-type prefix from a compound session ID, but only
 * when the prefix matches a known agent. Raw IDs that happen to
 * contain ":" are left untouched.
 */
export function stripIdPrefix(id: string, agent?: string): string {
  if (agent) {
    const prefix = agent + ":";
    if (id.startsWith(prefix)) return id.slice(prefix.length);
  }
  return id;
}

function stripHostPrefix(id: string): string {
  return id.slice(id.indexOf("~") + 1);
}

/**
 * Returns true if the given agent supports CLI session resumption.
 */
export function supportsResume(agent: string): boolean {
  return Object.hasOwn(RESUME_AGENTS, agent) || SERVER_ONLY_RESUME.has(agent);
}

type ResumeSession = {
  agent: string;
  id: string;
  cwd?: string | null;
  relationship_type?: string | null;
};

function isImplicitAntigravitySession(id: string): boolean {
  const rawId = stripIdPrefix(stripHostPrefix(id), "antigravity-cli");
  return rawId.startsWith("implicit-") || id.includes("antigravity-cli:implicit-");
}

// A hosted listing can give a conversation a subagent-shaped ID, so the
// relationship has to agree.
function isClaudeSubagent({ agent, id, relationship_type }: ResumeSession): boolean {
  const child = relationship_type === "subagent" || relationship_type === "fork";
  return agent === "claude" && child && /(^|~)(claude:)?agent-[^~]*(~[0-9a-f]{64})?$/.test(id);
}

export function canResumeSession(session: ResumeSession): boolean {
  if (!supportsResume(session.agent) || isClaudeSubagent(session)) return false;
  if (session.agent === "gemini" && session.relationship_type === "subagent") return false;
  if (session.agent !== "antigravity-cli") return true;
  return !!session.cwd && !isImplicitAntigravitySession(session.id);
}

/**
 * Build a CLI command to resume the given session in a terminal.
 *
 * @param agent - The agent type (e.g. "claude", "codex", "cursor")
 * @param sessionId - The session ID (may include agent prefix)
 * @param flags - Optional Claude-specific resume flags
 * @returns The shell command string, or null if the agent is not supported
 */
export function buildResumeCommand(
  agent: string,
  sessionId: string,
  flags?: ClaudeResumeFlags,
): string | null {
  if (SERVER_ONLY_RESUME.has(agent)) return null;
  const builder = RESUME_AGENTS[agent];
  if (!builder) return null;

  const rawId = stripIdPrefix(stripHostPrefix(sessionId), agent);
  // The server owns collision IDs and provider capabilities. Callers ask it
  // first; don't guess a fallback for any ID that might need its resolution.
  if (rawId.includes("_alt-")) return null;
  let cmd = builder(rawId);

  if (flags?.model) {
    if (agent === "claude") cmd += ` --model ${shellQuote(flags.model)}`;
    if (CODEX_FORMAT_AGENTS.has(agent)) cmd += ` -m ${shellQuote(flags.model)}`;
  }

  if (agent === "claude" && flags) {
    if (flags.skipPermissions) cmd += " --dangerously-skip-permissions";
    if (flags.forkSession) cmd += " --fork-session";
    if (flags.print) cmd += " --print";
  }

  return cmd;
}

/**
 * Format a backend-built resume response for clipboard copy.
 *
 * Cursor keeps `command` and `cwd` separate in the API so callers can
 * choose whether to apply the cwd directly. Clipboard copy needs a
 * runnable one-liner, so rebuild it here only for Cursor.
 */
export function formatResumeResponseCommand(
  agent: string,
  response: ResumeCommandResponse | null | undefined,
): string | null {
  if (!response?.command) return null;
  if (agent !== "cursor") return response.command;
  return commandWithCwd(response.command, response.cwd);
}

/** Why no resume command will work, or null when a local one is worth building. */
function finalRefusal(error: unknown): string | null {
  if (!(error instanceof ApiError)) return null;
  if (error.code === "transcript_missing") return m.session_resume_transcript_gone();
  return error.status === 400 ? error.message : null;
}

/**
 * Shows why a resume was refused for good: the agent has deleted the transcript,
 * or the server answered 400. Returns true then, so callers don't hand out a
 * locally built command.
 */
export function reportTranscriptGone(error: unknown): boolean {
  const refusal = finalRefusal(error);
  if (refusal !== null) showFlash(refusal, { tone: "danger" });
  return refusal !== null;
}
