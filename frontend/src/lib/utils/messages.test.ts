import { describe, it, expect } from "vite-plus/test";
import type { DbMessage as Message } from "../api/generated/index.js";
import {
  delegationSubtype,
  isPromptMessage,
  isSkillInvocationMessage,
  systemBoundarySubtype,
  isSystemMessage,
  normalizeMessagePreview,
  previewMessage,
} from "./messages.js";
import { msg } from "./test-messages.js";

describe("delegation messages", () => {
  const envelope =
    "[Message] timestamp=2026-12-02T20:40:34Z sender=agent priority=MESSAGE_PRIORITY_HIGH content=hello";

  it("shows each system delegation and follow-up as a boundary", () => {
    const rows = [
      envelope,
      "  [Message] timestamp=2026-12-02T20:40:34Z sender=peer priority=MESSAGE_PRIORITY_HIGH content=follow-up  ",
    ].map((content) => msg({ is_system: true, source_subtype: "", content }));
    for (const row of rows) {
      expect(delegationSubtype(row)).toBe("peer_message");
      expect(isSystemMessage(row)).toBe(false);
      expect(systemBoundarySubtype(row)).toBe("peer_message");
    }
  });

  it("keeps unrelated system messages hidden", () => {
    const row = msg({
      is_system: true,
      content:
        "[Message] timestamp=2026-12-02T20:40:34Z sender=agent priority=MESSAGE_PRIORITY_HIGH",
    });
    expect(isSystemMessage(row)).toBe(true);
    expect(systemBoundarySubtype(row)).toBeUndefined();
  });

  it("keeps a typed envelope as a prompt", () => {
    const row = msg({ role: "user", content: envelope });
    expect(delegationSubtype(row)).toBeUndefined();
    expect(systemBoundarySubtype(row)).toBeUndefined();
    expect(isPromptMessage(row)).toBe(true);
  });

  it("preserves existing subtypes", () => {
    const row = msg({ is_system: true, source_subtype: "system_reminder", content: envelope });
    expect(delegationSubtype(row)).toBe("system_reminder");
    expect(isSystemMessage(row)).toBe(true);
  });

  it("shows completed fallback delegation steps without treating them as prompts", () => {
    const row = msg({
      role: "user",
      is_system: true,
      source_type: "SYSTEM_MESSAGE",
      source_subtype: "DONE",
      content: envelope,
    });
    expect(delegationSubtype(row)).toBe("peer_message");
    expect(isSystemMessage(row)).toBe(false);
    expect(systemBoundarySubtype(row)).toBe("peer_message");
    expect(isPromptMessage(row)).toBe(false);
    expect(delegationSubtype(msg({ ...row, source_subtype: "RUNNING" }))).toBe("peer_message");
    expect(delegationSubtype(msg({ ...row, source_type: "OTHER" }))).toBe("DONE");
    expect(delegationSubtype(msg({ ...row, content: "system update" }))).toBe("DONE");
    expect(isSystemMessage(msg({ ...row, content: "system update" }))).toBe(true);
  });
});

