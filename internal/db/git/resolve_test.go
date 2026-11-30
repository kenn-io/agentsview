package git

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
)

func gitOutput(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := gitcmd.New().Output(t.Context(), repo, args...)
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

func TestResolveCommitPrefixesSHA1AndSHA256(t *testing.T) {
	skipIfNoGit(t)
	for _, tc := range []struct {
		name      string
		format    string
		wantLen   int
		initExtra []string
	}{
		{name: "sha1", format: "sha1", wantLen: 40},
		{name: "sha256", format: "sha256", wantLen: 64, initExtra: []string{"--object-format=sha256"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			initArgs := append([]string{"init", "-q", "-b", "main"}, tc.initExtra...)
			gitRun(t, repo, nil, initArgs...)
			gitRun(t, repo, nil, "config", "user.name", "Test")
			gitRun(t, repo, nil, "config", "user.email", "test@example.com")
			gitRun(t, repo, nil, "config", "commit.gpgsign", "false")

			longSubject := "Fix parser handling for long wrapped commit subject lines across terminals"
			gitRun(t, repo, nil, "commit", "--allow-empty", "-qm", "Fix parser")
			first := gitOutput(t, repo, "rev-parse", "HEAD")
			require.Len(t, first, tc.wantLen)

			gitRun(t, repo, nil, "commit", "--allow-empty", "-qm", longSubject)
			second := gitOutput(t, repo, "rev-parse", "HEAD")
			require.Len(t, second, tc.wantLen)

			// Write a blob so we can test non-commit prefixes are ignored.
			file := filepath.Join(repo, "blob.txt")
			require.NoError(t, os.WriteFile(file, []byte("hello world\n"), 0o600))
			blobOID := gitOutput(t, repo, "hash-object", "-w", file)
			require.Len(t, blobOID, tc.wantLen)

			exact := CommitPrefixCandidate{ShortSHA: first[:7], Subject: "Fix parser"}
			wrapped := CommitPrefixCandidate{ShortSHA: second[:9], Subject: longSubject[:40]}
			wrongSubject := CommitPrefixCandidate{ShortSHA: first[:7], Subject: "Completely different"}
			missing := CommitPrefixCandidate{ShortSHA: "deadbee", Subject: "Missing"}
			nonCommit := CommitPrefixCandidate{ShortSHA: blobOID[:7], Subject: ""}
			alreadyFull := CommitPrefixCandidate{ShortSHA: first, Subject: "Fix parser"}

			got, err := ResolveCommitPrefixes(t.Context(), repo, []CommitPrefixCandidate{
				exact, wrapped, wrongSubject, missing, nonCommit, alreadyFull,
			})
			require.NoError(t, err)
			assert.Equal(t, first, got[exact])
			assert.Equal(t, second, got[wrapped])
			assert.NotContains(t, got, wrongSubject)
			assert.NotContains(t, got, missing)
			assert.NotContains(t, got, nonCommit)
			assert.NotContains(t, got, alreadyFull)
		})
	}
}

func TestResolveCommitPrefixesDanglingCommit(t *testing.T) {
	skipIfNoGit(t)
	repo := initRepo(t)
	gitRun(t, repo, nil, "commit", "--allow-empty", "-qm", "Initial")
	gitRun(t, repo, nil, "commit", "--allow-empty", "-qm", "Before amend")
	beforeAmend := gitOutput(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, nil, "commit", "--allow-empty", "--amend", "-qm", "After amend")
	afterAmend := gitOutput(t, repo, "rev-parse", "HEAD")

	c1 := CommitPrefixCandidate{ShortSHA: beforeAmend[:7], Subject: "Before amend"}
	c2 := CommitPrefixCandidate{ShortSHA: afterAmend[:7], Subject: "After amend"}
	got, err := ResolveCommitPrefixes(t.Context(), repo, []CommitPrefixCandidate{c1, c2})
	require.NoError(t, err)
	assert.Equal(t, beforeAmend, got[c1])
	assert.Equal(t, afterAmend, got[c2])
}

func TestResolveCommitPrefixesAmbiguous(t *testing.T) {
	skipIfNoGit(t)
	repo := initRepo(t)
	gitRun(t, repo, nil, "commit", "--allow-empty", "-qm", "First subject")
	first := gitOutput(t, repo, "rev-parse", "HEAD")
	tree := gitOutput(t, repo, "rev-parse", "HEAD^{tree}")
	prefix := first[:4]

	writeObject := func(objType string, payload []byte) string {
		t.Helper()
		out, stderr, err := gitcmd.New().Run(t.Context(), repo, bytes.NewReader(payload), "hash-object", "-t", objType, "-w", "--stdin")
		require.NoError(t, err, "%s", stderr)
		return strings.TrimSpace(string(out))
	}

	// Find a blob sharing the same 4-hex prefix as first.
	var blobPayload []byte
	for n := 0; ; n++ {
		data := []byte("blob-collision-" + strconv.Itoa(n))
		header := fmt.Sprintf("blob %d\x00", len(data))
		sum := sha1.Sum(append([]byte(header), data...))
		if strings.HasPrefix(hex.EncodeToString(sum[:]), prefix) {
			blobPayload = data
			break
		}
	}
	blobOID := writeObject("blob", blobPayload)
	require.True(t, strings.HasPrefix(blobOID, prefix))

	// Find a second commit with a different subject sharing the same 4-hex prefix.
	findCommit := func(subject string, startTS int) []byte {
		for ts := startTS; ; ts++ {
			body := fmt.Sprintf("tree %s\nauthor Test <test@example.com> %d +0000\ncommitter Test <test@example.com> %d +0000\n\n%s\n", tree, ts, ts, subject)
			header := fmt.Sprintf("commit %d\x00", len(body))
			sum := sha1.Sum(append([]byte(header), body...))
			if strings.HasPrefix(hex.EncodeToString(sum[:]), prefix) {
				return []byte(body)
			}
		}
	}
	second := writeObject("commit", findCommit("Second subject", 1700000000))
	require.True(t, strings.HasPrefix(second, prefix))
	require.NotEqual(t, first, second)

	// Disambiguates cleanly across blob + two commits with distinct subjects.
	c1 := CommitPrefixCandidate{ShortSHA: prefix, Subject: "First subject"}
	c2 := CommitPrefixCandidate{ShortSHA: prefix, Subject: "Second subject"}
	got, err := resolveCommitPrefixes(t.Context(), repo, []CommitPrefixCandidate{c1, c2}, 4)
	require.NoError(t, err)
	assert.Equal(t, first, got[c1])
	assert.Equal(t, second, got[c2])

	// Adding another commit with the exact same prefix AND subject must fail closed.
	duplicate := writeObject("commit", findCommit("First subject", 1800000000))
	require.True(t, strings.HasPrefix(duplicate, prefix))
	require.NotEqual(t, first, duplicate)
	got, err = resolveCommitPrefixes(t.Context(), repo, []CommitPrefixCandidate{c1, c2}, 4)
	require.NoError(t, err)
	assert.NotContains(t, got, c1, "two commits with same prefix and subject must remain unresolved")
	assert.Equal(t, second, got[c2])
}

func TestRepoOrigin(t *testing.T) {
	skipIfNoGit(t)
	t.Run("prefers origin and normalizes URL", func(t *testing.T) {
		repo := initRepo(t)
		gitRun(t, repo, nil, "remote", "add", "upstream", "https://github.com/other/repo.git")
		gitRun(t, repo, nil, "remote", "add", "origin", "git@github.com:Example-Org/App.git")
		sub := filepath.Join(repo, "sub")
		require.NoError(t, os.Mkdir(sub, 0o700))
		assert.Equal(t, "github.com/Example-Org/App", RepoOrigin(t.Context(), sub))
	})
	t.Run("single non-origin remote", func(t *testing.T) {
		repo := initRepo(t)
		gitRun(t, repo, nil, "remote", "add", "upstream", "https://user:secret@gitlab.com/team/app.git")
		assert.Equal(t, "gitlab.com/team/app", RepoOrigin(t.Context(), repo))
	})
	t.Run("no remote or file remote returns empty", func(t *testing.T) {
		repo := initRepo(t)
		assert.Empty(t, RepoOrigin(t.Context(), repo))
		gitRun(t, repo, nil, "remote", "add", "origin", "/tmp/local-bare.git")
		assert.Empty(t, RepoOrigin(t.Context(), repo))
	})
	t.Run("ambiguous non-origin remotes returns empty", func(t *testing.T) {
		repo := initRepo(t)
		gitRun(t, repo, nil, "remote", "add", "a", "https://github.com/org/one.git")
		gitRun(t, repo, nil, "remote", "add", "b", "https://github.com/org/two.git")
		assert.Empty(t, RepoOrigin(t.Context(), repo))
	})
}
