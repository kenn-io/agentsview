package db

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
)

func TestWarmDaemonOpenSkipsSettledMaintenance(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "a", []Message{{SessionID: "a", Ordinal: 0, Role: "user", Content: "hi"}}))
	require.NoError(t, d.Close())
	for i := range 2 {
		daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		pending := daemon.DeferredMaintenancePending()
		require.NoError(t, daemon.RunDeferredMaintenance(ctx))
		require.NoError(t, daemon.Close())
		assert.False(t, pending, "restart %d queued maintenance on a settled archive", i)
	}
}

func TestDeferredMaintenanceMigrationQueueWithSettledMarker(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	dialogue := "saved text"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "a", []Message{{SessionID: "a", Ordinal: 0, Role: "user", Content: dialogue, DialogueText: &dialogue}}))
	_, err = d.getWriter().ExecContext(ctx, `UPDATE messages SET dialogue_text = content, dialogue_is_content = 0;
		DROP TRIGGER IF EXISTS messages_au;
		DROP TRIGGER IF EXISTS messages_ad;
		DROP TRIGGER IF EXISTS messages_ai;
		ALTER TABLE messages DROP COLUMN dialogue_is_content`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	var cursor bool
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats WHERE key = ?)`, dialogueDedupeCursorKey).Scan(&cursor))
	require.True(t, cursor)
	assert.True(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	var deduped bool
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT dialogue_text IS NULL AND dialogue_is_content = 1 FROM messages WHERE session_id = 'a'`).Scan(&deduped))
	assert.True(t, deduped)
	require.NoError(t, daemon.Close())
}

func TestDeferredMaintenancePendingBackfillsWithSettledMarker(t *testing.T) {
	for _, key := range []string{conversationVisibleBackfillPendingKey, conversationUsageKeyBackfillPendingKey} {
		t.Run(key, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "sessions.db")
			d, err := Open(ctx, path)
			require.NoError(t, err)
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
			_, err = d.getWriter().ExecContext(ctx, `INSERT INTO archive_metadata(key, value) VALUES (?, '1')`, key)
			require.NoError(t, err)
			require.NoError(t, d.Close())
			daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			assert.True(t, daemon.DeferredMaintenancePending())
			require.NoError(t, daemon.RunDeferredMaintenance(ctx))
			var pending bool
			require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key = ?)`, key).Scan(&pending))
			assert.False(t, pending)
			require.NoError(t, daemon.Close())
		})
	}
}

func TestDeferredMaintenanceMissingCursorIndexWithSettledMarker(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	_, err = d.getWriter().ExecContext(ctx, `DROP INDEX idx_cursor_usage_events_account_time`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.True(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	var exists bool
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_cursor_usage_events_account_time')`).Scan(&exists))
	assert.True(t, exists)
	require.NoError(t, daemon.Close())
}

func TestDeferredUsageCounterMigrationWithSettledMarker(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	msg := asstMsg("a", 0, "reply")
	msg.TokenUsage = jsontext.Value(`{"output_tokens":12,"server_tool_use":{"web_search_requests":2}}`)
	require.NoError(t, d.InsertMessages(ctx, []Message{msg}))
	_, err = d.getWriter().ExecContext(ctx, `DROP INDEX idx_messages_usage_session_covering;
		ALTER TABLE messages DROP COLUMN usage_output_tokens;
		ALTER TABLE messages DROP COLUMN usage_web_search_requests`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	pending, err := usageCounterFillPending(daemon.getReader().QueryRowContext(ctx, usageCounterFillPendingSQL))
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, daemon.RepairMessageFTS(ctx))
	pending, err = usageCounterFillPending(daemon.getReader().QueryRowContext(ctx, usageCounterFillPendingSQL))
	require.NoError(t, err)
	assert.False(t, pending)
	assert.Equal(t, []storedUsageCounters{{12, 2}}, readStoredUsageCounters(t, daemon, "a"))
	require.NoError(t, daemon.Close())
}

func TestDaemonOpenRunsMaintenanceOnceAfterUpgrade(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, deferredMaintenanceStatsKey); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DROP INDEX idx_sessions_cwd`)
		return err
	}))
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.True(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	var indexExists bool
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_sessions_cwd')`).Scan(&indexExists))
	assert.True(t, indexExists)
	require.NoError(t, daemon.Close())

	daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.Close())
}