describe("isSystemMessage", () => {
  it("returns true when is_system flag is set", () => {
    expect(isSystemMessage(msg({ is_system: true }))).toBe(true);
  });

  it("returns true for is_system regardless of role", () => {
    expect(isSystemMessage(msg({ is_system: true, role: "assistant" }))).toBe(true);
  });

  it("returns false for normal user message", () => {
    expect(isSystemMessage(msg({ role: "user", content: "fix the bug" }))).toBe(false);
  });

  it("returns false for assistant message without is_system", () => {
    expect(isSystemMessage(msg({ role: "assistant", content: "sure" }))).toBe(false);
  });

  it.each([
    ["continuation", "This session is being continued from a previous..."],
    ["interrupted", "[Request interrupted by user]"],
    ["task-notification", "<task-notification>done</task-notification>"],
    ["command-message", "<command-message>commit</command-message>"],
    ["command-name", "<command-name>/commit</command-name>"],
    ["local-command", "<local-command-output>ok</local-command-output>"],
    ["stop hook", "Stop hook feedback: blocked"],
    ["legacy goal context", "\n\t<goal_context>state</goal_context>"],
    ["codex internal goal context", '  <codex_internal_context source="goal">state'],
    [
      "codex internal goal context with attr before source",
      '<codex_internal_context foo="bar" source="goal">state',
    ],
    [
      "codex internal goal context with attr after source",
      '<codex_internal_context source="goal" foo="bar">state',
    ],
  ])("detects prefix-based system message: %s", (_label, content) => {
    expect(isSystemMessage(msg({ content }))).toBe(true);
  });

  it("does not match partial prefix", () => {
    expect(isSystemMessage(msg({ content: "This session is great" }))).toBe(false);
  });

  it("does not match a prefix-adjacent task notification", () => {
    expect(isSystemMessage(msg({ content: "<task-notification-status>ready" }))).toBe(false);
  });

  it("hides reminder-only fallback content", () => {
    expect(
      isSystemMessage(msg({ content: "<system-reminder>remember this</system-reminder>" })),
    ).toBe(true);
  });

  it("keeps reminder-prefixed real prompts visible", () => {
    expect(
      isSystemMessage(
        msg({
          content: "<system-reminder>remember this</system-reminder>\n\nreal prompt",
        }),
      ),
    ).toBe(false);
  });

  it.each([
    "<system-reminder>a</system-reminder><task-notification>done</task-notification>",
    "<system-reminder>a</system-reminder><system-reminder>b</system-reminder>",
    "<system-reminder>a</system-reminder><goal_context>state</goal_context>",
  ])("classifies the terminal remainder: %s", (content) => {
    expect(isSystemMessage(msg({ content }))).toBe(true);
  });

  it.each(["<system-reminder>a</system-reminder>real prompt", "<system-reminder>a"])(
    "keeps non-classified reminder content visible: %s",
    (content) => {
      expect(isSystemMessage(msg({ content }))).toBe(false);
    },
  );

  it("keeps attributed reminder classification unchanged", () => {
    // Preview stripping widened the tag match; classification did not.
    expect(
      isSystemMessage(msg({ content: '<system-reminder data-role="x">c</system-reminder>' })),
    ).toBe(false);
  });

  it("hides system reminders without making them visible cards", () => {
    expect(isSystemMessage(msg({ is_system: true, source_subtype: "system_reminder" }))).toBe(true);
  });

  it.each([
    ["non-goal internal context", '<codex_internal_context source="other">state'],
    ["data-source attribute", '<codex_internal_context data-source="goal">state'],
    ["missing closing tag delimiter", '<codex_internal_context source="goal" state'],
  ])("does not detect non-goal codex context: %s", (_label, content) => {
    expect(isSystemMessage(msg({ content }))).toBe(false);
  });

  it.each([
    "continuation",
    "resume",
    "interrupted",
    "task_notification",
    "stop_hook",
    "peer_message",
  ])("keeps promoted subtype %s visible even with is_system=true", (subtype) => {
    expect(isSystemMessage(msg({ is_system: true, source_subtype: subtype }))).toBe(false);
  });

  it("hides unknown source_subtype when is_system is true", () => {
    expect(isSystemMessage(msg({ is_system: true, source_subtype: "future_subtype" }))).toBe(true);
  });
});

describe("normalizeMessagePreview", () => {
  it("returns empty string for null/undefined/empty", () => {
    expect(normalizeMessagePreview(null)).toBe("");
    expect(normalizeMessagePreview(undefined)).toBe("");
    expect(normalizeMessagePreview("")).toBe("");
  });

  it("strips <bash-input> tags and prefixes with !", () => {
    expect(normalizeMessagePreview("<bash-input>git pull origin main</bash-input>")).toBe(
      "!git pull origin main",
    );
  });

  it("unwraps <bash-stdout> and <bash-stderr>", () => {
    expect(normalizeMessagePreview("<bash-stdout>hello</bash-stdout>")).toBe("hello");
    expect(normalizeMessagePreview("<bash-stderr>oops</bash-stderr>")).toBe("oops");
  });

  it("normalizes a sequence of input + stdout", () => {
    expect(
      normalizeMessagePreview("<bash-input>echo hi</bash-input>\n<bash-stdout>hi</bash-stdout>"),
    ).toBe("!echo hi\nhi");
  });

  it("leaves plain prose untouched", () => {
    expect(normalizeMessagePreview("just a regular message")).toBe("just a regular message");
  });

  it("trims whitespace inside the wrapper", () => {
    expect(normalizeMessagePreview("<bash-input>  ls -la  </bash-input>")).toBe("!ls -la");
  });
});

