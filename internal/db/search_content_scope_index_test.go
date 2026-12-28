package db_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSearchRecencyIndexWidensInDeferredMaintenance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := db.Open(ctx, path)
	require.NoError(t, err)
	coretest.SeedRecencyOrderSessions(t, d)
	project := db.ContentSearchFilter{Pattern: "x", Project: "p", IncludeOneShot: true}
	want := db.ListScopeIDsForTest(t, d, project)
	assert.Equal(t, []string{"ended-later", "started-only", "tie-a", "tie-b", "empty-end", "undated"}, want)
	coretest.NarrowSearchRecencyIndex(t, d)
	require.NoError(t, d.Close())

	daemon, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	assert.True(t, daemon.DeferredMaintenancePending())
	where, args := db.ContentScopeWhere(project)
	assert.NotContains(t, coretest.ScopeSessionsPlan(t, daemon, where, "", args), "idx_sessions_search_recency")
	assert.Equal(t, want, db.ListScopeIDsForTest(t, daemon, project))

	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	coretest.AssertCoveringRecencyPlan(t, daemon, where, args)
	assert.Equal(t, want, db.ListScopeIDsForTest(t, daemon, project))
}

func TestOpenWidensSearchRecencyIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := db.Open(ctx, path)
	require.NoError(t, err)
	coretest.SeedRecencyOrderSessions(t, d)
	coretest.NarrowSearchRecencyIndex(t, d)
	require.NoError(t, d.Close())

	reopened, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	wide, err := db.IndexHasColumns(ctx, reopened.Reader(), "idx_sessions_search_recency", db.SearchRecencyIndexColumnsForTest)
	require.NoError(t, err)
	assert.True(t, wide)
}
