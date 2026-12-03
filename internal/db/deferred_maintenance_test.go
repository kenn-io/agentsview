package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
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
	var beforeRoot int
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT rootpage FROM sqlite_master WHERE type = 'index' AND name = 'idx_insights_lookup'`,
	).Scan(&beforeRoot))
	require.Positive(t, beforeRoot)
	require.NoError(t, d.Close())

	d2, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d2.Close()) })
	var afterRoot int
	require.NoError(t, d2.getReader().QueryRowContext(ctx,
		`SELECT rootpage FROM sqlite_master WHERE type = 'index' AND name = 'idx_insights_lookup'`,
	).Scan(&afterRoot))
	assert.Equal(t, beforeRoot, afterRoot, "warm open must not drop and recreate idx_insights_lookup")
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
	// ensureIndexColumnsLocked must DROP and recreate it.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_messages_session_role`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `CREATE INDEX idx_messages_session_role ON messages(session_id, role)`)
		return err
	}))

	readCtx, stopReader := context.WithCancel(ctx)
	var readerErr error
	var wg sync.WaitGroup
	readerStarted := make(chan struct{})
	wg.Go(func() {
		close(readerStarted)
		for readCtx.Err() == nil {
			var count int
			err := d.getReader().QueryRowContext(ctx,
				`SELECT count(*) FROM messages INDEXED BY idx_messages_session_role WHERE session_id = 'idx-session'`,
			).Scan(&count)
			if err != nil {
				readerErr = err
				return
			}
		}
	})
	<-readerStarted

	d.mu.Lock()
	err = ensureIndexColumnsLocked(ctx, d.getWriter(), "idx_messages_session_role",
		[]string{"session_id", "role", "is_system", "ordinal"},
		`CREATE INDEX idx_messages_session_role ON messages(session_id, role, is_system, ordinal)`,
	)
	d.mu.Unlock()
	require.NoError(t, err)

	stopReader()
	wg.Wait()
	assert.NoError(t, readerErr, "concurrent WAL reader must never observe a missing INDEXED BY index during widening")
}
