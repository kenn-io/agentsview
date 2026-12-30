package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func WriterPragma(t *testing.T, database *db.DB, name string) int {
	t.Helper()
	var got int
	require.NoError(t, database.Writer().QueryRow(t.Context(),
		"PRAGMA "+name).Scan(&got))
	return got
}
