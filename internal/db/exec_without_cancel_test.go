package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func stageCheckpointForCopyTest(
	tb testing.TB,
	database *DB,
	landing ArtifactCheckpointLanding,
	entries []ArtifactCheckpointSession,
	offset int64,
	complete bool,
) {
	tb.Helper()

	ctx := tb.Context()
	require.NoError(tb, database.BeginArtifactCheckpointStage(ctx, landing, 1))
	if complete {
		for start := 0; start < len(entries); start += MaxArtifactImportSessionPageSize {
			end := min(start+MaxArtifactImportSessionPageSize, len(entries))
			require.NoError(tb, database.StageArtifactCheckpointSessions(
				ctx, landing, entries[start:end],
			))
		}
		require.NoError(tb, database.CompleteArtifactCheckpointStage(
			ctx, landing, len(entries),
		))
		return
	}
	require.NoError(tb, database.StageArtifactCheckpointSessionPage(
		ctx, landing, entries, 0, offset,
	))
}

func TestExecWithoutCancelDropsTempTableWithCanceledContext(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "test.db")
	pool, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open sqlite")
	defer pool.Close()

	baseCtx := t.Context()
	conn, err := pool.Conn(baseCtx)
	require.NoError(t, err, "pin sqlite connection")
	defer conn.Close()

	_, err = conn.ExecContext(baseCtx, `
		CREATE TEMP TABLE _test_cleanup (
			id TEXT PRIMARY KEY
		)`)
	require.NoError(t, err, "create temp table")

	ctx, cancel := context.WithCancel(baseCtx)
	cancel()

	_, err = ExecWithoutCancel(ctx, conn,
		"DROP TABLE IF EXISTS _test_cleanup")
	require.NoError(t, err, "drop with canceled context")

	_, err = conn.ExecContext(baseCtx, `
		CREATE TEMP TABLE _test_cleanup (
			id TEXT PRIMARY KEY
		)`)
	require.NoError(t, err, "recreate temp table after cleanup")
}
