package artifactdb

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func stageCheckpointForCopyTest(
	tb testing.TB,
	database *Artifact,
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
