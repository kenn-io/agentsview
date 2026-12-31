import { recencyKey } from "../../stores/sessionStatus.svelte.js";
import type { SessionGroup, SessionGroupInput } from "../../stores/sessionGroups.js";
import { sessionAncestryMatcher } from "../../utils/session-ancestry.js";
import { Setting } from "@kenn-io/kit-ui";
import { flagCodec } from "../../utils/settings.js";

export const ITEM_HEIGHT = 42;
// A row showing years carries its timestamp on a third line.
const YEAR_ITEM_HEIGHT = 56;
const CHILD_ITEM_HEIGHT = 34;
const YEAR_CHILD_ITEM_HEIGHT = 50;
const TEAM_HEADER_HEIGHT = 28;
export const HEADER_HEIGHT = 28;
export const OVERSCAN = 10;
const STORAGE_KEY = "agentsview-group-by-agent";
export const STORAGE_KEY_GROUP = "agentsview-group-mode";

export type GroupMode = "none" | "agent" | "project";

export interface GroupSection {
  label: string;
  groups: SessionGroup[];
}

/** @deprecated Use GroupSection */
export type AgentSection = GroupSection;

export interface DisplayItem {
  id: string;
  type: "header" | "session" | "team-group" | "subagent-group";
  label: string;
  count: number;
  group?: SessionGroup;
  /** Session groups represented by a collapsible section header. */
  sectionGroups?: SessionGroup[];
  /** Sessions represented by a collapsible child-group header. */
  memberSessionIds?: string[];
  /** For child items within an expanded continuation chain. */
  session?: SessionGroupInput;
  /** True when this is a child session inside an expanded group. */
  isChild?: boolean;
  /** Nesting depth: 0 = root, 1 = child/team-group, 2+ = teammate or nested subagent. */
  depth?: number;
  /** True when this is the last sibling at its depth level. */
  isLastChild?: boolean;
  /** True when this depth-1 item has a following depth-1 sibling
   *  (used to draw the vertical connector line through this row). */
  hasNextSiblingAtDepth1?: boolean;
  height: number;
  top: number;
}

/**
 * Read the legacy grouping flag as a fallback for the current setting.
 */
export function getLegacyGroupMode(): GroupMode {
  return new Setting(STORAGE_KEY, false, flagCodec).value ? "agent" : "none";
}

/**
 * Select the best primary session from a list using the same
 * recency rule as buildSessionGroups: for groups with subagents
 * prefer the root session (matching the group key), otherwise
 * pick the most recently active session.
 */
export function selectPrimaryId(sessions: SessionGroupInput[], groupKey: string): string {
  if (sessions.length === 0) return groupKey;
  const hasSubagents = sessions.some((s) => s.relationship_type === "subagent");
  if (hasSubagents) {
    const root = sessions.find((s) => s.id === groupKey);
    return root ? root.id : sessions[0]!.id;
  }
  let best = sessions[0]!;
  let bestKey = recencyKey(best);
  for (let i = 1; i < sessions.length; i++) {
    const s = sessions[i]!;
    const k = recencyKey(s);
    if (k > bestKey) {
      bestKey = k;
      best = s;
    }
  }
  return best.id;
}

/** The session a group's row shows, which also names its section. */
export function groupPrimary(g: SessionGroup): SessionGroupInput | undefined {
  return g.sessions.find((s) => s.id === g.primarySessionId) ?? g.sessions[0];
}

/** Sessions in a group, counting those the list left out. */
export function groupSessionCount(g: SessionGroup): number {
  const ids = new Set(g.sessions.map((s) => s.id));
  for (const s of g.sessions) {
    for (const [, ...omitted] of s.omitted_runs ?? []) for (const id of omitted) ids.add(id);
  }
  return ids.size;
}

/**
 * Build grouped sections from flat session groups.
 * Groups by agent name or project depending on mode.
 * Returns empty array when mode is "none".
 */