func TestSettledDaemonAuditsChangedSessions(t *testing.T) {
	const reviewPrompt = "You are a code reviewer. Review the code."
	for _, scenario := range []string{"changed session", "changed classifier", "same hash"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "sessions.db")
			d, err := Open(ctx, path)
			require.NoError(t, err)
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude", FirstMessage: Ptr("Explain this function."), UserMessageCount: 1}))
			require.NoError(t, d.Close())
			daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			assert.False(t, daemon.DeferredMaintenancePending())
			require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
			var audit int
			require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT automation_audit FROM sessions WHERE id = 'a'`).Scan(&audit))
			require.Zero(t, audit)
			_, err = daemon.getWriter().ExecContext(ctx, `UPDATE sessions SET first_message = ? WHERE id = 'a'`, reviewPrompt)
			require.NoError(t, err)
			if scenario != "changed session" {
				_, err = daemon.getWriter().ExecContext(ctx, `UPDATE sessions SET automation_audit = 0 WHERE id = 'a'`)
				require.NoError(t, err)
			}
			if scenario == "changed classifier" {
				_, err = daemon.getWriter().ExecContext(ctx, `UPDATE stats SET value = 'stale' WHERE key = ?`, ClassifierHashKey)
				require.NoError(t, err)
			}
			if scenario == "same hash" {
				_, err = daemon.getWriter().ExecContext(ctx, `DROP INDEX idx_sessions_cwd`)
				require.NoError(t, err)
			}
			require.NoError(t, daemon.Close())
			daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			assert.False(t, daemon.DeferredMaintenancePending())
			require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
			var automated bool
			var hash string
			require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT automation_audit, is_automated FROM sessions WHERE id = 'a'`).Scan(&audit, &automated))
			require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key = ?`, ClassifierHashKey).Scan(&hash))
			assert.Zero(t, audit)
			assert.Equal(t, scenario != "same hash", automated)
			assert.Equal(t, ClassifierHash(), hash)
			if scenario == "same hash" {
				var exists bool
				require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_cwd')`).Scan(&exists))
				assert.False(t, exists)
			}
			require.NoError(t, daemon.Close())
		})
	}
}

func TestSettledDaemonRequeuesInvalidArtifactPublications(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	require.NoError(t, d.SetSyncState(ctx, "artifact_origin_id", "origin-a"))
	_, err = d.getWriter().ExecContext(ctx, `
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
	assert.False(t, daemon.DeferredMaintenancePending())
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
		require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT generation, pending FROM artifact_export_queue WHERE session_id = ?`, tc.id).Scan(&generation, &pending))
		assert.Equal(t, tc.generation, generation, tc.id)
		assert.Equal(t, tc.pending, pending, tc.id)
	}
	var rejected sql.NullInt64
	var lastError string
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT rejected_generation, last_error FROM artifact_export_queue WHERE session_id = 'invalid~id'`).Scan(&rejected, &lastError))
	assert.False(t, rejected.Valid)
	assert.Empty(t, lastError)
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	var generation int
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT generation FROM artifact_export_queue WHERE session_id = 'invalid~id'`).Scan(&generation))
	assert.Equal(t, 5, generation)
	require.NoError(t, daemon.Close())
}

func TestRepositoryProjectRepairDoesNotQueueFullMaintenance(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	main, mainObs := repositorySession("main", "sample", "https://example.com/team/sample.git")
	mainObs.RepositoryPath = main.Cwd
	mainObs.WorktreeRelationship = export.WorktreeMain
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, main, mainObs, main.Project))
	old, oldObs := repositorySession("old", "pr123", "https://example.com/team/sample.git")
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, old, oldObs, old.Project))
	require.NoError(t, d.UpsertSession(ctx, old))
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key = 'repository_projects_repaired'; DROP INDEX idx_sessions_cwd`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	got, err := daemon.GetSessionFull(ctx, "old")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "sample", got.Project)
	var done, indexExists bool
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats WHERE key = 'repository_projects_repaired' AND value = 1)`).Scan(&done))
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_cwd')`).Scan(&indexExists))
	assert.True(t, done)
	assert.False(t, indexExists)
	require.NoError(t, daemon.Close())

	daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	require.NoError(t, daemon.Close())
}

