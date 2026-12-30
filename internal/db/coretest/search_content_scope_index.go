package coretest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// AssertCoveringRecencyPlan checks that the listing reads only the wide
// index and sorts nothing at the top level. Correlated subqueries, such as the
// date filters' last-message lookup, may sort their own rows.
func AssertCoveringRecencyPlan(t *testing.T, d *db.DB, where string, args []any) {
	t.Helper()
	query, err := db.ScopeSessionsSQL(t.Context(), d.Reader(), where, "")
	require.NoError(t, err)
	rows, err := d.Reader().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var top []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		if parent == 0 {
			top = append(top, detail)
		}
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(top, "\n")
	assert.Contains(t, plan, "SCAN sessions USING COVERING INDEX idx_sessions_search_recency")
	assert.NotContains(t, plan, "TEMP B-TREE")
}

// NarrowSearchRecencyIndex puts back the index form archives had before the
// wide one.
func NarrowSearchRecencyIndex(t *testing.T, d *db.DB) {
	t.Helper()
	_, err := d.Writer().ExecContext(t.Context(), `
		DROP INDEX idx_sessions_search_recency;
		CREATE INDEX idx_sessions_search_recency
		ON sessions(julianday(COALESCE(ended_at, started_at)) DESC, id ASC)`)
	require.NoError(t, err)
}

// ScopeSessionsPlan explains the query listScopeSessions runs.
func ScopeSessionsPlan(t *testing.T, d *db.DB, where, sessionID string, args []any) string {
	t.Helper()
	query, err := db.ScopeSessionsSQL(t.Context(), d.Reader(), where, sessionID)
	require.NoError(t, err)
	return strings.Join(ExplainQueryPlan(t, d, query, args...), "\n")
}

func SeedRecencyOrderSessions(t *testing.T, d *db.DB) {
	t.Helper()
	ctx := t.Context()
	day := "2024-03-01T10:00:00Z"
	later := "2024-03-02T10:00:00Z"
	empty := ""
	for _, s := range []db.Session{
		{ID: "undated", Project: "p"},
		{ID: "empty-end", Project: "p", EndedAt: &empty},
		{ID: "tie-b", Project: "p", StartedAt: &day, EndedAt: &day},
		{ID: "tie-a", Project: "p", StartedAt: &day, EndedAt: &day},
		{ID: "started-only", Project: "p", StartedAt: &later},
		{ID: "ended-later", Project: "p", StartedAt: &day, EndedAt: &later},
	} {
		s.Machine, s.Agent, s.MessageCount, s.UserMessageCount = "m", "claude", 2, 2
		require.NoError(t, d.UpsertSession(ctx, s))
	}
}
