package analyticsdb

import (
	"fmt"
	"testing"

	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestCopyReparsedFrustrationCounts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := testDB(t)
	for _, id := range []string{"unchanged", "changed", "stale", "orphan", "sanitized", "trashed-clean"} {
		seedFrustrationSession(t, source, id, "project")
	}
	_, err := source.Writer().ExecContext(ctx, `UPDATE messages SET content = ? WHERE session_id = 'sanitized'`, "this is brok\xffen")
	require.NoError(t, err)
	_, err = source.Writer().ExecContext(ctx, `UPDATE sessions SET transcript_revision = '7', created_at = '2020-01-01T00:00:00Z'`)
	require.NoError(t, err)
	_, err = source.Writer().ExecContext(ctx, `UPDATE sessions SET agent = 'codex', data_version = 0 WHERE id = 'orphan'`)
	require.NoError(t, err)
	rows, err := source.signalRows(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	require.NoError(t, source.populateFrustrationMarkers(ctx, rows))
	require.NoError(t, source.SoftDeleteSession(ctx, "trashed-clean"))
	_, err = source.Writer().ExecContext(ctx, `UPDATE session_frustration_markers SET transcript_key = 'stale' WHERE session_id = 'stale'`)
	require.NoError(t, err)
	_, err = source.Writer().ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, db.SanitizedSourceDataVersion-1))
	require.NoError(t, err)

	destination := testDB(t)
	for _, id := range []string{"unchanged", "changed", "stale"} {
		coretest.InsertSession(t, destination.DB, id, "project")
		content := "this is broken"
		if id == "changed" {
			content = "please explain this"
		}
		require.NoError(t, destination.InsertMessages(ctx, []db.Message{{SessionID: id, Role: "user", Content: content}}))
		require.NoError(t, destination.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}}))
	}
	_, err = destination.Writer().ExecContext(ctx, `UPDATE sessions SET created_at = '2030-01-01T00:00:00Z'`)
	require.NoError(t, err)
	_, err = rebuilddb.New(destination.DB).CopyTrashedDataFrom(ctx, source.Path())
	require.NoError(t, err)
	_, err = rebuilddb.New(destination.DB).CopyOrphanedDataFrom(ctx, source.Path())
	require.NoError(t, err)
	saved, err := destination.Reader().QueryContext(ctx, `SELECT session_id, transcript_key, count FROM session_frustration_markers`)
	require.NoError(t, err)
	defer saved.Close()
	got := make(map[string]string)
	for saved.Next() {
		var id, key string
		var count int
		require.NoError(t, saved.Scan(&id, &key, &count))
		got[id] = fmt.Sprintf("%s:%d", key, count)
	}
	require.NoError(t, saved.Err())
	require.NoError(t, saved.Close())
	assert.Equal(t, map[string]string{"unchanged": "7|2030-01-01T00:00:00Z:1", "orphan": "7|2020-01-01T00:00:00Z:1"}, got)
	compacted := testDB(t)
	compacted.SetArchiveContent(config.ArchiveContentTranscripts)
	_, err = rebuilddb.New(compacted.DB).CopyOrphanedDataFrom(ctx, source.Path())
	require.NoError(t, err)
	var compactedCount int
	require.NoError(t, compacted.Reader().QueryRowContext(ctx, `SELECT count(*) FROM session_frustration_markers WHERE session_id = 'orphan'`).Scan(&compactedCount))
	assert.Zero(t, compactedCount)
	_, err = source.Writer().ExecContext(ctx, `DROP TABLE session_frustration_markers`)
	require.NoError(t, err)
	legacy := testDB(t)
	coretest.InsertSession(t, legacy.DB, "unchanged", "project")
	_, err = rebuilddb.New(legacy.DB).CopyOrphanedDataFrom(ctx, source.Path())
	require.NoError(t, err)
	var count int
	require.NoError(t, legacy.Reader().QueryRowContext(ctx, `SELECT count(*) FROM session_frustration_markers`).Scan(&count))
	assert.Zero(t, count)
}
