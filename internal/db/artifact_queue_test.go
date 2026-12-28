package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedArtifactOrigin marks database as owning an artifact origin. The
// session triggers and enqueueArtifactExportTx that populate
// artifact_export_queue are gated on this pg_sync_state row (see
// artifactSessionQueueTriggerCreatesSQL and enqueueArtifactExportTx); tests
// that exercise queue/trigger behavior must call this before any session
// mutation they expect to enqueue.
func seedArtifactOrigin(t *testing.T, database *DB) {
	t.Helper()
	require.NoError(t, database.SetSyncState(t.Context(), "artifact_origin_id", "desktop-a1b2c3"))
}

func TestClearMissingExternalParentQueuesExport(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedArtifactOrigin(t, database)
	ctx := t.Context()
	require.NoError(t, database.UpsertSession(ctx, Session{
		ID: "worker", Project: "project", Machine: "local", Agent: "claude",
	}))
	_, err := database.SetSessionExternalParent(ctx, "worker", "missing-manager")
	require.NoError(t, err)
	clearArtifactExportQueue(t, database)

	_, err = database.ClearSessionExternalParent(ctx, "worker")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker"}, artifactExportQueueIDs(t, database))
}

func TestArtifactQueueUsesAdoptedInstallationOwnership(t *testing.T) {
	database := testDB(t)
	seedArtifactOrigin(t, database)
	require.NoError(t, database.SetSyncState(t.Context(), "artifact_local_machine_name", "workstation.example"))
	for _, session := range []struct{ id, machine string }{
		{"hostname", "workstation.example"},
		{"installation", "00000000-0000-4000-8000-000000000001"},
		{"legacy", "local"},
		{"foreign", "peer.example"},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), Session{
			ID: session.id, Project: "project", Machine: session.machine, Agent: "claude",
		}))
	}
	_, err := database.EnsureInstallationIdentity(t.Context(), "00000000-0000-4000-8000-000000000001")
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), Session{ID: "retired-key-peer", Project: "project", Machine: "workstation.example", Agent: "claude"}))
	want := []string{"hostname", "installation", "legacy"}
	assert.Equal(t, want, artifactExportQueueIDs(t, database), "inserts")
	owned, err := database.ListOwnedSessionIDsForExport(t.Context())
	require.NoError(t, err)
	assert.Equal(t, want, owned)

	for _, operation := range []struct {
		name string
		run  func() error
	}{
		{"bootstrap", func() error { return database.BootstrapArtifactExportQueue(t.Context()) }},
		{"requeue", func() error { return database.RequeueAllArtifactExports(t.Context()) }},
		{"origin", func() error { return database.AdoptArtifactOrigin(t.Context(), "replacement-a1b2c3") }},
		{"update", func() error {
			for _, id := range []string{"hostname", "installation", "legacy", "foreign"} {
				if err := database.RenameSession(t.Context(), id, new("renamed")); err != nil {
					return err
				}
			}
			return nil
		}},
		{"child rows", func() error {
			for _, id := range []string{"hostname", "installation", "legacy", "foreign"} {
				if err := database.ReplaceSessionUsageEvents(t.Context(), id, []UsageEvent{{
					SessionID: id, Source: "event", Model: "model", DedupKey: id,
				}}); err != nil {
					return err
				}
			}
			return nil
		}},
		{"delete", func() error {
			for _, id := range []string{"hostname", "installation", "legacy", "foreign"} {
				if err := database.DeleteSession(t.Context(), id); err != nil {
					return err
				}
			}
			return nil
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `DELETE FROM artifact_export_queue`)
				return err
			}))
			require.NoError(t, operation.run())
			assert.Equal(t, want, artifactExportQueueIDs(t, database))
		})
	}
}