func TestSettledDaemonOptimizesAfterArchiveGrows(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	for i := range 40 {
		require.NoError(t, d.UpsertSession(ctx, Session{ID: fmt.Sprintf("session-%d", i), Project: "p", Machine: "m", Agent: "claude"}))
	}
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	var stats int
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_stat1 WHERE tbl = 'sessions'`).Scan(&stats))
	assert.Positive(t, stats)
	require.NoError(t, daemon.Close())
}

func TestInterruptedDeferredMaintenanceRetries(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key IN ('repository_projects_repaired', 'deferred_maintenance_v1');
		CREATE TRIGGER reject_maintenance_marker BEFORE INSERT ON stats
		WHEN NEW.key = 'deferred_maintenance_v1' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	require.True(t, daemon.DeferredMaintenancePending())
	require.ErrorContains(t, daemon.RunDeferredMaintenance(ctx), "interrupted")
	_, err = daemon.getWriter().ExecContext(ctx, `DROP TRIGGER reject_maintenance_marker`)
	require.NoError(t, err)
	require.NoError(t, daemon.Close())

	daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.True(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	require.NoError(t, daemon.Close())
}

func TestStaleDeferredPassKeepsEagerCompletionMarker(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, deferredMaintenanceStatsKey)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	require.True(t, daemon.DeferredMaintenancePending())
	eager, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, eager.Close())
	_, err = daemon.getWriter().ExecContext(ctx, `CREATE TRIGGER reject_maintenance_marker BEFORE INSERT ON stats
		WHEN NEW.key = 'deferred_maintenance_v1' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, daemon.RunDeferredMaintenance(ctx), "interrupted")
	_, err = daemon.getWriter().ExecContext(ctx, `DROP TRIGGER reject_maintenance_marker`)
	require.NoError(t, err)
	require.NoError(t, daemon.Close())

	daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.Close())
}

func TestInterruptedDeferredMaintenanceAfterAuditRetries(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key IN ('repository_projects_repaired', 'deferred_maintenance_v1', 'tool_call_field_backfill_v1');
		CREATE TRIGGER reject_tool_backfill BEFORE INSERT ON stats
		WHEN NEW.key = 'tool_call_field_backfill_v1' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	require.True(t, daemon.DeferredMaintenancePending())
	require.ErrorContains(t, daemon.RunDeferredMaintenance(ctx), "interrupted")
	var audit, marker int
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT automation_audit FROM sessions WHERE id = 'a'`).Scan(&audit))
	require.NoError(t, daemon.getReader().QueryRowContext(ctx, `SELECT count(*) FROM stats WHERE key = ?`, deferredMaintenanceStatsKey).Scan(&marker))
	assert.Zero(t, audit)
	assert.Zero(t, marker)
	_, err = daemon.getWriter().ExecContext(ctx, `DROP TRIGGER reject_tool_backfill`)
	require.NoError(t, err)
	require.NoError(t, daemon.Close())

	daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	require.True(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	require.NoError(t, daemon.Close())
	daemon, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.Close())
}

func TestDaemonOpenDefersPushLinksScan(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "push-session",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "push-session",
		commitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678"),
	))
	// Simulate an archive upgrading from version 194 (before push-links backfill).
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM branch_pushes`); err != nil {
			return err
		}
		return writeUserVersion(ctx, tx, 194)
	}))
	require.NoError(t, d.Close())

	daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemonDB.Close()) })

	// Daemon open must queue push-link backfill without scanning tool_calls synchronously.
	assert.True(t, daemonDB.prLinksBackfillPending.Load())
	var pushCount int
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT count(*) FROM branch_pushes`).Scan(&pushCount))
	assert.Zero(t, pushCount, "push-links backfill must not run synchronously during OpenDaemonWithProgress")

	// Read-only opens must continue to work while the backfill is pending.
	ro, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	require.NoError(t, ro.Close())

	// Draining BackfillPRLinks completes the deferred push-links scan.
	require.NoError(t, daemonDB.BackfillPRLinks(ctx))
	assert.False(t, daemonDB.prLinksBackfillPending.Load())
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT count(*) FROM branch_pushes`).Scan(&pushCount))
	assert.Positive(t, pushCount, "BackfillPRLinks must populate branch_pushes")
}

