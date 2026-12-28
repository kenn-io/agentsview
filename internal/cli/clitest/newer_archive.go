package clitest

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func WriteTooNewSQLiteDB(t *testing.T, dir string) string {
	t.Helper()

	dbPath := filepath.Join(dir, "sessions.db")
	database, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	require.NoError(t, database.Close())

	futureVersion := db.CurrentDataVersion() + 10
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", futureVersion))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	return dbPath
}
