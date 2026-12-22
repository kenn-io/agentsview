import type { DbMessage as Message } from "../api/generated/index.js";

/**
 * Returns the model's group in aliases, or the name itself when it has none.
 * Only own keys count, so a reported name such as "constructor" never
 * resolves to an inherited object property.
 */
export function groupModelName(aliases: Record<string, string>, model: string): string {
  return Object.hasOwn(aliases, model) ? (aliases[model] ?? model) : model;
}

/**
 * Compute the most frequently used model across assistant messages.
 * Returns empty string if no model data is present.
 * Tie-break: alphabetically first model wins.
 * With aliases, messages count toward their model's group, and the result
 * is the group name.
 */
export function computeMainModel(
  messages: Message[],
  aliases: Record<string, string> = {},
): string {
  const counts = new Map<string, number>();
  for (const m of messages) {
    if (
      m.role === "assistant" &&
      !m.claude_request_id?.includes("/advisor/") &&
      m.model &&
      m.model !== "<synthetic>"
    ) {
      const model = groupModelName(aliases, m.model);
      counts.set(model, (counts.get(model) ?? 0) + 1);
    }
  }
  let best = "";
  let bestN = 0;
  for (const [model, n] of counts) {
    if (n > bestN || (n === bestN && model < best)) {
      best = model;
      bestN = n;
    }
  }
  return best;
}

export interface ModelEffort {
  model: string;
  reasoningEffort: string;
}

export function computeMainModelInfo(
  messages: Message[],
  aliases: Record<string, string> = {},
): ModelEffort {
  const model = computeMainModel(messages, aliases);
  if (!model) {
    return { model: "", reasoningEffort: "" };
  }

  const counts = new Map<string, number>();
  for (const message of messages) {
    if (
      message.role === "assistant" &&
      !message.claude_request_id?.includes("/advisor/") &&
      message.model &&
      groupModelName(aliases, message.model) === model
    ) {
      const effort = message.reasoning_effort ?? "";
      counts.set(effort, (counts.get(effort) ?? 0) + 1);
    }
  }

  let bestEffort = "";
  let bestN = 0;
  for (const [effort, n] of counts) {
    if (n > bestN || (n === bestN && effort < bestEffort)) {
      bestEffort = effort;
      bestN = n;
    }
  }
  return { model, reasoningEffort: bestEffort };
}

export function formatModelEffort(info: ModelEffort): string {
  if (!info.model) return "";
  return info.reasoningEffort ? `${info.model} ${info.reasoningEffort}` : info.model;
}
