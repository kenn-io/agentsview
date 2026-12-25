// ABOUTME: Builds a structured one-line summary for a tool call header.
// ABOUTME: Pure; reads input_json + result_content, conservative on counts.
import { truncate } from "./format.js";
import type { DbToolCall as ToolCall } from "../api/generated/index.js";
import { editLines, isAbsolutePath, pathDisplayValue } from "./tool-params.js";

const MAX = 100;

/** Replies Claude Code and OpenCode give when a search finds nothing. */
const EMPTY_SEARCH_REPLIES = new Set(["No files found", "No matches found"]);

/** Total that Claude Code's files_with_matches mode and OpenCode put above a
 *  result list: "Found 1 file", "Found 10 files limit: 10, offset: 0", or
 *  "Found 2 matches". */
const SEARCH_TOTAL_RE = /^Found (\d+) (file|match)(?:es|s)?\b/;

/** Note Claude Code appends to Grep output when head_limit or offset is set. */
const PAGINATION_NOTE = "[Showing results with pagination = ";

interface SearchCount {
  count: number;
  /** What the reply's own total counts, when it states one. */
  unit?: "files" | "matches";
}

/** Count the results a search reply lists, or null when it lists none. A
 *  leading total wins; otherwise count non-empty lines, leaving out the
 *  pagination note and the reply for an empty search. */
function countSearchResults(s: string | undefined): SearchCount | null {
  if (!s) return null;
  const lines = s
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line !== "" && !line.startsWith(PAGINATION_NOTE));
  const [first = ""] = lines;
  const total = SEARCH_TOTAL_RE.exec(first);
  if (total) {
    const count = Number(total[1]);
    if (count === 0) return null;
    return { count, unit: total[2] === "file" ? "files" : "matches" };
  }
  if (lines.length === 1 && EMPTY_SEARCH_REPLIES.has(first)) return null;
  return lines.length > 0 ? { count: lines.length } : null;
}

function firstLine(s: string): string {
  return truncate(s.split("\n")[0] ?? "", MAX);
}

function asString(v: unknown): string | null {
  return typeof v === "string" && v.length > 0 ? v : null;
}

type Params = Record<string, unknown>;

function parseParams(toolCall: ToolCall): Params | null {
  if (!toolCall.input_json) return null;
  try {
    const parsed: unknown = JSON.parse(toolCall.input_json);
    return parsed && typeof parsed === "object" ? (parsed as Params) : null;
  } catch {
    return null;
  }
}

function fileArg(toolCall: ToolCall, p: Params): string | null {
  if (toolCall.file_path) return toolCall.file_path;
  return asString(p.file_path) ?? asString(p.path) ?? asString(p.filePath) ?? asString(p.file);
}

function isSpecialSummaryTool(name: string, category: string | undefined): boolean {
  return (
    isTaskCall(name, category) ||
    ["TodoWrite", "TaskCreate", "TaskUpdate", "Skill", "skill", "ToolSearch"].includes(name)
  );
}

export function summarizeToolCallPath(toolCall: ToolCall): string | null {
  const p = parseParams(toolCall) ?? {};

  const key = toolCall.category || toolCall.tool_name;
  const hasPathSummary =
    key === "Read" ||
    key === "Edit" ||
    key === "Write" ||
    (!isSpecialSummaryTool(toolCall.tool_name, toolCall.category) &&
      !["Bash", "Grep", "Glob"].includes(key) &&
      !asString(p.command) &&
      !asString(p.cmd) &&
      !asString(p.pattern) &&
      !asString(p.query));
  if (!hasPathSummary) return null;

  const path = fileArg(toolCall, p);
  return path && isAbsolutePath(path) && pathDisplayValue(path) !== path ? path : null;
}

function todoSummary(p: Params): string | null {
  const todos = p.todos;
  if (!Array.isArray(todos) || todos.length === 0) return null;
  const items = todos as Array<{ content?: unknown; status?: unknown }>;
  const target = items.find((t) => t?.status === "in_progress") ?? items[items.length - 1];
  const text = asString(target?.content);
  return text ? truncate(`→ ${text}`, MAX) : null;
}

function specialSummary(name: string, p: Params): string | null {
  if (name === "code_interpreter") {
    const program = asString(p.command);
    return program ? firstLine(program) : null;
  }
  if (name === "TodoWrite") return todoSummary(p);
  if (name === "TaskCreate") {
    const subject = asString(p.subject);
    return subject ? truncate(subject, MAX) : null;
  }
  if (name === "TaskUpdate") {
    const parts: string[] = [];
    const taskId = typeof p.taskId === "number" ? String(p.taskId) : asString(p.taskId);
    if (taskId) parts.push(`#${taskId}`);
    const status = asString(p.status);
    if (status) parts.push(status);
    const subject = asString(p.subject);
    if (subject) parts.push(subject);
    return parts.length ? truncate(parts.join(" · "), MAX) : null;
  }
  if (name === "Skill" || name === "skill") {
    const skill = asString(p.skill) ?? asString(p.name);
    return skill ? truncate(skill, MAX) : null;
  }
  if (name === "ToolSearch") {
    const query = asString(p.query);
    return query ? firstLine(query) : null;
  }
  if (name === "web_search" || name === "tool_search") {
    const queries = Array.isArray(p.queries) ? p.queries : [];
    const query =
      asString(p.query) ?? asString(queries[0]) ?? asString(p.pattern) ?? asString(p.url);
    return query ? firstLine(query) : null;
  }
  return null;
}

