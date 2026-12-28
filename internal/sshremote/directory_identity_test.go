//go:build unix

package sshremote

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

const widgetsRemote = "https://example.com/acme/widgets.git"

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{
		"-c", "user.name=Test User", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false",
	}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

// widgetsRepo creates a repository named widgets in the remote home.
func widgetsRepo(t *testing.T, home string) string {
	t.Helper()
	repo := filepath.Join(home, "code", "widgets")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "initial")
	gitIn(t, repo, "remote", "add", "origin", widgetsRemote)
	return repo
}

// t3Worktree adds a linked worktree where T3 Code puts them.
func t3Worktree(t *testing.T, home, repo, name string) string {
	t.Helper()
	path := filepath.Join(home, ".t3", "worktrees", "widgets", name)
	gitIn(t, repo, "worktree", "add", "-q", "-b", name, path)
	return path
}

func writeClaudeSessionIn(t *testing.T, path, cwd string, prompts ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	builder := testjsonl.NewSessionBuilder()
	for _, prompt := range prompts {
		builder.AddClaudeUser("2026-12-01T10:00:00Z", prompt, cwd)
	}
	require.NoError(t, os.WriteFile(path, []byte(builder.String()), 0o644))
}

func (e sourceEnv) snapshotOf(t *testing.T, session db.Session) export.ProjectIdentityObservation {
	t.Helper()
	snapshots, err := e.database.ListSessionProjectIdentitySnapshotsByID(t.Context(), []string{session.ID})
	require.NoError(t, err)
	require.Contains(t, snapshots, session.ID)
	return snapshots[session.ID]
}

// lookupCounter counts the directory lookups sent to the remote.
type lookupCounter struct {
	*Source
	asked [][]string
}

func (s *lookupCounter) DirectoryIdentities(
	ctx context.Context, dirs []string,
) (map[string]db.RemoteOriginSessionIdentity, error) {
	s.asked = append(s.asked, dirs)
	return s.Source.DirectoryIdentities(ctx, dirs)
}

func TestSSHSourceNamesProjectsAfterRemoteRepositories(t *testing.T) {
	testutil.IsolateGit(t)
	env := newSourceEnv(t)
	repo := widgetsRepo(t, env.ssh.Home)
	worktree := t3Worktree(t, env.ssh.Home, repo, "t3-0a1b2c3d-0123456789abcdef")
	subdir := filepath.Join(worktree, "cmd")
	require.NoError(t, os.MkdirAll(subdir, 0o755))
	plain := filepath.Join(env.ssh.Home, "notes")
	require.NoError(t, os.MkdirAll(plain, 0o755))

	projects := filepath.Join(env.ssh.Home, ".claude", "projects")
	worktreeSession := filepath.Join(projects, "worktree", "wt.jsonl")
	plainSession := filepath.Join(projects, "plain", "notes.jsonl")
	codexID := "0198c0de-0000-7000-8000-00000000c0de"
	codexSession := filepath.Join(env.ssh.Home, ".codex", "sessions", "2026", "12", "01",
		"rollout-2026-12-01T10-00-00-"+codexID+".jsonl")
	writeClaudeSessionIn(t, worktreeSession, subdir, "fix the login page")
	writeClaudeSessionIn(t, plainSession, plain, "write notes")
	// Codex records the remote URL itself, which does not name the project.
	writeRemoteFile(t, codexSession, testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaWithFieldsJSON(codexID, worktree, "codex_cli_rs", "2026-12-01T10:00:00Z",
			map[string]any{"git": map[string]any{"repository_url": widgetsRemote, "branch": "recorded-branch"}}),
		testjsonl.CodexMsgJSON("user", "fix the login page", "2026-12-01T10:00:01Z"),
	))

	source := &lookupCounter{Source: env.source()}
	stats, err := env.run(t, source)
	require.NoError(t, err)
	assert.True(t, stats.ArchiveChanged)

	claude := env.sessionAt(t, worktreeSession)
	assert.Equal(t, "widgets", claude.Project)
	snapshot := env.snapshotOf(t, claude)
	assert.Equal(t, widgetsRemote, snapshot.GitRemote)
	assert.Equal(t, repo, snapshot.RepositoryPath)
	assert.Equal(t, worktree, snapshot.WorktreeRootPath)
	assert.Equal(t, export.WorktreeLinked, snapshot.WorktreeRelationship)

	codex := env.sessionAt(t, codexSession)
	assert.Equal(t, "widgets", codex.Project)
	assert.Equal(t, "recorded-branch", env.snapshotOf(t, codex).GitBranch)

	assert.Equal(t, "notes", env.sessionAt(t, plainSession).Project)
	require.Len(t, source.asked, 1)

	// The folder without a repository is not asked for on every sync.
	stats, err = env.run(t, source)
	require.NoError(t, err)
	assert.False(t, stats.ArchiveChanged)
	assert.Len(t, source.asked, 1)

	// A session keeps its repository when it grows after the worktree is gone.
	gitIn(t, repo, "worktree", "remove", "--force", worktree)
	writeClaudeSessionIn(t, worktreeSession, subdir, "fix the login page", "and the logout page")
	_, err = env.run(t, source)
	require.NoError(t, err)
	claude = env.sessionAt(t, worktreeSession)
	assert.Equal(t, 2, claude.MessageCount)
	assert.Equal(t, "widgets", claude.Project)
	assert.Equal(t, repo, env.snapshotOf(t, claude).RepositoryPath)
	assert.Len(t, source.asked, 1)
}