func TestEnsureArtifactOriginSerializesAcrossDatabaseHandles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "shared.db")
	const handleCount = 8
	handles := make([]*DB, handleCount)
	for i := range handles {
		database, err := Open(t.Context(), path)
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
	database := testDB(t)
	seedArtifactOrigin(t, database)

	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "local-session", Project: "project", Machine: "local", Agent: "claude",
	}))
	require.Equal(t, []string{"local-session"}, artifactExportQueueIDs(t, database))
	clearArtifactExportQueue(t, database)

	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "peer-session", Project: "project", Machine: "peer-a1b2c3", Agent: "claude",
	}))
	assert.Empty(t, artifactExportQueueIDs(t, database), "foreign inserts stay out of the local publication queue")

	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET display_name = 'renamed' WHERE id = 'local-session'`,
	)
	require.NoError(t, err)
	require.Equal(t, []string{"local-session"}, artifactExportQueueIDs(t, database))
	clearArtifactExportQueue(t, database)

	_, err = database.Writer().Exec(t.Context(),
		`UPDATE sessions SET machine = 'peer-a1b2c3' WHERE id = 'local-session'`,
	)
	require.NoError(t, err)
	require.Equal(t, []string{"local-session"}, artifactExportQueueIDs(t, database),
		"local-to-foreign transition must publish removal")
	clearArtifactExportQueue(t, database)

	_, err = database.Writer().Exec(t.Context(),
		`UPDATE sessions SET machine = 'local' WHERE id = 'peer-session'`,
	)
	require.NoError(t, err)
	require.Equal(t, []string{"peer-session"}, artifactExportQueueIDs(t, database),
		"foreign-to-local transition must publish content")
	clearArtifactExportQueue(t, database)

	_, err = database.Writer().Exec(t.Context(),
		`UPDATE sessions SET display_name = 'peer rename' WHERE id = 'local-session'`,
	)
	require.NoError(t, err)
	assert.Empty(t, artifactExportQueueIDs(t, database), "unchanged foreign updates stay out of the queue")
}

func TestArtifactPublicationQueueIgnoresSessionBookkeepingUpdates(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedArtifactOrigin(t, database)
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "session", Project: "project", Machine: "local", Agent: "claude",
	}))
	clearArtifactExportQueue(t, database)
	_, err := database.Writer().Exec(t.Context(), `
		UPDATE sessions SET
			file_path = '/tmp/local', file_size = 42, file_mtime = 43,
			next_ordinal = 9, last_entry_uuid = 'uuid', file_inode = 44,
			file_device = 45, file_hash = 'hash', local_modified_at = 'now',
			last_write_incremental = 1, secrets_rules_version = 'rules',
			secret_leak_count = 2, sync_marker = 'marker'
		WHERE id = 'session'`)
	require.NoError(t, err)
	assert.Empty(t, artifactExportQueueIDs(t, database))
}

// TestArtifactPublicationQueueEnqueuesSessionKindOnlyUpdate pins
// session_kind into the artifact_sessions_update_queue trigger's
// change-detection list: the field is export-visible via the manifest, so a
// session-kind-only update on an already-published session must re-enqueue
// its export.
func TestArtifactPublicationQueueEnqueuesSessionKindOnlyUpdate(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedArtifactOrigin(t, database)
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "session", Project: "project", Machine: "local", Agent: "claude",
	}))
	clearArtifactExportQueue(t, database)

	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET session_kind = 'bg' WHERE id = 'session'`)
	require.NoError(t, err)
	assert.Equal(t, []string{"session"}, artifactExportQueueIDs(t, database),
		"a session-kind-only update must re-enqueue the session for export")
}

// TestArtifactExportQueueStaysEmptyWithoutOrigin covers the deviation-1
// origin gate: an archive that has never created or adopted an artifact
// origin must never populate artifact_export_queue, regardless of how many
// locally-owned sessions are inserted, updated, or deleted.
func TestArtifactExportQueueStaysEmptyWithoutOrigin(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), Session{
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
	database := testDB(t)
	write := SessionBatchWrite{
		Session: Session{
			ID: "gated-session", Project: "project", Machine: "local", Agent: "claude",
		},
		Messages: []Message{
			{SessionID: "gated-session", Ordinal: 0, Role: "user", Content: "hi"},
		},
	}
	result, err := database.WriteSessionBatch([]SessionBatchWrite{write})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	assert.Empty(t, artifactExportQueueIDs(t, database),
		"a batch write must not populate the export queue before an artifact origin exists")

	seedArtifactOrigin(t, database)
	write.Session.ID = "gated-session-2"
	write.Messages[0].SessionID = "gated-session-2"
	result, err = database.WriteSessionBatch([]SessionBatchWrite{write})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	assert.Equal(t, []string{"gated-session-2"}, artifactExportQueueIDs(t, database),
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
	conn, err := sql.Open("sqlite3", MakeDSN(path, false))
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(t.Context(), preParentLegacySchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), legacyArchiveRows)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", DataVersion))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	database, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.True(t, database.NeedsResync())
	seedArtifactOrigin(t, database)

	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "legacy-fresh", Project: "project", Machine: "local", Agent: "claude",
	}))
	assert.Contains(t, artifactExportQueueIDs(t, database), "legacy-fresh",
		"insert trigger must fire cleanly on the migrated schema")

	_, err = database.Writer().Exec(t.Context(),
		`UPDATE sessions SET display_name = 'renamed' WHERE id = 'legacy-session'`,
	)
	require.NoError(t, err,
		"update trigger must not fail with 'no such column' on a column added by migration")
	assert.Contains(t, artifactExportQueueIDs(t, database), "legacy-session",
		"update trigger must enqueue the migrated legacy session")
}

func assertArtifactExportQueueEmpty(t *testing.T, database *DB, op string) {
	t.Helper()
	var count int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM artifact_export_queue`,
	).Scan(&count))
	assert.Zero(t, count,
		"session %s without an artifact origin must not populate the export queue", op)
}

func artifactExportQueueIDs(t *testing.T, database *DB) []string {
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

func clearArtifactExportQueue(t *testing.T, database *DB) {
	t.Helper()
	_, err := database.Writer().Exec(t.Context(), `UPDATE artifact_export_queue SET pending = 0`)
	require.NoError(t, err)
}

func TestSaveLaunchedRunsQueuesMissingParent(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	seedArtifactOrigin(t, database)
	ctx := t.Context()
	require.NoError(t, database.UpsertSession(ctx, Session{
		ID: "worker", Project: "project", Machine: "local", Agent: "codex",
	}))
	clearArtifactExportQueue(t, database)

	moved, err := database.SaveLaunchedRuns(ctx, "missing-manager", []string{"worker"}, nil)
	require.NoError(t, err)
	assert.False(t, moved)
	assert.Equal(t, []string{"worker"}, artifactExportQueueIDs(t, database))

	clearArtifactExportQueue(t, database)
	_, err = database.SaveLaunchedRuns(ctx, "other-manager", []string{"worker"}, nil)
	require.NoError(t, err)
	assert.Empty(t, artifactExportQueueIDs(t, database))
}
