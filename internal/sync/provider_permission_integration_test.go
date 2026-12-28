package sync_test

import (
	"bytes"
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

// TestPermissionDeniedWarpRootCompletesUpgradeAndPreservesSessions reproduces
// issue #3693: an unreadable Warp database (macOS TCC EPERM) must not block
// scoped archive upgrades, startup reconciliation, or audit reconciliation,
// must not tombstone previously archived Warp sessions under that root (while
// still marking genuinely removed conversations from a readable sibling root
// as source-missing), and must log the warning once per engine.
func TestPermissionDeniedWarpRootCompletesUpgradeAndPreservesSessions(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root Unix")
	}
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	ctx := t.Context()

	// Seed two real Warp DBs: one will become unreadable, and the sibling stays
	// readable (serving as a positive control for baseline admission + removal).
	deniedRoot := t.TempDir()
	deniedWarp := syncenv.CreateWarpDB(t, deniedRoot)
	deniedWarp.AddConversation(t, "conv-denied", "2026-06-01 12:00:00", "hello from denied db")

	healthyRoot := t.TempDir()
	healthyWarp := syncenv.CreateWarpDB(t, healthyRoot)
	healthyWarp.AddConversation(t, "conv-keep", "2026-06-01 12:00:00", "stay in healthy db")
	healthyWarp.AddConversation(t, "conv-removed", "2026-06-01 12:00:00", "will be deleted from healthy db")

	// Set up healthy Claude sessions alongside the Warp roots (one stays, one
	// will be removed as a positive control for tombstone reconciliation).
	claudeRoot := t.TempDir()
	claudeProject := filepath.Join(claudeRoot, "-work-proj")
	require.NoError(t, os.MkdirAll(claudeProject, 0o755))
	claudeFile := filepath.Join(claudeProject, "sess-healthy.jsonl")
	claudeJSONL := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"sess-healthy","cwd":"/work/proj","timestamp":"2026-06-01T10:00:00Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"sess-healthy","timestamp":"2026-06-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(claudeFile, []byte(claudeJSONL), 0o644))
	removedClaudeFile := filepath.Join(claudeProject, "sess-removed.jsonl")
	removedClaudeJSONL := strings.Join([]string{
		`{"type":"user","uuid":"u2","sessionId":"sess-removed","cwd":"/work/proj","timestamp":"2026-06-01T10:02:00Z","message":{"role":"user","content":"bye"}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","sessionId":"sess-removed","timestamp":"2026-06-01T10:02:01Z","message":{"role":"assistant","content":[{"type":"text","text":"goodbye"}]}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(removedClaudeFile, []byte(removedClaudeJSONL), 0o644))

	// First import while both Warp DBs are readable establishes ownership
	// baselines for all sessions.
	seedEngine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentWarp:   {deniedRoot, healthyRoot},
			parser.AgentClaude: {claudeRoot},
		},
		Machine: "local",
	})
	seedStats := seedEngine.SyncAll(ctx, nil)
	seedEngine.Close()
	require.True(t, seedStats.ProcessingComplete())
	require.NoError(t, deniedWarp.DB.Close())

	// Deny reads on the first Warp DB and remove the control Claude file.
	require.NoError(t, os.Chmod(deniedWarp.Path, 0o000))
	t.Cleanup(func() { _ = os.Chmod(deniedWarp.Path, 0o600) })
	require.NoError(t, os.Remove(removedClaudeFile))

	// Seed a pending scoped upgrade (simulating 0.48 -> 0.50).
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`,
			db.CurrentDataVersion(),
		)
		return err
	}))
	pending, err := database.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	require.True(t, pending)

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentWarp:   {deniedRoot, healthyRoot},
			parser.AgentClaude: {claudeRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(sync.WithStartupReconciliation(ctx), nil)
	assert.Zero(t, stats.Failed)
	assert.True(t, stats.ProcessingComplete(), "permission-denied Warp DB must not fail startup sync")
	assert.True(t, stats.AuthoritativeDiscoveryComplete())
	assert.True(t, engine.StartupReconciled(), "startup_pending must clear")
	require.NotEmpty(t, stats.Warnings)
	assert.Contains(t, strings.Join(stats.Warnings, "\n"), "warp")
	assert.Contains(t, strings.Join(stats.Warnings, "\n"), deniedWarp.Path)
	assert.Contains(t, strings.Join(stats.Warnings, "\n"), "disabled_agents")

	pending, err = database.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending, "upgrade_pending must clear even when Warp DB is permission-denied")

	claudeSess, err := database.GetSession(ctx, "sess-healthy")
	require.NoError(t, err)
	require.NotNil(t, claudeSess, "healthy providers must still sync")

	// Audit / watch-root reconciliation must succeed, preserve the denied DB's
	// session, and mark the removed Claude control session as source-missing.
	err = engine.ReconcileWatchRoots(ctx, []string{deniedRoot, healthyRoot, claudeRoot}, false)
	require.NoError(t, err, "audit reconciliation must not fail on a permission-denied Warp DB")

	deniedSess, err := database.GetSessionFull(ctx, "warp:conv-denied")
	require.NoError(t, err)
	require.NotNil(t, deniedSess)
	assert.Nil(t, deniedSess.SourceMissingAt, "stored Warp session under unreadable root must not be marked source_missing_at")

	removedClaude, err := database.GetSessionFull(ctx, "sess-removed")
	require.NoError(t, err)
	require.NotNil(t, removedClaude)
	assert.NotNil(t, removedClaude.SourceMissingAt, "positive control: removed Claude session must be marked source_missing_at")

	// Add a new conversation to the healthy sibling Warp DB after the upgrade
	// has finished, import it via a plain SyncAll while deniedRoot is still
	// unreadable, and verify its ownership baseline is flushed immediately
	// before any ReconcileWatchRoots runs.
	healthyWarp.AddConversation(t, "conv-added-while-denied", "2026-06-01 12:05:00", "added while sibling denied")
	repeatStats := engine.SyncAll(ctx, nil)
	assert.Zero(t, repeatStats.Failed)
	assert.True(t, repeatStats.ProcessingComplete())

	addedWarpSess, err := database.GetSessionFull(ctx, "warp:conv-added-while-denied")
	require.NoError(t, err)
	require.NotNil(t, addedWarpSess, "healthy sibling Warp DB must still sync while another Warp root is denied")
	ownership, err := database.ListActiveSessionSourceOwnershipScopesPage(
		ctx, "local", string(parser.AgentWarp),
		[]db.StoredSourcePathHintScope{{Path: healthyRoot}},
		db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	expectedAddedPath := parser.VirtualSourcePath(healthyWarp.Path, "conv-added-while-denied")
	foundBaseline := false
	for _, row := range ownership {
		if row.FilePath == expectedAddedPath {
			foundBaseline = true
			break
		}
	}
	assert.True(t, foundBaseline, "SyncAll must flush healthy sibling ownership baseline even when another Warp root is denied")

	// Running ReconcileWatchRoots again must not spam debug.log.
	require.NoError(t, engine.ReconcileWatchRoots(ctx, []string{deniedRoot, healthyRoot, claudeRoot}, false))
	assert.Equal(t, 1, strings.Count(logBuf.String(), "skipping warp"),
		"permission-denied warning must be logged once per root per engine")

	// Restore read permissions on deniedRoot and delete the conversation that
	// was synced while deniedRoot was unreadable: removal now marks source_missing_at.
	require.NoError(t, os.Chmod(deniedWarp.Path, 0o600))
	_, err = healthyWarp.DB.ExecContext(ctx, `DELETE FROM ai_queries WHERE conversation_id = 'conv-added-while-denied'`)
	require.NoError(t, err)
	_, err = healthyWarp.DB.ExecContext(ctx, `DELETE FROM agent_conversations WHERE conversation_id = 'conv-added-while-denied'`)
	require.NoError(t, err)
	require.NoError(t, engine.ReconcileWatchRoots(ctx, []string{deniedRoot, healthyRoot, claudeRoot}, false))

	removedWarp, err := database.GetSessionFull(ctx, "warp:conv-added-while-denied")
	require.NoError(t, err)
	require.NotNil(t, removedWarp)
	assert.NotNil(t, removedWarp.SourceMissingAt, "healthy sibling baseline flushed during denied pass must enable source_missing_at on later removal")
}

