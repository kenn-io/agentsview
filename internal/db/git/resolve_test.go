package git

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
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

			gotFmt, err := ObjectFormat(t.Context(), repo)
			require.NoError(t, err)
			assert.Equal(t, tc.name, gotFmt)

			cMatch := CommitPrefixCandidate{ShortSHA: first[:7], Subject: "Fix parser bug"}
			cAbbrev40 := CommitPrefixCandidate{ShortSHA: first[:40], Subject: "Fix parser bug"}
			cFull := CommitPrefixCandidate{ShortSHA: first, Subject: "Fix parser bug"}
			cWrapped := CommitPrefixCandidate{ShortSHA: second[:10], Subject: longSubj[:32]}
			cWrongSubj := CommitPrefixCandidate{ShortSHA: first[:7], Subject: "Unrelated subject"}
			cMissing := CommitPrefixCandidate{ShortSHA: "deadbeef", Subject: "No such commit"}

			got, err := ResolveCommitPrefixes(t.Context(), repo, []CommitPrefixCandidate{cMatch, cAbbrev40, cFull, cWrapped, cWrongSubj, cMissing})
			require.NoError(t, err)
			assert.Equal(t, map[CommitPrefixCandidate]string{
				cMatch:    first,
				cAbbrev40: first,
				cFull:     first,
				cWrapped:  second,
			}, got)
		})
	}
}

func TestResolveCommitPrefixesAmbiguousFailsClosed(t *testing.T) {
	testutil.IsolateGit(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

	// Mine two distinct commit objects in memory whose 4-hex-char SHA-1 prefix
	// collides (Git's minimum abbreviated object prefix length is 4).
	type candidate struct{ body, subject, sha string }
	byPrefix := make(map[string]candidate)
	var first, second candidate
	for i := range 200000 {
		subject := fmt.Sprintf("Commit %d", i)
		body := fmt.Sprintf("tree %s\nauthor Test <test@example.com> 1700000000 +0000\ncommitter Test <test@example.com> 1700000000 +0000\n\n%s\n", emptyTree, subject)
		header := fmt.Sprintf("commit %d\x00", len(body))
		sum := sha1.Sum([]byte(header + body))
		sha := hex.EncodeToString(sum[:])
		p := sha[:4]
		if prev, ok := byPrefix[p]; ok {
			first, second = prev, candidate{body: body, subject: subject, sha: sha}
			break
		}
		byPrefix[p] = candidate{body: body, subject: subject, sha: sha}
	}
	require.NotEmpty(t, second.sha)
	dupPrefix := first.sha[:4]

	for _, c := range []candidate{first, second} {
		cmd := exec.CommandContext(t.Context(), "git", "hash-object", "-w", "-t", "commit", "--stdin")
		cmd.Dir = repo
		cmd.Stdin = strings.NewReader(c.body)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Equal(t, c.sha, strings.TrimSpace(string(out)))
	}

	// Confirm Git itself reports ambiguity for this 4-char prefix on stdout.
	checkCmd := exec.CommandContext(t.Context(), "git", "cat-file", "--batch-check=%(objectname) %(objecttype)")
	checkCmd.Dir = repo
	checkCmd.Stdin = bytes.NewBufferString(dupPrefix + "\n")
	checkOut, err := checkCmd.Output()
	require.NoError(t, err)
	require.Equal(t, dupPrefix+" ambiguous", strings.TrimSpace(string(checkOut)))

	got, err := resolveCommitPrefixes(t.Context(), repo, []CommitPrefixCandidate{
		{ShortSHA: dupPrefix, Subject: first.subject},
	}, 4)
	require.NoError(t, err)
	assert.Empty(t, got, "ambiguous prefix must fail closed")
}

func TestCommitSubjectMatches(t *testing.T) {
	assert.True(t, CommitSubjectMatches("Fix bug", "Fix bug"))
	assert.True(t, CommitSubjectMatches("Implement long commit subject line here", strings.Repeat("Implement long commit subject", 1)))
	assert.False(t, CommitSubjectMatches("Fix bug", "Short"))
	assert.False(t, CommitSubjectMatches("Fix bug", "Other bug"))
}
