package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageGenerationMigrationBackfillsProof(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	database, err := Open(t.Context(), path)
	require.NoError(t, err)
	insertSession(t, database, "retained", "project")
	require.NoError(t, database.Close())
	legacy, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), `DROP TRIGGER messages_usage_generation_insert; DROP TRIGGER messages_usage_generation_delete;
		DROP TRIGGER messages_usage_generation_update; ALTER TABLE sessions DROP COLUMN usage_generation`)
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	database, err = Open(t.Context(), path)
	require.NoError(t, err)
	var generation string
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT usage_generation FROM sessions WHERE id='retained'`).Scan(&generation))
	assert.NotEmpty(t, generation)
	require.NoError(t, database.Close())
}