// TestPermissionDeniedOpenCodeWALReconciliationPreservesMembers verifies that
// reconciling a WAL or member path of an OpenCode DB whose listing returns an
// unscoped permission error withholds physical proof for the DB so archived
// members never receive source_missing_at.
func TestPermissionDeniedOpenCodeWALReconciliationPreservesMembers(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root Unix")
	}
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj", "/work/opencode-app")
	seedOpenCodeSQLiteTextSession(t, oc, "proj", "sess-1", 1779012000000, 1779012030000, "p1", "a1")
	seedOpenCodeSQLiteTextSession(t, oc, "proj", "sess-2", 1779012040000, 1779012070000, "p2", "a2")

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.True(t, stats.ProcessingComplete())
	require.Equal(t, 2, stats.Synced)
	require.NoError(t, oc.DB.Close())

	dbPath := filepath.Join(env.OpencodeDir, "opencode.db")
	walPath := dbPath + "-wal"
	require.NoError(t, os.WriteFile(walPath, []byte("wal"), 0o600))
	require.NoError(t, os.Chmod(dbPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(dbPath, 0o600) })

	require.NoError(t, env.Engine.ReconcileWatchRoots(t.Context(), []string{walPath}, false))

	for _, id := range []string{"opencode:sess-1", "opencode:sess-2"} {
		sess, err := env.DB.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Nil(t, sess.SourceMissingAt, "unreadable OpenCode DB must not tombstone %s on WAL reconciliation", id)
	}
}

