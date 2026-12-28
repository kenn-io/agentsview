package rebuilddb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/sourcedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSourceMissingStateSurvivesRebuildOrphanCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source archive")
	physicalPath := filepath.Join(dir, "missing.jsonl")
	coretest.InsertSessionWithSourcePath(t, source, "session", "claude", physicalPath)
	coretest.BaselineSessionSource(t, sourcedb.New(source), coretest.DefaultMachine, "claude", physicalPath)
	changed, err := sourcedb.New(source).MarkSessionSourceMissing(
		t.Context(), coretest.DefaultMachine, "claude", "session", physicalPath,
	)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "destination.db"), "destination archive"))
	defer destination.Close()
	copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	assert.Equal(t, 1, copied)
	coretest.AssertSessionState(t, destination.DB, "session", false, true)
	active, err := destination.GetSession(t.Context(), "session")
	require.NoError(t, err)
	assert.NotNil(t, active)
}

func TestRebuildMetadataDoesNotRehideReappearedSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	physicalPath := filepath.Join(dir, "session.jsonl")
	source := coretest.OpenUnmanaged(t, sourcePath, "source archive")
	coretest.InsertSessionWithSourcePath(t, source, "session", "claude", physicalPath)
	coretest.BaselineSessionSource(t, sourcedb.New(source), coretest.DefaultMachine, "claude", physicalPath)
	changed, err := sourcedb.New(source).MarkSessionSourceMissing(
		t.Context(), coretest.DefaultMachine, "claude", "session", physicalPath,
	)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "destination.db"), "destination archive"))
	defer destination.Close()
	coretest.InsertSessionWithSourcePath(t, destination.DB, "session", "claude", physicalPath)
	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))
	coretest.AssertSessionState(t, destination.DB, "session", false, false)
	active, err := destination.GetSession(t.Context(), "session")
	require.NoError(t, err)
	assert.NotNil(t, active)
}
