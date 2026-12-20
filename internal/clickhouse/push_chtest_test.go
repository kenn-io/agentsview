//go:build chtest

package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func TestEnsureSchemaCreatesMissingDatabase(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn := chtest.ServerURL(t)
	database := "agentsview_boot_" + strings.ReplaceAll(t.Name(), "/", "_")
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	parsed.Path = "/" + database
	missingDSN := parsed.String()
	admin := chtest.Open(t, dsn, "default")
	status, err := ReadStatus(ctx, Target{URL: missingDSN}, fixtureMachine, "", nil, nil)
	require.NoError(t, err)
	assert.True(t, status.SchemaMissing)
	require.NoError(t, EnsureSchema(ctx, Target{URL: missingDSN}))
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.WithoutCancel(t.Context()),
			"DROP DATABASE IF EXISTS "+database+" SYNC")
	})
	conn := chtest.Open(t, missingDSN, database)
	assert.Equal(t, 0, chtest.Count(t, conn, "sessions", ""))
}

func TestNewConnectsReusesConnectionAndCreatesMissingDatabase(t *testing.T) {
	t.Parallel()

	t.Run("existing database reuses connection through schema and push", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		s, err := New(ctx, target, local, fixtureMachine, storage.PusherOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		require.NotNil(t, s.conn, "New must open a connection when the mirror database exists")
		opened := s.conn

		require.NoError(t, s.EnsureSchema(ctx))
		assert.Same(t, opened, s.conn, "EnsureSchema must reuse the connection New opened")

		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 3, res.SessionsPushed)
		assert.Same(t, opened, s.conn, "Push must reuse the connection New opened")

		conn := chtest.Open(t, target.URL, target.Database)
		assert.Equal(t, 3, chtest.Count(t, conn, "sessions", ""))
	})

	t.Run("missing_mirror_database", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, _ := seedFixture(t)
		dsn := chtest.ServerURL(t)
		database := "agentsview_boot_push_missing_db"
		parsed, err := url.Parse(dsn)
		require.NoError(t, err)
		parsed.Path = "/" + database
		missingTarget := Target{URL: parsed.String()}
		admin := chtest.Open(t, dsn, "default")
		_, err = admin.ExecContext(ctx, "DROP DATABASE IF EXISTS "+database+" SYNC")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = admin.ExecContext(context.WithoutCancel(t.Context()),
				"DROP DATABASE IF EXISTS "+database+" SYNC")
		})

		s, err := New(ctx, missingTarget, local, fixtureMachine, storage.PusherOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		assert.Nil(t, s.conn, "New defers opening the mirror connection until EnsureSchema creates the database")

		require.NoError(t, s.EnsureSchema(ctx))
		require.NotNil(t, s.conn)
		schemaConn := s.conn

		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 3, res.SessionsPushed)
		assert.Same(t, schemaConn, s.conn, "Push must reuse the connection EnsureSchema opened")

		conn := chtest.Open(t, missingTarget.URL, database)
		assert.Equal(t, 3, chtest.Count(t, conn, "sessions", ""))
	})

	t.Run("database dropped after connect is recreated on EnsureSchema", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		s, err := New(ctx, target, local, fixtureMachine, storage.PusherOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		require.NotNil(t, s.conn)

		admin := chtest.Open(t, target.URL, "default")
		_, err = admin.ExecContext(ctx, "DROP DATABASE "+target.Database+" SYNC")
		require.NoError(t, err)

		require.NoError(t, s.EnsureSchema(ctx))
		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 3, res.SessionsPushed)

		conn := chtest.Open(t, target.URL, target.Database)
		assert.Equal(t, 3, chtest.Count(t, conn, "sessions", ""))
	})
}

