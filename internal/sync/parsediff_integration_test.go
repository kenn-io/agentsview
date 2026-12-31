package sync_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

// Integration tests for the report-only parse-diff mode. They are
// written strictly against the exported contract in parsediff.go and
// parsediff_report.go: assertions go through DiffClass buckets, the
// Field* name constants, and ParseDiffTotals — never through rendered
// strings, whose exact wording belongs to the renderer.

// TestParseDiffEngineRefusesWrites proves sub-item (4): the report-only
// engine NewDiffEngine returns must refuse the write entrypoints
// (SyncAll/ResyncAll and friends) so a ForceParse engine can never be
// driven into rewriting the archive. The refusal is a no-op (zero stats,
// nil error) and persists nothing.
func TestParseDiffEngineRefusesWrites(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	path := env.WriteClaudeSession(t, "test-proj", "pd-guard.jsonl",
		syncenv.ClaudeContent(
			"guard prompt with private configuration text",
			"guard reply",
		))

	diffEngine := syncenv.NewDiffEngine(t.Context(), env)
	ctx := t.Context()

	assert.Equal(t, sync.SyncStats{}, diffEngine.SyncAll(ctx, nil),
		"SyncAll on a report-only engine must be a no-op")
	assert.Equal(t, sync.SyncStats{}, diffEngine.ResyncAll(ctx, nil),
		"ResyncAll on a report-only engine must be a no-op")
	assert.Equal(t, sync.SyncStats{},
		diffEngine.SyncAllSince(ctx, time.Time{}, nil),
		"SyncAllSince on a report-only engine must be a no-op")
	assert.Equal(t, sync.SyncStats{},
		diffEngine.SyncRootsSince(ctx, nil, time.Time{}, nil),
		"SyncRootsSince on a report-only engine must be a no-op")
	stats, err := diffEngine.SyncThenRun(
		ctx, false, nil, func(forceFull bool) error {
			return env.DB.UpsertSession(ctx, db.Session{
				ID: "sync-then-run-wrote",
			})
		},
	)
	require.NoError(t, err,
		"SyncThenRun on a report-only engine should refuse cleanly")
	assert.Equal(t, sync.SyncStats{}, stats,
		"SyncThenRun on a report-only engine must be a no-op")
	require.Error(t, diffEngine.RunExclusive(func() error {
		return env.DB.UpsertSession(ctx, db.Session{
			ID: "run-exclusive-wrote",
		})
	}), "RunExclusive on a report-only engine must error")
	require.Error(t, diffEngine.SyncSingleSession("claude:pd-guard"),
		"SyncSingleSession on a report-only engine must error")

	// Nothing was written despite a discoverable source on disk.
	require.FileExists(t, path)
	all, err := env.DB.ListSessionsModifiedBetween(ctx, "", "", nil, nil)
	require.NoError(t, err, "list sessions")
	assert.Empty(t, all,
		"refused writes must not persist any session rows")

	// The real sync engine (ForceParse off) still syncs the same source,
	// proving the guard is scoped to report-only engines only.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})

	const sessionID = "pd-guard"
	syncenv.MutateDB(t, env,
		"UPDATE sessions SET secret_leak_count = 0, "+
			"secrets_rules_version = '', quality_signal_version = 0"+
			" WHERE id = ?", sessionID)
	syncenv.MutateDB(t, env,
		"DELETE FROM secret_findings WHERE session_id = ?", sessionID)
	require.Error(t, diffEngine.RecomputeSignals(ctx, sessionID),
		"RecomputeSignals on a report-only engine must error")
	syncenv.MutateDB(t, env,
		"UPDATE sessions SET secret_leak_count = 0, "+
			"secrets_rules_version = '', quality_signal_version = 0"+
			" WHERE id = ?", sessionID)
	syncenv.MutateDB(t, env,
		"DELETE FROM secret_findings WHERE session_id = ?", sessionID)
	require.Error(t, diffEngine.BackfillSignalComputer()(ctx, sessionID),
		"BackfillSignalComputer on a report-only engine must error")
	syncenv.MutateDB(t, env,
		"UPDATE sessions SET secret_leak_count = 0, "+
			"secrets_rules_version = '', quality_signal_version = 0"+
			" WHERE id = ?", sessionID)
	syncenv.MutateDB(t, env,
		"DELETE FROM secret_findings WHERE session_id = ?", sessionID)
	_, err = diffEngine.ScanSecrets(
		ctx, sync.SecretScanInput{Backfill: true}, nil,
	)
	require.Error(t, err,
		"ScanSecrets on a report-only engine must error")
	stored, err := env.DB.GetSessionFull(ctx, sessionID)
	require.NoError(t, err, "GetSessionFull after refused scans")
	require.NotNil(t, stored, "stored session after refused scans")
	assert.Zero(t, stored.SecretLeakCount,
		"refused scans must not update secret_leak_count")
	assert.Empty(t, stored.SecretsRulesVersion,
		"refused scans must not update secrets_rules_version")
	assert.Nil(t, stored.StoredQualitySignals(),
		"refused recompute must not update quality signals")
	findings, err := env.DB.SessionSecretFindings(ctx, sessionID)
	require.NoError(t, err, "SessionSecretFindings after refused scans")
	assert.Empty(t, findings,
		"refused scans must not persist secret findings")
}
