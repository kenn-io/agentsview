package server_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestMarkdownExportGrepPatternBeforeBash(t *testing.T) {
	t.Parallel()
	for _, pattern := range []string{"foo[", "](", "[ab](foo)[cd]", "](foo)", "](foo)bar", "[[:alpha:]]", "foo\n[ab]", `\[`, "[[:space:]]", "[^]]+\nerror", "[ab]foo\nbar"} {
		t.Run(pattern, func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			te.seedSession(t, "grep-pattern", "demo", 1)
			grep := fmt.Sprintf(`{"pattern":%q}`, pattern)
			const bash = `{"command":"echo done"}`
			require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
				SessionID:  "grep-pattern",
				Role:       "assistant",
				HasToolUse: true,
				Content:    parser.ToolUseRendering("Grep", grep) + "\n" + parser.ToolUseRendering("Bash", bash),
				ToolCalls: []db.ToolCall{
					{ToolUseID: "tu-grep", ToolName: "Grep", Category: "Grep", InputJSON: grep, ResultContent: "afoo"},
					{ToolUseID: "tu-bash", ToolName: "Bash", Category: "Bash", InputJSON: bash, ResultContent: "done"},
				},
			}}))

			full := te.get(t, "/api/v1/sessions/grep-pattern/md")
			require.Equal(t, http.StatusOK, full.Code)
			grepBody, bashBody, found := strings.Cut(full.Body.String(), `id="tu-bash"`)
			require.True(t, found)
			assert.Contains(t, grepBody, `id="tu-grep"`)
			assert.Contains(t, grepBody, "<tool_body><![CDATA[\npattern: "+pattern+"\n]]></tool_body>")
			assert.Contains(t, grepBody, "afoo")
			assert.NotContains(t, grepBody, "echo done")
			assert.Contains(t, bashBody, "<tool_body><![CDATA[\n$ echo done\n]]></tool_body>")

			hidden := te.get(t, "/api/v1/sessions/grep-pattern/md?hide=tool")
			require.Equal(t, http.StatusOK, hidden.Code)
			assert.NotContains(t, hidden.Body.String(), "[Grep:")
			assert.NotContains(t, hidden.Body.String(), "echo done")
		})
	}
}

func TestMarkdownExportInlineToolProse(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "inline-tool-prose", "demo", 2)
	const prose = "Look at [Task] delegation below:\n[Task]\n[Task] delegation below:"
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{
		{SessionID: "inline-tool-prose", Ordinal: 0, Role: "user", Content: "Check the task delegation."},
		{
			SessionID:  "inline-tool-prose",
			Ordinal:    1,
			Role:       "assistant",
			HasToolUse: true,
			Content:    prose + "\n[Read: /tmp/demo/file.txt]\n[Task: Sub check]",
			ToolCalls: []db.ToolCall{
				{
					ToolUseID:     "tu-read-1",
					ToolName:      "Read",
					Category:      "Read",
					InputJSON:     `{"file_path":"/tmp/demo/file.txt"}`,
					ResultContent: "file contents",
				},
				{
					ToolUseID:     "tu-task-1",
					ToolName:      "Task",
					Category:      "Task",
					InputJSON:     `{"prompt":"Check sub-issue","description":"Sub check"}`,
					ResultContent: "subagent done",
				},
			},
		},
	}))

	full := te.get(t, "/api/v1/sessions/inline-tool-prose/md")
	require.Equal(t, http.StatusOK, full.Code, "body: %s", full.Body.String())
	body := full.Body.String()
	assert.Equal(t, 2, strings.Count(body, "<tool_call "))
	assert.Contains(t, body, prose)
	readSection, taskSection, found := strings.Cut(body, `id="tu-task-1"`)
	require.True(t, found)
	assert.Contains(t, readSection, `id="tu-read-1"`)
	_, afterRead, found := strings.Cut(readSection, `id="tu-read-1"`)
	require.True(t, found)
	assert.NotContains(t, afterRead, "delegation below:")
	assert.Contains(t, afterRead, "file contents")
	assert.Contains(t, taskSection, "Check sub-issue")
	assert.Contains(t, taskSection, "subagent done")

	hidden := te.get(t, "/api/v1/sessions/inline-tool-prose/md?hide=tool")
	require.Equal(t, http.StatusOK, hidden.Code, "body: %s", hidden.Body.String())
	hiddenBody := hidden.Body.String()
	assert.Contains(t, hiddenBody, prose)
	assert.NotContains(t, hiddenBody, "<tool_call ")
	assert.NotContains(t, hiddenBody, "file contents")
	assert.NotContains(t, hiddenBody, "subagent done")
}

