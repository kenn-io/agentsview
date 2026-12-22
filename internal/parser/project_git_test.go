package parser

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractProjectFromCwd_Git(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(t *testing.T, root string) string
		want  string
	}{
		{
			name: "GitRepoRoot",
			setup: func(t *testing.T, root string) string {
				t.Helper()

				repo := filepath.Join(root, "my-app")
				subdir := filepath.Join(repo, "internal", "sync")

				mustMkdirAll(t, filepath.Join(repo, ".git"))
				mustMkdirAll(t, subdir)
				return subdir
			},
			want: "my_app",
		},
		{
			name: "SupersetStandaloneBranchRepoUsesAnchoredProject",
			setup: func(t *testing.T, root string) string {
				t.Helper()

				branchRepo := filepath.Join(
					root, ".superset", "worktrees",
					"sample-service", "feature-branch",
				)
				subdir := filepath.Join(branchRepo, "internal", "parser")
				mustMkdirAll(t, filepath.Join(branchRepo, ".git"))
				mustMkdirAll(t, subdir)
				return subdir
			},
			want: "sample_service",
		},
		{
			name: "GitWorktree",
			setup: func(t *testing.T, root string) string {
				t.Helper()

				mainRepo := filepath.Join(root, "agentsview")
				worktree := filepath.Join(root, "agentsview-worktree-tool-calls")
				worktreeGitDir := filepath.Join(mainRepo, ".git", "worktrees", "feature")

				mustMkdirAll(t, filepath.Join(mainRepo, ".git"))
				mustMkdirAll(t, worktreeGitDir)
				mustMkdirAll(t, filepath.Join(worktree, "internal"))

				mustWriteFile(t, filepath.Join(worktree, ".git"),
					"gitdir: "+worktreeGitDir+"\n")
				// Matches git's linked-worktree layout.
				mustWriteFile(t, filepath.Join(worktreeGitDir, "commondir"), "../..\n")

				return filepath.Join(worktree, "internal")
			},
			want: "agentsview",
		},
		{
			name: "GitWorktreeFallbackWithoutCommondir",
			setup: func(t *testing.T, root string) string {
				t.Helper()

				mainRepo := filepath.Join(root, "my-repo")
				worktree := filepath.Join(root, "my-repo-experiment")
				worktreeGitDir := filepath.Join(mainRepo, ".git", "worktrees", "exp")

				mustMkdirAll(t, filepath.Join(mainRepo, ".git"))
				mustMkdirAll(t, worktreeGitDir)
				mustMkdirAll(t, worktree)

				mustWriteFile(t, filepath.Join(worktree, ".git"),
					"gitdir: "+worktreeGitDir+"\n")

				return worktree
			},
			want: "my_repo",
		},
		{
			name: "CodexCustomNamedWorktreeUsesLinkedGitIdentity",
			setup: func(t *testing.T, root string) string {
				t.Helper()

				mainRepo := filepath.Join(root, "sample-service")
				worktree := filepath.Join(
					root, ".codex", "worktrees",
					"sample-service-graph-retry-20260820",
				)
				worktreeGitDir := filepath.Join(
					mainRepo, ".git", "worktrees", "graph-retry",
				)

				mustMkdirAll(t, filepath.Join(mainRepo, ".git"))
				mustMkdirAll(t, worktreeGitDir)
				mustMkdirAll(t, filepath.Join(worktree, "docs", "reviews", "run"))
				mustWriteFile(t, filepath.Join(worktree, ".git"),
					"gitdir: "+worktreeGitDir+"\n")
				mustWriteFile(t, filepath.Join(worktreeGitDir, "commondir"), "../..\n")

				return filepath.Join(worktree, "docs", "reviews", "run")
			},
			want: "sample_service",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			cwd := tt.setup(t, root)
			assert.Equal(t, tt.want, ExtractProjectFromCwd(cwd),
				"ExtractProjectFromCwd(%q)", cwd)
		})
	}
}

