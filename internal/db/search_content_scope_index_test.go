package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestPromptImageSearchBatchUsesOccurrenceIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	query := promptImageSearchBranch(ContentSearchFilter{Sources: []string{"messages"}}, "session_id IN (SELECT value FROM json_each(?))", "c.text LIKE ?", false)
	plan := strings.Join(explainQueryPlan(t, d, query, "%word%", `["one","two"]`), "\n")
	assert.NotContains(t, plan, "SCAN o")
}

// TestContentScopeSessionsUseCoveringRecencyIndex guards the content search
// session listing: every unnamed scope reads the wide recency index alone, in
// its order, without touching session rows or sorting.
func TestContentScopeSessionsUseCoveringRecencyIndex(t *testing.T) {
	d := testDB(t)
	for name, f := range map[string]ContentSearchFilter{
		"default":          {Pattern: "x"},
		"agent":            {Pattern: "x", Agent: "claude"},
		"machine":          {Pattern: "x", Machine: "m"},
		"git branch":       {Pattern: "x", GitBranch: EncodeBranchFilterToken("p", "main")},
		"date":             {Pattern: "x", DateFrom: "2024-01-01", DateTo: "2024-02-01"},
		"active since":     {Pattern: "x", ActiveSince: "2024-01-01T00:00:00Z"},
		"include children": {Pattern: "x", IncludeChildren: true, IncludeAutomated: true, IncludeOneShot: true},
	} {
		t.Run(name, func(t *testing.T) {
			where, args := contentScopeWhere(f)
			assertCoveringRecencyPlan(t, d, where, args)
		})
	}
	t.Run("paged", func(t *testing.T) {
		sessions, err := newContentSessions(t.Context(), d.getReader(), ContentSearchFilter{})
		require.NoError(t, err)
		for _, undated := range []bool{false, true} {
			sessions.undated, sessions.first, sessions.lastID, sessions.lastJD = undated, false, "x", 2460000
			query, args := sessions.pageSQL()
			plan := strings.Join(explainQueryPlan(t, d, query, args...), "\n")
			assert.Contains(t, plan, "COVERING INDEX idx_sessions_search_recency")
			assert.NotContains(t, plan, "TEMP B-TREE")
		}
	})
	t.Run("hybrid", func(t *testing.T) {
		where, args := semanticContentScopeWhere(ContentSearchFilter{Pattern: "x", Mode: "hybrid", Project: "p"})
		assertCoveringRecencyPlan(t, d, where, args)
	})
	t.Run("named session", func(t *testing.T) {
		where, args := contentScopeWhere(ContentSearchFilter{Pattern: "x", SessionID: "a"})
		plan := scopeSessionsPlan(t, d, where, "a", args)
		assert.Contains(t, plan, "(id=?)")
		assert.NotContains(t, plan, "idx_sessions_search_recency")
	})
}

// assertCoveringRecencyPlan checks that the listing reads only the wide
// index and sorts nothing at the top level. Correlated subqueries, such as the
// date filters' last-message lookup, may sort their own rows.
func assertCoveringRecencyPlan(t *testing.T, d *DB, where string, args []any) {
	t.Helper()
	query, err := scopeSessionsSQL(t.Context(), d.getReader(), where, "")
	require.NoError(t, err)
	rows, err := d.getReader().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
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

// scopeSessionsPlan explains the query listScopeSessions runs.
func scopeSessionsPlan(t *testing.T, d *DB, where, sessionID string, args []any) string {
	t.Helper()
	query, err := scopeSessionsSQL(t.Context(), d.getReader(), where, sessionID)
	require.NoError(t, err)
	return strings.Join(explainQueryPlan(t, d, query, args...), "\n")
}

// narrowSearchRecencyIndex puts back the index form archives had before the
// wide one.
func narrowSearchRecencyIndex(t *testing.T, d *DB) {
	t.Helper()
	_, err := d.getWriter().ExecContext(t.Context(), `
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
	where, args := contentScopeWhere(f)
	sessions, _, err := listScopeSessions(t.Context(), snapshot.tx, where, args, f.SessionID, 0)
	require.NoError(t, err)
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.id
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
	where, args := contentScopeWhere(project)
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
	wide, err := indexHasColumns(ctx, reopened.getReader(), "idx_sessions_search_recency", searchRecencyIndexColumns)
	require.NoError(t, err)
	assert.True(t, wide)
}

func TestReadOnlyContentSearchAcceptsNarrowRecencyIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	seedRecencyOrderSessions(t, d)
	insertMessages(t, d, userMsg("tie-a", 0, "a rare needle here"), asstMsg("tie-a", 1, "reply"))
	narrowSearchRecencyIndex(t, d)
	require.NoError(t, d.Close())

	ro, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ro.Close()) })
	for _, mode := range []string{"substring", "fts"} {
		page, err := ro.SearchContent(ctx, ContentSearchFilter{Pattern: "needle", Mode: mode, IncludeOneShot: true})
		require.NoError(t, err, mode)
		require.NotEmpty(t, page.Matches, mode)
		assert.Equal(t, "tie-a", page.Matches[0].SessionID, mode)
	}
}
