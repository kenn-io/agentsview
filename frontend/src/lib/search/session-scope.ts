/**
 * One projection of what the current transcript renders.
 *
 * The transcript components and the in-session search index both build their
 * view of a session here, so a block filter can never hide a message in the
 * DOM while search still counts or reveals it. The module stays free of store
 * imports: callers pass the current filters in and receive display items plus
 * the block kinds those items actually render.
 */
import type { DbMessage as Message } from "../api/generated/index.js";
import type { BlockType } from "../stores/ui.svelte.js";
import { hasVisibleSegments } from "../utils/content-parser.js";
import { foldDeliveries } from "../utils/deliveries.js";
import { buildDisplayItems, type DisplayItem } from "../utils/display-items.js";
import { isSkillInvocationMessage, isSystemMessage } from "../utils/messages.js";
import { filterDisplayItemsByTranscriptMode } from "../utils/transcript-mode.js";
import type { SearchBlockKind } from "./block-text.js";

export interface SessionScopeInput {
  messages: readonly Message[];
  /** Transcript mode; absent means normal. */
  transcriptMode?: "normal" | "focused";
  /** Visible block types; absent means every type is visible. */
  visibleBlocks?: ReadonlySet<BlockType>;
  /** Whether any block type is hidden; absent means no filters. */
  hasBlockFilters?: boolean;
  /** Provider rule that keeps an answer before its trailing tool calls. */
  keepAnswerBeforeTrailingTools?: boolean;
  /** Linked message to keep in the transcript even when filters hide it. */
  revealOrdinal?: number;
}

export interface SessionScope {
  /** Display items the current transcript mode and filters render. */
  items: DisplayItem[];
  /** Ordinal of a row added because the link target was hidden. */
  revealedOrdinal?: number;
  /** Display items normal mode renders under the same block filters. */
  normalItems: DisplayItem[];
  /** Messages reachable through `items`, in transcript order and deduplicated. */
  messages: Message[];
  /** Whether an included message can contribute this block kind to search. */
  allowsBlock(message: Message, kind: SearchBlockKind): boolean;
}

/** Look up the provider preference that focused mode respects. */
export function keepsAnswerBeforeTrailingTools(
  providers: readonly { id: string; post_answer_tool_work?: boolean | null }[],
  agentId: string | null | undefined,
): boolean {
  if (agentId == null) return false;
  return providers.some(
    (provider) => provider.id === agentId && provider.post_answer_tool_work === true,
  );
}

/** The filter that owns a row's own text. */
function textBlockType(role: Message["role"]): BlockType {
  return role === "user" || role === "tool" ? role : "assistant";
}

/** Map a searchable block kind to the filter that owns it. */
function kindVisible(
  isVisible: (type: BlockType) => boolean,
  role: Message["role"],
  kind: SearchBlockKind,
): boolean {
  switch (kind) {
    case "system":
      return isVisible("system");
    case "thinking":
      return isVisible("thinking");
    case "code":
      return isVisible("code");
    case "tool-meta":
    case "tool-input":
    case "tool-output":
    case "tool-history":
      return isVisible("tool");
    case "text":
    case "skill":
      return isVisible(textBlockType(role));
  }
}

