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
)

// outcomeGHStub answers `gh auth token` with failure (no ambient credential),
// logs every `gh pr list` call as "<repo dir> <GH_TOKEN> <query kind>", and
// fails for the repo named by the marker file while that file exists.
const outcomeGHStub = `#!/bin/sh
if [ "$1" = "auth" ]; then exit 1; fi
repo=$(basename "$PWD")
case "$*" in
*created:*) kind=opened ;;
*) kind=merged ;;
esac
printf '%s %s %s\n' "$repo" "$GH_TOKEN" "$kind" >> "$OUTCOME_GH_LOG"
if [ -f "$OUTCOME_GH_FAIL_DIR/$repo" ]; then
  echo "synthetic gh failure for $repo" >&2
  exit 1
fi
case "$repo-$kind" in
repo-a-opened) echo '[{"state":"OPEN"},{"state":"MERGED"},{"state":"CLOSED"}]' ;;
repo-a-merged) echo '[{"state":"MERGED"},{"state":"MERGED"}]' ;;
repo-b-opened) echo '[{"state":"OPEN"}]' ;;
repo-b-merged) echo '[{"state":"MERGED"}]' ;;
*) echo '[]' ;;
esac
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

// TestSessionStatsOutcomeTotalsAfterSavingToken drives the outcome request the
// UI sends once a token is saved: the real handler reads the saved token and
// the real pull-request lookup hands it to `gh` once per query for each
// repository. A failed lookup is named in the response and the next request
// recovers without a restart.
func TestSessionStatsOutcomeTotalsAfterSavingToken(t *testing.T) {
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
	failDir := filepath.Join(root, "fail")
	require.NoError(t, os.MkdirAll(failDir, 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OUTCOME_GH_LOG", logPath)
	t.Setenv("OUTCOME_GH_FAIL_DIR", failDir)

	repos := filepath.Join(root, "repos")
	repoA := outcomeRepo(t, repos, "repo-a")
	repoB := outcomeRepo(t, repos, "repo-b")

	te := setup(t)
	started := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	for id, cwd := range map[string]string{"sess-a": repoA, "sess-b": repoB} {
		te.seedSession(t, id, id, 3, func(s *db.Session) {
			s.Cwd = cwd
			s.StartedAt = &started
			s.EndedAt = &started
		})
	}
	ghCalls := func(repo string) []string {
		raw, err := os.ReadFile(logPath)
		if os.IsNotExist(err) {
			return nil
		}
		require.NoError(t, err)
		var calls []string
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			if strings.HasPrefix(line, repo+" ") {
				calls = append(calls, line)
			}
		}
		return calls
	}
	const path = "/api/v1/session-stats?since=28d" +
		"&include_git_outcomes=true&include_github_outcomes=true"
	getOutcome := func() *db.StatsOutcomeStats {
		w := te.get(t, path)
		assertStatus(t, w, 200)
		out := decode[db.SessionStats](t, w).OutcomeStats
		require.NotNil(t, out)
		return out
	}

	// No token yet: git totals load and no pull-request lookup runs.
	out := getOutcome()
	assert.Equal(t, 2, out.Commits)
	assert.Nil(t, out.PRsOpened)
	assert.Empty(t, ghCalls("repo-a"))
	assert.Empty(t, ghCalls("repo-b"))

	// Token saved while repo-b's lookup fails: repo-a's counts show, repo-b is
	// named, and both repositories were queried with the saved token.
	require.NoError(t, os.WriteFile(filepath.Join(failDir, "repo-b"), nil, 0o644))
	te.srv.SetGithubToken("synthetic-token")
	out = getOutcome()
	require.NotNil(t, out.PRsOpened)
	require.NotNil(t, out.PRsMerged)
	assert.Equal(t, 3, *out.PRsOpened)
	assert.Equal(t, 2, *out.PRsMerged)
	require.Len(t, out.Skipped, 1)
	assert.Equal(t, repoB, out.Skipped[0].Repo)
	assert.Equal(t, "pr", out.Skipped[0].Op)
	assert.Contains(t, out.Skipped[0].Reason, "synthetic gh failure for repo-b")
	assert.ElementsMatch(t, []string{
		"repo-a synthetic-token opened", "repo-a synthetic-token merged",
	}, ghCalls("repo-a"))
	assert.Equal(t,
		[]string{"repo-b synthetic-token opened"}, ghCalls("repo-b"))

	// Retry once repo-b recovers: both repositories add up and nothing is skipped.
	require.NoError(t, os.Remove(filepath.Join(failDir, "repo-b")))
	out = getOutcome()
	require.NotNil(t, out.PRsOpened)
	require.NotNil(t, out.PRsMerged)
	assert.Equal(t, 4, *out.PRsOpened)
	assert.Equal(t, 3, *out.PRsMerged)
	assert.Empty(t, out.Skipped)
	assert.Equal(t, []string{
		"repo-b synthetic-token opened",
		"repo-b synthetic-token opened",
		"repo-b synthetic-token merged",
	}, ghCalls("repo-b"))
}
