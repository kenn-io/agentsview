import type { DbMessage as Message } from "../api/generated/index.js";
import { isToolOnly } from "./content-parser.js";
import { isSkillInvocationMessage } from "./messages.js";

export interface MessageItem {
  kind: "message";
  message: Message;
  /** Skill expansion row that directly precedes this user message. The
   *  message renders it as a disclosure attached to its own card. */
  skill?: Message;
  ordinals: number[];
}

export interface ToolGroupItem {
  kind: "tool-group";
  messages: Message[];
  ordinals: number[];
  timestamp: string;
}

export interface EmptyGroupItem {
  kind: "empty-group";
  messages: Message[];
  ordinals: number[];
  timestamp: string;
}

export type DisplayItem = MessageItem | ToolGroupItem | EmptyGroupItem;

/**
 * The ordinal that stands for an item in selection and prompt navigation. A
 * message item that carries an attached skill covers two ordinals, but the
 * user's prompt is the stop.
 */
export function primaryOrdinal(item: DisplayItem): number {
  return item.kind === "message" ? item.message.ordinal : item.ordinals[0]!;
}

export interface BuildDisplayItemsOptions {
  /** When true, tool-only messages are emitted as individual
   *  MessageItems instead of being grouped into ToolGroupItems.
   *  Useful when tool blocks are filtered out — the individual
   *  MessageContent component can then skip hidden segments. */
  skipToolGrouping?: boolean;
}

/**
 * Reports whether a message has nothing for its card to show: no text, no
 * thinking, and no tool calls. Codex Cloud records one for the empty final
 * answer that closes an image generation turn and for a prompt sent with no
 * text. The records are real turns, so the transcript keeps them in a
 * compact row instead of dropping them.
 */
export function isEmptyMessage(msg: Message): boolean {
  return (
    !msg.is_system &&
    !msg.is_compact_boundary &&
    !msg.has_tool_use &&
    !msg.has_thinking &&
    (msg.tool_calls?.length ?? 0) === 0 &&
    msg.content.trim() === "" &&
    msg.thinking_text.trim() === ""
  );
}

/**
 * Groups consecutive tool-only assistant messages, and consecutive empty
 * messages, into compact display items. Other messages pass through as
 * individual items.
 */
export function buildDisplayItems(
  messages: Message[],
  options?: BuildDisplayItemsOptions,
): DisplayItem[] {
  const groupTools = !options?.skipToolGrouping;
  const items: DisplayItem[] = [];

  for (const msg of messages) {
    const kind = isEmptyMessage(msg)
      ? "empty-group"
      : groupTools && isToolOnly(msg)
        ? "tool-group"
        : null;
    if (kind === null) {
      const prev = items.at(-1);
      if (
        prev?.kind === "message" &&
        prev.skill === undefined &&
        isSkillInvocationMessage(prev.message) &&
        msg.role === "user" &&
        !msg.is_system &&
        prev.message.session_id === msg.session_id &&
        msg.ordinal === prev.message.ordinal + 1
      ) {
        items[items.length - 1] = {
          kind: "message",
          message: msg,
          skill: prev.message,
          ordinals: [prev.message.ordinal, msg.ordinal],
        };
        continue;
      }
      items.push({
        kind: "message",
        message: msg,
        ordinals: [msg.ordinal],
      });
      continue;
    }
    const last = items.at(-1);
    if (last !== undefined && last.kind === kind) {
      last.messages.push(msg);
      last.ordinals.push(msg.ordinal);
      continue;
    }
    items.push({
      kind,
      messages: [msg],
      ordinals: [msg.ordinal],
      timestamp: msg.timestamp,
    });
  }

  return items;
}

/** The ordinal of the next or previous user prompt from the selected stop. */
export function findUserPromptOrdinal(
  items: DisplayItem[],
  selected: number | null,
  delta: number,
  userVisible: boolean,
): number | undefined {
  if (!userVisible) return;

  // One stop per displayed message, so each prompt in an empty group is
  // its own stop.
  const stops = items.flatMap((item) => {
    switch (item.kind) {
      case "message":
        return [
          {
            ordinal: primaryOrdinal(item),
            prompt: item.message.role === "user" && !item.message.is_system,
          },
        ];
      case "tool-group":
        return item.ordinals.map((ordinal) => ({ ordinal, prompt: false }));
      case "empty-group":
        return item.messages.map((message) => ({
          ordinal: message.ordinal,
          prompt: message.role === "user",
        }));
    }
  });
  const selectedIndex = stops.findIndex((stop) => stop.ordinal === selected);
  if (selectedIndex < 0) {
    const prompts = stops.filter((stop) => stop.prompt);
    return (delta > 0 ? prompts[0] : prompts[prompts.length - 1])?.ordinal;
  }

  for (let index = selectedIndex + delta; index >= 0 && index < stops.length; index += delta) {
    const stop = stops[index]!;
    if (stop.prompt) return stop.ordinal;
  }
}
