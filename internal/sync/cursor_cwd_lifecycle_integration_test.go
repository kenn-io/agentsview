package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestSyncEngineCursorUnavailableChangedTranscriptPreservesCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspace := t.TempDir()
	sessionID := "cccccccc-dddd-4eee-8fff-000000000000"
	path := filepath.Join(
		root, "Users-helix-Code-app", "agent-transcripts", sessionID+".jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"before"}}`+"\n",
	), 0o644))
	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			syncenv.CursorProviderFactoryForTest(t),
		},
	})
	t.Cleanup(func() { e.Close() })

	e.SyncAll(t.Context(), nil)
	fullID := "cursor:" + sessionID
	stored, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Cwd)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET cwd = ? WHERE id = ?", workspace, fullID)
		return err
	}))

	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"after"}}`+"\n",
	), 0o644))
	changedAt := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, changedAt, changedAt))
	filtered := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs:          map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:            "local",
		IncludeCwdPrefixes: []string{workspace},
		ProviderFactories: []parser.ProviderFactory{
			syncenv.CursorProviderFactoryForTest(t),
		},
	})
	t.Cleanup(func() { filtered.Close() })
	require.NoError(t, filtered.SyncSingleSessionContext(
		t.Context(), fullID,
	))
	stats := filtered.LastSyncStats()
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)

	stored, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, workspace, stored.Cwd)
}

func TestResyncCursorUnavailablePreservesArchiveCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "app")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "12121212-3434-4567-8899-aaaaaaaaaaaa"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"resync archive"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	initial := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	initial.SyncAll(t.Context(), nil)
	initial.Close()

	rebuild := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			syncenv.CursorProviderFactoryForTest(t),
		},
	})
	t.Cleanup(func() { rebuild.Close() })
	stats := rebuild.ResyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)

	stored, err := d.GetSession(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, workspace, stored.Cwd)
}

func TestResyncCursorFilteredCwdSurvivesOrphanCopy(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	oldWorkspace := filepath.Join(workspaceRoot, "Code", "old")
	newWorkspace := filepath.Join(workspaceRoot, "Code", "new")
	projectDir := syncenv.EncodeCursorProjectDir(oldWorkspace)
	sessionID := "23232323-4545-4676-8999-bbbbbbbbbbbb"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(oldWorkspace, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"resync filtered"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	initial := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	initial.SyncAll(t.Context(), nil)
	initial.Close()

	rebuild := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs:          map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:            "local",
		IncludeCwdPrefixes: []string{oldWorkspace},
		ProviderFactories: []parser.ProviderFactory{
			syncenv.UnavailableCursorFactory{
				Base: syncenv.CursorProviderFactoryForTest(t),
				Resolution: parser.SourceCwdResolution{
					State: parser.SourceCwdResolved, Path: newWorkspace,
				},
			},
		},
	})
	t.Cleanup(func() { rebuild.Close() })
	stats := rebuild.ResyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	assert.NotZero(t, stats.CwdUpdated)

	stored, err := d.GetSession(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, newWorkspace, stored.Cwd)
}

func TestSyncEngineCursorResolvedFilteredCwdIsReconciled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	oldWorkspace := filepath.Join(workspaceRoot, "Code", "old")
	workspace := filepath.Join(workspaceRoot, "Code", "new")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "abababab-cdcd-4efe-8111-121212121212"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"filtered resolved"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	initial := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	initial.SyncAll(t.Context(), nil)
	initial.Close()
	fullID := "cursor:" + sessionID
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET cwd = ? WHERE id = ?", oldWorkspace, fullID)
		return err
	}))
	require.NoError(t, os.MkdirAll(workspace, 0o755))

	emitter := &syncfixture.Emitter{}
	filtered := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs:          map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:            "local",
		IncludeCwdPrefixes: []string{oldWorkspace},
		Emitter:            emitter,
	})
	t.Cleanup(func() { filtered.Close() })
	stats := filtered.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	assert.NotZero(t, stats.CwdUpdated)

	stored, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, workspace, stored.Cwd)

	// Removing the workspace changes only its metadata; a partial poll must
	// still notify clients without scanning unrelated parent links.
	require.NoError(t, os.RemoveAll(workspace))
	emitter.Reset()
	stats, _, err = filtered.ReconcileWatchRootsWithStats(
		t.Context(), []string{root}, false, nil,
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Synced)
	assert.NotZero(t, stats.CwdUpdated)
	assert.Zero(t, filtered.LastReconciliationResult().Metrics.GlobalLinkPasses)
	assert.Equal(t, []string{"sessions"}, emitter.Scopes())
	stored, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Cwd)
}

func TestSyncEngineCursorOversizedTranscriptReconcilesWorkspace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "app")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "eeeeeeee-ffff-4000-8111-222222222222"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"oversized"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	t.Cleanup(func() { e.Close() })

	e.SyncAll(t.Context(), nil)
	fullID := "cursor:" + sessionID
	first, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Empty(t, first.Cwd)

	// Seed the hash-empty state before the final workspace-only transition.
	require.NoError(t, os.Truncate(path, 10<<20+1))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_hash = '' WHERE id = ?", fullID,
		)
		return err
	}))
	e.SyncAll(t.Context(), nil)
	hash, ok := d.GetSessionFileHash(t.Context(), fullID)
	assert.True(t, ok)
	assert.Empty(t, hash)

	require.NoError(t, os.MkdirAll(workspace, 0o755))
	e.SyncAll(t.Context(), nil)

	second, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, second)
	hash, ok = d.GetSessionFileHash(t.Context(), fullID)
	assert.True(t, ok)
	assert.Empty(t, hash)
	assert.Equal(t, workspace, second.Cwd)
	assert.Less(t, d.GetSessionDataVersion(t.Context(), fullID), db.CurrentDataVersion())
}

func TestSyncEngineCursorNoneSingleSessionClearsFilteredCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "app")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "ffffffff-0000-4111-8222-333333333333"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"single session"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	e.SyncAll(t.Context(), nil)
	e.Close()
	fullID := "cursor:" + sessionID
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET cwd = ? WHERE id = ?", workspace, fullID)
		return err
	}))

	filtered := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs:          map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:            "local",
		IncludeCwdPrefixes: []string{workspaceRoot},
	})
	t.Cleanup(func() { filtered.Close() })
	require.NoError(t, filtered.SyncSingleSessionContext(
		t.Context(), fullID,
	))
	stats := filtered.LastSyncStats()
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)

	stored, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Cwd)
}

func TestSyncEngineCursorRemoteClearsStoredCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "app")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "11111111-2222-4333-8444-555555555555"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"remote"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	local := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	local.SyncAll(t.Context(), nil)
	local.Close()
	fullID := "cursor:" + sessionID
	stored, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, workspace, stored.Cwd)

	remote := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			syncenv.CursorProviderFactoryForTest(t, parser.SourceCwdRemote),
		},
	})
	t.Cleanup(func() { remote.Close() })
	stats := remote.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)

	stored, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Empty(t, stored.Cwd)
}

func TestSyncEngineCursorSourceMissingRevivalPreservesCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "app")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "22222222-3333-4444-8555-666666666666"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"before revive"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	t.Cleanup(func() { e.Close() })
	e.SyncAll(t.Context(), nil)
	fullID := "cursor:" + sessionID
	stored, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, workspace, stored.Cwd)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET source_missing_at = 'now' WHERE id = ?",
			fullID,
		)
		return err
	}))

	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"after revive"}}`+"\n",
	), 0o644))
	changedAt := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, changedAt, changedAt))
	stats := e.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)

	stored, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Nil(t, stored.DeletedAt)
	assert.Equal(t, workspace, stored.Cwd)
}

