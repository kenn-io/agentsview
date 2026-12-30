package publish

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/db"
)

func TestExportHiddenHarnessEnvelope(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo", Agent: "grok"}
	message := db.Message{Role: "user", Content: "<t3_code_instructions>\nprivate instructions\n</t3_code_instructions>\n<user_request>\nvisible request\n</user_request>\n<runtime_info>\nprivate runtime\n</runtime_info>\n<pull_request_linking>\nprivate linking\n</pull_request_linking>"}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"system": true}})
	assert.Contains(t, out, "visible request")
	assert.NotContains(t, out, "private instructions")
	assert.NotContains(t, out, "private runtime")
	assert.NotContains(t, out, "private linking")
}

func TestExportSystemRoleSummaryUsesAssistantVisibility(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo"}
	message := db.Message{Role: "system", IsSystem: true, IsCompactBoundary: true, Content: "conversation summary"}
	for _, tc := range []struct {
		name    string
		hide    map[string]bool
		visible bool
	}{
		{"system hidden", map[string]bool{"system": true}, true},
		{"assistant hidden", map[string]bool{"assistant": true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: tc.hide})
			assert.Equal(t, tc.visible, strings.Contains(out, "conversation summary"))
		})
	}
}

func TestExportHiddenHarnessEnvelopeWithImage(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo", Agent: "grok"}
	message := db.Message{Role: "user", Content: "![image](asset://" + strings.Repeat("a", 64) + ".png)\n\n<t3_code_instructions>\nprivate instructions\n</t3_code_instructions>\n<user_request>\nvisible request\n</user_request>"}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"system": true}})
	assert.Contains(t, out, "[image unavailable]")
	assert.Contains(t, out, "visible request")
	assert.NotContains(t, out, "private instructions")
}

func TestExportHiddenNestedFence(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo"}
	message := db.Message{Role: "assistant", Content: "before\n\n````markdown\n```\nprivate code\n```\nmore private code\n````\n\nafter"}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"code": true}})
	assert.Contains(t, out, "before")
	assert.Contains(t, out, "after")
	assert.NotContains(t, out, "private code")
}

func TestExportHiddenFenceWithEmbeddedBackticks(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo"}
	message := db.Message{Role: "assistant", Content: "before\n\n```go\ns := \"```\"\nprivate code\n```\n\nafter"}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"code": true}})
	assert.Contains(t, out, "before")
	assert.Contains(t, out, "after")
	assert.NotContains(t, out, "private code")
}

func TestExportHiddenBashWithoutToolDetails(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo"}
	for _, prefix := range []string{"$ cat <<'EOF'\n", ""} {
		message := db.Message{
			Role: "assistant", HasToolUse: true,
			Content: "[Bash]\n" + prefix + "```go\nprivate code\n```\nprivate tail\nEOF\n\nvisible prose",
		}
		out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"tool": true}})
		assert.Contains(t, out, "visible prose")
		assert.NotContains(t, out, "private code")
		assert.NotContains(t, out, "private tail")
	}
}

func TestExportHiddenBashWithCodeFence(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo"}
	message := db.Message{
		Role: "assistant", HasToolUse: true,
		Content:   "[Bash]\n$ cat <<'EOF'\n```go\nprivate code\n```\nprivate tail\nEOF\n\nvisible prose",
		ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cat <<'EOF'\n` + "```" + `go\nprivate code\n` + "```" + `\nprivate tail\nEOF"}`}},
	}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"tool": true}})
	assert.Contains(t, out, "visible prose")
	assert.NotContains(t, out, "private code")
	assert.NotContains(t, out, "private tail")
}

func TestExportHiddenBashWithLongCodeFence(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo"}
	message := db.Message{
		Role: "assistant", HasToolUse: true,
		Content:   "[Bash]\n$ cat <<'EOF'\n````go\nprivate code\n````\nprivate tail\nEOF\n\nvisible prose",
		ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cat <<'EOF'\n` + "````" + `go\nprivate code\n` + "````" + `\nprivate tail\nEOF"}`}},
	}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"tool": true}})
	assert.Contains(t, out, "visible prose")
	assert.NotContains(t, out, "private code")
	assert.NotContains(t, out, "private tail")
}

func TestExportHiddenBashWithLongerClosingFence(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo"}
	message := db.Message{
		Role: "assistant", HasToolUse: true,
		Content:   "[Bash]\n$ cat <<'EOF'\n```go\nprivate code\n````\nprivate tail\nEOF\n\nvisible prose",
		ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cat <<'EOF'\n` + "```" + `go\nprivate code\n` + "````" + `\nprivate tail\nEOF"}`}},
	}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"tool": true}})
	assert.Contains(t, out, "visible prose")
	assert.NotContains(t, out, "private code")
	assert.NotContains(t, out, "private tail")
}

func TestExportHiddenThinkingKeepsAdjacentProseTogether(t *testing.T) {
	t.Parallel()
	message := db.Message{Role: "assistant", Content: "First\n[Thinking]\nprivate\n[/Thinking]\nSecond", HasThinking: true}
	out := generateExportMarkdown(testSession(), []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"thinking": true}})
	assert.Contains(t, out, "First\nSecond")
}

func TestExportHiddenThinkingAfterEmbeddedBackticks(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo"}
	message := db.Message{Role: "assistant", Content: "```text\nUse ``` to fence\n```\n\n[Thinking]\nprivate thinking\n\n```text\nvisible code\n```", HasToolUse: true}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{Hide: map[string]bool{"thinking": true}})
	assert.Contains(t, out, "visible code")
	assert.NotContains(t, out, "private thinking")
}

func TestExportDefaultKeepsHarnessEnvelopeVerbatim(t *testing.T) {
	session := &db.Session{ID: "session", Project: "demo", Agent: "grok"}
	content := "<t3_code_instructions>\ninstructions\n\n\n</t3_code_instructions>\n\n<user_request>\nrequest\n</user_request>\n<runtime_info>\nruntime\n</runtime_info>\n<pull_request_linking>\nlinking\n</pull_request_linking>"
	message := db.Message{Role: "user", Content: content}

	out := generateExportMarkdown(session, []db.Message{message}, MarkdownOptions{})
	assert.Contains(t, out, "<message role=\"user\" ordinal=\"0\">\n\n"+strings.ReplaceAll(content, "<", "&lt;")+"\n\n</message>")
}
