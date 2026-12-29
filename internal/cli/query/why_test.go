package query

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestWhyRemoteArchive(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("remote-token\n"), 0o600))
	const fullSHA = "abc1234567890123456789012345678901234567"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer remote-token", r.Header.Get("Authorization"))
		if r.URL.Path == "/api/v1/version" {
			clitest.WriteJSONResponse(w, `{"version":"test","api_version":35}`)
			return
		}
		var body struct {
			SHAs   []string `json:"shas"`
			Origin string   `json:"origin"`
		}
		assert.NoError(t, json.UnmarshalRead(r.Body, &body))
		assert.Equal(t, []string{"abc1234"}, body.SHAs)
		assert.Equal(t, "https://github.com/example/app.git", body.Origin)
		clitest.WriteJSONResponse(w, `{"commits":[{"sha":"abc1234","links":[{"session_id":"remote-session","sha":"`+fullSHA+`","branch":"main","subject":"Remote change","repository":"/work/example","origin":"github.com/example/app","message_ordinal":1,"call_index":0,"tool_use_id":"remote-commit","committed_at":"2026-01-02T03:04:05Z","source":"transcript","missing":false,"ambiguous":false,"turn":{"ordinal":0,"text":"Make the remote change"}}]}]}`)
	}))
	t.Cleanup(server.Close)
	out, err := clitest.ExecuteCommand(newRootCommand(), "why", "--commit", "abc1234", "--origin", "https://github.com/example/app.git", "--server", server.URL, "--server-token-file", tokenFile, "--json")
	require.NoError(t, err)
	got := clitest.DecodeCLIJSON[whyResult](t, out)
	require.Len(t, got.Commits, 1)
	require.Len(t, got.Commits[0].Links, 1)
	assert.Equal(t, "remote-session", got.Commits[0].Links[0].SessionID)
	assert.Equal(t, fullSHA, got.Commits[0].Links[0].SHA)
	assert.Equal(t, "github.com/example/app", got.Commits[0].Links[0].Origin)
	assert.True(t, strings.HasSuffix(out, "\n"), "JSON output must end with a newline")
	clitest.AssertNoLocalSessionsDB(t, dataDir)
}

func TestWhyPGArchive(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")
	pgDB := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "pg.db"))
	stub := clitest.StubPGReadStore(t, &OpenPGReadStore, pgDB)
	out, err := clitest.ExecuteCommand(newRootCommand(), "why", "--commit", "abc1234", "--pg", "--json")
	require.NoError(t, err)
	got := clitest.DecodeCLIJSON[whyResult](t, out)
	require.Len(t, got.Commits, 1)
	assert.Equal(t, "abc1234", got.Commits[0].SHA)
	assert.True(t, stub.Opened)
	assert.Equal(t, "postgres://example.test/agentsview", stub.PG.URL)
	assert.True(t, stub.CleanupCalled)
	clitest.AssertNoLocalSessionsDB(t, dataDir)
}

func TestWhyWriteFailure(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSession(t, dataDir, "claude:writer", "project-a")
	for _, format := range []string{"human", "json"} {
		t.Run(format, func(t *testing.T) {
			sentinel := errors.New("output unavailable")
			root := newRootCommand()
			root.SetOut(&clitest.FailingRawSyncWriter{Err: sentinel})
			root.SetArgs([]string{"why", "--commit", "abcdef1234", "--format", format})
			require.ErrorIs(t, root.Execute(), sentinel)
		})
	}
}

