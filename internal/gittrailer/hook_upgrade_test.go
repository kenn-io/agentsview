package gittrailer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInstallHooksRestoresLegacyAfterFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "prepare-commit-msg")
	require.NoError(t, os.WriteFile(path, []byte(legacyPrepareScript), 0o755))
	hooks := []hookSpec{
		{path: path, legacy: legacyPrepareScript, script: "new prepare", state: hookLegacy, executable: true},
		{path: filepath.Join(dir, "missing", "commit-msg"), legacy: legacyHookScript, script: "new commit", state: hookLegacy},
	}

	require.Error(t, installHooks(hooks))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, legacyPrepareScript, string(data))
}

func TestReplaceHookPreservesChangedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hook")
	require.NoError(t, os.WriteFile(path, []byte("edited hook"), 0o755))

	require.Error(t, replaceHook(path, legacyPrepareScript, "new hook", 0o755))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "edited hook", string(data))
}
