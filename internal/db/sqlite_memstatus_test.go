//go:build cgo

package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSQLiteMemoryStatisticsAreOff(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)

	// An open archive holds page cache and compiled statements, so SQLite
	// reports a nonzero total here whenever it still counts allocations.
	var sessions int
	require.NoError(t, d.RawWriter().QueryRowContext(
		t.Context(), "SELECT count(*) FROM sessions",
	).Scan(&sessions))

	assert.Zero(t, db.SqliteMemoryUsedForTest())
}
