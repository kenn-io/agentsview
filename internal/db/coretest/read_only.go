package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func OpenReadOnlyTestDB(t *testing.T, path string) *db.DB {
	t.Helper()
	readonly, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readonly.Close()) })
	return readonly
}

func RequireReadOnlyOp(t *testing.T, name string, op func() error) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		t.Helper()
		require.ErrorIs(t, op(), db.ErrReadOnly)
	})
}