describe("previewMessage", () => {
  it("returns empty text and isShell=false for nullish input", () => {
    expect(previewMessage(null)).toEqual({ text: "", isShell: false });
    expect(previewMessage(undefined)).toEqual({ text: "", isShell: false });
    expect(previewMessage("")).toEqual({ text: "", isShell: false });
  });

  it("flags <bash-input> as shell and prefixes with !", () => {
    expect(previewMessage("<bash-input>git pull origin main</bash-input>")).toEqual({
      text: "!git pull origin main",
      isShell: true,
    });
  });

  it("flags <bash-stdout> and <bash-stderr> as shell", () => {
    expect(previewMessage("<bash-stdout>hi</bash-stdout>")).toEqual({
      text: "hi",
      isShell: true,
    });
    expect(previewMessage("<bash-stderr>oops</bash-stderr>")).toEqual({
      text: "oops",
      isShell: true,
    });
  });

  it("does not flag plain prose as shell", () => {
    expect(previewMessage("just a regular question about the codebase")).toEqual({
      text: "just a regular question about the codebase",
      isShell: false,
    });
  });

  it("does not flag a message that merely starts with ! as shell", () => {
    // The ! prefix is only authoritative when paired with a
    // <bash-input> wrapper — a user message that begins with ! in
    // plain prose must not be styled as shell.
    const r = previewMessage("!important: read the README");
    expect(r.isShell).toBe(false);
    expect(r.text).toBe("!important: read the README");
  });

  it("flags shell when an input/stdout pair appears together", () => {
    expect(
      previewMessage("<bash-input>echo hi</bash-input>\n<bash-stdout>hi</bash-stdout>"),
    ).toEqual({ text: "!echo hi\nhi", isShell: true });
  });

  it("drops a leading attributed system-reminder envelope", () => {
    expect(
      previewMessage(
        '<system-reminder data-role="user-context">\n<user_info>\nOS Version: darwin\n</user_info>\n</system-reminder>\nrefactor the auth guard',
      ),
    ).toEqual({ text: "refactor the auth guard", isShell: false });
  });

  it("drops a leading bare system-reminder envelope", () => {
    expect(previewMessage("<system-reminder>ctx</system-reminder>actual question")).toEqual({
      text: "actual question",
      isShell: false,
    });
  });

  it("drops repeated leading envelopes in either form", () => {
    expect(
      previewMessage(
        '<system-reminder>a</system-reminder>\n<system-reminder data-role="user-context">b</system-reminder>\nthe prompt',
      ),
    ).toEqual({ text: "the prompt", isShell: false });
  });

  it("preserves an unclosed attributed envelope verbatim", () => {
    // Truncated first_message shape: no close tag survived, so
    // there is no remainder to promote and the label must not blank.
    const raw = '<system-reminder data-role="user-context"> <user_info> OS Version: darwin...';
    expect(previewMessage(raw)).toEqual({ text: raw, isShell: false });
  });

  it("preserves an envelope-only message verbatim", () => {
    const raw = '<system-reminder data-role="user-context">ctx</system-reminder>';
    expect(previewMessage(raw)).toEqual({ text: raw, isShell: false });
  });

  it("does not match a prefix-adjacent tag name", () => {
    const raw = "<system-reminderish>hello</system-reminderish>";
    expect(previewMessage(raw)).toEqual({ text: raw, isShell: false });
  });

  it("leaves other leading markup untouched", () => {
    const raw = "<user_instructions> do the thing";
    expect(previewMessage(raw)).toEqual({ text: raw, isShell: false });
  });

  it("preserves leading whitespace on ordinary prose", () => {
    expect(previewMessage("  hello")).toEqual({ text: "  hello", isShell: false });
  });

  it("still flags a shell shortcut that follows an envelope", () => {
    expect(
      previewMessage(
        '<system-reminder data-role="user-context">ctx</system-reminder>\n<bash-input>ls -la</bash-input>',
      ),
    ).toEqual({ text: "!ls -la", isShell: true });
  });

  it("preserves the original preview when stripped shell output is empty", () => {
    const raw =
      '<system-reminder data-role="user-context">ctx</system-reminder><bash-stdout></bash-stdout>';
    expect(previewMessage(raw)).toEqual({
      text: '<system-reminder data-role="user-context">ctx</system-reminder>',
      isShell: true,
    });
  });

  it("preserves the original preview when stripped shell output is whitespace", () => {
    const raw = "<system-reminder>ctx</system-reminder><bash-stderr>   </bash-stderr>";
    expect(previewMessage(raw)).toEqual({
      text: "<system-reminder>ctx</system-reminder>",
      isShell: true,
    });
  });
});

