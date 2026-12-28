package db_test

import (
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func copyClosedTestDB(t *testing.T, src string) string {
	t.Helper()
	dst := coretest.TempDBPath(t, filepath.Base(src))
	require.NoError(t, coretest.CopyTemplateDBFile(src, dst, true))
	require.NoError(t, coretest.CopyTemplateDBFile(src+"-wal", dst+"-wal", false))
	require.NoError(t, coretest.CopyTemplateDBFile(src+"-shm", dst+"-shm", false))
	return dst
}

func requireOpenReadOnlyFails(
	t *testing.T,
	path string,
	contains string,
) {
	t.Helper()
	readonly, err := db.OpenReadOnly(t.Context(), path)
	require.Error(t, err)
	require.Nil(t, readonly)
	assert.Contains(t, err.Error(), contains)
	assert.True(t, db.IsSchemaUpgradeRequired(err))
}

func TestOpenReadOnlyExistingDBDoesNotWrite(t *testing.T) {
	t.Parallel()
	path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), func(d *db.DB) {
		require.NoError(t, d.SetSyncState(t.Context(), "read_only_probe", "before"))
	})

	before, err := os.Stat(path)
	require.NoError(t, err)

	readonly := coretest.OpenReadOnlyTestDB(t, path)
	assert.True(t, readonly.ReadOnly())

	got, err := readonly.GetSyncState(t.Context(), "read_only_probe")
	require.NoError(t, err)
	assert.Equal(t, "before", got)

	err = readonly.SetSyncState(t.Context(), "read_only_probe", "after")
	require.ErrorIs(t, err, db.ErrReadOnly)

	after, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, before.Size(), after.Size())
	assert.Equal(t, before.ModTime(), after.ModTime())
}

// TestOpenReadOnlyReaderRefusesWritesAtSQLiteLevel pins the read-only
// contract below the Go-level RequireWritable guard: mattn/go-sqlite3 only
// honors mode=ro when the DSN carries a file: URI prefix, so a bare-path DSN
// silently handed out writable reader handles. A write attempted directly on
// the reader pool must fail inside SQLite itself.
func TestOpenReadOnlyReaderRefusesWritesAtSQLiteLevel(t *testing.T) {
	t.Parallel()
	path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), nil)
	readonly := coretest.OpenReadOnlyTestDB(t, path)

	_, err := readonly.RawReader().ExecContext(t.Context(),
		`INSERT INTO stats (key, value) VALUES ('ro_probe', 1)`)
	require.Error(t, err,
		"a read-only reader connection must refuse writes")
	assert.Contains(t, err.Error(), "readonly",
		"the refusal must be SQLite's readonly-database error, got: %v", err)
}

// TestOpenPathWithSpecialCharacters pins MakeDSN's path escaping: SQLite
// percent-decodes file: URI paths and splits params at `?`, so a directory
// name containing a space and a literal %-hex sequence ("%41") would, raw,
// be decoded to a different path ("weArd dir") and fail to open. Both the
// writable and read-only opens must escape the path, and the read-only
// reader must still refuse writes.
func TestOpenPathWithSpecialCharacters(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "we%41rd dir")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "sessions.db")

	rw, err := db.Open(t.Context(), path)
	require.NoError(t, err,
		"writable Open must succeed on a path with %% and space")
	require.NoError(t, rw.SetSyncState(t.Context(), "special_path_probe", "x"))
	require.NoError(t, rw.Close())

	_, err = os.Stat(path)
	require.NoError(t, err,
		"the database file must exist at the literal path, not a decoded one")

	readonly := coretest.OpenReadOnlyTestDB(t, path)
	got, err := readonly.GetSyncState(t.Context(), "special_path_probe")
	require.NoError(t, err)
	assert.Equal(t, "x", got)

	_, err = readonly.RawReader().ExecContext(t.Context(),
		`INSERT INTO stats (key, value) VALUES ('ro_probe', 1)`)
	require.Error(t, err,
		"a read-only reader connection must refuse writes")
	assert.Contains(t, err.Error(), "readonly",
		"the refusal must be SQLite's readonly-database error, got: %v", err)
}

// TestOpenReadOnlyNonWALJournalMode pins that a current-schema database left
// in a non-WAL journal mode still opens read-only: the ro DSN must not carry
// _journal_mode=WAL, because PRAGMA journal_mode=WAL is a write and fails on
// a mode=ro connection. The reader adopts the file's DELETE journal mode and
// still refuses writes.
func TestOpenReadOnlyNonWALJournalMode(t *testing.T) {
	t.Parallel()
	path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), func(d *db.DB) {
		require.NoError(t, d.SetSyncState(t.Context(), "journal_probe", "delete-mode"))
	})
	coretest.ExecRawSQLite(t, path, "PRAGMA journal_mode=DELETE")
	_, err := os.Stat(path + "-wal")
	require.ErrorIs(t, err, os.ErrNotExist,
		"test setup: DELETE journal mode must have removed the WAL file")

	readonly := coretest.OpenReadOnlyTestDB(t, path)
	assert.True(t, readonly.ReadOnly())

	got, err := readonly.GetSyncState(t.Context(), "journal_probe")
	require.NoError(t, err)
	assert.Equal(t, "delete-mode", got)

	require.ErrorIs(t, readonly.SetSyncState(t.Context(), "journal_probe", "x"), db.ErrReadOnly)
	_, err = readonly.RawReader().ExecContext(t.Context(),
		`INSERT INTO stats (key, value) VALUES ('ro_probe', 1)`)
	require.Error(t, err,
		"a read-only reader connection must refuse writes")
	assert.Contains(t, err.Error(), "readonly",
		"the refusal must be SQLite's readonly-database error, got: %v", err)
}