// withoutLookup is a source that cannot look up directories, like the
// collector before it could.
type withoutLookup struct{ remotesync.Source }

func TestSSHSourceCorrectsProjectsImportedWithoutRepositories(t *testing.T) {
	testutil.IsolateGit(t)
	env := newSourceEnv(t)
	repo := widgetsRepo(t, env.ssh.Home)
	const leaf = "t3-0a1b2c3d-0123456789abcdef"
	worktree := t3Worktree(t, env.ssh.Home, repo, leaf)
	path := filepath.Join(env.ssh.Home, ".claude", "projects", "worktree", "wt.jsonl")
	writeClaudeSessionIn(t, path, worktree, "fix the login page")

	_, err := env.run(t, withoutLookup{env.source()})
	require.NoError(t, err)
	require.Equal(t, strings.ReplaceAll(leaf, "-", "_"), env.sessionAt(t, path).Project)

	stats, err := env.run(t, env.source())
	require.NoError(t, err)
	assert.True(t, stats.ArchiveChanged)
	assert.Equal(t, "widgets", env.sessionAt(t, path).Project)
}

func TestSSHSourceResolvesDeletedWorktreeThroughSibling(t *testing.T) {
	testutil.IsolateGit(t)
	env := newSourceEnv(t)
	repo := widgetsRepo(t, env.ssh.Home)
	deleted := t3Worktree(t, env.ssh.Home, repo, "t3-0a1b2c3d-0123456789abcdef")
	t3Worktree(t, env.ssh.Home, repo, "t3-4e5f6071-fedcba9876543210")
	gitIn(t, repo, "worktree", "remove", deleted)
	path := filepath.Join(env.ssh.Home, ".claude", "projects", "worktree", "wt.jsonl")
	writeClaudeSessionIn(t, path, deleted, "fix the login page")

	_, err := env.run(t, env.source())
	require.NoError(t, err)
	session := env.sessionAt(t, path)
	assert.Equal(t, "widgets", session.Project)
	snapshot := env.snapshotOf(t, session)
	assert.Equal(t, widgetsRemote, snapshot.GitRemote)
	assert.Equal(t, repo, snapshot.RepositoryPath)
	assert.Equal(t, deleted, snapshot.WorktreeRootPath)
	assert.Empty(t, snapshot.GitBranch, "the main checkout's branch is not the deleted worktree's")
}

func writeRemoteFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}
