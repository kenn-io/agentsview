package exportdb

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
)

// A usage row belongs to the window by its own timestamp, or by its session's
// start when it has none. Each session below isolates one of those cases.
func TestReportingUsageSessionsFromMatchesUsageTimestamps(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	const inRange, outOfRange = "2026-06-10T12:00:00Z", "2026-06-12T12:00:00Z"
	usage := `{"input_tokens":1,"output_tokens":1}`
	sessions := []struct{ id, startedAt string }{
		{"msg-in", outOfRange},
		{"msg-out", inRange},
		{"msg-null", inRange},
		{"msg-empty", inRange},
		{"msg-null-out", outOfRange},
		{"msg-synthetic", inRange},
		{"msg-no-usage", inRange},
		{"msg-deleted", inRange},
		{"event-in", outOfRange},
		{"event-null", inRange},
		{"event-empty", inRange},
		{"event-no-model", inRange},
	}
	for _, s := range sessions {
		_, err := d.Writer().Exec(t.Context(),
			`INSERT INTO sessions(id, project, started_at, message_count) VALUES (?, 'p', ?, 1)`,
			s.id, s.startedAt)
		require.NoError(t, err)
	}
	for _, m := range []struct {
		sessionID string
		timestamp any
		model     string
		usage     string
	}{
		{"msg-in", inRange, "model-a", usage},
		{"msg-out", outOfRange, "model-a", usage},
		{"msg-null", nil, "model-a", usage},
		{"msg-empty", "", "model-a", usage},
		{"msg-null-out", nil, "model-a", usage},
		{"msg-synthetic", inRange, "<synthetic>", usage},
		{"msg-no-usage", inRange, "model-a", ""},
		{"msg-deleted", inRange, "model-a", usage},
	} {
		_, err := d.Writer().Exec(t.Context(),
			`INSERT INTO messages(session_id, ordinal, role, content, timestamp, model, token_usage)
			 VALUES (?, 0, 'assistant', 'x', ?, ?, ?)`,
			m.sessionID, m.timestamp, m.model, m.usage)
		require.NoError(t, err)
	}
	for _, e := range []struct {
		sessionID  string
		occurredAt any
		model      string
	}{
		{"event-in", inRange, "model-a"},
		{"event-null", nil, "model-a"},
		{"event-empty", "", "model-a"},
		{"event-no-model", inRange, ""},
	} {
		_, err := d.Writer().Exec(t.Context(),
			`INSERT INTO usage_events(session_id, source, model, occurred_at, input_tokens)
			 VALUES (?, 'test', ?, ?, 1)`,
			e.sessionID, e.model, e.occurredAt)
		require.NoError(t, err)
	}
	_, err := d.Writer().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = ? WHERE id = 'msg-deleted'`, inRange)
	require.NoError(t, err)

	// Timestamp scans defer deletion checks to the group read. An empty
	// event timestamp, unlike NULL, does not fall back to session start.
	candidates := map[string]bool{}
	require.NoError(t, d.addReportingUsageSessions(t.Context(), d.Reader(), candidates, "2026-06-10T00:00:00Z", "2026-06-10T23:59:59Z"))
	assert.Equal(t, []string{"event-in", "event-null", "msg-deleted", "msg-empty", "msg-in", "msg-null"}, db.SortedKeys(candidates))
	metas, ids := reportingUsageFixture(t, d)
	assert.Equal(t, []string{"event-in", "event-null", "msg-empty", "msg-in", "msg-null"}, ids)
	require.Len(t, metas, len(ids))
	assert.Equal(t, "msg-in", metas[3].SessionID)
	assert.Equal(t, outOfRange, metas[3].StartedAt)
}

// A fresh archive skips the migrations that build the usage time indexes, so
// it must build them itself: bounded reports name them, and a read-only open
// requires them.
func TestFreshArchiveSupportsBoundedUsageReads(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fresh.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	dCore, err := db.OpenFreshIsolatedContext(t.Context(), path)
	d := New(analyticsdb.New(usagedb.New(dCore)))
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "event-in", Project: "p", Machine: "local", Agent: "hermes"}))
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "event-in", []db.UsageEvent{{
		SessionID: "event-in", Source: "test", Model: "model-a", InputTokens: 1,
		OccurredAt: "2026-06-10T12:00:00Z",
	}}))

	_, ids := reportingUsageFixture(t, d)
	assert.Equal(t, []string{"event-in"}, ids)
	require.NoError(t, d.Close())

	readOnly, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, readOnly.Close())
}

func reportingUsageFixture(t *testing.T, d *Export) ([]activity.SessionMeta, []string) {
	t.Helper()
	const lower, upper = "2026-06-10T00:00:00Z", "2026-06-10T23:59:59Z"
	candidates := map[string]bool{}
	require.NoError(t, d.addReportingUsageSessions(t.Context(), d.Reader(), candidates, lower, upper))
	start := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	tx, err := d.BeginReadTx(t.Context())
	require.NoError(t, err)
	defer tx.Rollback()
	source, err := d.loadReportingSessionGroup(t.Context(), tx, db.SortedKeys(candidates), reportingWindow{start: start, end: start.Add(24 * time.Hour), rangeStartUTC: lower, rangeEndUTC: upper, lowerBound: lower, upperBound: upper, schemaVersion: 3}, export.IdentityScope{})
	require.NoError(t, err)
	var ids []string
	for _, session := range source.usageSessions {
		ids = append(ids, session.SessionID)
	}
	return source.usageSessions, ids
}

func TestReportingMessageTimeIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	query, args := usagedb.ReportingUsageCandidateSQL("2026-06-10T00:00:00Z", "2026-06-11T00:00:00Z")
	plan := coretest.QueryPlanOf(t, d.DB, query, args...)
	assert.Contains(t, plan, "COVERING INDEX idx_messages_usage_timestamp")
}
