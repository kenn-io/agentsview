//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db/usagedb/testdata/usagefixture"
	"go.kenn.io/agentsview/internal/storage"
)

func TestPostgresHourlyUsageMatchesSQLiteAndDaily(t *testing.T) {
	t.Parallel()
	const schema = usageTestSchema
	pgURL := testPGSchemaURL(t, schema)

	local := testDB(t)
	usagefixture.SeedHourlyParity(t, local.Usage, "pg")

	syncer, err := New(t.Context(), pgURL, schema, local, "parity-machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)

	// NewStore leaves usageCache nil so GetHourlyUsage exercises the direct
	// PostgreSQL query path without falling back to the SQLite mirror cache.
	remote, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	require.Nil(t, remote.usageCache, "direct PostgreSQL parity check must bypass the SQLite cache")

	usagefixture.CheckHourlyParity(t, local, remote)
}
