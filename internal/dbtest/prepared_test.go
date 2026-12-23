package dbtest

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// OpenTestDBAt skips migrations on a fresh template copy, which is right only
// while a normal open would leave that copy unchanged.
func TestNormalOpenLeavesPreparedDatabaseUnchanged(t *testing.T) {
	t.Parallel()
	path := filepath.Join(MkdirTempWithCleanup(t), "test.db")
	require.NoError(t, OpenTestDBAt(t, path).Close())
	prepared := schemaOf(t, path)
	require.NotEmpty(t, prepared)

	reopened, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	assert.False(t, reopened.NeedsResync())
	require.NoError(t, reopened.Close())
	assert.Equal(t, prepared, schemaOf(t, path))
}

// schemaOf returns the data version and the SQL of every schema object.
func schemaOf(t *testing.T, path string) []string {
	t.Helper()
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer conn.Close()
	rows, err := conn.QueryContext(t.Context(), `
SELECT 'version ' || user_version FROM pragma_user_version
UNION ALL
SELECT * FROM (SELECT type || ' ' || name || ' ' || COALESCE(sql, '') FROM sqlite_schema ORDER BY type, name)`)
	require.NoError(t, err)
	defer rows.Close()
	var schema []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		schema = append(schema, line)
	}
	require.NoError(t, rows.Err())
	return schema
}
