// ABOUTME: Table-driven unit tests for summarizeToolCall and summarizeToolInputPreview.
import { describe, it, expect } from "vite-plus/test";
import type { DbToolCall as ToolCall } from "../api/generated/index.js";
import {
  summarizeToolCall,
  summarizeToolCallPath,
  summarizeToolInputPreview,
} from "./tool-summary.js";

function call(partial: Partial<ToolCall>): ToolCall {
  return { call_index: 0, category: "", tool_name: "Tool", ...partial };
}

describe("summarizeToolCall", () => {
  it("shows Python without a shell prompt", () => {
    const input_json = JSON.stringify({ command: "print(12)\nprint(34)" });
    expect(
      summarizeToolCall(call({ tool_name: "code_interpreter", category: "Bash", input_json })),
    ).toBe("print(12)");
  });

  it("returns null for malformed input_json", () => {
    expect(
      summarizeToolCall(call({ tool_name: "Read", category: "Read", input_json: "{not json" })),
    ).toBeNull();
  });

  it("returns null when input_json is absent", () => {
    expect(summarizeToolCall(call({ tool_name: "Read", category: "Read" }))).toBeNull();
  });

  it("returns null when no structured fields are present", () => {
    expect(
      summarizeToolCall(
        call({
          category: "",
          tool_name: "mystery",
          input_json: JSON.stringify({ foo: 1 }),
        }),
      ),
    ).toBeNull();
  });

  it.each([
    ["web_search", { type: "search", query: "fts5 syntax" }, "fts5 syntax"],
    ["web_search", { type: "search", queries: ["fts5 syntax", "fts5 rank"] }, "fts5 syntax"],
    [
      "web_search",
      { type: "open_page", url: "https://sqlite.org/fts5.html" },
      "https://sqlite.org/fts5.html",
    ],
    ["tool_search", { query: "lookup manual", limit: 8 }, "lookup manual"],
  ])("shows what %s searched for", (tool_name, input, want) => {
    expect(
      summarizeToolCall(call({ tool_name, category: "Tool", input_json: JSON.stringify(input) })),
    ).toBe(want);
  });

  describe("Bash", () => {
    it("shows the command", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Bash",
            category: "Bash",
            input_json: JSON.stringify({ command: "git status" }),
          }),
        ),
      ).toBe("$ git status");
    });

    it("reads the codex cmd key", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "exec_command",
            category: "Bash",
            input_json: JSON.stringify({ cmd: "ls -la" }),
          }),
        ),
      ).toBe("$ ls -la");
    });

    it("uses only the first line of a multiline command", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Bash",
            category: "Bash",
            input_json: JSON.stringify({ command: "cat <<EOF\nhello\nEOF" }),
          }),
        ),
      ).toBe("$ cat <<EOF");
    });

    it("never adds a suffix for Bash", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Bash",
            category: "Bash",
            input_json: JSON.stringify({ command: "ls" }),
            result_content: "a\nb\nc",
          }),
        ),
      ).toBe("$ ls");
    });
  });

  describe("Read", () => {
    it.each([{ pattern: "*.go" }, { path: "src", pattern: "*.go" }])(
      "shows the Pi find pattern for %j",
      (input) => {
        const find = call({
          tool_name: "find",
          category: "Read",
          input_json: JSON.stringify(input),
        });
        expect(summarizeToolCall(find)).toBe("*.go");
      },
    );

    it("appends a line count from result_content", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Read",
            category: "Read",
            input_json: JSON.stringify({ file_path: "README.md" }),
            result_content: "line one\nline two",
          }),
        ),
      ).toBe("README.md (2 lines)");
    });

    it("counts a blank line inside the file", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Read",
            category: "Read",
            input_json: JSON.stringify({ file_path: "a.txt" }),
            result_content: "one\n\nthree",
          }),
        ),
      ).toBe("a.txt (3 lines)");
    });

    it("ignores a single trailing newline", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Read",
            category: "Read",
            input_json: JSON.stringify({ file_path: "a.txt" }),
            result_content: "one\ntwo\n",
          }),
        ),
      ).toBe("a.txt (2 lines)");
    });

    it("omits the suffix when result_content is missing", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Read",
            category: "Read",
            input_json: JSON.stringify({ file_path: "README.md" }),
          }),
        ),
      ).toBe("README.md");
    });

    it("returns null when no file path is present", () => {
      expect(
        summarizeToolCall(
          call({ tool_name: "Read", category: "Read", input_json: JSON.stringify({}) }),
        ),
      ).toBeNull();
    });

    it("counts a file that reads as a single blank line", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Read",
            category: "Read",
            input_json: JSON.stringify({ file_path: "a.txt" }),
            result_content: "\n",
          }),
        ),
      ).toBe("a.txt (1 lines)");
    });
  });

  describe("Edit", () => {
    it("shows +added -removed line counts", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Edit",
            category: "Edit",
            input_json: JSON.stringify({
              file_path: "main.go",
              old_string: "a\nb",
              new_string: "a\nb\nc\nd",
            }),
          }),
        ),
      ).toBe("main.go (+4 -2)");
    });

    it("counts a single-line replacement as +1 -1", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Edit",
            category: "Edit",
            input_json: JSON.stringify({
              file_path: "main.go",
              old_string: "old",
              new_string: "new",
            }),
          }),
        ),
      ).toBe("main.go (+1 -1)");
    });

    it("counts a blank line in an Edit", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Edit",
            category: "Edit",
            input_json: JSON.stringify({ file_path: "main.go", old_string: "\n", new_string: "" }),
          }),
        ),
      ).toBe("main.go (+0 -1)");
    });

    it("treats an empty old_string (insertion) as -0", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Edit",
            category: "Edit",
            input_json: JSON.stringify({
              file_path: "main.go",
              old_string: "",
              new_string: "added",
            }),
          }),
        ),
      ).toBe("main.go (+1 -0)");
    });

    it("omits counts for a patch-only Edit input", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "ApplyPatch",
            category: "Edit",
            input_json: JSON.stringify({ path: "src/app.ts", patch: "@@ -1 +1 @@" }),
          }),
        ),
      ).toBe("src/app.ts");
    });

    it("returns null when no file field is present", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "apply_patch",
            category: "Edit",
            input_json: JSON.stringify({ patch_file: "/p.diff" }),
          }),
        ),
      ).toBeNull();
    });

    it("omits the count for a no-op (both strings empty)", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Edit",
            category: "Edit",
            input_json: JSON.stringify({
              file_path: "main.go",
              old_string: "",
              new_string: "",
            }),
          }),
        ),
      ).toBe("main.go");
    });
  });

  describe("Write", () => {
    it("shows the +N content line count", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Write",
            category: "Write",
            input_json: JSON.stringify({ file_path: "out.txt", content: "a\nb\nc" }),
          }),
        ),
      ).toBe("out.txt (+3)");
    });

    it("ignores a single trailing newline in content", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Write",
            category: "Write",
            input_json: JSON.stringify({ file_path: "out.txt", content: "a\nb\n" }),
          }),
        ),
      ).toBe("out.txt (+2)");
    });

    it("counts content that is a single blank line", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Write",
            category: "Write",
            input_json: JSON.stringify({ file_path: "out.txt", content: "\n" }),
          }),
        ),
      ).toBe("out.txt (+1)");
    });

    it("omits the suffix when content is absent", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Write",
            category: "Write",
            input_json: JSON.stringify({ file_path: "out.txt" }),
          }),
        ),
      ).toBe("out.txt");
    });

    it("omits the suffix when content is an empty string", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Write",
            category: "Write",
            input_json: JSON.stringify({ file_path: "out.txt", content: "" }),
          }),
        ),
      ).toBe("out.txt");
    });
  });

  describe("Grep", () => {
    it("counts matches from newline-separated output", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO" }),
            result_content: "a.go:1:TODO\nb.go:2:TODO\nc.go:9:TODO",
          }),
        ),
      ).toBe("TODO (3 matches)");
    });

    it("omits the count when output_mode is count", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO", output_mode: "count" }),
            result_content: "a.go:4\nb.go:2",
          }),
        ),
      ).toBe("TODO");
    });

    it("omits the count for blank/noisy output", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO" }),
            result_content: "\n\n",
          }),
        ),
      ).toBe("TODO");
    });

    it("omits the count when result_content is missing", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO" }),
          }),
        ),
      ).toBe("TODO");
    });

    it.each([
      ["Found 1 file\nsrc/a.go", "TODO (1 files)"],
      ["Found 2 files\nsrc/a.go\nsrc/b.go", "TODO (2 files)"],
      ["Found 2 files limit: 2, offset: 0\nsrc/a.go\nsrc/b.go", "TODO (2 files)"],
    ])("reads the file total from files_with_matches output %j", (result_content, expected) => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO" }),
            result_content,
          }),
        ),
      ).toBe(expected);
    });

    it("reads the match total from OpenCode output", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO" }),
            result_content:
              "Found 2 matches\n/repo/a.go:\n  Line 1: TODO\n\n/repo/b.go:\n  Line 7: TODO",
          }),
        ),
      ).toBe("TODO (2 matches)");
    });

    it("leaves the pagination note out of the count", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO", output_mode: "content", head_limit: 2 }),
            result_content:
              "a.go:1:TODO\nb.go:2:TODO\n\n[Showing results with pagination = limit: 2, offset: 0]",
          }),
        ),
      ).toBe("TODO (2 matches)");
    });

    it.each([
      "No files found",
      "No matches found",
      "No matches found\n\n[Showing results with pagination = limit: 15, offset: 0]",
    ])("omits the count for the empty reply %j", (result_content) => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO" }),
            result_content,
          }),
        ),
      ).toBe("TODO");
    });
  });

  describe("Glob", () => {
    it("counts files from newline-separated output", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Glob",
            category: "Glob",
            input_json: JSON.stringify({ pattern: "**/*.ts" }),
            result_content: "a.ts\nb.ts",
          }),
        ),
      ).toBe("**/*.ts (2 files)");
    });

    it("omits the count for blank output", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Glob",
            category: "Glob",
            input_json: JSON.stringify({ pattern: "**/*.ts" }),
            result_content: "   ",
          }),
        ),
      ).toBe("**/*.ts");
    });

    it("omits the count when no files are found", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Glob",
            category: "Glob",
            input_json: JSON.stringify({ pattern: "**/*.ts" }),
            result_content: "No files found",
          }),
        ),
      ).toBe("**/*.ts");
    });
  });

  describe("special tools", () => {
    it("summarizes the in-progress todo", () => {
      expect(
        summarizeToolCall(
          call({
            category: "",
            tool_name: "TodoWrite",
            input_json: JSON.stringify({
              todos: [
                { content: "done", status: "completed" },
                { content: "now", status: "in_progress" },
              ],
            }),
          }),
        ),
      ).toBe("→ now");
    });

    it("falls back to the last todo when none are in progress", () => {
      expect(
        summarizeToolCall(
          call({
            category: "",
            tool_name: "TodoWrite",
            input_json: JSON.stringify({
              todos: [
                { content: "one", status: "completed" },
                { content: "two", status: "completed" },
              ],
            }),
          }),
        ),
      ).toBe("→ two");
    });

    it("summarizes a TaskUpdate", () => {
      expect(
        summarizeToolCall(
          call({
            category: "",
            tool_name: "TaskUpdate",
            input_json: JSON.stringify({
              taskId: 29,
              status: "in_progress",
              subject: "Rebuild",
            }),
          }),
        ),
      ).toBe("#29 · in_progress · Rebuild");
    });

    it("summarizes a Skill by name", () => {
      expect(
        summarizeToolCall(
          call({
            category: "",
            tool_name: "Skill",
            input_json: JSON.stringify({ skill: "review-branch" }),
          }),
        ),
      ).toBe("review-branch");
    });

    it("summarizes a Task by description", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "Task",
            category: "Task",
            input_json: JSON.stringify({
              subagent_type: "Explore",
              description: "Explore the repo",
            }),
          }),
        ),
      ).toBe("Explore the repo");
    });
  });

  describe("generic structured fallback", () => {
    it("shows a known file path for an unrecognized category", () => {
      expect(
        summarizeToolCall(
          call({
            tool_name: "custom",
            category: "Other",
            input_json: JSON.stringify({ file_path: "/etc/hosts" }),
          }),
        ),
      ).toBe("/etc/hosts");
    });

    it("uses a trailing display form for long absolute paths", () => {
      const path =
        "/workspace/packages/agentsview/frontend/src/lib/components/content/ToolBlock.svelte";
      expect(
        summarizeToolCall(
          call({
            tool_name: "custom",
            category: "Other",
            input_json: JSON.stringify({ file_path: path }),
          }),
        ),
      ).toBe("content/ToolBlock.svelte");
    });

    it("does not title a Grep summary from its path argument", () => {
      expect(
        summarizeToolCallPath(
          call({
            tool_name: "Grep",
            category: "Grep",
            input_json: JSON.stringify({ pattern: "TODO", path: "/workspace/packages/agentsview" }),
          }),
        ),
      ).toBeNull();
    });

    it("does not title special summaries from path-like extra fields", () => {
      for (const tool_name of ["Task", "Skill", "TodoWrite"]) {
        expect(
          summarizeToolCallPath(
            call({
              tool_name,
              category: tool_name === "Task" ? "Task" : undefined,
              input_json: JSON.stringify({
                path: "/workspace/packages/agentsview/frontend/src/lib/components/content/ToolBlock.svelte",
                description: "Inspect the task",
                skill: "review-branch",
                todos: [{ content: "Inspect the task", status: "in_progress" }],
              }),
            }),
          ),
        ).toBeNull();
      }
    });

    it("caps long relative path summaries", () => {
      const path = "src/" + "nested/".repeat(30) + "file.ts";
      expect(
        summarizeToolCall(
          call({
            tool_name: "Read",
            category: "Read",
            input_json: JSON.stringify({ file_path: path }),
          }),
        ),
      ).toBe(path.slice(0, 100) + "…");
    });

    it("preserves short and root-marked absolute paths", () => {
      for (const path of [
        "/" + "a".repeat(90),
        "C:\\" + "a".repeat(85),
        "\\\\server\\share\\" + "a".repeat(75),
      ]) {
        expect(
          summarizeToolCall(
            call({
              tool_name: "Read",
              category: "Read",
              input_json: JSON.stringify({ file_path: path }),
            }),
          ),
        ).toBe(path);
      }
    });
  });
});

describe("summarizeToolInputPreview", () => {
  it("prefers the command over other arguments", () => {
    expect(
      summarizeToolInputPreview(JSON.stringify({ description: "list", command: "ls -la\npwd" })),
    ).toBe("ls -la");
  });

  it("reads the search pattern from JSON cut mid-string", () => {
    expect(summarizeToolInputPreview('{"pattern": "load\\"Config", "path": "/very/long')).toBe(
      'load"Config',
    );
  });

  it("keeps the raw text of a value cut mid-escape", () => {
    expect(summarizeToolInputPreview(String.raw`{"query": "a\u00`)).toBe(String.raw`a\u00`);
  });

  it("falls back to the collapsed preview", () => {
    expect(summarizeToolInputPreview('{"other":\n  1')).toBe('{"other": 1');
  });
});
