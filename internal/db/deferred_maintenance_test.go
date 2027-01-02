package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"path/filepath"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestWarmDaemonOpenSkipsSettledMaintenance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	require.NoError(t, d.Close())
	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.Close())
}

func TestSettledDaemonRequeuesInvalidArtifactPublications(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	require.NoError(t, d.SetSyncState(ctx, "artifact_origin_id", "origin-a"))
	_, err = d.Writer().ExecContext(ctx, `
		INSERT INTO artifact_publications VALUES
			('origin-a', 'invalid~id', 'hash', 'fingerprint'),
			('origin-a', 'valid-id', 'hash', 'fingerprint'),
			('origin-b', 'remote~id', 'hash', 'fingerprint');
		INSERT INTO artifact_export_queue(session_id, generation, pending, rejected_generation, last_error)
		VALUES ('invalid~id', 4, 0, 4, 'rejected'), ('valid-id', 4, 0, NULL, ''), ('remote~id', 4, 0, NULL, '')`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	var generation int
	var pending bool
	require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT generation, pending FROM artifact_export_queue WHERE session_id = 'invalid~id'`).Scan(&generation, &pending))
	assert.Equal(t, 4, generation)
	assert.False(t, pending)
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	for _, tc := range []struct {
		id         string
		generation int
		pending    bool
	}{
		{"invalid~id", 5, true},
		{"valid-id", 4, false},
		{"remote~id", 4, false},
	} {
		var generation int
		var pending bool
		require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT generation, pending FROM artifact_export_queue WHERE session_id = ?`, tc.id).Scan(&generation, &pending))
		assert.Equal(t, tc.generation, generation, tc.id)
		assert.Equal(t, tc.pending, pending, tc.id)
	}
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT generation FROM artifact_export_queue WHERE session_id = 'invalid~id'`).Scan(&generation))
	assert.Equal(t, 5, generation)
	require.NoError(t, daemon.Close())
}

func TestSettledDaemonOptimizesAfterArchiveGrows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daemon.Close()) })

	// Roll back the statistics after SQLite has loaded them into the writer.
	_, err = daemon.Writer().ExecContext(ctx, `BEGIN; ANALYZE sessions; ROLLBACK`)
	require.NoError(t, err)
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	var stats int
	require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_stat1 WHERE tbl = 'sessions'`).Scan(&stats))
	assert.Positive(t, stats)
}

