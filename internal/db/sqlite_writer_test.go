package db_test

import (
	"database/sql"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestArchiveWriterReservesWriteLockBeforeReads(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	coretest.InsertSession(t, database, "session", "original")
	peer, err := sql.Open(db.SQLiteArchiveDriverName, db.MakeDSN(database.Path(), false))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	peer.SetMaxOpenConns(1)
	// Report lock contention immediately so the test controls when it ends.
	_, err = peer.ExecContext(t.Context(), "PRAGMA busy_timeout=0")
	require.NoError(t, err)

	database.Mu.Lock()
	t.Cleanup(database.Mu.Unlock)
	tx, err := database.Writer().Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	var project string
	require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT project FROM sessions WHERE id='session'").Scan(&project))
	assert.Equal(t, "original", project)
	// Reserving a write must still let serving readers see committed data.
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), "SELECT project FROM sessions WHERE id='session'").Scan(&project))
	assert.Equal(t, "original", project)

	_, err = peer.ExecContext(t.Context(), "UPDATE sessions SET project='peer' WHERE id='session'")
	var locked sqlite3.Error
	require.ErrorAs(t, err, &locked)
	assert.Equal(t, sqlite3.ErrBusy, locked.Code)
	_, err = tx.ExecContext(t.Context(), "UPDATE sessions SET project='writer' WHERE id='session'")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), "SELECT project FROM sessions WHERE id='session'").Scan(&project))
	assert.Equal(t, "writer", project)

	_, err = peer.ExecContext(t.Context(), "UPDATE sessions SET project='peer' WHERE id='session'")
	require.NoError(t, err, "committing must release the writer lock")
}