func TestPushMirrorsEveryTableAndSkipsUnchanged(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	session, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	session.ForkedFromSessionID = "original"
	require.NoError(t, local.UpsertSession(ctx, *session))
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE messages SET cwd = '/work/app', git_branch = 'fix/login' WHERE session_id = ? AND ordinal = 0`,
			fixtureAlphaID)
		return err
	}))

	first, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, first.SessionsPushed)
	assert.Equal(t, 4, first.MessagesPushed)
	assert.Zero(t, first.Errors)
	assert.True(t, first.Full, "the first push from an archive is full")
	assert.Equal(t, "first push from this archive", first.FullReason)

	conn := chtest.Open(t, target.URL, target.Database)
	assert.Equal(t, 3, chtest.Count(t, conn, "sessions", ""))
	assert.Equal(t, 4, chtest.Count(t, conn, "messages", ""))
	assert.Equal(t, 2, chtest.Count(t, conn, "tool_calls", ""))
	assert.Equal(t, 1, chtest.Count(t, conn, "tool_result_events", ""))
	assert.Equal(t, 1, chtest.Count(t, conn, "usage_events", ""))
	assert.Equal(t, 1, chtest.Count(t, conn, "secret_findings", ""))
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", ""))
	assert.Equal(t, 1, chtest.Count(t, conn, "pinned_messages", ""))

	var machine, archive, fp string
	var lastMessageAt *string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT machine, source_archive_id, agentsview_push_fingerprint,
		        toString(last_message_at)
		 FROM sessions WHERE id = ?`, fixtureAlphaID,
	).Scan(&machine, &archive, &fp, &lastMessageAt))
	assert.Equal(t, fixtureMachine, machine, "local sentinel machine takes the push machine")
	assert.Equal(t, s.archiveID, archive)
	assert.Len(t, fp, 64)
	require.NotNil(t, lastMessageAt)
	assert.Contains(t, *lastMessageAt, "2026-01-10 00:01:00")

	var summary string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT result_content FROM tool_calls WHERE session_id = ?`, fixtureAlphaID).Scan(&summary))
	assert.Empty(t, summary, "a summary equal to its single event is not stored")

	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	got, err := store.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "original", got.ForkedFromSessionID)
	mirrored, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.NotEmpty(t, mirrored)
	assert.Equal(t, "/work/app", mirrored[0].Cwd)
	assert.Equal(t, "fix/login", mirrored[0].GitBranch)

	second, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, second.SessionsPushed)
	assert.False(t, second.Full)
	// The cutoff moved past every seeded sync_marker, so the window is empty
	// and nothing is even fingerprinted.
	assert.Zero(t, second.SkippedUnchanged)

	status, err := s.Status(ctx)
	require.NoError(t, err)
	assert.Equal(t, 3, status.Sessions)
	assert.Equal(t, 4, status.Messages)
	assert.Equal(t, fixtureMachine, status.LastPushMachine)
	assert.Equal(t, SchemaVersion, status.SchemaVersion)
	assert.NotEmpty(t, status.LastPushAt)
}

func TestPushReplacesChangedSessionsWithoutLeavingOldRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	appendMessage(t, local, fixtureBetaID, "beta second", "2026-01-11T00:10:00.000Z")
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsPushed, "only the changed session is rewritten")
	assert.Equal(t, 2, res.MessagesPushed)

	conn := chtest.Open(t, target.URL, target.Database)
	assert.Equal(t, 2, chtest.Count(t, conn, "messages", "session_id = ?", fixtureBetaID))
	var minVersion, maxVersion uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT min(push_version), max(push_version) FROM messages WHERE session_id = ?`,
		fixtureBetaID).Scan(&minVersion, &maxVersion))
	assert.Equal(t, maxVersion, minVersion, "older message rows were deleted")
	var sessionVersion uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT push_version FROM sessions WHERE id = ?`, fixtureBetaID).Scan(&sessionVersion))
	assert.Equal(t, maxVersion, sessionVersion)
	var count int
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT message_count FROM sessions WHERE id = ?`, fixtureBetaID).Scan(&count))
	assert.Equal(t, 2, count)

	// A full push rewrites everything and leaves exactly one row per key.
	full, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, full.SessionsPushed)
	assert.True(t, full.Full)
	assert.Empty(t, full.FullReason, "a requested full push needs no explanation")
	assert.Equal(t, 5, chtest.Count(t, conn, "messages", ""))
	assert.Equal(t, 3, chtest.Count(t, conn, "sessions", ""))
}

func TestPushRemovesUsageForReplacedMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	first, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, first.Errors)
	conn := chtest.Open(t, target.URL, target.Database)
	require.Equal(t, 2, chtest.Count(t, conn, "usage_messages", "session_id = ?", fixtureAlphaID))

	session, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	for _, remaining := range []int{1, 0} {
		session.MessageCount = remaining
		_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: *session, Messages: messages[:remaining],
			DataVersion: 1, ReplaceMessages: true,
		}})
		require.NoError(t, err)
		beforePush, err := local.GetAllMessages(ctx, fixtureAlphaID)
		require.NoError(t, err)
		result, err := s.Push(ctx, true, nil)
		require.NoError(t, err)
		require.Zero(t, result.Errors)
		assert.Equal(t, remaining, chtest.Count(t, conn, "usage_messages", "session_id = ?", fixtureAlphaID))
		assert.Equal(t, remaining, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
		current, err := local.GetAllMessages(ctx, fixtureAlphaID)
		require.NoError(t, err)
		assert.Equal(t, beforePush, current, "pushing preserves the source messages")
		assert.Equal(t, 2, chtest.Count(t, conn, "usage_messages", "session_id != ?", fixtureAlphaID))
		var oldRows int
		require.NoError(t, conn.QueryRowContext(ctx,
			`SELECT count() FROM usage_messages m JOIN sessions s ON s.id = m.session_id
			 WHERE m.session_id = ? AND m.push_version < s.push_version`,
			fixtureAlphaID).Scan(&oldRows))
		assert.Zero(t, oldRows)
	}
}

