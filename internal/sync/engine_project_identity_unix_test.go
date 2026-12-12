//go:build !windows

package sync

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestLocalGitIdentityExactPathsAndWorktree(t *testing.T) {
	dir := t.TempDir()
	repo, spaced, linked := filepath.Join(dir, "repo"), filepath.Join(dir, "repo "), filepath.Join(dir, "linked")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init", repo)
	git("init", spaced)
	git("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	git("-C", repo, "worktree", "add", "-b", "linked", linked)
	for _, sub := range []string{"sub1", "sub2"} {
		require.NoError(t, os.Mkdir(filepath.Join(repo, sub), 0o755))
	}
	e := &Engine{machine: "machine"}
	d, ok := e.projectIdentityObservation(db.Session{ID: "spaced", Project: "project", Machine: "machine", Cwd: spaced})
	require.True(t, ok)
	assert.Equal(t, spaced, d.RootPath)
	archive := openTestDB(t)
	e.db = archive
	historical := db.Session{ID: "historical", Project: "project", Machine: "machine", Agent: "codex", Cwd: repo}
	_, err := e.upsertSessionPendingContentForWrite(t.Context(), pendingWrite{sess: parser.ParsedSession{Project: "project", Cwd: repo}}, historical)
	require.NoError(t, err)
	var exact bool
	require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, historical.ID).Scan(&exact))
	assert.False(t, exact)
	// A Codex cwd never proves the repository root, whatever sits there today.
	for _, tc := range []struct {
		path  string
		exact bool
	}{{repo, false}, {spaced, false}, {linked, false}, {filepath.Join(repo, "sub1"), false}} {
		s := db.Session{ID: tc.path, Project: "project", Machine: "machine", Agent: "codex", Cwd: tc.path}
		obs, ok := e.projectIdentityObservationForFullParse(pendingWrite{sess: parser.ParsedSession{Cwd: tc.path, StartCwd: tc.path}}, s)
		require.True(t, ok)
		assert.Equal(t, tc.exact, obs.PathExact, tc.path)
	}
}
