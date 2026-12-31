package db_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSidebarParentIndexOnFreshArchiveIsQuiet(t *testing.T) {
	output := coretest.CaptureLog(t)
	d, err := db.OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "fresh.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	coretest.RequireIndexColumns(t, d, "idx_sessions_parent", append(db.SessionParentIndexColumnsForTest, coretest.IndexExpression))
	assert.NotContains(t, output.String(), coretest.SidebarParentIndexRebuildLog)
}

func TestSidebarMessageCountIndexUpgrade(t *testing.T) {
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "root", "project")
	_, err := d.Writer().Exec(t.Context(), `DROP INDEX idx_sessions_message_count;
		CREATE INDEX idx_sessions_message_count ON sessions(message_count)`)
	require.NoError(t, err)
	path := d.Path()
	require.NoError(t, d.Close())
	output := coretest.CaptureLog(t)
	d, err = db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	coretest.RequireIndexColumns(t, d, "idx_sessions_message_count", db.SessionMessageCountIndexColumnsForTest)
	assert.Contains(t, output.String(), "rebuilding stale SQLite index idx_sessions_message_count")
}

func TestSidebarDeferredIndexUpgrade(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, old string
		want      []string
	}{
		{"idx_sessions_project_git_branch", "(project, git_branch) WHERE git_branch != ''", nil},
		{"idx_sessions_agent", "(agent)", nil},
		{"idx_sessions_machine", "(machine)", nil},
		{"idx_sessions_message_count", "(message_count, is_automated, deleted_at, relationship_type, parent_session_id, user_message_count, project, agent, machine, started_at, created_at)", nil},
		{"idx_sessions_parent", "(parent_session_id, is_automated) WHERE parent_session_id IS NOT NULL",
			append(db.SessionParentIndexColumnsForTest, coretest.IndexExpression)},
		{"idx_sessions_recent_utc", "(" + db.SQLiteInstant(db.ActivityCoalesceSQLite) + " DESC, id DESC)",
			[]string{coretest.IndexExpression, "id", "deleted_at", "message_count"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := coretest.Open(t)
			coretest.InsertSession(t, d, "root", "project")
			_, err := d.Writer().Exec(t.Context(), "DROP INDEX "+tt.name+"; CREATE INDEX "+tt.name+" ON sessions"+tt.old)
			require.NoError(t, err)
			path := d.Path()
			require.NoError(t, d.Close())
			daemon, err := db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, daemon.Close()) })
			require.True(t, daemon.DeferredMaintenancePending())
			require.NoError(t, daemon.RunDeferredMaintenance(t.Context()))
			if tt.want != nil {
				coretest.RequireIndexColumns(t, daemon, tt.name, tt.want)
			} else {
				var columns string
				require.NoError(t, daemon.Reader().QueryRow(t.Context(), "SELECT group_concat(name) FROM pragma_index_info(?)", tt.name).Scan(&columns))
				assert.ElementsMatch(t, db.SessionMessageCountIndexColumnsForTest, strings.Split(columns, ","))
			}
		})
	}
}