func TestDeferredMaintenanceWriterTurns(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	// Keep the hang guard out of the deadline observed by the first turn.
	guard := time.AfterFunc(30*time.Second, cancel)
	defer guard.Stop()
	defer cancel()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, d.Close()) })
	session := Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}
	require.NoError(t, d.UpsertSession(ctx, session))

	var done chan struct{}
	var writeErr error
	err = d.runDeferredWriterTurns(ctx, func(turnCtx context.Context, w *WriteHandle) error {
		if done == nil {
			_, ok := turnCtx.Deadline()
			require.True(t, ok)
			done = make(chan struct{})
			t.Cleanup(func() { <-done })
			go func() {
				defer close(done)
				session.ID = "saved"
				writeErr = d.UpsertSession(ctx, session)
			}()
		}
		select {
		case <-done:
			if writeErr != nil {
				return writeErr
			}
			return optimizeStatisticsLocked(turnCtx, w)
		default:
			// Only a SQLite interrupt can end this scan and let the writer in.
			scanCtx, stop := context.WithTimeout(turnCtx, 20*time.Millisecond) //nolint:kennlint // deadlinetest: interrupt the unbounded scan while it holds the writer.
			defer stop()
			_, err := w.Exec(scanCtx, `WITH RECURSIVE n(i) AS (
				VALUES(1) UNION ALL SELECT i+1 FROM n
			) SELECT count(*) FROM n`)
			return err
		}
	})
	require.NoError(t, err)
	require.NotNil(t, done)
	var saved bool
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = 'saved')`).Scan(&saved))
	assert.True(t, saved)
}

func TestInterruptedDeferredMaintenanceRetry(t *testing.T) {
	for _, scenario := range []string{"marker failure", "eager marker", "tool backfill failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "sessions.db")
			d, err := Open(ctx, path)
			require.NoError(t, err)
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
			if scenario == "tool backfill failure" {
				_, err = d.Writer().ExecContext(ctx, `DELETE FROM stats WHERE key IN ('deferred_maintenance_v1', 'tool_call_field_backfill_v1');
					CREATE TRIGGER reject_tool_backfill BEFORE INSERT ON stats
					WHEN NEW.key = 'tool_call_field_backfill_v1' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
			} else {
				_, err = d.Writer().ExecContext(ctx, `DELETE FROM stats WHERE key = 'deferred_maintenance_v1'`)
			}
			require.NoError(t, err)
			if scenario == "marker failure" {
				_, err = d.Writer().ExecContext(ctx, `CREATE TRIGGER reject_maintenance_marker BEFORE INSERT ON stats
					WHEN NEW.key = 'deferred_maintenance_v1' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
				require.NoError(t, err)
			}
			require.NoError(t, d.Close())

			daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			require.True(t, daemon.DeferredMaintenancePending())
			if scenario == "eager marker" {
				eager, err := Open(ctx, path)
				require.NoError(t, err)
				require.NoError(t, eager.Close())
				_, err = daemon.Writer().ExecContext(ctx, `CREATE TRIGGER reject_maintenance_marker BEFORE INSERT ON stats
					WHEN NEW.key = 'deferred_maintenance_v1' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
				require.NoError(t, err)
			}
			require.ErrorContains(t, daemon.RunDeferredMaintenance(ctx), "interrupted")
			if scenario == "tool backfill failure" {
				var audit, marker int
				require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT automation_audit FROM sessions WHERE id = 'a'`).Scan(&audit))
				require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT count(*) FROM stats WHERE key = ?`, deferredMaintenanceStatsKey).Scan(&marker))
				assert.Zero(t, audit)
				assert.Zero(t, marker)
			}
			_, err = daemon.Writer().ExecContext(ctx, `DROP TRIGGER IF EXISTS reject_maintenance_marker;
				DROP TRIGGER IF EXISTS reject_tool_backfill`)
			require.NoError(t, err)
			require.NoError(t, daemon.Close())

			daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			if scenario == "eager marker" {
				assert.False(t, daemon.DeferredMaintenancePending())
			} else {
				require.True(t, daemon.DeferredMaintenancePending())
				require.NoError(t, daemon.RunDeferredMaintenance(ctx))
				require.NoError(t, daemon.Close())
				daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
				require.NoError(t, err)
				assert.False(t, daemon.DeferredMaintenancePending())
			}
			require.NoError(t, daemon.Close())
		})
	}
}

