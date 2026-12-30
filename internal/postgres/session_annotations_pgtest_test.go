//go:build pgtest

package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/dbtest"
)

func newSessionParityStore(t *testing.T, seed func(*testing.T, *archivedb.DB)) (*archivedb.DB, *Store) {
	t.Helper()
	syncer, local, _, ctx := newSessionProvenancePushSync(
		t, "agentsview",
	)
	seed(t, local)
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err, "Push")

	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err, "NewStore")
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return local, store
}

func TestPGSessionAnnotationParity(t *testing.T) {
	t.Parallel()
	local, store := newSessionParityStore(t, dbtest.SeedSessionAnnotations)
	dbtest.AssertSessionAnnotationParity(t, local, store)
}

func TestPGSessionActivityFilter(t *testing.T) {
	t.Parallel()
	_, store := newSessionParityStore(t, dbtest.SeedSessionActivity)
	dbtest.AssertSessionActivity(t, store)
}

func TestPGPushRepushesAnnotationOnlyChanges(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(
		t, "agentsview",
	)
	dbtest.SeedSessionAnnotations(t, local)
	const id = dbtest.AnnotatedOtherID
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err, "initial Push")
	store, err := NewStore(ctx, testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	marker, err := store.GetSessionTreeMarker(ctx, id)
	require.NoError(t, err)

	readPG := func(t *testing.T) (string, []string) {
		t.Helper()
		var prLinks string
		var labels []string
		require.NoError(t, pg.QueryRowContext(ctx,
			`SELECT pr_links, array_to_json(labels)::text
			 FROM sessions WHERE id = $1`, id,
		).Scan(&prLinks, db.LabelsScanner(&labels)))
		return prLinks, labels
	}

	unchanged, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err, "unchanged Push")
	assert.Equal(t, 0, unchanged.SessionsPushed)

	_, err = local.UpdateSessionLabels(ctx, id, []string{"role=lead"}, nil)
	require.NoError(t, err, "UpdateSessionLabels")
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err, "label-only Push")
	assert.Equal(t, 1, result.SessionsPushed)
	updatedMarker, err := store.GetSessionTreeMarker(ctx, id)
	require.NoError(t, err)
	assert.NotEqual(t, marker, updatedMarker)
	_, labels := readPG(t)
	assert.Equal(t, []string{"role=lead", "ticket=example-b"}, labels)

	stored, err := local.GetSession(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, stored)
	// A new pr-link record arrives with a transcript write, which moves the
	// source mtime into the push window; mtime is not part of the push
	// fingerprint, so only the link change can trigger the re-push.
	stored.PRLinks = append(stored.PRLinks, dbtest.AnnotatedPRLink("acme/widgets", 9))
	stored.FileMtime = new(time.Now().UnixNano())
	require.NoError(t, local.UpsertSession(ctx, *stored), "UpsertSession")
	result, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err, "pr-link-only Push")
	assert.Equal(t, 1, result.SessionsPushed)
	prLinks, _ := readPG(t)
	assert.Equal(t, db.EncodePRLinks(stored.PRLinks), prLinks)

	_, err = local.SetSessionLabels(ctx, id, nil)
	require.NoError(t, err, "clear labels")
	result, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err, "label-clearing Push")
	assert.Equal(t, 1, result.SessionsPushed)
	_, labels = readPG(t)
	assert.Nil(t, labels)
}

func TestPGPushAddsAnnotationColumnsToOlderSchema(t *testing.T) {
	t.Parallel()
	// An empty database: the schema this test upgrades must come from its own
	// EnsureSchema run, never from a template copy.
	testPGURL(t)
	syncer, local, pg, ctx := newSessionProvenancePushSync(
		t, "agentsview_session_annotations_upgrade_test",
	)
	_, err := pg.ExecContext(ctx,
		`ALTER TABLE sessions DROP COLUMN pr_links, DROP COLUMN labels`)
	require.NoError(t, err, "drop annotation columns")
	require.False(t, pushSchemaCurrent(ctx, pg),
		"a schema without the annotation columns is not current")

	dbtest.SeedSessionAnnotations(t, local)
	syncer.schemaDone = false
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err, "Push migrates the schema")
	assert.True(t, pushSchemaCurrent(ctx, pg))

	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()
	got, err := store.GetSession(ctx, dbtest.AnnotatedLauncherID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, []string{"role=lead", "ticket=example-a"}, got.Labels)
	require.Len(t, got.PRLinks, 1)
}

func TestSessionExclusionCounts(t *testing.T) {
	t.Parallel()
	syncer, local, _, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedSessionExclusions(t, local)
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	dbtest.AssertSessionExclusionCounts(t, store)
	t.Run("tree query plan", func(t *testing.T) {
		query, args := listingdb.BuildSessionExclusionCountsSQL(db.SessionFilter{
			ExcludeOneShot: true, ExcludeAutomated: true, IncludeChildren: true,
		}, db.PostgresQueryDialect())
		rows, err := store.DB().QueryContext(t.Context(), "EXPLAIN "+query, args...)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			require.NotContains(t, line, "SubPlan")
		}
		require.NoError(t, rows.Err())
	})
}

func TestPGPushResolvedBranchPRLink(t *testing.T) {
	syncer, local, _, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedPushPRSession(t, local)
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	dbtest.ResolvePushPRSession(t, local)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	page, err := store.ListSessions(ctx, db.SessionFilter{PR: db.PRFilter{Repository: "example/project", Number: 42}})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "push-pr-session", page.Sessions[0].ID)
}

func TestPGSidebarContinuations(t *testing.T) {
	t.Parallel()
	_, store := newSessionParityStore(t, dbtest.SeedSidebarContinuations)
	dbtest.AssertSidebarContinuations(t, store)
}
