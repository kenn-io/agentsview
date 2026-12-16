package gittrailer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpgradeHookPreservesChangedHook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "commit-msg")
	require.NoError(t, os.WriteFile(path, []byte(legacyHookScript), 0o755))
	state, _, err := existingHook(path, "replacement", legacyHookScript)
	require.NoError(t, err)
	require.Equal(t, hookLegacy, state)
	require.NoError(t, os.WriteFile(path, []byte("user edit"), 0o755))
	require.ErrorContains(t, upgradeHook(path, legacyHookScript, "replacement"), "changed during installation")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "user edit", string(data))
}
