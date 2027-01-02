package db_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestDeferredMaintenanceBackfillsReadPaths(t *testing.T) {
	// Not parallel: it shrinks the package batch size.
	t.Cleanup(db.SetToolCallFilesBatchSizeForTest(2))
	ctx := t.Context()
	d := coretest.Open(t)
	path := d.Path()
	coretest.InsertSession(t, d, "archive", "proj")
	coretest.InsertMessages(t, d, coretest.UserMsg("archive", 0, "hello"))
	w := d.Writer()
	_, err := w.Exec(ctx, `WITH ids(id) AS (VALUES (1), (7), (20))
		INSERT INTO tool_calls(id, message_id, session_id, tool_name, category, input_json, call_index)
		SELECT ids.id, m.id, m.session_id, 'list_directory', 'Read', '{"dir_path":"src"}', ids.id FROM messages m, ids`)
	require.NoError(t, err)
	needed, err := db.DeferredMaintenanceNeededLockedForTest(d, ctx, w)
	require.NoError(t, err)
	require.False(t, needed)
	_, err = w.Exec(ctx, `DELETE FROM stats WHERE key = ?`, db.ToolCallReadFilePathBackfillStatsKeyForTest)
	require.NoError(t, err)
	_, err = w.Exec(ctx, `CREATE TRIGGER stop_read_paths BEFORE INSERT ON stats
		WHEN NEW.key = '`+db.ToolCallReadFilePathBackfillStatsKeyForTest+`'
		BEGIN SELECT RAISE(ABORT, 'stopped'); END`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	require.True(t, daemon.DeferredMaintenancePending())
	var oldMarkers int
	require.NoError(t, daemon.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM stats WHERE key IN (?, ?) AND value = 1`,
		db.DeferredMaintenanceStatsKeyForTest, db.ToolCallFieldBackfillStatsKeyForTest).Scan(&oldMarkers))
	require.Equal(t, 2, oldMarkers)
	const state = `SELECT t.file_path, s.sync_marker, (SELECT value FROM stats WHERE key = ?)
		FROM tool_calls t JOIN sessions s ON s.id = t.session_id WHERE t.id = 20`
	var file sql.NullString
	var marker, after string
	var done sql.NullInt64
	require.NoError(t, daemon.Reader().QueryRowContext(ctx, state, db.ToolCallReadFilePathBackfillStatsKeyForTest).Scan(&file, &marker, &done))
	assert.False(t, file.Valid)
	assert.False(t, done.Valid)
	require.ErrorContains(t, daemon.RunDeferredMaintenance(ctx), "stopped")
	var repaired int
	require.NoError(t, daemon.Reader().QueryRowContext(ctx, "SELECT count(*) FROM tool_calls WHERE file_path = 'src'").Scan(&repaired))
	assert.Equal(t, 2, repaired, "only the last batch rolls back with the marker")
	require.NoError(t, daemon.Reader().QueryRowContext(ctx, state, db.ToolCallReadFilePathBackfillStatsKeyForTest).Scan(&file, &after, &done))
	assert.False(t, file.Valid)
	assert.False(t, done.Valid)
	assert.Greater(t, after, marker)
	marker = after
	_, err = daemon.Writer().Exec(ctx, "DROP TRIGGER stop_read_paths")
	require.NoError(t, err)
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	require.NoError(t, daemon.Reader().QueryRowContext(ctx, state, db.ToolCallReadFilePathBackfillStatsKeyForTest).Scan(&file, &after, &done))
	assert.Equal(t, "src", file.String)
	assert.Greater(t, after, marker)
	assert.Equal(t, int64(1), done.Int64)
	needed, err = db.DeferredMaintenanceNeededLockedForTest(daemon, ctx, daemon.Writer())
	require.NoError(t, err)
	assert.False(t, needed)
}

const narrowToolCategoryIndexSQL = `DROP INDEX idx_tool_calls_session_category;
	CREATE INDEX idx_tool_calls_session_category ON tool_calls(session_id, category)`

func TestSettledMarkerQueuesDeferredMaintenance(t *testing.T) {
	for _, signal := range []string{
		db.ConversationVisibleBackfillPendingKey,
		db.ConversationUsageKeyBackfillPendingKey,
		db.SessionGitBranchBackfillStatsKeyForTest,
		db.ClaudeFastStatsKey,
		"missing cursor index",
		"missing cursor cache index",
		"missing session activity index",
		"missing pending signals index",
		"narrow message count index",
		"narrow recent activity index",
		"narrow project branch index",
		"narrow tool category index",
		"missing message reporting hour index",
		"missing tool reporting hour index",
		"missing recent files index",
		"missing file activity copy",
		"missing file activity session index",
	} {
		t.Run(signal, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "sessions.db")
			d, err := db.Open(ctx, path)
			require.NoError(t, err)
			require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
			switch signal {
			case db.ConversationVisibleBackfillPendingKey, db.ConversationUsageKeyBackfillPendingKey:
				_, err = d.Writer().ExecContext(ctx, `INSERT INTO archive_metadata(key, value) VALUES (?, '1')`, signal)
			case db.ClaudeFastStatsKey:
				_, err = d.Writer().ExecContext(ctx, `INSERT OR REPLACE INTO stats(key, value) VALUES (?, 0)`, signal)
			case db.SessionGitBranchBackfillStatsKeyForTest:
				_, err = d.Writer().ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, signal)
			case "missing message reporting hour index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_messages_reporting_hour`)
			case "missing tool reporting hour index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_tool_result_events_reporting_hour`)
			case "missing file activity copy":
				_, err = d.Writer().ExecContext(ctx, `DELETE FROM stats WHERE key = 'tool_call_files_v1'`)
			case "missing file activity session index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_sessions_file_activity`)
			case "missing recent files index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_tool_calls_category_file_path`)
			case "missing cursor cache index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_cursor_usage_events_cache_source`)
			case "missing cursor index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_cursor_usage_events_account_time`)
			case "missing session activity index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_sessions_activity`)
			case "narrow tool category index":
				_, err = d.Writer().ExecContext(ctx, narrowToolCategoryIndexSQL)
			case "missing pending signals index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_sessions_signals_pending`)
			case "narrow recent activity index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_sessions_recent_utc;
					CREATE INDEX idx_sessions_recent_utc ON sessions(`+db.SQLiteInstant(db.ActivityCoalesceSQLite)+` DESC, id DESC)`)
			case "narrow project branch index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_sessions_project_git_branch;
					CREATE INDEX idx_sessions_project_git_branch ON sessions(project, git_branch) WHERE git_branch != ''`)
			case "narrow message count index":
				_, err = d.Writer().ExecContext(ctx, `DROP INDEX idx_sessions_message_count; CREATE INDEX idx_sessions_message_count ON sessions(message_count)`)
			}
			require.NoError(t, err)
			require.NoError(t, d.Close())
			daemon, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, daemon.Close()) })
			assert.True(t, daemon.DeferredMaintenancePending())
			if signal == "narrow tool category index" {
				coretest.RequireIndexColumns(t, daemon, "idx_tool_calls_session_category", []string{"session_id", "category"})
			}
			if strings.HasPrefix(signal, "narrow ") {
				require.NoError(t, daemon.RunDeferredMaintenance(ctx))
				needed, err := db.DeferredMaintenanceNeededLockedForTest(daemon, ctx, daemon.Writer())
				require.NoError(t, err)
				assert.False(t, needed)
			}
			switch signal {
			case "narrow recent activity index":
				coretest.RequireIndexColumns(t, daemon, "idx_sessions_recent_utc", []string{coretest.IndexExpression, "id", "deleted_at", "message_count"})
			case "narrow project branch index":
				var columns string
				require.NoError(t, daemon.Reader().QueryRow(ctx, "SELECT group_concat(name) FROM pragma_index_info('idx_sessions_project_git_branch')").Scan(&columns))
				assert.ElementsMatch(t, db.SessionMessageCountIndexColumnsForTest, strings.Split(columns, ","))
			}
		})
	}
}