export function buildGroupSections(groups: SessionGroup[], mode: GroupMode): GroupSection[] {
  if (mode === "none") return [];
  const map = new Map<string, SessionGroup[]>();
  for (const g of groups) {
    const primary = groupPrimary(g);
    if (!primary) continue;
    const key = mode === "agent" ? primary.agent : primary.project;
    let list = map.get(key);
    if (!list) {
      list = [];
      map.set(key, list);
    }
    list.push(g);
  }
  // Sort by count descending (most sessions first).
  return Array.from(map.entries())
    .sort((a, b) => b[1].length - a[1].length)
    .map(([label, groups]) => ({ label, groups }));
}

/** Check if a session is a teammate (received a <teammate-message>). */
function isTeammateByMessage(s: SessionGroupInput): boolean {
  return s.is_teammate ?? s.first_message?.includes("<teammate-message") ?? false;
}

/**
 * Check if a session is a subagent (has relationship_type === "subagent").
 * Continuation/fork sessions are NOT subagents.
 */
function isSubagent(s: SessionGroupInput): boolean {
  return s.relationship_type === "subagent";
}

/**
 * Check if a session is a subagent descendant — either it has
 * relationship_type === "subagent" itself, or one of its ancestors
 * in the group does.  This ensures that continuations/forks of a
 * subagent stay under the "Subagents" group header instead of
 * being miscategorised as plain continuations.
 */
export function subagentDescendantMatcher(
  groupSessions: SessionGroupInput[],
): (session: SessionGroupInput) => boolean {
  return sessionAncestryMatcher(groupSessions, isSubagent);
}

/**
 * Map each subagent's visible launcher ("" for the group root) to its
 * children, keeping the input's sibling order. A run whose launcher
 * this group doesn't show stays at the root, and a run that would
 * nest under its own descendant stays at the root too.
 */
function subagentTree(subagents: SessionGroupInput[]): Map<string, SessionGroupInput[]> {
  const byId = new Map<string, SessionGroupInput>();
  for (const s of subagents) {
    if (!byId.has(s.id)) byId.set(s.id, s);
  }
  const parentOf = new Map<string, string>();
  for (const s of subagents) {
    let parent = "";
    const parents = s.parent_session_id ? [s.parent_session_id] : (s.parent_session_ids ?? []);
    for (let i = parents.length - 1; i >= 0; i--) {
      const candidate = byId.get(parents[i]!);
      if (candidate && candidate.id !== s.id) {
        parent = candidate.id;
        break;
      }
    }
    for (let id = parent; id; id = parentOf.get(id) ?? "") {
      if (id === s.id) {
        parent = "";
        break;
      }
    }
    parentOf.set(s.id, parent);
  }
  const childrenOf = new Map<string, SessionGroupInput[]>();
  for (const s of subagents) {
    const parent = parentOf.get(s.id)!;
    let list = childrenOf.get(parent);
    if (!list) {
      list = [];
      childrenOf.set(parent, list);
    }
    list.push(s);
  }
  return childrenOf;
}

/**
 * Emit display items for a single SessionGroup, expanding
 * child sessions when the group key is in expandedGroups.
 *
 * When a group contains teammate sessions, they are placed
 * under a synthetic "Team (N)" expandable node at depth 1,
 * and the teammates themselves render at depth 2. Regular
 * subagents remain at depth 1. This gives the 3-level tree:
 *   Session (depth 0) > Subagent (depth 1)
 *   Session (depth 0) > Team (depth 1) > Teammate (depth 2)
 */
