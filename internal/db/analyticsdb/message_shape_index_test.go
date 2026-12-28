package analyticsdb

import (
	"fmt"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMessageSessionRoleIndexWidensOnPopulatedArchive(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "shape", "project", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 6
	})
	for i := range 6 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: "shape", Ordinal: i, Role: role,
			Content: fmt.Sprintf("msg %d", i), HasToolUse: role == "assistant",
		})
	}
	_, err := d.Writer().Exec(t.Context(), `
		DROP INDEX idx_messages_session_role;
		CREATE INDEX idx_messages_session_role ON messages(session_id, role);
		ANALYZE`)
	require.NoError(t, err)
	before, err := d.GetAnalyticsSessionShape(t.Context(), baseFilter())
	require.NoError(t, err)

	output := coretest.CaptureLog(t)
	path := d.Path()
	require.NoError(t, d.Close())
	dReopened41, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	d = New(usagedb.New(dReopened41))
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	assert.Contains(t, output.String(), "rebuilding stale SQLite index idx_messages_session_role")
	coretest.RequireIndexColumns(t, d.DB, "idx_messages_session_role", db.MessageSessionRoleIndexColumns)
	var stat string
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		`SELECT stat FROM sqlite_stat1 WHERE idx = 'idx_messages_session_role'`).Scan(&stat))
	assert.NotEmpty(t, stat)
	assert.Contains(t, coretest.QueryPlanOf(t, d.DB, autonomyChunkSQL("(?)"), "shape"),
		"USING COVERING INDEX idx_messages_session_role")

	after, err := d.GetAnalyticsSessionShape(t.Context(), baseFilter())
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Equal(t, 1, after.Count)
}
