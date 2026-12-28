//go:build unix

package sshremote

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/shellquote"
	syncpkg "go.kenn.io/agentsview/internal/sync"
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
) (map[string]db.RemoteOriginSessionIdentity, bool, error) {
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
	codexSnapshot := env.snapshotOf(t, codex)
	assert.Equal(t, "recorded-branch", codexSnapshot.GitBranch)
	assert.Equal(t, repo, codexSnapshot.RepositoryPath)
	assert.Equal(t, export.WorktreeLinked, codexSnapshot.WorktreeRelationship)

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

func TestSSHSourceResolvesDeletedDirectories(t *testing.T) {
	testutil.IsolateGit(t)
	env := newSourceEnv(t)
	home := env.ssh.Home
	repo := widgetsRepo(t, home)
	alive := t3Worktree(t, home, repo, "t3-alive")
	lost := t3Worktree(t, home, repo, "t3-lost")
	require.NoError(t, os.RemoveAll(lost)) // still listed by the repository
	nested := filepath.Join(repo, ".claude", "worktrees", "nested")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "nested", nested)
	require.NoError(t, os.RemoveAll(filepath.Join(repo, ".claude")))
	// Listed under this name, but for a folder elsewhere.
	elsewhere := filepath.Join(home, "elsewhere", "t3-namesake")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "namesake", elsewhere)
	namesake := filepath.Join(filepath.Dir(alive), "t3-namesake")
	bare := filepath.Join(filepath.Dir(repo), "widgets.git") // beside the normal checkout
	gitIn(t, home, "clone", "-q", "--bare", repo, bare)
	gitIn(t, bare, "remote", "set-url", "origin", widgetsRemote)
	bareAlive := filepath.Join(home, "bare", "bare-alive")
	gitIn(t, bare, "worktree", "add", "-q", "-b", "bare-alive", bareAlive)
	unlisted := t3Worktree(t, home, repo, "t3-unlisted")
	gitIn(t, repo, "worktree", "remove", unlisted)

	for _, tt := range []struct {
		name, cwd, project, repository, root, branch string
		relationship                                 export.WorktreeRelationship
	}{
		{"folder of a live worktree", filepath.Join(alive, "build", "tmp"), "widgets", repo, alive, "t3-alive", export.WorktreeLinked},
		{"folder of the main checkout", filepath.Join(repo, "build"), "widgets", repo, repo, "main", export.WorktreeMain},
		{"listed worktree", lost, "widgets", repo, lost, "", export.WorktreeLinked},
		{"folder of a listed worktree", filepath.Join(lost, "cmd", "tool"), "widgets", repo, lost, "", export.WorktreeLinked},
		{"listed worktree inside its repository", filepath.Join(nested, "cmd"), "widgets", repo, nested, "", export.WorktreeLinked},
		{"folder of a live worktree of a bare repository", filepath.Join(bareAlive, "build", "tmp"), "widgets", bare, bareAlive, "bare-alive", export.WorktreeLinked},
		{"namesake of a listed worktree", namesake, "t3_namesake", "", "", "", export.WorktreeUnknown},
		// Its neighbors belong to widgets, but nothing shows that it did.
		{"unlisted worktree", unlisted, "t3_unlisted", "", "", "", export.WorktreeUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(home, ".claude", "projects", "deleted", strings.ReplaceAll(tt.name, " ", "-")+".jsonl")
			writeClaudeSessionIn(t, path, tt.cwd, "fix the login page")
			_, err := env.run(t, env.source())
			require.NoError(t, err)
			session := env.sessionAt(t, path)
			assert.Equal(t, tt.project, session.Project)
			snapshot := env.snapshotOf(t, session)
			assert.Equal(t, tt.repository, snapshot.RepositoryPath)
			assert.Equal(t, tt.relationship, snapshot.WorktreeRelationship)
			assert.Equal(t, tt.branch, snapshot.GitBranch)
			if tt.repository == "" {
				assert.Empty(t, snapshot.GitRemote)
				return
			}
			assert.Equal(t, widgetsRemote, snapshot.GitRemote)
			assert.Equal(t, tt.root, snapshot.WorktreeRootPath)
			assert.Equal(t, filepath.Base(tt.root), snapshot.WorktreeName)
		})
	}
}