func TestWhyHumanCommitEvidence(t *testing.T) {
	for _, state := range []string{"active", "trashed", "deleted"} {
		t.Run(state, func(t *testing.T) {
			dataDir := clitest.NewAgentDataDir(t)
			daemontest.SeedSession(t, dataDir, "s-commit", "project-a")
			d, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(dataDir)))
			require.NoError(t, err)
			t.Cleanup(func() { _ = d.Close() })
			require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
				{SessionID: "s-commit", Ordinal: 0, Role: "user", Content: "Fix the parser", Timestamp: "2026-01-02T03:03:00Z"},
			}))
			_, err = d.StoreTrailerCommitLinks(t.Context(), "/work/example", "https://github.com/example/app.git", []gitlog.TrailerCommit{{
				SHA: "abc1234567890123456789012345678901234567", Branch: "feature/parser", Subject: "Fix parser",
				CommittedAt: "2026-01-02T03:04:05Z", Sessions: []string{"claude:s-commit"},
			}})
			require.NoError(t, err)
			switch state {
			case "trashed":
				require.NoError(t, d.SoftDeleteSession(t.Context(), "s-commit"))
			case "deleted":
				require.NoError(t, d.DeleteSession(t.Context(), "s-commit"))
			}
			require.NoError(t, d.Close())
			out, err := clitest.ExecuteCommand(newRootCommand(), "why", "--commit", "abc1234")
			require.NoError(t, err)
			assert.Contains(t, out, "commit message  s-commit  /work/example  Fix parser")
			assert.Contains(t, out, "feature/parser")
			assert.Contains(t, out, "2026-01-02T03:04:05Z")
			if state == "deleted" {
				assert.NotContains(t, out, "message 0")
			} else {
				assert.Contains(t, out, "message 0")
			}
			if state == "active" {
				assert.Contains(t, out, "    Fix the parser (estimated)")
			} else {
				assert.Contains(t, out, "(deleted or in trash)")
				assert.NotContains(t, out, "Fix the parser")
			}
		})
	}
}

func TestWhyHumanCommitMessageEvidence(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSession(t, dataDir, "s-commit", "project-a")
	d, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(dataDir)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{SessionID: "s-commit", Ordinal: 0, Role: "user", Content: "Fix the parser", Timestamp: "2026-10-30T10:09:00Z"},
	}))
	_, err = d.StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{
		{SHA: strings.Repeat("e", 40), Subject: "Editor commit", CommittedAt: "2026-10-30T10:10:00Z", Sessions: []string{"claude:s-commit"}},
		{SHA: strings.Repeat("f", 40), Subject: "Idle commit", CommittedAt: "2026-10-30T12:00:00Z", Sessions: []string{"claude:s-commit"}},
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())

	t.Run("nearby message is an estimated prompt", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "why", "--commit", strings.Repeat("e", 12))
		require.NoError(t, err)
		assert.Contains(t, out, "  commit message  s-commit  repo  Editor commit")
		assert.Contains(t, out, "2026-10-30T10:10:00Z  message 0\n")
		assert.Contains(t, out, "    Fix the parser (estimated)\n")
	})
	t.Run("no nearby message omits unknown positions", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "why", "--commit", strings.Repeat("f", 12))
		require.NoError(t, err)
		assert.Contains(t, out, "  commit message  s-commit  repo  Idle commit")
		assert.Contains(t, out, "2026-10-30T12:00:00Z\n")
	})
}

func TestSplitWhyPath(t *testing.T) {
	for _, tc := range []struct {
		arg, path  string
		start, end int
		invalid    bool
	}{
		{"a.go:3", "a.go", 3, 3, false},
		{"a.go:3-5", "a.go", 3, 5, false},
		{"a.go", "a.go", 0, 0, false},
		{`C:\x\a.go:2`, `C:\x\a.go`, 2, 2, false},
		{`C:\x\a.go`, `C:\x\a.go`, 0, 0, false},
		{"a.go:5-3", "", 0, 0, true},
		{"a.go:0", "", 0, 0, true},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			path, start, end, err := splitWhyPath(tc.arg)
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.path, path)
			assert.Equal(t, tc.start, start)
			assert.Equal(t, tc.end, end)
		})
	}
}