func TestExtractProjectFromCwd_MissingAnchoredPathRequiresAssociatedWorktree(
	t *testing.T,
) {
	tests := []struct {
		name               string
		containerParts     []string
		missingParts       []string
		associatedWorktree string
		want               string
	}{
		{
			name:           "Superset",
			containerParts: []string{".superset", "worktrees", "sample-service"},
			missingParts:   []string{"missing-branch", "internal"},
			want:           "sample_service",
		},
		{
			name:           "Codex",
			containerParts: []string{".codex", "worktrees", "worktree-id"},
			missingParts:   []string{"sample-service", "internal"},
			want:           "sample_service",
		},
		{
			name:               "SupersetAssociated",
			containerParts:     []string{".superset", "worktrees", "sample-service"},
			missingParts:       []string{"missing-branch", "internal"},
			associatedWorktree: "missing-branch",
			want:               "canonical_repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			canonicalRepo := filepath.Join(root, "canonical-repo")
			worktreeGitDir := filepath.Join(
				canonicalRepo, ".git", "worktrees", "existing",
			)
			container := filepath.Join(
				append([]string{root}, tt.containerParts...)...,
			)
			sibling := filepath.Join(container, "existing")
			mustMkdirAll(t, sibling)
			mustMkdirAll(t, worktreeGitDir)
			mustWriteFile(t, filepath.Join(sibling, ".git"),
				"gitdir: "+worktreeGitDir+"\n")
			mustWriteFile(t, filepath.Join(worktreeGitDir, "commondir"), "../..\n")
			if tt.associatedWorktree != "" {
				mustMkdirAll(t, filepath.Join(
					canonicalRepo, ".git", "worktrees", tt.associatedWorktree,
				))
			}

			cwd := filepath.Join(
				append([]string{container}, tt.missingParts...)...,
			)
			assert.Equal(t, tt.want, ExtractProjectFromCwd(cwd),
				"a sibling may override the anchor only when Git records the missing worktree")
		})
	}
}

func TestExtractProjectFromCwdWithBranchContext_GitWorktreeMainRoot(t *testing.T) {
	t.Parallel()
	skipIfNoGit(t)

	root := t.TempDir()
	mainRepo := filepath.Join(root, "agentsview")
	mustMkdirAll(t, mainRepo)
	gitRun(t, mainRepo, "init", "-q", "-b", "main")
	gitRun(t, mainRepo,
		"-c", "user.email=test@example.com",
		"-c", "user.name=Test User",
		"-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-q", "-m", "seed",
	)

	worktree := filepath.Join(root, "agentsview-feature")
	gitRun(t, mainRepo, "worktree", "add", "-q", "-b", "feature", worktree)
	subdir := filepath.Join(worktree, "internal", "parser")
	mustMkdirAll(t, subdir)

	got := ExtractProjectFromCwdWithBranchContext(
		t.Context(), subdir, "feature",
	)
	assert.Equal(t, "agentsview", got,
		"kit-backed worktree resolution should use the main repo name")
}

func TestExtractProjectFromCwd_BareBackedGitWorktree(t *testing.T) {
	t.Parallel()
	skipIfNoGit(t)

	root := t.TempDir()
	source := filepath.Join(root, "source")
	bareRepo := filepath.Join(root, "shared", "sample-repo.git")
	worktree := filepath.Join(root, "checkouts", "generated-leaf")
	subdir := filepath.Join(worktree, "internal", "parser")

	mustMkdirAll(t, source)
	mustMkdirAll(t, filepath.Dir(bareRepo))
	mustMkdirAll(t, filepath.Dir(worktree))
	gitRun(t, source, "init", "-q", "-b", "main")
	gitRun(t, source,
		"-c", "user.email=test@example.com",
		"-c", "user.name=Test User",
		"-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-q", "-m", "seed",
	)
	gitRun(t, root, "clone", "--bare", "-q", source, bareRepo)
	gitRun(t, root,
		"--git-dir", bareRepo,
		"worktree", "add", "-q", "-b", "feature", worktree, "main",
	)
	mustMkdirAll(t, subdir)

	assert.Equal(t, "sample_repo", ExtractProjectFromCwd(subdir))
}

func TestRepoRootFromGitFileDoesNotTreatNonBareCommonDirAsBare(
	t *testing.T,
) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkouts", "generated-leaf")
	commonDir := filepath.Join(root, "shared", "sample-repo.git")
	gitDir := filepath.Join(commonDir, "worktrees", "generated-leaf")
	gitFile := filepath.Join(checkout, ".git")

	mustMkdirAll(t, checkout)
	mustMkdirAll(t, gitDir)
	mustWriteFile(t, gitFile, "gitdir: "+gitDir+"\n")
	mustWriteFile(t, filepath.Join(gitDir, "commondir"), "../..\n")
	mustWriteFile(t, filepath.Join(commonDir, "config"),
		"[core]\n\tbare = false\n")

	assert.Equal(t, checkout, repoRootFromGitFile(checkout, gitFile))
}

func TestExtractProjectFromCwdPlainRepoDoesNotInvokeGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX shell git shim")
	}

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	mustMkdirAll(t, binDir)
	marker := filepath.Join(root, "git-invoked")
	fakeGit := filepath.Join(binDir, "git")
	mustWriteFile(t, fakeGit, "#!/bin/sh\n: > "+shellQuote(marker)+"\nexit 1\n")
	require.NoError(t, os.Chmod(fakeGit, 0o755), "chmod fake git")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	repo := filepath.Join(root, "plain-repo")
	subdir := filepath.Join(repo, "internal", "parser")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustMkdirAll(t, subdir)

	assert.Equal(t, "plain_repo", ExtractProjectFromCwd(subdir))
	assert.NoFileExists(t, marker, "plain .git directory should resolve without invoking git")
}

