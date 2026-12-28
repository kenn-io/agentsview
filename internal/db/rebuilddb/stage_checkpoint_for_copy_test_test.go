package rebuilddb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/artifactdb"
)

func stageCheckpointForCopyTest(
	tb testing.TB,
	database *db.DB,
	landing artifactdb.ArtifactCheckpointLanding,
	entries []artifactdb.ArtifactCheckpointSession,
	offset int64,
	complete bool,
) {
	tb.Helper()

	ctx := tb.Context()
	require.NoError(tb, artifactdb.New(database).BeginArtifactCheckpointStage(ctx, landing, 1))
	if complete {
		for start := 0; start < len(entries); start += artifactdb.MaxArtifactImportSessionPageSize {
			end := min(start+artifactdb.MaxArtifactImportSessionPageSize, len(entries))
			require.NoError(tb, artifactdb.New(database).StageArtifactCheckpointSessions(
				ctx, landing, entries[start:end],
			))
		}
		require.NoError(tb, artifactdb.New(database).CompleteArtifactCheckpointStage(
			ctx, landing, len(entries),
		))
		return
	}
	require.NoError(tb, artifactdb.New(database).StageArtifactCheckpointSessionPage(
		ctx, landing, entries, 0, offset,
	))
}