func TestMarkdownExportLinksProse(t *testing.T) {
	t.Parallel()
	const links = "[Read more](https://example.com/docs)\n[Task list](TODO.md)\nSee [Read more](https://example.com/more) too.\n[Read more](docs.md) [note]\n[Read: docs](doc.md)\n[Read: docs][ref]\n[Read: docs](doc.md) [note]"
	const input = `{"file_path":"file.go"}`
	for _, inline := range []bool{true, false} {
		t.Run(fmt.Sprintf("inline=%t", inline), func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			te.seedSession(t, "links-prose", "demo", 1)
			content := links
			if inline {
				content += "\n" + parser.ToolUseRendering("Read", input)
			}
			require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
				SessionID: "links-prose", Role: "assistant", HasToolUse: true, Content: content,
				ToolCalls: []db.ToolCall{{ToolUseID: "tu-read-1", ToolName: "Read", Category: "Read", InputJSON: input, ResultContent: "package main"}},
			}}))
			full := te.get(t, "/api/v1/sessions/links-prose/md")
			require.Equal(t, http.StatusOK, full.Code)
			body := full.Body.String()
			assert.Equal(t, 1, strings.Count(body, "<tool_call "))
			assert.Contains(t, body, `id="tu-read-1"`)
			assert.Contains(t, body, "package main")
			assert.Contains(t, body, links)
			hidden := te.get(t, "/api/v1/sessions/links-prose/md?hide=tool")
			require.Equal(t, http.StatusOK, hidden.Code)
			assert.Contains(t, hidden.Body.String(), links)
			assert.NotContains(t, hidden.Body.String(), "<tool_call ")
			assert.NotContains(t, hidden.Body.String(), "package main")
		})
	}
}

func TestMarkdownExportInlineThinkingProse(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "inline-thinking-prose", "demo", 2)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{
		{
			SessionID:   "inline-thinking-prose",
			Ordinal:     0,
			Role:        "assistant",
			HasThinking: true,
			Content:     "The marker is [Thinking] in logs.\n[Thinking] is a literal marker.\nAlso [Thinking]note[/Thinking] stays prose.",
		},
		{
			SessionID:   "inline-thinking-prose",
			Ordinal:     1,
			Role:        "assistant",
			HasThinking: true,
			Content:     "[Thinking]\nprivate marked thought\n[/Thinking]\n\n[Thinking]\nprivate legacy thought\n\nVisible answer.",
		},
	}))

	full := te.get(t, "/api/v1/sessions/inline-thinking-prose/md")
	require.Equal(t, http.StatusOK, full.Code, "body: %s", full.Body.String())
	body := full.Body.String()
	assert.Contains(t, body, "The marker is [Thinking] in logs.")
	assert.Contains(t, body, "[Thinking] is a literal marker.")
	assert.Contains(t, body, "Also [Thinking]note[/Thinking] stays prose.")
	assert.Equal(t, 1, strings.Count(body, "<thinking>"))
	assert.Contains(t, body, "private marked thought")
	assert.Contains(t, body, "private legacy thought")
	assert.Contains(t, body, "Visible answer.")

	hidden := te.get(t, "/api/v1/sessions/inline-thinking-prose/md?hide=thinking")
	require.Equal(t, http.StatusOK, hidden.Code, "body: %s", hidden.Body.String())
	hiddenBody := hidden.Body.String()
	assert.Contains(t, hiddenBody, "The marker is [Thinking] in logs.")
	assert.Contains(t, hiddenBody, "[Thinking] is a literal marker.")
	assert.Contains(t, hiddenBody, "Also [Thinking]note[/Thinking] stays prose.")
	assert.NotContains(t, hiddenBody, "<thinking>")
	assert.NotContains(t, hiddenBody, "private marked thought")
	assert.NotContains(t, hiddenBody, "private legacy thought")
	assert.Contains(t, hiddenBody, "Visible answer.")
}