// TestExtractProjectFromCwdNoGitInvocationWhenLocalWalkMisses pins that a
// cwd with no discoverable .git falls back to its basename without spawning
// git: passive discovery must not let git follow config-derived paths such
// as [include] path into locations the probe policy never vetted. The shim
// would happily resolve the repo, so a reintroduced fallback is caught by
// both the name and the invocation log.
func TestExtractProjectFromCwdNoGitInvocationWhenLocalWalkMisses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX shell git shim")
	}

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	mustMkdirAll(t, binDir)
	gitLog := filepath.Join(root, "git-log")
	repo := filepath.Join(root, "virtual-repo")
	cwd := filepath.Join(repo, "internal", "parser")
	mustMkdirAll(t, cwd)

	fakeGit := filepath.Join(binDir, "git")
	mustWriteFile(t, fakeGit, "#!/bin/sh\n"+
		"echo \"$*\" >> "+shellQuote(gitLog)+"\n"+
		"case \"$*\" in\n"+
		"  'rev-parse --git-dir') echo .git ;;\n"+
		"  'rev-parse --git-common-dir') echo .git ;;\n"+
		"  'rev-parse --show-toplevel') echo "+shellQuote(repo)+" ;;\n"+
		"  *) exit 1 ;;\n"+
		"esac\n")
	require.NoError(t, os.Chmod(fakeGit, 0o755), "chmod fake git")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	assert.Equal(t, "parser",
		ExtractProjectFromCwdWithBranchContext(t.Context(), cwd, ""))
	assert.NoFileExists(t, gitLog,
		"passive discovery must not invoke git when the local walk misses")
}

// TestExtractProjectFromCwdConservativeGitFileRootWithoutGit pins that a
// gitfile whose external gitdir has no commondir resolves to the worktree
// itself without spawning git. The shim would resolve the main repository,
// so a reintroduced git fallback is caught by both the name and the
// invocation log.
func TestExtractProjectFromCwdConservativeGitFileRootWithoutGit(
	t *testing.T,
) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX shell git shim")
	}

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	mustMkdirAll(t, binDir)
	gitLog := filepath.Join(root, "git-log")
	mainRepo := filepath.Join(root, "main-repo")
	worktree := filepath.Join(root, "feature-worktree")
	cwd := filepath.Join(worktree, "internal", "parser")
	commonDir := filepath.Join(mainRepo, ".git")
	externalGitDir := filepath.Join(root, "bare-common", "worktrees", "feature")
	mustMkdirAll(t, commonDir)
	mustMkdirAll(t, externalGitDir)
	mustMkdirAll(t, cwd)
	mustWriteFile(t, filepath.Join(worktree, ".git"),
		"gitdir: "+externalGitDir+"\n")

	fakeGit := filepath.Join(binDir, "git")
	mustWriteFile(t, fakeGit, "#!/bin/sh\n"+
		"echo \"$*\" >> "+shellQuote(gitLog)+"\n"+
		"case \"$*\" in\n"+
		"  'rev-parse --git-dir') echo "+shellQuote(externalGitDir)+" ;;\n"+
		"  'rev-parse --git-common-dir') echo "+shellQuote(commonDir)+" ;;\n"+
		"  *) exit 1 ;;\n"+
		"esac\n")
	require.NoError(t, os.Chmod(fakeGit, 0o755), "chmod fake git")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	assert.Equal(t, "feature_worktree",
		ExtractProjectFromCwdWithBranchContext(t.Context(), cwd, ""))
	assert.NoFileExists(t, gitLog,
		"passive discovery must not invoke git for a conservative gitfile root")
}

