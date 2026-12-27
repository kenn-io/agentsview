// T3 Code and Codex write notices into user turns. Those after the first prompt
// show as cards. Only the page's copy changes; archive counts stay the same.
import type { DbMessage as Message } from "../api/generated/index.js";
import { parseTypedPrompt, splitHarnessFolds } from "./content-parser.js";
import { isPromptMessage } from "./messages.js";

// Matched against a message's first line. Headers that harnessOpening in
// internal/parser/harness_message.go also knows stay as strict as there.
const HEADERS = {
  task_report:
    /^(?:Delegated tasks? node:delegated-task:|Delegated tasks? finished\. Read the result with task_status \{|Delegated tasks finished\. Call task_status once per taskId in \[|Delegated task (?:".+" )?\[\w+\](?: in child thread | \(…)|Subagent (?:completed|failed|cancelled|interrupted): |Background command completed(?: \(exit -?\d+\))?: )/,
  pull_request_update:
    /^(?:Update on pull request #\d+ \(https?:\/\/[^ )]+\), which T3 Code is watching for you:|Pull request #\d+ \(https?:\/\/[^ )]+\) was (?:merged|closed without merging).*?, so T3 Code stopped watching it\.|T3 Code stopped watching pull request #\d+ \(https?:\/\/[^ )]+\) because )/,
  scheduled_prompt:
    /^\[T3 Code: scheduled task ".+" sent this prompt, not the user typing in this chat\.\]$/,
  hook_reply: /^<hook_prompt hook_run_id="stop:[^"]+">/,
  peer_message:
    /^\[T3 Code: (?:the agent in T3 thread ".+"(?: on linked environment ".+")? sent this message, not the user\.|this message came through T3 Code's tools, not from the user typing in this chat\.)\]$/,
};

// The transcript and Find project the same rows separately and compare them
// by identity, so both must get the same copy.
const folded = new WeakMap<Message, Message>();

function fold(row: Message): Message {
  const line = splitHarnessFolds(row.content).text.split("\n", 1)[0]!;
  const subtype = Object.entries(HEADERS).find(([, header]) => header.test(line))?.[0];
  // The cards draw only text, so pictures and joined typed requests stay as they are.
  const typed = row.content.includes("\n\nUser message:\n");
  if (!subtype || typed || parseTypedPrompt(row.content).some((p) => p.type === "images"))
    return row;
  return { ...row, is_system: true, source_subtype: subtype };
}

/** Turns delivered messages into system rows, except the session's opener;
 * `fromStart` says whether these rows reach back to it. */
export function foldDeliveries(
  rows: readonly Message[],
  fromStart = rows[0]?.ordinal === 0,
): Message[] {
  const opener = fromStart ? rows.find(isPromptMessage) : undefined;
  return rows.map((row) => {
    if (row === opener || !isPromptMessage(row)) return row;
    let copy = folded.get(row);
    if (!copy) folded.set(row, (copy = fold(row)));
    return copy;
  });
}