func TestMarkdownExportCommandWithToolLabel(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "write-doc", "demo", 1)
	const command = "cat >docs.md <<'EOF'\n[Read: setup.md]\n\nFirst paragraph.\n\nSecond paragraph.\nEOF"
	bash := fmt.Sprintf(`{"command":%q}`, command)
	const read = `{"file_path":"docs.md"}`
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "write-doc", Role: "assistant", HasToolUse: true,
		Content: "Writing docs.\n" + parser.ToolUseRendering("Bash", bash) + "\n" + parser.ToolUseRendering("Read", read),
		ToolCalls: []db.ToolCall{
			{ToolUseID: "write", ToolName: "Bash", Category: "Bash", InputJSON: bash, ResultContent: "saved"},
			{ToolUseID: "read", ToolName: "Read", Category: "Read", InputJSON: read, ResultContent: "file contents"},
		},
	}}))
	full := te.get(t, "/api/v1/sessions/write-doc/md")
	require.Equal(t, http.StatusOK, full.Code)
	assert.Equal(t, 2, strings.Count(full.Body.String(), "<tool_call "))
	before, after, found := strings.Cut(full.Body.String(), `id="read"`)
	require.True(t, found)
	assert.Contains(t, before, `id="write"`)
	assert.Contains(t, before, "$ "+command)
	assert.Contains(t, before, "saved")
	assert.Contains(t, after, "docs.md")
	assert.Contains(t, after, "file contents")
	hidden := te.get(t, "/api/v1/sessions/write-doc/md?hide=tool")
	require.Equal(t, http.StatusOK, hidden.Code)
	assert.Contains(t, hidden.Body.String(), "Writing docs.")
	for _, part := range []string{"<tool_call ", "cat >", "setup.md", "paragraph.", "EOF", "file contents", "saved"} {
		assert.NotContains(t, hidden.Body.String(), part)
	}
}

