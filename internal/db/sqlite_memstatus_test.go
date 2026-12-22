//go:build cgo

package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSQLiteMemoryStatisticsAreOff(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// An open archive holds page cache and compiled statements, so SQLite
	// reports a nonzero total here whenever it still counts allocations.
	var sessions int
	require.NoError(t, d.rawWriter().QueryRowContext(
		t.Context(), "SELECT count(*) FROM sessions",
	).Scan(&sessions))

	assert.Zero(t, sqliteMemoryUsed())
}
