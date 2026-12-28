package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

// assertCoveringRecencyPlan checks that the listing reads only the wide
// index and sorts nothing at the top level. Correlated subqueries, such as the
// date filters' last-message lookup, may sort their own rows.
func assertCoveringRecencyPlan(t *testing.T, d *DB, where string, args []any) {
	t.Helper()
	query, err := ScopeSessionsSQL(t.Context(), d.Reader(), where, "")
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

// scopeSessionsPlan explains the query ListScopeSessions runs.
func scopeSessionsPlan(t *testing.T, d *DB, where, sessionID string, args []any) string {
	t.Helper()
	query, err := ScopeSessionsSQL(t.Context(), d.Reader(), where, sessionID)
	require.NoError(t, err)
	return strings.Join(explainQueryPlan(t, d, query, args...), "\n")
}

// narrowSearchRecencyIndex puts back the index form archives had before the
// wide one.
func narrowSearchRecencyIndex(t *testing.T, d *DB) {
	t.Helper()
	_, err := d.Writer().ExecContext(t.Context(), `
		DROP INDEX idx_sessions_search_recency;
		CREATE INDEX idx_sessions_search_recency
		ON sessions(julianday(COALESCE(ended_at, started_at)) DESC, id ASC)`)
	require.NoError(t, err)
}

func seedRecencyOrderSessions(t *testing.T, d *DB) {
	t.Helper()
	ctx := t.Context()
	day := "2024-03-01T10:00:00Z"
	later := "2024-03-02T10:00:00Z"
	empty := ""
	for _, s := range []Session{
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

func listScopeIDs(t *testing.T, d *DB, f ContentSearchFilter) []string {
	t.Helper()
	snapshot, err := d.BeginMessageSnapshot(t.Context())
	require.NoError(t, err)
	defer func() { _ = snapshot.Close() }()
	where, args := ContentScopeWhere(f)
	sessions, _, err := ListScopeSessions(t.Context(), snapshot.Tx, where, args, f.SessionID, 0)
	require.NoError(t, err)
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return ids
}

func TestSearchRecencyIndexWidensInDeferredMaintenance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	seedRecencyOrderSessions(t, d)
	project := ContentSearchFilter{Pattern: "x", Project: "p", IncludeOneShot: true}
	want := listScopeIDs(t, d, project)
	assert.Equal(t, []string{"ended-later", "started-only", "tie-a", "tie-b", "empty-end", "undated"}, want)
	narrowSearchRecencyIndex(t, d)
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	assert.True(t, daemon.DeferredMaintenancePending())
	where, args := ContentScopeWhere(project)
	assert.NotContains(t, scopeSessionsPlan(t, daemon, where, "", args), "idx_sessions_search_recency")
	assert.Equal(t, want, listScopeIDs(t, daemon, project))

	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	assertCoveringRecencyPlan(t, daemon, where, args)
	assert.Equal(t, want, listScopeIDs(t, daemon, project))
}

func TestOpenWidensSearchRecencyIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	seedRecencyOrderSessions(t, d)
	narrowSearchRecencyIndex(t, d)
	require.NoError(t, d.Close())

	reopened, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	wide, err := IndexHasColumns(ctx, reopened.Reader(), "idx_sessions_search_recency", searchRecencyIndexColumns)
	require.NoError(t, err)
	assert.True(t, wide)
}