func TestWhyRecordedPrompts(t *testing.T) {
	testutil.IsolateGit(t)
	_, err := exec.LookPath("git")
	require.NoError(t, err)
	repo := clitest.InitGitRepoOnBranch(t, "main")
	clitest.RunGit(t, repo, "config", "user.name", "Test User")
	clitest.RunGit(t, repo, "config", "user.email", "test@example.com")
	clitest.RunGit(t, repo, "config", "commit.gpgsign", "false")
	path := filepath.Join(repo, "file.go")
	require.NoError(t, os.WriteFile(path, []byte("first\nsecond\nthird\n"), 0o600))
	clitest.RunGit(t, repo, "add", "file.go")
	clitest.RunGit(t, repo, "commit", "-qm", "Initial lines")
	require.NoError(t, os.WriteFile(path, []byte("first\nchanged\nthird\n"), 0o600))
	clitest.RunGit(t, repo, "commit", "-qam", "Change second line")
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
	cmd.Dir = repo
	out, err := cmd.Output()
	require.NoError(t, err)
	firstSHA := strings.TrimSpace(string(out))
	require.NoError(t, os.WriteFile(path, []byte("first\nchanged\n    third\n"), 0o600))
	clitest.RunGit(t, repo, "commit", "-qam", "Indent third line")
	cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
	cmd.Dir = repo
	out, err = cmd.Output()
	require.NoError(t, err)
	secondSHA := strings.TrimSpace(string(out))

	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSession(t, dataDir, "recorded", "project-a")
	d, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(dataDir)))
	require.NoError(t, err)
	clitest.RecordFixtureInstallation(t, d)
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{SessionID: "recorded", Ordinal: 0, Role: "user", Content: "Change the second line", Timestamp: "2026-01-02T03:00:00Z"},
		{SessionID: "recorded", Ordinal: 1, Role: "user", Content: "Indent the third line", Timestamp: "2026-01-02T03:10:00Z"},
	}))
	_, err = d.StoreTrailerCommitLinks(t.Context(), "/work/example", "https://github.com/example/app.git", []gitlog.TrailerCommit{
		{SHA: firstSHA, Branch: "main", Subject: "Change second line", CommittedAt: "2026-01-02T03:01:00Z", Sessions: []string{"claude:recorded"}},
		{SHA: secondSHA, Branch: "main", Subject: "Indent third line", CommittedAt: "2026-01-02T03:11:00Z", Sessions: []string{"claude:recorded"}},
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())
	t.Chdir(repo)
	t.Run("JSON links match commits", func(t *testing.T) {
		outText, err := clitest.ExecuteCommand(newRootCommand(), "why", "file.go:2-3", "--format", "json")
		require.NoError(t, err)
		got := clitest.DecodeCLIJSON[whyResult](t, outText)
		require.Len(t, got.Commits, 2)
		for i, want := range []struct{ sha, prompt string }{{firstSHA, "Change the second line"}, {secondSHA, "Indent the third line"}} {
			assert.Equal(t, want.sha, got.Commits[i].SHA)
			require.Len(t, got.Commits[i].Links, 1)
			link := got.Commits[i].Links[0]
			assert.Equal(t, "trailer", link.Source)
			assert.Equal(t, "recorded", link.SessionID)
			require.NotNil(t, link.Turn)
			assert.Equal(t, want.prompt, link.Turn.Text)
		}
	})

	require.NoError(t, os.WriteFile(path, []byte("first\nchanged\n    third\nuncommitted\n"), 0o600))
	t.Run("JSON uncommitted lines", func(t *testing.T) {
		outText, err := clitest.ExecuteCommand(newRootCommand(), "why", "file.go", "--json")
		require.NoError(t, err)
		got := clitest.DecodeCLIJSON[whyResult](t, outText)
		require.NotNil(t, got.Uncommitted)
		assert.Equal(t, 1, *got.Uncommitted)
	})

	t.Run("human output uses stdout", func(t *testing.T) {
		outText, err := clitest.ExecuteCommand(newRootCommand(), "why", "file.go:2")
		require.NoError(t, err)
		assert.Contains(t, outText, "Change second line  (1 line)")
		var stdout string
		stderr := clitest.CaptureStderr(t, func() {
			stdout = clitest.CaptureStdout(t, func() {
				// Leave Cobra's output unset to exercise the CLI's default streams.
				root := newRootCommand()
				root.SetArgs([]string{"why", "file.go"})
				require.NoError(t, root.Execute())
			})
		})
		assert.Contains(t, stdout, "Initial lines")
		assert.Contains(t, stdout, "message 0\n    Change the second line (estimated)\n")
		assert.Contains(t, stdout, "message 1\n    Indent the third line (estimated)\n")
		assert.Contains(t, stdout, "No recorded session.")
		assert.Contains(t, stdout, "1 selected lines are not committed yet.")
		assert.Empty(t, stderr)
	})

	t.Chdir(t.TempDir())
	t.Run("commit JSON shape", func(t *testing.T) {
		outText, err := clitest.ExecuteCommand(newRootCommand(), "why", "--commit", firstSHA[:7], "--json")
		require.NoError(t, err)
		got := clitest.DecodeCLIJSON[whyResult](t, outText)
		require.Len(t, got.Commits, 1)
		require.Len(t, got.Commits[0].Links, 1)
		require.NotNil(t, got.Commits[0].Links[0].Turn)
		assert.Equal(t, "Change the second line", got.Commits[0].Links[0].Turn.Text)
		assert.NotContains(t, outText, `"uncommitted"`)
		assert.NotContains(t, outText, `"lines"`)
		shape := clitest.DecodeCLIJSON[struct {
			Commits []map[string]any `json:"commits"`
		}](t, outText)
		assert.NotContains(t, shape.Commits[0], "subject")
	})
	t.Run("absolute path outside checkout", func(t *testing.T) {
		outText, err := clitest.ExecuteCommand(newRootCommand(), "why", path+":2-3", "--json")
		require.NoError(t, err)
		got := clitest.DecodeCLIJSON[whyResult](t, outText)
		assert.Len(t, got.Commits, 2)
	})
	t.Run("parent of symlink uses target repository", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows resolves link/.. before following directory symlinks")
		}
		otherRepo := clitest.InitGitRepoOnBranch(t, "main")
		clitest.RunGit(t, otherRepo, "config", "user.name", "Test User")
		clitest.RunGit(t, otherRepo, "config", "user.email", "test@example.com")
		clitest.RunGit(t, otherRepo, "config", "commit.gpgsign", "false")
		require.NoError(t, os.WriteFile(filepath.Join(otherRepo, "file.go"), []byte("unrelated\nfile\nlines\n"), 0o600))
		clitest.RunGit(t, otherRepo, "add", "file.go")
		clitest.RunGit(t, otherRepo, "commit", "-qm", "Unrelated file")
		subdir := filepath.Join(repo, "subdir")
		require.NoError(t, os.Mkdir(subdir, 0o700))
		clitest.RequireSymlinkOrSkip(t, subdir, filepath.Join(otherRepo, "link"))
		t.Chdir(otherRepo)

		// Keep .. intact so the filesystem traverses the symlink first.
		outText, err := clitest.ExecuteCommand(newRootCommand(), "why", "link/../file.go:2-3", "--json")
		require.NoError(t, err)
		got := clitest.DecodeCLIJSON[whyResult](t, outText)
		require.Len(t, got.Commits, 2)
		assert.Equal(t, firstSHA, got.Commits[0].SHA)
		assert.Equal(t, secondSHA, got.Commits[1].SHA)
	})
	t.Run("argument validation", func(t *testing.T) {
		_, err := clitest.ExecuteCommand(newRootCommand(), "why", "--commit", "invalid")
		require.ErrorContains(t, err, annotationdb.ErrInvalidCommitSHA.Error())
		for _, args := range [][]string{{"why"}, {"why", "file.go", "--commit", firstSHA}} {
			_, err := clitest.ExecuteCommand(newRootCommand(), args...)
			require.ErrorContains(t, err, "exactly one")
		}
	})
}

