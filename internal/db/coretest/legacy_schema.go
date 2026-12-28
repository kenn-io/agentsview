package coretest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func RequireIndexColumns(
	t *testing.T, d *db.DB, index string, want []string,
) {
	t.Helper()

	rows, err := d.Reader().Query(t.Context(), `
		SELECT name FROM pragma_index_info(?) WHERE name IS NOT NULL ORDER BY seqno
	`, index)
	require.NoError(t, err)
	defer rows.Close()

	var got []string
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		got = append(got, column)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, want, got)
}
