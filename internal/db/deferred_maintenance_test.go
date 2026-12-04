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
)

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

func TestDeferredConversationUsageKeyUnchangedTouchKeepsRevision(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "conv-1", Project: "demo", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "conv-1", []Message{{SessionID: "conv-1", Ordinal: 0, Role: "assistant", Content: "legacy", TokenUsage: jsontext.Value(`{"input_tokens":10}`)}}))
	_, err = d.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET usage_key = NULL, usage_revision = 0 WHERE session_id = 'conv-1'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO archive_metadata(key, value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value = excluded.value`, conversationUsageKeyBackfillPendingKey)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	db, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var before, after, revision int64
	readGlobal := func() int64 {
		var v int64
		require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = ?), 0)`, conversationUsageRevisionKey).Scan(&v))
		return v
	}
	before = readGlobal()
	_, err = db.getWriter().ExecContext(ctx, `UPDATE messages SET token_usage = token_usage WHERE session_id = 'conv-1'`)
	require.NoError(t, err)
	require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-1'`).Scan(&revision))
	after = readGlobal()
	require.Zero(t, revision)
	require.Equal(t, before, after)
	_, err = db.getWriter().ExecContext(ctx, `UPDATE messages SET token_usage = '{"input_tokens":42}' WHERE session_id = 'conv-1'`)
	require.NoError(t, err)
	require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-1'`).Scan(&revision))
	assert.Positive(t, revision)
	assert.Greater(t, readGlobal(), before)
	_, err = db.getWriter().ExecContext(ctx, `UPDATE messages SET model=?,provider_id=? WHERE session_id='conv-1'`, "a\x1fb", "c")
	require.NoError(t, err)
	before = readGlobal()
	_, err = db.getWriter().ExecContext(ctx, `UPDATE messages SET model=?,provider_id=? WHERE session_id='conv-1'`, "a", "b\x1fc")
	require.NoError(t, err)
	require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT usage_revision FROM conversation_messages WHERE session_id = 'conv-1'`).Scan(&revision))
	assert.Greater(t, revision, before)
	assert.Greater(t, readGlobal(), before)
}

func pendingUsageRewriteFixture(t *testing.T) (*DB, Session, []Message, map[int]string) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	session := Session{ID: "chat", Project: "demo", Machine: "local", Agent: "codex"}
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "assistant", Content: "first", SourceUUID: "first", Model: "model-a", TokenUsage: jsontext.Value(`{"input_tokens":10}`)},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "second", SourceUUID: "second", Model: "model-b", TokenUsage: jsontext.Value(`{"input_tokens":20}`)},
	}
	require.NoError(t, d.UpsertSession(ctx, session))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	_, err = d.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	ids := map[int]string{}
	rows, err := d.getReader().QueryContext(ctx, `SELECT ordinal, message_id FROM conversation_messages WHERE session_id='chat' AND removed=0`)
	require.NoError(t, err)
	for rows.Next() {
		var ordinal int
		var id string
		require.NoError(t, rows.Scan(&ordinal, &id))
		ids[ordinal] = id
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	_, err = d.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET usage_key=NULL, usage_revision=0 WHERE session_id='chat'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value=excluded.value`, conversationUsageKeyBackfillPendingKey)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	db, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db, session, msgs, ids
}

func pendingUsageRevision(t *testing.T, db *DB, id string) (int, int64, int64, string) {
	t.Helper()
	var ordinal int
	var row, global int64
	var keyType string
	require.NoError(t, db.getReader().QueryRowContext(t.Context(), `SELECT ordinal,usage_revision,typeof(usage_key) FROM conversation_messages WHERE session_id='chat' AND message_id=? AND removed=0`, id).Scan(&ordinal, &row, &keyType))
	require.NoError(t, db.getReader().QueryRowContext(t.Context(), `SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key=?),0)`, conversationUsageRevisionKey).Scan(&global))
	return ordinal, row, global, keyType
}