func TestOpenReadOnlyRejectsMissingMigratedColumn(t *testing.T) {
	t.Parallel()
	path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), nil)
	// deletion_cause has no index and is deliberately excluded from the
	// artifact_sessions_update_queue trigger's change-detection list (it is
	// sync bookkeeping, not export-relevant), so SQLite's trigger/index-aware
	// column-drop guard does not block removing it here. A column that the
	// trigger references (e.g. display_name) or that is indexed (e.g.
	// local_modified_at) cannot be dropped with DROP COLUMN while that
	// trigger or index exists.
	coretest.ExecRawSQLite(t, path, "ALTER TABLE sessions DROP COLUMN deletion_cause")
	requireOpenReadOnlyFails(t, path, "schema missing sessions.deletion_cause")
}

func TestOpenReadOnlyRejectsMissingUsageCacheIndexes(t *testing.T) {
	for _, index := range []string{
		"idx_messages_usage_timestamp",
		"idx_messages_usage_session_covering",
		"idx_messages_activity_timestamp",
	} {
		t.Run(index, func(t *testing.T) {
			path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), nil)
			coretest.ExecRawSQLite(t, path, "DROP INDEX "+index)
			requireOpenReadOnlyFails(t, path, "schema missing index "+index)
		})
	}
}

func TestOpenReadOnlyAllowsUppercaseTableName(t *testing.T) {
	t.Parallel()
	path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), nil)
	coretest.ExecRawSQLite(t, path, "ALTER TABLE branch_pushes RENAME TO temp_pushes")
	coretest.ExecRawSQLite(t, path, "ALTER TABLE temp_pushes RENAME TO BRANCH_PUSHES")

	readonly, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, readonly.Close())
}

func TestOpenReadOnlyRejectsMissingReadTable(t *testing.T) {
	basePath := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), nil)
	tests := []struct {
		table  string
		column string
	}{
		{"stats", "key"},
		{"image_text_cache", "id"},
		{"image_text_occurrences", "session_id"},
		{"usage_events", "id"},
		{"session_plan_usage", "session_id"},
		{"pinned_messages", "id"},
		{"session_project_assignments", "session_id"},
		{"secret_findings", "id"},
		{"pg_sync_state", "key"},
		{"model_pricing", "model_pattern"},
		{"model_pricing_bands", "model_pattern"},
		{"genai_pricing", "singleton"},
		{"recall_query_events", "id"},
		{"recall_query_exposures", "query_id"},
		{"recall_extract_generations", "fingerprint"},
		{"recall_extract_progress", "session_id"},
		{"session_push_receipts", "session_id"},
	}
	for _, tt := range tests {
		t.Run(tt.table, func(t *testing.T) {
			path := copyClosedTestDB(t, basePath)
			coretest.ExecRawSQLite(t, path, "DROP TABLE "+tt.table)
			requireOpenReadOnlyFails(t, path,
				"schema missing "+tt.table+"."+tt.column)
		})
	}
}

func TestOpenReadOnlyAllowsMissingFTSTable(t *testing.T) {
	t.Parallel()
	path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), nil)
	coretest.ExecRawSQLite(t, path, "DROP TRIGGER IF EXISTS messages_ai")
	coretest.ExecRawSQLite(t, path, "DROP TRIGGER IF EXISTS messages_au")
	coretest.ExecRawSQLite(t, path, "DROP TRIGGER IF EXISTS messages_ad")
	coretest.ExecRawSQLite(t, path, "DROP TABLE IF EXISTS messages_fts")

	readonly, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	require.NotNil(t, readonly)
	defer readonly.Close()
	assert.False(t, readonly.HasFTS(t.Context()))
}

func TestOpenReadOnlyMissingDBFailsWithoutCreatingFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "missing", "sessions.db")

	readonly, err := db.OpenReadOnly(t.Context(), path)
	require.Error(t, err)
	require.Nil(t, readonly)

	_, statErr := os.Stat(path)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	_, statErr = os.Stat(filepath.Dir(path))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestOpenReadOnlyEmptyDBFailsWithoutMigrating(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	require.NoError(t, os.WriteFile(path, nil, 0o644))

	readonly, err := db.OpenReadOnly(t.Context(), path)
	require.Error(t, err)
	require.Nil(t, readonly)

	info, statErr := os.Stat(path)
	require.NoError(t, statErr)
	assert.Zero(t, info.Size())
}