func TestSyncEngineCursorUnchangedTranscriptFollowsWorkspaceLifecycle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "app")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	content := []byte(`{"role":"user","message":{"content":"workspace lifecycle"}}` + "\n")
	require.NoError(t, os.WriteFile(path, content, 0o644))
	before, err := os.Stat(path)
	require.NoError(t, err)

	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	e.SyncAll(t.Context(), nil)
	first, err := d.GetSession(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Empty(t, first.Cwd)

	require.NoError(t, os.MkdirAll(workspace, 0o755))
	after, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, before.Size(), after.Size())
	assert.Equal(t, before.ModTime(), after.ModTime())

	e.SyncAllSince(t.Context(), before.ModTime().Add(time.Second), nil)
	second, err := d.GetSession(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Equal(t, workspace, second.Cwd)

	e.Close()
	cold := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	t.Cleanup(func() { cold.Close() })
	cold.SyncAll(t.Context(), nil)
	third, err := d.GetSession(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, third)
	assert.Equal(t, workspace, third.Cwd)

	require.NoError(t, os.RemoveAll(workspace))
	otherWorkspace := filepath.Join(workspaceRoot, "Code-app")
	require.NoError(t, os.MkdirAll(otherWorkspace, 0o755))
	fourthStats := cold.SyncAll(t.Context(), nil)
	assert.Zero(t, fourthStats.Failed)
	assert.False(t, fourthStats.Aborted)
	fourth, err := d.GetSession(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, fourth)
	assert.Equal(t, otherWorkspace, fourth.Cwd)
}

func TestSyncEngineCursorCompleteNoneAndAmbiguousClearStoredCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "app")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"clear cwd"}}`+"\n",
	), 0o644))
	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs:          map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:            "local",
		IncludeCwdPrefixes: []string{workspaceRoot},
	})
	t.Cleanup(func() { e.Close() })

	require.NoError(t, os.MkdirAll(workspace, 0o755))
	stats := e.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	fullID := "cursor:" + sessionID
	session, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, workspace, session.Cwd)

	require.NoError(t, os.RemoveAll(workspace))
	stats = e.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	session, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Empty(t, session.Cwd)

	require.NoError(t, os.MkdirAll(workspace, 0o755))
	stats = e.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	session, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, workspace, session.Cwd)

	require.NoError(t, os.MkdirAll(filepath.Join(workspaceRoot, "Code-app"), 0o755))
	stats = e.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	session, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Empty(t, session.Cwd)
}
