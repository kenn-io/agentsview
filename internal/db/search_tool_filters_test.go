package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSearchContentToolFilters(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedOperationFilters(t, d)
	dbtest.SeedToolFilters(t, d)
	dbtest.AssertOperationFilters(t, d)
	dbtest.AssertToolFilters(t, d)
}

func TestSearchCodeModePatch(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "code-mode", "code-mode", dbtest.WithMessageCount(3), func(s *db.Session) {
		s.UserMessageCount = 2
		s.StartedAt = new("2024-06-15T10:00:00Z")
		s.EndedAt = new("2024-06-15T11:00:00Z")
	})
	script := "await tools.exec_command({cmd: 'echo shell-only'}); await tools.apply_patch(`*** Begin Patch\n*** Update File: first.txt\n@@\n+shared-value first-only\n*** Update File: second.txt\n@@\n+shared-value second-only\n*** End Patch`)"
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "code-mode", []db.Message{{SessionID: "code-mode", Ordinal: 0, Role: "user", Content: "patch files"}, {SessionID: "code-mode", Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", Category: "Bash", InputJSON: script}}}}))
	f := db.ContentSearchFilter{Project: "code-mode", Operation: "write", Pattern: "shared-value", Limit: 1}
	page, err := d.SearchContent(t.Context(), f)
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "first.txt", page.Matches[0].FilePath)
	require.NotZero(t, page.NextCursor)
	f.Cursor = page.NextCursor
	page, err = d.SearchContent(t.Context(), f)
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "second.txt", page.Matches[0].FilePath)
	f.Cursor, f.Pattern = 0, "shell-only"
	page, err = d.SearchContent(t.Context(), f)
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
}
