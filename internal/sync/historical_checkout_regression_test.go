//go:build !windows

package sync

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestHistoricalCwdDoesNotProveReplacementCheckout(t *testing.T) {
	parent := t.TempDir()
	cwd := filepath.Join(parent, "checkout")
	git := func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init", cwd)
	// A session records this cwd. Later the original checkout is replaced at
	// the same path, so today's .git directory describes a different repository.
	require.NoError(t, os.Rename(cwd, filepath.Join(parent, "old-checkout")))
	git("init", cwd)
	git("-C", cwd, "remote", "add", "origin", "https://example.com/new/repo.git")

	for _, remote := range []string{"", "https://example.com/old/repo.git"} {
		t.Run(remote, func(t *testing.T) {
			archive := openTestDB(t)
			e := &Engine{db: archive, machine: "machine"}
			started := time.Now().UTC().Format(time.RFC3339)
			s := db.Session{ID: "historical", Project: "project", Machine: "machine", Agent: "codex", Cwd: cwd, StartedAt: &started, MessageCount: 1}
			pw := pendingWrite{sess: parser.ParsedSession{Project: "project", Cwd: cwd, GitRemote: remote}}
			_, err := e.upsertSessionPendingContentForWrite(t.Context(), pw, s)
			require.NoError(t, err)
			var recordedCwd string
			require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT cwd FROM sessions WHERE id = ?`, s.ID).Scan(&recordedCwd))
			assert.Equal(t, cwd, recordedCwd)
			var exact bool
			var gitRemote string
			require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact, COALESCE(git_remote, '') FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact, &gitRemote))
			assert.False(t, exact, "a recorded cwd cannot verify the checkout now at that path")
			if remote != "" {
				assert.Equal(t, remote, gitRemote)
			}
			result, err := archive.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
			require.NoError(t, err)
			require.Len(t, result.Rows, 1)
			identity := result.Rows[0].ProjectReference.Identity
			if remote == "" {
				assert.Nil(t, identity, "the replacement repository cannot identify the historical session")
			} else if assert.NotNil(t, identity) {
				assert.Empty(t, identity.RootKey)
				assert.NotEmpty(t, identity.RepositoryKey)
			}
		})
	}
}
