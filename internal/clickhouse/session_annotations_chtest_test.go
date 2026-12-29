//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func newSessionParityStore(t *testing.T, seed func(*testing.T, *archivedb.DB)) (*archivedb.DB, *Store) {
	t.Helper()
	ctx := t.Context()
	local, target := seedFixture(t)
	seed(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return local, store
}

func TestClickHouseSessionAnnotationParity(t *testing.T) {
	t.Parallel()
	local, store := newSessionParityStore(t, dbtest.SeedSessionAnnotations)
	dbtest.AssertSessionAnnotationParity(t, local, store)
}

func TestClickHouseSessionActivityFilter(t *testing.T) {
	t.Parallel()
	_, store := newSessionParityStore(t, dbtest.SeedSessionActivity)
	dbtest.AssertSessionActivity(t, store)
}

// A mirror pushed before the annotation columns existed gains them in
// place, and its existing rows read back as unlabeled and unlinked.
func TestEnsureSchemaAddsAnnotationColumnsToOlderMirror(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, _, _ := newPushedStore(t)
	conn := store.DB()
	for _, column := range []string{"pr_links", "labels"} {
		_, err := conn.ExecContext(ctx, "ALTER TABLE sessions DROP COLUMN "+column)
		require.NoError(t, err)
	}
	err := CheckSchemaCompat(ctx, conn)
	require.Error(t, err)
	assert.ErrorContains(t, err, "sessions.labels")
	assert.ErrorContains(t, err, "sessions.pr_links")

	require.NoError(t, EnsureSchemaOn(ctx, conn))
	require.NoError(t, CheckSchemaCompat(ctx, conn))
	got, err := store.GetSession(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Nil(t, got.Labels)
	assert.Nil(t, got.PRLinks)
}

func TestSessionExclusionCounts(t *testing.T) {
	t.Parallel()
	local, target := seedFixture(t)
	dbtest.SeedSessionExclusions(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertSessionExclusionCounts(t, store)
}

func TestClickHousePushResolvedBranchPRLink(t *testing.T) {
	ctx := t.Context()
	local, target := seedFixture(t)
	dbtest.SeedPushPRSession(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	dbtest.ResolvePushPRSession(t, local)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	page, err := store.ListSessions(ctx, db.SessionFilter{PR: db.PRFilter{Repository: "example/project", Number: 42}})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "push-pr-session", page.Sessions[0].ID)
}

func TestClickHouseSidebarContinuations(t *testing.T) {
	t.Parallel()
	_, store := newSessionParityStore(t, dbtest.SeedSidebarContinuations)
	dbtest.AssertSidebarContinuations(t, store)
}
