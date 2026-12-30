package server_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
)

// outcomeGHStub answers `gh auth token` with failure (no ambient credential)
// and logs every `gh pr list` call as "<GH_TOKEN>", returning one open PR.
const outcomeGHStub = `#!/bin/sh
if [ "$*" = "auth token" ]; then echo enterprise-token; exit 0; fi
if [ "$1" = "auth" ]; then exit 1; fi
printf '%s\n' "$GH_TOKEN" >> "$OUTCOME_GH_LOG"
echo '[{"state":"OPEN"}]'
`

func outcomeGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s\n%s", strings.Join(args, " "), out)
}

func outcomeRepo(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	outcomeGit(t, dir, "init", "-q", "-b", "main")
	outcomeGit(t, dir, "config", "user.email", "test@example.com")
	outcomeGit(t, dir, "config", "user.name", "Test User")
	outcomeGit(t, dir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "a.txt"), []byte("one\ntwo\n"), 0o644))
	outcomeGit(t, dir, "add", "a.txt")
	outcomeGit(t, dir, "commit", "-q", "-m", "synthetic commit")
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return resolved
}

// TestSessionStatsOutcomeTotalsUseSavedToken pins the handler's token wiring:
// the saved token reaches `gh` only when the request asks for GitHub outcomes.
func TestSessionStatsOutcomeTotalsUseSavedToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script gh stub unsupported on windows")
	}
	for _, bin := range []string{"git", "sh"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available on PATH: %v", bin, err)
		}
	}
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GH_REPO", "")
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")

	binDir := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(binDir, "gh"), []byte(outcomeGHStub), 0o755))
	logPath := filepath.Join(root, "gh.log")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OUTCOME_GH_LOG", logPath)

	repo := outcomeRepo(t, filepath.Join(root, "repos"), "repo-a")
	te := setup(t)
	started := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	te.seedSession(t, "sess-a", "sess-a", 3, func(s *db.Session) {
		s.Cwd = repo
		s.StartedAt = &started
		s.EndedAt = &started
	})
	te.srv.SetGithubToken("synthetic-token")

	const base = "/api/v1/session-stats?since=28d&include_git_outcomes=true"
	getOutcome := func(query string) *analyticsdb.StatsOutcomeStats {
		w := te.get(t, base+query)
		assertStatus(t, w, 200)
		out := decode[analyticsdb.SessionStats](t, w).OutcomeStats
		require.NotNil(t, out)
		return out
	}

	out := getOutcome("")
	assert.Nil(t, out.PRsOpened)
	assert.NoFileExists(t, logPath)

	out = getOutcome("&include_github_outcomes=true")
	require.NotNil(t, out.PRsOpened)
	assert.Equal(t, 1, *out.PRsOpened)
	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "synthetic-token")

	te.srv.SetGithubToken("")
	out = getOutcome("&include_github_outcomes=true")
	require.NotNil(t, out.PRsOpened, "the lookup names no host")
	raw, err = os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "enterprise-token")
}
