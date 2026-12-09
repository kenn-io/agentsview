package worktree

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchKnownLayout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		path     string
		want     PathLayoutMatch
		fallback bool
	}{
		{
			name: "claude nested worktree",
			path: "/work/app/.claude/worktrees/feat-1/sub/dir",
			want: PathLayoutMatch{
				Kind:      PathLayoutNested,
				Root:      "/work/app/.claude/worktrees/feat-1",
				RepoRoot:  "/work/app",
				MarkerDir: ".claude/worktrees",
				Leaf:      "feat-1",
			},
			fallback: true,
		},
		{
			name: "dot worktrees nested",
			path: "/work/app/.worktrees/fix-2",
			want: PathLayoutMatch{
				Kind:      PathLayoutNested,
				Root:      "/work/app/.worktrees/fix-2",
				RepoRoot:  "/work/app",
				MarkerDir: ".worktrees",
				Leaf:      "fix-2",
			},
			fallback: true,
		},
		{
			name: "t3code container worktree",
			path: "/users/dev/.t3code/worktrees/app/slot-1/pkg",
			want: PathLayoutMatch{
				Kind:         PathLayoutContainer,
				Root:         "/users/dev/.t3code/worktrees/app/slot-1",
				ContainerDir: "/users/dev/.t3code/worktrees/app",
				Leaf:         "slot-1",
			},
			fallback: true,
		},
		{
			name: "roborev repo container worktree",
			path: "/users/dev/.roborev/ci-worktrees/app/job-9",
			want: PathLayoutMatch{
				Kind:         PathLayoutContainer,
				Root:         "/users/dev/.roborev/ci-worktrees/app/job-9",
				ContainerDir: "/users/dev/.roborev/ci-worktrees/app",
				Leaf:         "job-9",
			},
			fallback: true,
		},
		{
			name: "roborev bare ci worktree barrier",
			path: "/users/dev/.roborev/ci-worktrees/roborev-ci-42-123456/src",
			want: PathLayoutMatch{
				Kind: PathLayoutBarrier,
				Root: "/users/dev/.roborev/ci-worktrees/roborev-ci-42-123456",
				Leaf: "roborev-ci-42-123456",
			},
			fallback: false,
		},
		{
			name: "repo dot worktrees container",
			path: "/work/app.worktrees/pr-12/internal",
			want: PathLayoutMatch{
				Kind:         PathLayoutContainer,
				Root:         "/work/app.worktrees/pr-12",
				ContainerDir: "/work/app.worktrees",
				Leaf:         "pr-12",
			},
			fallback: true,
		},
		{
			name: "codex opaque worktree",
			path: "/users/dev/.codex/worktrees/a1b2/app/cmd",
			want: PathLayoutMatch{
				Kind: PathLayoutOpaque,
				Root: "/users/dev/.codex/worktrees/a1b2/app",
				Leaf: "app",
			},
			fallback: true,
		},
		{
			name: "github worktrees opaque",
			path: "/work/worktrees/github.com/acme/app/branch-1/pkg",
			want: PathLayoutMatch{
				Kind: PathLayoutOpaque,
				Root: "/work/worktrees/github.com/acme/app/branch-1",
				Leaf: "branch-1",
			},
			fallback: true,
		},
		{
			name: "deepest nested layout wins over outer container",
			path: "/users/dev/.t3code/worktrees/app/slot-1/.claude/worktrees/inner/pkg",
			want: PathLayoutMatch{
				Kind:      PathLayoutNested,
				Root:      "/users/dev/.t3code/worktrees/app/slot-1/.claude/worktrees/inner",
				RepoRoot:  "/users/dev/.t3code/worktrees/app/slot-1",
				MarkerDir: ".claude/worktrees",
				Leaf:      "inner",
			},
			fallback: true,
		},
		{
			name: "windows separators normalized",
			path: `C:\work\app\.claude\worktrees\feat-win\sub`,
			want: PathLayoutMatch{
				Kind:      PathLayoutNested,
				Root:      "C:/work/app/.claude/worktrees/feat-win",
				RepoRoot:  "C:/work/app",
				MarkerDir: ".claude/worktrees",
				Leaf:      "feat-win",
			},
			fallback: true,
		},
		{
			name:     "container without leaf does not match",
			path:     "/users/dev/.t3code/worktrees/app",
			want:     PathLayoutMatch{},
			fallback: false,
		},
		{
			name:     "plain directory does not match",
			path:     "/work/app/src",
			want:     PathLayoutMatch{},
			fallback: false,
		},
		{
			name:     "empty path does not match",
			path:     "",
			want:     PathLayoutMatch{},
			fallback: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := MatchKnownLayout(tc.path)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.fallback, got.EligibleForFallback())
		})
	}
}

func TestPathWithinRoot(t *testing.T) {
	assert.True(t, PathWithinRoot("/work/app", "/work/app"))
	assert.True(t, PathWithinRoot("/work/app/sub/dir", "/work/app"))
	assert.True(t, PathWithinRoot(`C:\work\app\sub`, `C:/work/app/`))
	assert.False(t, PathWithinRoot("/work/app-other", "/work/app"))
	assert.False(t, PathWithinRoot("/work", "/work/app"))
	assert.False(t, PathWithinRoot("", "/work/app"))
	assert.False(t, PathWithinRoot("/work/app", ""))
}

func TestResolveProjectRoot(t *testing.T) {
	project, root, ok := ResolveProjectRoot("/pool", LayoutPattern, "{repo}/*", "/pool/app/slot-1/sub")
	require.True(t, ok)
	assert.Equal(t, "app", project)
	assert.Equal(t, "/pool/app/slot-1", root)

	project, root, ok = ResolveProjectRoot("/pool", LayoutRepoDotWorktrees, "", "/pool/app.worktrees/pr-7/pkg")
	require.True(t, ok)
	assert.Equal(t, "app", project)
	assert.Equal(t, "/pool/app.worktrees/pr-7", root)

	_, _, ok = ResolveProjectRoot("/pool", LayoutPattern, "{repo}/*", "/pool/app")
	assert.False(t, ok)
}
