package frictiondb_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestFxRetryEvidenceUpgradePreservesSessionIdentity(t *testing.T) {
	t.Parallel()
	const oldVersion, newVersion = 221, 222
	const sessionID = "fx:retry-session"
	ctx := t.Context()
	assert.Equal(t, []parser.AgentType{parser.AgentFx}, db.ScopedDataVersionProviders(oldVersion, newVersion))
	database := dbtest.OpenTestDB(t)
	root := filepath.Join("..", "..", "parser", "testdata", "fx-retry")
	cfg := sync.EngineConfig{
		Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, FrictionEnabled: true,
	}
	engine := sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	_, err := engine.BackfillFriction(ctx)
	require.NoError(t, err)
	engine.Close()
	source := database.GetSessionFilePath(ctx, sessionID)
	require.NotEmpty(t, source)

	// Model a 221 archive of the same unchanged transcript without the parser's
	// file-result evidence. Keep its source freshness and session identity.
	require.NoError(t, database.SetSessionDataVersion(ctx, sessionID, oldVersion))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_result_events SET source = 'tool_result'
			WHERE session_id = ? AND source IN (?, ?)`, sessionID,
			parser.FXCompleteFileResultSourcePrefix+"read_file", parser.FXCompleteFileResultSourcePrefix+"edit_file"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", oldVersion))
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.False(t, reopened.NeedsResync(), "fx must reparse in place")
	assert.Equal(t, oldVersion, reopened.GetSessionDataVersion(ctx, sessionID))
	filter := frictiondb.FrictionFindingFilter{SessionID: sessionID, Kind: "error"}
	before, _, err := reopened.ListFrictionFindings(ctx, filter)
	require.NoError(t, err)
	require.Len(t, before, 3)
	assert.Nil(t, before[0].Retry)
	engine = sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	_, err = engine.BackfillFriction(ctx)
	require.NoError(t, err)
	assert.Equal(t, source, reopened.GetSessionFilePath(ctx, sessionID))
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(ctx, sessionID))
	findings, _, err := reopened.ListFrictionFindings(ctx, filter)
	require.NoError(t, err)
	require.Len(t, findings, 3)
	assert.Equal(t, &db.FrictionRetry{MessageOrdinal: 11, CallIndex: 1}, findings[0].Retry)
	assert.Nil(t, findings[2].Retry)
}
