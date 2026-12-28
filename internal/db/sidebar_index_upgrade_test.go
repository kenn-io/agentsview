package db

import (
	"bytes"
	"log"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sidebarParentIndexRebuildLog = "rebuilding stale SQLite index idx_sessions_parent"

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousWriter) })
	return &output
}

func TestSidebarParentIndexOnFreshArchiveIsQuiet(t *testing.T) {
	output := captureLog(t)
	d, err := OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "fresh.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	requireIndexColumns(t, d, "idx_sessions_parent", []string{"parent_session_id", "is_automated"})
	assert.NotContains(t, output.String(), sidebarParentIndexRebuildLog)
}

func TestSidebarMessageCountIndexUpgrade(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "root", "project")
	_, err := d.Writer().Exec(t.Context(), `DROP INDEX idx_sessions_message_count;
		CREATE INDEX idx_sessions_message_count ON sessions(message_count)`)
	require.NoError(t, err)
	path := d.Path()
	require.NoError(t, d.Close())
	output := captureLog(t)
	d, err = OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	requireIndexColumns(t, d, "idx_sessions_message_count", sessionMessageCountIndexColumns)
	assert.Contains(t, output.String(), "rebuilding stale SQLite index idx_sessions_message_count")
}
