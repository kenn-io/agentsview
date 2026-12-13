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

func TestRecordedRemoteIdentifiesReplacedCheckout(t *testing.T) {
	parent := t.TempDir()
	cwd := filepath.Join(parent, "checkout")
	git := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init", cwd)
	// A session records this cwd. Later the original checkout is replaced at
	// the same path, so today's .git directory describes a different repository.
	require.NoError(t, os.Rename(cwd, filepath.Join(parent, "old-checkout")))
	git("init", cwd)
	git("-C", cwd, "remote", "add", "origin", "https://example.com/new/repo.git")

	for _, remote := range []string{"https://example.com/old/repo.git"} {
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
			var gitRemote string
			require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT COALESCE(git_remote, '') FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&gitRemote))
			assert.Equal(t, remote, gitRemote)
			result, err := archive.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
			require.NoError(t, err)
			require.Len(t, result.Rows, 1)
			identity := result.Rows[0].ProjectReference.Identity
			if assert.NotNil(t, identity) {
				assert.NotEmpty(t, identity.RootKey)
				assert.NotEmpty(t, identity.RepositoryKey)
			}
		})
	}
}

func TestFullParseKeepsFoundCheckout(t *testing.T) {
	git := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	for _, tc := range []struct {
		name      string
		agent     string
		pathExact bool
		remote    string
		setup     func(t *testing.T) string
	}{
		{"nested checkout", "codex", true, "https://example.com/new/repo.git", func(t *testing.T) string {
			t.Helper()
			nested := filepath.Join(t.TempDir(), "old-repo", "subdir")
			require.NoError(t, os.MkdirAll(nested, 0o755))
			git("init", nested)
			git("-C", nested, "remote", "add", "origin", "https://example.com/new/repo.git")
			return nested
		}},
		{"claude cwd at a checkout root", "claude", true, "https://example.com/new/repo.git", func(t *testing.T) string {
			t.Helper()
			repo := filepath.Join(t.TempDir(), "repo")
			git("init", repo)
			git("-C", repo, "remote", "add", "origin", "https://example.com/new/repo.git")
			return repo
		}},
		{"no checkout found", "codex", true, "", func(t *testing.T) string {
			t.Helper()
			return t.TempDir()
		}},
		{"grok cwd without a recorded root", "grok", false, "https://example.com/new/repo.git", func(t *testing.T) string {
			t.Helper()
			repo := filepath.Join(t.TempDir(), "repo")
			git("init", repo)
			git("-C", repo, "remote", "add", "origin", "https://example.com/new/repo.git")
			return repo
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := tc.setup(t)
			archive := openTestDB(t)
			e := &Engine{db: archive, machine: "machine"}
			started := time.Now().UTC().Format(time.RFC3339)
			s := db.Session{ID: "historical", Project: "project", Machine: "machine", Agent: tc.agent, Cwd: cwd, StartedAt: &started, MessageCount: 1}
			pw := pendingWrite{sess: parser.ParsedSession{Project: "project", Cwd: cwd, StartCwd: cwd}}
			obs, ok := e.projectIdentityObservationForFullParse(pw, s)
			require.True(t, ok)
			assert.Equal(t, tc.pathExact, obs.PathExact)
			assert.Equal(t, tc.remote, obs.GitRemote, "sync keeps the remote of the checkout it finds")
			_, err := e.upsertSessionPendingContentForWrite(t.Context(), pw, s)
			require.NoError(t, err)
			var exact bool
			var remote string
			require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact, COALESCE(git_remote, '') FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact, &remote))
			assert.Equal(t, tc.pathExact, exact)
			assert.Equal(t, tc.remote, remote)
		})
	}
}
