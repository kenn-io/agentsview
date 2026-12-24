package parser

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestProjectRootMemoRepeatedCwdCost(t *testing.T) {
	_, cwd, _ := projectRootMemoFixture(t)
	origStat, origLstat := osStat, osLstat
	defer func() { osStat, osLstat = origStat, origLstat }()
	var calls atomic.Int64
	osStat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		return origStat(path)
	}
	osLstat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		return origLstat(path)
	}

	ctx := WithProjectRootMemo(t.Context())
	first := ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	firstCalls := calls.Load()
	for range 7 {
		assert.Equal(t, first,
			ExtractProjectFromCwdWithBranchContext(ctx, cwd, ""))
	}
	assert.Equal(t, "main_repo", first)
	assert.Equal(t, firstCalls, calls.Load(),
		"repeated resolutions must not repeat the root fill")
	t.Logf("root fills=1; underlying calls after first=%d final=%d; project=%s",
		firstCalls, calls.Load(), first)
}

func TestProjectRootMemoAncestorScanKeepsCwdAssociation(t *testing.T) {
	t.Parallel()
	container, knownCwd, _ := projectRootMemoFixture(t)
	otherCwd := filepath.Join(container, "unrelated-child")
	ctx := WithProjectRootMemo(t.Context())

	assert.Equal(t, "main_repo",
		ExtractProjectFromCwdWithBranchContext(ctx, knownCwd, ""))
	require.NoError(t, os.MkdirAll(filepath.Join(
		container, "other_repo", ".git",
	), 0o755))
	assert.Equal(t, "unrelated_child",
		ExtractProjectFromCwdWithBranchContext(ctx, otherCwd, ""))
}

func TestProjectRootMemoConcurrentFill(t *testing.T) {
	_, cwd, _ := projectRootMemoFixture(t)
	origStat, origLstat := osStat, osLstat
	defer func() { osStat, osLstat = origStat, origLstat }()
	var calls atomic.Int64
	osStat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		return origStat(path)
	}
	osLstat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		return origLstat(path)
	}

	baselineMemo := WithProjectRootMemo(t.Context())
	_ = ExtractProjectFromCwdWithBranchContext(baselineMemo, cwd, "")
	baselineCalls := calls.Load()

	calls.Store(0)
	started := make(chan struct{})
	release := make(chan struct{})
	var blocked atomic.Bool
	osStat = func(path string) (os.FileInfo, error) {
		calls.Add(1)
		if blocked.CompareAndSwap(false, true) {
			close(started)
			<-release
		}
		return origStat(path)
	}
	ctx := WithProjectRootMemo(t.Context())
	results := make([]string, 16)
	var wg sync.WaitGroup
	ready := make(chan struct{}, len(results))
	goStart := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ready <- struct{}{}
			<-goStart
			results[i] = ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
		}(i)
	}
	for range results {
		<-ready
	}
	close(goStart)
	<-started
	close(release)
	wg.Wait()

	assert.Equal(t, baselineCalls, calls.Load())
	for _, result := range results[1:] {
		assert.Equal(t, results[0], result)
	}
	t.Logf("concurrent fills=1; underlying calls baseline=%d concurrent=%d; project=%s",
		baselineCalls, calls.Load(), results[0])
}

func TestProjectRootMemoAbsentContextValue(t *testing.T) {
	t.Parallel()
	cwd := filepath.Join(t.TempDir(), "missing-project", "src")
	assert.Equal(t, "src", ExtractProjectFromCwd(cwd))
	assert.Equal(t, "src",
		ExtractProjectFromCwdWithBranchContext(t.Context(), cwd, ""))
}

func TestProjectRootMemoPolicyGates(t *testing.T) {
	cwd := filepath.Join(t.TempDir(), "protected-project", "src")
	origProbe, origStat, origLstat := probeGitRootForCwd, osStat, osLstat
	t.Cleanup(func() {
		probeGitRootForCwd, osStat, osLstat = origProbe, origStat, origLstat
	})
	osStat = func(path string) (os.FileInfo, error) {
		assert.Fail(t, "policy gates must skip filesystem discovery", path)
		return origStat(path)
	}
	osLstat = func(path string) (os.FileInfo, error) {
		assert.Fail(t, "policy gates must skip filesystem discovery", path)
		return origLstat(path)
	}

	disabled := WithProjectRootMemo(
		WithoutFilesystemProjectDiscovery(t.Context()),
	)
	assert.Equal(t, "src",
		ExtractProjectFromCwdWithBranchContext(disabled, cwd, ""))

	probeGitRootForCwd = func(string) bool { return false }
	refused := WithProjectRootMemo(t.Context())
	assert.Equal(t, "src",
		ExtractProjectFromCwdWithBranchContext(refused, cwd, ""))

	foreign := `C:\Users\agent\project\src`
	if runtime.GOOS == "windows" {
		foreign = "/Users/agent/project/src"
	}
	winPath := looksLikeWindowsPath(foreign)
	norm := foreign
	if winPath {
		norm = filepath.ToSlash(foreign)
	}
	cleaned := filepath.Clean(norm)
	if filepath.IsAbs(cleaned) && isForeignOSPath(foreign, cleaned, winPath) {
		foreignCtx := WithProjectRootMemo(t.Context())
		assert.Equal(t, "src",
			ExtractProjectFromCwdWithBranchContext(foreignCtx, foreign, ""))
	}
}

func TestProjectRootMemoStandaloneRefreshes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	container := filepath.Join(root, "container")
	cwd := filepath.Join(container, "deleted-child", "src")
	repoA := filepath.Join(container, "repo-a")
	makeProjectMemoRepo(t, repoA, "deleted-child")
	assert.Equal(t, "repo_a", ExtractProjectFromCwd(cwd))

	require.NoError(t, os.RemoveAll(repoA))
	repoB := filepath.Join(container, "repo-b")
	makeProjectMemoRepo(t, repoB, "deleted-child")
	assert.Equal(t, "repo_b", ExtractProjectFromCwd(cwd))
}

func projectRootMemoFixture(t *testing.T) (string, string, string) {
	t.Helper()
	container := filepath.Join(t.TempDir(), "worktrees")
	mainRepo := filepath.Join(container, "main_repo")
	makeProjectMemoRepo(t, mainRepo, "known-child")
	return container, filepath.Join(container, "known-child", "src"), mainRepo
}

func makeProjectMemoRepo(t *testing.T, repo, child string) {
	t.Helper()
	testkit.MustMkdirAll(t, filepath.Join(repo, ".git", "worktrees", child))
}
