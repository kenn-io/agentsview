package dbtest_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
)

func TestFoldedSearchCompatibilityVersion(t *testing.T) {
	t.Parallel()
	// Version 284 keeps older binaries out and reparses nothing.
	providers := db.ScopedDataVersionProviders(283, 284)
	require.NotNil(t, providers)
	require.Empty(t, providers)
}

func TestFoldedSearchUpgradeReparsesOnlyChangedProviders(t *testing.T) {
	t.Parallel()
	require.NotNil(t, db.ScopedDataVersionProviders(272, db.CurrentDataVersion()),
		"an upgrade from 272 must not rebuild every provider")
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	require.NoError(t, d.Close())
	raw, err := sql.Open("agentsview_archive_sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 272")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	assert.False(t, reopened.NeedsResync())
}
