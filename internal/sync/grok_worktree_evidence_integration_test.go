//go:build !windows

package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestGrokWorktreeRepositoryEvidenceSurvivesExport(t *testing.T) {
	testGrokWorktreeEvidence(t, "matrix")
}
func TestGrokWorktreeRepositoryKeys(t *testing.T)   { testGrokWorktreeEvidence(t, "keys") }
func TestGrokWorktreeRemoteConflict(t *testing.T)   { testGrokWorktreeEvidence(t, "remote") }
func TestGrokDeletedWorktreeKeepsLink(t *testing.T) { testGrokWorktreeEvidence(t, "deleted") }

func testGrokWorktreeEvidence(t *testing.T, mode string) {
	t.Helper()
	testutil.IsolateGit(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	repo := filepath.Join(root, "repo")
	git("init", repo)
	git("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	require.NoError(t, os.Mkdir(filepath.Join(repo, "sub"), 0755))
	wt := filepath.Join(root, "wt")
	git("-C", repo, "worktree", "add", "-b", "test-wt", wt)
	alias := filepath.Join(root, "alias")
	require.NoError(t, os.Symlink(wt, alias))
	nestedParent := filepath.Join(root, "parent")
	require.NoError(t, os.Mkdir(nestedParent, 0755))
	nested := filepath.Join(nestedParent, "nested")
	git("-C", repo, "worktree", "add", "-b", "nested", nested)
	deleted := filepath.Join(root, "deleted")
	git("-C", repo, "worktree", "add", "-b", "deleted", deleted)
	require.NoError(t, os.RemoveAll(deleted))
	clone := filepath.Join(root, "clone")
	git("clone", repo, clone)
	broken := filepath.Join(root, "broken")
	git("-C", repo, "worktree", "add", "-b", "broken", broken)
	require.NoError(t, os.Remove(filepath.Join(broken, ".git")))
	repo2 := filepath.Join(root, "repo2")
	git("init", repo2)
	git("-C", repo2, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	wt2 := filepath.Join(root, "wt2")
	git("-C", repo2, "worktree", "add", "-b", "test-wt2", wt2)
	cases := []struct {
		id, cwd, recorded, source string
		linked                    bool
	}{
		{"main", repo, repo, "", false},
		{"linked", wt, wt, repo, true}, {"slash", wt, wt + string(filepath.Separator), repo, true},
		{"alias", alias, alias, repo, true}, {"nested", nested, nestedParent, repo, false},
		{"broken", broken, broken, repo, false}, {"ordinary", filepath.Join(repo, "sub"), filepath.Join(repo, "sub"), repo, false},
		{"gone", filepath.Join(root, "gone"), filepath.Join(root, "gone"), filepath.Join(root, "missing"), false},
		{"deleted", filepath.Join(root, "deleted"), filepath.Join(root, "deleted"), repo, false},
		{"subdir", wt, wt, filepath.Join(repo, "sub"), false}, {"resumed", wt, wt, repo, true},
		{"clone", clone, clone, repo, false}, {"other", wt2, wt2, repo2, true},
	}
	sessions := filepath.Join(root, "sessions")
	for _, tc := range cases {
		dir := filepath.Join(sessions, tc.id, tc.id)
		require.NoError(t, os.MkdirAll(dir, 0755))
		extra := ""
		if tc.source != "" {
			extra = fmt.Sprintf(`,"session_kind":"worktree","source_workspace_dir":%q`, tc.source)
		}
		if tc.id == "resumed" {
			extra += `,"parent_session_id":"main"`
		}
		summary := fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"git_root_dir":%q,"session_summary":"test","created_at":"2026-07-08T10:00:00Z","num_messages":1%s}`, tc.id, tc.cwd, tc.recorded, extra)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(`{"params":{"update":{"usage":{"inputTokens":100,"outputTokens":10,"modelUsage":{"grok-4.5-build":{"inputTokens":100,"outputTokens":10}}}}}}`+"\n"), 0644))
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {sessions}}, Machine: "local"})
	require.Equal(t, len(cases), engine.SyncAll(t.Context(), nil).Synced)
	if mode == "matrix" {
		snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
		require.NoError(t, err)
		snapshotByID := make(map[string]export.ProjectIdentityObservation)
		for _, snapshot := range snapshots {
			snapshotByID[snapshot.SessionID] = snapshot
		}
		for _, tc := range cases {
			snapshot, ok := snapshotByID["grok:"+tc.id]
			require.True(t, ok, tc.id)
			if tc.source == "" {
				continue
			}
			if tc.linked {
				want := repo
				if tc.id == "other" {
					want = repo2
				}
				assert.Equal(t, want, snapshot.RepositoryPath, tc.id)
			} else {
				assert.Equal(t, snapshot.RootPath, snapshot.RepositoryPath, tc.id)
			}
		}
	}

	result, err := database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 100, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	refs := make(map[string]export.ProjectReference)
	for _, row := range result.Rows {
		refs[row.ID] = row.ProjectReference
	}
	if mode == "matrix" {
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
		return
	}
	if mode == "keys" {
		require.Equal(t, refs["grok:main"].Identity.RepositoryKey, refs["grok:linked"].Identity.RepositoryKey)
		require.NotEqual(t, refs["grok:other"].Identity.RepositoryKey, refs["grok:linked"].Identity.RepositoryKey)
		return
	}
	if mode == "remote" {
		// An older snapshot may predate discovery of the worktree relationship.
		// A different repository at the same paths cannot verify that relationship.
		require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
			SET repository_path = root_path, worktree_relationship = 'unknown', git_remote = 'https://github.com/example/old.git', normalized_remote = 'github.com/example/old', remote_resolution = 'resolved', key = 'github.com/example/old'
			WHERE session_id = 'grok:other'`)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 225 WHERE id = 'grok:other'`)
			return err
		}))
		git("-C", repo2, "remote", "add", "origin", "https://github.com/example/new.git")
		engine = sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {sessions}}, Machine: "local"})
		engine.SyncAll(t.Context(), nil)
		result, err = database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 100, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
		require.NoError(t, err)
		foundOther := false
		for _, row := range result.Rows {
			if row.ID == "grok:other" {
				foundOther = true
				assert.Equal(t, export.WorktreeUnknown, row.ProjectReference.Worktree.Relationship)
				assert.Equal(t, "github.com/example/old", row.ProjectReference.Identity.NormalizedRemote)
			}
		}
		require.True(t, foundOther)
		snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
		require.NoError(t, err)
		for _, snapshot := range snapshots {
			if snapshot.SessionID == "grok:other" {
				assert.Equal(t, wt2, snapshot.RepositoryPath)
			}
		}
		return
	}
	snapshotsBefore, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	var before export.ProjectIdentityObservation
	for _, snapshot := range snapshotsBefore {
		if snapshot.SessionID == "grok:linked" {
			before = snapshot
		}
	}
	require.Equal(t, export.WorktreeLinked, before.WorktreeRelationship)
	require.NoError(t, os.RemoveAll(wt))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 225 WHERE id = 'grok:linked'`)
		return err
	}))
	engine = sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {sessions}}, Machine: "local"})
	engine.SyncAll(t.Context(), nil)
	snapshotsAfter, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	found := false
	for _, snapshot := range snapshotsAfter {
		if snapshot.SessionID == "grok:linked" {
			found = true
			require.Equal(t, before.WorktreeRelationship, snapshot.WorktreeRelationship)
		}
	}
	require.True(t, found)
	result, err = database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 100, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	for _, row := range result.Rows {
		if row.ID == "grok:linked" {
			require.Equal(t, export.WorktreeLinked, row.ProjectReference.Worktree.Relationship)
			require.Equal(t, refs[row.ID].Identity.RepositoryKey, row.ProjectReference.Identity.RepositoryKey)
			return
		}
	}
	t.Fatal("linked session missing after reparse")
}
