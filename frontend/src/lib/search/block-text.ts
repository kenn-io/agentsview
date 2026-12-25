/** Collect the searchable text blocks rendered by one transcript message. */
import type { DbMessage as Message, DbToolCall as ToolCall } from "../api/generated/index.js";
import { LRUCache } from "../utils/cache.js";
import {
  enrichSegments,
  parseMessageContent,
  parseTypedPrompt,
  type PromptSegment,
} from "../utils/content-parser.js";
import { renderMarkdown, type MarkdownRenderOptions } from "../utils/markdown.js";
import {
  delegationSubtype,
  isSystemMessage,
  isTypedPrompt,
  splitUserImageLines,
} from "../utils/messages.js";
import { displayToolResult } from "../utils/toolDisplay.js";
import { domText } from "./dom-text.js";
import { resolveToolInputText, toolMetaTags } from "./tool-input.js";

export { resolveToolInputText } from "./tool-input.js";

export type SearchBlockKind =
  | "text"
  | "system"
  | "thinking"
  | "code"
  | "skill"
  | "tool-meta"
  | "tool-input"
  | "tool-output"
  | "tool-history";

export interface SearchBlock {
  key: string;
  ordinal: number;
  kind: SearchBlockKind;
  text: string;
  label?: string;
  /** Tool output stored as a message, which is searched by letter case only. */
  caseOnly?: boolean;
}

const messageBlocks = [
  new WeakMap<Message, SearchBlock[]>(),
  new WeakMap<Message, SearchBlock[]>(),
];
const markdownText = [new LRUCache<string, string>(500), new LRUCache<string, string>(500)];

/** Keys are independent of filters, mount state, and search query. */
export function blockKey(ordinal: number, kind: SearchBlockKind, index: number | string): string {
  return `${ordinal}:${kind}:${index}`;
}

function renderedText(content: string, options: MarkdownRenderOptions): string {
  const cache = markdownText[options.renderUnknownXmlBlocksAsPreformatted ? 1 : 0]!;
  const cached = cache.get(content);
  if (cached !== undefined) return cached;
  // Text and skill blocks render file links as text, so index the same output.
  const html = renderMarkdown(content, { ...options, fileLinksAsText: true });
  const root = new DOMParser().parseFromString(html, "text/html");
  const text = domText(root.body);
  cache.set(content, text);
  return text;
}

/**
 * Mirror MessageContent's segment-first, tool-call-second rendering order.
 * Message object identity is the version: SSE replacements invalidate this cache.
 * Inline subagent transcripts belong to another session and are not traversed.
 */
export function collectSearchBlocks(
  message: Message,
  options: MarkdownRenderOptions = {},
): SearchBlock[] {
  const cache = messageBlocks[options.renderUnknownXmlBlocksAsPreformatted ? 1 : 0]!;
  const cached = cache.get(message);
  if (cached) return cached;
  const blocks: SearchBlock[] = [];
  cache.set(message, blocks);
  if (message.is_compact_boundary) return blocks;
  if (message.is_system) {
    if (delegationSubtype(message) === "peer_message") {
      blocks.push({
        key: blockKey(message.ordinal, "system", 0),
        ordinal: message.ordinal,
        kind: "system",
        text: message.content,
      });
    }
    return blocks;
  }
  if (isSystemMessage(message)) return blocks;
  const typed = isTypedPrompt(message);
  const segments: PromptSegment[] = typed
    ? parseTypedPrompt(splitUserImageLines(message.content).text)
    : enrichSegments(parseMessageContent(message), message.tool_calls);
  const caseOnly =
    message.source_subtype === "tool_result" &&
    (message.role === "user" || message.role === "assistant");
  const add = (kind: SearchBlockKind, index: number | string, text: string, label?: string) => {
    if (!text) return;
    blocks.push({
      key: blockKey(message.ordinal, kind, index),
      ordinal: message.ordinal,
      kind,
      text,
      label,
      caseOnly,
    });
  };
  segments.forEach((segment, index) => {
    if (segment.type === "tool" || segment.type === "xml-fold" || segment.type === "images") return;
    const text =
      segment.type === "skill" || (segment.type === "text" && !typed)
        ? renderedText(segment.content, options)
        : segment.content;
    add(segment.type, index, text, segment.label);
  });

  const addTool = (
    call: ToolCall | undefined,
    content: string,
    index: number | string,
    label?: string,
  ) => {
    const name = call?.tool_name ?? label;
    toolMetaTags(call)?.forEach((tag, tagIndex) => {
      add("tool-meta", `${index}.${tagIndex}`, tag.value, name);
    });
    add("tool-input", index, resolveToolInputText(call, content), name);
    const output = displayToolResult(call?.result_content ?? "");
    add("tool-output", index, output, name);
    call?.result_events?.forEach((event, eventIndex) => {
      const text = displayToolResult(event.content);
      // The API also returns a call's result as its result event; count it once.
      if (text !== output) add("tool-history", `${index}.${eventIndex}`, text, name);
    });
  };
  if (message.tool_calls?.length) {
    message.tool_calls.forEach((call, index) => addTool(call, "", index));
  } else {
    segments
      .filter((segment) => segment.type === "tool")
      .forEach((segment, index) => {
        addTool(segment.toolCall, segment.content, `seg${index}`, segment.label);
      });
  }
  return blocks;
}