func TestMarkdownExportSavedToolCalls(t *testing.T) {
	t.Parallel()
	patch := func(id string) []db.ToolCall {
		var calls []db.ToolCall
		for _, path := range []string{"a.go", "b.go"} {
			calls = append(calls, db.ToolCall{
				ToolName: "apply_patch", Category: "Edit", ToolUseID: id, FilePath: path,
				InputJSON:     `{"patchText":"*** Begin Patch\n*** Update File: a.go\n*** Update File: b.go\n*** End Patch"}`,
				ResultContent: id + " " + path,
			})
		}
		return calls
	}
	const task = `{"prompt":"Audit the repo:\n- [ ] first\n- [ ] second"}`
	const link = "[Read: docs](doc.md)"
	const quoted = "Example: `call\n[Read: main.go]\nend`"
	const delegation = "[Task] delegation is next."
	const stdin = `{"session_id":3,"chars":"ls arr[0]"}`
	for _, tt := range []struct {
		name, agent, content, prose string
		calls                       []db.ToolCall
		body                        string
	}{
		{
			"bracketed path", "claude", "[Read: app/[id]/page.ts]\n\nDone.", "Done.",
			[]db.ToolCall{{ToolName: "Read", Category: "Read", FilePath: "app/[id]/page.ts"}},
			"app/[id]/page.ts",
		},
		{
			"path without saved input", "claude", "[Read: main.go]\nDone.", "Done.",
			[]db.ToolCall{{ToolName: "Read", Category: "Read", FilePath: "main.go"}},
			"main.go",
		},
		{
			"command without saved input", "claude", "[Bash]\nDone.", "Done.",
			[]db.ToolCall{{ToolName: "Bash", Category: "Bash"}},
			"",
		},
		{
			"rendered command without saved input", "claude", "Prose.\n" + parser.ToolUseRendering("Bash", `{"command":"echo hello"}`), "Prose.",
			[]db.ToolCall{{ToolName: "Bash", Category: "Bash"}},
			"$ echo hello",
		},
		{
			"inline code", "kiro", quoted, quoted,
			[]db.ToolCall{{ToolName: "Read", Category: "Read", InputJSON: `{"file_path":"main.go"}`}},
			"",
		},
		{
			"line starting with task", "kiro", delegation, delegation,
			[]db.ToolCall{{ToolName: "Read", Category: "Read", InputJSON: `{"file_path":"main.go"}`}},
			"",
		},
		{
			"stdin ending in bracket", "codex", "[Bash: stdin -> 3]\nls arr[0]\nDone.", "Done.",
			[]db.ToolCall{{ToolName: "write_stdin", Category: "Bash", InputJSON: stdin}},
			"ls arr[0]",
		},
		{
			"VS Code answer", "vscode-copilot", "[Read: read_file]\nReading a.go\n\nThe answer.", "The answer.",
			[]db.ToolCall{{ToolName: "read_file", Category: "Read", InputJSON: `{"message":"Reading a.go"}`}},
			"Reading a.go",
		},
		{"one patch", "opencode", link + "\n[Patch]", link, patch("one"), ""},
		{"two patches", "opencode", link + "\n[Patch]\n[Patch]", link, append(patch("one"), patch("two")...), ""},
		{
			"quoted call", "kiro", "[Thinking]\n[Read: /a]\n[/Thinking]\nDone.", "Done.",
			[]db.ToolCall{{ToolName: "fs_read", Category: "Read", InputJSON: `{"path":"/a"}`}},
			"",
		},
		{
			"task prompt", "claude", "Delegating.\n" + parser.ToolUseRendering("Task", task), "Delegating.",
			[]db.ToolCall{{ToolName: "Task", Category: "Task", InputJSON: task}},
			"Audit the repo:\n- [ ] first\n- [ ] second",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			te.seedSession(t, "saved-tools", "demo", 1, func(s *db.Session) { s.Agent = tt.agent })
			require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
				SessionID: "saved-tools", Role: "assistant", HasToolUse: true, Content: tt.content, ToolCalls: tt.calls,
				HasThinking: strings.HasPrefix(tt.content, "[Thinking]"),
			}}))
			const url = "/api/v1/sessions/saved-tools/md"
			full := te.get(t, url)
			require.Equal(t, http.StatusOK, full.Code)
			body := full.Body.String()
			assert.Contains(t, body, tt.prose)
			assert.Equal(t, len(tt.calls), strings.Count(body, "<tool_call "))
			if tt.body != "" {
				assert.Contains(t, body, "<tool_body><![CDATA[\n"+tt.body+"\n]]></tool_body>")
			}
			if len(tt.calls) > 1 {
				assert.NotContains(t, body, "[Patch]")
				for _, call := range tt.calls {
					var found bool
					_, body, found = strings.Cut(body, call.ResultContent)
					require.True(t, found, "missing or out of order: %s", call.ResultContent)
				}
			}
			hidden := te.get(t, url+"?hide=tool")
			require.Equal(t, http.StatusOK, hidden.Code)
			assert.Contains(t, hidden.Body.String(), tt.prose)
			assert.NotContains(t, hidden.Body.String(), "<tool_call ")
			if tt.body != "" {
				assert.NotContains(t, hidden.Body.String(), tt.body)
			}
			if strings.HasPrefix(tt.content, "[Thinking]") {
				assert.Contains(t, hidden.Body.String(), "[Read: /a]")
				withoutThought := te.get(t, url+"?hide=thinking")
				require.Equal(t, http.StatusOK, withoutThought.Code)
				assert.NotContains(t, withoutThought.Body.String(), "[Read: /a]")
			}
		})
	}
}