func TestPushDeletesOnlyRowsWhoseKeysVanished(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	first, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, first.Errors)
	conn := chtest.Open(t, target.URL, target.Database)
	require.Equal(t, 2, chtest.Count(t, conn, "tool_calls", "session_id = ?", fixtureAlphaID))

	// Keep both messages but drop the second tool call of message 1, so one
	// tool_calls key vanishes while every message key is rewritten.
	session, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, messages[1].ToolCalls, 2)
	messages[1].ToolCalls = messages[1].ToolCalls[:1]
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: *session, Messages: messages, DataVersion: 1, ReplaceMessages: true,
	}})
	require.NoError(t, err)
	result, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)

	var tools []string
	rows, err := conn.QueryContext(ctx,
		"SELECT tool_name FROM tool_calls WHERE session_id = ? ORDER BY message_ordinal, call_index", fixtureAlphaID)
	require.NoError(t, err)
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		tools = append(tools, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	assert.Equal(t, []string{"search"}, tools, "the dropped tool call is deleted")
	assert.Equal(t, 2, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))

	// Rows whose key the push rewrote are left for ReplacingMergeTree to
	// collapse, so the push marks none of them deleted.
	var marked int
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT countIf(NOT _row_exists) FROM messages WHERE session_id = ?
		 SETTINGS final = 0, apply_deleted_mask = 0`, fixtureAlphaID).Scan(&marked))
	assert.Zero(t, marked)
}

func TestPushRemovesHardDeletedSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	conn := chtest.Open(t, target.URL, target.Database)
	// Views fill these on insert but never see a delete.
	derived := []string{"usage_messages", "terminal_event_snapshots"}
	for _, table := range derived {
		require.Equal(t, 1, chtest.Count(t, conn, table, "session_id = ?", fixtureBetaID), table)
	}

	require.NoError(t, local.SoftDeleteSession(t.Context(), fixtureBetaID))
	deleted, err := local.DeleteSessionIfTrashed(t.Context(), fixtureBetaID)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)

	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.DeletedStale)

	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))
	assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureBetaID))
	for _, table := range derived {
		assert.Zero(t, chtest.Count(t, conn, table, "session_id = ?", fixtureBetaID), table)
	}
	assert.Equal(t, 2, chtest.Count(t, conn, "sessions", ""))
}

func TestPushRemovesUnownedSessionsMissingLocally(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	_, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
	require.NoError(t, err)

	conn := chtest.Open(t, target.URL, target.Database)
	// Model mirror rows without an archive id: one for a session this
	// machine's archive no longer has, one for a session it still has, and
	// one under another machine's name.
	for _, unowned := range []struct{ id, machine string }{
		{"ch-sync-unowned-gone", fixtureMachine},
		{fixtureAlphaID, fixtureMachine},
		{"ch-sync-unowned-other", "other-machine"},
	} {
		_, err := conn.ExecContext(ctx, `INSERT INTO sessions SELECT * REPLACE (
				? AS id, ? AS machine, '' AS source_archive_id, push_version + 1 AS push_version)
			FROM (SELECT * FROM sessions WHERE id = ?)`, unowned.id, unowned.machine, fixtureAlphaID)
		require.NoError(t, err)
	}

	// The cleanup runs once per process, so the next process's first push
	// picks the rows up.
	res, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.DeletedStale)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", "ch-sync-unowned-gone"))
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", "ch-sync-unowned-other"))
}

// A rebuilt archive gets a new database ID and may have retired session IDs
// without journaling a deletion. The next push, even an incremental one, must
// take the full path that removes mirror rows missing locally.
func TestPushAfterArchiveRebuildRemovesRetiredSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	conn := chtest.Open(t, target.URL, target.Database)
	const retired = "ch-sync-retired-by-rebuild"
	_, err = conn.ExecContext(ctx, `INSERT INTO sessions SELECT * REPLACE (
			? AS id, push_version + 1 AS push_version)
		FROM (SELECT * FROM sessions WHERE id = ?)`, retired, fixtureAlphaID)
	require.NoError(t, err)

	// Same archive generation: an incremental push leaves the row alone.
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, res.DeletedStale)
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", retired))

	// The mirror was last pushed from another archive generation.
	require.NoError(t, writeMetadata(ctx, conn, map[string]string{
		s.archiveKey(databaseIDKeyBase): "previous-generation",
	}))
	res, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.DeletedStale)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", retired))
}

func TestPushRecoversFromFailureBeforeSessionRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	appendMessage(t, local, fixtureAlphaID, "alpha third", "2026-01-10T00:30:00.000Z")
	before, err := s.Status(ctx)
	require.NoError(t, err)

	boom := errors.New("simulated crash before session rows")
	s.hooks = &pushHooks{beforeSessionRows: func([]db.Session) error { return boom }}
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err, "a per-session failure is counted, not fatal")
	assert.Equal(t, 1, res.Errors)
	assert.Zero(t, res.SessionsPushed)

	conn := chtest.Open(t, target.URL, target.Database)
	assert.Equal(t, 3, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
		"dependents landed before the failure")
	var count int
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT message_count FROM sessions WHERE id = ?`, fixtureAlphaID).Scan(&count))
	assert.Equal(t, 2, count, "the session row keeps the old fingerprint and count")
	after, err := s.Status(ctx)
	require.NoError(t, err)
	assert.Equal(t, before.LastPushAt, after.LastPushAt, "the cursor does not advance past a failure")

	s.hooks = nil
	repaired, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, repaired.SessionsPushed)
	assert.Zero(t, repaired.Errors)
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT message_count FROM sessions WHERE id = ?`, fixtureAlphaID).Scan(&count))
	assert.Equal(t, 3, count)
	assert.Equal(t, 3, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
}

func TestPushHonorsProjectScopeAndRemovesMovedSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alpha"}})
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, res.SessionsPushed, "alpha and its child")

	conn := chtest.Open(t, target.URL, target.Database)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))
	assert.Equal(t, 2, chtest.Count(t, conn, "sessions", ""))

	// Move the child out of scope locally and push again: the scope filter
	// would never list it, but the unfiltered window does, so its rows go.
	child, err := local.GetSessionFull(ctx, fixtureChildID)
	require.NoError(t, err)
	child.Project = "elsewhere"
	moved := "2026-01-12T00:00:00.000Z"
	child.LocalModifiedAt = &moved
	msgs, err := local.GetAllMessages(ctx, fixtureChildID)
	require.NoError(t, err)
	_, err = local.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session: *child, Messages: msgs, DataVersion: 1, ReplaceMessages: true,
	}})
	require.NoError(t, err)

	res, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.DeletedStale)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureChildID))
	assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureChildID))

	// Changing the scope forces a full push.
	wider := newTestSync(t, local, target, storage.PusherOptions{})
	res, err = wider.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.True(t, res.Full)
	assert.Equal(t, "push scope changed", res.FullReason)
	assert.Equal(t, 3, chtest.Count(t, conn, "sessions", ""))
}

func TestPushRefreshesCurationWithoutContentChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	conn := chtest.Open(t, target.URL, target.Database)
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", ""))

	require.NoError(t, local.UnstarSession(t.Context(), fixtureAlphaID))
	ok, err := local.StarSession(t.Context(), fixtureBetaID)
	require.NoError(t, err)
	require.True(t, ok)

	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, res.SessionsPushed, "stars do not change session content")
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", ""))
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID))
}

func TestEnsureSchemaUpgradesOlderMirrorInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}
	require.NoError(t, EnsureSchema(ctx, target))

	conn := chtest.Open(t, dsn, database)
	_, err := conn.ExecContext(ctx, "ALTER TABLE sessions DROP COLUMN last_message_at")
	require.NoError(t, err)
	require.Error(t, CheckSchemaCompat(ctx, conn))

	require.NoError(t, EnsureSchema(ctx, target))
	assert.NoError(t, CheckSchemaCompat(ctx, conn))
	assert.NoError(t, CheckDataVersionCompat(ctx, conn))
}

func TestPushHonorsTargetPushBatchSize(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	tests := []struct {
		name      string
		batchSize int
		want      []int
	}{
		{"default fits the fixture in one batch", 0, []int{3}},
		{"configured size splits the fixture", 2, []int{2, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pusher, err := Backend{}.NewPusher(ctx, storage.ReplicaTarget{
				URL:           target.URL,
				Schema:        target.Database,
				MachineName:   fixtureMachine,
				PushBatchSize: tt.batchSize,
			}, local, storage.PusherOptions{})
			require.NoError(t, err)
			s, ok := pusher.(*Sync)
			require.True(t, ok)
			t.Cleanup(func() { s.Close() })
			var sizes []int
			s.hooks = &pushHooks{beforeSessionRows: func(batch []db.Session) error {
				sizes = append(sizes, len(batch))
				return nil
			}}
			res, err := s.Push(ctx, true, nil)
			require.NoError(t, err)
			assert.Equal(t, 3, res.SessionsPushed)
			assert.Equal(t, tt.want, sizes)
		})
	}
}

// TestPushRewritesMessagesWhenOnlyLocationsChange covers the upgrade path: a
// session already pushed without message locations is reparsed, and the only
// change is the recorded cwd and git branch. The push must rewrite its message
// rows, not just the session row.
func TestPushRewritesMessagesWhenOnlyLocationsChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	sess, err := local.GetSessionFull(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	msgs, err := local.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)
	for i := range msgs {
		msgs[i].Cwd = "/work/app"
		msgs[i].GitBranch = "fix/login"
	}
	modified := "2026-01-11T00:20:00.000Z"
	sess.LocalModifiedAt = &modified
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session:         *sess,
		Messages:        msgs,
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsPushed)
	assert.Equal(t, len(msgs), res.MessagesPushed, "a location-only change rewrites the message rows")

	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	mirrored, err := store.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.Len(t, mirrored, len(msgs))
	for _, m := range mirrored {
		assert.Equal(t, "/work/app", m.Cwd, "ordinal %d", m.Ordinal)
		assert.Equal(t, "fix/login", m.GitBranch, "ordinal %d", m.Ordinal)
	}
}
