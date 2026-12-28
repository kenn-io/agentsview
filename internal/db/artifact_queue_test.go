package db_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestClearMissingExternalParentQueuesExport(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	coretest.SeedArtifactOrigin(t, database)
	ctx := t.Context()
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "worker", Project: "project", Machine: "local", Agent: "claude",
	}))
	_, err := database.SetSessionExternalParent(ctx, "worker", "missing-manager")
	require.NoError(t, err)
	coretest.ClearArtifactExportQueue(t, database)

	_, err = database.ClearSessionExternalParent(ctx, "worker")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker"}, coretest.ArtifactExportQueueIDs(t, database))
}

func TestEnsureArtifactOriginSerializesAcrossDatabaseHandles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "shared.db")
	const handleCount = 8
	handles := make([]*db.DB, handleCount)
	for i := range handles {
		database, err := db.Open(t.Context(), path)
		require.NoError(t, err)
		handles[i] = database
	}
	t.Cleanup(func() {
		for _, database := range handles {
			require.NoError(t, database.Close())
		}
	})

	start := make(chan struct{})
	type result struct {
		origin string
		err    error
	}
	results := make(chan result, handleCount)
	var ready sync.WaitGroup
	ready.Add(handleCount)
	for i, database := range handles {
		go func() {
			ready.Done()
			<-start
			origin, err := database.EnsureArtifactOrigin(t.Context(),
				fmt.Sprintf("desk-%d-a1b2c3", i),
			)
			results <- result{origin: origin, err: err}
		}()
	}
	ready.Wait()
	close(start)

	var winner string
	for range handleCount {
		got := <-results
		require.NoError(t, got.err)
		require.NotEmpty(t, got.origin)
		if winner == "" {
			winner = got.origin
		}
		assert.Equal(t, winner, got.origin)
	}
	stored, err := handles[0].GetSyncState(t.Context(), "artifact_origin_id")
	require.NoError(t, err)
	assert.Equal(t, winner, stored)
}

func TestArtifactPublicationQueueTracksOnlyLocallyOwnedContent(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	coretest.SeedArtifactOrigin(t, database)

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "local-session", Project: "project", Machine: "local", Agent: "claude",
	}))
	require.Equal(t, []string{"local-session"}, coretest.ArtifactExportQueueIDs(t, database))
	coretest.ClearArtifactExportQueue(t, database)

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "peer-session", Project: "project", Machine: "peer-a1b2c3", Agent: "claude",
	}))
	assert.Empty(t, coretest.ArtifactExportQueueIDs(t, database), "foreign inserts stay out of the local publication queue")

	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET display_name = 'renamed' WHERE id = 'local-session'`,
	)
	require.NoError(t, err)
	require.Equal(t, []string{"local-session"}, coretest.ArtifactExportQueueIDs(t, database))
	coretest.ClearArtifactExportQueue(t, database)

	_, err = database.Writer().Exec(t.Context(),
		`UPDATE sessions SET machine = 'peer-a1b2c3' WHERE id = 'local-session'`,
	)
	require.NoError(t, err)
	require.Equal(t, []string{"local-session"}, coretest.ArtifactExportQueueIDs(t, database),
		"local-to-foreign transition must publish removal")
	coretest.ClearArtifactExportQueue(t, database)

	_, err = database.Writer().Exec(t.Context(),
		`UPDATE sessions SET machine = 'local' WHERE id = 'peer-session'`,
	)
	require.NoError(t, err)
	require.Equal(t, []string{"peer-session"}, coretest.ArtifactExportQueueIDs(t, database),
		"foreign-to-local transition must publish content")
	coretest.ClearArtifactExportQueue(t, database)

	_, err = database.Writer().Exec(t.Context(),
		`UPDATE sessions SET display_name = 'peer rename' WHERE id = 'local-session'`,
	)
	require.NoError(t, err)
	assert.Empty(t, coretest.ArtifactExportQueueIDs(t, database), "unchanged foreign updates stay out of the queue")
}

func TestArtifactPublicationQueueIgnoresSessionBookkeepingUpdates(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	coretest.SeedArtifactOrigin(t, database)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "session", Project: "project", Machine: "local", Agent: "claude",
	}))
	coretest.ClearArtifactExportQueue(t, database)
	_, err := database.Writer().Exec(t.Context(), `
		UPDATE sessions SET
			file_path = '/tmp/local', file_size = 42, file_mtime = 43,
			next_ordinal = 9, last_entry_uuid = 'uuid', file_inode = 44,
			file_device = 45, file_hash = 'hash', local_modified_at = 'now',
			last_write_incremental = 1, secrets_rules_version = 'rules',
			secret_leak_count = 2, sync_marker = 'marker'
		WHERE id = 'session'`)
	require.NoError(t, err)
	assert.Empty(t, coretest.ArtifactExportQueueIDs(t, database))
}

// TestArtifactPublicationQueueEnqueuesSessionKindOnlyUpdate pins
// session_kind into the artifact_sessions_update_queue trigger's
// change-detection list: the field is export-visible via the manifest, so a
// session-kind-only update on an already-published session must re-enqueue
// its export.
func TestArtifactPublicationQueueEnqueuesSessionKindOnlyUpdate(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	coretest.SeedArtifactOrigin(t, database)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "session", Project: "project", Machine: "local", Agent: "claude",
	}))
	coretest.ClearArtifactExportQueue(t, database)

	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET session_kind = 'bg' WHERE id = 'session'`)
	require.NoError(t, err)
	assert.Equal(t, []string{"session"}, coretest.ArtifactExportQueueIDs(t, database),
		"a session-kind-only update must re-enqueue the session for export")
}