// TestPermissionDeniedFileProviderRootsDegradeGracefully proves that a
// permission-denied root or subdirectory of a file provider without
// PartialDiscovery (Amp across roots, Pi within one root) warns instead of
// failing the pass, and never tombstones sessions imported before the denial,
// including readable ones discovery skipped after aborting.
func TestPermissionDeniedFileProviderRootsDegradeGracefully(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root Unix")
	}
	t.Parallel()

	ampSession := func(id string) []byte {
		return []byte(`{"id":"` + id + `","created":1779012000000,"messages":[{"role":"user","content":[{"type":"text","text":"hello amp"}]},{"role":"assistant","content":[{"type":"text","text":"hi from amp"}]}]}`)
	}
	badRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(badRoot, "T-denied-amp.json"), ampSession("T-denied-amp"), 0o644))
	goodRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(goodRoot, "T-healthy-amp.json"), ampSession("T-healthy-amp"), 0o644))

	partialRoot := t.TempDir()
	goodSub := filepath.Join(partialRoot, "--work-good--")
	badSub := filepath.Join(partialRoot, "--work-denied--")
	require.NoError(t, os.MkdirAll(goodSub, 0o755))
	require.NoError(t, os.MkdirAll(badSub, 0o755))
	piJSONL := strings.Join([]string{
		`{"type":"session","id":"sess-sub","timestamp":"2026-06-01T10:00:00Z","cwd":"/work/good"}`,
		`{"type":"message","id":"m1","timestamp":"2026-06-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(goodSub, "2026-06-01T10-00-00Z_sess-sub.jsonl"), []byte(piJSONL), 0o644))

	for _, tc := range []struct {
		name     string
		agent    parser.AgentType
		roots    []string
		deny     string
		sessions []string
	}{
		{"multi-root", parser.AgentAmp, []string{badRoot, goodRoot}, badRoot, []string{"amp:T-denied-amp", "amp:T-healthy-amp"}},
		{"single-root", parser.AgentAmp, []string{badRoot}, badRoot, []string{"amp:T-denied-amp"}},
		{"denied-subdirectory", parser.AgentPi, []string{partialRoot}, badSub, []string{"pi:sess-sub"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			database, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "test.db")))
			require.NoError(t, err)
			t.Cleanup(func() { _ = database.Close() })
			cfg := sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{tc.agent: tc.roots},
				Machine:   "local",
			}
			seed := sync.NewEngine(ctx, database, cfg)
			seedStats := seed.SyncAll(ctx, nil)
			seed.Close()
			require.True(t, seedStats.ProcessingComplete())
			for _, id := range tc.sessions {
				sess, err := database.GetSessionFull(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, sess, "seed import must store %s", id)
			}

			require.NoError(t, os.Chmod(tc.deny, 0o000))
			t.Cleanup(func() { _ = os.Chmod(tc.deny, 0o755) })

			engine := sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(sync.WithStartupReconciliation(ctx), nil)
			assert.Zero(t, stats.Failed)
			assert.True(t, stats.ProcessingComplete(), "permission-denied file provider path must not fail the pass")
			assert.True(t, engine.StartupReconciled())
			assert.Contains(t, strings.Join(stats.Warnings, "\n"), "disabled_agents")
			require.NoError(t, engine.ReconcileWatchRoots(ctx, tc.roots, false))
			require.NoError(t, engine.ReconcileWatchRoots(ctx, tc.roots, true))
			for _, id := range tc.sessions {
				sess, err := database.GetSessionFull(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Nil(t, sess.SourceMissingAt, "%s must not be tombstoned while its provider path is unreadable", id)
			}
		})
	}
}

// TestPermissionDeniedKiroRootDoesNotHideCorruptSibling covers full sync with
// an untraversable Kiro root next to a root holding a malformed database: the
// denial alone would degrade to a warning, but the corrupt database must
// still fail discovery so a pending archive upgrade is not cleared.
func TestPermissionDeniedKiroRootDoesNotHideCorruptSibling(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root Unix")
	}
	t.Parallel()
	ctx := t.Context()
	deniedRoot := t.TempDir()
	require.NoError(t, os.Chmod(deniedRoot, 0o000))
	t.Cleanup(func() { _ = os.Chmod(deniedRoot, 0o700) })
	corruptRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(corruptRoot, "data.sqlite3"), []byte("not a sqlite database"), 0o600))

	database, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "test.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`,
			db.CurrentDataVersion(),
		)
		return err
	}))
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentKiro: {deniedRoot, corruptRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(sync.WithStartupReconciliation(ctx), nil)
	assert.Positive(t, stats.Failed)
	assert.False(t, stats.ProcessingComplete(), "corrupt Kiro database must fail discovery even beside a denied root")
	pending, err := database.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.True(t, pending, "archive upgrade must stay pending while a Kiro database is corrupt")
}
