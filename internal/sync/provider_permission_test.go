package sync

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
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
	// Establish an active ownership baseline so a broken tombstone guard would
	// actually mark source_missing_at on this session.
	baseline := []db.SessionSourcePath{{Agent: string(parser.AgentWarp), FilePath: storedPath}}
	require.NoError(t, database.ReplaceActiveSessionSourceBaselines(ctx, "local", baseline, baseline))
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
	warpSess, err := database.GetSessionFull(ctx, "warp:conv-existing")
	require.NoError(t, err)
	require.NotNil(t, warpSess)
	assert.Nil(t, warpSess.SourceMissingAt, "stored Warp session under unreadable root must not be marked source_missing_at")
}

func TestNonPermissionProviderDiscoveryFailureNamesProvider(t *testing.T) {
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
	assert.Positive(t, stats.Failed, "genuine provider discovery failure must fail stats.Failed for archive replacement guards")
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

func TestIncompleteCauseDoesNotMislabelProcessingFailuresAsListingFailures(t *testing.T) {
	t.Parallel()
	var stats SyncStats
	stats.recordProviderProcessingFailure()
	stats.recordProviderProcessingFailure()

	cause := stats.IncompleteCause()
	assert.Contains(t, cause, "2 session files could not be read")
	assert.NotContains(t, cause, "could not list their session files")
}
