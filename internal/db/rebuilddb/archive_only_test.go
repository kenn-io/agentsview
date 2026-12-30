package rebuilddb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestArchiveOnlySurvivesRebuildMetadataCopy(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	ctx := t.Context()
	require.NoError(t, source.EnableArchiveOnly(ctx))
	replacement := testDB(t)
	require.NoError(t, replacement.CopySessionMetadataFrom(t.Context(), source.Path()))
	require.NoError(t, replacement.SetDataVersion(ctx))
	path := replacement.Path()
	require.NoError(t, replacement.Close())
	reopened, err := db.OpenReadOnly(ctx, path)
	require.NoError(t, err)
	defer reopened.Close()
	assert.False(t, reopened.NeedsResync())
	require.ErrorIs(t, reopened.RequireSourceSync(ctx), db.ErrArchiveOnly)
	var raw int
	require.NoError(t, reopened.Reader().QueryRow(ctx, "PRAGMA user_version").Scan(&raw))
	assert.Equal(t, (1<<20)+db.DataVersion, raw)
}
