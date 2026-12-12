package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestGrokSourceRootEvidenceSurvivesExport(t *testing.T) {
	root := t.TempDir()
	sep := string(filepath.Separator)
	recorded := filepath.VolumeName(root) + sep + "recorded" + sep
	for _, tc := range []struct{ id, gitRoot string }{
		{"exact", recorded + "repo"},
		{"lossy", recorded + "\uFFFDrepo"},
	} {
		dir := filepath.Join(root, tc.id, tc.id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		summary := fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"git_root_dir":%q,"session_summary":"test root","created_at":"2026-07-08T10:00:00Z","updated_at":"2026-07-08T10:30:00Z","num_messages":1}`, tc.id, tc.gitRoot+sep+"subdir", tc.gitRoot)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o644))
		usage := `{"params":{"update":{"usage":{"inputTokens":100,"outputTokens":10,"modelUsage":{"grok-4.5-build":{"inputTokens":100,"outputTokens":10}}}}}}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(usage), 0o644))
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local"})
	require.GreaterOrEqual(t, engine.SyncAll(t.Context(), nil).Synced, 2)
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, snapshots, 2)
	for _, snapshot := range snapshots {
		if snapshot.SessionID == "grok:exact" {
			assert.Equal(t, filepath.ToSlash(recorded+"repo"), filepath.ToSlash(snapshot.RootPath))
			assert.True(t, snapshot.PathExact)
		} else {
			assert.False(t, snapshot.PathExact, snapshot.SessionID)
		}
	}
	result, err := database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 2)
	for _, row := range result.Rows {
		require.NotNil(t, row.ModelUsage)
		if row.ID == "grok:exact" {
			if assert.NotNil(t, row.ProjectReference.Identity) {
				assert.NotEmpty(t, row.ProjectReference.Identity.RootKey)
			}
		} else if row.ProjectReference.Identity != nil {
			assert.Empty(t, row.ProjectReference.Identity.RootKey)
		}
	}
}

// A legacy archive recorded a Grok cwd as the root and never verified it.
// Reparsing adopts the source's exact root when no other evidence disagrees,
// and keeps a root that was relocated or backed by a remote.
func TestGrokLegacyRecoveryAdoptsSourceRoot(t *testing.T) {
	root := t.TempDir()
	sep := string(filepath.Separator)
	recorded := filepath.VolumeName(root) + sep + "recorded" + sep
	cwd := recorded + "repo" + sep + "subdir"
	for _, id := range []string{"gone", "relocated", "remote"} {
		dir := filepath.Join(root, id, id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		summary := fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"git_root_dir":%q,"session_summary":"test root","created_at":"2026-07-08T10:00:00Z","updated_at":"2026-07-08T10:30:00Z","num_messages":1}`, id, cwd, recorded+"repo")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o644))
		usage := `{"params":{"update":{"usage":{"inputTokens":100,"outputTokens":10,"modelUsage":{"grok-4.5-build":{"inputTokens":100,"outputTokens":10}}}}}}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(usage), 0o644))
	}
	relocated := recorded + "moved"
	for _, resync := range []bool{false, true} {
		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local"})
		require.GreaterOrEqual(t, engine.SyncAll(t.Context(), nil).Synced, 3)
		require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
			// What a build before path evidence stored: the cwd as an unknown
			// root, repeated as its worktree root.
			if _, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
				SET path_exact = 0, root_path = ?, repository_path = '', worktree_root_path = ?,
					remote_resolution = 'unknown', key = 'sha256:legacy-cwd', git_remote = '', normalized_remote = ''`, cwd, cwd); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots SET root_path = ? WHERE session_id = 'grok:relocated'`, relocated); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
				SET remote_resolution = 'resolved', key = 'github.com/o/r', git_remote = 'https://github.com/o/r.git', normalized_remote = 'github.com/o/r'
				WHERE session_id = 'grok:remote'`); err != nil {
				return err
			}
			_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 224`)
			return err
		}))
		if resync {
			engine.ResyncAll(t.Context(), nil)
		} else {
			engine.SyncAll(t.Context(), nil)
		}
		snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
		require.NoError(t, err)
		require.Len(t, snapshots, 3)
		for _, snapshot := range snapshots {
			switch snapshot.SessionID {
			case "grok:gone":
				assert.Equal(t, filepath.ToSlash(recorded+"repo"), filepath.ToSlash(snapshot.RootPath), "resync=%v", resync)
				assert.True(t, snapshot.PathExact, "resync=%v", resync)
			case "grok:relocated":
				assert.Equal(t, filepath.ToSlash(relocated), filepath.ToSlash(snapshot.RootPath), "resync=%v", resync)
				assert.False(t, snapshot.PathExact, "resync=%v", resync)
			case "grok:remote":
				assert.Equal(t, "github.com/o/r", snapshot.NormalizedRemote, "resync=%v", resync)
				assert.Equal(t, filepath.ToSlash(cwd), filepath.ToSlash(snapshot.RootPath), "resync=%v", resync)
			}
		}
	}
}

