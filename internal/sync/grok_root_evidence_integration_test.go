package sync_test

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestGrokSymlinkCheckoutUpgrade(t *testing.T) {
	ctx := t.Context()
	checkout, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(checkout, ".git"), 0o755))
	alias := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(checkout, alias); runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skipf("symlink creation requires Windows privileges: %v", err)
	} else {
		require.NoError(t, err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "session", "session")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	summary := fmt.Sprintf(`{"info":{"id":"session","cwd":%q},"git_root_dir":%q,"session_summary":"test root","created_at":"2026-07-08T10:00:00Z","updated_at":"2026-07-08T10:30:00Z","num_messages":1}`, alias, alias)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(`{"params":{"update":{"usage":{"inputTokens":100,"outputTokens":10,"modelUsage":{"grok-4.5-build":{"inputTokens":100,"outputTokens":10}}}}}}`+"\n"), 0o644))
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local"}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE session_project_identity_snapshots SET path_exact = 0 WHERE session_id = 'grok:session'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 226; PRAGMA user_version = 226`)
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	database, err = db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.False(t, database.NeedsResync())
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	require.NoError(t, database.SetSyncState(ctx, "artifact_local_installation_id", "this-machine"))
	database.SetReportingMachine("this-machine")
	page, err := database.ExportSessionSummaries(ctx, db.SessionExportOptions{Fields: []string{"id", "project_root"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	assert.Equal(t, "grok:session", page.Rows[0].ID)
	assert.Equal(t, checkout, page.Rows[0].ProjectRoot)
}

func TestGrokSourceRootEvidenceSurvivesExport(t *testing.T) {
	root := t.TempDir()
	sep := string(filepath.Separator)
	recorded := filepath.VolumeName(root) + sep + "recorded" + sep
	for _, tc := range []struct{ id, gitRoot string }{
		{"exact", recorded + "repo"},
		{"spaced", recorded + "repo "},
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
	require.GreaterOrEqual(t, engine.SyncAll(t.Context(), nil).Synced, 3)
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, snapshots, 3)
	for _, snapshot := range snapshots {
		if snapshot.SessionID == "grok:exact" || snapshot.SessionID == "grok:spaced" {
			want := recorded + "repo"
			if snapshot.SessionID == "grok:spaced" {
				want += " "
			}
			assert.Equal(t, filepath.ToSlash(want), filepath.ToSlash(snapshot.RootPath))
			assert.True(t, snapshot.PathExact)
		} else {
			assert.False(t, snapshot.PathExact, snapshot.SessionID)
		}
	}
}

// A legacy archive recorded a Grok cwd as the root and never verified it.
// Reparsing adopts the source's exact root when no other evidence disagrees,
// including a cwd that is the root itself, and keeps a root that was
// relocated or backed by a remote.
func TestGrokLegacyRecoveryAdoptsSourceRoot(t *testing.T) {
	root := t.TempDir()
	sep := string(filepath.Separator)
	recorded := filepath.VolumeName(root) + sep + "recorded" + sep
	cwd := recorded + "repo" + sep + "subdir"
	cwds := map[string]string{"gone": cwd, "equal": recorded + "repo", "relocated": cwd, "remote": cwd, "populated": cwd, "checkout": cwd}
	for id, cwd := range cwds {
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
		require.GreaterOrEqual(t, engine.SyncAll(t.Context(), nil).Synced, 6)
		require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
			// What a build before path evidence stored: the cwd as an unknown
			// root, repeated as its worktree root.
			for id, cwd := range cwds {
				if _, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
					SET path_exact = 0, root_path = ?, repository_path = '', worktree_root_path = ?,
						remote_resolution = 'unknown', key = 'sha256:legacy-cwd', git_remote = '', normalized_remote = ''
					WHERE session_id = ?`, cwd, cwd, "grok:"+id); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots SET root_path = ? WHERE session_id = 'grok:relocated'`, relocated); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
				SET root_path = ?, repository_path = ?, worktree_root_path = '', remote_resolution = 'resolved', key = 'github.com/o/r', git_remote = 'https://github.com/o/r.git', normalized_remote = 'github.com/o/r'
				WHERE session_id = 'grok:populated'`, recorded+"repo", recorded+"repo"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
				SET root_path = ?, repository_path = ?, worktree_root_path = ?, remote_resolution = 'resolved'
				WHERE session_id = 'grok:checkout'`, recorded+"repo", recorded+"repo", recorded+"repo"); err != nil {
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
		require.Len(t, snapshots, 6)
		for _, snapshot := range snapshots {
			switch snapshot.SessionID {
			case "grok:gone", "grok:equal":
				assert.Equal(t, filepath.ToSlash(recorded+"repo"), filepath.ToSlash(snapshot.RootPath), "resync=%v", resync)
				assert.True(t, snapshot.PathExact, "resync=%v", resync)
			case "grok:relocated":
				assert.Equal(t, filepath.ToSlash(relocated), filepath.ToSlash(snapshot.RootPath), "resync=%v", resync)
				assert.False(t, snapshot.PathExact, "resync=%v", resync)
			case "grok:remote":
				assert.Equal(t, "github.com/o/r", snapshot.NormalizedRemote, "resync=%v", resync)
				assert.Equal(t, filepath.ToSlash(cwd), filepath.ToSlash(snapshot.RootPath), "resync=%v", resync)
			case "grok:populated":
				assert.Equal(t, filepath.ToSlash(recorded+"repo"), filepath.ToSlash(snapshot.RepositoryPath), "resync=%v", resync)
				assert.True(t, snapshot.PathExact, "resync=%v", resync)
			case "grok:checkout":
				assert.Equal(t, filepath.ToSlash(recorded+"repo"), filepath.ToSlash(snapshot.RootPath), "resync=%v", resync)
				assert.Equal(t, filepath.ToSlash(recorded+"repo"), filepath.ToSlash(snapshot.RepositoryPath), "resync=%v", resync)
				assert.True(t, snapshot.PathExact, "resync=%v", resync)
			}
		}
	}
}