function isTaskCall(name: string, cat: string | undefined): boolean {
  return name === "Task" || name === "Agent" || cat === "Task" || name.includes("subagent");
}

/**
 * Build a structured one-line summary for a tool call header, or null when
 * only a generic first-body-line preview is possible. Pure: parses
 * input_json and reads result_content; never throws.
 */
export function summarizeToolCall(toolCall: ToolCall): string | null {
  // A code-mode script has no JSON params; its commands name the call.
  const command = toolCall.commands?.[0];
  if (command) return `$ ${firstLine(command)}`;

  const p = parseParams(toolCall) ?? {};

  const name = toolCall.tool_name;
  const cat = toolCall.category;

  const special = specialSummary(name, p);
  if (special) return special;

  if (isTaskCall(name, cat)) {
    const desc = asString(p.description) ?? asString(p.prompt);
    return desc ? firstLine(desc) : null;
  }

  const key = cat === "Read" && name === "find" && asString(p.pattern) ? "Glob" : cat || name;

  if (key === "Bash") {
    const cmd = asString(p.command) ?? asString(p.cmd);
    return cmd ? `$ ${firstLine(cmd)}` : null;
  }
  if (key === "Read") {
    const file = fileArg(toolCall, p);
    if (!file) return null;
    const lines = toolCall.result_content ? editLines(toolCall.result_content).length : 0;
    const suffix = lines > 0 ? ` (${lines} lines)` : "";
    return `${pathDisplayValue(file)}${suffix}`;
  }
  if (key === "Edit") {
    const file = fileArg(toolCall, p);
    if (!file) return null;
    const oldS = p.old_string ?? p.oldString;
    const newS = p.new_string ?? p.newString;
    let suffix = "";
    if (typeof oldS === "string" && typeof newS === "string") {
      const added = editLines(newS).length;
      const removed = editLines(oldS).length;
      if (added > 0 || removed > 0) suffix = ` (+${added} -${removed})`;
    }
    return `${pathDisplayValue(file)}${suffix}`;
  }
  if (key === "Write") {
    const file = fileArg(toolCall, p);
    if (!file) return null;
    const added = typeof p.content === "string" ? editLines(p.content).length : 0;
    const suffix = added > 0 ? ` (+${added})` : "";
    return `${pathDisplayValue(file)}${suffix}`;
  }
  if (key === "Grep") {
    const pattern = asString(p.pattern) ?? asString(p.query);
    if (!pattern) return null;
    let suffix = "";
    if (p.output_mode !== "count") {
      const results = countSearchResults(toolCall.result_content);
      if (results) suffix = ` (${results.count} ${results.unit ?? "matches"})`;
    }
    return `${truncate(pattern, MAX)}${suffix}`;
  }
  if (key === "Glob") {
    const pattern = asString(p.pattern);
    if (!pattern) return null;
    const results = countSearchResults(toolCall.result_content);
    const suffix = results ? ` (${results.count} files)` : "";
    return `${truncate(pattern, MAX)}${suffix}`;
  }

  // Generic structured fallback: any tool exposing a known key arg.
  const file = fileArg(toolCall, p);
  if (file) return pathDisplayValue(file);
  const cmd = asString(p.command) ?? asString(p.cmd);
  if (cmd) return `$ ${firstLine(cmd)}`;
  const pattern = asString(p.pattern);
  if (pattern) return truncate(pattern, MAX);

  return null;
}

const PREVIEW_KEYS = [
  "command",
  "cmd",
  "pattern",
  "query",
  "file_path",
  "filePath",
  "path",
  "file",
  "url",
  "description",
  "prompt",
];
const PATH_KEYS = new Set(["file_path", "filePath", "path", "file"]);

function previewValue(key: string, value: string): string {
  return PATH_KEYS.has(key) ? pathDisplayValue(value) : firstLine(value);
}

/**
 * One-line label for a tool call's input preview, which may be JSON cut
 * mid-value. Prefers the command, path, or pattern argument.
 */
export function summarizeToolInputPreview(preview: string): string {
  let params: Params | null = null;
  try {
    const parsed: unknown = JSON.parse(preview);
    params = parsed && typeof parsed === "object" ? (parsed as Params) : null;
  } catch {
    params = null;
  }
  for (const key of PREVIEW_KEYS) {
    if (params) {
      const value = asString(params[key]);
      if (value) return previewValue(key, value);
      continue;
    }
    const match = new RegExp(String.raw`"${key}"\s*:\s*"((?:[^"\\]|\\.)*)`).exec(preview);
    if (!match?.[1]) continue;
    let value = match[1];
    try {
      value = JSON.parse(`"${value}"`) as string;
    } catch {
      // A value cut mid-escape keeps its raw text.
    }
    return previewValue(key, value);
  }
  return truncate(preview.replace(/\s+/g, " ").trim(), MAX);
}
