package gittrailer

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewForeignHookPreserved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hook")
	line := `if command -v agentsview >/dev/null 2>&1; then agentsview git-trailer-prepare "$@" || :; fi`
	content := "#!/bin/sh\ncat <<'END'\n" + line + "\nEND\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o700))
	script := "#!/bin/sh\n" + line + "\n"
	state, _, _, err := existingHook(path, script, line)
	require.NoError(t, err)
	assert.Equal(t, hookOther, state)
}

func TestReviewOwnedHookKeepsPermissions(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, exec.Command("git", "init", dir).Run())
	require.NoError(t, Install(dir, "/chosen/agentsview"))
	path := filepath.Join(dir, ".git", "hooks", "commit-msg")
	require.NoError(t, os.Chmod(path, 0o700))
	require.NoError(t, Install(dir, "/chosen/agentsview"))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}
