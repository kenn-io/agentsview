package dbtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
)

const withdrawnProject = "withdrawn-project"

// SeedWithdrawnTurns stores a rewound prompt and reply, with their tool calls
// and results, beside a visible system notice that mentions the same text.
func SeedWithdrawnTurns(t *testing.T, d *archivedb.DB) {
	t.Helper()
	const id = "withdrawn-turns"
	SeedSession(t, d, id, withdrawnProject, func(s *db.Session) {
		s.StartedAt = new("2026-03-02T00:00:00Z")
		s.UserMessageCount = 0
		s.MessageCount = 3
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "use port 8080", DirectSkills: db.SkillInvocations{{SkillName: "undone"}}, IsSystem: true, SourceSubtype: "withdrawn"},
		{SessionID: id, Ordinal: 1, Role: "assistant", Content: "using port 8080", IsSystem: true, SourceSubtype: "withdrawn", HasToolUse: true, ToolCalls: []db.ToolCall{
			{ToolName: "Bash", Category: "Bash", ToolUseID: "a", InputJSON: `{"command":"port 8080"}`, ResultContent: "port 8080 result", ResultContentLength: 16},
			{ToolName: "Bash", Category: "Bash", ToolUseID: "b", ResultEvents: []db.ToolResultEvent{
				{ToolUseID: "b", Source: "stdout", Status: "completed", Content: "port 8080 event", ContentLength: 15},
			}},
		}},
		{SessionID: id, Ordinal: 2, Role: "user", Content: "port 8080 notice", DirectSkills: db.SkillInvocations{{SkillName: "kept"}}, IsSystem: true},
	}))
}

// AssertWithdrawnTurnsHidden checks that search and skill counts omit rewound turns.
func AssertWithdrawnTurnsHidden(t *testing.T, store archivedb.Store) {
	t.Helper()
	sources := []string{"messages", "tool_input", "tool_result"}
	for _, f := range []db.ContentSearchFilter{
		{Mode: "substring", Pattern: "8080", Sources: sources},
		{Mode: "substring", Pattern: "port 8080", Sources: sources},
		{Mode: "substring", Pattern: "8080", Sources: sources, Scope: "top"},
		{Mode: "regex", Pattern: "port 80+80", Sources: sources},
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
	skills, err := store.GetAnalyticsSkills(t.Context(), db.AnalyticsFilter{Project: withdrawnProject, From: "2026-03-01", To: "2026-03-03", Timezone: "UTC"}, "day")
	require.NoError(t, err)
	require.Len(t, skills.BySkill, 1)
	assert.Equal(t, "kept", skills.BySkill[0].SkillName)
}
