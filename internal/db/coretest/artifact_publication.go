package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func ArtifactExportQueueIDs(t *testing.T, database *db.DB) []string {
	t.Helper()

	rows, err := database.Reader().Query(t.Context(),
		`SELECT session_id FROM artifact_export_queue
		 WHERE pending = 1 ORDER BY session_id`,
	)
	require.NoError(t, err)
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func ClearArtifactExportQueue(t *testing.T, database *db.DB) {
	t.Helper()
	_, err := database.Writer().Exec(t.Context(), `UPDATE artifact_export_queue SET pending = 0`)
	require.NoError(t, err)
}

// SeedArtifactOrigin marks database as owning an artifact origin. The
// session triggers and enqueueArtifactExportTx that populate
// artifact_export_queue are gated on this pg_sync_state row (see
// artifactSessionQueueTriggerCreatesSQL and enqueueArtifactExportTx); tests
// that exercise queue/trigger behavior must call this before any session
// mutation they expect to enqueue.
func SeedArtifactOrigin(t *testing.T, database *db.DB) {
	t.Helper()
	require.NoError(t, database.SetSyncState(t.Context(), "artifact_origin_id", "desktop-a1b2c3"))
}
