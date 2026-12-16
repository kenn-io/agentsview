package gittrailer

import (
	"os"
	"os/exec"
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

func TestInstallHookConflictsNeedManualIntegration(t *testing.T) {
	tests := []struct {
		name, hook, content string
	}{
		{name: "commit script at prepare hook", hook: "prepare-commit-msg", content: legacyHookScript},
		{name: "prepare script at commit hook", hook: "commit-msg", content: legacyPrepareScript},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := t.TempDir()
			cmd := exec.CommandContext(t.Context(), "git", "init", "--quiet", repo)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			path := filepath.Join(repo, ".git", "hooks", tt.hook)
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o755))

			err = Install(repo, "agentsview")
			require.ErrorContains(t, err, "existing Git hooks need manual integration")
			require.ErrorContains(t, err, path)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tt.content, string(data))
			other := "commit-msg"
			if tt.hook == other {
				other = "prepare-commit-msg"
			}
			_, err = os.Lstat(filepath.Join(repo, ".git", "hooks", other))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
