//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestPushProjectFilterMatchesFolderSpelling(t *testing.T) {
	t.Parallel()
	local := dbtest.OpenTestDB(t)
	// Import stores the folder my-app as my_app.
	for id, project := range map[string]string{"s-app": "my_app", "s-other": "other"} {
		dbtest.SeedSession(t, local, id, project, func(s *db.Session) { s.MessageCount = 1 })
	}
	for _, tt := range []struct {
		name      string
		opts      storage.PusherOptions
		pushed    string
		notPushed string
	}{
		{"exclude", storage.PusherOptions{ExcludeProjects: []string{"my-app"}}, "s-other", "s-app"},
		{"include", storage.PusherOptions{Projects: []string{"my-app"}}, "s-app", "s-other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dsn, database := chtest.FreshDatabase(t)
			syncer := newTestSync(t, local, Target{URL: dsn, Database: database}, tt.opts)
			_, err := syncer.Push(t.Context(), false, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, chtest.Count(t, syncer.conn, "sessions", "id = '"+tt.pushed+"'"))
			assert.Zero(t, chtest.Count(t, syncer.conn, "sessions", "id = '"+tt.notPushed+"'"))

			// Status takes the filter as typed and counts what it selects.
			unfiltered := newTestSync(t, local, Target{URL: dsn, Database: database}, storage.PusherOptions{})
			_, err = unfiltered.Push(t.Context(), true, nil)
			require.NoError(t, err)
			status, err := ReadStatus(t.Context(), Target{URL: dsn, Database: database}, fixtureMachine, "",
				tt.opts.Projects, tt.opts.ExcludeProjects)
			require.NoError(t, err)
			assert.Equal(t, 1, status.Sessions)
		})
	}
}

func TestPushRejectsProjectFilterMatchingNoLocalSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)

	initial := newTestSync(t, local, target, storage.PusherOptions{})
	res, err := initial.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 3, res.SessionsPushed)

	conn := chtest.Open(t, target.URL, target.Database)
	require.Equal(t, 3, chtest.Count(t, conn, "sessions", ""))

	// A mistyped --projects filter must error and leave mirrored sessions intact.
	typo := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"NOPE"}})
	_, err = typo.Push(ctx, false, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "NOPE")
	assert.Equal(t, 3, chtest.Count(t, conn, "sessions", ""),
		"failed project filter must not remove mirrored sessions")

	// Empty project names in config (such as projects = [""]) are ignored
	// instead of narrowing scope to an empty name and wiping the mirror.
	blank := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"", "  "}})
	res, err = blank.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, res.DeletedStale)
	assert.Equal(t, 3, chtest.Count(t, conn, "sessions", ""))

	// Blank entries alongside a real project name are ignored.
	mixed := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"", "alpha"}})
	res, err = mixed.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.DeletedStale, "only beta is outside alpha")
	assert.Equal(t, 2, chtest.Count(t, conn, "sessions", ""))

	// Once a project filter is established, deleting all remaining local
	// sessions in that project still succeeds and removes them from the mirror.
	require.NoError(t, local.SoftDeleteSession(ctx, fixtureAlphaID))
	deleted, err := local.DeleteSessionIfTrashed(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.EqualValues(t, 2, deleted)

	res, err = mixed.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, res.DeletedStale)
	assert.Zero(t, chtest.Count(t, conn, "sessions", ""))
}