func TestDeferredConversationUsageKeyRewrites(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		usage, batch, swap, edit bool
	}{
		{name: "truncate"},
		{name: "swap", swap: true},
		{name: "swap-edit", swap: true, edit: true},
		{name: "batch-unchanged", batch: true},
		{name: "usage-truncate", usage: true},
		{name: "usage-edit", usage: true, edit: true},
		{name: "usage-batch-truncate", usage: true, batch: true},
		{name: "usage-batch-edit", usage: true, batch: true, edit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, session, msgs, ids := pendingUsageRewriteFixture(t)
			ctx := t.Context()
			if tc.usage {
				db.SetArchiveContent(config.ArchiveContentUsage)
			}
			initial, err := db.ReadChangeStream(ctx, "", nil)
			require.NoError(t, err)
			var physicalID int64
			require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id='chat' AND ordinal=0`).Scan(&physicalID))
			_, _, before, _ := pendingUsageRevision(t, db, ids[0])
			wantID, wantOrdinal := ids[0], 0
			incoming := msgs[:1]
			if tc.swap {
				incoming = []Message{msgs[1], msgs[0]}
				incoming[0].Ordinal, incoming[1].Ordinal = 0, 1
				wantID = ids[1]
			} else if tc.batch && !tc.usage {
				incoming = msgs
			}
			if tc.edit {
				incoming[0].TokenUsage = jsontext.Value(`{"input_tokens":42}`)
			}
			if tc.batch {
				_, err = db.WriteSessionBatchContext(ctx, []SessionBatchWrite{{Session: session, Messages: incoming, ReplaceMessages: true, DataVersion: CurrentDataVersion()}})
			} else {
				err = db.ReplaceSessionMessages(ctx, "chat", incoming)
			}
			require.NoError(t, err)
			if tc.batch && !tc.usage && !tc.swap && !tc.edit {
				var afterID int64
				require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id='chat' AND ordinal=0`).Scan(&afterID))
				assert.Equal(t, physicalID, afterID)
			}
			ordinal, revision, global, keyType := pendingUsageRevision(t, db, wantID)
			assert.Equal(t, wantOrdinal, ordinal)
			assert.Equal(t, "text", keyType)
			if tc.edit {
				assert.Positive(t, revision)
				assert.Greater(t, global, before)
				batch, err := db.ReadChangeStream(ctx, initial.To, nil)
				require.NoError(t, err)
				found := false
				for _, message := range batch.Messages {
					if message.MessageID == wantID {
						found = true
						require.NotNil(t, message.Usage)
						assert.Equal(t, 42, message.Usage.InputTokens)
					}
				}
				assert.True(t, found, "changed usage must appear in the stream")
			} else {
				assert.Zero(t, revision)
				assert.Equal(t, before, global)
			}
			if tc.swap {
				ordinal, revision, _, _ = pendingUsageRevision(t, db, ids[0])
				assert.Equal(t, 1, ordinal)
				assert.Zero(t, revision)
			}
			if tc.usage {
				ordinal, _, _, _ = pendingUsageRevision(t, db, ids[1])
				assert.Equal(t, 1, ordinal)
			}
		})
	}
}

func TestDeferredConversationUsageKeyTailEditKeepsPrefixRevision(t *testing.T) {
	for _, method := range []string{"replace", "batch", "staged"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			db, session, msgs, ids := pendingUsageRewriteFixture(t)
			_, _, before, _ := pendingUsageRevision(t, db, ids[0])
			msgs[1].TokenUsage = jsontext.Value(`{"input_tokens":42}`)
			var err error
			switch method {
			case "replace":
				err = db.ReplaceSessionMessages(t.Context(), session.ID, msgs)
			case "batch":
				_, err = db.WriteSessionBatchContext(t.Context(), []SessionBatchWrite{{Session: session, Messages: msgs, ReplaceMessages: true, DataVersion: CurrentDataVersion()}})
			case "staged":
				err = db.ReplaceSessionContentStaged(t.Context(), session.ID, msgs, newScratchStagedResults(t), nil, nil)
			}
			require.NoError(t, err)
			_, prefix, after, _ := pendingUsageRevision(t, db, ids[0])
			_, changed, _, _ := pendingUsageRevision(t, db, ids[1])
			assert.Zero(t, prefix)
			assert.Greater(t, changed, before)
			assert.Greater(t, after, before)
		})
	}
}

