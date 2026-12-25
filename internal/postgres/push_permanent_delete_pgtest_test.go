//go:build pgtest

package postgres

import (
	"path/filepath"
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
	local, err := db.Open(ctx, filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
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
	push := func(syncer *Sync) {
		result, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Zero(t, result.Errors)
	}
	ids := func(table string) []string {
		rows, err := all.pg.QueryContext(ctx, "SELECT id FROM "+table+" ORDER BY id")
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
	// A parser drop is not a user deletion, so it must not be excluded.
	_, err = local.DeleteParserExcludedSessions(ctx, []string{"parser-dropped"})
	require.NoError(t, err)

	push(alpha)
	assert.Equal(t, []string{"kept", "other-project", "parser-dropped"}, ids("sessions"),
		"a filtered push removes only deletions in its projects")
	assert.Equal(t, []string{"deleted"}, ids("excluded_sessions"))

	push(all)
	assert.Equal(t, []string{"kept", "parser-dropped"}, ids("sessions"))
	assert.Equal(t, []string{"deleted", "other-project"}, ids("excluded_sessions"))
}
