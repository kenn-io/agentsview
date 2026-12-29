package projectdb_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
)

func TestResolveWorktreePattern(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, pattern, cwd, project string
	}{
		{"dot suffix branch", "/code", "{repo}.*", "/code/sample-app.abc1", "sample_app"},
		{"dot suffix nested", "/code", "{repo}.*", "/code/sample-app.abc1/packages/foo", "sample_app"},
		{"dot suffix splits at first dot", "/code", "{repo}.*", "/code/sample-app.v1.2", "sample_app"},
		{"dot suffix plain checkout", "/code", "{repo}.*", "/code/sample-app", ""},
		{"dot suffix empty suffix", "/code", "{repo}.*", "/code/sample-app.", ""},
		{"dot suffix hidden folder", "/code", "{repo}.*", "/code/.hidden/feature.branch", ""},
		{"root with repo folders", "/worktrees", "{repo}/*", "/worktrees/sample-app/feature-x/src", "sample_app"},
		{"repo folder without worktree", "/worktrees", "{repo}/*", "/worktrees/sample-app", ""},
		{"worktrees inside repo", "/code", "{repo}/.claude/worktrees/*", "/code/sample-app/.claude/worktrees/fix-1", "sample_app"},
		{"main checkout is not a worktree", "/code", "{repo}/.claude/worktrees/*", "/code/sample-app/src", ""},
		{"repo folder only", "/code", "{repo}", "/code/sample-app/src", "sample_app"},
		{"literal prefix in segment", "/code", "wt-{repo}", "/code/wt-sample-app/src", "sample_app"},
		{"repo takes the shortest match", "/code", "{repo}-*", "/code/sample-app-42", "sample"},
		{"leading wildcard leaves the shortest repo", "/code", "wt*-{repo}", "/code/wt-a-sample", "sample"},
		{"prefix itself", "/code", "{repo}/*", "/code", ""},
		{"prefix boundary", "/code", "{repo}.*", "/code-other/foo.bar", ""},
		{"clean path", "/code/./", "{repo}.*", "/code/other/../sample-app.dev/", "sample_app"},
		{"windows", `C:\code\`, "{repo}.*", `C:\code\sample-app.dev\packages`, "sample_app"},
		{"UNC share root", `\\host\share`, "{repo}.*", `\\host\share\sample-app.dev`, "sample_app"},
		{"regex characters are literal", "/code", "{repo}+(*)", "/code/sample-app+(1)", "sample_app"},
		{"regex characters do not match other text", "/code", "{repo}+(*)", "/code/sample-appp1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, ok := db.ResolveWorktreeProjectFromMappings([]db.WorktreeProjectMapping{
				{PathPrefix: tc.prefix, Layout: projectdb.WorktreeMappingLayoutPattern, Pattern: tc.pattern, Enabled: true},
			}, tc.cwd, "original")
			if tc.project == "" {
				assert.False(t, ok)
				assert.Equal(t, "original", project)
			} else {
				assert.True(t, ok)
				assert.Equal(t, tc.project, project)
			}
		})
	}
}

func TestRepoDotWorktreesLayoutMatchesItsPattern(t *testing.T) {
	for _, cwd := range []string{
		"/code/sample-app.worktrees/feature/src",
		"/code/sample-app.worktrees",
		"/code/sample-app/feature",
		"/code/.worktrees/feature",
	} {
		t.Run(cwd, func(t *testing.T) {
			layoutProject, layoutOK := db.ResolveWorktreeProjectFromMappings([]db.WorktreeProjectMapping{
				{PathPrefix: "/code", Layout: projectdb.WorktreeMappingLayoutRepoDotWorktrees, Enabled: true},
			}, cwd, "original")
			patternProject, patternOK := db.ResolveWorktreeProjectFromMappings([]db.WorktreeProjectMapping{
				{PathPrefix: "/code", Layout: projectdb.WorktreeMappingLayoutPattern, Pattern: "{repo}.worktrees/*", Enabled: true},
			}, cwd, "original")
			assert.Equal(t, layoutOK, patternOK)
			assert.Equal(t, layoutProject, patternProject)
		})
	}
}