describe("skill invocation rows", () => {
  const skillRow = msg({
    role: "user",
    content: "[Skill: review]\nReferences are relative to /skills/review.\n[/Skill]",
    is_system: true,
    source_type: "system",
    source_subtype: "skill_invocation",
  });

  it("is visible, not a boundary card, and not a prompt", () => {
    expect(isSkillInvocationMessage(skillRow)).toBe(true);
    expect(isSystemMessage(skillRow)).toBe(false);
    expect(systemBoundarySubtype(skillRow)).toBeUndefined();
    expect(isPromptMessage(skillRow)).toBe(false);
  });

  it("does not match the subtype on a message that is not system-flagged", () => {
    const typed = msg({ content: "typed", source_subtype: "skill_invocation" });
    expect(isSkillInvocationMessage(typed)).toBe(false);
  });

  it("still hides an unknown system subtype", () => {
    const unknown = msg({ is_system: true, source_subtype: "mystery_subtype" });
    expect(isSystemMessage(unknown)).toBe(true);
    expect(isSkillInvocationMessage(unknown)).toBe(false);
  });
});

describe("isPromptMessage", () => {
  it("keeps typed prompts, including empty ones and shell commands", () => {
    expect(isPromptMessage(msg({ content: "fix the bug" }))).toBe(true);
    expect(isPromptMessage(msg({ content: "" }))).toBe(true);
    expect(isPromptMessage(msg({ content: "<bash-input>ls</bash-input>" }))).toBe(true);
    expect(
      isPromptMessage(msg({ content: "<bash-input>ls</bash-input><bash-stdout>a</bash-stdout>" })),
    ).toBe(true);
  });

  it.each([
    ["an assistant reply", { role: "assistant" }],
    ["a system-flagged row", { is_system: true }],
    ["a continuation card", { is_system: true, source_subtype: "continuation" }],
    ["a compaction boundary", { is_compact_boundary: true }],
    ["stored tool output", { source_subtype: "tool_result" }],
    ["injected command output", { content: "<local-command-stdout>ok</local-command-stdout>" }],
    ["a reminder-only row", { content: "<system-reminder>ctx</system-reminder>" }],
    ["shell output", { content: "<bash-stdout>hello</bash-stdout>" }],
    [
      "shell output that prints a closing tag",
      { content: "<bash-stdout>a </bash-stdout> b</bash-stdout>" },
    ],
    [
      "shell output after a reminder",
      { content: "<system-reminder>ctx</system-reminder>\n<bash-stdout>ok</bash-stdout>" },
    ],
  ] satisfies [string, Partial<Message>][])("drops %s", (_name, extra) => {
    expect(isPromptMessage(msg(extra))).toBe(false);
  });
});
