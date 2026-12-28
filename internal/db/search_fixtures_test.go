package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// seedSubagentSession inserts a subagent child session (a sidebar-child
// relationship, excluded by default from session lists) with the given
// messages for scope-filter tests.
func seedSubagentSession(
	t *testing.T, d *DB, id, parent, project string, msgs [][2]string,
) {
	t.Helper()
	insertSession(t, d, id, project, func(s *Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
		s.ParentSessionID = Ptr(parent)
		s.RelationshipType = "subagent"
	})
	var out []Message
	for i, rc := range msgs {
		out = append(out, Message{
			SessionID: id, Ordinal: i, Role: rc[0],
			Content: rc[1], Timestamp: "2026-05-20T12:00:0" + itoa(i) + "Z",
		})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, out), "ReplaceSessionMessages")
}
