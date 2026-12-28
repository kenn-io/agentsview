// @vitest-environment jsdom
import { describe, expect, it } from "vite-plus/test";
import { foldDeliveries } from "./deliveries.js";
import { msg } from "./test-messages.js";

const PR = "(https://example.com/pull/1)";

// The first eleven are harnessDeliveries in harness_message_test.go; the rest
// are headers only the web page knows.
const DELIVERIES: [subtype: string, content: string][] = [
  ["hook_reply", '<hook_prompt hook_run_id="stop:abc">Keep working</hook_prompt>'],
  [
    "peer_message",
    '[T3 Code: the agent in T3 thread "abc" sent this message, not the user.]\nhello',
  ],
  [
    "peer_message",
    '[T3 Code: the agent in T3 thread "abc" on linked environment "work" sent this message, not the user.]\nhello',
  ],
  [
    "scheduled_prompt",
    '[T3 Code: scheduled task "daily" sent this prompt, not the user typing in this chat.]\nhello',
  ],
  [
    "peer_message",
    "[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]\nhello",
  ],
  ["task_report", "Delegated task node:delegated-task:abc in child thread xyz [completed]: done"],
  ["task_report", "Delegated tasks node:delegated-task:abc need input"],
  [
    "pull_request_update",
    `Update on pull request #1 ${PR}, which T3 Code is watching for you:\nupdated`,
  ],
  [
    "pull_request_update",
    `Pull request #1 ${PR} was merged into main, so T3 Code stopped watching it.`,
  ],
  [
    "pull_request_update",
    `Pull request #2 ${PR} was closed without merging, so T3 Code stopped watching it. If it is reopened, call watch_pull_request to watch it again.`,
  ],
  [
    "pull_request_update",
    `T3 Code stopped watching pull request #3 ${PR} because it failed to read it from the host 5 times in a row.`,
  ],
  ["task_report", 'Delegated task finished. Read the result with task_status {"taskId":"abc"}'],
  ["task_report", 'Delegated tasks finished. Call task_status once per taskId in ["a","b"]'],
  ["task_report", 'Delegated task "Check the export" [completed] in child thread abc:\ndone'],
  ["task_report", "Delegated task [completed] in child thread abc (…1a2b):\ndone"],
  ["task_report", "Delegated task [failed] (…1a2b). Use task_status with taskId abc"],
  ["task_report", "Subagent completed: /root/review\n\nResult:\ndone"],
  ["task_report", "Subagent interrupted: /root/review"],
  ["task_report", "Background command completed (exit 0): make test\n\nOutput tail:\nok"],
  ["task_report", "Background command completed: make test"],
];

const antigravity = (body: string) =>
  `<t3_code_instructions>\nBe brief.\n</t3_code_instructions>\n\n<user_request>\n${body}\n</user_request>`;

const opener = msg({ ordinal: 0, content: "Fix the export" });
const subtypes = (contents: string[]) =>
  foldDeliveries([opener, ...contents.map((content, i) => msg({ ordinal: i + 1, content }))])
    .slice(1)
    .map((row) => (row.is_system ? row.source_subtype : undefined));

describe("foldDeliveries", () => {
  it("folds each bare delivery", () => {
    expect(subtypes(DELIVERIES.map(([, content]) => content))).toEqual(
      DELIVERIES.map(([subtype]) => subtype),
    );
  });

  it("folds a delivery wrapped in T3 Code's instructions", () => {
    expect(subtypes([antigravity("Subagent completed: /root/review")])).toEqual(["task_report"]);
  });

  it("leaves typed text, quotes, handoffs, and pictures alone", () => {
    const kept = [
      '<hook_prompt hook_run_id="start:abc">x</hook_prompt>',
      "[T3 Code: not the user.",
      '[Other: scheduled task "daily" sent this prompt, not the user typing in this chat.]',
      "Update on pull request #1 (bad), which T3 Code is watching for you:",
      "Delegated tasks are great",
      "Delegated task finished. Read the result below and explain why the build failed.",
      "What does this mean?\nSubagent completed: /root/review",
      "Context handoff (manual_context):\nSubagent completed: /root/review",
      `${DELIVERIES[1]![1]}\n\nUser message:\nfix it`,
      `${DELIVERIES[5]![1]}\n![image](asset://${"a".repeat(64)}.png)`,
    ];
    expect(subtypes(kept).filter(Boolean)).toEqual([]);
  });

  it("leaves assistant rows alone", () => {
    const row = msg({ ordinal: 1, role: "assistant", content: DELIVERIES[5]![1] });
    expect(foldDeliveries([opener, row])[1]).toBe(row);
  });

  it("keeps the opening message, even behind hook rows, but not a repeat of it", () => {
    const content = DELIVERIES[3]![1];
    const hook = msg({
      ordinal: 0,
      content: "notes",
      is_system: true,
      source_subtype: "hook_success",
    });
    const first = msg({ ordinal: 1, content });
    const repeat = msg({ ordinal: 2, content });
    const rows = foldDeliveries([hook, first, repeat]);
    expect(rows[1]).toBe(first);
    expect(rows[2]!.source_subtype).toBe("scheduled_prompt");
  });

  it("exempts nothing when the rows start after the session does", () => {
    const row = msg({ ordinal: 40, content: DELIVERIES[5]![1] });
    expect(foldDeliveries([row])[0]!.source_subtype).toBe("task_report");
  });

  it("returns the same copy each time and leaves the source row unchanged", () => {
    const row = msg({ ordinal: 1, content: DELIVERIES[5]![1] });
    const copy = foldDeliveries([opener, row])[1]!;
    expect(copy).not.toBe(row);
    expect(copy.content).toBe(row.content);
    expect(foldDeliveries([opener, row])[1]).toBe(copy);
    expect(row.is_system).toBe(false);
    expect(row.source_subtype).toBeUndefined();
  });
});