func TestDaemonOpenDefersPushLinksScan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")

	d, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID:      "push-session",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "push-session",
		coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678"),
	))
	// Simulate an archive upgrading from version 194 (before push-links backfill).
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM branch_pushes`); err != nil {
			return err
		}
		return db.WriteUserVersion(ctx, tx, 194)
	}))
	require.NoError(t, d.Close())

	daemonDB, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemonDB.Close()) })

	// Daemon open must queue push-link backfill without scanning tool_calls synchronously.
	assert.True(t, daemonDB.PRLinksBackfillPending.Load())
	var pushCount int
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM branch_pushes`).Scan(&pushCount))
	assert.Zero(t, pushCount, "push-links backfill must not run synchronously during OpenDaemonWithProgress")

	// Read-only opens must continue to work while the backfill is pending.
	ro, err := db.OpenReadOnly(ctx, path)
	require.NoError(t, err)
	require.NoError(t, ro.Close())

	// Draining BackfillPRLinks completes the deferred push-links scan.
	require.NoError(t, daemonDB.BackfillPRLinks(ctx))
	assert.False(t, daemonDB.PRLinksBackfillPending.Load())
	require.NoError(t, daemonDB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM branch_pushes`).Scan(&pushCount))
	assert.Positive(t, pushCount, "BackfillPRLinks must populate branch_pushes")
}

func TestClearImageTextFastNoOpWhenEmpty(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	// Closing the writer proves ClearImageText does not acquire a write lock or
	// start a write transaction when no image-text rows are present.
	require.NoError(t, d.CloseWriter())
	require.NoError(t, d.ClearImageText(ctx))
}

func TestClearImageTextWaitsAcrossWriterHandoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		d := coretest.Open(t)
		require.NoError(t, d.UpsertSession(ctx, db.Session{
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

func TestDeferredToolCallFieldsRetryAcrossBatches(t *testing.T) {
	// Not parallel: it shrinks the package batch size.
	t.Cleanup(db.SetToolCallFilesBatchSizeForTest(2))
	ctx := t.Context()
	d := coretest.Open(t)
	seedSessionWithMessage(t, d, "archive")
	clearToolCallFieldBackfillSentinel(t, d)
	_, err := d.Writer().Exec(ctx, `DELETE FROM stats WHERE key = 'deferred_maintenance_v1';
		WITH ids(id) AS (VALUES (1), (7), (20), (33))
		INSERT INTO tool_calls(id, message_id, session_id, tool_name, category, input_json)
		SELECT ids.id, m.id, m.session_id, 'Edit', 'Edit', '{"path":"a.go"}' FROM ids, messages m;
		CREATE TRIGGER stop_fields BEFORE UPDATE OF file_path ON tool_calls WHEN NEW.id = 20
		BEGIN SELECT RAISE(ABORT, 'stopped'); END`)
	require.NoError(t, err)
	path := d.Path()
	require.NoError(t, d.Close())
	daemon, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	check := func(want int, pending bool) {
		t.Helper()
		var repaired int
		require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT count(*) FROM tool_calls
			WHERE file_path = 'a.go' AND call_index = CASE id WHEN 1 THEN 0 WHEN 7 THEN 1 WHEN 20 THEN 2 WHEN 33 THEN 3 END`).Scan(&repaired))
		assert.Equal(t, want, repaired)
		needed, err := db.ShouldRunToolCallFieldBackfillLockedForTest(daemon, ctx, daemon.Writer())
		require.NoError(t, err)
		assert.Equal(t, pending, needed)
	}
	require.ErrorContains(t, daemon.RunDeferredMaintenance(ctx), "stopped")
	check(2, true)
	_, err = daemon.Writer().Exec(ctx, "DROP TRIGGER stop_fields")
	require.NoError(t, err)
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	check(4, false)
}

