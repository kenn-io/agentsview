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
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

func TestHistoricalCwdDoesNotProveReplacementCheckout(t *testing.T) {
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
			var gitRemote string
			require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT COALESCE(git_remote, '') FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&gitRemote))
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
				assert.NotEmpty(t, identity.RootKey)
				assert.NotEmpty(t, identity.RepositoryKey)
			}
		})
	}
}

func TestSourceCwdDoesNotProveCheckout(t *testing.T) {
	git := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	for _, tc := range []struct {
		name      string
		agent     string
		pathExact bool
		setup     func(t *testing.T) string
	}{
		{"nested cwd replaced by a new checkout", "codex", true, func(t *testing.T) string {
			t.Helper()
			nested := filepath.Join(t.TempDir(), "old-repo", "subdir")
			require.NoError(t, os.MkdirAll(nested, 0o755))
			git("init", nested)
			git("-C", nested, "remote", "add", "origin", "https://example.com/new/repo.git")
			return nested
		}},
		{"claude cwd in a checkout today", "claude", true, func(t *testing.T) string {
			t.Helper()
			repo := filepath.Join(t.TempDir(), "repo")
			git("init", repo)
			git("-C", repo, "remote", "add", "origin", "https://example.com/new/repo.git")
			return repo
		}},
		{"no checkout found", "codex", true, func(t *testing.T) string {
			t.Helper()
			return t.TempDir()
		}},
		{"grok cwd in a replacement checkout", "grok", false, func(t *testing.T) string {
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
			assert.Empty(t, obs.RepositoryPath)
			assert.Empty(t, obs.GitRemote, "today's remote is not session-time evidence")
			_, err := e.upsertSessionPendingContentForWrite(t.Context(), pw, s)
			require.NoError(t, err)
			var exact bool
			var remote string
			require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact, COALESCE(git_remote, '') FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact, &remote))
			assert.Equal(t, tc.pathExact, exact)
			assert.Empty(t, remote)
		})
	}
}

func TestBackfillKeepsReplacementCheckoutUnknown(t *testing.T) {
	cwd := t.TempDir()
	out, err := exec.CommandContext(t.Context(), "git", "init", cwd).CombinedOutput()
	require.NoError(t, err, "%s", out)
	out, err = exec.CommandContext(t.Context(), "git", "-C", cwd, "remote", "add", "origin", "https://example.com/new/repo.git").CombinedOutput()
	require.NoError(t, err, "%s", out)
	for _, agent := range []string{"claude", "codex"} {
		e := &Engine{db: openTestDB(t), machine: "machine"}
		obs := e.projectIdentityObservationForBackfill(db.Session{ID: agent, Project: "project", Machine: "machine", Agent: agent, Cwd: cwd, GitBranch: "archived"})
		assert.Empty(t, obs.GitRemote)
		assert.Empty(t, obs.RepositoryPath)
		assert.Empty(t, obs.WorktreeRootPath)
		assert.Equal(t, "archived", obs.GitBranch)
		assert.False(t, obs.PathExact)
	}
}

func TestUnsupportedProviderCheckoutIsUnverified(t *testing.T) {
	cwd := t.TempDir()
	archive := openTestDB(t)
	e := &Engine{db: archive, machine: "machine"}
	s := db.Session{ID: "unsupported", Project: "project", Machine: "machine", Agent: "grok", Cwd: cwd}
	pw := pendingWrite{sess: parser.ParsedSession{Project: "project", Cwd: cwd}}
	obs, ok := e.projectIdentityObservationForFullParse(pw, s)
	require.True(t, ok)
	assert.False(t, obs.PathExact)
}

func TestGrokRecordedRootRemovesReplacementRemoteOnReparse(t *testing.T) {
	cwd := t.TempDir()
	out, err := exec.CommandContext(t.Context(), "git", "init", cwd).CombinedOutput()
	require.NoError(t, err, "%s", out)
	out, err = exec.CommandContext(t.Context(), "git", "-C", cwd, "remote", "add", "origin", "https://example.com/replacement.git").CombinedOutput()
	require.NoError(t, err, "%s", out)
	archive := openTestDB(t)
	e := &Engine{db: archive, machine: "machine"}
	started := time.Now().UTC().Format(time.RFC3339)
	s := db.Session{ID: "grok:legacy", Project: "project", Machine: "machine", Agent: "grok", Cwd: cwd, StartedAt: &started, MessageCount: 1}
	old := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: cwd, RepositoryPath: cwd, WorktreeRootPath: cwd, WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/replacement.git", GitRemoteName: "origin", ObservedAt: time.Now()}
	require.NoError(t, archive.UpsertSessionWithProjectIdentity(t.Context(), s, old, s.Project))
	pw := pendingWrite{sess: parser.ParsedSession{Project: s.Project, Cwd: cwd, SourceRootPath: cwd}}
	_, err = e.upsertSessionPendingContentForWrite(t.Context(), pw, s)
	require.NoError(t, err)
	var remote, repository string
	var exact bool
	require.NoError(t, archive.Reader().QueryRowContext(t.Context(), `SELECT git_remote, repository_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&remote, &repository, &exact))
	assert.Empty(t, remote)
	assert.Equal(t, cwd, repository)
	assert.True(t, exact)
}