func TestDaemonOpenDefersMaintenanceAndDrains(t *testing.T) {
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
			`DELETE FROM stats WHERE key = 'deferred_maintenance_v1'`,
			`DROP TRIGGER IF EXISTS recall_entries_ai`,
			`DROP TRIGGER IF EXISTS recall_entries_ad`,
			`DROP TRIGGER IF EXISTS recall_entries_au`,
			`DROP TABLE IF EXISTS recall_entries_fts`,
			`DROP INDEX IF EXISTS idx_sessions_cwd`,
			`DROP INDEX IF EXISTS idx_tool_calls_file_path`,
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

	var hasCwdIdx, hasToolIdx, hasRecallFTS bool
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_sessions_cwd')`).Scan(&hasCwdIdx))
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_tool_calls_file_path')`).Scan(&hasToolIdx))
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='recall_entries_fts')`).Scan(&hasRecallFTS))
	assert.False(t, hasCwdIdx, "idx_sessions_cwd must be deferred on daemon open")
	assert.False(t, hasToolIdx, "idx_tool_calls_file_path must be deferred on daemon open")
	assert.False(t, hasRecallFTS, "recall_entries_fts rebuild must be deferred on daemon open")

	var storedHash string
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key = ?`, ClassifierHashKey).Scan(&storedHash))
	assert.Equal(t, "stale-hash", storedHash, "is_automated backfill must be deferred on daemon open")

	var toolFilePath sql.NullString
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT file_path FROM tool_calls WHERE session_id = 'maint-session'`).Scan(&toolFilePath))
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

	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_sessions_cwd')`).Scan(&hasCwdIdx))
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_tool_calls_file_path')`).Scan(&hasToolIdx))
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='recall_entries_fts')`).Scan(&hasRecallFTS))
	assert.True(t, hasCwdIdx)
	assert.True(t, hasToolIdx)
	assert.True(t, hasRecallFTS)

	var recallFTSMatches int
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
		`SELECT count(*) FROM recall_entries_fts WHERE recall_entries_fts MATCH 'Deferred'`,
	).Scan(&recallFTSMatches))
	assert.Equal(t, 1, recallFTSMatches, "rebuilt recall_entries_fts must index pre-existing recall entries")

	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key = ?`, ClassifierHashKey).Scan(&storedHash))
	assert.Equal(t, ClassifierHash(), storedHash)

	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx, `SELECT file_path FROM tool_calls WHERE session_id = 'maint-session'`).Scan(&toolFilePath))
	assert.True(t, toolFilePath.Valid)
	assert.Equal(t, "/repo/main.go", toolFilePath.String)

	// Duplicate dialogue copy must now be deduplicated while read output stays identical.
	var storedDialogue sql.NullString
	var isContent bool
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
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
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	// Verify ensureActiveSessionSourceAndInsightIndexesLocked performs zero DDL
	// (no schema_version bump) when idx_insights_lookup already matches.
	var beforeSchemaVersion int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&beforeSchemaVersion))

	d.mu.Lock()
	err = ensureActiveSessionSourceAndInsightIndexesLocked(ctx, d.getWriter())
	d.mu.Unlock()
	require.NoError(t, err)

	var afterSchemaVersion int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&afterSchemaVersion))
	assert.Equal(t, beforeSchemaVersion, afterSchemaVersion,
		"warm check of idx_insights_lookup must not execute DDL or bump PRAGMA schema_version")
}

func TestClearImageTextFastNoOpWhenEmpty(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	// Closing the writer proves ClearImageText does not acquire a write lock or
	// start a write transaction when no image-text rows are present.
	require.NoError(t, d.CloseWriter())
	require.NoError(t, d.ClearImageText(ctx))
}

func TestClearImageTextWaitsAcrossWriterHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		d := testDB(t)
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID:      "img-session",
			Project: "demo",
			Machine: "local",
			Agent:   "claude",
		}))
		require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO image_text_cache(image_hash, processor, provider, model, revision, text, succeeded, updated_at)
				 VALUES ('hash-1', 'proc-1', 'test', 'model-1', 'v1', 'hello image', 1, '2026-01-01T00:00:00Z')`,
			); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO image_text_occurrences(session_id, image_index, image_hash)
				 VALUES ('img-session', 0, 'hash-1')`,
			)
			return err
		}))
		has, err := d.HasImageTextData(ctx)
		require.NoError(t, err)
		require.True(t, has)

		// Simulate an active startup rebuild holding the writer closed.
		require.NoError(t, d.CloseWriter())
		clearErr := make(chan error, 1)
		go func() {
			clearErr <- d.ClearImageText(ctx)
		}()

		// Wait until ClearImageText is durably blocked inside WaitForWriter.
		synctest.Wait()
		select {
		case err := <-clearErr:
			require.FailNowf(t, "ClearImageText returned early during writer handoff", "err=%v", err)
		default:
		}

		require.NoError(t, d.ReopenWriter())
		require.NoError(t, <-clearErr)

		has, err = d.HasImageTextData(ctx)
		require.NoError(t, err)
		assert.False(t, has)
	})
}

