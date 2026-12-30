package coretest

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// SeedSearchSession inserts one session with the given messages
// (role/content pairs) for content-search tests.
func SeedSearchSession(t *testing.T, d *db.DB, id, project string, msgs [][2]string) {
	t.Helper()
	// UserMessageCount > 1 so the session is not treated as one-shot and
	// excluded by the default session-list-parity filter.
	InsertSession(t, d, id, project, func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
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