func TestDaemonOpenDefersMaintenanceAndDrains(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "maint-session",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	dupText := "hello world"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "maint-session", []Message{
		{
			SessionID:    "maint-session",
			Ordinal:      0,
			Role:         "user",
			Content:      dupText,
			DialogueText: &dupText,
		},
		{
			SessionID: "maint-session",
			Ordinal:   1,
			Role:      "assistant",
			Content:   "editing file",
			ToolCalls: []ToolCall{
				{
					ToolName:  "Edit",
					Category:  "Edit",
					InputJSON: `{"file_path":"/repo/main.go"}`,
				},
			},
		},
	}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		// Seed a recall entry and drop recall_entries_fts to verify deferred FTS rebuild.
		if _, err := tx.ExecContext(ctx, `INSERT INTO recall_entries(id, type, scope, title, body, source_session_id, status, review_state, created_at, updated_at)
			VALUES ('re-1', 'decision', 'project', 'Deferred recall', 'recall body text', 'maint-session', 'accepted', 'approved', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
			return err
		}
		for _, stmt := range []string{
			`DROP TRIGGER IF EXISTS recall_entries_ai`,
			`DROP TRIGGER IF EXISTS recall_entries_ad`,
			`DROP TRIGGER IF EXISTS recall_entries_au`,
			`DROP TABLE IF EXISTS recall_entries_fts`,
			`DROP INDEX IF EXISTS idx_sessions_cwd`,
			`DROP INDEX IF EXISTS idx_tool_calls_file_path`,
			`DROP INDEX IF EXISTS idx_cursor_usage_events_cache_source`,
			`UPDATE tool_calls SET file_path = NULL`,
			`DELETE FROM stats WHERE key = 'tool_call_field_backfill_v1'`,
			`INSERT INTO stats(key, value) VALUES ('is_automated_classifier_hash', 'stale-hash')
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			// Revert dialogue_is_content so addDialogueIsContent triggers.
			`UPDATE messages SET dialogue_text = content, dialogue_is_content = 0 WHERE session_id = 'maint-session' AND ordinal = 0`,
			`DROP TRIGGER IF EXISTS messages_au`,
			`DROP TRIGGER IF EXISTS messages_ad`,
			`DROP TRIGGER IF EXISTS messages_ai`,
			`ALTER TABLE messages DROP COLUMN dialogue_is_content`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, d.Close())

	daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemonDB.Close()) })

	// Heavy work must be deferred, while minimal schema (columns & required indexes) is ready.
	assert.True(t, daemonDB.DeferredMaintenancePending())
	assert.True(t, daemonDB.SearchRepairPending())

	var hasCwdIdx, hasToolIdx, hasRecallFTS, hasCursorCacheIdx bool
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_sessions_cwd')`).Scan(&hasCwdIdx))
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_tool_calls_file_path')`).Scan(&hasToolIdx))
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='recall_entries_fts')`).Scan(&hasRecallFTS))
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_cursor_usage_events_cache_source')`).Scan(&hasCursorCacheIdx))
	assert.False(t, hasCursorCacheIdx)
	assert.False(t, hasCwdIdx, "idx_sessions_cwd must be deferred on daemon open")
	assert.False(t, hasToolIdx, "idx_tool_calls_file_path must be deferred on daemon open")
	assert.False(t, hasRecallFTS, "recall_entries_fts rebuild must be deferred on daemon open")

	var storedHash string
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key = ?`, ClassifierHashKey).Scan(&storedHash))
	assert.Equal(t, "stale-hash", storedHash, "is_automated backfill must be deferred on daemon open")

	var toolFilePath sql.NullString
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT file_path FROM tool_calls WHERE session_id = 'maint-session'`).Scan(&toolFilePath))
	assert.False(t, toolFilePath.Valid, "tool_calls.file_path backfill must be deferred on daemon open")

	// Messages and OpenReadOnly must work seamlessly before deferred maintenance runs.
	msgs, err := daemonDB.GetMessages(ctx, "maint-session", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.NotNil(t, msgs[0].DialogueText)
	assert.Equal(t, dupText, *msgs[0].DialogueText)

	ro, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	require.NoError(t, ro.Close())

	// Drain deferred search repair and deferred archive maintenance.
	require.NoError(t, daemonDB.RepairMessageFTS(ctx))
	require.NoError(t, daemonDB.RunDeferredMaintenance(ctx))

	assert.False(t, daemonDB.DeferredMaintenancePending())
	assert.False(t, daemonDB.SearchRepairPending())

	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_sessions_cwd')`).Scan(&hasCwdIdx))
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_tool_calls_file_path')`).Scan(&hasToolIdx))
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='recall_entries_fts')`).Scan(&hasRecallFTS))
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_cursor_usage_events_cache_source')`).Scan(&hasCursorCacheIdx))
	assert.True(t, hasCursorCacheIdx)
	assert.True(t, hasCwdIdx)
	assert.True(t, hasToolIdx)
	assert.True(t, hasRecallFTS)

	var recallFTSMatches int
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM recall_entries_fts WHERE recall_entries_fts MATCH 'Deferred'`,
	).Scan(&recallFTSMatches))
	assert.Equal(t, 1, recallFTSMatches, "rebuilt recall_entries_fts must index pre-existing recall entries")

	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key = ?`, ClassifierHashKey).Scan(&storedHash))
	assert.Equal(t, ClassifierHash(), storedHash)

	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT file_path FROM tool_calls WHERE session_id = 'maint-session'`).Scan(&toolFilePath))
	assert.True(t, toolFilePath.Valid)
	assert.Equal(t, "/repo/main.go", toolFilePath.String)

	// Duplicate dialogue copy must now be deduplicated while read output stays identical.
	var storedDialogue sql.NullString
	var isContent bool
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT dialogue_text, dialogue_is_content FROM messages WHERE session_id = 'maint-session' AND ordinal = 0`,
	).Scan(&storedDialogue, &isContent))
	assert.False(t, storedDialogue.Valid)
	assert.True(t, isContent)

	msgsAfter, err := daemonDB.GetMessages(ctx, "maint-session", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgsAfter, 2)
	require.NotNil(t, msgsAfter[0].DialogueText)
	assert.Equal(t, dupText, *msgsAfter[0].DialogueText)
}

