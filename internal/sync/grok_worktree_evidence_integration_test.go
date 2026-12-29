//go:build !windows

package sync_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/exportdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestGrokWorktreeRepositoryEvidenceSurvivesExport(t *testing.T) {
	type grokEvidenceCase struct {
		id, cwd, recorded, source string
		linked                    bool
	}
	testutil.IsolateGit(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	repo := filepath.Join(root, "repo")
	git("init", repo)
	git("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	wt := filepath.Join(root, "wt")
	git("-C", repo, "worktree", "add", "-b", "test-wt", wt)
	cases := []grokEvidenceCase{{"linked", wt, wt, repo, true}}
	repoAlias := filepath.Join(root, "repo-alias")
	require.NoError(t, os.Symlink(repo, repoAlias))
	require.NoError(t, os.Mkdir(filepath.Join(wt, "sub"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(repo, "sub"), 0o755))
	alias := filepath.Join(root, "alias")
	require.NoError(t, os.Symlink(wt, alias))
	nestedParent := filepath.Join(root, "parent")
	require.NoError(t, os.Mkdir(nestedParent, 0o755))
	nested := filepath.Join(nestedParent, "nested")
	git("-C", repo, "worktree", "add", "-b", "nested", nested)
	cases = append(cases,
		grokEvidenceCase{"main", repo, repo, "", false},
		grokEvidenceCase{"main-trailing", repo, repo + string(filepath.Separator), "", false},
		grokEvidenceCase{"linked-alias", wt, wt, repoAlias, true},
		grokEvidenceCase{"fork", wt, "", repo, true},
		grokEvidenceCase{"fork-subdir", filepath.Join(wt, "sub"), "", repo, false},
		grokEvidenceCase{"alias", alias, alias, repo, true},
		grokEvidenceCase{"nested", nested, nestedParent, repo, false},
		grokEvidenceCase{"outside-cwd", wt, repo, repo, false},
		grokEvidenceCase{"subdir", wt, wt, filepath.Join(repo, "sub"), false},
	)
	sessions := filepath.Join(root, "sessions")
	for _, tc := range cases {
		dir := filepath.Join(sessions, tc.id, tc.id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		extra := ""
		if tc.source != "" {
			extra = fmt.Sprintf(`,"session_kind":"worktree","source_workspace_dir":%q`, tc.source)
			if tc.recorded == "" {
				extra += `,"parent_session_id":"parent"`
			}
		}
		gitRoot := fmt.Sprintf("%q", tc.recorded)
		if tc.recorded == "" {
			gitRoot = "null"
		}
		summary := fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"git_root_dir":%s,"session_summary":"test","created_at":"2026-07-08T10:00:00Z","num_messages":1%s}`, tc.id, tc.cwd, gitRoot, extra)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(`{"params":{"update":{"usage":{"inputTokens":100,"outputTokens":10,"modelUsage":{"grok-4.5-build":{"inputTokens":100,"outputTokens":10}}}}}}`+"\n"), 0o644))
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {sessions}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, len(cases), engine.SyncAll(t.Context(), nil).Synced)

	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	snapshotByID := make(map[string]export.ProjectIdentityObservation)
	for _, snapshot := range snapshots {
		snapshotByID[snapshot.SessionID] = snapshot
	}
	for _, tc := range cases {
		snapshot, ok := snapshotByID["grok:"+tc.id]
		require.True(t, ok, tc.id)
		if tc.id == "main-trailing" {
			assert.True(t, snapshot.PathExact)
		}
		if tc.id == "subdir" {
			assert.Equal(t, wt, snapshot.RootPath)
			assert.Equal(t, wt, snapshot.RepositoryPath)
			assert.Equal(t, wt, snapshot.WorktreeRootPath)
		}
		if tc.source == "" {
			continue
		}
		if tc.linked {
			assert.Equal(t, repo, snapshot.RepositoryPath, tc.id)
		}
	}

	result, err := database.ExportSessionSummaries(t.Context(), exportdb.SessionExportOptions{Limit: 100, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	refs := make(map[string]export.ProjectReference)
	for _, row := range result.Rows {
		refs[row.ID] = row.ProjectReference
	}
	require.Equal(t, refs["grok:main"].Identity.RepositoryKey, refs["grok:linked"].Identity.RepositoryKey)
	require.Equal(t, refs["grok:main"].Identity.RepositoryKey, refs["grok:linked-alias"].Identity.RepositoryKey)
	require.NotNil(t, refs["grok:main-trailing"].Identity)
	assert.NotEmpty(t, refs["grok:main-trailing"].Identity.RepositoryKey)
	for _, tc := range cases {
		if tc.source == "" {
			continue
		}
		ref := refs["grok:"+tc.id]
		if tc.linked {
			assert.Equal(t, export.WorktreeLinked, ref.Worktree.Relationship, tc.id)
			require.NotNil(t, ref.Identity)
			assert.NotEmpty(t, ref.Identity.RepositoryKey)
		} else {
			assert.Equal(t, export.WorktreeUnknown, ref.Worktree.Relationship, tc.id)
		}
	}
}
