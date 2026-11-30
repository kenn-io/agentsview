package git

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return strings.TrimSpace(string(out))
}

func TestResolveCommitPrefixes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		initArgs []string
		shaLen   int
	}{
		{name: "sha1", initArgs: []string{"init", "-q", "-b", "main"}, shaLen: 40},
		{name: "sha256", initArgs: []string{"init", "--object-format=sha256", "-q", "-b", "main"}, shaLen: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateGit(t)
			repo := t.TempDir()
			runGit(t, repo, tc.initArgs...)
			runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Fix parser bug")
			first := runGit(t, repo, "rev-parse", "HEAD")
			require.Len(t, first, tc.shaLen)

			longSubj := "Implement full commit SHA resolution across long wrapped terminal lines"
			runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", longSubj)
			second := runGit(t, repo, "rev-parse", "HEAD")

			cMatch := CommitPrefixCandidate{ShortSHA: first[:7], Subject: "Fix parser bug"}
			cWrapped := CommitPrefixCandidate{ShortSHA: second[:10], Subject: longSubj[:32]}
			cWrongSubj := CommitPrefixCandidate{ShortSHA: first[:7], Subject: "Unrelated subject"}
			cMissing := CommitPrefixCandidate{ShortSHA: "deadbeef", Subject: "No such commit"}

			got, err := ResolveCommitPrefixes(t.Context(), repo, []CommitPrefixCandidate{cMatch, cWrapped, cWrongSubj, cMissing})
			require.NoError(t, err)
			assert.Equal(t, map[CommitPrefixCandidate]string{
				cMatch:   first,
				cWrapped: second,
			}, got)
		})
	}
}

func TestResolveCommitPrefixesAmbiguousFailsClosed(t *testing.T) {
	testutil.IsolateGit(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	seen := make(map[string]string)
	var dupPrefix string
	for i := range 200 {
		msg := fmt.Sprintf("Commit %d", i)
		runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", msg)
		sha := runGit(t, repo, "rev-parse", "HEAD")
		p := sha[:2]
		if _, ok := seen[p]; ok {
			dupPrefix = p
			break
		}
		seen[p] = msg
	}
	require.NotEmpty(t, dupPrefix)

	got, err := resolveCommitPrefixes(t.Context(), repo, []CommitPrefixCandidate{
		{ShortSHA: dupPrefix, Subject: seen[dupPrefix]},
	}, 2)
	require.NoError(t, err)
	assert.Empty(t, got, "ambiguous prefix must fail closed")
}

func TestCommitSubjectMatches(t *testing.T) {
	assert.True(t, CommitSubjectMatches("Fix bug", "Fix bug"))
	assert.True(t, CommitSubjectMatches("Implement long commit subject line here", strings.Repeat("Implement long commit subject", 1)))
	assert.False(t, CommitSubjectMatches("Fix bug", "Short"))
	assert.False(t, CommitSubjectMatches("Fix bug", "Other bug"))
}
