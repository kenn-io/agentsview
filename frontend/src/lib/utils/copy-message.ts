import type { DbMessage as Message } from "../api/generated/index.js";
import { providerCalls } from "./content-parser.js";
import { isTaskCall, parseToolInput } from "../search/tool-input.js";
import { extractToolParamMeta, generateFallbackContent, toolCopyText } from "./tool-params.js";

/**
 * Format a message for clipboard copy, including tool call content.
 */
export function formatMessageForCopy(message: Message): string {
  const parts: string[] = [];

  if (message.content) {
    parts.push(message.content);
  }

  if (message.tool_calls?.length) {
    for (const tc of providerCalls(message.tool_calls)) {
      const input = parseToolInput(tc.input_json);
      const params = input.params ?? {};
      const meta = extractToolParamMeta(tc.category ?? "", params) ?? [];
      const metaStr = meta.map((m) => `${m.label}: ${m.value}`).join(" | ");
      const header = metaStr ? `[${tc.tool_name}] ${metaStr}` : `[${tc.tool_name}]`;

      parts.push(header);

      // The display text shortens Pi edit operations; copy them whole.
      const taskPrompt = isTaskCall(tc) && typeof params.prompt === "string" ? params.prompt : null;
      const body =
        input.raw ??
        (Array.isArray(params.edits) ? toolCopyText(tc.tool_name, tc.category, params) : null) ??
        (tc.category ? generateFallbackContent(tc.category, params, Infinity) : null) ??
        generateFallbackContent(tc.tool_name, params, Infinity) ??
        (taskPrompt && !message.content?.includes(taskPrompt) ? taskPrompt : null);
      if (body) parts.push(body);

      if (tc.result_content) parts.push(tc.result_content);
    }
  }

  return parts.join("\n\n");
}
