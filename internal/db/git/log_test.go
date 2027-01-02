package git

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
	"golang.org/x/sync/semaphore"
)

// skipIfNoGit lets CI environments without git on PATH pass cleanly instead
// of failing the package.
func skipIfNoGit(t *testing.T) {
	t.Helper()
	testutil.IsolateGit(t)
}

// gitRun executes a git subcommand inside repo and fails the test on error.
// Env overrides let callers control author identity per commit.
func gitRun(t *testing.T, repo string, env []string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
}

// initRepo creates a fresh repo at t.TempDir() with a deterministic default
// identity. Individual commits override the author via GIT_AUTHOR_* envs.
func initRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	gitRun(t, repo, nil, "init", "-q", "-b", "main")
	configureTestRepoIdentity(t, repo)
	return repo
}

func configureTestRepoIdentity(t *testing.T, repo string) {
	t.Helper()
	configPath := filepath.Join(repo, ".git", "config")
	f, err := os.OpenFile(configPath, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err, "open git config")
	defer func() { require.NoError(t, f.Close(), "close git config") }()
	_, err = f.WriteString(`
[user]
	email = test@example.com
	name = Test User
[commit]
	gpgsign = false
`)
	require.NoError(t, err, "write git config")
}

// writeFile writes content under repo/relpath, creating parents as needed.
func writeFile(t *testing.T, repo, relpath string, content []byte) {
	t.Helper()
	p := filepath.Join(repo, relpath)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755),
		"mkdir %s", filepath.Dir(p))
	require.NoError(t, os.WriteFile(p, content, 0o644), "write %s", p)
}

// commitAs stages all changes and commits with an explicit author identity.
func commitAs(t *testing.T, repo, email, name, message string) {
	t.Helper()
	env := []string{
		"GIT_AUTHOR_NAME=" + name,
		"GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + name,
		"GIT_COMMITTER_EMAIL=" + email,
	}
	gitRun(t, repo, nil, "add", "-A")
	gitRun(t, repo, env, "commit", "-q", "-m", message)
}

func TestAggregateLog_CountsCommitsLOCAndFiles(t *testing.T) {
	skipIfNoGit(t)
	repo := initRepo(t)

	const email = "12345+dev@users.noreply.github.com"
	// Commit 1: add a.txt with 3 lines.
	writeFile(t, repo, "a.txt", []byte("a1\na2\na3\n"))
	commitAs(t, repo, email, "Test User", "c1: add a.txt")

	// Commit 2: modify a.txt (+3 -1) and add b.txt (+5).
	writeFile(t, repo, "a.txt", []byte("a1\na2-changed\na3\na4\na5\n"))
	writeFile(t, repo, "b.txt", []byte("b1\nb2\nb3\nb4\nb5\n"))
	commitAs(t, repo, email, "Test User", "c2: edit a.txt, add b.txt")

	gitRun(t, repo, nil, "checkout", "-b", "rename")
	gitRun(t, repo, nil, "mv", "b.txt", "renamed.txt")
	commitAs(t, repo, email, "Test User", "rename b.txt")
	gitRun(t, repo, nil, "checkout", "main")

	// On main, add a binary file (null byte triggers git's
	// binary detection, so numstat emits "-\t-\t...").
	writeFile(t, repo, "binary.dat", []byte{0x00, 0x01, 0x02, 0x03, 0xff})
	commitAs(t, repo, email, "Test User", "add binary")

	gitRun(t, repo, []string{"GIT_AUTHOR_EMAIL=" + email}, "merge", "--no-edit", "rename")

	// The dot in the author email must match literally.
	writeFile(t, repo, "a.txt", []byte("a1\na2-changed\na3\na4\na5\nfrom-other\n"))
	commitAs(t, repo, "12345+dev@usersXnoreply.github.com", "Other User", "other author")

	// Use a wide window — all commits are "now".
	got, err := AggregateLog(
		t.Context(),
		repo, email,
		"1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z",
	)
	require.NoError(t, err, "AggregateLog")

	// The rename counts one file and no lines. The merge counts only as a commit.
	want := LogResult{
		Commits:      5,
		LOCAdded:     11,
		LOCRemoved:   1,
		FilesChanged: 5,
	}
	assert.Equal(t, want, got, "AggregateLog")
}

