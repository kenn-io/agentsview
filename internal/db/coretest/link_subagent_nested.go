package coretest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func QueryPlanDetails(t *testing.T, d *db.DB, topLevelOnly bool, sql string, args ...any) string {
	t.Helper()
	rows, err := d.Reader().Query(t.Context(), "EXPLAIN QUERY PLAN "+sql, args...)
	RequireNoError(t, err, "EXPLAIN QUERY PLAN")
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		if !topLevelOnly || parent == 0 {
			details = append(details, detail)
		}
	}
	require.NoError(t, rows.Err())
	return strings.Join(details, "\n")
}

// QueryPlanOf returns the EXPLAIN QUERY PLAN detail lines for sql.
func QueryPlanOf(t *testing.T, d *db.DB, sql string, args ...any) string {
	t.Helper()
	return QueryPlanDetails(t, d, false, sql, args...)
}

// ForceSelfParent writes parent_session_id = id directly, bypassing the
// ingest sanitizer, to reproduce a row linked by a build that still treated
// self-referential spawn edges as evidence. parser_parent_session_id is left
// as ingest wrote it, matching the linker, which never touches it.
func ForceSelfParent(t *testing.T, d *db.DB, id string) {
	t.Helper()
	_, err := d.Writer().Exec(t.Context(), `
		UPDATE sessions
		SET parent_session_id = id, relationship_type = 'subagent',
		    local_modified_at = '2026-01-01T00:00:00.000Z'
		WHERE id = ?`, id)
	require.NoError(t, err, "forceSelfParent %s", id)
}

// ParentOfSession returns the stored parent of id, failing the test when it
// is unset.
func ParentOfSession(t *testing.T, d *db.DB, id string) string {
	t.Helper()
	s, err := d.GetSession(t.Context(), id)
	RequireNoError(t, err, "GetSession "+id)
	require.NotNil(t, s, "GetSession %s", id)
	require.NotNil(t, s.ParentSessionID, "%s parent must be set", id)
	return *s.ParentSessionID
}

// SpawnEdgeTo builds the assistant message whose tool call records
// `from` spawning `child` — the authoritative edge LinkSubagentSessions
// resolves against.
func SpawnEdgeTo(from, child, note string) db.Message {
	return db.Message{
		SessionID: from, Ordinal: 0, Role: "assistant",
		Content: note, HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolName: "Agent", Category: "Task",
			SubagentSessionID: child,
		}},
	}
}
