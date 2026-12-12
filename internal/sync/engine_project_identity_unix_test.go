//go:build !windows

package sync

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

func TestProjectIdentityPathEvidence(t *testing.T) {
	e := &Engine{machine: "machine"}
	s := db.Session{ID: "session", Project: "project", Machine: "machine", Cwd: t.TempDir()}
	for _, retry := range []bool{false, true} {
		pw := pendingWrite{needsRetry: retry, sess: parser.ParsedSession{Cwd: s.Cwd}}
		obs, ok := e.projectIdentityObservationForFullParse(pw, s)
		require.True(t, ok)
		assert.False(t, obs.PathExact)
		encoded, err := json.Marshal(obs)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), "PathExact")
		obs, ok = e.projectIdentityObservationForWrite(pw, s)
		require.True(t, ok)
		assert.False(t, obs.PathExact)
	}
	_, ok := e.projectIdentityObservationForFullParse(pendingWrite{sourceIdentityUnverified: true}, s)
	assert.False(t, ok)
}

func TestLocalGitIdentityExactPathsAndWorktree(t *testing.T) {
	dir := t.TempDir()
	repo, spaced, linked := filepath.Join(dir, "repo"), filepath.Join(dir, "repo "), filepath.Join(dir, "linked")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init", repo)
	git("init", spaced)
	git("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	git("-C", repo, "worktree", "add", "-b", "linked", linked)
	for _, sub := range []string{"sub1", "sub2"} {
		require.NoError(t, os.Mkdir(filepath.Join(repo, sub), 0755))
	}
	e := &Engine{machine: "machine"}
	ref := func(cwd string) (export.ProjectIdentityObservation, export.ProjectReference) {
		t.Helper()
		obs, ok := e.projectIdentityObservation(db.Session{ID: cwd, Project: "project", Machine: "machine", Cwd: cwd})
		require.True(t, ok)
		require.NotEmpty(t, obs.RootPath)
		r := export.ResolveProjectReferenceFromObservation(obs, export.IdentityScope{ArchiveID: "archive", ArchiveSalt: "salt"})
		require.NotNil(t, r.Identity)
		return obs, r
	}
	_, a := ref(repo)
	d, b := ref(spaced)
	assert.Equal(t, spaced, d.RootPath)
	assert.NotEqual(t, a.Identity.RepositoryKey, b.Identity.RepositoryKey)
	_, s1 := ref(filepath.Join(repo, "sub1"))
	_, s2 := ref(filepath.Join(repo, "sub2"))
	assert.Equal(t, s1.Identity.RootKey, s2.Identity.RootKey)
	obs, ok := e.projectIdentityObservationForFullParse(pendingWrite{}, db.Session{ID: "historical", Project: "project", Machine: "machine", Cwd: repo})
	require.True(t, ok)
	assert.False(t, obs.PathExact)
	archive := openTestDB(t)
	e.db = archive
	historical := db.Session{ID: "historical", Project: "project", Machine: "machine", Agent: "codex", Cwd: repo}
	_, err := e.upsertSessionPendingContentForWrite(t.Context(), pendingWrite{sess: parser.ParsedSession{Project: "project", Cwd: repo}}, historical)
	require.NoError(t, err)
	var exact bool
	require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, historical.ID).Scan(&exact))
	assert.False(t, exact)
	for _, tc := range []struct {
		path  string
		exact bool
	}{{repo, true}, {spaced, true}, {linked, false}, {filepath.Join(repo, "sub1"), false}} {
		s := db.Session{ID: tc.path, Project: "project", Machine: "machine", Agent: "codex", Cwd: tc.path}
		obs, ok := e.projectIdentityObservationForFullParse(pendingWrite{sess: parser.ParsedSession{Cwd: tc.path, StartCwd: tc.path}}, s)
		require.True(t, ok)
		assert.Equal(t, tc.exact, obs.PathExact, tc.path)
	}
	_, w := ref(linked)
	assert.Equal(t, a.Identity.RepositoryKey, w.Identity.RepositoryKey)
	assert.Equal(t, a.Identity.Key, w.Identity.Key)
	assert.NotEqual(t, a.Identity.RootKey, w.Identity.RootKey)
	e = &Engine{machine: "machine"}
	for _, p := range []string{repo, spaced} {
		git("-C", p, "remote", "add", "origin", "https://example.com/org/repo.git")
	}
	_, a = ref(repo)
	_, b = ref(spaced)
	assert.Equal(t, a.Identity.RepositoryKey, b.Identity.RepositoryKey)
}
