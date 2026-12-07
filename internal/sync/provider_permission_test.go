package sync

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// TestPermissionDeniedSQLiteErrorCompletesStartupOnAllPlatforms exercises the
// sqlite3.Error{SystemErrno: EPERM} path without relying on POSIX chmod so it
// runs everywhere (including Windows and root containers).
func TestPermissionDeniedSQLiteErrorCompletesStartupOnAllPlatforms(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	ctx := t.Context()
	root := t.TempDir()
	dbPath := filepath.Join(root, parser.WarpDBFilename)
	storedPath := parser.VirtualSourcePath(dbPath, "conv-existing")
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID:               "warp:conv-existing",
		Project:          "proj",
		Machine:          "local",
		Agent:            string(parser.AgentWarp),
		FilePath:         &storedPath,
		MessageCount:     1,
		UserMessageCount: 1,
		DataVersion:      db.CurrentDataVersion(),
	}))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`,
			db.CurrentDataVersion(),
		)
		return err
	}))

	permErr := fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
		Code:        sqlite3.ErrCantOpen,
		SystemErrno: syscall.EPERM,
	})
	provider := &failingDBBackedProvider{
		Def:        parser.AgentDef{Type: parser.AgentWarp, DisplayName: "Warp", FileBased: false},
		err:        permErr,
		failOnCall: 1,
	}
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentWarp: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			failingDBBackedFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(WithStartupReconciliation(ctx), nil)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, stats.providerFailures)
	assert.True(t, stats.ProcessingComplete())
	assert.True(t, stats.AuthoritativeDiscoveryComplete())
	assert.True(t, engine.StartupReconciled())
	pending, err := database.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)

	provider.failOnCall = 2
	require.NoError(t, engine.ReconcileWatchRoots(ctx, []string{root}, false))
	warpSess, err := database.GetSession(ctx, "warp:conv-existing")
	require.NoError(t, err)
	require.NotNil(t, warpSess)
	assert.Nil(t, warpSess.DeletedAt, "stored Warp session under unreadable root must not be tombstoned")
}

// TestPermissionDeniedWarpRootCompletesUpgradeAndPreservesSessions reproduces
// issue #3693: an unreadable Warp database (macOS TCC EPERM) must not block
// scoped archive upgrades, startup reconciliation, or audit reconciliation,
// must not tombstone previously archived Warp sessions under that root, and
// must log the warning once rather than on every sync pass.
func TestPermissionDeniedWarpRootCompletesUpgradeAndPreservesSessions(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root Unix")
	}
	database := openTestDB(t)
	ctx := t.Context()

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

	// Set up an unreadable Warp root that already has a stored session in the archive.
	warpRoot := t.TempDir()
	warpDB := filepath.Join(warpRoot, parser.WarpDBFilename)
	require.NoError(t, os.WriteFile(warpDB, []byte("locked"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(warpDB, 0o600) })

	storedPath := parser.VirtualSourcePath(warpDB, "conv-existing")
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID:               "warp:conv-existing",
		Project:          "proj",
		Machine:          "local",
		Agent:            string(parser.AgentWarp),
		FilePath:         &storedPath,
		MessageCount:     1,
		UserMessageCount: 1,
		DataVersion:      db.CurrentDataVersion(),
	}))

	// Set up a healthy Claude session alongside the unreadable Warp root.
	claudeRoot := t.TempDir()
	claudeProject := filepath.Join(claudeRoot, "-work-proj")
	require.NoError(t, os.MkdirAll(claudeProject, 0o755))
	claudeFile := filepath.Join(claudeProject, "sess-healthy.jsonl")
	claudeJSONL := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"sess-healthy","cwd":"/work/proj","timestamp":"2026-06-01T10:00:00Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"sess-healthy","timestamp":"2026-06-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(claudeFile, []byte(claudeJSONL), 0o644))

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentWarp:   {warpRoot},
			parser.AgentClaude: {claudeRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(WithStartupReconciliation(ctx), nil)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, stats.providerFailures)
	assert.True(t, stats.ProcessingComplete(), "permission-denied Warp DB must not fail startup sync")
	assert.True(t, stats.AuthoritativeDiscoveryComplete())
	assert.True(t, engine.StartupReconciled(), "startup_pending must clear")
	require.NotEmpty(t, stats.Warnings)
	assert.Contains(t, strings.Join(stats.Warnings, "\n"), "warp")
	assert.Contains(t, strings.Join(stats.Warnings, "\n"), warpDB)
	assert.Contains(t, strings.Join(stats.Warnings, "\n"), "disabled_agents")

	pending, err = database.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending, "upgrade_pending must clear even when Warp DB is permission-denied")

	claudeSess, err := database.GetSession(ctx, "sess-healthy")
	require.NoError(t, err)
	require.NotNil(t, claudeSess, "healthy providers must still sync")

	// Audit / watch-root reconciliation must succeed and must NOT tombstone the stored Warp session.
	err = engine.ReconcileWatchRoots(ctx, []string{warpRoot, claudeRoot}, false)
	require.NoError(t, err, "audit reconciliation must not fail on a permission-denied Warp DB")

	warpSess, err := database.GetSession(ctx, "warp:conv-existing")
	require.NoError(t, err)
	require.NotNil(t, warpSess)
	assert.Nil(t, warpSess.DeletedAt, "stored Warp session under unreadable root must not be tombstoned")

	// Running SyncAll and ReconcileWatchRoots again must not spam debug.log.
	_ = engine.SyncAll(ctx, nil)
	require.NoError(t, engine.ReconcileWatchRoots(ctx, []string{warpRoot, claudeRoot}, false))
	assert.Equal(t, 1, strings.Count(logBuf.String(), "skipping warp"),
		"permission-denied warning must be logged once per root per engine")
}

func TestNonPermissionProviderDiscoveryFailureNamesProviderWithoutDoubleCount(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	ctx := t.Context()
	root := t.TempDir()
	cause := errors.New("database disk image is malformed")
	provider := &failingDBBackedProvider{
		Def:        parser.AgentDef{Type: parser.AgentWarp, DisplayName: "Warp", FileBased: false},
		err:        cause,
		failOnCall: 1,
	}
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentWarp: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			failingDBBackedFactory{provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentWarp: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(ctx, nil)
	assert.Zero(t, stats.Failed, "provider listing failure must not double-count as a failed session file")
	assert.Equal(t, 1, stats.providerFailures)
	assert.False(t, stats.AuthoritativeDiscoveryComplete())
	assert.False(t, stats.ProcessingComplete())

	incomplete := stats.IncompleteCause()
	assert.NotContains(t, incomplete, "session file could not be read")
	assert.Contains(t, incomplete, "1 agent could not list their session files")
	assert.Contains(t, incomplete, "warp")
	assert.Contains(t, incomplete, "database disk image is malformed")
	assert.Contains(t, incomplete, "disabled_agents")

	provider.failOnCall = 2
	err := engine.ReconcileWatchRoots(ctx, []string{root}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider discoveries failed")
	assert.Contains(t, err.Error(), "warp")
	assert.Contains(t, err.Error(), "database disk image is malformed")
}