func TestWhyOriginScoping(t *testing.T) {
	const sha = "cecb2d36b4af8f708cf5e67437bb182b4fb66f50"
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSession(t, dataDir, "sess-a", "repo-a")
	daemontest.SeedSession(t, dataDir, "sess-b", "repo-b")
	d, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(dataDir)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	_, err = d.StoreTrailerCommitLinks(t.Context(), "/work/repo-a", "https://github.com/example/repo-a.git", []gitlog.TrailerCommit{{
		SHA: sha, Branch: "main", Subject: "Add file", CommittedAt: "2026-01-02T03:04:05Z", Sessions: []string{"claude:sess-a"},
	}})
	require.NoError(t, err)
	_, err = d.StoreTrailerCommitLinks(t.Context(), "/work/repo-b", "https://github.com/example/repo-b.git", []gitlog.TrailerCommit{{
		SHA: sha, Branch: "main", Subject: "Add file", CommittedAt: "2026-01-02T03:04:05Z", Sessions: []string{"claude:sess-b"},
	}})
	require.NoError(t, err)
	require.NoError(t, d.Close())

	outText, err := clitest.ExecuteCommand(newRootCommand(), "why", "--commit", sha, "--origin", "git@github.com:example/repo-b.git", "--json")
	require.NoError(t, err)
	got := clitest.DecodeCLIJSON[whyResult](t, outText)
	require.Len(t, got.Commits, 1)
	require.Len(t, got.Commits[0].Links, 1)
	assert.Equal(t, "sess-b", got.Commits[0].Links[0].SessionID)
	assert.Equal(t, "github.com/example/repo-b", got.Commits[0].Links[0].Origin)

	_, err = clitest.ExecuteCommand(newRootCommand(), "why", "--commit", sha, "--origin", "/local/path")
	require.ErrorContains(t, err, annotationdb.ErrInvalidCommitOrigin.Error())
}