function emitGroupItems(
  g: SessionGroup,
  label: string,
  expandedGroups: Set<string>,
  items: DisplayItem[],
  y: { value: number },
  alwaysShowYear: boolean,
): void {
  const hasChildren = g.sessions.length > 1;
  const itemHeight = alwaysShowYear ? YEAR_ITEM_HEIGHT : ITEM_HEIGHT;
  const childHeight = alwaysShowYear ? YEAR_CHILD_ITEM_HEIGHT : CHILD_ITEM_HEIGHT;
  const isExpanded = hasChildren && expandedGroups.has(g.key);

  // Primary session (depth 0)
  items.push({
    id: label ? `session:${label}:${g.primarySessionId}` : `session:${g.primarySessionId}`,
    type: "session",
    label,
    count: 0,
    group: g,
    depth: 0,
    height: itemHeight,
    top: y.value,
  });
  y.value += itemHeight;

  if (!isExpanded) return;

  // Separate children into subagents, teammates, and continuations.
  // Use allSessions (unfiltered) for ancestry classification so that
  // filtered-out ancestors don't break the parent-chain walk.
  const children = g.sessions.filter((s) => s.id !== g.primarySessionId);
  const ancestryPool = g.allSessions ?? g.sessions;
  const isSubagentChild = subagentDescendantMatcher(ancestryPool);
  const isTeammateChild = sessionAncestryMatcher(ancestryPool, isTeammateByMessage);
  const subagents: SessionGroupInput[] = [];
  const teammates: SessionGroupInput[] = [];
  const continuations: SessionGroupInput[] = [];
  for (const s of children) {
    if (isSubagentChild(s)) {
      subagents.push(s);
    } else if (isTeammateChild(s)) {
      teammates.push(s);
    } else {
      continuations.push(s);
    }
  }

  // Sort each child group most-recent-first so the sidebar
  // matches the main session list ordering convention.
  const byRecencyDesc = (a: SessionGroupInput, b: SessionGroupInput) =>
    recencyKey(b).localeCompare(recencyKey(a));
  continuations.sort(byRecencyDesc);
  subagents.sort(byRecencyDesc);
  teammates.sort(byRecencyDesc);

  // Continuations render inline at depth 1 (no sub-group header).
  for (let i = 0; i < continuations.length; i++) {
    const s = continuations[i]!;
    // Determine if this is the last depth-1 sibling (accounting
    // for subsequent sub-group headers).
    const hasFollowingGroup = subagents.length > 0 || teammates.length > 0;
    const isLast = i === continuations.length - 1 && !hasFollowingGroup;
    items.push({
      id: `child:${g.key}:${s.id}`,
      type: "session",
      label,
      count: 0,
      group: g,
      session: s,
      isChild: true,
      depth: 1,
      isLastChild: isLast,
      height: childHeight,
      top: y.value,
    });
    y.value += childHeight;
  }

  // Count depth-1 group headers (subagents + team).
  const hasSubagentGroup = subagents.length > 0;
  const hasTeamGroup = teammates.length > 0;
  const depth1Count = (hasSubagentGroup ? 1 : 0) + (hasTeamGroup ? 1 : 0);
  let depth1Idx = 0;

  // Emit "Subagents (N)" group header + children at depth 2.
  if (hasSubagentGroup) {
    const subKey = `subagent:${g.key}`;
    const subExpanded = expandedGroups.has(subKey);

    items.push({
      id: `subagent-group:${g.key}`,
      type: "subagent-group",
      label: "Subagents",
      count: subagents.length,
      group: g,
      memberSessionIds: subagents.map((session) => session.id),
      depth: 1,
      isLastChild: depth1Idx === depth1Count - 1,
      height: TEAM_HEADER_HEIGHT,
      top: y.value,
    });
    y.value += TEAM_HEADER_HEIGHT;
    depth1Idx++;

    if (subExpanded) {
      const childrenOf = subagentTree(subagents);
      const emit = (parentId: string, depth: number) => {
        const siblings = childrenOf.get(parentId) ?? [];
        for (let i = 0; i < siblings.length; i++) {
          const s = siblings[i]!;
          items.push({
            id: `child:${g.key}:${s.id}`,
            type: "session",
            label,
            count: 0,
            group: g,
            session: s,
            isChild: true,
            depth,
            isLastChild: i === siblings.length - 1,
            height: childHeight,
            top: y.value,
          });
          y.value += childHeight;
          emit(s.id, depth + 1);
        }
      };
      emit("", 2);
    }
  }

  // Emit "Team (N)" group header + children at depth 2.
  if (hasTeamGroup) {
    const teamKey = `team:${g.key}`;
    const teamExpanded = expandedGroups.has(teamKey);

    items.push({
      id: `team-group:${g.key}`,
      type: "team-group",
      label: "Team",
      count: teammates.length,
      group: g,
      memberSessionIds: teammates.map((session) => session.id),
      depth: 1,
      isLastChild: depth1Idx === depth1Count - 1,
      height: TEAM_HEADER_HEIGHT,
      top: y.value,
    });
    y.value += TEAM_HEADER_HEIGHT;

    if (teamExpanded) {
      for (let i = 0; i < teammates.length; i++) {
        const s = teammates[i]!;
        items.push({
          id: `child:${g.key}:${s.id}`,
          type: "session",
          label,
          count: 0,
          group: g,
          session: s,
          isChild: true,
          depth: 2,
          isLastChild: i === teammates.length - 1,
          height: childHeight,
          top: y.value,
        });
        y.value += childHeight;
      }
    }
  }
}