func TestGrokWorktreeRepositoryEvidenceSurvivesExport(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	main := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktrees", "repo", "task")
	gitdir := filepath.Join(main, ".git", "worktrees", "task")
	require.NoError(t, os.MkdirAll(gitdir, 0o755))
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitdir), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("../.."), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(main, "sub"), 0o755))
	deleted := filepath.Join(root, "worktrees", "repo", "deleted")
	sessions := filepath.Join(root, "sessions")
	for _, tc := range []struct{ id, cwd, extra string }{
		{"main", main, ""},
		{"linked", worktree, fmt.Sprintf(`,"session_kind":"worktree","worktree_label":"task","source_workspace_dir":%q`, main)},
		{"subdir", worktree, fmt.Sprintf(`,"session_kind":"worktree","worktree_label":"task","source_workspace_dir":%q`, filepath.Join(main, "sub"))},
		{"unverified", filepath.Join(root, "worktrees", "repo", "unverified"), fmt.Sprintf(`,"session_kind":"worktree","worktree_label":"unverified","source_workspace_dir":%q`, filepath.Join(root, "missing"))},
		{"deleted", deleted, fmt.Sprintf(`,"session_kind":"worktree","worktree_label":"deleted","source_workspace_dir":%q`, main)},
		{"fork", worktree, fmt.Sprintf(`,"session_kind":"worktree","worktree_label":"task","source_workspace_dir":%q,"parent_session_id":"parent"`, main)},
	} {
		dir := filepath.Join(sessions, tc.id, tc.id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		summary := fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"git_root_dir":%q,"session_summary":"test","created_at":"2026-07-08T10:00:00Z","num_messages":1%s}`, tc.id, tc.cwd, tc.cwd, tc.extra)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(`{"params":{"update":{"usage":{"inputTokens":100,"outputTokens":10,"modelUsage":{"grok-4.5-build":{"inputTokens":100,"outputTokens":10}}}}}}`+"\n"), 0o644))
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {sessions}}, Machine: "local"})
	require.GreaterOrEqual(t, engine.SyncAll(t.Context(), nil).Synced, 3)
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	for _, s := range snapshots {
		if s.SessionID == "grok:unverified" {
			assert.Equal(t, export.WorktreeLinked, s.WorktreeRelationship)
			assert.Equal(t, filepath.Join(root, "missing"), s.RepositoryPath)
			assert.Equal(t, filepath.Join(root, "worktrees", "repo", "unverified"), s.WorktreeRootPath)
		}
		if s.SessionID == "grok:linked" || s.SessionID == "grok:fork" || s.SessionID == "grok:subdir" || s.SessionID == "grok:deleted" {
			assert.Equal(t, main, s.RepositoryPath)
			expectedRoot := worktree
			if s.SessionID == "grok:deleted" {
				expectedRoot = deleted
			}
			assert.Equal(t, expectedRoot, s.WorktreeRootPath)
			assert.Equal(t, export.WorktreeLinked, s.WorktreeRelationship)
			assert.True(t, s.PathExact)
		}
	}
	// Recreate the verified-root row stored before worktree associations were
	// recorded, then trigger the Grok data-version reparse.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots SET repository_path = root_path, worktree_root_path = '', worktree_relationship = 'unknown' WHERE session_id = 'grok:linked'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 225 WHERE id = 'grok:linked'`)
		return err
	}))
	engine.SyncAll(t.Context(), nil)
	result, err := database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	references := make(map[string]export.ProjectReference)
	for _, row := range result.Rows {
		references[row.ID] = row.ProjectReference
	}
	linked, mainRef := references["grok:linked"], references["grok:main"]
	require.NotNil(t, linked.Identity)
	require.NotNil(t, mainRef.Identity)
	require.Equal(t, export.WorktreeLinked, linked.Worktree.Relationship)
	require.Equal(t, mainRef.Identity.RepositoryKey, linked.Identity.RepositoryKey)
	require.NotEqual(t, mainRef.Identity.RootKey, linked.Identity.RootKey)
}