func TestExtractProjectFromCwd_DeletedNestedWorktree(t *testing.T) {
	t.Parallel()
	// Simulates a nested worktree layout where the session's
	// worktree has been deleted but a sibling worktree still
	// exists and can reveal the true repo root.
	root := t.TempDir()

	mainRepo := filepath.Join(root, "my-project")
	mustMkdirAll(t, filepath.Join(mainRepo, ".git", "worktrees", "other-branch"))

	container := filepath.Join(root, "worktrees", "my-project")
	sibling := filepath.Join(container, "other-branch")
	mustMkdirAll(t, sibling)

	worktreeGitDir := filepath.Join(
		mainRepo, ".git", "worktrees", "other-branch",
	)
	mustWriteFile(t, filepath.Join(sibling, ".git"),
		"gitdir: "+worktreeGitDir+"\n")
	mustWriteFile(t, filepath.Join(worktreeGitDir, "commondir"),
		"../..\n")

	// The deleted worktree path — not created on disk.
	deleted := filepath.Join(container, "tauri-packaging")

	assert.Equal(t, "my_project", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

// newWorktreeContainer builds a worktree container holding one linked
// worktree of my-project, the layout a deleted worktree's siblings reveal.
func newWorktreeContainer(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mainRepo := filepath.Join(root, "my-project")
	worktreeGitDir := filepath.Join(mainRepo, ".git", "worktrees", "other-branch")
	mustMkdirAll(t, worktreeGitDir)
	container := filepath.Join(root, "worktrees", "my-project")
	sibling := filepath.Join(container, "other-branch")
	mustMkdirAll(t, sibling)
	mustWriteFile(t, filepath.Join(sibling, ".git"), "gitdir: "+worktreeGitDir+"\n")
	mustWriteFile(t, filepath.Join(worktreeGitDir, "commondir"), "../..\n")
	return container
}

// countSiblingProbes counts the entries of dir that a deleted cwd's sibling
// scan vets before it stats their .git entries.
func countSiblingProbes(t *testing.T, dir string) *atomic.Int64 {
	t.Helper()
	var probes atomic.Int64
	orig := probeGitfileTarget
	t.Cleanup(func() { probeGitfileTarget = orig })
	probeGitfileTarget = func(cleaned string) bool {
		if filepath.Base(cleaned) == ".git" &&
			filepath.Dir(filepath.Dir(cleaned)) == dir {
			probes.Add(1)
		}
		return orig(cleaned)
	}
	return &probes
}

// A deleted cwd under a directory far larger than any worktree container,
// such as a busy temp directory, must not vet and stat every entry. The cap
// is lowered so a few entries cross it; a container exactly at the cap is
// still scanned.
func TestExtractProjectFromCwd_DeletedPathUnderCrowdedDirectory(t *testing.T) {
	orig := maxSiblingScanEntries
	t.Cleanup(func() { maxSiblingScanEntries = orig })
	maxSiblingScanEntries = 8

	for _, tc := range []struct {
		name     string
		scratch  int
		want     string
		scanned  bool
		describe string
	}{
		{"at cap", 7, "my_project", true, "a container at the cap is scanned"},
		{"over cap", 8, "tauri_packaging", false, "a crowded directory is not a worktree container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The container already holds one linked worktree.
			container := newWorktreeContainer(t)
			for i := range tc.scratch {
				mustMkdirAll(t, filepath.Join(container, fmt.Sprintf("scratch-%04d", i)))
			}
			probes := countSiblingProbes(t, container)

			deleted := filepath.Join(container, "tauri-packaging")
			assert.Equal(t, tc.want, ExtractProjectFromCwd(deleted), tc.describe)
			assert.Equal(t, tc.scanned, probes.Load() > 0, tc.describe)
		})
	}
}

func TestExtractProjectFromCwd_DeletedNestedWorktreeNoCommondir(
	t *testing.T,
) {
	// When commondir is missing, repoRootFromGitFile falls back
	// to the strings.Cut marker check. The gitdir must be
	// normalized so the separator-based marker matches.
	root := t.TempDir()

	mainRepo := filepath.Join(root, "my-project")
	worktreeGitDir := filepath.Join(
		mainRepo, ".git", "worktrees", "other-branch",
	)
	mustMkdirAll(t, filepath.Join(mainRepo, ".git"))
	mustMkdirAll(t, worktreeGitDir)
	// No commondir file written.

	container := filepath.Join(root, "worktrees", "my-project")
	sibling := filepath.Join(container, "other-branch")
	mustMkdirAll(t, sibling)

	mustWriteFile(t, filepath.Join(sibling, ".git"),
		"gitdir: "+worktreeGitDir+"\n")

	deleted := filepath.Join(container, "tauri-packaging")

	assert.Equal(t, "my_project", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwd_DeletedNestedWorktreeDeep(
	t *testing.T,
) {
	// When the deleted worktree path includes subdirectories
	// (e.g. .../tauri-packaging/cmd/server), the walk must
	// reach the first existing ancestor before sibling detection.
	root := t.TempDir()

	mainRepo := filepath.Join(root, "my-project")
	mustMkdirAll(t, filepath.Join(
		mainRepo, ".git", "worktrees", "other-branch",
	))

	container := filepath.Join(root, "worktrees", "my-project")
	sibling := filepath.Join(container, "other-branch")
	mustMkdirAll(t, sibling)

	worktreeGitDir := filepath.Join(
		mainRepo, ".git", "worktrees", "other-branch",
	)
	mustWriteFile(t, filepath.Join(sibling, ".git"),
		"gitdir: "+worktreeGitDir+"\n")
	mustWriteFile(t, filepath.Join(worktreeGitDir, "commondir"),
		"../..\n")

	// Nested path inside a deleted worktree — neither
	// tauri-packaging/ nor cmd/server/ exist on disk.
	deep := filepath.Join(
		container, "tauri-packaging", "cmd", "server",
	)

	assert.Equal(t, "my_project", ExtractProjectFromCwd(deep),
		"ExtractProjectFromCwd(%q)", deep)
}

func TestExtractProjectFromCwd_SubmoduleSiblingIgnored(
	t *testing.T,
) {
	// A sibling directory with a submodule .git file (pointing
	// to .git/modules/) must not be mistaken for a linked
	// worktree. The function should return "" rather than the
	// submodule's repo root.
	root := t.TempDir()

	parentRepo := filepath.Join(root, "parent-repo")
	mustMkdirAll(t, filepath.Join(
		parentRepo, ".git", "modules", "sub-lib",
	))

	container := filepath.Join(root, "worktrees", "parent-repo")
	submod := filepath.Join(container, "sub-lib")
	mustMkdirAll(t, submod)

	// Submodule .git file: points to .git/modules/, not
	// .git/worktrees/.
	submodGitDir := filepath.Join(
		parentRepo, ".git", "modules", "sub-lib",
	)
	mustWriteFile(t, filepath.Join(submod, ".git"),
		"gitdir: "+submodGitDir+"\n")

	deleted := filepath.Join(container, "deleted-branch")

	// No worktree sibling found, falls back to basename.
	assert.Equal(t, "deleted_branch", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwd_UnrelatedSiblingWorktree(
	t *testing.T,
) {
	// When sibling worktrees belong to different repos, sibling
	// detection must bail out to avoid misattributing the path.
	root := t.TempDir()

	repoA := filepath.Join(root, "repo-a")
	mustMkdirAll(t, filepath.Join(
		repoA, ".git", "worktrees", "feature-a",
	))
	repoB := filepath.Join(root, "repo-b")
	mustMkdirAll(t, filepath.Join(
		repoB, ".git", "worktrees", "feature-b",
	))

	container := filepath.Join(root, "mixed")
	sibA := filepath.Join(container, "feature-a")
	sibB := filepath.Join(container, "feature-b")
	mustMkdirAll(t, sibA)
	mustMkdirAll(t, sibB)

	gitDirA := filepath.Join(
		repoA, ".git", "worktrees", "feature-a",
	)
	mustWriteFile(t, filepath.Join(sibA, ".git"),
		"gitdir: "+gitDirA+"\n")
	mustWriteFile(t, filepath.Join(gitDirA, "commondir"),
		"../..\n")

	gitDirB := filepath.Join(
		repoB, ".git", "worktrees", "feature-b",
	)
	mustWriteFile(t, filepath.Join(sibB, ".git"),
		"gitdir: "+gitDirB+"\n")
	mustWriteFile(t, filepath.Join(gitDirB, "commondir"),
		"../..\n")

	deleted := filepath.Join(container, "deleted-thing")

	// Siblings disagree, falls back to basename.
	assert.Equal(t, "deleted_thing", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwd_AncestorHasGitDir(
	t *testing.T,
) {
	// When the first existing ancestor has its own .git,
	// sibling detection must be skipped so the normal upward
	// walk finds it instead.
	root := t.TempDir()

	repo := filepath.Join(root, "my-repo")
	mustMkdirAll(t, filepath.Join(repo, ".git"))

	// A deleted path inside the repo.
	deleted := filepath.Join(repo, "deleted-subdir", "file")

	assert.Equal(t, "my_repo", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwd_RepoSiblingWithWorktree(
	t *testing.T,
) {
	// A container with a normal repo (.git dir) alongside a
	// linked worktree from a different project is not a
	// dedicated worktree container. Sibling detection must
	// bail out to avoid misattributing the deleted path.
	root := t.TempDir()

	normalRepo := filepath.Join(root, "container", "repo-a")
	mustMkdirAll(t, filepath.Join(normalRepo, ".git"))

	otherRepo := filepath.Join(root, "repo-b")
	mustMkdirAll(t, filepath.Join(
		otherRepo, ".git", "worktrees", "feature-b",
	))

	worktree := filepath.Join(root, "container", "feature-b")
	mustMkdirAll(t, worktree)
	gitDirB := filepath.Join(
		otherRepo, ".git", "worktrees", "feature-b",
	)
	mustWriteFile(t, filepath.Join(worktree, ".git"),
		"gitdir: "+gitDirB+"\n")
	mustWriteFile(t, filepath.Join(gitDirB, "commondir"),
		"../..\n")

	deleted := filepath.Join(root, "container", "deleted-dir")

	// Container has a normal repo child, not a worktree-only
	// container. Falls back to basename.
	assert.Equal(t, "deleted_dir", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwd_MainRepoWithOwnWorktrees(
	t *testing.T,
) {
	// A container with a main checkout (.git dir) alongside
	// linked worktrees of the SAME repo should still resolve
	// to the repo root, not fall back to basename.
	root := t.TempDir()

	mainRepo := filepath.Join(root, "container", "my-project")
	mustMkdirAll(t, filepath.Join(
		mainRepo, ".git", "worktrees", "feature",
	))

	worktree := filepath.Join(root, "container", "my-project-feature")
	mustMkdirAll(t, worktree)
	gitDir := filepath.Join(
		mainRepo, ".git", "worktrees", "feature",
	)
	mustWriteFile(t, filepath.Join(worktree, ".git"),
		"gitdir: "+gitDir+"\n")
	mustWriteFile(t, filepath.Join(gitDir, "commondir"),
		"../..\n")

	deleted := filepath.Join(
		root, "container", "my-project-hotfix",
	)

	// Main repo and worktree agree on same root.
	assert.Equal(t, "my_project", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwd_DeletedSiblingOfNormalRepo(
	t *testing.T,
) {
	// A deleted path next to a single normal repo (no linked
	// worktrees) must NOT be claimed by that repo. Without
	// worktree evidence, sibling detection should not fire.
	root := t.TempDir()

	container := filepath.Join(root, "container")
	normalRepo := filepath.Join(container, "my-project")
	mustMkdirAll(t, filepath.Join(normalRepo, ".git"))

	// Deleted path — just a former directory, not a worktree.
	deleted := filepath.Join(container, "scratch-old")

	assert.Equal(t, "scratch_old", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwd_UnrelatedDeletedNextToWorktreeRepo(
	t *testing.T,
) {
	// A repo that uses worktrees should NOT claim an unrelated
	// deleted sibling that doesn't match any worktree entry.
	root := t.TempDir()

	container := filepath.Join(root, "container")
	mainRepo := filepath.Join(container, "my-project")
	mustMkdirAll(t, filepath.Join(
		mainRepo, ".git", "worktrees", "feature-a",
	))

	// Deleted path that is NOT a worktree of this repo.
	deleted := filepath.Join(container, "scratch-old")

	assert.Equal(t, "scratch_old", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwd_DeletedOnlyWorktreeNextToMain(
	t *testing.T,
) {
	// When the only worktree is deleted but the main checkout
	// still exists with a .git/worktrees/ directory, sibling
	// detection should still resolve to the repo root.
	root := t.TempDir()

	container := filepath.Join(root, "container")
	mainRepo := filepath.Join(container, "my-project")
	mustMkdirAll(t, filepath.Join(
		mainRepo, ".git", "worktrees", "feature",
	))

	// Deleted worktree — not created on disk.
	deleted := filepath.Join(container, "feature")

	assert.Equal(t, "my_project", ExtractProjectFromCwd(deleted),
		"ExtractProjectFromCwd(%q)", deleted)
}

func TestExtractProjectFromCwdWithBranch_NestedWorktree(
	t *testing.T,
) {
	// When a nested worktree is deleted and the branch name
	// matches the directory name, the sibling-based git root
	// detection should resolve the correct project name.
	root := t.TempDir()

	mainRepo := filepath.Join(root, "agentsview")
	mustMkdirAll(t, filepath.Join(
		mainRepo, ".git", "worktrees", "fix-worktrees",
	))

	container := filepath.Join(root, "worktrees", "agentsview")
	sibling := filepath.Join(container, "fix-worktrees")
	mustMkdirAll(t, sibling)

	worktreeGitDir := filepath.Join(
		mainRepo, ".git", "worktrees", "fix-worktrees",
	)
	mustWriteFile(t, filepath.Join(sibling, ".git"),
		"gitdir: "+worktreeGitDir+"\n")
	mustWriteFile(t, filepath.Join(worktreeGitDir, "commondir"),
		"../..\n")

	// Deleted worktree where branch name = directory name.
	deleted := filepath.Join(container, "tauri-packaging")

	assert.Equal(t, "agentsview",
		ExtractProjectFromCwdWithBranch(deleted, "tauri-packaging"),
		"ExtractProjectFromCwdWithBranch(%q, %q)", deleted, "tauri-packaging")
}

func TestExtractProjectFromCwd_HostingWorktreeLayouts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tests := []struct {
		name  string
		parts []string
		want  string
	}{
		{
			name: "HostingWorktree",
			parts: []string{
				"worktrees", "github.com", "example-org",
				"sample-repo", "feature-branch",
			},
			want: "sample_repo",
		},
		{
			name: "HostingWorktreeSubdirectory",
			parts: []string{
				"worktrees", "github.com", "example-org",
				"sample-repo", "feature-branch", "internal", "parser",
			},
			want: "sample_repo",
		},
		{
			name: "NamespacedHostingWorktree",
			parts: []string{
				"worktrees", "github", "github.com", "example-org",
				"data-pipeline", "pr-17",
			},
			want: "data_pipeline",
		},
		{
			name: "NamespacedHostingWorktreeSubdirectory",
			parts: []string{
				"worktrees", "github", "github.com", "example-org",
				"data-pipeline", "pr-17", "cmd", "worker",
			},
			want: "data_pipeline",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cwd := filepath.Join(append([]string{root}, tt.parts...)...)
			assert.Equal(t, tt.want, ExtractProjectFromCwd(cwd))
		})
	}
}

func TestExtractProjectFromCwd_HostingLayoutInsideGitRepoPrefersRepo(
	t *testing.T,
) {
	root := t.TempDir()
	repo := filepath.Join(root, "outer-repo")
	cwd := filepath.Join(
		repo, "worktrees", "github.com", "example-org",
		"sample-repo", "fixture",
	)

	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustMkdirAll(t, cwd)

	assert.Equal(t, "outer_repo", ExtractProjectFromCwd(cwd))
}

func TestProjectFromWorktreeLayoutRequiresWorktreeLeaf(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tests := []string{
		filepath.Join(
			root, "worktrees", "github.com", "example-org", "sample-repo",
		),
		filepath.Join(
			root, "worktrees", "github", "github.com",
			"example-org", "sample-repo",
		),
	}

	for _, path := range tests {
		assert.Empty(t, projectFromWorktreeLayout(path), path)
	}
}

func TestExtractProjectFromCwdWithBranch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		cwd    string
		branch string
		want   string
	}{
		{
			name:   "OfflineWorktreePath",
			cwd:    filepath.FromSlash("/Users/user-a/code/agentsview-worktree-tool-call-arguments"),
			branch: "worktree-tool-call-arguments",
			want:   "agentsview",
		},
		{
			name:   "BranchWithSlash",
			cwd:    filepath.FromSlash("/Users/user-a/code/agentsview-feature-worktree-support"),
			branch: "feature/worktree-support",
			want:   "agentsview",
		},
		{
			name:   "MismatchNoTrim",
			cwd:    filepath.FromSlash("/Users/user-a/code/agentsview-hotfix"),
			branch: "feature/other",
			want:   "agentsview_hotfix",
		},
		{
			name:   "DefaultBranchNoTrim",
			cwd:    filepath.FromSlash("/Users/user-a/code/project-main"),
			branch: "main",
			want:   "project_main",
		},
		{
			// worktrunk's default layout: "<repo>.<sanitized branch>" next
			// to the main checkout.
			name:   "DotSeparatedSiblingWorktree",
			cwd:    filepath.FromSlash("/Users/user-a/code/sample-app.feat-https-proxy"),
			branch: "feat/https-proxy",
			want:   "sample_app",
		},
		{
			name:   "DotSeparatedSiblingWorktreeFlatBranch",
			cwd:    filepath.FromSlash("/Users/user-a/code/sample-app.rc-12-install-dir"),
			branch: "rc-12-install-dir",
			want:   "sample_app",
		},
		{
			name:   "DotInRepoNameDefaultBranchNoTrim",
			cwd:    filepath.FromSlash("/Users/user-a/code/example.site"),
			branch: "main",
			want:   "example.site",
		},
		{
			name:   "DotInRepoNameMismatchNoTrim",
			cwd:    filepath.FromSlash("/Users/user-a/code/example.site"),
			branch: "feature/other",
			want:   "example.site",
		},
		{
			name:   "SupersetWorktreeFlat",
			cwd:    filepath.FromSlash("/Users/user-a/.superset/worktrees/agentsview/tauri-packaging"),
			branch: "tauri-packaging",
			want:   "agentsview",
		},
		{
			name:   "SupersetWorktreeNested",
			cwd:    filepath.FromSlash("/Users/user-a/.superset/worktrees/agentsview/fix/worktrees"),
			branch: "fix/worktrees",
			want:   "agentsview",
		},
		{
			name:   "SupersetWorktreeContainerOnly",
			cwd:    filepath.FromSlash("/Users/user-a/.superset/worktrees/agentsview"),
			branch: "",
			want:   "agentsview",
		},
		{
			name:   "ConductorWorktreeFlat",
			cwd:    filepath.FromSlash("/Users/user-a/conductor/workspaces/my-app/feature-branch"),
			branch: "feature-branch",
			want:   "my_app",
		},
		{
			name:   "ConductorWorktreeNested",
			cwd:    filepath.FromSlash("/Users/user-a/conductor/workspaces/my-app/fix/auth-bug"),
			branch: "fix/auth-bug",
			want:   "my_app",
		},
		{
			name: "GenericClientGitHubWorktree",
			cwd: filepath.FromSlash(
				"/Users/user-a/.config/worktree-client/worktrees/github.com/example-org/sampleapp/pr-205",
			),
			branch: "fix-exited-agent-session-cleanup",
			want:   "sampleapp",
		},
		{
			name: "GenericClientGitHubWorktreeSubdir",
			cwd: filepath.FromSlash(
				"/Users/user-a/.config/worktree-client/worktrees/github.com/example-org/sampleapp/pr-205/internal/parser",
			),
			branch: "fix-exited-agent-session-cleanup",
			want:   "sampleapp",
		},
		{
			name: "GenericGitHubWorktreeNested",
			cwd: filepath.FromSlash(
				"/srv/worktrees/github.com/example-org/sample-service/fix-123/cmd/server",
			),
			branch: "fix-123",
			want:   "sample_service",
		},
		{
			name: "GenericGitHubRepositoryRootUsesFallback",
			cwd: filepath.FromSlash(
				"/srv/worktrees/github.com/example-org/sample-service",
			),
			want: "sample_service",
		},
		{
			name: "AdjacentGitHubWorktreesNameDoesNotMatch",
			cwd: filepath.FromSlash(
				"/srv/not-worktrees/github.com/example-org/sample-service/fix-123",
			),
			want: "fix_123",
		},
		{
			name: "CodexAppWorktree",
			cwd: filepath.FromSlash(
				"/Users/user-a/.codex/worktrees/44be/sampleapp/internal/parser",
			),
			branch: "fix-exited-agent-session-cleanup",
			want:   "sampleapp",
		},
		{
			name: "ClaudeRepoLocalWorktree",
			cwd: filepath.FromSlash(
				"/workspace/agentsview/.claude/worktrees/awesome-almeida-fddd4e",
			),
			branch: "awesome-almeida-fddd4e",
			want:   "agentsview",
		},
		{
			name: "RoborevCIWorktree",
			cwd: filepath.FromSlash(
				"/data/.roborev/ci-worktrees/widget/roborev-ci-101-1001",
			),
			branch: "",
			want:   "widget",
		},
		{
			name: "RoborevCIWorktreeBareGeneratedLeaf",
			cwd: filepath.FromSlash(
				"/data/.roborev/ci-worktrees/roborev-ci-101-1001",
			),
			branch: "",
			want:   "roborev_ci",
		},
		{
			name: "RoborevCIWorktreeDashRepoNormalized",
			cwd: filepath.FromSlash(
				"/data/.roborev/ci-worktrees/data-pipeline/roborev-ci-102-1002",
			),
			branch: "",
			want:   "data_pipeline",
		},
		{
			name: "RoborevCIWorktreeSubdir",
			cwd: filepath.FromSlash(
				"/data/.roborev/ci-worktrees/service/roborev-ci-103-1003/internal/foo",
			),
			branch: "",
			want:   "service",
		},
		{
			// A bare "ci-worktrees" directory NOT under .roborev is not a
			// roborev CI worktree: the anchored marker must not fire, so the
			// name falls back to the path basename instead of the repo part.
			name: "CIWorktreesDirNotUnderRoborevNotMatched",
			cwd: filepath.FromSlash(
				"/data/work/ci-worktrees/widget/build-123",
			),
			branch: "",
			want:   "build_123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want,
				ExtractProjectFromCwdWithBranch(tt.cwd, tt.branch),
				"ExtractProjectFromCwdWithBranch(%q, %q)", tt.cwd, tt.branch)
		})
	}
}

func TestForeignWindowsPathSkipsGitRoot(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("test is for non-Windows hosts only")
	}

	// On non-Windows, a Windows-style path like C:\repo\subdir
	// should NOT trigger findGitRepoRoot (which would walk the
	// process CWD). It should fall back to the basename.
	assert.Equal(t, "my_app",
		ExtractProjectFromCwdWithBranch(`C:\Users\dev\projects\my-app`, ""),
		"foreign Windows path")
}

func TestNativeWindowsPathUsesGitRoot(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("test is for Windows hosts only")
	}

	// On Windows, a drive-letter path inside a git repo should
	// still resolve to the repo root name, not the leaf dir.
	root := t.TempDir()
	repo := filepath.Join(root, "my-repo")
	subdir := filepath.Join(repo, "cmd", "server")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustMkdirAll(t, subdir)

	assert.Equal(t, "my_repo", ExtractProjectFromCwd(subdir),
		"native Windows git path")
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(path, 0o755), "MkdirAll(%q)", path)
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644),
		"WriteFile(%q)", path)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func skipIfNoGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available on PATH: %v", err)
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
}