/**
 * Build a flat list of DisplayItems for virtual scrolling.
 * When mode is "none", produces a simple flat list.
 * Otherwise, interleaves header rows and session rows,
 * respecting collapsed groups. Continuation chains expand
 * inline when their group key is in expandedGroups.
 */
export function buildDisplayItems(
  groups: SessionGroup[],
  sections: GroupSection[],
  mode: GroupMode,
  collapsed: Set<string>,
  expandedGroups: Set<string>,
  alwaysShowYear = false,
): DisplayItem[] {
  const y = { value: 0 };

  if (mode === "none") {
    const items: DisplayItem[] = [];
    for (const g of groups) {
      emitGroupItems(g, "", expandedGroups, items, y, alwaysShowYear);
    }
    return items;
  }

  const items: DisplayItem[] = [];
  for (const section of sections) {
    items.push({
      id: `header:${section.label}`,
      type: "header",
      label: section.label,
      count: section.groups.length,
      sectionGroups: section.groups,
      height: HEADER_HEIGHT,
      top: y.value,
    });
    y.value += HEADER_HEIGHT;

    if (!collapsed.has(section.label)) {
      for (const g of section.groups) {
        emitGroupItems(g, section.label, expandedGroups, items, y, alwaysShowYear);
      }
    }
  }
  return items;
}

function displaySessionId(item: DisplayItem): string | null {
  if (item.type !== "session") return null;
  if (item.isChild) return item.session?.id ?? null;
  return item.group?.primarySessionId ?? null;
}

/**
 * Find the next rendered session row. When a collapsed lineage or section
 * hides the active session, treat its visible representative as the current
 * position.
 */
export function adjacentVisibleSessionId(
  displayItems: DisplayItem[],
  activeSessionId: string | null,
  delta: number,
): string | null {
  if (!activeSessionId) return null;

  let current = displayItems.findIndex((item) => displaySessionId(item) === activeSessionId);
  if (current < 0) {
    current = displayItems.findIndex((item) => item.memberSessionIds?.includes(activeSessionId));
  }
  if (current < 0) {
    current = displayItems.findIndex(
      (item) =>
        item.type === "session" &&
        item.group?.sessions.some((session) => session.id === activeSessionId),
    );
  }
  if (current < 0) {
    current = displayItems.findIndex(
      (item) =>
        item.type === "header" &&
        item.sectionGroups?.some((group) =>
          group.sessions.some((session) => session.id === activeSessionId),
        ),
    );
  }

  if (current < 0) {
    const rows = displayItems.filter((item) => item.type === "session");
    const edge = delta > 0 ? rows[0] : rows[rows.length - 1];
    return edge ? displaySessionId(edge) : null;
  }

  for (let next = current + delta; next >= 0 && next < displayItems.length; next += delta) {
    const id = displaySessionId(displayItems[next]!);
    if (id) return id;
  }
  return null;
}

/**
 * Compute total pixel height of the display items list.
 */
export function computeTotalSize(displayItems: DisplayItem[]): number {
  if (displayItems.length === 0) return 0;
  const last = displayItems[displayItems.length - 1]!;
  return last.top + last.height;
}

/**
 * Binary search for the index of the first visible item given
 * scrollY position.  Accounts for OVERSCAN rows before the
 * viewport.
 */
export function findStart(displayItems: DisplayItem[], scrollY: number): number {
  const target = scrollY - OVERSCAN * ITEM_HEIGHT;
  let lo = 0;
  let hi = displayItems.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (displayItems[mid]!.top + displayItems[mid]!.height <= target) {
      lo = mid + 1;
    } else {
      hi = mid;
    }
  }
  return Math.max(0, lo);
}
