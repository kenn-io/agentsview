package analyticsdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"go.kenn.io/agentsview/internal/db/searchdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestCanceledContext(t *testing.T) {
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "s1", "p", func(s *db.Session) {
		s.MessageCount = 1
	})
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s1", 0, "searchable content"))

	ctx := coretest.CanceledCtx()

	tests := []struct {
		name string
		fn   func() error
		skip bool
	}{
		{"Search", func() error {
			_, err := searchdb.New(d.DB).Search(ctx, db.SearchFilter{
				Query: "searchable", Limit: 10,
			})
			return err
		}, !d.HasFTS(ctx)},
		{"ListSessions", func() error {
			_, err := listingdb.New(d.DB).ListSessions(ctx, db.SessionFilter{Limit: 10})
			return err
		}, false},
		{"GetMessages", func() error {
			_, err := d.GetMessages(ctx, "s1", 0, 10, true)
			return err
		}, false},
		{"GetStats", func() error {
			_, err := d.GetStats(ctx, false, false)
			return err
		}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skip {
				t.Skip("no FTS support")
			}
			coretest.RequireCanceledErr(t, tt.fn())
		})
	}
}

func TestStats(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Empty DB returns nil EarliestSession
	stats, err := d.GetStats(t.Context(), false, false)
	coretest.RequireNoError(t, err, "GetStats empty")
	assert.Nil(t, stats.EarliestSession, "earliest_session")

	early := "2024-01-15T09:00:00Z"
	late := "2024-06-01T14:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "p1", func(s *db.Session) {
		s.StartedAt = &late
	})
	coretest.InsertSession(t, d.DB, "s2", "p2", func(s *db.Session) {
		s.Machine = "remote"
		s.Agent = "codex"
		s.StartedAt = &early
	})
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsg("s1", 0, "hi"),
		coretest.UserMsg("s2", 0, "bye"),
	)

	stats, err = d.GetStats(t.Context(), false, false)
	coretest.RequireNoError(t, err, "GetStats")
	assert.Equal(t, 2, stats.SessionCount, "session_count")
	assert.Equal(t, 2, stats.MessageCount, "message_count")
	assert.Equal(t, 2, stats.ProjectCount, "project_count")
	assert.Equal(t, 2, stats.MachineCount, "machine_count")
	require.NotNil(t, stats.EarliestSession,
		"earliest_session is nil, want non-nil")
	assert.Equal(t, early, *stats.EarliestSession,
		"earliest_session")
}

func TestStatsEarliestFallsBackToCreatedAt(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Session with NULL started_at — earliest should fall
	// back to created_at instead of being nil.
	coretest.InsertSession(t, d.DB, "s-null-start", "proj")
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s-null-start", 0, "hi"))

	stats, err := d.GetStats(t.Context(), false, false)
	coretest.RequireNoError(t, err, "GetStats null started_at")
	require.NotNil(t, stats.EarliestSession,
		"earliest_session nil when started_at is NULL; "+
			"should fall back to created_at")

	// Session with empty-string started_at — NULLIF should
	// treat it the same as NULL.
	coretest.InsertSession(t, d.DB, "s-empty-start", "proj", func(s *db.Session) {
		s.StartedAt = new("")
	})
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s-empty-start", 0, "hey"))

	stats, err = d.GetStats(t.Context(), false, false)
	coretest.RequireNoError(t, err, "GetStats empty started_at")
	require.NotNil(t, stats.EarliestSession,
		"earliest_session nil when started_at is ''; "+
			"should fall back to created_at")
	require.NotEmpty(t, *stats.EarliestSession,
		"earliest_session is empty string; "+
			"NULLIF should have converted '' to NULL")

	// Add a session with an explicit started_at that is
	// older than the auto-generated created_at.
	old := "2020-01-01T00:00:00Z"
	coretest.InsertSession(t, d.DB, "s-old", "proj", func(s *db.Session) {
		s.StartedAt = &old
	})
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s-old", 0, "hello"))

	stats, err = d.GetStats(t.Context(), false, false)
	coretest.RequireNoError(t, err, "GetStats with old session")
	require.NotNil(t, stats.EarliestSession, "earliest_session nil")
	assert.Equal(t, old, *stats.EarliestSession, "earliest_session")
}

func TestDeleteSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	for _, id := range []string{"s1", "s2", "s3"} {
		coretest.InsertSession(t, d.DB, id, "p")
		coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, "msg for "+id))
	}

	stats, _ := d.GetStats(t.Context(), false, false)
	require.Equal(t, 3, stats.SessionCount, "initial sessions")
	require.Equal(t, 3, stats.MessageCount, "initial messages")

	deleted, err := d.DeleteSessions(t.Context(), []string{"s1", "s3"})
	coretest.RequireNoError(t, err, "DeleteSessions")
	assert.Equal(t, 2, deleted, "deleted")

	coretest.RequireSessionGone(t, d.DB, "s1")
	coretest.RequireSessionExists(t, d.DB, "s2")
	coretest.RequireSessionGone(t, d.DB, "s3")

	msgs, _ := d.GetAllMessages(t.Context(), "s1")
	assert.Empty(t, msgs, "s1 messages")
	msgs, _ = d.GetAllMessages(t.Context(), "s2")
	assert.Len(t, msgs, 1, "s2 messages")

	stats, _ = d.GetStats(t.Context(), false, false)
	assert.Equal(t, 1, stats.SessionCount, "session_count")
	assert.Equal(t, 1, stats.MessageCount, "message_count")

	// Deleted sessions must be excluded.
	assert.True(t, d.IsSessionExcluded(t.Context(), "s1"),
		"s1 should be excluded after DeleteSessions")
	assert.True(t, d.IsSessionExcluded(t.Context(), "s3"),
		"s3 should be excluded after DeleteSessions")
	assert.False(t, d.IsSessionExcluded(t.Context(), "s2"),
		"s2 should not be excluded (not deleted)")

	deleted, err = d.DeleteSessions(t.Context(), nil)
	coretest.RequireNoError(t, err, "DeleteSessions empty")
	assert.Equal(t, 0, deleted, "deleted empty")
}
