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
