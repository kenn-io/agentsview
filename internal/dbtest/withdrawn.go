package dbtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

const withdrawnProject = "withdrawn-project"

// SeedWithdrawnTurns stores a rewound prompt and reply, with their tool calls
// and results, beside a visible system notice that mentions the same text.
func SeedWithdrawnTurns(t *testing.T, d *db.DB) {
	t.Helper()
	const id = "withdrawn-turns"
	SeedSession(t, d, id, withdrawnProject, func(s *db.Session) {
		s.UserMessageCount = 2
		s.MessageCount = 3
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "use port 8080", IsSystem: true, SourceSubtype: "withdrawn"},
		{SessionID: id, Ordinal: 1, Role: "assistant", Content: "using port 8080", IsSystem: true, SourceSubtype: "withdrawn", HasToolUse: true, ToolCalls: []db.ToolCall{
			{ToolName: "Bash", Category: "Bash", ToolUseID: "a", InputJSON: `{"command":"port 8080"}`, ResultContent: "port 8080 result", ResultContentLength: 16},
			{ToolName: "Bash", Category: "Bash", ToolUseID: "b", ResultEvents: []db.ToolResultEvent{
				{ToolUseID: "b", Source: "stdout", Status: "completed", Content: "port 8080 event", ContentLength: 15},
			}},
		}},
		{SessionID: id, Ordinal: 2, Role: "user", Content: "port 8080 notice", IsSystem: true},
	}))
}

// AssertWithdrawnTurnsHidden checks that content search returns only the
// visible system notice.
func AssertWithdrawnTurnsHidden(t *testing.T, store db.Store) {
	t.Helper()
	sources := []string{"messages", "tool_input", "tool_result"}
	for _, f := range []db.ContentSearchFilter{
		{Mode: "substring", Pattern: "8080", Sources: sources},
		{Mode: "substring", Pattern: "port 8080", Sources: sources},
		{Mode: "substring", Pattern: "8080", Sources: sources, Scope: "top"},
		{Mode: "regex", Pattern: "port 80+80", Sources: sources},
		{Mode: "fts", Pattern: "8080", Sources: []string{"messages"}},
		{Mode: "fts", Pattern: `"port 8080"`, Sources: []string{"messages"}},
	} {
		f.Project, f.Limit, f.IncludeOneShot = withdrawnProject, 20, true
		page, err := store.SearchContent(t.Context(), f)
		require.NoError(t, err, "%s %s", f.Mode, f.Pattern)
		var ordinals []int
		for _, m := range page.Matches {
			ordinals = append(ordinals, m.Ordinal)
		}
		assert.Equal(t, []int{2}, ordinals, "%s %s %s", f.Mode, f.Pattern, f.Scope)
	}
}
