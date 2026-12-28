package listingdb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/sourcedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSourceMissingTombstoneIsNotUserTrash(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	missingPath := filepath.Join(root, "missing.jsonl")
	userPath := filepath.Join(root, "user.jsonl")
	coretest.InsertSessionWithSourcePath(t, d.DB, "missing", "claude", missingPath)
	coretest.InsertSessionWithSourcePath(t, d.DB, "user", "claude", userPath)
	coretest.BaselineSessionSource(t, sourcedb.New(d.DB), coretest.DefaultMachine, "claude", missingPath)
	changed, err := sourcedb.New(d.DB).MarkSessionSourceMissing(
		t.Context(), coretest.DefaultMachine, "claude", "missing", missingPath,
	)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "user"))

	assert.False(t, d.IsSessionTrashed(t.Context(), "missing"))
	assert.True(t, d.IsSessionTrashed(t.Context(), "user"))
	assert.False(t, sourcedb.New(d.DB).HasTrashedSessionByFilePath(t.Context(), missingPath, "claude"))
	assert.True(t, sourcedb.New(d.DB).HasTrashedSessionByFilePath(t.Context(), userPath, "claude"))
	trashed, err := d.ListTrashedSessions(t.Context())
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	assert.Equal(t, "user", trashed[0].ID)

	emptied, err := d.EmptyTrash(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, emptied)
	assert.False(t, d.IsSessionExcluded(t.Context(), "missing"))
	coretest.AssertSessionState(t, d.DB, "missing", false, true)
}
