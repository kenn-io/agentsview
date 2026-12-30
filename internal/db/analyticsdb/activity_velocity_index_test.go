package analyticsdb

import (
	"slices"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMessageVelocityIndexWidensOnPopulatedArchive(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "pairs", "project", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new("2026-06-16T10:00:00Z")
		s.EndedAt = new("2026-06-16T10:05:00Z")
		s.MessageCount = 6
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "pairs", Ordinal: 0, Role: "user", Content: "a", Timestamp: "2026-06-16T10:00:00Z"},
		db.Message{SessionID: "pairs", Ordinal: 1, Role: "assistant", Content: "b", Timestamp: "2026-06-16T10:01:00Z", Model: "model-a"},
		db.Message{SessionID: "pairs", Ordinal: 2, Role: "user", Content: "c", Timestamp: "2026-06-16T10:02:00Z", SourceSubtype: "tool_result"},
		db.Message{SessionID: "pairs", Ordinal: 3, Role: "user", Content: "d", Timestamp: "2026-06-16T10:03:00Z", IsSystem: true},
		db.Message{SessionID: "pairs", Ordinal: 4, Role: "assistant", Content: "e", Timestamp: "2026-06-16T10:04:00Z", Model: "model-b"},
		db.Message{SessionID: "pairs", Ordinal: 5, Role: "user", Content: "f", Timestamp: "2026-06-16T10:05:00Z"},
	)
	_, err := d.Writer().Exec(t.Context(), `
		DROP INDEX idx_messages_velocity;
		CREATE INDEX idx_messages_velocity
			ON messages(session_id, ordinal, role, timestamp, content_length, model, is_system, source_subtype);
		ANALYZE`)
	require.NoError(t, err)
	q := coretest.DayQuery(t, "2026-06-16", "UTC")
	f := db.AnalyticsFilter{Timezone: "UTC"}
	before, err := d.GetActivityReport(t.Context(), f, q)
	require.NoError(t, err)

	output := coretest.CaptureLog(t)
	path := d.Path()
	require.NoError(t, d.Close())
	dReopened42, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	d = New(usagedb.New(dReopened42))
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	assert.Contains(t, output.String(), "rebuilding stale SQLite index idx_messages_velocity")
	coretest.RequireIndexColumns(t, d.DB, "idx_messages_velocity",
		append(slices.Clone(db.MessageVelocityIndexColumns), coretest.IndexExpression))
	assert.Contains(t, coretest.QueryPlanOf(t, d.DB, activityReportMessagesSQL, `["pairs"]`),
		"USING COVERING INDEX idx_messages_velocity")

	after, err := d.GetActivityReport(t.Context(), f, q)
	require.NoError(t, err)
	before.ReportID, after.ReportID = "", ""
	assert.Equal(t, before, after)
	var users, assistants int
	for _, bucket := range after.Buckets {
		users += bucket.UserMessages
		assistants += bucket.AssistantMessages
	}
	assert.Equal(t, 2, users)
	assert.Equal(t, 2, assistants)
	assert.Equal(t, 2, after.Totals.DistinctModels)
}