func TestWarmOpenDoesNotRebuildInsightsLookupIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	// Verify ensureActiveSessionSourceAndInsightIndexesLocked performs zero DDL
	// (no schema_version bump) when idx_insights_lookup already matches.
	var beforeSchemaVersion int
	require.NoError(t, d.Reader().QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&beforeSchemaVersion))

	d.Mu.Lock()
	err = ensureActiveSessionSourceAndInsightIndexesLocked(ctx, d.Writer())
	d.Mu.Unlock()
	require.NoError(t, err)

	var afterSchemaVersion int
	require.NoError(t, d.Reader().QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&afterSchemaVersion))
	assert.Equal(t, beforeSchemaVersion, afterSchemaVersion,
		"warm check of idx_insights_lookup must not execute DDL or bump PRAGMA schema_version")
}

func TestDaemonUpgradePreservesStructuredPRLinksAcrossConcurrentWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	structuredLink := PRLink{URL: "https://github.com/example/project/pull/10", Repository: "example/project", Number: 10}
	derivedLink := PRLink{URL: "https://github.com/example/project/pull/99", Repository: "example/project", Number: 99}

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "legacy-session",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	// Simulate an archive at data version 183 where an older binary wrote
	// pr_links without updating structured_pr_links.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET pr_links = ?, structured_pr_links = '' WHERE id = 'legacy-session'`,
			EncodePRLinks([]PRLink{structuredLink}),
		); err != nil {
			return err
		}
		return WriteUserVersion(ctx, tx, 183)
	}))
	require.NoError(t, d.Close())

	daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemonDB.Close()) })

	// Before BackfillPRLinks runs, simulate a new-format writer (such as the
	// startup worker) syncing a session with a prompt-derived PR link and no
	// structured PR links.
	require.NoError(t, daemonDB.UpsertSession(ctx, Session{
		ID:      "fresh-session",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, daemonDB.ReplaceSessionMessages(ctx, "fresh-session", []Message{
		{
			SessionID: "fresh-session",
			Ordinal:   0,
			Role:      "user",
			Content:   "Please review " + derivedLink.URL,
		},
	}))

	require.NoError(t, daemonDB.BackfillPRLinks(ctx))

	var legacyStructured, freshStructured, freshPRLinks string
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT structured_pr_links FROM sessions WHERE id = 'legacy-session'`,
	).Scan(&legacyStructured))
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT structured_pr_links, pr_links FROM sessions WHERE id = 'fresh-session'`,
	).Scan(&freshStructured, &freshPRLinks))

	assert.Equal(t, EncodePRLinks([]PRLink{structuredLink}), legacyStructured,
		"legacy session must keep its pre-upgrade structured PR link")
	assert.Contains(t, freshPRLinks, derivedLink.URL,
		"fresh session must retain its prompt-derived PR link in pr_links")
	assert.Empty(t, freshStructured,
		"BackfillPRLinks must not promote a post-upgrade derived PR link into structured_pr_links")
}

