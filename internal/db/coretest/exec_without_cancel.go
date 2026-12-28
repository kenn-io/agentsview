package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func StageCheckpointForCopyTest(
	tb testing.TB,
	database *db.DB,
	landing db.ArtifactCheckpointLanding,
	entries []db.ArtifactCheckpointSession,
	offset int64,
	complete bool,
) {
	tb.Helper()

	ctx := tb.Context()
	require.NoError(tb, database.BeginArtifactCheckpointStage(ctx, landing, 1))
	if complete {
		for start := 0; start < len(entries); start += db.MaxArtifactImportSessionPageSize {
			end := min(start+db.MaxArtifactImportSessionPageSize, len(entries))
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
