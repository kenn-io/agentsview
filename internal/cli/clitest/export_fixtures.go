package clitest

import (
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func DecodeExportSessionsDocument(
	t *testing.T, input string,
) ExportSessionsDocument {
	t.Helper()
	var doc ExportSessionsDocument
	require.NoError(t, json.Unmarshal([]byte(input), &doc))
	return doc
}

// StaleExportArchive seeds an archive in the test data dir whose data version
// is older than this binary, so read-only opens refuse it as needing resync.
func StaleExportArchive(t *testing.T) (dataDir, path string) {
	t.Helper()
	dataDir = DataDir(t)
	path = filepath.Join(dataDir, "sessions.db")
	require.NoError(t, SeedExportSessionsArchiveAt(t, path).Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 129")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	return dataDir, path
}

// MarkArchiveStale drops the archive's user_version so the next open reports
// NeedsResync, mimicking a parser data-version bump under a running daemon.
func MarkArchiveStale(t *testing.T, dbPath string) {
	t.Helper()

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "PRAGMA user_version = 0")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}
