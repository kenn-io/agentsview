package projectdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func mappingChangeRow(
	t *testing.T, store *Project, machine, prefix string,
) (revision int64, deleted int, found bool) {
	t.Helper()
	err := store.Reader().QueryRowContext(t.Context(),
		`SELECT revision, deleted FROM worktree_project_mapping_changes
		 WHERE machine = ? AND path_prefix = ?`, machine, prefix,
	).Scan(&revision, &deleted)
	if err != nil {
		return 0, 0, false
	}
	return revision, deleted, true
}

func TestWorktreeMappingPublicationRevisionLifecycle(t *testing.T) {
	t.Parallel()
	store := testDB(t)
	ctx := t.Context()

	rev0, err := store.WorktreeMappingPublicationRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), rev0)

	created, err := store.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "workstation", PathPrefix: "/work/repos/sample",
		Layout: db.WorktreeMappingLayoutExplicit, Project: "sample",
	})
	require.NoError(t, err)

	rev1, err := store.WorktreeMappingPublicationRevision(ctx)
	require.NoError(t, err)
	assert.Greater(t, rev1, rev0)
	jrev, jdel, ok := mappingChangeRow(t, store, "workstation", "/work/repos/sample")
	require.True(t, ok)
	assert.Equal(t, rev1, jrev)
	assert.Equal(t, 0, jdel)

	_, err = store.UpdateWorktreeProjectMapping(ctx, "workstation", created.ID,
		db.WorktreeProjectMapping{
			PathPrefix: "/work/repos/sample",
			Layout:     db.WorktreeMappingLayoutExplicit,
			Project:    "sample",
			Enabled:    false,
		})
	require.NoError(t, err)
	rev2, err := store.WorktreeMappingPublicationRevision(ctx)
	require.NoError(t, err)
	assert.Greater(t, rev2, rev1)

	require.NoError(t, store.DeleteWorktreeProjectMapping(ctx, "workstation", created.ID))
	rev3, err := store.WorktreeMappingPublicationRevision(ctx)
	require.NoError(t, err)
	assert.Greater(t, rev3, rev2)
	jrev, jdel, ok = mappingChangeRow(t, store, "workstation", "/work/repos/sample")
	require.True(t, ok)
	assert.Equal(t, rev3, jrev)
	assert.Equal(t, 1, jdel)
}

func TestWorktreeMappingChangeJournalPrefixRename(t *testing.T) {
	t.Parallel()
	store := testDB(t)
	ctx := t.Context()

	created, err := store.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "workstation", PathPrefix: "/work/old",
		Layout: db.WorktreeMappingLayoutExplicit, Project: "sample",
	})
	require.NoError(t, err)

	_, err = store.UpdateWorktreeProjectMapping(ctx, "workstation", created.ID,
		db.WorktreeProjectMapping{
			PathPrefix: "/work/new",
			Layout:     db.WorktreeMappingLayoutExplicit,
			Project:    "sample",
		})
	require.NoError(t, err)

	_, oldDel, ok := mappingChangeRow(t, store, "workstation", "/work/old")
	require.True(t, ok, "old key must be journaled")
	assert.Equal(t, 1, oldDel, "old key must be a tombstone")
	_, newDel, ok := mappingChangeRow(t, store, "workstation", "/work/new")
	require.True(t, ok, "new key must be journaled")
	assert.Equal(t, 0, newDel)
}

func TestWorktreeMappingChangeJournalSelfCompacts(t *testing.T) {
	t.Parallel()
	store := testDB(t)
	ctx := t.Context()

	created, err := store.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "workstation", PathPrefix: "/work/repos/sample",
		Layout: db.WorktreeMappingLayoutExplicit, Project: "sample",
	})
	require.NoError(t, err)
	require.NoError(t, store.DeleteWorktreeProjectMapping(ctx, "workstation", created.ID))
	_, err = store.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "workstation", PathPrefix: "/work/repos/sample",
		Layout: db.WorktreeMappingLayoutExplicit, Project: "sample",
	})
	require.NoError(t, err)

	_, del, ok := mappingChangeRow(t, store, "workstation", "/work/repos/sample")
	require.True(t, ok)
	assert.Equal(t, 0, del,
		"recreate after delete must leave a current row, not a tombstone")

	var count int
	require.NoError(t, store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM worktree_project_mapping_changes
		 WHERE machine = ? AND path_prefix = ?`,
		"workstation", "/work/repos/sample").Scan(&count))
	assert.Equal(t, 1, count, "journal keeps one latest row per key")
}

func TestLoadWorktreeMappingPublicationDelta(t *testing.T) {
	t.Parallel()
	store := testDB(t)
	ctx := t.Context()

	first, err := store.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "workstation", PathPrefix: "/work/a",
		Layout: db.WorktreeMappingLayoutExplicit, Project: "alpha",
	})
	require.NoError(t, err)
	revAfterFirst, err := store.WorktreeMappingPublicationRevision(ctx)
	require.NoError(t, err)

	_, err = store.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "workstation", PathPrefix: "/work/b",
		Layout: db.WorktreeMappingLayoutExplicit, Project: "beta",
	})
	require.NoError(t, err)
	require.NoError(t, store.DeleteWorktreeProjectMapping(ctx, "workstation", first.ID))
	through, err := store.WorktreeMappingPublicationRevision(ctx)
	require.NoError(t, err)

	delta, err := store.LoadWorktreeMappingPublicationDelta(
		ctx, revAfterFirst, through)
	require.NoError(t, err)
	require.Len(t, delta.Mappings, 1)
	assert.Equal(t, "/work/b", delta.Mappings[0].PathPrefix)
	require.Len(t, delta.Deletes, 1)
	assert.Equal(t, WorktreeMappingKey{Machine: "workstation", PathPrefix: "/work/a"},
		delta.Deletes[0])

	empty, err := store.LoadWorktreeMappingPublicationDelta(ctx, through, through)
	require.NoError(t, err)
	assert.Empty(t, empty.Mappings)
	assert.Empty(t, empty.Deletes)

	_, err = store.LoadWorktreeMappingPublicationDelta(ctx, through, revAfterFirst)
	assert.Error(t, err, "inverted window must be rejected")
}

func TestListAllWorktreeProjectMappings(t *testing.T) {
	t.Parallel()
	store := testDB(t)
	ctx := t.Context()
	for _, m := range []db.WorktreeProjectMapping{
		{
			Machine: "workstation", PathPrefix: "/work/a",
			Layout: db.WorktreeMappingLayoutExplicit, Project: "alpha",
		},
		{
			Machine: "laptop", PathPrefix: "/work/b",
			Layout: db.WorktreeMappingLayoutExplicit, Project: "beta",
		},
	} {
		_, err := store.CreateWorktreeProjectMapping(ctx, m)
		require.NoError(t, err)
	}
	all, err := store.ListAllWorktreeProjectMappings(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 2)
}