func TestConversationUsageKeyLegacySeparatorUpdate(t *testing.T) {
	db, _, _, ids := pendingUsageRewriteFixture(t)
	ctx := t.Context()
	require.NoError(t, db.RunDeferredMaintenance(ctx))
	_, err := db.getWriter().ExecContext(ctx, `UPDATE messages SET provider_id=? WHERE session_id='chat' AND ordinal=0`, "p\x1e\x1fq")
	require.NoError(t, err)
	_, err = db.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET usage_key=(
		SELECT m.token_usage||char(31)||m.model||char(31)||m.provider_id||char(31)||COALESCE(m.timestamp,'')||char(31)||m.claude_message_id||char(31)||m.claude_request_id||char(31)||m.source_uuid
		FROM messages m WHERE m.session_id=conversation_messages.session_id AND m.ordinal=conversation_messages.ordinal
	), usage_revision=0 WHERE session_id='chat' AND message_id=?`, ids[0])
	require.NoError(t, err)
	initial, err := db.ReadChangeStream(ctx, "", nil)
	require.NoError(t, err)
	_, _, before, _ := pendingUsageRevision(t, db, ids[0])
	_, err = db.getWriter().ExecContext(ctx, `UPDATE messages SET provider_id=? WHERE session_id='chat' AND ordinal=0`, "p\x1fq")
	require.NoError(t, err)
	_, revision, after, _ := pendingUsageRevision(t, db, ids[0])
	assert.Greater(t, revision, before)
	assert.Greater(t, after, before)
	batch, err := db.ReadChangeStream(ctx, initial.To, nil)
	require.NoError(t, err)
	found := false
	for _, message := range batch.Messages {
		if message.MessageID == ids[0] {
			found = true
		}
	}
	assert.True(t, found, "changed usage must reach the stream")
}

func TestConversationUsageKeyLegacySeparatorRewrite(t *testing.T) {
	for _, tc := range []struct {
		name, oldProvider, newProvider string
		changed, settled               bool
	}{
		{name: "unchanged", oldProvider: "p\x1fq", newProvider: "p\x1fq"},
		{name: "escaped key collision", oldProvider: "p\x1e\x1fq", newProvider: "p\x1fq", changed: true},
		{name: "settled unchanged", oldProvider: "p\x1fq", newProvider: "p\x1fq", settled: true},
		{name: "settled escaped key collision", oldProvider: "p\x1e\x1fq", newProvider: "p\x1fq", changed: true, settled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _, msgs, ids := pendingUsageRewriteFixture(t)
			ctx := t.Context()
			if tc.settled {
				require.NoError(t, db.RunDeferredMaintenance(ctx))
				var pending bool
				require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key=?)`, conversationUsageKeyBackfillPendingKey).Scan(&pending))
				require.False(t, pending)
			}
			_, err := db.getWriter().ExecContext(ctx, `UPDATE messages SET provider_id=? WHERE session_id='chat' AND ordinal=0`, tc.oldProvider)
			require.NoError(t, err)
			// The released key format joined the raw fields with char(31).
			_, err = db.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET usage_key=(
				SELECT m.token_usage||char(31)||m.model||char(31)||m.provider_id||char(31)||COALESCE(m.timestamp,'')||char(31)||m.claude_message_id||char(31)||m.claude_request_id||char(31)||m.source_uuid
				FROM messages m WHERE m.session_id=conversation_messages.session_id AND m.ordinal=conversation_messages.ordinal
			), usage_revision=0 WHERE session_id='chat' AND message_id=?`, ids[0])
			require.NoError(t, err)
			initial, err := db.ReadChangeStream(ctx, "", nil)
			require.NoError(t, err)
			_, _, before, _ := pendingUsageRevision(t, db, ids[0])
			msgs[0].ProviderID = tc.newProvider
			require.NoError(t, db.ReplaceSessionMessages(ctx, "chat", msgs[:1]))
			_, revision, after, _ := pendingUsageRevision(t, db, ids[0])
			if !tc.changed {
				assert.Zero(t, revision)
				assert.Equal(t, before, after)
				return
			}
			assert.Greater(t, revision, before)
			assert.Greater(t, after, before)
			batch, err := db.ReadChangeStream(ctx, initial.To, nil)
			require.NoError(t, err)
			found := false
			for _, message := range batch.Messages {
				if message.MessageID == ids[0] {
					found = true
				}
			}
			assert.True(t, found, "changed usage must reach the stream")
		})
	}
}

func TestDeferredConversationUsageKeySeparatorUnchangedRewrite(t *testing.T) {
	for _, usage := range []bool{false, true} {
		name := "full"
		if usage {
			name = "usage-batch"
		}
		t.Run(name, func(t *testing.T) {
			db, session, msgs, ids := pendingUsageRewriteFixture(t)
			ctx := t.Context()
			if usage {
				db.SetArchiveContent(config.ArchiveContentUsage)
			}
			msgs[0].ProviderID = "provider\x1fid"
			_, err := db.getWriter().ExecContext(ctx, `UPDATE messages SET provider_id=? WHERE session_id='chat' AND ordinal=0`, msgs[0].ProviderID)
			require.NoError(t, err)
			_, err = db.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET usage_key=NULL, usage_revision=0 WHERE session_id='chat' AND message_id=?`, ids[0])
			require.NoError(t, err)
			_, err = db.getWriter().ExecContext(ctx, `CREATE TABLE test_rewritten_messages (ordinal INTEGER);
				CREATE TRIGGER test_record_rewritten_message AFTER DELETE ON messages BEGIN
					INSERT INTO test_rewritten_messages VALUES (OLD.ordinal);
				END`)
			require.NoError(t, err)
			_, _, before, _ := pendingUsageRevision(t, db, ids[0])
			if usage {
				_, err = db.WriteSessionBatchContext(ctx, []SessionBatchWrite{{Session: session, Messages: msgs[:1], ReplaceMessages: true, DataVersion: CurrentDataVersion()}})
			} else {
				err = db.ReplaceSessionMessages(ctx, "chat", msgs[:1])
			}
			require.NoError(t, err)
			var provider string
			require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT provider_id FROM messages WHERE session_id='chat' AND ordinal=0`).Scan(&provider))
			var rewritten bool
			require.NoError(t, db.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM test_rewritten_messages WHERE ordinal=0)`).Scan(&rewritten))
			assert.True(t, rewritten)
			assert.Equal(t, msgs[0].ProviderID, provider)
			_, revision, after, _ := pendingUsageRevision(t, db, ids[0])
			assert.Zero(t, revision)
			assert.Equal(t, before, after)
		})
	}
}

