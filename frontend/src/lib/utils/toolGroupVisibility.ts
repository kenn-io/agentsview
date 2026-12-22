import type { DbMessage as Message } from "../api/generated/index.js";
import { enrichSegments, parseMessageContent, providerCalls } from "./content-parser.js";

/** Tool calls a long tool group shows before its "show more" footer, and how
 *  many more each "show more" adds. */
export const TOOL_GROUP_PAGE_CALLS = 8;

/** Calls one message contributes to a tool group: its structured calls, or
 *  the tool segments parsed from its text for agents without them. */
export function messageToolCount(message: Message): number {
  const structured = providerCalls(message.tool_calls).length;
  if (structured > 0) return structured;
  return enrichSegments(parseMessageContent(message), message.tool_calls).filter(
    (segment) => segment.type === "tool",
  ).length;
}

/** The leading messages of a tool group, in display order, that fit `limit`
 *  calls. A message's calls stay together, so the last shown message can
 *  carry the count past the limit. */
export function visibleToolGroupMessages(messages: Message[], limit: number): Message[] {
  let shown = 0;
  for (let i = 0; i < messages.length; i++) {
    if (shown >= limit) return messages.slice(0, i);
    shown += messageToolCount(messages[i]!);
  }
  return messages;
}

/** The saved call budget for a tool group whose members are `messages`
 *  (ascending). The budget is saved under a stable ordinal in the group. Loading
 *  older history can put new members in front of that ordinal; when they
 *  display first, the budget grows by their calls so the calls the reader
 *  already opened stay shown. */
export function savedShownCalls(
  saved: ReadonlyMap<number, number>,
  messages: Message[],
  newestFirst: boolean,
): number | undefined {
  let before = 0;
  for (const message of messages) {
    const calls = saved.get(message.ordinal);
    if (calls !== undefined)
      return newestFirst ? Math.max(TOOL_GROUP_PAGE_CALLS, calls) : calls + before;
    before += messageToolCount(message);
  }
  return undefined;
}