func TestAggregateLog_EmptyWindowReturnsZero(t *testing.T) {
	skipIfNoGit(t)
	repo := initRepo(t)

	writeFile(t, repo, "a.txt", []byte("hello\n"))
	commitAs(t, repo, "test@example.com", "Test User", "c1")

	// Window in the distant past — no commits fall inside.
	got, err := AggregateLog(
		t.Context(),
		repo, "test@example.com",
		"1970-01-01T00:00:00Z", "1970-01-02T00:00:00Z",
	)
	require.NoError(t, err, "AggregateLog")
	assert.Equal(t, LogResult{}, got, "AggregateLog")
}

func TestAggregateLog_UnknownAuthorReturnsZero(t *testing.T) {
	skipIfNoGit(t)
	repo := initRepo(t)

	writeFile(t, repo, "a.txt", []byte("hello\n"))
	commitAs(t, repo, "test@example.com", "Test User", "c1")

	got, err := AggregateLog(
		t.Context(),
		repo, "nobody@example.invalid",
		"1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z",
	)
	require.NoError(t, err, "AggregateLog")
	assert.Equal(t, LogResult{}, got, "AggregateLog")
}

func TestAggregateLog_BadRepoReturnsError(t *testing.T) {
	skipIfNoGit(t)
	// A temp directory that is NOT a git repo.
	notARepo := t.TempDir()

	_, err := AggregateLog(
		t.Context(),
		notARepo, "test@example.com",
		"1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z",
	)
	require.Error(t, err, "AggregateLog on non-repo")
}

func TestAggregateLog_EmptyRepoReturnsZero(t *testing.T) {
	skipIfNoGit(t)
	repo := initRepo(t) // creates the repo but never commits

	got, err := AggregateLog(
		t.Context(),
		repo, "test@example.com",
		"1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z",
	)
	require.NoError(t, err, "AggregateLog on empty repo")
	assert.Equal(t, LogResult{}, got, "AggregateLog on empty repo")
}