// A deleted folder's surroundings can hold repositories it never belonged to.
func TestSSHSourceIgnoresUnrelatedSurroundingRepositories(t *testing.T) {
	testutil.IsolateGit(t)
	env := newSourceEnv(t)
	home := env.ssh.Home
	gitIn(t, home, "init", "-q", "-b", "main")
	gitIn(t, home, "remote", "add", "origin", "https://example.com/acme/dotfiles.git")
	repo := widgetsRepo(t, home)
	removed := t3Worktree(t, home, repo, "t3-removed")
	gitIn(t, repo, "worktree", "remove", removed)

	other := filepath.Join(home, "code", "gadgets")
	gitIn(t, home, "clone", "-q", repo, other)
	trees := filepath.Join(repo, "trees")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "mine", filepath.Join(trees, "mine"))
	gitIn(t, other, "worktree", "add", "-q", "-b", "theirs", filepath.Join(trees, "theirs"))
	require.NoError(t, os.RemoveAll(filepath.Join(trees, "mine")))

	projects := filepath.Join(home, ".claude", "projects", "deleted")
	inHome, besideOther := filepath.Join(projects, "home.jsonl"), filepath.Join(projects, "other.jsonl")
	writeClaudeSessionIn(t, inHome, removed, "fix the login page")
	writeClaudeSessionIn(t, besideOther, filepath.Join(trees, "mine"), "fix the login page")
	_, err := env.run(t, env.source())
	require.NoError(t, err)

	session := env.sessionAt(t, inHome)
	assert.Equal(t, "t3_removed", session.Project)
	assert.Empty(t, env.snapshotOf(t, session).RepositoryPath)
	assert.Empty(t, env.snapshotOf(t, session).GitRemote)
	session = env.sessionAt(t, besideOther)
	assert.Equal(t, "widgets", session.Project)
	assert.Equal(t, repo, env.snapshotOf(t, session).RepositoryPath)
}

func TestSSHSourceSkipsLookupOnOlderRemote(t *testing.T) {
	testutil.IsolateGit(t)
	env := newSourceEnv(t)
	tools := remoteToolDir(t)
	t.Setenv("FAKE_SSH_PATH", tools)
	// An installed release that speaks the same protocol without the lookup.
	writeExecutable(t, tools, "agentsview", fmt.Sprintf(`#!/bin/sh
echo "$*" >> "$HOME/operations"
case "$1 $2" in
"version ") echo "agentsview v0.53.0 (commit 0123abc, built 2026-01-01T00:00:00Z)" ;;
"remote-sync probe") printf '{"version":"0.53.0","protocol_version":%%d}\n' %d ;;
*) exec %s "$@" ;;
esac
`, remotesync.ProtocolVersion, shellquote.POSIX(os.Args[0])))
	repo := widgetsRepo(t, env.ssh.Home)
	worktree := t3Worktree(t, env.ssh.Home, repo, "t3-old")
	path := filepath.Join(env.ssh.Home, ".claude", "projects", "worktree", "wt.jsonl")
	writeClaudeSessionIn(t, path, worktree, "fix the login page")

	_, err := env.run(t, env.source())
	require.NoError(t, err)
	assert.Equal(t, "t3_old", env.sessionAt(t, path).Project)
	operations, err := os.ReadFile(filepath.Join(env.ssh.Home, "operations"))
	require.NoError(t, err)
	assert.Contains(t, string(operations), "--op targets")
	assert.NotContains(t, string(operations), string(OpDirectoryIdentities))

	// Upgrading the remote is enough to correct the session.
	require.NoError(t, os.Remove(filepath.Join(tools, "agentsview")))
	_, err = env.run(t, env.source())
	require.NoError(t, err)
	assert.Equal(t, "widgets", env.sessionAt(t, path).Project)
}

func (e sourceEnv) rebuild(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	engine := syncpkg.NewEngine(ctx, e.database, syncpkg.EngineConfig{Machine: "local"})
	defer engine.Close()
	stats, err := engine.SyncThenRunWithRebuild(ctx, true, nil,
		func() (syncpkg.RebuildOptions, syncpkg.RebuildCleanup, error) {
			prepared, err := remotesync.PrepareRemoteSyncs(ctx, []remotesync.RemoteSync{{
				Host: sourceTestHost, DataDir: e.dataDir, DB: e.database, Source: e.source(), Full: true,
			}})
			if err != nil {
				return syncpkg.RebuildOptions{}, nil, err
			}
			options, release, err := prepared.BorrowRebuildOptions(ctx)
			return options, rebuildLease{prepared, release}, err
		}, nil, func(_, rebuilt bool) error {
			assert.True(t, rebuilt)
			return nil
		})
	require.NoError(t, err)
	require.False(t, stats.Aborted, "%+v", stats)
}

