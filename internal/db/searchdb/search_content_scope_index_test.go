package searchdb

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestPromptImageSearchBatchUsesOccurrenceIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	query := promptImageSearchBranch(db.ContentSearchFilter{Sources: []string{"messages"}}, "session_id IN (SELECT value FROM json_each(?))", "c.text LIKE ?", false)
	plan := strings.Join(coretest.ExplainQueryPlan(t, d.DB, query, "%word%", `["one","two"]`), "\n")
	assert.NotContains(t, plan, "SCAN o")
}

// TestContentScopeSessionsUseCoveringRecencyIndex guards the content search
// session listing: every unnamed scope reads the wide recency index alone, in
// its order, without touching session rows or sorting.
func TestContentScopeSessionsUseCoveringRecencyIndex(t *testing.T) {
	d := testDB(t)
	for name, f := range map[string]db.ContentSearchFilter{
		"default":          {Pattern: "x"},
		"agent":            {Pattern: "x", Agent: "claude"},
		"machine":          {Pattern: "x", Machine: "m"},
		"git branch":       {Pattern: "x", GitBranch: db.EncodeBranchFilterToken("p", "main")},
		"date":             {Pattern: "x", DateFrom: "2024-01-01", DateTo: "2024-02-01"},
		"active since":     {Pattern: "x", ActiveSince: "2024-01-01T00:00:00Z"},
		"include children": {Pattern: "x", IncludeChildren: true, IncludeAutomated: true, IncludeOneShot: true},
	} {
		t.Run(name, func(t *testing.T) {
			where, args := db.ContentScopeWhere(f)
			coretest.AssertCoveringRecencyPlan(t, d.DB, where, args)
		})
	}
	t.Run("paged", func(t *testing.T) {
		sessions, err := db.NewContentSessions(t.Context(), d.Reader(), db.ContentSearchFilter{})
		require.NoError(t, err)
		for _, undated := range []bool{false, true} {
			sessions.Undated, sessions.First, sessions.LastID, sessions.LastJD = undated, false, "x", 2460000
			query, args := sessions.PageSQL()
			plan := strings.Join(coretest.ExplainQueryPlan(t, d.DB, query, args...), "\n")
			assert.Contains(t, plan, "COVERING INDEX idx_sessions_search_recency")
			assert.NotContains(t, plan, "TEMP B-TREE")
		}
	})
	t.Run("hybrid", func(t *testing.T) {
		where, args := semanticContentScopeWhere(db.ContentSearchFilter{Pattern: "x", Mode: "hybrid", Project: "p"})
		coretest.AssertCoveringRecencyPlan(t, d.DB, where, args)
	})
	t.Run("named session", func(t *testing.T) {
		where, args := db.ContentScopeWhere(db.ContentSearchFilter{Pattern: "x", SessionID: "a"})
		plan := coretest.ScopeSessionsPlan(t, d.DB, where, "a", args)
		assert.Contains(t, plan, "(id=?)")
		assert.NotContains(t, plan, "idx_sessions_search_recency")
	})
}

func TestReadOnlyContentSearchAcceptsNarrowRecencyIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := db.Open(ctx, path)
	require.NoError(t, err)
	coretest.SeedRecencyOrderSessions(t, d)
	coretest.InsertMessages(t, d, coretest.UserMsg("tie-a", 0, "a rare needle here"), coretest.AsstMsg("tie-a", 1, "reply"))
	coretest.NarrowSearchRecencyIndex(t, d)
	require.NoError(t, d.Close())

	roCore, err := db.OpenReadOnly(ctx, path)
	require.NoError(t, err)
	ro := New(roCore)
	t.Cleanup(func() { require.NoError(t, ro.Close()) })
	for _, mode := range []string{"substring", "fts"} {
		page, err := ro.SearchContent(ctx, db.ContentSearchFilter{Pattern: "needle", Mode: mode, IncludeOneShot: true})
		require.NoError(t, err, mode)
		require.NotEmpty(t, page.Matches, mode)
		assert.Equal(t, "tie-a", page.Matches[0].SessionID, mode)
	}
}