func TestDeferredFileActivityCopyKeepsProgressWhenStopped(t *testing.T) {
	// Not parallel: it shrinks the package batch size.
	t.Cleanup(db.SetToolCallFilesBatchSizeForTest(2))
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := db.Open(ctx, path)
	require.NoError(t, err)
	coretest.InsertSession(t, d, "archive", "proj")
	coretest.InsertMessages(t, d, coretest.UserMsg("archive", 0, "hello"))
	w := d.Writer()
	_, err = w.Exec(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 5)
		INSERT INTO tool_calls(id, message_id, session_id, tool_name, category, file_path, call_index)
		SELECT n.i, m.id, m.session_id, 'Edit', 'Edit', 'a.go', n.i FROM n, messages m`)
	require.NoError(t, err)
	_, err = w.Exec(ctx, `DELETE FROM tool_call_files;
		DELETE FROM stats WHERE key = 'tool_call_files_v1';
		CREATE TRIGGER stop_copy BEFORE INSERT ON tool_call_files WHEN NEW.tool_call_id > 3
		BEGIN SELECT RAISE(ABORT, 'stopped'); END`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	count := func(q string) (n int) {
		t.Helper()
		require.NoError(t, daemon.Reader().QueryRowContext(ctx, q).Scan(&n))
		return n
	}
	const copied = `SELECT count(*) FROM tool_call_files`
	const marked = `SELECT count(*) FROM stats WHERE key = 'tool_call_files_v1'`
	require.ErrorContains(t, daemon.RunDeferredMaintenance(ctx), "stopped")
	kept := count(copied)
	assert.Positive(t, kept, "a stopped copy keeps the rows it finished")
	assert.Zero(t, count(marked))

	// Rows already copied are not copied again on the retry.
	_, err = daemon.Writer().Exec(ctx, `DROP TRIGGER stop_copy;
		CREATE TRIGGER no_recopy BEFORE INSERT ON tool_call_files
		WHEN EXISTS (SELECT 1 FROM tool_call_files WHERE tool_call_id = NEW.tool_call_id)
		BEGIN SELECT RAISE(ABORT, 'copied twice'); END`)
	require.NoError(t, err)
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	assert.Equal(t, 5, count(copied))
	assert.Equal(t, 1, count(marked))

	_, err = daemon.Writer().Exec(ctx, "ANALYZE")
	require.NoError(t, err)
	plan := coretest.QueryPlanOf(t, daemon, db.ToolCallFilesSelectForTest+" AND tc.id > ? AND tc.id <= ?", 0, 1)
	assert.NotContains(t, plan, "SCAN m", "a batch reads only its own messages")
}
