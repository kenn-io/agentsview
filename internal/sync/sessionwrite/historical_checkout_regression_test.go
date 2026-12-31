package sessionwrite

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestFullParseKeepsFoundCheckout(t *testing.T) {
	git := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	for _, tc := range []struct {
		name, agent, remote, recordedRemote string
		pathExact                           bool
		setup                               func(t *testing.T) string
	}{
		{"nested checkout", "codex", "https://example.com/new/repo.git", "", true, func(t *testing.T) string {
			t.Helper()
			repo := filepath.Join(t.TempDir(), "old-repo")
			nested := filepath.Join(repo, "subdir")
			require.NoError(t, os.MkdirAll(nested, 0o755))
			git("init", repo)
			git("-C", repo, "remote", "add", "origin", "https://example.com/new/repo.git")
			return nested
		}},
		{"claude cwd at a checkout root", "claude", "https://example.com/new/repo.git", "", true, func(t *testing.T) string {
			t.Helper()
			repo := filepath.Join(t.TempDir(), "repo")
			git("init", repo)
			git("-C", repo, "remote", "add", "origin", "https://example.com/new/repo.git")
			return repo
		}},
		{"grok cwd without a recorded root", "grok", "https://example.com/new/repo.git", "", false, func(t *testing.T) string {
			t.Helper()
			repo := filepath.Join(t.TempDir(), "repo")
			git("init", repo)
			git("-C", repo, "remote", "add", "origin", "https://example.com/new/repo.git")
			return repo
		}},
		{"recorded remote overrides checkout", "codex", "https://example.com/old/repo.git", "https://example.com/old/repo.git", true, func(t *testing.T) string {
			t.Helper()
			repo := filepath.Join(t.TempDir(), "repo")
			git("init", repo)
			git("-C", repo, "remote", "add", "origin", "https://example.com/new/repo.git")
			return repo
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, err := filepath.EvalSymlinks(tc.setup(t))
			require.NoError(t, err)
			archive := dbtest.OpenTestDB(t)
			e := newTestWriter(t, archive, &Writer{Machine: "machine"})
			pw := PendingWrite{Sess: parser.ParsedSession{
				ID: "historical", Agent: parser.AgentType(tc.agent), Machine: "machine", Project: "project",
				Cwd: cwd, StartCwd: cwd, GitRemote: tc.recordedRemote, StartedAt: time.Now().UTC(), MessageCount: 1,
			}}
			require.NoError(t, e.writeSessionFull(pw))
			var exact bool
			var remote string
			require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact, COALESCE(git_remote, '') FROM session_project_identity_snapshots WHERE session_id = ?`, pw.Sess.ID).Scan(&exact, &remote))
			assert.Equal(t, tc.pathExact, exact)
			assert.Equal(t, tc.remote, remote)
		})
	}
}
