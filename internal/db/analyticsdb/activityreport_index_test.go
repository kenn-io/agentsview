package analyticsdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func TestActivityReportTerminalLookupIndex(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		name := "fresh"
		if upgrade {
			name = "existing archive"
		}
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			for _, status := range []string{"completed", "errored", "started"} {
				coretest.InsertSession(t, d.DB, status, "project", func(s *db.Session) {
					s.StartedAt = coretest.Ptr("2026-06-15T23:59:00Z")
					s.EndedAt = coretest.Ptr("2026-06-15T23:59:30Z")
				})
				coretest.TimingInsertToolResultEvent(t, d.DB, status, 0, 0,
					"call", status, "2026-06-16T00:01:00Z", 0)
			}
			if upgrade {
				_, err := d.Writer().Exec(t.Context(), "DROP INDEX IF EXISTS idx_tool_result_events_terminal")
				require.NoError(t, err)
				path := d.Path()
				require.NoError(t, d.Close())
				dReopened34, err := db.OpenIsolated(t.Context(), path)
				require.NoError(t, err)
				d = New(usagedb.New(dReopened34))
				t.Cleanup(func() { require.NoError(t, d.Close()) })
			}

			// The report's terminal-event lookup must seek by date as well as
			// session, without loading unrelated transcript result payloads.
			rows, err := d.Reader().QueryContext(t.Context(), `EXPLAIN QUERY PLAN
				SELECT 1 FROM tool_result_events tre
				WHERE tre.session_id = ? AND tre.source = 'tool_execution'
					AND tre.status IN ('completed', 'errored')
					AND tre.timestamp IS NOT NULL AND tre.timestamp != ''
					AND agentsview_timestamp_unix_micro(tre.timestamp) IS NOT NULL
					AND tre.timestamp >= ?`, "completed", "2026-06-16T00:00:00Z")
			require.NoError(t, err)
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			defer rows.Close()
			assert.Contains(t, strings.Join(details, "\n"), "(session_id=? AND timestamp>?)")

			_, ids, err := d.activityReportSessions(t.Context(), db.AnalyticsFilter{},
				"2026-06-16T00:00:00Z", "2026-06-17T00:00:00Z")
			require.NoError(t, err)
			assert.Equal(t, []string{"completed", "errored"}, ids)
		})
	}
}

func TestReportingSessionCandidates(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	for _, id := range []string{"old", "spanning", "late", "offset", "ongoing", "later", "later-null", "later-empty"} {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt, s.EndedAt = new("2026-06-15T23:59:00Z"), new("2026-06-15T23:59:30Z")
			switch id {
			case "spanning":
				s.EndedAt = new("2026-06-17T01:00:00Z")
			case "ongoing":
				s.EndedAt = nil
			case "later-null":
				s.StartedAt, s.EndedAt = new("2026-06-17T00:00:00Z"), nil
			case "later-empty":
				s.StartedAt, s.EndedAt = new("2026-06-17T00:00:00Z"), new("")
			case "later":
				s.StartedAt, s.EndedAt = new("2026-06-17T00:00:00Z"), new("2026-06-17T00:01:00Z")
			}
		})
	}
	coretest.TimingInsertToolResultEvent(t, d.DB, "later", 0, 0, "call", "completed", "2026-06-17T00:01:00Z", 0)
	coretest.TimingInsertToolResultEvent(t, d.DB, "late", 0, 0, "call", "completed", "2026-06-16T00:01:00Z", 0)
	coretest.TimingInsertToolResultEvent(t, d.DB, "offset", 0, 0, "call", "completed", "2026-06-16T00:01:00-04:00", 0)
	coretest.SeedMessage(t, d.DB, "ongoing", 1, "user", "2026-06-16T00:02:00Z", "")

	const start, end = "2026-06-16T00:00:00", "2026-06-17T00:00:00"
	_, want, err := d.activityReportSessions(t.Context(), db.AnalyticsFilter{}, start, end)
	require.NoError(t, err)
	require.Equal(t, []string{"late", "offset", "ongoing", "spanning"}, want)

	ids, err := d.ReportingSessionCandidates(t.Context(), d.Reader(), start, end)
	require.NoError(t, err)
	assert.Equal(t, want, db.SortedKeys(ids))
	_, got, err := d.ActivityReportSessionsFrom(t.Context(), d.Reader(), db.AnalyticsFilter{}, start, end, db.SortedKeys(ids))
	require.NoError(t, err)
	assert.Equal(t, want, got)
	_, got, err = d.ActivityReportSessionsFrom(t.Context(), d.Reader(), db.AnalyticsFilter{}, start, end, []string{"late", "old"})
	require.NoError(t, err)
	assert.Equal(t, []string{"late"}, got)

	for _, branch := range reportingSessionCandidates(start, end) {
		plan := coretest.QueryPlanOf(t, d.DB, branch.query, branch.args...)
		assert.Contains(t, plan, "COVERING INDEX")
		assert.NotContains(t, plan, "SCAN sessions")
	}
}