func TestAggregateLog_UsesGlobalGitConfig(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	globalConfig := filepath.Join(home, ".gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)

	attrsPath := filepath.Join(home, "attributes")
	require.NoError(t, os.WriteFile(
		attrsPath, []byte("*.txt binary\n"), 0o644,
	), "write global attributes")
	require.NoError(t, os.WriteFile(
		globalConfig,
		[]byte("[core]\n\tattributesfile = "+filepath.ToSlash(attrsPath)+"\n"),
		0o644,
	), "write global git config")

	repo := initRepo(t)
	writeFile(t, repo, "configured-binary.txt", []byte("a\nb\nc\n"))
	commitAs(t, repo, "test@example.com", "Test User", "c1")

	got, err := AggregateLog(
		t.Context(),
		repo, "test@example.com",
		"1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z",
	)
	require.NoError(t, err, "AggregateLog")
	assert.Equal(t, LogResult{
		Commits:      1,
		LOCAdded:     0,
		LOCRemoved:   0,
		FilesChanged: 1,
	}, got, "AggregateLog should respect global git config")
}

func TestAuthorEmail_LocalConfig(t *testing.T) {
	skipIfNoGit(t)
	repo := t.TempDir()
	gitRun(t, repo, nil, "init", "-q", "-b", "main")
	gitRun(t, repo, nil, "config", "user.email", "local@example.com")

	got := AuthorEmail(t.Context(), repo)
	assert.Equal(t, "local@example.com", got, "AuthorEmail")
}

func TestAuthorEmail_FallsBackToGlobal(t *testing.T) {
	skipIfNoGit(t)
	// Isolate HOME + XDG_CONFIG_HOME so the "global" config is a scratch file
	// we control; the local repo intentionally has no user.email set.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	// Some git builds also consult GIT_CONFIG_GLOBAL; point it at a known path.
	globalCfg := filepath.Join(home, ".gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)

	// Seed the global config with our expected email.
	setGlobal := exec.CommandContext(t.Context(), "git", "config", "--global", "user.email", "global@example.com")
	setGlobal.Env = append(os.Environ(),
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"GIT_CONFIG_GLOBAL="+globalCfg,
	)
	out, err := setGlobal.CombinedOutput()
	require.NoError(t, err, "seed global config: %s", out)

	repo := t.TempDir()
	// Init with no local user.email — `AuthorEmail` must fall through to global.
	initCmd := exec.CommandContext(t.Context(), "git", "init", "-q", "-b", "main")
	initCmd.Dir = repo
	initCmd.Env = append(os.Environ(),
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"GIT_CONFIG_GLOBAL="+globalCfg,
	)
	out, err = initCmd.CombinedOutput()
	require.NoError(t, err, "git init: %s", out)

	got := AuthorEmail(t.Context(), repo)
	assert.Equal(t, "global@example.com", got, "AuthorEmail (global fallback)")
}

func TestAuthorEmail_UsesIncludeIfGitdir(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	globalConfig := filepath.Join(home, ".gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)

	repo := t.TempDir()
	gitRun(t, repo, nil, "init", "-q", "-b", "main")

	includePath := filepath.Join(home, "repo.gitconfig")
	require.NoError(t, os.WriteFile(
		includePath,
		[]byte("[user]\n\temail = includeif@example.com\n"),
		0o644,
	), "write include config")
	gitdir, err := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	require.NoError(t, err, "resolve repo gitdir")
	require.NoError(t, os.WriteFile(
		globalConfig,
		[]byte(`[includeIf "gitdir:`+filepath.ToSlash(gitdir)+`"]
	path = `+filepath.ToSlash(includePath)+"\n"),
		0o644,
	), "write global config")

	got := AuthorEmail(t.Context(), repo)
	assert.Equal(t, "includeif@example.com", got, "AuthorEmail (includeIf.gitdir)")
}

func TestParseNumstat_SkipsBinaryLOCButCountsFile(t *testing.T) {
	// Unit test of the pure parser, independent of git exec.
	input := []byte(strings.Join([]string{
		"a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0",
		"",
		"3\t0\ta.txt",
		"-\t-\tbinary.dat",
		"",
		"b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0",
		"",
		"2\t1\ta.txt",
		"5\t0\tb.txt",
		"",
	}, "\n"))

	got := parseNumstat(input)
	want := LogResult{
		Commits:      2,
		LOCAdded:     10,
		LOCRemoved:   1,
		FilesChanged: 4,
	}
	assert.Equal(t, want, got, "parseNumstat")
}

func TestAggregateLog_LocalBranches(t *testing.T) {
	skipIfNoGit(t)
	repo := initRepo(t)
	const email = "test@example.com"
	commit := func(file string) {
		t.Helper()
		writeFile(t, repo, file, []byte("line\n"))
		commitAs(t, repo, email, "Test User", file)
	}
	check := func(n int) {
		t.Helper()
		got, err := AggregateLog(t.Context(), repo, email, "1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z")
		require.NoError(t, err)
		assert.Equal(t, LogResult{Commits: n, LOCAdded: n, FilesChanged: n}, got)
	}

	commit("base")
	gitRun(t, repo, nil, "checkout", "-b", "feature")
	commit("feature.txt")
	gitRun(t, repo, nil, "checkout", "main")
	check(2)

	gitRun(t, repo, nil, "checkout", "--detach")
	commit("detached")
	check(2)

	gitRun(t, repo, nil, "tag", "tag-only")
	gitRun(t, repo, nil, "update-ref", "refs/remotes/origin/topic", "HEAD")
	gitRun(t, repo, nil, "checkout", "--orphan", "unborn")
	check(2)
}

func TestAggregateLogCombinesBatches(t *testing.T) {
	skipIfNoGit(t)
	repo := initRepo(t)
	const email = "test@example.com"
	writeFile(t, repo, "base", []byte("first\n"))
	commitAs(t, repo, email, "Test User", "base")

	// Add 200 empty commits without starting a process for each.
	var input strings.Builder
	now := time.Now()
	for i := range 200 {
		fmt.Fprintf(&input, "commit refs/heads/main\ncommitter Test User <test@example.com> %d +0000\ndata 1\nx\n", now.Unix())
		if i == 0 {
			input.WriteString("from refs/heads/main^0\n")
		}
		input.WriteString("\n")
	}
	cmd := exec.CommandContext(t.Context(), "git", "-C", repo, "fast-import", "--quiet")
	cmd.Stdin = strings.NewReader(input.String())
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)

	// Only the last batch needs the original file's contents.
	hash, err := exec.CommandContext(t.Context(), "git", "-C", repo, "rev-parse", "HEAD:base").Output()
	require.NoError(t, err)
	id := strings.TrimSpace(string(hash))
	blob := filepath.Join(repo, ".git", "objects", id[:2], id[2:])
	away := filepath.Join(repo, "away")
	require.NoError(t, os.Rename(blob, away))
	load := func() (LogResult, error) {
		return AggregateLog(t.Context(), repo, email, "1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z")
	}
	got, err := load()
	require.Error(t, err)
	assert.Zero(t, got)
	require.NoError(t, os.Rename(away, blob))
	got, err = load()
	require.NoError(t, err)
	assert.Equal(t, LogResult{Commits: 201, LOCAdded: 1, FilesChanged: 1}, got)
}

func TestAggregateLogSignedCommit(t *testing.T) {
	repo := signedRepo(t)
	got, err := AggregateLog(t.Context(), repo, "test@example.com", "1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z")
	require.NoError(t, err)
	assert.Equal(t, 1, got.Commits)
}

func TestAggregateLogSharesOnlyExtraWorkers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script to block Git batches")
	}
	skipIfNoGit(t)
	original := extraLogWorkers
	extraLogWorkers = semaphore.NewWeighted(2)
	defer func() { extraLogWorkers = original }()
	large, small := t.TempDir(), t.TempDir()
	const script = `#!/bin/sh
case "$*" in
	*--numstat*)
		if test -f ../large; then
			touch "started-$$"
			exec sleep 30
		fi
		cat;;
	*) n=1
		if test -f ../large; then n=1600; fi
		awk -v n="$n" 'BEGIN { for (i = 1; i <= n; i++) printf "%040d\n", i }';;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(large, "large"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(large, "git"), []byte(script), 0o755))
	t.Setenv("PATH", large+":"+os.Getenv("PATH"))
	load := func(ctx context.Context, repo string) (LogResult, error) {
		return AggregateLog(ctx, repo, "test@example.com", "1970-01-01", "2099-01-01")
	}
	ctx, stop := context.WithCancel(t.Context())
	var reports sync.WaitGroup
	defer func() {
		stop()
		reports.Wait()
	}()
	for i := range 8 {
		repo := filepath.Join(large, strconv.Itoa(i))
		require.NoError(t, os.Mkdir(repo, 0o755))
		reports.Go(func() { _, _ = load(ctx, repo) })
	}
	started := func() int {
		files, _ := filepath.Glob(filepath.Join(large, "*", "started-*"))
		return len(files)
	}
	require.Eventually(t, func() bool {
		return started() >= 10
	}, 5*time.Second, 10*time.Millisecond)
	request, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := load(request, small)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Commits)
	assert.Equal(t, 10, started())
}

func TestAggregateLogStopsAfterBatchFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script to count Git invocations")
	}
	skipIfNoGit(t)
	repo := t.TempDir()
	// Nine batches, one more than can start before the first error.
	const script = `#!/bin/sh
case "$*" in
	*--numstat*)
		echo started >> calls
		echo "cannot read blob" >&2
		exit 128;;
	*) awk 'BEGIN { for (i = 1; i <= 1800; i++) printf "%040d\n", i }';;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(repo, "git"), []byte(script), 0o755))
	t.Setenv("PATH", repo+":"+os.Getenv("PATH"))
	_, err := AggregateLog(t.Context(), repo, "test@example.com", "1970-01-01T00:00:00Z", "2099-01-01T00:00:00Z")
	require.ErrorContains(t, err, "cannot read blob")
	calls, err := os.ReadFile(filepath.Join(repo, "calls"))
	require.NoError(t, err)
	assert.LessOrEqual(t, strings.Count(string(calls), "started"), 8)
}