func TestDeferredConversationUsageKeySeparatorEdits(t *testing.T) {
	for _, tc := range []struct {
		name           string
		usage, changed bool
	}{
		{name: "full-unchanged"},
		{name: "full-collision", changed: true},
		{name: "usage-only-unchanged", usage: true},
		{name: "usage-only-collision", usage: true, changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _, msgs, ids := pendingUsageRewriteFixture(t)
			ctx := t.Context()
			if tc.usage {
				db.SetArchiveContent(config.ArchiveContentUsage)
			}
			_, err := db.getWriter().ExecContext(ctx, `UPDATE messages SET model=?,provider_id=? WHERE session_id='chat' AND ordinal=0`, "a\x1fb", "c")
			require.NoError(t, err)
			_, err = db.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET usage_key=NULL,usage_revision=0 WHERE session_id='chat' AND message_id=?`, ids[0])
			require.NoError(t, err)
			msgs[0].Model, msgs[0].ProviderID = "a\x1fb", "c"
			if tc.changed {
				require.NoError(t, db.RunDeferredMaintenance(ctx))
			}
			initial, err := db.ReadChangeStream(ctx, "", nil)
			require.NoError(t, err)
			_, _, before, _ := pendingUsageRevision(t, db, ids[0])
			stored := append([]Message(nil), msgs...)
			if tc.changed {
				msgs[0].Model, msgs[0].ProviderID = "a", "b\x1fc"
			}
			// Public writes strip control bytes from model names. Exercise the
			// shared rewrite transaction directly to preserve these values.
			err = db.Update(ctx, func(tx *sql.Tx) error {
				if err := reconcileRewrittenConversationTx(tx, "chat", stored, msgs[:1], tc.usage); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM messages WHERE session_id='chat'`); err != nil {
					return err
				}
				_, err := insertMessagesTx(tx, msgs[:1])
				return err
			})
			require.NoError(t, err)
			ordinal, revision, global, keyType := pendingUsageRevision(t, db, ids[0])
			assert.Zero(t, ordinal)
			assert.Equal(t, "text", keyType)
			if !tc.changed {
				assert.Zero(t, revision)
				assert.Equal(t, before, global)
				return
			}
			assert.Positive(t, revision)
			assert.Greater(t, global, before)
			batch, err := db.ReadChangeStream(ctx, initial.To, nil)
			require.NoError(t, err)
			found := false
			for _, message := range batch.Messages {
				if message.MessageID == ids[0] {
					found = true
					assert.Equal(t, "a", message.Model)
				}
			}
			assert.True(t, found, "changed usage must appear in the stream")
		})
	}
}