func TestDeferredDialogueDedupeResumesAndRestoresTriggers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "dedupe-session",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	dup0, dup1 := "alpha message text", "beta message text"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "dedupe-session", []Message{
		{SessionID: "dedupe-session", Ordinal: 0, Role: "user", Content: dup0, DialogueText: &dup0},
		{SessionID: "dedupe-session", Ordinal: 1, Role: "assistant", Content: dup1, DialogueText: &dup1},
	}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`UPDATE messages SET dialogue_text = content, dialogue_is_content = 0 WHERE session_id = 'dedupe-session'`,
			`DROP TRIGGER IF EXISTS messages_au`,
			`DROP TRIGGER IF EXISTS messages_ad`,
			`DROP TRIGGER IF EXISTS messages_ai`,
			`ALTER TABLE messages DROP COLUMN dialogue_is_content`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, d.Close())

	// Daemon open queues the cursor without deduplicating synchronously.
	daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	var cursor string
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT value FROM stats WHERE key = ?`, dialogueDedupeCursorKey,
	).Scan(&cursor))
	assert.Equal(t, "0", cursor)
	require.NoError(t, daemonDB.Close())

	// A subsequent non-daemon open must drain the daemon-queued cursor and
	// leave FTS update triggers intact.
	cliDB, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cliDB.Close()) })

	var cursorExists bool
	require.NoError(t, cliDB.Reader().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM stats WHERE key = ?)`, dialogueDedupeCursorKey,
	).Scan(&cursorExists))
	assert.False(t, cursorExists, "non-daemon open must drain daemon-queued dialogue_dedupe_cursor")

	var dedupedCount int
	require.NoError(t, cliDB.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM messages WHERE session_id = 'dedupe-session' AND dialogue_text IS NULL AND dialogue_is_content = 1`,
	).Scan(&dedupedCount))
	assert.Equal(t, 2, dedupedCount)

	var triggerExists bool
	require.NoError(t, cliDB.Reader().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'trigger' AND name = 'messages_au')`,
	).Scan(&triggerExists))
	assert.True(t, triggerExists, "messages_au trigger must be restored after dialogue dedupe")
}

func TestEnsureIndexColumnsTransactionSafeForConcurrentReader(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "idx-session",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "idx-session", []Message{
		{SessionID: "idx-session", Ordinal: 0, Role: "user", Content: "hi"},
	}))

	// Replace idx_messages_session_role with an older narrow definition so
	// ensureIndexColumnsWithHookLocked must DROP and recreate it.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_messages_session_role`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `CREATE INDEX idx_messages_session_role ON messages(session_id, role)`)
		return err
	}))

	// Deterministically query the reader connection immediately after DROP INDEX
	// and before CREATE INDEX commits: because DROP+CREATE run inside one
	// transaction, the WAL reader must still see the old index snapshot.
	hookRan := false
	var readerCount int
	var readerErr error
	d.Mu.Lock()
	err = ensureIndexColumnsWithHookLocked(ctx, d.Writer(), "idx_messages_session_role",
		[]string{"session_id", "role", "is_system", "ordinal"},
		`CREATE INDEX idx_messages_session_role ON messages(session_id, role, is_system, ordinal)`,
		func() {
			hookRan = true
			readerErr = d.Reader().QueryRowContext(ctx,
				`SELECT count(*) FROM messages INDEXED BY idx_messages_session_role WHERE session_id = 'idx-session'`,
			).Scan(&readerCount)
		},
	)
	d.Mu.Unlock()
	require.NoError(t, err)
	require.True(t, hookRan, "test must exercise the DROP+CREATE path")
	require.NoError(t, readerErr, "concurrent WAL reader must never observe a missing INDEXED BY index between DROP and CREATE")
	assert.Equal(t, 1, readerCount)

	// After commit, the index must carry all four widened columns.
	rows, err := d.Reader().QueryContext(ctx, `PRAGMA index_info('idx_messages_session_role')`)
	require.NoError(t, err)
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var seqno, cid int
		var name string
		require.NoError(t, rows.Scan(&seqno, &cid, &name))
		cols = append(cols, name)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"session_id", "role", "is_system", "ordinal"}, cols)
}

