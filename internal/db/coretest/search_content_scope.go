package coretest

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// SeedSubagentSession inserts a subagent child session (a sidebar-child
// relationship, excluded by default from session lists) with the given
// messages for scope-filter tests.
func SeedSubagentSession(
	t *testing.T, d *db.DB, id, parent, project string, msgs [][2]string,
) {
	t.Helper()
	InsertSession(t, d, id, project, func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
		s.ParentSessionID = Ptr(parent)
		s.RelationshipType = "subagent"
	})
	var out []db.Message
	for i, rc := range msgs {
		out = append(out, db.Message{
			SessionID: id, Ordinal: i, Role: rc[0],
			Content: rc[1], Timestamp: "2026-05-20T12:00:0" + strconv.Itoa(i) + "Z",
		})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, out), "ReplaceSessionMessages")
}