export function projectSessionScope(input: SessionScopeInput): SessionScope {
  const visibleBlocks = input.visibleBlocks;
  const isVisible = (type: BlockType): boolean =>
    visibleBlocks === undefined || visibleBlocks.has(type);
  // A filtered code fence still renders its manually expandable placeholder.
  // Keep the row in the transcript without adding its code to the search index.
  const isTranscriptBlockVisible = (type: BlockType): boolean => type === "code" || isVisible(type);
  const hasBlockFilters = input.hasBlockFilters ?? false;
  const transcriptMode = input.transcriptMode ?? "normal";

  const rows = foldDeliveries(input.messages);
  const baseMessages = rows.filter((message) => !isSystemMessage(message));
  const baseItems = buildDisplayItems(baseMessages);
  const filteredItems = buildDisplayItems(baseMessages, {
    skipToolGrouping: !isVisible("tool"),
  });
  const messageVisible = (message: Message): boolean =>
    hasVisibleSegments(message, isTranscriptBlockVisible);
  // An empty group keeps the members whose role is still shown, so hiding an
  // unrelated block type does not hide an empty prompt.
  const visibleItems = (source: DisplayItem[]): DisplayItem[] =>
    source.flatMap((item): DisplayItem[] => {
      if (item.kind === "tool-group") return [item];
      if (item.kind === "message") {
        const skill = item.skill;
        if (skill !== undefined) {
          // The skill disclosure and its prompt are filtered independently:
          // split them back apart when only one block type is shown.
          const skillShown = messageVisible(skill);
          const promptShown = messageVisible(item.message);
          if (skillShown && promptShown) return [item];
          if (skillShown) return [{ kind: "message", message: skill, ordinals: [skill.ordinal] }];
          if (promptShown) {
            return [{ kind: "message", message: item.message, ordinals: [item.message.ordinal] }];
          }
          return [];
        }
        return messageVisible(item.message) ? [item] : [];
      }
      const members = item.messages.filter(messageVisible);
      const [first] = members;
      if (first === undefined) return [];
      return [
        {
          kind: "empty-group",
          messages: members,
          ordinals: members.map((message) => message.ordinal),
          timestamp: first.timestamp,
        },
      ];
    });

  const normalItems = hasBlockFilters ? visibleItems(filteredItems) : baseItems;
  let items: DisplayItem[];
  if (transcriptMode === "normal") {
    items = normalItems;
  } else if (!hasBlockFilters) {
    items = filterDisplayItemsByTranscriptMode(baseItems, "focused", {
      keepAnswerBeforeTrailingTools: input.keepAnswerBeforeTrailingTools,
    });
  } else {
    items = visibleItems(
      filterDisplayItemsByTranscriptMode(filteredItems, "focused", {
        keepAnswerBeforeTrailingTools: input.keepAnswerBeforeTrailingTools,
        isMessageVisible: messageVisible,
      }),
    );
  }

  // A linked message the filters hide gets its own unfiltered row, so the link
  // still lands on it. A tool-only message becomes a tool group, which renders
  // its calls whatever the tool filter says.
  const revealed =
    input.revealOrdinal === undefined
      ? undefined
      : rows.find((message) => message.ordinal === input.revealOrdinal);
  const revealBlocks =
    !!revealed &&
    (!normalItems.some((item) => item.ordinals.includes(revealed.ordinal)) ||
      !isVisible(textBlockType(revealed.role)));
  let revealedItem: DisplayItem | undefined;
  if (revealed && !items.some((item) => item.ordinals.includes(revealed.ordinal))) {
    revealedItem = buildDisplayItems([revealed])[0]!;
    const at = items.findIndex((item) => item.ordinals[0]! > revealed.ordinal);
    items =
      at < 0 ? [...items, revealedItem] : [...items.slice(0, at), revealedItem, ...items.slice(at)];
  }
  // The linked message's own row renders every block; a tool group renders its calls.
  const linkedItem = revealed && items.find((item) => item.ordinals.includes(revealed.ordinal));
  const revealedVisible = (message: Message, type: BlockType): boolean =>
    revealBlocks &&
    message === revealed &&
    ((linkedItem?.kind === "message" && linkedItem.message === revealed) ||
      (type === "tool" && linkedItem?.kind === "tool-group"));

  const messages: Message[] = [];
  const included = new Set<Message>();
  for (const item of items) {
    const group = item.kind === "message" ? [item.message] : item.messages;
    for (const message of group) {
      if (included.has(message)) continue;
      included.add(message);
      messages.push(message);
    }
  }

  return {
    items,
    revealedOrdinal: revealBlocks ? revealed?.ordinal : undefined,
    normalItems,
    messages,
    // Skill expansions are never searchable, whether they render on their own
    // row or attached to the prompt that follows them.
    allowsBlock: (message, kind) =>
      !isSkillInvocationMessage(message) &&
      included.has(message) &&
      kindVisible((type) => isVisible(type) || revealedVisible(message, type), message.role, kind),
  };
}