// TestArtifactExportQueueStaysEmptyWithoutOrigin covers the deviation-1
// origin gate: an archive that has never created or adopted an artifact
// origin must never populate artifact_export_queue, regardless of how many
// locally-owned sessions are inserted, updated, or deleted.
func TestArtifactExportQueueStaysEmptyWithoutOrigin(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "no-origin", Project: "project", Machine: "local", Agent: "claude",
	}))
	assertArtifactExportQueueEmpty(t, database, "insert")

	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET display_name = 'changed' WHERE id = 'no-origin'`,
	)
	require.NoError(t, err)
	assertArtifactExportQueueEmpty(t, database, "update")

	_, err = database.Writer().Exec(t.Context(), `DELETE FROM sessions WHERE id = 'no-origin'`)
	require.NoError(t, err)
	assertArtifactExportQueueEmpty(t, database, "delete")
}

// TestArtifactExportQueueHooksRespectOriginGate covers the session_batch.go
// and usage_events.go enqueue hooks (ArtifactExportGenerationTx /
// enqueueArtifactExportTx), as distinct from the sessions-table triggers
// covered by TestArtifactExportQueueStaysEmptyWithoutOrigin: a batch write
// must not populate the queue before an artifact origin exists, and the
// identical write must enqueue once an origin is seeded.
func TestArtifactExportQueueHooksRespectOriginGate(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	write := db.SessionBatchWrite{
		Session: db.Session{
			ID: "gated-session", Project: "project", Machine: "local", Agent: "claude",
		},
		Messages: []db.Message{
			{SessionID: "gated-session", Ordinal: 0, Role: "user", Content: "hi"},
		},
	}
	result, err := database.WriteSessionBatch([]db.SessionBatchWrite{write})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	assert.Empty(t, coretest.ArtifactExportQueueIDs(t, database),
		"a batch write must not populate the export queue before an artifact origin exists")

	coretest.SeedArtifactOrigin(t, database)
	write.Session.ID = "gated-session-2"
	write.Messages[0].SessionID = "gated-session-2"
	result, err = database.WriteSessionBatch([]db.SessionBatchWrite{write})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	assert.Equal(t, []string{"gated-session-2"}, coretest.ArtifactExportQueueIDs(t, database),
		"after an artifact origin exists, the identical batch write enqueues the session")
}

// TestArtifactSessionTriggersSurviveLegacySchemaMigration is the deviation-3
// regression test: the sessions triggers must be installed after
// ApplySchemaColumnMigrations runs, not at schema-init time, or the update
// trigger's change-detection list fires "no such column" against an archive
// created before those columns existed.
func TestArtifactSessionTriggersSurviveLegacySchemaMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "legacy-artifact.db")
	conn, err := sql.Open("sqlite3", db.MakeDSN(path, false))
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(t.Context(), coretest.PreParentLegacySchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), coretest.LegacyArchiveRows)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", db.DataVersion))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	database, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.True(t, database.NeedsResync())
	coretest.SeedArtifactOrigin(t, database)

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "legacy-fresh", Project: "project", Machine: "local", Agent: "claude",
	}))
	assert.Contains(t, coretest.ArtifactExportQueueIDs(t, database), "legacy-fresh",
		"insert trigger must fire cleanly on the migrated schema")

	_, err = database.Writer().Exec(t.Context(),
		`UPDATE sessions SET display_name = 'renamed' WHERE id = 'legacy-session'`,
	)
	require.NoError(t, err,
		"update trigger must not fail with 'no such column' on a column added by migration")
	assert.Contains(t, coretest.ArtifactExportQueueIDs(t, database), "legacy-session",
		"update trigger must enqueue the migrated legacy session")
}

func assertArtifactExportQueueEmpty(t *testing.T, database *db.DB, op string) {
	t.Helper()
	var count int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM artifact_export_queue`,
	).Scan(&count))
	assert.Zero(t, count,
		"session %s without an artifact origin must not populate the export queue", op)
}

func TestSaveLaunchedRunsQueuesMissingParent(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	coretest.SeedArtifactOrigin(t, database)
	ctx := t.Context()
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "worker", Project: "project", Machine: "local", Agent: "codex",
	}))
	coretest.ClearArtifactExportQueue(t, database)

	moved, err := database.SaveLaunchedRuns(ctx, "missing-manager", []string{"worker"}, nil)
	require.NoError(t, err)
	assert.False(t, moved)
	assert.Equal(t, []string{"worker"}, coretest.ArtifactExportQueueIDs(t, database))

	coretest.ClearArtifactExportQueue(t, database)
	_, err = database.SaveLaunchedRuns(ctx, "other-manager", []string{"worker"}, nil)
	require.NoError(t, err)
	assert.Empty(t, coretest.ArtifactExportQueueIDs(t, database))
}
