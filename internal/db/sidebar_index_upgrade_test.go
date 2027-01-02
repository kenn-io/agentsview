package db_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