func TestDaemonOpenScopesLegacyDevinSourceUUIDsSynchronously(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "devin:legacy-1",
		Project: "demo",
		Machine: "local",
		Agent:   "devin",
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "devin:legacy-1", []Message{
		{SessionID: "devin:legacy-1", Ordinal: 0, Role: "user", Content: "hi", SourceUUID: "raw-uuid-1"},
	}))
	// Simulate an archive below data version 111 with an unscoped Devin source_uuid.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE messages SET source_uuid = 'raw-uuid-1' WHERE session_id = 'devin:legacy-1'`,
		); err != nil {
			return err
		}
		return WriteUserVersion(ctx, tx, 110)
	}))
	require.NoError(t, d.Close())

	daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemonDB.Close()) })

	// Devin source_uuid scoping must have already completed before listen so
	// pinned-message lookups see the scoped UUID immediately.
	var sourceUUID string
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT source_uuid FROM messages WHERE session_id = 'devin:legacy-1' AND ordinal = 0`,
	).Scan(&sourceUUID))
	assert.Equal(t, "legacy-1:raw-uuid-1", sourceUUID)
}

func TestDeferredConversationUsageKeyBackfillInitializesNewRowsAndPublishesLegacyEdits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "conv-1",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "conv-1", []Message{
		{SessionID: "conv-1", Ordinal: 0, Role: "assistant", Content: "legacy"},
	}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO conversation_messages(session_id, message_id, ordinal, role, revision, usage_key)
			 VALUES ('conv-1', 'm0', 0, 'assistant', 10, NULL)`,
		); err != nil {
			return err
		}
		// Clear usage_key on m0 to simulate a legacy pre-upgrade row waiting on
		// deferred backfill.
		if _, err := tx.ExecContext(ctx,
			`UPDATE conversation_messages SET usage_key = NULL, usage_revision = 0 WHERE session_id = 'conv-1' AND message_id = 'm0'`,
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO archive_metadata(key, value) VALUES (?, '1')
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			ConversationUsageKeyBackfillPendingKey,
		)
		return err
	}))
	require.NoError(t, d.Close())

	daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemonDB.Close()) })

	// Insert a genuinely new post-upgrade projection row before its message row
	// arrives; the trigger must stamp usage_key = '' so inserting its message
	// initializes usage_key without publishing a usage_revision.
	require.NoError(t, daemonDB.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO conversation_messages(session_id, message_id, ordinal, role)
			 VALUES ('conv-1', 'm1', 1, 'assistant')`,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages(session_id, ordinal, role, content, token_usage)
			 VALUES ('conv-1', 1, 'assistant', 'fresh', '{"input_tokens":7}')`,
		); err != nil {
			return err
		}
		// Before deferred backfill completes, updating the message for a legacy
		// row (usage_key IS NULL) must publish a usage_revision.
		_, err := tx.ExecContext(ctx,
			`UPDATE messages SET token_usage = '{"input_tokens":42}' WHERE session_id = 'conv-1' AND ordinal = 0`,
		)
		return err
	}))

	var legacyRev, freshRev int64
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-1' AND message_id = 'm0'`,
	).Scan(&legacyRev))
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-1' AND message_id = 'm1'`,
	).Scan(&freshRev))
	assert.Positive(t, legacyRev, "updating a legacy row with NULL usage_key must publish a usage_revision")
	assert.Zero(t, freshRev, "initializing a newly inserted post-upgrade row must not publish a usage_revision")
}

