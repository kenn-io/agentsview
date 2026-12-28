package runtimestate_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
)

func TestWriteOwnerLockPathUsesDataDir(t *testing.T) {
	t.Parallel()
	dataDir := filepath.Join(t.TempDir(), "agentsview-data")

	assert.Equal(
		t,
		filepath.Join(dataDir, "db.write.lock"),
		runtimestate.WriteOwnerLockPath(dataDir),
	)
}

func TestAcquireWriteOwnerLockExcludesSecondOwner(t *testing.T) {
	dataDir := t.TempDir()

	first, err := runtimestate.AcquireWriteOwnerLock(t.Context(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })

	second, err := runtimestate.TryAcquireWriteOwnerLock(dataDir)
	require.Error(t, err)
	require.Nil(t, second)
	clitest.AssertErrorContainsAll(t, err, runtimestate.WriteOwnerLockPath(dataDir),
		"agentsview daemon stop", "agentsview daemon status",
		"find the agentsview process holding "+runtimestate.WriteOwnerLockPath(dataDir))
}

func TestWriteOwnerLockReleaseAllowsNextOwner(t *testing.T) {
	dataDir := t.TempDir()

	first := runtimetest.AcquireWriteOwnerLock(t, dataDir)
	require.NoError(t, first.Close())

	second := runtimetest.AcquireWriteOwnerLock(t, dataDir)
	require.NoError(t, second.Close())
}