type rebuildLease struct {
	*remotesync.PreparedRemoteSyncs
	release func()
}

func (l rebuildLease) Close() error {
	l.release()
	return l.PreparedRemoteSyncs.Close()
}

func TestSSHSourceNamesProjectsInFullRebuild(t *testing.T) {
	testutil.IsolateGit(t)
	env := newSourceEnv(t)
	repo := widgetsRepo(t, env.ssh.Home)
	gitIn(t, repo, "remote", "remove", "origin")
	worktree := t3Worktree(t, env.ssh.Home, repo, "t3-rebuild")
	path := filepath.Join(env.ssh.Home, ".claude", "projects", "worktree", "wt.jsonl")
	writeClaudeSessionIn(t, path, worktree, "fix the login page")
	// Codex records a remote URL, which outranks an older path in a rebuild.
	codexPath := writeCodexSessionIn(t, filepath.Join(env.ssh.Home, ".codex"), filepath.Join(worktree, "cmd"), widgetsRemote)
	require.NoError(t, os.MkdirAll(filepath.Join(worktree, "cmd"), 0o755))

	env.rebuild(t)
	session := env.sessionAt(t, path)
	assert.Equal(t, "widgets", session.Project)
	assert.Equal(t, repo, env.snapshotOf(t, session).RepositoryPath)

	// With the worktree gone, only the archive still knows its repository.
	gitIn(t, repo, "worktree", "remove", worktree)
	env.rebuild(t)
	for _, path := range []string{path, codexPath} {
		session = env.sessionAt(t, path)
		assert.Equal(t, "widgets", session.Project, path)
		snapshot := env.snapshotOf(t, session)
		assert.Equal(t, repo, snapshot.RepositoryPath, path)
		assert.Equal(t, export.WorktreeLinked, snapshot.WorktreeRelationship, path)
	}
	// Exports and replica pushes read the folders, not the sessions.
	folders, err := env.database.ListProjectIdentityObservations(t.Context(), []string{"widgets"})
	require.NoError(t, err)
	require.NotEmpty(t, folders)
	for _, folder := range folders {
		assert.Equal(t, worktree, folder.RootPath)
		assert.Equal(t, repo, folder.RepositoryPath)
		assert.Equal(t, export.WorktreeLinked, folder.WorktreeRelationship)
	}
}

func TestSSHSourceRebuildUsesCurrentRunLabel(t *testing.T) {
	for name, recorded := range map[string]string{"recorded remote": widgetsRemote, "no recorded remote": ""} {
		t.Run(name, func(t *testing.T) { testRebuildUsesCurrentRunLabel(t, recorded) })
	}
}

func testRebuildUsesCurrentRunLabel(t *testing.T, recorded string) {
	testutil.IsolateGit(t)
	env := newSourceEnv(t)
	worktree := t3Worktree(t, env.ssh.Home, widgetsRepo(t, env.ssh.Home), "t3-label")
	runHome := filepath.Join(env.ssh.Home, ".codex", "sessions", "runs", "case", ".codex-run-v1-test")
	path := writeCodexSessionIn(t, runHome, worktree, recorded)
	label := filepath.Join(runHome, parser.CodexRunMetadataFilename)
	for _, name := range []string{"old-label", "new-label"} {
		writeRemoteFile(t, label, `{"label":"`+name+`"}`)
		env.rebuild(t)
		assert.Equal(t, name, env.sessionAt(t, path).Project)
	}
}

func writeCodexSessionIn(t *testing.T, codexHome, cwd, recordedRemote string) string {
	t.Helper()
	const id = "0198c0de-0000-7000-8000-00000000c0df"
	path := filepath.Join(codexHome, "sessions", "2026", "12", "01", "rollout-2026-12-01T10-00-00-"+id+".jsonl")
	fields := map[string]any{}
	if recordedRemote != "" {
		fields["git"] = map[string]any{"repository_url": recordedRemote}
	}
	writeRemoteFile(t, path, testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaWithFieldsJSON(id, cwd, "codex_cli_rs", "2026-12-01T10:00:00Z", fields),
		testjsonl.CodexMsgJSON("user", "fix the login page", "2026-12-01T10:00:01Z"),
	))
	return path
}

func writeRemoteFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}
