//go:build pgtest

package postgres

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func TestIncrementalPushRemovesPermanentlyDeletedSessions(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, pgPushTestSchema)
	ctx := t.Context()
	local := testDB(t)
	for id, project := range map[string]string{
		"deleted": "alpha", "other-project": "beta", "parser-dropped": "alpha", "kept": "alpha",
	} {
		require.NoError(t, local.UpsertSession(ctx, db.Session{
			ID: id, Project: project, Machine: "laptop", Agent: "claude",
		}))
	}
	newSync := func(opts storage.PusherOptions) *Sync {
		syncer, err := New(ctx, pgURL, pgPushTestSchema, local, "laptop", true, opts)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, syncer.Close()) })
		return syncer
	}
	all := newSync(storage.PusherOptions{})
	alpha := newSync(storage.PusherOptions{Projects: []string{"alpha"}})
	push := func(syncer *Sync) int {
		result, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Zero(t, result.Errors)
		return result.DeletedStale
	}
	published := func() []string {
		rows, err := all.pg.QueryContext(ctx, "SELECT id FROM sessions ORDER BY id")
		require.NoError(t, err)
		defer rows.Close()
		var found []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			found = append(found, id)
		}
		require.NoError(t, rows.Err())
		return found
	}
	push(all)
	push(alpha)

	require.NoError(t, local.DeleteSession(ctx, "deleted"))
	require.NoError(t, local.DeleteSession(ctx, "other-project"))
	// A parser drop is not a user deletion.
	_, err := local.DeleteParserExcludedSessions(ctx, []string{"parser-dropped"})
	require.NoError(t, err)

	// A push that cannot read the local deletions must leave them for the next.
	raw, err := sql.Open("sqlite3", local.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, "ALTER TABLE excluded_sessions RENAME TO hidden_exclusions")
	require.NoError(t, err)
	_, err = alpha.Push(ctx, false, nil)
	require.ErrorContains(t, err, "reading session exclusion")
	_, err = raw.ExecContext(ctx, "ALTER TABLE hidden_exclusions RENAME TO excluded_sessions")
	require.NoError(t, err)

	assert.Equal(t, 1, push(alpha))
	assert.Equal(t, []string{"kept", "other-project", "parser-dropped"}, published(),
		"a filtered push removes only deletions in its projects")
	assert.Equal(t, 1, push(all))
	assert.Equal(t, []string{"kept", "parser-dropped"}, published())

	// Another machine holding the same session can still publish its copy.
	other := testDB(t)
	require.NoError(t, other.UpsertSession(ctx, db.Session{
		ID: "deleted", Project: "alpha", Machine: "desktop", Agent: "claude",
	}))
	desktop, err := New(ctx, pgURL, pgPushTestSchema, other, "desktop", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, desktop.Close()) })
	push(desktop)
	assert.Equal(t, []string{"deleted", "kept", "parser-dropped"}, published())
}

func TestIncrementalPushRemovesDeletedLegacyCodexThread(t *testing.T) {
	t.Parallel()
	local, syncer, store := newCodexTrashMirror(t)
	ctx := t.Context()
	deleted, err := local.EmptyTrash(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, deleted)

	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, result.DeletedStale)
	for _, id := range []string{codexTrashThread, codexTrashPage, codexTrashSibling} {
		session, err := store.GetSessionFull(ctx, id)
		require.NoError(t, err)
		assert.Nil(t, session, "%s was deleted forever", id)
	}
}
