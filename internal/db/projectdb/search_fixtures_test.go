package projectdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// seedSubagentSession inserts a subagent child session (a sidebar-child
// relationship, excluded by default from session lists) with the given
// messages for scope-filter tests.
func seedSubagentSession(
	t *testing.T, d *Project, id, parent, project string, msgs [][2]string,
) {
	t.Helper()
	coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
		s.ParentSessionID = coretest.Ptr(parent)
		s.RelationshipType = "subagent"
	})
	var out []db.Message
	for i, rc := range msgs {
		out = append(out, db.Message{
			SessionID: id, Ordinal: i, Role: rc[0],
			Content: rc[1], Timestamp: "2026-05-20T12:00:0" + coretest.Itoa(i) + "Z",
		})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, out), "ReplaceSessionMessages")
}