func TestDeferredConversationUsageKeyRestoreThenTokenUpdatePublishesRevision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	deletedAt := "2026-01-01T00:00:00Z"
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "conv-restore-1",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "conv-restore-1", []Message{
		{SessionID: "conv-restore-1", Ordinal: 0, Role: "assistant", Content: "trashed", TokenUsage: jsontext.Value(`{"input_tokens":10}`)},
	}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET deleted_at = ? WHERE id = 'conv-restore-1'`, deletedAt,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO conversation_messages(session_id, message_id, ordinal, role, deleted, revision, usage_key)
			 VALUES ('conv-restore-1', 'm0', 0, 'assistant', 1, 10, NULL)`,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE conversation_messages SET usage_key = NULL, usage_revision = 0 WHERE session_id = 'conv-restore-1'`,
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO archive_metadata(key, value) VALUES (?, '1')
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			ConversationUsageKeyBackfillPendingKey,
		)
		return err
	}))
	require.NoError(t, d.Close())

	daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemonDB.Close()) })

	// Restoring a trashed legacy row while deferred usage_key backfill is still
	// pending must initialize usage_key on restore so subsequent no-op resyncs do
	// not publish a spurious usage_revision, while token-only edits still do.
	require.NoError(t, daemonDB.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET deleted_at = NULL WHERE id = 'conv-restore-1'`)
		return err
	}))
	var usageKeyAfterRestore sql.NullString
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT usage_key FROM conversation_messages WHERE session_id = 'conv-restore-1' AND message_id = 'm0'`,
	).Scan(&usageKeyAfterRestore))
	require.True(t, usageKeyAfterRestore.Valid && usageKeyAfterRestore.String != "",
		"restoring a trashed legacy row must initialize a non-empty usage_key")

	// A no-op message update touching token_usage without changing its value
	// fires conversation_usage_message_update and must leave usage_revision at
	// 0 (would publish > 0 if restore had left usage_key NULL).
	require.NoError(t, daemonDB.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE messages SET token_usage = token_usage WHERE session_id = 'conv-restore-1'`,
		)
		return err
	}))
	var noopUsageRev int64
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-restore-1' AND message_id = 'm0'`,
	).Scan(&noopUsageRev))
	assert.Zero(t, noopUsageRev, "no-op message update after restore must not publish a usage_revision")

	// A real token-only update must publish a new usage_revision.
	require.NoError(t, daemonDB.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE messages SET token_usage = '{"input_tokens":99}' WHERE session_id = 'conv-restore-1'`,
		)
		return err
	}))
	var usageRev int64
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx,
		`SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-restore-1' AND message_id = 'm0'`,
	).Scan(&usageRev))
	assert.Positive(t, usageRev, "token-only update after trash restore must publish a usage_revision")
}

func TestSourceFreshnessIndexDeferredOnUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_sessions_source_freshness`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	var count int
	indexCount := func() int {
		require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_source_freshness'`).Scan(&count))
		return count
	}
	require.Zero(t, indexCount())
	require.True(t, daemon.DeferredMaintenancePending())
	rows, err := daemon.Reader().QueryContext(ctx, sourceFreshnessSessionsQuery+`(?) AND file_path IN (SELECT value FROM json_each(?))`, "claude", `["/example"]`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	require.Equal(t, 1, indexCount())
	require.False(t, daemon.DeferredMaintenancePending())
}

