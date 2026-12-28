package coretest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func AssertSQLiteColumnAbsent(t *testing.T, d *db.DB, table, column string) {
	t.Helper()
	var count int
	require.NoError(t, d.RawWriter().QueryRowContext(t.Context(),
		`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column,
	).Scan(&count))
	assert.Zero(t, count)
}

func AssertSQLiteMoneyColumn(t *testing.T, d *db.DB, table, column, wantType string) {
	t.Helper()
	var gotType string
	err := d.RawWriter().QueryRowContext(t.Context(),
		`SELECT type FROM pragma_table_info(?) WHERE name = ?`, table, column,
	).Scan(&gotType)
	require.NoError(t, err)
	assert.Equal(t, wantType, gotType)
}