func TestDaemonUpgradePreservesStructuredPRLinksAcrossConcurrentWrite(t *testing.T) {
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
		return writeUserVersion(ctx, tx, 183)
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
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
		`SELECT structured_pr_links FROM sessions WHERE id = 'legacy-session'`,
	).Scan(&legacyStructured))
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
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
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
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
	require.NoError(t, cliDB.getReader().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM stats WHERE key = ?)`, dialogueDedupeCursorKey,
	).Scan(&cursorExists))
	assert.False(t, cursorExists, "non-daemon open must drain daemon-queued dialogue_dedupe_cursor")

	var dedupedCount int
	require.NoError(t, cliDB.getReader().QueryRowContext(ctx,
		`SELECT count(*) FROM messages WHERE session_id = 'dedupe-session' AND dialogue_text IS NULL AND dialogue_is_content = 1`,
	).Scan(&dedupedCount))
	assert.Equal(t, 2, dedupedCount)

	var triggerExists bool
	require.NoError(t, cliDB.getReader().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'trigger' AND name = 'messages_au')`,
	).Scan(&triggerExists))
	assert.True(t, triggerExists, "messages_au trigger must be restored after dialogue dedupe")
}

func TestEnsureIndexColumnsTransactionSafeForConcurrentReader(t *testing.T) {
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
	d.mu.Lock()
	err = ensureIndexColumnsWithHookLocked(ctx, d.getWriter(), "idx_messages_session_role",
		[]string{"session_id", "role", "is_system", "ordinal"},
		`CREATE INDEX idx_messages_session_role ON messages(session_id, role, is_system, ordinal)`,
		func() {
			hookRan = true
			readerErr = d.getReader().QueryRowContext(ctx,
				`SELECT count(*) FROM messages INDEXED BY idx_messages_session_role WHERE session_id = 'idx-session'`,
			).Scan(&readerCount)
		},
	)
	d.mu.Unlock()
	require.NoError(t, err)
	require.True(t, hookRan, "test must exercise the DROP+CREATE path")
	require.NoError(t, readerErr, "concurrent WAL reader must never observe a missing INDEXED BY index between DROP and CREATE")
	assert.Equal(t, 1, readerCount)

	// After commit, the index must carry all four widened columns.
	rows, err := d.getReader().QueryContext(ctx, `PRAGMA index_info('idx_messages_session_role')`)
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
		return writeUserVersion(ctx, tx, 110)
	}))
	require.NoError(t, d.Close())

	daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemonDB.Close()) })

	// Devin source_uuid scoping must have already completed before listen so
	// pinned-message lookups see the scoped UUID immediately.
	var sourceUUID string
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
		`SELECT source_uuid FROM messages WHERE session_id = 'devin:legacy-1' AND ordinal = 0`,
	).Scan(&sourceUUID))
	assert.Equal(t, "legacy-1:raw-uuid-1", sourceUUID)
}

func TestDeferredConversationUsageKeyBackfillPublishesUpdates(t *testing.T) {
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
			conversationUsageKeyBackfillPendingKey,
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
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
		`SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-1' AND message_id = 'm0'`,
	).Scan(&legacyRev))
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
		`SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-1' AND message_id = 'm1'`,
	).Scan(&freshRev))
	assert.Positive(t, legacyRev, "updating a legacy row with NULL usage_key must publish a usage_revision")
	assert.Zero(t, freshRev, "initializing a newly inserted post-upgrade row must not publish a usage_revision")
}

func TestDeferredConversationUsageKeyRestoreThenTokenUpdatePublishesRevision(t *testing.T) {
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
			conversationUsageKeyBackfillPendingKey,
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
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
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
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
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
	require.NoError(t, daemonDB.getReader().QueryRowContext(ctx,
		`SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-restore-1' AND message_id = 'm0'`,
	).Scan(&usageRev))
	assert.Positive(t, usageRev, "token-only update after trash restore must publish a usage_revision")
}

func TestVectorUnavailableErrorSurfacesOnSemanticAndHybridSearch(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)

	startingErr := fmt.Errorf("%w: search by meaning is still starting; try again in a few seconds", ErrSemanticTransient)
	d.SetVectorUnavailableError(startingErr)

	_, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: "hello", Mode: "semantic"})
	require.ErrorIs(t, err, ErrSemanticTransient)

	_, err = d.SearchContent(ctx, ContentSearchFilter{Pattern: "hello", Mode: "hybrid"})
	require.ErrorIs(t, err, ErrSemanticTransient)

	// Internal keyword leg must keep working while vector startup is pending.
	_, err = d.SearchContent(ctx, ContentSearchFilter{Pattern: "hello", Mode: "hybrid", KeywordOnly: true})
	require.NoError(t, err)

	// Clearing the error restores the default unconfigured error.
	d.SetVectorUnavailableError(nil)
	_, err = d.SearchContent(ctx, ContentSearchFilter{Pattern: "hello", Mode: "semantic"})
	require.ErrorIs(t, err, ErrSemanticUnavailable)
}
