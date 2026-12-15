//go:build linux

package gittrailer

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewFailedHookWritePreservesOriginal(t *testing.T) {
	oldLine := `if command -v agentsview >/dev/null 2>&1; then agentsview git-trailer "$1" || :; fi`
	original := "#!/bin/sh\n" + oldLine + "\n"
	if path := os.Getenv("AGENTSVIEW_HOOK_WRITE_TEST"); path != "" {
		signal.Ignore(syscall.SIGXFSZ)
		require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{}))
		require.Error(t, Install(path, "/chosen/agentsview"))
		return
	}
	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", repo).Run())
	prepare := filepath.Join(repo, ".git", "hooks", "prepare-commit-msg")
	prepareScript := "#!/bin/sh\n" + `if command -v /chosen/agentsview >/dev/null 2>&1; then /chosen/agentsview git-trailer-prepare "$@" || :; fi` + "\n"
	require.NoError(t, os.WriteFile(prepare, []byte(prepareScript), 0o700))
	path := filepath.Join(repo, ".git", "hooks", "commit-msg")
	require.NoError(t, os.WriteFile(path, []byte(original), 0o700))
	cmd := exec.Command(os.Args[0], "-test.run=^TestReviewFailedHookWritePreservesOriginal$")
	cmd.Env = append(os.Environ(), "AGENTSVIEW_HOOK_WRITE_TEST="+repo)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
}