func TestSettledDaemonStatistics(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	exec := func(query string) {
		t.Helper()
		_, err := d.Writer().Exec(ctx, query)
		require.NoError(t, err)
	}
	// SQLite estimates leaf density from the first page. Pack it with
	// tiny rows, then give each remaining row a page of its own.
	exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<800)
		INSERT INTO tool_result_events(session_id, tool_call_message_ordinal, source, status, content, raw_content_digest)
		SELECT 'a', i, 's', 'ok', zeroblob(CASE WHEN i<=400 THEN 0 ELSE 3800 END), x'01' FROM n`)
	reopen := func() {
		t.Helper()
		require.NoError(t, d.Close())
		d, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		require.False(t, d.DeferredMaintenancePending())
	}
	reopen()
	t.Cleanup(func() { assert.NoError(t, d.Close()) })
	require.NoError(t, d.RunDeferredStartupRepairs(ctx))
	rows, err := d.Writer().Query(ctx, `PRAGMA optimize = 0x10013`)
	require.NoError(t, err)
	candidates, err := ScanStrings(rows)
	require.NoError(t, err)
	require.Contains(t, candidates, `ANALYZE "main"."tool_result_events"`)

	// A rewritten statistic can reuse its old rowid unless a later row exists.
	check := func(want ...string) {
		t.Helper()
		exec(`INSERT INTO sqlite_stat1 VALUES ('zz_sentinel', NULL, '1')`)
		require.NoError(t, d.RunDeferredStartupRepairs(ctx))
		rows, err := d.Reader().Query(ctx, `SELECT idx FROM sqlite_stat1
			WHERE tbl='tool_result_events'
			AND rowid > (SELECT max(rowid) FROM sqlite_stat1 WHERE tbl='zz_sentinel')`)
		require.NoError(t, err)
		got, err := ScanStrings(rows)
		require.NoError(t, err)
		assert.ElementsMatch(t, want, got)
	}
	check()
	exec(`UPDATE tool_result_events SET id=id+10000`)
	check()

	rows, err = d.Reader().Query(ctx, `SELECT name FROM pragma_index_list('tool_result_events')`)
	require.NoError(t, err)
	all, err := ScanStrings(rows)
	require.NoError(t, err)
	exec(`UPDATE sqlite_stat1 SET stat='10 1' WHERE tbl='tool_result_events'`)
	check(all...)
	exec(`DELETE FROM sqlite_stat1 WHERE idx='idx_tool_result_events_call'`)
	check("idx_tool_result_events_call")

	// Stop the second analysis. The first must already be committed.
	exec(`DELETE FROM sqlite_stat1 WHERE idx IN ('idx_tool_result_events_call','idx_tool_result_events_session')`)
	conn, err := d.Writer().Conn(ctx)
	require.NoError(t, err)
	attempts := 0
	scansBeforeSave := make(chan int, 1)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, name, _, _ string) int {
			if op == sqlite3.SQLITE_ANALYZE && name == "tool_result_events" {
				attempts++
				if attempts == 2 {
					return sqlite3.SQLITE_DENY
				}
				// Queue a save while the first analysis holds the writer.
				waiting := make(chan struct{})
				go func() {
					close(waiting)
					d.Mu.Lock()
					scans := attempts
					d.Mu.Unlock()
					scansBeforeSave <- scans
				}()
				<-waiting
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	require.Error(t, d.RunDeferredStartupRepairs(ctx))
	require.Equal(t, 2, attempts)
	assert.Equal(t, 1, <-scansBeforeSave)
	reopen()
	rows, err = d.Reader().Query(ctx, `SELECT name FROM pragma_index_list('tool_result_events')
		EXCEPT SELECT idx FROM sqlite_stat1 WHERE tbl='tool_result_events'`)
	require.NoError(t, err)
	missing, err := ScanStrings(rows)
	require.NoError(t, err)
	require.Len(t, missing, 1)
	check(missing...)

	// Leave only the dense pages so SQLite's estimate now looks current.
	// The last full index loaded hides the stale one from PRAGMA optimize.
	exec(`DELETE FROM tool_result_events WHERE id>10400;
		UPDATE sqlite_stat1 SET stat='10 1' WHERE idx='idx_tool_result_events_call';
		ANALYZE idx_tool_result_events_session`)
	reopen()
	rows, err = d.Writer().Query(ctx, `PRAGMA optimize = 0x10013`)
	require.NoError(t, err)
	candidates, err = ScanStrings(rows)
	require.NoError(t, err)
	require.NotContains(t, candidates, `ANALYZE "main"."tool_result_events"`)
	check("idx_tool_result_events_call", "idx_tool_result_events_identity", "idx_tool_result_events_terminal", "idx_tool_result_events_reporting_hour")

	// A new index must not short-circuit growth checks for existing indexes.
	exec(`DELETE FROM sqlite_stat1 WHERE idx='idx_tool_result_events_call';
		UPDATE sqlite_stat1 SET stat='10 1' WHERE tbl='tool_result_events'`)
	check(all...)
}

func TestWholeTableStatisticsTargets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, d.Close()) })

	_, err = d.Writer().Exec(ctx, `
		CREATE TABLE keyed(id INTEGER PRIMARY KEY) WITHOUT ROWID;
		CREATE TABLE "partial""only"(id INTEGER PRIMARY KEY);
		CREATE INDEX even_ids ON "partial""only"(id) WHERE id%2=0;
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
		INSERT INTO keyed SELECT i FROM n;
		INSERT INTO "partial""only" SELECT id FROM keyed`)
	require.NoError(t, err)
	for _, table := range []string{"keyed", `partial"only`} {
		check := func(want ...string) {
			t.Helper()
			got, err := statisticsTargets(ctx, d.Reader(), table)
			require.NoError(t, err)
			assert.Equal(t, want, got, table)
		}
		check(table)
		require.NoError(t, analyzeLocked(ctx, d.Writer(), table))
		check()
		_, err := d.Writer().Exec(ctx, `UPDATE sqlite_stat1 SET stat='1' WHERE tbl=? AND (idx IS NULL OR idx=tbl)`, table)
		require.NoError(t, err)
		check(table)
	}
}
