//go:build chtest

package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/dbtest"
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

	editAndAppendMessage(t, local, fixtureBetaID, "beta second", "2026-01-11T00:10:00.000Z")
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

func TestEnsureSchemaDefaultsTranscriptCodecs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	conn := chtest.Open(t, dsn, database)
	require.NoError(t, EnsureSchemaOn(ctx, conn))

	checkCodecs := func(inputCodec string) {
		t.Helper()
		cols, err := readColumns(ctx, conn)
		require.NoError(t, err)
		assert.Equal(t, "CODEC(ZSTD(3))", cols["messages"]["content"].codec)
		assert.Equal(t, "CODEC(ZSTD(3))", cols["tool_result_events"]["content"].codec)
		assert.Equal(t, inputCodec, cols["tool_calls"]["input_json"].codec)
		assert.Empty(t, cols["tool_calls"]["result_content"].codec)
	}
	checkCodecs("CODEC(ZSTD(3))")

	// Simulate an older mirror with one operator-selected codec.
	for _, stmt := range []string{
		"ALTER TABLE messages MODIFY COLUMN content REMOVE CODEC",
		"ALTER TABLE tool_result_events MODIFY COLUMN content REMOVE CODEC",
		"ALTER TABLE tool_calls MODIFY COLUMN input_json CODEC(LZ4)",
		"INSERT INTO messages (session_id, ordinal, content, push_version) VALUES ('a', 0, 'before', 1)",
	} {
		_, err := conn.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, EnsureSchemaOn(ctx, conn))
	checkCodecs("CODEC(LZ4)")
	_, err := conn.ExecContext(ctx, "INSERT INTO messages (session_id, ordinal, content, push_version) VALUES ('a', 1, 'after', 2)")
	require.NoError(t, err)
	assert.Equal(t, 2, chtest.Count(t, conn, "messages", "content IN ('before', 'after')"))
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

// Two machines share a copied session ID: the newer machine owns the mirror row
// and continues the session, while the older machine hard-deletes it locally or
// runs push --full with its older copy. Neither push may remove or overwrite
// the newer machine's mirror session, nor overwrite its stars.
func TestPushPreservesSessionOwnedByAnotherArchive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	localOld, target := seedFixture(t)
	localNew := dbtest.OpenTestDB(t)
	_, err := localNew.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-new-laptop", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	// Seed the shared session on the new machine with additional messages so it
	// has 4 messages versus the old machine's 2.
	newStarted := "2026-01-10T00:00:00.000Z"
	newEnded := "2026-01-10T00:40:00.000Z"
	_, err = localNew.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: fixtureAlphaID, Project: "alpha", Machine: "new-laptop", Agent: "claude",
			StartedAt: &newStarted, EndedAt: &newEnded, MessageCount: 4, UserMessageCount: 2,
		},
		Messages: []db.Message{
			fixtureMessage(fixtureAlphaID, 0, "user", "alpha first", "2026-01-10T00:00:00.000Z"),
			fixtureMessage(fixtureAlphaID, 1, "assistant", "alpha second", "2026-01-10T00:10:00.000Z"),
			fixtureMessage(fixtureAlphaID, 2, "user", "alpha third", "2026-01-10T00:20:00.000Z"),
			fixtureMessage(fixtureAlphaID, 3, "assistant", "alpha fourth", "2026-01-10T00:40:00.000Z"),
		},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	// New laptop pushes first and owns fixtureAlphaID in the mirror.
	syncNew, err := New(ctx, target, localNew, "new-laptop", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncNew.Close() })
	resNew, err := syncNew.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, resNew.SessionsPushed)

	// Old laptop runs an initial push and then push --full; both must skip
	// fixtureAlphaID and preserve the new laptop's 4-message copy.
	syncOld := newTestSync(t, localOld, target, storage.PusherOptions{})
	require.NotEqual(t, syncOld.archiveID, syncNew.archiveID)
	resOld, err := syncOld.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resOld.SkippedConflicts)
	assert.Equal(t, 2, resOld.SessionsPushed, "old machine pushes only its unconflicted sessions")

	conn := chtest.Open(t, target.URL, target.Database)
	var owner string
	var msgCount int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT source_archive_id, message_count FROM sessions WHERE id = ?", fixtureAlphaID).Scan(&owner, &msgCount))
	assert.Equal(t, syncNew.archiveID, owner)
	assert.Equal(t, 4, msgCount)
	assert.Equal(t, 4, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
	assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureAlphaID),
		"old machine's local star must not be written onto another archive's session")

	// An idle change-triggered push must converge instead of rewriting curation
	// forever when a local star points at a foreign-owned session.
	idleStart := mirrorClock(t, conn)
	idle, err := syncOld.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	assert.Zero(t, idle.SessionsPushed)
	assert.Zero(t, idle.SkippedConflicts, "idle push converges and skips mirror work")
	assert.Zero(t, mirrorQueriesSince(t, conn, idleStart, "query_kind != 'Select'"),
		"idle watch push must not write to ClickHouse when local star points at foreign session")
	assert.Zero(t, mirrorQueriesSince(t, conn, idleStart,
		"has(tables, currentDatabase() || '.sessions') AND query NOT ILIKE '%MAX(data_version)%'"),
		"idle watch push must not read session rows beyond data version check")

	resOldFull, err := syncOld.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resOldFull.SkippedConflicts)
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT source_archive_id, message_count FROM sessions WHERE id = ?", fixtureAlphaID).Scan(&owner, &msgCount))
	assert.Equal(t, syncNew.archiveID, owner)
	assert.Equal(t, 4, msgCount)
	assert.Equal(t, 4, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))

	// Permanently deleting the shared session on the old machine and running a
	// normal push must not delete the new laptop's copy from the mirror, while
	// still deleting the old machine's own child session.
	require.NoError(t, localOld.SoftDeleteSession(ctx, fixtureAlphaID))
	deleted, err := localOld.DeleteSessionIfTrashed(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.EqualValues(t, 2, deleted)

	resDelete, err := syncOld.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resDelete.DeletedStale, "only the old machine's own child session is removed")
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureChildID))
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
	assert.Equal(t, 4, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
}

// Moving a session out of a filtered push's scope on one archive must not
// delete that session when another archive owns it in the mirror.
func TestPushOutOfScopeMoveDoesNotDeleteForeignSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	localB := dbtest.OpenTestDB(t)
	_, err := localB.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-other-host", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	started := "2026-01-10T00:00:00.000Z"
	_, err = localB.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: fixtureChildID, Project: "alpha", Machine: "other-host", Agent: "claude",
			StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
		},
		Messages:        []db.Message{fixtureMessage(fixtureChildID, 0, "user", "owned by B", started)},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	syncB, err := New(ctx, target, localB, "other-host", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncB.Close() })
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)

	syncA := newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"alpha"}})
	_, err = syncA.Push(ctx, false, nil)
	require.NoError(t, err)

	child, err := localA.GetSessionFull(ctx, fixtureChildID)
	require.NoError(t, err)
	child.Project = "elsewhere"
	moved := "2026-01-12T00:00:00.000Z"
	child.LocalModifiedAt = &moved
	msgs, err := localA.GetAllMessages(ctx, fixtureChildID)
	require.NoError(t, err)
	_, err = localA.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: *child, Messages: msgs, DataVersion: 1, ReplaceMessages: true,
	}})
	require.NoError(t, err)

	res, err := syncA.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, res.DeletedStale)
	conn := chtest.Open(t, target.URL, target.Database)
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ? AND source_archive_id = ?", fixtureChildID, syncB.archiveID))
}

// With ReplacingMergeTree merges stopped, an older unmerged row in sessions
// naming archive A must not let archive A's curation cleanup delete archive B's
// star on a session that archive B now owns.
func TestCurationCleanupRespectsFinalSessionOwner(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	syncA := newTestSync(t, localA, target, storage.PusherOptions{})
	_, err := syncA.Push(ctx, false, nil)
	require.NoError(t, err)

	conn := chtest.Open(t, target.URL, target.Database)
	_, err = conn.ExecContext(ctx, "SYSTEM STOP MERGES sessions")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = conn.ExecContext(context.Background(), "SYSTEM START MERGES sessions") })

	// Hand fixtureAlphaID to another archive at a higher push_version without
	// merging away archive A's superseded row, and give the new owner's star a
	// version strictly above A's existing star (and below A's upcoming refresh).
	_, err = localA.StarSession(ctx, fixtureAlphaID)
	require.NoError(t, err)
	_, err = syncA.Push(ctx, false, nil)
	require.NoError(t, err)
	var origStarVer uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT push_version FROM starred_sessions FINAL WHERE session_id = ?", fixtureAlphaID).Scan(&origStarVer))
	foreignStarVer := origStarVer + 1

	_, err = conn.ExecContext(ctx, `INSERT INTO sessions SELECT * REPLACE (
			'archive-new-owner' AS source_archive_id, 'new-host' AS machine, push_version + 10 AS push_version)
		FROM (SELECT * FROM sessions WHERE id = ?)`, fixtureAlphaID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `INSERT INTO starred_sessions (session_id, created_at, push_version)
		VALUES (?, now64(3), ?)`, fixtureAlphaID, foreignStarVer)
	require.NoError(t, err)

	// Trigger a curation refresh on archive A by starring its own beta session.
	_, err = localA.StarSession(ctx, fixtureBetaID)
	require.NoError(t, err)
	_, err = syncA.Push(ctx, false, nil)
	require.NoError(t, err)

	var survivingStarVer uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT push_version FROM starred_sessions FINAL WHERE session_id = ?", fixtureAlphaID).Scan(&survivingStarVer))
	assert.Equal(t, foreignStarVer, survivingStarVer,
		"superseded session ownership row must not let old owner delete or overwrite new owner's star")
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID))
}

// If archive B is interrupted after writing its usage snapshot and before its
// session row lands, archive A must recognize archive B's ownership and skip
// the session instead of overwriting it.
func TestPushSkipsForeignInterruptedPublicationSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	localB := dbtest.OpenTestDB(t)
	_, err := localB.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-interrupted-owner", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	started := "2026-01-10T00:00:00.000Z"
	_, err = localB.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: fixtureAlphaID, Project: "alpha", Machine: "host-b", Agent: "claude",
			StartedAt: &started, MessageCount: 3, UserMessageCount: 2,
		},
		Messages: []db.Message{
			fixtureMessage(fixtureAlphaID, 0, "user", "b1", "2026-01-10T00:00:00.000Z"),
			fixtureMessage(fixtureAlphaID, 1, "assistant", "b2", "2026-01-10T00:10:00.000Z"),
			fixtureMessage(fixtureAlphaID, 2, "user", "b3", "2026-01-10T00:20:00.000Z"),
		},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	syncB, err := New(ctx, target, localB, "host-b", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncB.Close() })
	// Let archive B publish its usage snapshot, then simulate a crash before the
	// session row lands by removing only the sessions row after a clean push.
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)
	conn := chtest.Open(t, target.URL, target.Database)
	_, err = conn.ExecContext(ctx, "DELETE FROM sessions WHERE id = ? SETTINGS lightweight_deletes_sync = 2", fixtureAlphaID)
	require.NoError(t, err)
	require.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
	require.Equal(t, 1, chtest.Count(t, conn, usageSessionSnapshotTable, "id = ? AND source_archive_id = ?", fixtureAlphaID, syncB.archiveID))

	syncA := newTestSync(t, localA, target, storage.PusherOptions{})
	res, err := syncA.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SkippedConflicts)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
		"archive A must not overwrite archive B's interrupted publication")
	assert.Equal(t, 3, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
}

// If archive A stars a session while archive B owns it in the mirror, archive A
// stays idle while B still owns it; once B removes its mirrored copy and A
// claims ownership on a full push, A's local star lands in ClickHouse without
// requiring any local star edit.
func TestCurationRestoresStarWhenForeignSessionBecomesOwned(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	localB := dbtest.OpenTestDB(t)
	_, err := localB.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-initial-owner", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	started := "2026-01-10T00:00:00.000Z"
	_, err = localB.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: fixtureAlphaID, Project: "alpha", Machine: "host-b", Agent: "claude",
			StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
		},
		Messages:        []db.Message{fixtureMessage(fixtureAlphaID, 0, "user", "owned by b", started)},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	syncB, err := New(ctx, target, localB, "host-b", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncB.Close() })
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)

	// Archive A stars fixtureAlphaID locally and pushes while B still owns it.
	_, err = localA.StarSession(ctx, fixtureAlphaID)
	require.NoError(t, err)
	syncA := newTestSync(t, localA, target, storage.PusherOptions{})
	res, err := syncA.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SkippedConflicts)

	conn := chtest.Open(t, target.URL, target.Database)
	assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureAlphaID),
		"archive A must not star archive B's session")

	// While B still owns fixtureAlphaID, an idle watch push on A stays idle.
	idleStart := mirrorClock(t, conn)
	idle, err := syncA.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	assert.Zero(t, idle.SessionsPushed)
	assert.Zero(t, idle.SkippedConflicts)
	assert.Zero(t, mirrorQueriesSince(t, conn, idleStart, "query_kind != 'Select'"),
		"idle watch push must not write when locally starred session is foreign-owned")
	assert.Zero(t, mirrorQueriesSince(t, conn, idleStart,
		"has(tables, currentDatabase() || '.sessions') AND query NOT ILIKE '%MAX(data_version)%'"),
		"idle watch push must not query sessions beyond data version check")

	// Archive B removes its copy from the mirror.
	require.NoError(t, localB.DeleteSession(ctx, fixtureAlphaID))
	_, err = syncB.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))

	// Archive A republishes with --full without touching local stars; A now
	// owns fixtureAlphaID and its local star must be restored in ClickHouse.
	republish, err := syncA.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Zero(t, republish.SkippedConflicts)
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ? AND source_archive_id = ?", fixtureAlphaID, syncA.archiveID))
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureAlphaID),
		"local star must land once archive A takes ownership on --full push")
}

// Legacy mirror rows with no source_archive_id compare against each local
// session's MirroredSessionMachine rather than the pusher's fallback machine,
// so imported sessions keep their machine label, adopt cleanly on --full, and
// accept star updates, while mismatched legacy rows remain conflicts.
func TestPushAdoptsLegacyRowWithImportedMachineName(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	started := "2026-01-12T00:00:00.000Z"
	const importedID = "sess-imported-legacy"
	const foreignLegacyID = "sess-foreign-legacy"
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{
		{
			Session: db.Session{
				ID: importedID, Project: "alpha", Machine: "imported-workstation", Agent: "claude",
				StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
			},
			Messages:        []db.Message{fixtureMessage(importedID, 0, "user", "imported hello", started)},
			DataVersion:     1,
			ReplaceMessages: true,
		},
		{
			Session: db.Session{
				ID: foreignLegacyID, Project: "alpha", Machine: "imported-workstation", Agent: "claude",
				StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
			},
			Messages:        []db.Message{fixtureMessage(foreignLegacyID, 0, "user", "foreign legacy", started)},
			DataVersion:     1,
			ReplaceMessages: true,
		},
	})
	require.NoError(t, err)
	_, err = local.StarSession(ctx, importedID)
	require.NoError(t, err)

	syncer, err := New(ctx, target, local, "current-laptop", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncer.Close() })
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	conn := chtest.Open(t, target.URL, target.Database)
	// Replace both rows with legacy mirror rows (push_version = 1, empty
	// source_archive_id, no usage snapshot): importedID keeps its matching
	// imported machine name; foreignLegacyID belongs to another host.
	_, err = conn.ExecContext(ctx,
		"DELETE FROM "+usageSessionSnapshotTable+" WHERE id IN (?, ?) SETTINGS lightweight_deletes_sync = 2",
		importedID, foreignLegacyID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"DELETE FROM sessions WHERE id IN (?, ?) SETTINGS lightweight_deletes_sync = 2",
		importedID, foreignLegacyID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'imported-workstation', 'claude', 1, 1, '', 1)",
		importedID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'other-workstation', 'claude', 1, 1, '', 1)",
		foreignLegacyID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "DELETE FROM starred_sessions WHERE session_id = ? SETTINGS lightweight_deletes_sync = 2", importedID)
	require.NoError(t, err)

	// Verify classifyResidentSessions treats importedID as owned (and
	// foreignLegacyID as foreign) even before --full adopts it.
	owned, foreign, err := syncer.classifyResidentSessions(ctx, []string{importedID, foreignLegacyID})
	require.NoError(t, err)
	assert.True(t, owned[importedID], "legacy row matching MirroredSessionMachine must be owned")
	assert.True(t, foreign[foreignLegacyID], "legacy row for another machine must be foreign")

	// --full must adopt importedID (stamping source_archive_id and rewriting
	// its star) while skipping foreignLegacyID as a conflict.
	res, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SkippedConflicts, "only mismatched legacy machine conflicts")

	var owner, machine string
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT source_archive_id, machine FROM sessions WHERE id = ?", importedID).Scan(&owner, &machine))
	assert.Equal(t, syncer.archiveID, owner)
	assert.Equal(t, "imported-workstation", machine)
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", importedID),
		"star on legacy imported-machine session must be written")

	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT source_archive_id, machine FROM sessions WHERE id = ?", foreignLegacyID).Scan(&owner, &machine))
	assert.Empty(t, owner)
	assert.Equal(t, "other-workstation", machine)
}

// Ownership is rechecked inside pushSessionBatch before writing dependents and
// again right before publishing session rows, so a concurrent archive that
// claims a session after planning keeps ownership instead of being overwritten.
func TestPushRechecksOwnershipBeforeBatchAndSessionPublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		hookPhase string
	}{
		{name: "before batch write", hookPhase: "batch"},
		{name: "before session rows", hookPhase: "session"},
		{name: "before session rows competing claim", hookPhase: "session_claim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			localA, target := seedFixture(t)
			localB := dbtest.OpenTestDB(t)
			_, err := localB.Writer().ExecContext(ctx,
				`UPDATE archive_metadata SET value = ? WHERE key = ?`,
				"archive-concurrent-b", db.ArchiveMetadataArchiveIDKey)
			require.NoError(t, err)
			started := "2026-01-10T00:00:00.000Z"
			ended := "2026-01-10T00:40:00.000Z"
			_, err = localB.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
				Session: db.Session{
					ID: fixtureAlphaID, Project: "alpha", Machine: "host-b", Agent: "claude",
					StartedAt: &started, EndedAt: &ended, MessageCount: 4, UserMessageCount: 2,
				},
				Messages: []db.Message{
					fixtureMessage(fixtureAlphaID, 0, "user", "b first", "2026-01-10T00:00:00.000Z"),
					fixtureMessage(fixtureAlphaID, 1, "assistant", "b second", "2026-01-10T00:10:00.000Z"),
					fixtureMessage(fixtureAlphaID, 2, "user", "b third", "2026-01-10T00:20:00.000Z"),
					fixtureMessage(fixtureAlphaID, 3, "assistant", "b fourth", "2026-01-10T00:40:00.000Z"),
				},
				DataVersion:     1,
				ReplaceMessages: true,
			}})
			require.NoError(t, err)

			syncB, err := New(ctx, target, localB, "host-b", storage.PusherOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { syncB.Close() })

			syncA := newTestSync(t, localA, target, storage.PusherOptions{})
			// Ensure schema exists before racing so syncB can push inside the hook.
			require.NoError(t, syncA.EnsureSchema(ctx))
			raced := false
			var resB storage.PushResult
			triggerRace := func(batch []db.Session) error {
				if raced {
					return nil
				}
				for _, sess := range batch {
					if sess.ID == fixtureAlphaID {
						raced = true
						var err error
						resB, err = syncB.Push(ctx, false, nil)
						return err
					}
				}
				return nil
			}
			conn := chtest.Open(t, target.URL, target.Database)
			syncA.hooks = &pushHooks{}
			switch tc.hookPhase {
			case "batch":
				syncA.hooks.beforeBatchWrite = triggerRace
			case "session":
				syncA.hooks.beforeSessionRows = triggerRace
			case "session_claim":
				syncA.hooks.beforeSessionRows = func(batch []db.Session) error {
					if raced {
						return nil
					}
					for _, sess := range batch {
						if sess.ID == fixtureAlphaID {
							raced = true
							highVer := uint64(time.Now().UnixNano() + 5_000_000_000)
							_, err := conn.ExecContext(ctx,
								"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
								sessionClaimKey(fixtureAlphaID), encodeSessionClaim(syncB.archiveID, "host-b"), highVer)
							return err
						}
					}
					return nil
				}
			}

			resA, err := syncA.Push(ctx, false, nil)
			require.NoError(t, err)
			require.True(t, raced)

			switch tc.hookPhase {
			case "batch":
				var owner string
				var msgCount int
				require.NoError(t, conn.QueryRowContext(ctx,
					"SELECT source_archive_id, message_count FROM sessions WHERE id = ?", fixtureAlphaID).Scan(&owner, &msgCount))
				assert.Equal(t, 1, resA.SkippedConflicts)
				assert.Equal(t, syncB.archiveID, owner, "concurrent winner keeps session ownership")
				assert.Equal(t, 4, msgCount)
				assert.Equal(t, 1, chtest.Count(t, conn, usageSessionSnapshotTable,
					"id = ? AND source_archive_id = ?", fixtureAlphaID, syncB.archiveID))
				assert.Equal(t, 4, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
					"pre-batch recheck avoids writing dependent rows for conflicted session")
				assert.Zero(t, chtest.Count(t, conn, "tool_calls", "session_id = ?", fixtureAlphaID),
					"pre-batch recheck must prevent inserting archive A's tool_calls onto archive B's session")
				var rawMsgs int
				require.NoError(t, conn.QueryRowContext(ctx,
					"SELECT count() FROM messages WHERE session_id = ? SETTINGS final = 0", fixtureAlphaID).Scan(&rawMsgs))
				assert.Equal(t, 4, rawMsgs,
					"pre-batch recheck must prevent inserting any raw message rows from archive A")
			case "session":
				var owner string
				var msgCount int
				require.NoError(t, conn.QueryRowContext(ctx,
					"SELECT source_archive_id, message_count FROM sessions WHERE id = ?", fixtureAlphaID).Scan(&owner, &msgCount))
				// Archive A established its write claim before inserting
				// dependents, so archive B skips without writing dependents and
				// archive A finishes with its complete transcript intact.
				assert.Equal(t, 1, resB.SkippedConflicts)
				assert.Equal(t, 0, resA.SkippedConflicts)
				assert.Equal(t, syncA.archiveID, owner)
				assert.Equal(t, msgCount, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
			case "session_claim":
				// A higher-version competing claim arrived right before session
				// publication; archive A must skip publication and clean up its
				// uncommitted dependent rows.
				assert.Equal(t, 1, resA.SkippedConflicts)
				assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, usageSessionSnapshotTable, "id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
			}
		})
	}
}

// Conditional DELETE guards in deleteMirrorSessions protect a session claimed
// by another archive after write claims are acquired, under both
// join_use_nulls=0 and join_use_nulls=1.
func TestDeleteMirrorSessionsGuardsConcurrentOwnershipTransfer(t *testing.T) {
	t.Parallel()
	for _, joinUseNulls := range []string{"0", "1"} {
		t.Run("join_use_nulls="+joinUseNulls, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			localA, target := seedFixture(t)
			parsed, err := url.Parse(target.URL)
			require.NoError(t, err)
			q := parsed.Query()
			q.Set("join_use_nulls", joinUseNulls)
			parsed.RawQuery = q.Encode()
			target.URL = parsed.String()

			syncA := newTestSync(t, localA, target, storage.PusherOptions{})
			_, err = syncA.Push(ctx, false, nil)
			require.NoError(t, err)

			var actualSetting bool
			require.NoError(t, syncA.conn.QueryRowContext(ctx, "SELECT getSetting('join_use_nulls')").Scan(&actualSetting))
			require.Equal(t, joinUseNulls == "1", actualSetting)

			conn := chtest.Open(t, target.URL, target.Database)
			const otherArchive = "archive-concurrent-owner"
			hookRan := false
			syncA.hooks = &pushHooks{
				beforeDeleteMirrorSessions: func(ids []string) error {
					hookRan = true
					assert.Contains(t, ids, fixtureAlphaID, "transfer must happen after claim acquisition and before DELETE")
					// Simulate archive B claiming fixtureAlphaID right before A's DELETE executes.
					v := uint64(time.Now().UnixNano() + 2_000_000_000)
					if _, err := conn.ExecContext(ctx,
						"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, ?)",
						fixtureAlphaID, otherArchive, v); err != nil {
						return err
					}
					_, err := conn.ExecContext(ctx,
						"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'host-b', 'claude', 4, 2, ?, ?)",
						fixtureAlphaID, otherArchive, v)
					return err
				},
			}

			// Hard-delete fixtureAlphaID on A (cascades to fixtureChildID) and run incremental push.
			require.NoError(t, localA.SoftDeleteSession(ctx, fixtureAlphaID))
			deletedLocal, err := localA.DeleteSessionIfTrashed(ctx, fixtureAlphaID)
			require.NoError(t, err)
			require.EqualValues(t, 2, deletedLocal)
			res, err := syncA.Push(ctx, false, nil)
			require.NoError(t, err)
			require.True(t, hookRan)
			assert.Equal(t, 1, res.DeletedStale, "only the non-transferred child session must be counted as deleted; preserved foreign session must not be counted")
			assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureChildID))

			var owner string
			require.NoError(t, conn.QueryRowContext(ctx,
				"SELECT source_archive_id FROM sessions WHERE id = ?", fixtureAlphaID).Scan(&owner))
			assert.Equal(t, otherArchive, owner, "conditional DELETE must not remove another archive's session row")
			assert.Equal(t, 1, chtest.Count(t, conn, usageSessionSnapshotTable,
				"id = ? AND source_archive_id = ?", fixtureAlphaID, otherArchive))
			assert.Greater(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID), 0,
				"conditional DELETE must not wipe messages for a session now owned by another archive")

			// Also verify unmatched LEFT JOIN protection under both join_use_nulls
			// settings: start with a matching ownerless legacy session row (so
			// claimSessionEntries succeeds), then inject ONLY a newer foreign
			// usage_session_snapshots row inside beforeDeleteMirrorSessions right
			// before the conditional DELETEs run.
			const legacyForeignID = "legacy-unmatched-join-guard"
			vBase := uint64(100)
			_, err = conn.ExecContext(ctx,
				"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', ?, 'claude', 1, 1, '', ?)",
				legacyForeignID, fixtureMachine, vBase)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx,
				"INSERT INTO messages (session_id, ordinal, role, content, timestamp, push_version) VALUES (?, 0, 'user', 'legacy msg', now64(6), ?)",
				legacyForeignID, vBase)
			require.NoError(t, err)

			legacyHookRan := false
			syncA.hooks = &pushHooks{
				beforeDeleteMirrorSessions: func(ids []string) error {
					if !slices.Contains(ids, legacyForeignID) {
						return nil
					}
					legacyHookRan = true
					vFuture := uint64(time.Now().Add(time.Hour).UnixNano())
					_, err := conn.ExecContext(ctx,
						"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, ?)",
						legacyForeignID, otherArchive, vFuture)
					return err
				},
			}

			deleted, err := syncA.deleteMirrorSessions(ctx, []string{legacyForeignID})
			require.NoError(t, err)
			require.True(t, legacyHookRan, "claim must succeed so the conditional DELETE guard itself is exercised")
			assert.Zero(t, deleted)
			assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", legacyForeignID))
			assert.Equal(t, 1, chtest.Count(t, conn, usageSessionSnapshotTable, "id = ? AND source_archive_id = ?", legacyForeignID, otherArchive))
			assert.Equal(t, 1, chtest.Count(t, conn, "messages", "session_id = ?", legacyForeignID),
				"conditional DELETE must preserve messages when a newer foreign usage snapshot arrives on an ownerless session")
		})
	}
}

// When an older physical version from archive A sits underneath current owner
// archive B, deleting the session on archive B must remove every physical
// version without resurrecting archive A's older snapshot or leaving archive
// B's session row behind.
func TestDeleteMirrorSessionsDoesNotResurrectSupersededOwner(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localB, target := seedFixture(t)
	syncB := newTestSync(t, localB, target, storage.PusherOptions{})
	require.NoError(t, syncB.EnsureSchema(ctx))

	conn := chtest.Open(t, target.URL, target.Database)
	// Prevent background merges from collapsing the two physical parts while
	// still allowing synchronous lightweight DELETE mutations to execute.
	for _, table := range []string{"sessions", usageSessionSnapshotTable} {
		_, err := conn.ExecContext(ctx,
			"ALTER TABLE "+table+" MODIFY SETTING max_bytes_to_merge_at_max_space_in_pool = 1")
		require.NoError(t, err)
	}
	// Insert superseded version-1 rows owned by retired archive A and newer
	// version-2 rows owned by archive B in separate parts.
	_, err := conn.ExecContext(ctx,
		"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, 'retired-archive-a', 1)",
		fixtureAlphaID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'old-host', 'claude', 1, 1, 'retired-archive-a', 1)",
		fixtureAlphaID)
	require.NoError(t, err)

	// Archive B takes ownership with a higher push_version (simulating a prior
	// ownership transfer before merges collapsed the physical parts).
	vB := uint64(time.Now().UnixNano())
	_, err = conn.ExecContext(ctx,
		"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, ?)",
		fixtureAlphaID, syncB.archiveID, vB)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'test-machine', 'claude', 2, 1, ?, ?)",
		fixtureAlphaID, syncB.archiveID, vB)
	require.NoError(t, err)

	var beforeSessions, beforeSnapshots int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count() FROM sessions WHERE id = ? SETTINGS final = 0", fixtureAlphaID).Scan(&beforeSessions))
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count() FROM "+usageSessionSnapshotTable+" WHERE id = ? SETTINGS final = 0", fixtureAlphaID).Scan(&beforeSnapshots))
	require.Equal(t, 2, beforeSessions, "setup must retain both unmerged physical session versions")
	require.Equal(t, 2, beforeSnapshots, "setup must retain both unmerged physical snapshot versions")

	// Now delete fixtureAlphaID on archive B; both physical versions must be
	// removed so retired-archive-a cannot resurface.
	var res storage.PushResult
	require.NoError(t, syncB.deleteResidentSessions(ctx, []string{fixtureAlphaID}, &res))
	assert.Equal(t, 1, res.DeletedStale)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
		"deleting as current owner must remove all physical session versions")
	assert.Zero(t, chtest.Count(t, conn, usageSessionSnapshotTable, "id = ?", fixtureAlphaID),
		"deleting as current owner must remove superseded snapshot versions without resurrecting them")
	var rawSessions, rawSnapshots int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count() FROM sessions WHERE id = ? SETTINGS final = 0", fixtureAlphaID).Scan(&rawSessions))
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count() FROM "+usageSessionSnapshotTable+" WHERE id = ? SETTINGS final = 0", fixtureAlphaID).Scan(&rawSnapshots))
	assert.Zero(t, rawSessions, "no superseded physical session rows may survive deletion")
	assert.Zero(t, rawSnapshots, "no superseded physical snapshot rows may survive deletion")
}

// If archive A starts adopting a legacy empty-source_archive_id row and crashes
// after publishing its usage_session_snapshots row (before its new sessions row
// lands), archive B must recognize A's snapshot ownership instead of overwriting it.
func TestPushRespectsSnapshotOwnershipDuringInterruptedLegacyAdoption(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localB, target := seedFixture(t)
	syncB := newTestSync(t, localB, target, storage.PusherOptions{})
	require.NoError(t, syncB.EnsureSchema(ctx))

	conn := chtest.Open(t, target.URL, target.Database)
	// Legacy unowned row matching B's machine, plus archive A's in-flight
	// snapshot row from an interrupted adoption.
	_, err := conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'test-machine', 'claude', 1, 1, '', 1)",
		fixtureAlphaID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, 'archive-adopting-a', 2)",
		fixtureAlphaID)
	require.NoError(t, err)

	owned, foreign, err := syncB.classifyResidentSessions(ctx, []string{fixtureAlphaID})
	require.NoError(t, err)
	assert.False(t, owned[fixtureAlphaID])
	assert.True(t, foreign[fixtureAlphaID], "in-flight adoption snapshot must mark legacy row foreign")

	res, err := syncB.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SkippedConflicts)
	assert.Equal(t, 1, chtest.Count(t, conn, usageSessionSnapshotTable,
		"id = ? AND source_archive_id = 'archive-adopting-a'", fixtureAlphaID))

	// Conversely, if THIS archive published its own adoption snapshot before
	// crashing and the user then renamed the machine, retrying must recognize
	// this archive's snapshot ownership and finish adopting the session.
	// Synchronously delete the previously pushed fixtureBetaID rows first so
	// their higher push_version does not shadow the lower-version legacy fixture.
	_, err = conn.ExecContext(ctx, "DELETE FROM sessions WHERE id = ? SETTINGS mutations_sync = 1", fixtureBetaID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "DELETE FROM "+usageSessionSnapshotTable+" WHERE id = ? SETTINGS mutations_sync = 1", fixtureBetaID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'beta', 'old-machine-name', 'claude', 1, 1, '', 1)",
		fixtureBetaID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, 2)",
		fixtureBetaID, syncB.archiveID)
	require.NoError(t, err)

	var preOwner, preMachine string
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT source_archive_id, machine FROM sessions WHERE id = ?", fixtureBetaID).Scan(&preOwner, &preMachine))
	require.Empty(t, preOwner, "interrupted-adoption fixture must start with an empty session owner")
	require.Equal(t, "old-machine-name", preMachine)

	syncRenamed, err := New(ctx, target, localB, "renamed-machine", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncRenamed.Close() })
	resRetry, err := syncRenamed.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resRetry.SkippedConflicts, "only archive-adopting-a's fixtureAlphaID conflicts")
	var betaOwner, betaMachine string
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT source_archive_id, machine FROM sessions WHERE id = ?", fixtureBetaID).Scan(&betaOwner, &betaMachine))
	assert.Equal(t, syncB.archiveID, betaOwner, "interrupted self-adoption must complete after machine rename")
	assert.Equal(t, "renamed-machine", betaMachine)
}

func TestPushConcurrentSameSessionDoesNotCorruptWinningTranscript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}

	// Archive B has 4 messages for the same session ID; Archive A has 2 messages.
	localB := dbtest.OpenTestDB(t)
	_, err := localB.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-race-b", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	localA := dbtest.OpenTestDB(t)
	_, err = localA.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-race-a", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	const sharedID = "race-shared-sess"
	writeSess := func(database *archivedb.DB, machine string, count int) {
		t.Helper()
		msgs := make([]db.Message, count)
		for i := range count {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			msgs[i] = db.Message{
				SessionID: sharedID,
				Ordinal:   i,
				Role:      role,
				Content:   fmt.Sprintf("%s msg %d", machine, i),
				Timestamp: fmt.Sprintf("2026-09-01T10:00:0%dZ", i),
			}
		}
		_, err := database.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: db.Session{
				ID:               sharedID,
				Project:          "alpha",
				Machine:          machine,
				Agent:            "claude",
				MessageCount:     count,
				UserMessageCount: (count + 1) / 2,
			},
			Messages:        msgs,
			DataVersion:     1,
			ReplaceMessages: true,
		}})
		require.NoError(t, err)
	}
	writeSess(localB, "machine-b", 4)
	writeSess(localA, "machine-a", 2)

	syncB := newTestSync(t, localB, target, storage.PusherOptions{})
	syncA, err := New(ctx, target, localA, "machine-a", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncA.Close() })
	require.NoError(t, syncB.EnsureSchema(ctx))

	// Pause B after its final pre-publication ownership check, immediately
	// before usage snapshot and session row insertion. While B is paused, let A
	// run its push; because B already holds the write claim, A skips without
	// writing or deleting dependents, and B publishes all 4 messages intact.
	bPaused := make(chan struct{})
	bResume := make(chan struct{})
	var pauseBOnce, resumeBOnce, joinBOnce sync.Once
	resumeB := func() { resumeBOnce.Do(func() { close(bResume) }) }

	syncB.hooks = &pushHooks{
		beforeSnapshotInsert: func([]db.Session) error {
			pauseBOnce.Do(func() { close(bPaused) })
			<-bResume
			return nil
		},
	}

	type pushOut struct {
		res storage.PushResult
		err error
	}
	bDone := make(chan pushOut, 1)
	go func() {
		r, e := syncB.Push(ctx, true, nil)
		bDone <- pushOut{r, e}
	}()
	var outB pushOut
	joinB := func() pushOut {
		joinBOnce.Do(func() {
			resumeB()
			outB = <-bDone
		})
		return outB
	}
	t.Cleanup(func() { joinB() })

	select {
	case <-bPaused:
	case out := <-bDone:
		joinBOnce.Do(func() { outB = out })
		t.Fatalf("archive B finished before pausing (err=%v, res=%+v)", out.err, out.res)
	}

	resA, err := syncA.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resA.SkippedConflicts, "A must respect B's active write claim without deleting B's dependents")

	out := joinB()
	require.NoError(t, out.err)
	assert.Equal(t, 0, out.res.SkippedConflicts)

	conn := chtest.Open(t, target.URL, target.Database)
	var owner string
	var msgCount uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT source_archive_id, message_count FROM sessions WHERE id = ?", sharedID).Scan(&owner, &msgCount))
	assert.Equal(t, syncB.archiveID, owner)
	assert.Equal(t, uint64(4), msgCount)
	rows, err := conn.QueryContext(ctx,
		"SELECT ordinal, content FROM messages FINAL WHERE session_id = ? ORDER BY ordinal", sharedID)
	require.NoError(t, err)
	defer rows.Close()
	var got []string
	for rows.Next() {
		var ord int
		var content string
		require.NoError(t, rows.Scan(&ord, &content))
		got = append(got, fmt.Sprintf("%d:%s", ord, content))
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{
		"0:machine-b msg 0",
		"1:machine-b msg 1",
		"2:machine-b msg 2",
		"3:machine-b msg 3",
	}, got, "stored transcript must match all 4 messages from the winning archive in ordinal order")
}

func TestPushFullRecoveryCleansHardDeletedOrphansAfterInterruptedFirstPush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		full bool
	}{
		{name: "auto resume", full: false},
		{name: "explicit full", full: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dsn, database := chtest.FreshDatabase(t)
			target := Target{URL: dsn, Database: database}
			local := dbtest.OpenTestDB(t)

			const orphanID = "first-push-orphan-sess"
			_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
				Session: db.Session{
					ID:               orphanID,
					Project:          "alpha",
					Machine:          "test-machine",
					Agent:            "claude",
					MessageCount:     1,
					UserMessageCount: 0,
				},
				Messages: []db.Message{{
					SessionID:    orphanID,
					Ordinal:      0,
					Role:         "assistant",
					Content:      "orphan reply",
					Timestamp:    "2026-09-02T10:00:00Z",
					HasToolUse:   true,
					OutputTokens: 42,
					TokenUsage:   []byte(`{"input_tokens":10,"output_tokens":42}`),
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call-orphan-1",
						ToolName:  "bash",
						Category:  "Bash",
						CallIndex: 0,
					}},
				}},
				UsageEvents: []db.UsageEvent{{
					SessionID:    orphanID,
					Source:       "session",
					Model:        "claude-sonnet-4-5",
					OccurredAt:   "2026-09-02T10:00:00Z",
					InputTokens:  10,
					OutputTokens: 42,
					DedupKey:     "orphan-first-ev-1",
				}},
				DataVersion:     1,
				ReplaceMessages: true,
			}})
			require.NoError(t, err)
			msgs, err := local.GetAllMessages(ctx, orphanID)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			note := "pin on orphan"
			_, err = local.PinMessage(ctx, orphanID, msgs[0].ID, &note)
			require.NoError(t, err)

			syncer := newTestSync(t, local, target, storage.PusherOptions{})
			syncer.hooks = &pushHooks{
				beforeSessionRows: func([]db.Session) error {
					return errors.New("interrupted first push")
				},
			}
			res1, err := syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, res1.Errors)
			syncer.hooks = nil

			conn := chtest.Open(t, target.URL, target.Database)
			require.Equal(t, 0, chtest.Count(t, conn, "sessions", "id = ?", orphanID))
			require.Equal(t, 1, chtest.Count(t, conn, "messages", "session_id = ?", orphanID))
			require.Equal(t, 1, chtest.Count(t, conn, "tool_calls", "session_id = ?", orphanID))
			require.Equal(t, 1, chtest.Count(t, conn, "usage_events", "session_id = ?", orphanID))
			require.Equal(t, 1, chtest.Count(t, conn, "pinned_messages", "session_id = ?", orphanID))

			// Hard-delete locally, then run retry (auto-resume or --full).
			require.NoError(t, local.DeleteSession(ctx, orphanID))
			_, err = syncer.Push(ctx, tc.full, nil)
			require.NoError(t, err)

			assert.Equal(t, 0, chtest.Count(t, conn, "messages", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "tool_calls", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "usage_events", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "usage_messages", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "pinned_messages", "session_id = ?", orphanID))
		})
	}
}

func TestPushOrphanCleanupDoesNotDeleteAnotherArchivesInProgressTranscript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}

	localA := dbtest.OpenTestDB(t)
	_, err := localA.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-inprogress-a", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	localB := dbtest.OpenTestDB(t)
	_, err = localB.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-deleter-b", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)

	// Complete initial push for B so B's subsequent push runs applyDeletionDelta.
	const sharedID = "inprogress-shared-sess"
	seedB := func() {
		t.Helper()
		_, err := localB.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: db.Session{
				ID: "b-other-sess", Project: "alpha", Machine: "host-b", Agent: "claude",
				MessageCount: 1, UserMessageCount: 1,
			},
			Messages: []db.Message{{
				SessionID: "b-other-sess", Ordinal: 0, Role: "user", Content: "b baseline",
				Timestamp: "2026-09-03T10:00:00Z",
			}},
			DataVersion:     1,
			ReplaceMessages: true,
		}})
		require.NoError(t, err)
	}
	seedB()
	syncB, err := New(ctx, target, localB, "host-b", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncB.Close() })
	_, err = syncB.Push(ctx, true, nil)
	require.NoError(t, err)

	// Put sharedID in localB and hard-delete it locally (creating a tombstone in B).
	_, err = localB.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: sharedID, Project: "alpha", Machine: "host-b", Agent: "claude",
			MessageCount: 1, UserMessageCount: 1,
		},
		Messages: []db.Message{{
			SessionID: sharedID, Ordinal: 0, Role: "user", Content: "b copy",
			Timestamp: "2026-09-03T10:01:00Z",
		}},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.NoError(t, localB.DeleteSession(ctx, sharedID))

	// Archive A has 2 messages for sharedID and pauses before session publication.
	_, err = localA.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: sharedID, Project: "alpha", Machine: "host-a", Agent: "claude",
			MessageCount: 2, UserMessageCount: 1,
		},
		Messages: []db.Message{
			{SessionID: sharedID, Ordinal: 0, Role: "user", Content: "a prompt", Timestamp: "2026-09-03T10:02:00Z"},
			{SessionID: sharedID, Ordinal: 1, Role: "assistant", Content: "a reply", Timestamp: "2026-09-03T10:02:01Z"},
		},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	syncA := newTestSync(t, localA, target, storage.PusherOptions{})
	aPaused := make(chan struct{})
	aResume := make(chan struct{})
	var pauseAOnce, resumeAOnce, joinAOnce sync.Once
	resumeA := func() { resumeAOnce.Do(func() { close(aResume) }) }
	syncA.hooks = &pushHooks{
		beforeSessionRows: func([]db.Session) error {
			pauseAOnce.Do(func() { close(aPaused) })
			<-aResume
			return nil
		},
	}
	aErrCh := make(chan error, 1)
	go func() {
		_, e := syncA.Push(ctx, true, nil)
		aErrCh <- e
	}()
	var aErr error
	joinA := func() error {
		joinAOnce.Do(func() {
			resumeA()
			aErr = <-aErrCh
		})
		return aErr
	}
	t.Cleanup(func() { _ = joinA() })

	select {
	case <-aPaused:
	case e := <-aErrCh:
		joinAOnce.Do(func() { aErr = e })
		t.Fatalf("archive A finished before pausing (err=%v)", e)
	}

	// While A is mid-push, push B's hard-deletion of sharedID.
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)

	// Immediately verify both of A's messages survive while A is still paused,
	// before resuming A (which could otherwise rewrite deleted messages).
	conn := chtest.Open(t, target.URL, target.Database)
	assert.Equal(t, 2, chtest.Count(t, conn, "messages", "session_id = ?", sharedID),
		"another archive's deletion must never remove an in-progress transcript while paused")

	// Resume A; both of A's messages must survive and publish cleanly.
	require.NoError(t, joinA())

	var owner string
	var msgCount uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT source_archive_id, message_count FROM sessions WHERE id = ?", sharedID).Scan(&owner, &msgCount))
	assert.Equal(t, syncA.archiveID, owner)
	assert.Equal(t, uint64(2), msgCount)
	assert.Equal(t, 2, chtest.Count(t, conn, "messages", "session_id = ?", sharedID),
		"another archive's deletion must never remove an in-progress transcript")
}

func TestPushHardDeleteCleansOrphanedDependentsAfterInterruptedFirstPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})

	// Complete initial push so the next push is incremental.
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)

	// Add a brand-new session with messages and usage, then interrupt its
	// incremental push after dependent rows land but before sessions/snapshots.
	const orphanID = "interrupted-delete-sess"
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID:               orphanID,
			Project:          "alpha",
			Machine:          "test-machine",
			Agent:            "claude",
			MessageCount:     1,
			UserMessageCount: 0,
		},
		Messages: []db.Message{{
			SessionID:    orphanID,
			Ordinal:      0,
			Role:         "assistant",
			Content:      "orphan reply",
			Timestamp:    "2026-09-02T10:00:00Z",
			OutputTokens: 42,
			TokenUsage:   []byte(`{"input_tokens":10,"output_tokens":42}`),
		}},
		UsageEvents: []db.UsageEvent{{
			SessionID:    orphanID,
			Source:       "session",
			Model:        "claude-sonnet-4-5",
			OccurredAt:   "2026-09-02T10:00:00Z",
			InputTokens:  10,
			OutputTokens: 42,
			DedupKey:     "orphan-ev-1",
		}},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	syncer.hooks = &pushHooks{
		beforeSessionRows: func([]db.Session) error {
			return errors.New("interrupted before session publication")
		},
	}
	res1, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res1.Errors)
	syncer.hooks = nil

	conn := chtest.Open(t, target.URL, target.Database)
	require.Equal(t, 0, chtest.Count(t, conn, "sessions", "id = ?", orphanID))
	require.Equal(t, 1, chtest.Count(t, conn, "messages", "session_id = ?", orphanID))
	require.Equal(t, 1, chtest.Count(t, conn, "usage_events", "session_id = ?", orphanID))

	// Permanently hard-delete the session locally, then run the next incremental push.
	require.NoError(t, local.DeleteSession(ctx, orphanID))
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	assert.Equal(t, 0, chtest.Count(t, conn, "messages", "session_id = ?", orphanID),
		"hard delete must clean orphaned messages from an interrupted push")
	assert.Equal(t, 0, chtest.Count(t, conn, "usage_events", "session_id = ?", orphanID),
		"hard delete must clean orphaned usage_events from an interrupted push")
	assert.Equal(t, 0, chtest.Count(t, conn, "usage_messages", "session_id = ?", orphanID),
		"hard delete must clean orphaned usage_messages from an interrupted push")
}

func TestPushInterruptedOwnershipTransferStillPublishesStarOnRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	syncA := newTestSync(t, localA, target, storage.PusherOptions{})
	_, err := syncA.Push(ctx, true, nil)
	require.NoError(t, err)

	// Archive B also holds fixtureBetaID and stars it while A still owns it remotely.
	localB := seedFixtureArchive(t)
	_, err = localB.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-transfer-b", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	ok, err := localB.StarSession(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.True(t, ok)
	syncB, err := New(ctx, target, localB, "machine-b", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncB.Close() })

	_, err = syncB.Push(ctx, true, nil)
	require.NoError(t, err)
	conn := chtest.Open(t, target.URL, target.Database)
	require.Equal(t, 0, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID),
		"B must not write a star while A owns the session")

	// Archive A deletes fixtureBetaID so B can take ownership.
	require.NoError(t, localA.DeleteSession(ctx, fixtureBetaID))
	_, err = syncA.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 0, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))

	// Touch fixtureBetaID locally in B so an incremental push publishes it,
	// then interrupt right before curation refresh.
	require.NoError(t, localB.RenameSession(ctx, fixtureBetaID, new("Adopted Name")))
	syncB.hooks = &pushHooks{
		beforeCuration: func() error {
			return errors.New("canceled before curation")
		},
	}
	_, err = syncB.Push(ctx, false, nil)
	require.Error(t, err)
	syncB.hooks = nil

	require.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ? AND source_archive_id = ?", fixtureBetaID, syncB.archiveID))
	require.Equal(t, 0, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID))

	// Retry incremental push with SkipIfUnchanged: the ownership transfer from
	// foreign -> owned must invalidate the curation fingerprint and publish the star.
	_, err = syncB.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID),
		"retry after interrupted ownership transfer must publish the local star")
}

func TestPushProjectFilteredRecoveryCleansHardDeletedOrphansAfterInterruptedFirstPush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		full bool
	}{
		{name: "auto resume", full: false},
		{name: "explicit full", full: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dsn, database := chtest.FreshDatabase(t)
			target := Target{URL: dsn, Database: database}
			local := dbtest.OpenTestDB(t)

			const orphanID = "filtered-first-push-orphan"
			_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
				Session: db.Session{
					ID:               orphanID,
					Project:          "alpha",
					Machine:          "test-machine",
					Agent:            "claude",
					MessageCount:     1,
					UserMessageCount: 0,
				},
				Messages: []db.Message{{
					SessionID:    orphanID,
					Ordinal:      0,
					Role:         "assistant",
					Content:      "filtered orphan reply",
					Timestamp:    "2026-09-04T10:00:00Z",
					HasToolUse:   true,
					OutputTokens: 30,
					TokenUsage:   []byte(`{"input_tokens":5,"output_tokens":30}`),
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call-filtered-1",
						ToolName:  "bash",
						Category:  "Bash",
						CallIndex: 0,
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID:     "call-filtered-1",
							Source:        "tool_result",
							Status:        "ok",
							Content:       "ok",
							ContentLength: 2,
							Timestamp:     "2026-09-04T10:00:01Z",
							EventIndex:    0,
						}},
					}},
				}},
				UsageEvents: []db.UsageEvent{{
					SessionID:    orphanID,
					Source:       "session",
					Model:        "claude-sonnet-4-5",
					OccurredAt:   "2026-09-04T10:00:00Z",
					InputTokens:  5,
					OutputTokens: 30,
					DedupKey:     "filtered-orphan-ev-1",
				}},
				DataVersion:     1,
				ReplaceMessages: true,
			}})
			require.NoError(t, err)
			msgs, err := local.GetAllMessages(ctx, orphanID)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			note := "pin on filtered orphan"
			_, err = local.PinMessage(ctx, orphanID, msgs[0].ID, &note)
			require.NoError(t, err)

			opts := storage.PusherOptions{Projects: []string{"alpha"}}
			syncer := newTestSync(t, local, target, opts)
			syncer.hooks = &pushHooks{
				beforeSessionRows: func([]db.Session) error {
					return errors.New("interrupted filtered first push")
				},
			}
			res1, err := syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, res1.Errors)
			syncer.hooks = nil

			conn := chtest.Open(t, target.URL, target.Database)
			require.Equal(t, 0, chtest.Count(t, conn, "sessions", "id = ?", orphanID))
			require.Equal(t, 1, chtest.Count(t, conn, "messages", "session_id = ?", orphanID))
			require.Equal(t, 1, chtest.Count(t, conn, "tool_result_events", "session_id = ?", orphanID))
			require.Equal(t, 1, chtest.Count(t, conn, "usage_events", "session_id = ?", orphanID))
			require.Equal(t, 1, chtest.Count(t, conn, "pinned_messages", "session_id = ?", orphanID))

			// Hard-delete the only alpha session locally.
			require.NoError(t, local.DeleteSession(ctx, orphanID))

			// A different mistyped project filter must still be rejected.
			typoSync := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alphx"}})
			_, err = typoSync.Push(ctx, tc.full, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "project filter matches no local sessions")

			// Retrying the same --projects alpha filter must succeed and clean
			// up every orphaned dependent row and write claim.
			_, err = syncer.Push(ctx, tc.full, nil)
			require.NoError(t, err)

			assert.Equal(t, 0, chtest.Count(t, conn, "messages", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "tool_calls", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "tool_result_events", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "usage_events", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "usage_messages", "session_id = ?", orphanID))
			assert.Equal(t, 0, chtest.Count(t, conn, "pinned_messages", "session_id = ?", orphanID))
			claims, err := syncer.readSessionClaims(ctx, []string{orphanID})
			require.NoError(t, err)
			assert.Empty(t, claims, "write claim must be retired after orphan cleanup")
		})
	}
}

func TestPushUnstarAndUnpinLegacyUnownedSessionClearsClickHouse(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	started := "2026-01-12T00:00:00.000Z"
	const importedID = "sess-legacy-curation-imported"
	const foreignID = "sess-legacy-curation-foreign"
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: importedID, Project: "alpha", Machine: "imported-host", Agent: "claude",
			StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
		},
		Messages:        []db.Message{fixtureMessage(importedID, 0, "user", "imported msg", started)},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)

	// Star and pin both fixtureAlphaID (matches s.machine) and importedID
	// (matches imported MirroredSessionMachine).
	for _, id := range []string{fixtureAlphaID, importedID} {
		ok, err := local.StarSession(ctx, id)
		require.NoError(t, err)
		require.True(t, ok)
		msgs, err := local.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.NotEmpty(t, msgs)
		note := "legacy pin on " + id
		_, err = local.PinMessage(ctx, id, msgs[0].ID, &note)
		require.NoError(t, err)
	}
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	// Convert fixtureAlphaID and importedID in ClickHouse into legacy unowned
	// rows (empty source_archive_id, no usage snapshot), and insert a foreign
	// legacy session with its own star and pin that must stay untouched.
	conn := chtest.Open(t, target.URL, target.Database)
	for _, id := range []string{fixtureAlphaID, importedID} {
		_, err = conn.ExecContext(ctx,
			"DELETE FROM "+usageSessionSnapshotTable+" WHERE id = ? SETTINGS lightweight_deletes_sync = 2", id)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			"DELETE FROM sessions WHERE id = ? SETTINGS lightweight_deletes_sync = 2", id)
		require.NoError(t, err)
	}
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', ?, 'claude', 1, 1, '', 1)",
		fixtureAlphaID, fixtureMachine)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'imported-host', 'claude', 1, 1, '', 1)",
		importedID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'other-host', 'claude', 1, 1, '', 1)",
		foreignID)
	require.NoError(t, err)
	now := time.Now().UTC()
	_, err = conn.ExecContext(ctx,
		"INSERT INTO starred_sessions (session_id, created_at, push_version) VALUES (?, ?, 1)", foreignID, now)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO pinned_messages (id, session_id, message_id, ordinal, note, created_at, push_version) VALUES (999, ?, 999, 0, 'foreign', ?, 1)", foreignID, now)
	require.NoError(t, err)

	// Unstar and unpin both owned legacy sessions locally, then push.
	for _, id := range []string{fixtureAlphaID, importedID} {
		require.NoError(t, local.UnstarSession(ctx, id))
		msgs, err := local.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.NoError(t, local.UnpinMessage(ctx, id, msgs[0].ID))
	}
	_, err = syncer.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)

	for _, id := range []string{fixtureAlphaID, importedID} {
		assert.Equal(t, 0, chtest.Count(t, conn, "starred_sessions", "session_id = ?", id),
			"unstarring legacy unowned session %s must clear starred_sessions", id)
		assert.Equal(t, 0, chtest.Count(t, conn, "pinned_messages", "session_id = ?", id),
			"unpinning legacy unowned session %s must clear pinned_messages", id)
	}
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", foreignID),
		"foreign legacy session star must stay intact")
	assert.Equal(t, 1, chtest.Count(t, conn, "pinned_messages", "session_id = ?", foreignID),
		"foreign legacy session pin must stay intact")
}

func TestPushClaimReleaseDoesNotResurrectLosersUnmergedClaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localB, target := seedFixture(t)
	syncB := newTestSync(t, localB, target, storage.PusherOptions{})
	require.NoError(t, syncB.EnsureSchema(ctx))

	conn := chtest.Open(t, target.URL, target.Database)
	// Prevent background merges from collapsing sync_metadata parts so a
	// lower-version losing claim remains physically underneath B's claim.
	_, err := conn.ExecContext(ctx,
		"ALTER TABLE sync_metadata MODIFY SETTING max_bytes_to_merge_at_max_space_in_pool = 1")
	require.NoError(t, err)

	// Simulate an unmerged lower-version losing claim from archive A racing
	// right before archive B claims fixtureAlphaID.
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, 1)",
		sessionClaimKey(fixtureAlphaID), encodeSessionClaim("archive-loser-a", "host-a"))
	require.NoError(t, err)

	// Archive B wins the claim at a higher version, publishes, and releases it.
	// Using a higher-version claim directly simulates the concurrent race where
	// both A (v=1) and B (v=V2) inserted into sync_metadata before FINAL saw each other.
	vB := newPushVersion()
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
		sessionClaimKey(fixtureAlphaID), encodeSessionClaim(syncB.archiveID, fixtureMachine), vB)
	require.NoError(t, err)

	res, err := syncB.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Zero(t, res.SkippedConflicts)

	// Releasing B's claim must not resurrect archive-loser-a's v=1 claim.
	claims, err := syncB.readSessionClaims(ctx, []string{fixtureAlphaID})
	require.NoError(t, err)
	assert.Empty(t, claims, "tombstone release must keep loser's older claim superseded")

	// Archive B must still be able to shorten/rewrite messages (deleteVanishedRows)
	// and later hard-delete the session (deleteMirrorSessions).
	started := "2026-01-10T00:00:00.000Z"
	_, err = localB.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: fixtureAlphaID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
			StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
		},
		Messages:        []db.Message{fixtureMessage(fixtureAlphaID, 0, "user", "shortened", started)},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
		"deleteVanishedRows must remove old messages without being blocked by loser's claim")

	require.NoError(t, localB.DeleteSession(ctx, fixtureAlphaID))
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
		"deleteMirrorSessions must remove winner's session without being blocked by loser's claim")
	assert.Equal(t, 0, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
}

func TestWatchPushStaysIdleAfterForeignArchiveDeletesLocallyStarredSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	syncA := newTestSync(t, localA, target, storage.PusherOptions{})
	_, err := syncA.Push(ctx, true, nil)
	require.NoError(t, err)

	localB := seedFixtureArchive(t)
	_, err = localB.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-idle-watch-b", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	ok, err := localB.StarSession(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.True(t, ok)
	syncB, err := New(ctx, target, localB, "machine-b", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncB.Close() })
	_, err = syncB.Push(ctx, true, nil)
	require.NoError(t, err)

	// Archive A deletes fixtureBetaID from the mirror; fixtureBetaID is now
	// unlanded for B and older than B's stored cutoff.
	require.NoError(t, localA.DeleteSession(ctx, fixtureBetaID))
	_, err = syncA.Push(ctx, false, nil)
	require.NoError(t, err)

	// A periodic push on B refreshes curation metadata once.
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)

	conn := chtest.Open(t, target.URL, target.Database)
	var beforeVer uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT push_version FROM sync_metadata FINAL WHERE key = ?",
		syncB.archiveKey(curationFingerprintKeyBase)).Scan(&beforeVer))

	// Both consecutive unchanged periodic pushes and watch pushes
	// (SkipIfUnchanged) must leave curation metadata untouched, and the watch
	// push must issue zero writes and zero session reads beyond MAX(data_version).
	_, err = syncB.Push(ctx, false, nil)
	require.NoError(t, err)
	watchStart := mirrorClock(t, conn)
	_, err = syncB.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	assert.Zero(t, mirrorQueriesSince(t, conn, watchStart, "query_kind != 'Select'"),
		"idle watch push must perform no writes for absent starred session")
	assert.Zero(t, mirrorQueriesSince(t, conn, watchStart,
		"has(tables, currentDatabase() || '.sessions') AND query NOT ILIKE '%MAX(data_version)%'"),
		"idle watch push must not read session rows beyond data version check")
	var afterVer uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT push_version FROM sync_metadata FINAL WHERE key = ?",
		syncB.archiveKey(curationFingerprintKeyBase)).Scan(&afterVer))
	assert.Equal(t, beforeVer, afterVer,
		"periodic and watch pushes must stay idle when another archive deleted a locally starred session")
}

func TestPushCompetingClaimAndStaleSessionPrecedence(t *testing.T) {
	t.Parallel()

	t.Run("higher-version foreign claim blocks deleteVanishedRows and leaves no missing messages", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		localA, target := seedFixture(t)
		syncA := newTestSync(t, localA, target, storage.PusherOptions{})
		_, err := syncA.Push(ctx, true, nil)
		require.NoError(t, err)

		conn := chtest.Open(t, target.URL, target.Database)
		require.Equal(t, 2, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))

		// Shorten fixtureAlphaID locally on archive A so a push would delete ordinal 1.
		started := "2026-01-10T00:00:00.000Z"
		_, err = localA.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: db.Session{
				ID: fixtureAlphaID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
				StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
			},
			Messages:        []db.Message{fixtureMessage(fixtureAlphaID, 0, "user", "shortened-by-a", started)},
			DataVersion:     1,
			ReplaceMessages: true,
		}})
		require.NoError(t, err)

		// Inject a competing foreign claim at push_version > A's published session
		// (matching the raced-claim state where beforeSessionRows rejects A).
		vClaim := newPushVersion()
		_, err = conn.ExecContext(ctx,
			"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
			sessionClaimKey(fixtureAlphaID), encodeSessionClaim("archive-competing-b", "host-b"), vClaim)
		require.NoError(t, err)

		// Even if deleteVanishedRows runs directly at a newer version, its SQL
		// guard must see the higher-version foreign claim and leave every row intact.
		vNext := newPushVersion()
		require.NoError(t, syncA.deleteVanishedRows(ctx, []string{fixtureAlphaID}, []string{"messages"}, nil, vNext))
		assert.Equal(t, 2, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"deleteVanishedRows must not drop older messages when a foreign claim supersedes sessions FINAL")

		// A full or incremental push from A must also mark conflict without
		// dropping any existing messages.
		res, err := syncA.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, res.SkippedConflicts)
		assert.Equal(t, 2, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"conflicted push must leave all prior messages intact")
	})

	t.Run("higher-version own claim supersedes stale foreign session and cleans vanished rows", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		localA, target := seedFixture(t)
		started := "2026-01-10T00:00:00.000Z"
		// Give archive A a 3-message transcript for fixtureAlphaID and publish it at V1.
		_, err := localA.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: db.Session{
				ID: fixtureAlphaID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
				StartedAt: &started, MessageCount: 3, UserMessageCount: 2,
			},
			Messages: []db.Message{
				fixtureMessage(fixtureAlphaID, 0, "user", "a-0", started),
				fixtureMessage(fixtureAlphaID, 1, "assistant", "a-1", started),
				fixtureMessage(fixtureAlphaID, 2, "user", "a-extra-vanished", started),
			},
			DataVersion:     1,
			ReplaceMessages: true,
		}})
		require.NoError(t, err)
		syncA := newTestSync(t, localA, target, storage.PusherOptions{})
		_, err = syncA.Push(ctx, true, nil)
		require.NoError(t, err)

		// Archive B holds a strictly higher-version claim (V2 > V1) and a shorter
		// 2-message transcript for fixtureAlphaID.
		localB := seedFixtureArchive(t)
		_, err = localB.Writer().ExecContext(ctx,
			`UPDATE archive_metadata SET value = ? WHERE key = ?`,
			"archive-winner-b", db.ArchiveMetadataArchiveIDKey)
		require.NoError(t, err)
		_, err = localB.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: db.Session{
				ID: fixtureAlphaID, Project: "alpha", Machine: "machine-b", Agent: "claude",
				StartedAt: &started, MessageCount: 2, UserMessageCount: 1,
			},
			Messages: []db.Message{
				fixtureMessage(fixtureAlphaID, 0, "user", "b-0", started),
				fixtureMessage(fixtureAlphaID, 1, "assistant", "b-1", started),
			},
			DataVersion:     1,
			ReplaceMessages: true,
		}})
		require.NoError(t, err)
		syncB, err := New(ctx, target, localB, "machine-b", storage.PusherOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { syncB.Close() })

		conn := chtest.Open(t, target.URL, target.Database)
		vClaim := newPushVersion()
		_, err = conn.ExecContext(ctx,
			"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
			sessionClaimKey(fixtureAlphaID), encodeSessionClaim(syncB.archiveID, "machine-b"), vClaim)
		require.NoError(t, err)

		res, err := syncB.Push(ctx, true, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, res.SkippedConflicts, "fixtureBetaID and fixtureChildID should conflict; claimed fixtureAlphaID must publish")

		var owner string
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT source_archive_id FROM sessions FINAL WHERE id = ?", fixtureAlphaID).Scan(&owner))
		assert.Equal(t, syncB.archiveID, owner)

		rows, err := conn.QueryContext(ctx,
			"SELECT ordinal, content FROM messages FINAL WHERE session_id = ? ORDER BY ordinal", fixtureAlphaID)
		require.NoError(t, err)
		defer rows.Close()
		var got []string
		for rows.Next() {
			var ord int
			var content string
			require.NoError(t, rows.Scan(&ord, &content))
			got = append(got, fmt.Sprintf("%d:%s", ord, content))
		}
		require.NoError(t, rows.Err())
		assert.Equal(t, []string{"0:b-0", "1:b-1"}, got,
			"winner's deleteVanishedRows must remove stale loser ordinal 2 and leave only winner's messages")
	})
}

func TestCurationCleanupPreservesForeignClaimAndSnapshotOwner(t *testing.T) {
	t.Parallel()
	for _, evidence := range []string{"claim", "usage_snapshot"} {
		t.Run(evidence, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			localA, target := seedFixture(t)
			syncA := newTestSync(t, localA, target, storage.PusherOptions{})
			_, err := syncA.Push(ctx, false, nil)
			require.NoError(t, err)

			conn := chtest.Open(t, target.URL, target.Database)
			const foreignArchive = "archive-transfer-b"
			vTransfer := newPushVersion()
			if evidence == "claim" {
				_, err = conn.ExecContext(ctx,
					"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
					sessionClaimKey(fixtureAlphaID), encodeSessionClaim(foreignArchive, "host-b"), vTransfer)
				require.NoError(t, err)
			} else {
				_, err = conn.ExecContext(ctx,
					"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, ?)",
					fixtureAlphaID, foreignArchive, vTransfer)
				require.NoError(t, err)
			}
			// Foreign archive B writes its star and pin before its sessions row lands.
			_, err = conn.ExecContext(ctx,
				"INSERT INTO starred_sessions (session_id, created_at, push_version) VALUES (?, now64(3), ?)",
				fixtureAlphaID, vTransfer)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx,
				"INSERT INTO pinned_messages (id, session_id, message_id, ordinal, note, created_at, push_version) VALUES (999, ?, 1, 0, 'b-note', now64(3), ?)",
				fixtureAlphaID, vTransfer)
			require.NoError(t, err)

			// Archive A refreshes its own curation by starring beta.
			_, err = localA.StarSession(ctx, fixtureBetaID)
			require.NoError(t, err)
			_, err = syncA.Push(ctx, false, nil)
			require.NoError(t, err)

			var starVer, pinVer uint64
			require.NoError(t, conn.QueryRowContext(ctx,
				"SELECT push_version FROM starred_sessions FINAL WHERE session_id = ?", fixtureAlphaID).Scan(&starVer))
			assert.Equal(t, vTransfer, starVer, "archive A curation refresh must preserve archive B's star")
			require.NoError(t, conn.QueryRowContext(ctx,
				"SELECT push_version FROM pinned_messages FINAL WHERE session_id = ? AND id = 999", fixtureAlphaID).Scan(&pinVer))
			assert.Equal(t, vTransfer, pinVer, "archive A curation refresh must preserve archive B's pin")
		})
	}
}

func TestDeleteMirrorSessionsInterruptedTransferLeavesNoOrphanedSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	syncA := newTestSync(t, localA, target, storage.PusherOptions{})
	_, err := syncA.Push(ctx, false, nil)
	require.NoError(t, err)

	localB := seedFixtureArchive(t)
	_, err = localB.Writer().ExecContext(ctx,
		`UPDATE archive_metadata SET value = ? WHERE key = ?`,
		"archive-interrupted-transfer-b", db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	syncB, err := New(ctx, target, localB, "host-b", storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { syncB.Close() })

	// Archive B wrote a higher-version usage snapshot during an interrupted
	// transfer (with no active write claim), while archive A's older sessions
	// row still exists.
	conn := chtest.Open(t, target.URL, target.Database)
	vSnap := newPushVersion()
	_, err = conn.ExecContext(ctx,
		"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, ?)",
		fixtureAlphaID, syncB.archiveID, vSnap)
	require.NoError(t, err)

	// Hard-delete fixtureAlphaID on archive B and push.
	require.NoError(t, localB.DeleteSession(ctx, fixtureAlphaID))
	res, err := syncB.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.DeletedStale)

	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
		"deleteMirrorSessions must remove superseded foreign sessions row instead of leaving a session with zero messages")
	assert.Zero(t, chtest.Count(t, conn, usageSessionSnapshotTable, "id = ?", fixtureAlphaID))
	assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
}

func TestGuardedOperationsRespectDefaultMaxQuerySizeWith500CodexIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	require.NoError(t, s.EnsureSchema(ctx))

	const n = 500
	candidates := make([]db.Session, n)
	ids := make([]string, n)
	keptThrough := make(map[string]int, n)
	for i := range n {
		id := fmt.Sprintf("codex:rollout-2026-01-10T10-00-00-0195a1b2-c3d4-7e8f-9a0b-%012d", i)
		ids[i] = id
		candidates[i] = db.Session{ID: id, Machine: fixtureMachine}
		keptThrough[id] = 1
	}

	v1 := newPushVersion()
	claimed, err := s.claimSessions(ctx, candidates, nil, v1)
	require.NoError(t, err, "claiming 500 Codex session IDs must stay within ClickHouse's 256 KiB default max_query_size")
	require.Len(t, claimed, n)

	// Seed one stale message row per session so deleteVanishedRows runs the
	// guarded DELETE (not just the SELECT preflight) across all 500 IDs.
	conn := chtest.Open(t, target.URL, target.Database)
	rows := make([][]any, n)
	for i, id := range ids {
		rows[i] = messageRow(fixtureMessage(id, 5, "assistant", "stale", "2026-01-10T10:00:00.000Z"), v1)
	}
	require.NoError(t, insertRows(ctx, conn, "messages", rows))

	v2 := newPushVersion()
	require.NoError(t, s.deleteVanishedRows(ctx, ids, []string{"messages"}, keptThrough, v2),
		"deleteVanishedRows for 500 Codex session IDs must stay within ClickHouse's 256 KiB default max_query_size")
	assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", ids[0]))
	assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", ids[n-1]))

	deleted, err := s.deleteMirrorSessions(ctx, ids)
	require.NoError(t, err, "deleteMirrorSessions for 500 Codex session IDs must stay within ClickHouse's 256 KiB default max_query_size")
	assert.Equal(t, n, deleted)
}

func TestHardDeleteLegacyImportedSessionRemovesUnownedMirrorRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	started := "2026-01-12T00:00:00.000Z"
	const (
		importedIncID  = "sess-legacy-imported-inc"
		importedFullID = "sess-legacy-imported-full"
		foreignID      = "sess-legacy-other-foreign"
	)
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{
		{
			Session: db.Session{
				ID: importedIncID, Project: "alpha", Machine: "imported-workstation", Agent: "claude",
				StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
			},
			Messages:        []db.Message{fixtureMessage(importedIncID, 0, "user", "hi", started)},
			DataVersion:     1,
			ReplaceMessages: true,
		},
		{
			Session: db.Session{
				ID: importedFullID, Project: "alpha", Machine: "imported-workstation", Agent: "claude",
				StartedAt: &started, MessageCount: 1, UserMessageCount: 1,
			},
			Messages:        []db.Message{fixtureMessage(importedFullID, 0, "user", "hi2", started)},
			DataVersion:     1,
			ReplaceMessages: true,
		},
	})
	require.NoError(t, err)

	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)

	// Rewrite the two imported sessions as legacy unowned mirror rows (empty
	// source_archive_id) and insert a genuinely foreign unowned session.
	conn := chtest.Open(t, target.URL, target.Database)
	for _, id := range []string{importedIncID, importedFullID} {
		_, err = conn.ExecContext(ctx, "DELETE FROM sessions WHERE id = ? SETTINGS lightweight_deletes_sync = 2", id)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "DELETE FROM "+usageSessionSnapshotTable+" WHERE id = ? SETTINGS lightweight_deletes_sync = 2", id)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'imported-workstation', 'claude', 1, 1, '', ?)",
			id, newPushVersion())
		require.NoError(t, err)
	}
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'other-foreign-host', 'claude', 1, 1, '', ?)",
		foreignID, newPushVersion())
	require.NoError(t, err)

	// Hard-delete importedIncID and run incremental push: durable tombstone
	// machine lets classifyResidentSessions recognize ownership and delete it.
	require.NoError(t, local.DeleteSession(ctx, importedIncID))
	resInc, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resInc.DeletedStale)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", importedIncID))
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", foreignID),
		"genuinely foreign legacy row must stay protected")

	// Hard-delete importedFullID and reset the pusher's unowned-prune flag +
	// run full push (simulating a fresh pusher / cursor reset).
	require.NoError(t, local.DeleteSession(ctx, importedFullID))
	sFull := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = sFull.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", importedFullID),
		"full push must also remove hard-deleted imported legacy sessions")
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", foreignID),
		"genuinely foreign legacy row must stay protected on full push")
}

func TestClaimSessionsSuppressedByNewerRetirementTombstoneIsRetryableError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	require.NoError(t, s.EnsureSchema(ctx))

	conn := chtest.Open(t, target.URL, target.Database)
	futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
	// Seed an empty retirement tombstone ahead of the current clock with no
	// active foreign owner on fixtureAlphaID.
	_, err := conn.ExecContext(ctx,
		"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, '', ?)",
		sessionClaimKey(fixtureAlphaID), futureVer)
	require.NoError(t, err)

	// End-to-end Push must count an error (not SkippedConflicts), hold back
	// progress, and persist the observed future version floor so the next push
	// recovers after a restart.
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, res.SkippedConflicts)
	assert.Equal(t, 1, res.Errors)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
	metaAfterFail, err := readMetadata(ctx, conn, s.archiveKey(lastPushCutoffKeyBase))
	require.NoError(t, err)
	assert.Empty(t, metaAfterFail[s.archiveKey(lastPushCutoffKeyBase)],
		"failed first push must not advance saved push progress")

	// Direct claimSessions with an older version must also return a retryable
	// error rather than treating the suppressed claim as a foreign conflict.
	_, err = s.claimSessions(ctx, []db.Session{{ID: fixtureAlphaID, Machine: fixtureMachine}}, nil, futureVer-10)
	require.Error(t, err)

	// When a genuine foreign owner DOES own the session alongside a higher
	// retirement tombstone, claimSessions must classify it as a foreign
	// conflict (no error, not claimed).
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'host-b', 'claude', 1, 1, 'archive-other', ?)",
		fixtureBetaID, futureVer)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, '', ?)",
		sessionClaimKey(fixtureBetaID), futureVer)
	require.NoError(t, err)

	claimed, err := s.claimSessions(ctx, []db.Session{{ID: fixtureBetaID, Machine: fixtureMachine}}, nil, futureVer-10)
	require.NoError(t, err)
	assert.False(t, claimed[fixtureBetaID])

	// After simulating a restart (clearing in-memory version floor), a fresh
	// pusher loads the persisted floor above futureVer and publishes alpha.
	archiveVersionFloors.Delete(s.versionFloorMapKey())
	resRecover, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, resRecover.Errors)
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ? AND source_archive_id = ?", fixtureAlphaID, s.archiveID))
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ? AND source_archive_id = 'archive-other'", fixtureBetaID))
}

func TestPruneUnownedSessionsProtectsForeignMachineDeletionJournalAndRunsOnReusedPusher(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	require.NoError(t, s.EnsureSchema(ctx))
	conn := chtest.Open(t, target.URL, target.Database)

	const (
		conflictLegacyID = "legacy-conflicting-machine-del"
		importedLegacyID = "legacy-imported-reused-pusher"
		localLegacyID    = "legacy-local-missing"
	)
	// Seed an imported session from other-host and hard-delete it locally so
	// deleted_sessions records machine='other-host'. Meanwhile, the mirror
	// holds a legacy unowned row under s.machine (fixtureMachine). A fresh
	// pusher must respect the conflicting deletion-journal machine and leave
	// the mirror row intact.
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: conflictLegacyID, Project: "alpha", Machine: "other-host", Agent: "claude",
			MessageCount: 1, UserMessageCount: 1,
		},
		Messages: []db.Message{{
			SessionID: conflictLegacyID, Ordinal: 0, Role: "user", Content: "imported", Timestamp: "2026-09-01T10:00:00Z",
		}},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.NoError(t, local.SoftDeleteSession(ctx, conflictLegacyID))
	_, err = local.DeleteSessionIfTrashed(ctx, conflictLegacyID)
	require.NoError(t, err)

	v := uint64(100)
	for _, seed := range []struct {
		id      string
		machine string
	}{
		{id: conflictLegacyID, machine: fixtureMachine},
		{id: localLegacyID, machine: fixtureMachine},
	} {
		_, err := conn.ExecContext(ctx,
			"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', ?, 'claude', 1, 1, '', ?)",
			seed.id, seed.machine, v)
		require.NoError(t, err)
	}

	// First push on a fresh pusher: deletes localLegacyID (no contradictory
	// evidence) and preserves conflictLegacyID (deletion journal names other-host).
	res1, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res1.DeletedStale)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", localLegacyID),
		"legacy row without contradictory evidence must be pruned")
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", conflictLegacyID),
		"legacy row whose deletion journal recorded another machine must be preserved")

	// Seed an imported session's legacy mirror row, hard-delete it locally,
	// and run a FULL push on the REUSED pusher s (where s.unownedPruned is
	// already true).
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: importedLegacyID, Project: "alpha", Machine: "imported-host", Agent: "claude",
			MessageCount: 1, UserMessageCount: 1,
		},
		Messages: []db.Message{{
			SessionID: importedLegacyID, Ordinal: 0, Role: "user", Content: "from imported host", Timestamp: "2026-09-01T10:05:00Z",
		}},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'imported-host', 'claude', 1, 1, '', ?)",
		importedLegacyID, v)
	require.NoError(t, err)
	require.NoError(t, local.SoftDeleteSession(ctx, importedLegacyID))
	_, err = local.DeleteSessionIfTrashed(ctx, importedLegacyID)
	require.NoError(t, err)

	res2, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res2.DeletedStale)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", importedLegacyID),
		"reused pusher full push must prune newly hard-deleted imported legacy row")
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", conflictLegacyID),
		"conflicting foreign legacy row must still remain protected")
}

func TestClaimSessionEntriesRejectsStaleAndFutureOwnClaims(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	require.NoError(t, s.EnsureSchema(ctx))
	conn := chtest.Open(t, target.URL, target.Database)

	// Case 1: older own claim (v=100) superseded by newer foreign session (v=200).
	// Claiming at v=300 must be rejected as a foreign conflict, not accepted.
	const staleClaimID = "stale-own-claim-foreign-session"
	_, err := conn.ExecContext(ctx,
		"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
		sessionClaimKey(staleClaimID), encodeSessionClaim(s.archiveID, fixtureMachine), uint64(100))
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', 'host-b', 'claude', 1, 1, 'archive-other', ?)",
		staleClaimID, uint64(200))
	require.NoError(t, err)

	claimed, err := s.claimSessionEntries(ctx, []sessionClaimEntry{{id: staleClaimID, machine: fixtureMachine}}, 300)
	require.NoError(t, err)
	assert.False(t, claimed[staleClaimID], "older own claim superseded by newer foreign session must not be accepted")

	// Case 2: future-dated own claim must not be treated as an acquired claim
	// during deleteMirrorSessions, and must not report DeletedStale while
	// surviving deletion.
	const futureClaimID = "future-own-claim-delete"
	futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', ?, 'claude', 1, 1, ?, ?)",
		futureClaimID, fixtureMachine, s.archiveID, uint64(100))
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
		sessionClaimKey(futureClaimID), encodeSessionClaim(s.archiveID, fixtureMachine), futureVer)
	require.NoError(t, err)

	deleted, err := s.deleteMirrorSessions(ctx, []string{futureClaimID})
	require.Error(t, err, "future-dated own claim must fail deleteMirrorSessions with a retryable error")
	assert.Zero(t, deleted)
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", futureClaimID))
}

func TestRetractSessionPublicationRemovesTerminalEventSnapshots(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	localA, target := seedFixture(t)
	syncA := newTestSync(t, localA, target, storage.PusherOptions{})
	require.NoError(t, syncA.EnsureSchema(ctx))
	conn := chtest.Open(t, target.URL, target.Database)

	const otherArchive = "archive-post-publish-winner"
	raced := false
	syncA.hooks = &pushHooks{
		beforeSnapshotInsert: func(batch []db.Session) error {
			for _, sess := range batch {
				if sess.ID == fixtureAlphaID && !raced {
					raced = true
					highVer := uint64(time.Now().UnixNano() + 5_000_000_000)
					_, err := conn.ExecContext(ctx,
						"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
						sessionClaimKey(fixtureAlphaID), encodeSessionClaim(otherArchive, "host-b"), highVer)
					return err
				}
			}
			return nil
		},
	}

	res, err := syncA.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, raced)
	assert.Equal(t, 1, res.SkippedConflicts)
	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
	assert.Zero(t, chtest.Count(t, conn, usageSessionSnapshotTable, "id = ?", fixtureAlphaID))
	assert.Zero(t, chtest.Count(t, conn, "terminal_event_snapshots", "session_id = ?", fixtureAlphaID),
		"conflict retraction must remove terminal_event_snapshots rows written by the retracted session insert")
}

func TestPushLargeBatchLongMachineNameAndVanishedRowsQuerySize(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	longMachine := strings.Repeat("machine-label-segment-", 60) // >1.3 KiB
	s := newTestSync(t, local, target, storage.PusherOptions{})
	s.machine = longMachine
	require.NoError(t, s.EnsureSchema(ctx))

	const batchCount = idBatchSize
	entries := make([]sessionClaimEntry, batchCount)
	ids := make([]string, batchCount)
	keptThrough := make(map[string]int, batchCount)
	for i := range batchCount {
		id := fmt.Sprintf("codex:rollout-2026-10-01T12-00-00-%04d-%s", i, strings.Repeat("a", 120))
		ids[i] = id
		entries[i] = sessionClaimEntry{id: id, machine: longMachine}
		keptThrough[id] = i % 10
	}

	v := newPushVersion()
	claimed, err := s.claimSessionEntries(ctx, entries, v)
	require.NoError(t, err, "claimSessionEntries must stay under ClickHouse max_query_size with 500 entries and long machine names")
	assert.Len(t, claimed, batchCount)

	vanished, err := s.sessionsWithVanishedRows(ctx, ids, []string{"messages"}, keptThrough, v+1)
	require.NoError(t, err, "sessionsWithVanishedRows must stay under ClickHouse max_query_size with 500 long IDs")
	assert.Empty(t, vanished)

	require.NoError(t, s.releaseSessionClaims(ctx, ids, v))
}

func TestPushFilteredDeletionInterruptedBetweenDependentsAndSessionRepairsOnFilterRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	conn := chtest.Open(t, target.URL, target.Database)

	// Step 1: initial push publishes fixtureAlphaID with its messages.
	syncFull := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncFull.Push(ctx, false, nil)
	require.NoError(t, err)
	initialMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
	require.Positive(t, initialMsgs)

	// Step 2: filter excludes alpha; deletion fails after deleting messages
	// and before deleting the sessions row or releasing the write claim.
	syncFiltered := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
	syncFiltered.hooks = &pushHooks{
		beforeDeleteSessionRows: func(ids []string) error {
			return errors.New("interrupted after deleting dependents")
		},
	}
	_, err = syncFiltered.Push(ctx, false, nil)
	require.Error(t, err)
	require.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
		"sessions row remains after interrupted deletion")
	require.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
		"messages were deleted before the interruption")

	// Step 3: restore filter (no project restriction) and push again.
	// The lingering deletion reservation newer than sessions.push_version must
	// force a full rebuild of fixtureAlphaID and retire the reservation.
	syncRestored := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = syncRestored.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, initialMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
		"restoring project filter after interrupted deletion must rebuild missing messages")
	claimsAfter, err := syncRestored.readSessionClaims(ctx, []string{fixtureAlphaID})
	require.NoError(t, err)
	assert.Empty(t, claimsAfter, "deletion reservation must be retired after successful rebuild")

	// Subsequent push must recognize the session as clean and unchanged.
	resIdle, err := syncRestored.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, resIdle.SessionsPushed)
}

func TestPushUnpinningBeforeCurationRefreshRemovesStalePin(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	conn := chtest.Open(t, target.URL, target.Database)

	msgs, err := local.GetMessages(ctx, fixtureAlphaID, 0, 10, true)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)
	note := "ephemeral pin"
	_, err = local.PinMessage(ctx, fixtureAlphaID, msgs[0].ID, &note)
	require.NoError(t, err)

	// Unpin locally between dependent insertion (which inserts the pin at
	// version) and final curation refresh.
	unpinned := false
	s := newTestSync(t, local, target, storage.PusherOptions{})
	s.hooks = &pushHooks{
		beforeCuration: func() error {
			if unpinned {
				return nil
			}
			unpinned = true
			return local.UnpinMessage(ctx, fixtureAlphaID, msgs[0].ID)
		},
	}

	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, unpinned)
	assert.Zero(t, chtest.Count(t, conn, "pinned_messages", "session_id = ?", fixtureAlphaID),
		"unpinning before final curation refresh must remove the pin written during dependent insert")
}

func TestPushSessionBatchNewerOwnDependentsIsRetryableError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	require.NoError(t, s.EnsureSchema(ctx))
	conn := chtest.Open(t, target.URL, target.Database)

	// Seed a future-dated dependent message row for fixtureAlphaID with NO
	// foreign owner (simulating an interrupted write followed by clock rollback).
	futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
	_, err := conn.ExecContext(ctx,
		"INSERT INTO messages (session_id, ordinal, role, content, timestamp, push_version) VALUES (?, 0, 'user', 'future own write', now64(6), ?)",
		fixtureAlphaID, futureVer)
	require.NoError(t, err)

	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, res.SkippedConflicts, "own newer dependent row without foreign owner must not be treated as a foreign conflict")
	assert.Equal(t, 1, res.Errors, "own newer dependent row must fail as a retryable error")
	meta, err := readMetadata(ctx, conn, s.archiveKey(lastPushCutoffKeyBase))
	require.NoError(t, err)
	assert.Empty(t, meta[s.archiveKey(lastPushCutoffKeyBase)],
		"retryable newer-dependent error must hold back saved push progress")
}

func TestFullPushAfterRebuildPreservesDeletedSessionMachineOwnership(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	conn := chtest.Open(t, target.URL, target.Database)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	require.NoError(t, s.EnsureSchema(ctx))

	const (
		importedID    = "imported-legacy-deleted"
		conflictingID = "imported-conflict-protected"
		remoteMachine = "remote-laptop"
	)
	for _, id := range []string{importedID, conflictingID} {
		require.NoError(t, local.UpsertSession(ctx, db.Session{
			ID: id, Project: "alpha", Machine: remoteMachine, Agent: "claude",
			MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, local.SoftDeleteSession(ctx, id))
		deleted, err := local.DeleteSessionIfTrashed(ctx, id)
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)
	}

	// Mirror holds:
	// - importedID: legacy unowned row matching the deleted imported machine (should be pruned)
	// - conflictingID: legacy unowned row under fixtureMachine != remoteMachine (must be protected)
	_, err := conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', ?, 'claude', 1, 1, '', 1)",
		importedID, remoteMachine)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) VALUES (?, 'alpha', ?, 'claude', 1, 1, '', 1)",
		conflictingID, fixtureMachine)
	require.NoError(t, err)

	// Rebuild the local archive via CopySessionMetadataFrom (simulating ResyncAll)
	// before running a full ClickHouse push.
	rebuilt := dbtest.OpenTestDB(t)
	require.NoError(t, rebuilt.CopySessionMetadataFrom(ctx, local.Path()))
	// Copy active fixture sessions into rebuilt DB.
	for _, id := range []string{fixtureAlphaID, fixtureBetaID} {
		sess, err := local.GetSessionFull(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.NoError(t, rebuilt.UpsertSession(ctx, *sess))
	}

	// Incremental deletion publication revision stays 0 after rebuild.
	rev, err := rebuilt.SessionDeletionPublicationRevision(ctx)
	require.NoError(t, err)
	assert.Zero(t, rev)

	rebuiltSync := newTestSync(t, rebuilt, target, storage.PusherOptions{})
	_, err = rebuiltSync.Push(ctx, true, nil)
	require.NoError(t, err)

	assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", importedID),
		"full push after local rebuild must still prune hard-deleted imported legacy row")
	assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", conflictingID),
		"full push after local rebuild must still protect legacy row belonging to a different machine")
}

func TestClockRollbackSafety(t *testing.T) {
	t.Parallel()

	t.Run("deletion claim rejects stale version and preserves messages; stale claim reconstructs on restore", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		initialMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
		require.Greater(t, initialMsgs, 0)

		// Push session row & snapshot forward into the future (simulating clock rollback).
		futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
		_, err = conn.ExecContext(ctx,
			"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) "+
				"SELECT id, project, machine, agent, message_count, user_message_count, source_archive_id, ? FROM sessions FINAL WHERE id = ?",
			futureVer, fixtureAlphaID)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, ?)",
			fixtureAlphaID, s.archiveID, futureVer)
		require.NoError(t, err)

		// Attempting to delete with current (older) clock must fail cleanly without
		// deleting any dependent messages or leaving an active lower-version claim.
		deleted, err := s.deleteMirrorSessions(ctx, []string{fixtureAlphaID})
		require.Error(t, err)
		assert.Contains(t, err.Error(), fixtureAlphaID)
		assert.Contains(t, err.Error(), "check the system clock")
		assert.Zero(t, deleted)
		assert.Equal(t, initialMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"rejected stale deletion claim must leave dependent messages intact")
		claims, err := s.readSessionClaims(ctx, []string{fixtureAlphaID})
		require.NoError(t, err)
		assert.Empty(t, claims, "rejected stale deletion claim must be retired immediately")

		// Even if an older active own claim was left behind by a prior interrupted
		// deletion with clock skew, a subsequent fingerprint-aware full push must
		// reconstruct missing messages and retire the claim. Use fixtureBetaID
		// (an untouched current-format published session without future rows) so
		// ClickHouse background merges can never drop its session row before
		// recovery.
		betaMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureBetaID)
		require.Greater(t, betaMsgs, 0)
		olderClaimVer := uint64(1)
		_, err = conn.ExecContext(ctx, "DELETE FROM messages WHERE session_id = ?", fixtureBetaID)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "DELETE FROM sync_metadata WHERE key = ?", sessionClaimKey(fixtureBetaID))
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			"INSERT INTO sync_metadata (key, value, push_version) VALUES (?, ?, ?)",
			sessionClaimKey(fixtureBetaID), encodeSessionClaim(s.archiveID, fixtureMachine), olderClaimVer)
		require.NoError(t, err)
		beforeMirror, err := s.readMirrorSessions(ctx, []string{fixtureBetaID})
		require.NoError(t, err)
		m, ok := beforeMirror[fixtureBetaID]
		require.True(t, ok && m.hasSession && m.rowCurrent, "precondition: untouched current-format session row must exist")
		require.Greater(t, m.sessionVersion, olderClaimVer, "precondition: published session must be newer than injected claim")
		require.Greater(t, m.snapshotVersion, olderClaimVer, "precondition: published snapshot must be newer than injected claim")
		require.Equal(t, s.archiveID, m.claimArchiveID)
		require.Equal(t, olderClaimVer, m.claimVersion)
		require.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureBetaID),
			"precondition: messages must be missing before recovery")

		_, err = s.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
		require.NoError(t, err)
		assert.Equal(t, betaMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureBetaID),
			"any active own claim must force transcript reconstruction even when claimVersion <= sessionVersion")
		claimsAfter, err := s.readSessionClaims(ctx, []string{fixtureBetaID})
		require.NoError(t, err)
		assert.Empty(t, claimsAfter)
	})

	t.Run("shortened transcript with newer pin preserves original published messages", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		initialMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
		require.GreaterOrEqual(t, initialMsgs, 2)

		// Inject a future-dated pin (simulating a newer dependent row under clock rollback).
		futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
		_, err = conn.ExecContext(ctx,
			"INSERT INTO pinned_messages (session_id, ordinal, note, created_at, push_version) VALUES (?, 0, 'future', now64(6), ?)",
			fixtureAlphaID, futureVer)
		require.NoError(t, err)

		// Shorten fixtureAlphaID locally to 1 message.
		msgs, err := local.GetMessages(ctx, fixtureAlphaID, 0, 10, true)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(msgs), 2)
		sess, err := local.GetSessionFull(ctx, fixtureAlphaID)
		require.NoError(t, err)
		sess.MessageCount = 1
		sess.UserMessageCount = 1
		_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session:         *sess,
			Messages:        msgs[:1],
			ReplaceMessages: true,
		}})
		require.NoError(t, err)

		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, res.Errors, "shortened transcript with newer pin must fail as retryable error")
		assert.Equal(t, initialMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"failed shortened-transcript push must preserve all original published messages")
	})

	t.Run("already-owned metadata update rejects older transcript rewrite", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		initialMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
		// Advance sessions and snapshot rows into the future while leaving messages at their older version.
		futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
		_, err = conn.ExecContext(ctx,
			"INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, source_archive_id, push_version) "+
				"SELECT id, project, machine, agent, message_count, user_message_count, source_archive_id, ? FROM sessions FINAL WHERE id = ?",
			futureVer, fixtureAlphaID)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			"INSERT INTO "+usageSessionSnapshotTable+" (id, source_archive_id, push_version) VALUES (?, ?, ?)",
			fixtureAlphaID, s.archiveID, futureVer)
		require.NoError(t, err)

		// Append a local message and attempt to push with current (older) clock.
		appendMessage(t, local, fixtureAlphaID, "rewritten under rolled-back clock", "2026-01-12T00:00:00.000Z")
		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, res.Errors, "already-owned session with newer mirror metadata must reject older rewrite")
		assert.Equal(t, initialMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"rejected older rewrite must not insert mismatched messages onto an already-owned session")
	})
}

func TestInterruptedCurationRevertStillCleansUpMirror(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	conn := chtest.Open(t, target.URL, target.Database)
	s := newTestSync(t, local, target, storage.PusherOptions{})

	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID))

	// Star an initially unstarred session locally, then interrupt the incremental
	// push right after inserting the star row (before curation metadata is marked complete).
	starred, err := local.StarSession(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.True(t, starred)
	injected := errors.New("interrupted after curation insert")
	s.hooks = &pushHooks{
		afterCurationInsert: func() error { return injected },
	}
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, injected)
	assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID))

	// Revert the star locally so local curation matches the pre-star snapshot.
	require.NoError(t, local.UnstarSession(ctx, fixtureBetaID))
	s.hooks = nil

	// Even a watch push (SkipIfUnchanged: true) must notice the incomplete
	// curation marker and remove the orphaned mirror star.
	_, err = s.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
	require.NoError(t, err)
	assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID),
		"watch push must retry unfinished curation reconciliation and remove orphaned star after local revert")
}

func TestClickHousePushEdgeCasesFromReview(t *testing.T) {
	t.Parallel()

	t.Run("interrupted deletion under clock rollback retains recovery marker", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
		require.NoError(t, err)

		initialMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
		require.Greater(t, initialMsgs, 0)

		// Simulate an earlier full push that completed with an advanced clock.
		futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
		require.NoError(t, writeMetadataVersion(ctx, conn, map[string]string{
			s.archiveKey(fullPushRunKeyBase): "",
		}, futureVer))

		// Narrow scope to exclude fixtureAlphaID's project and interrupt deletion
		// after messages are removed (simulating rolled-back clock vs futureVer).
		narrowed := newTestSync(t, local, target, storage.PusherOptions{
			Projects: []string{"beta"},
		})
		injected := errors.New("interrupted during deletion")
		narrowed.hooks = &pushHooks{
			beforeDeleteSessionRows: func(ids []string) error { return injected },
		}
		_, err = narrowed.Push(ctx, false, nil)
		require.ErrorIs(t, err, injected)
		assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))

		// Restore original scope; the monotonic full-push run marker must survive
		// futureVer and force recovery of fixtureAlphaID's messages.
		restored := newTestSync(t, local, target, storage.PusherOptions{})
		_, err = restored.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, initialMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"restoring filter after interrupted deletion under clock rollback must reconstruct messages")
	})

	t.Run("concurrent same-archive deletion before snapshot insert never publishes empty transcript", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		appendMessage(t, local, fixtureAlphaID, "appended message", "2026-01-12T00:00:00.000Z")
		deletedOnce := false
		s.hooks = &pushHooks{
			beforeSnapshotInsert: func(batch []db.Session) error {
				if deletedOnce {
					return nil
				}
				deletedOnce = true
				// Another pusher sharing the archive ID excludes and deletes the session.
				deleter := newTestSync(t, local, target, storage.PusherOptions{
					Projects: []string{"beta"},
				})
				_, derr := deleter.Push(ctx, false, nil)
				require.NoError(t, derr)
				require.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
					"precondition: competing deletion must remove session row before hook returns")
				require.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
					"precondition: competing deletion must remove messages before hook returns")
				return nil
			},
		}
		_, err = s.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, deletedOnce, "competing deletion hook must have run")

		sessCount := chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID)
		msgCount := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
		if sessCount > 0 {
			assert.Equal(t, 3, msgCount, "published session must never have missing messages after concurrent same-archive deletion")
		} else {
			assert.Zero(t, msgCount)
		}
	})

	t.Run("clock rollback unstar removes advanced-clock mirror star", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		// Star beta and simulate it having been pushed with an advanced clock.
		starred, err := local.StarSession(ctx, fixtureBetaID)
		require.NoError(t, err)
		require.True(t, starred)
		_, err = s.Push(ctx, false, nil)
		require.NoError(t, err)
		futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
		_, err = conn.ExecContext(ctx,
			"INSERT INTO starred_sessions (session_id, created_at, push_version) VALUES (?, now64(6), ?)",
			fixtureBetaID, futureVer)
		require.NoError(t, err)

		// Roll back clock (normal now < futureVer) and unstar locally.
		require.NoError(t, local.UnstarSession(ctx, fixtureBetaID))
		_, err = s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID),
			"unstar under clock rollback must remove advanced-clock star row")
	})

	t.Run("equal-version retry succeeds after failure between snapshot and session insert", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		failedOnce := false
		s.hooks = &pushHooks{
			afterSnapshotInsert: func(batch []db.Session) error {
				if !failedOnce {
					failedOnce = true
					return errors.New("transient failure after snapshot insert")
				}
				return nil
			},
		}
		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res.Errors, "individual same-version retry must succeed after partial failure between snapshot and session insert")
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))
	})

	t.Run("interrupted dependent pin insert followed by local unpin cleans up mirror pin", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		curationKey := s.archiveKey(curationFingerprintKeyBase)
		beforeMeta, err := readMetadata(ctx, conn, curationKey)
		require.NoError(t, err)
		require.NotEmpty(t, beforeMeta[curationKey], "precondition: curation fingerprint should be populated after initial push")

		// Pin message 0 on fixtureBetaID and modify its content so dependent pins
		// are inserted during insertDependents, then cancel the push before
		// session publication so refreshCurationIfChanged never runs.
		msgs, err := local.GetMessages(ctx, fixtureBetaID, 0, 10, true)
		require.NoError(t, err)
		require.NotEmpty(t, msgs)
		note := "temp pin"
		_, err = local.PinMessage(ctx, fixtureBetaID, msgs[0].ID, &note)
		require.NoError(t, err)
		appendMessage(t, local, fixtureBetaID, "trigger dependent write", "2026-01-12T00:00:00.000Z")

		cancelCtx, cancel := context.WithCancel(ctx)
		s.hooks = &pushHooks{
			beforeSessionRows: func(batch []db.Session) error {
				cancel()
				return context.Canceled
			},
		}
		_, err = s.Push(cancelCtx, false, nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, chtest.Count(t, conn, "pinned_messages", "session_id = ?", fixtureBetaID))
		midMeta, err := readMetadata(ctx, conn, curationKey)
		require.NoError(t, err)
		assert.Empty(t, midMeta[curationKey],
			"precondition: curation fingerprint must remain empty when push cancels before curation refresh")

		// Locally unpin and push without hooks; durable incomplete curation marker
		// written before dependent pin insert must force cleanup.
		require.NoError(t, local.UnpinMessage(ctx, fixtureBetaID, msgs[0].ID))
		s.hooks = nil
		_, err = s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, chtest.Count(t, conn, "pinned_messages", "session_id = ?", fixtureBetaID),
			"interrupted dependent pin insert followed by local unpin must be cleaned up on next push")
	})

	t.Run("resumed earlier full push preserves newer unfinished filtered deletion marker", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
		require.NoError(t, err)
		initialMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
		require.Greater(t, initialMsgs, 0)

		// Start a full push that pauses at beforeCuration; while paused, a
		// filtered same-archive push starts, writes a newer fullPushRun marker,
		// deletes alpha's dependents, and is interrupted before deleting sessions.
		injected := errors.New("interrupted filtered deletion")
		paused := newTestSync(t, local, target, storage.PusherOptions{})
		paused.hooks = &pushHooks{
			beforeCuration: func() error {
				narrowed := newTestSync(t, local, target, storage.PusherOptions{
					Projects: []string{"beta"},
				})
				narrowed.hooks = &pushHooks{
					beforeDeleteSessionRows: func(ids []string) error { return injected },
				}
				_, derr := narrowed.Push(ctx, false, nil)
				require.ErrorIs(t, derr, injected)
				return nil
			},
		}
		_, err = paused.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
		require.NoError(t, err)
		assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
		runMeta, err := readMetadata(ctx, conn, s.archiveKey(fullPushRunKeyBase))
		require.NoError(t, err)
		assert.NotEmpty(t, runMeta[s.archiveKey(fullPushRunKeyBase)],
			"earlier full push must not clear newer unfinished full-push marker")

		// A subsequent watch push (SkipIfUnchanged: true) must recover alpha's messages.
		watch := newTestSync(t, local, target, storage.PusherOptions{})
		_, err = watch.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
		require.NoError(t, err)
		assert.Equal(t, initialMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"watch push must reconstruct transcript emptied by interrupted concurrent filtered deletion")
	})

	t.Run("concurrent same-archive restoration during deletion preserves session and leaves no orphans", func(t *testing.T) {
		t.Parallel()
		for _, stage := range []string{"beforeCleanup", "beforeSessionDelete"} {
			t.Run(stage, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				local, target := seedFixture(t)
				conn := chtest.Open(t, target.URL, target.Database)
				source := newFixtureVectorSource()
				msgs, err := local.GetMessages(ctx, fixtureAlphaID, 0, 10, true)
				require.NoError(t, err)
				require.NotEmpty(t, msgs)
				_, err = local.StarSession(ctx, fixtureAlphaID)
				require.NoError(t, err)
				note := "keep"
				_, err = local.PinMessage(ctx, fixtureAlphaID, msgs[0].ID, &note)
				require.NoError(t, err)

				fullSync := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
				_, err = fullSync.Push(ctx, false, nil)
				require.NoError(t, err)
				initialMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
				initialVecs := chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID)
				require.Greater(t, initialMsgs, 0)
				require.Greater(t, initialVecs, 0)

				deleter := newTestSync(t, local, target, storage.PusherOptions{
					Projects:     []string{"beta"},
					VectorSource: source,
				})
				var beforeRestoreVer uint64
				require.NoError(t, conn.QueryRowContext(ctx,
					"SELECT push_version FROM sessions FINAL WHERE id = ?", fixtureAlphaID).Scan(&beforeRestoreVer))
				restored := false
				republish := func(ids []string) error {
					if restored {
						return nil
					}
					restored = true
					restorer := newTestSync(t, local, target, storage.PusherOptions{VectorSource: source})
					rres, rerr := restorer.PushWithOptions(ctx, storage.PushOptions{Full: true, RewriteUnchanged: true}, nil)
					require.NoError(t, rerr)
					require.Zero(t, rres.Errors)
					var afterRestoreVer uint64
					require.NoError(t, conn.QueryRowContext(ctx,
						"SELECT push_version FROM sessions FINAL WHERE id = ?", fixtureAlphaID).Scan(&afterRestoreVer))
					require.Greater(t, afterRestoreVer, beforeRestoreVer,
						"restoration must advance session publication version")
					return nil
				}
				if stage == "beforeCleanup" {
					deleter.hooks = &pushHooks{beforeDeleteMirrorSessions: republish}
				} else {
					deleter.hooks = &pushHooks{beforeDeleteSessionRows: republish}
				}
				_, err = deleter.Push(ctx, false, nil)
				require.Error(t, err, "superseded deletion must return retryable error instead of confirming deletion")
				assert.ErrorContains(t, err, "superseded")
				require.True(t, restored)
				assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
					"older deletion must not remove newer same-archive session row")
				assert.Equal(t, 1, chtest.Count(t, conn, usageSessionSnapshotTable, "id = ?", fixtureAlphaID))
				assert.Equal(t, initialMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
				assert.Equal(t, initialVecs, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))
				assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureAlphaID))
				assert.Equal(t, 1, chtest.Count(t, conn, "pinned_messages", "session_id = ?", fixtureAlphaID))

				// A follow-up filtered push retries cleanly and leaves zero orphans.
				deleter2 := newTestSync(t, local, target, storage.PusherOptions{
					Projects:     []string{"beta"},
					VectorSource: source,
				})
				_, err = deleter2.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
				require.NoError(t, err)
				assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, usageSessionSnapshotTable, "id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, "vector_chunks", "session_id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, "vector_documents", "session_id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, "tool_calls", "session_id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureAlphaID))
				assert.Zero(t, chtest.Count(t, conn, "pinned_messages", "session_id = ?", fixtureAlphaID))
			})
		}
	})

	t.Run("superseded same-archive rewrite preserves messages kept by newer metadata update or append", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"metadataOnly", "append"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				local, target := seedFixture(t)
				conn := chtest.Open(t, target.URL, target.Database)
				s := newTestSync(t, local, target, storage.PusherOptions{})
				// Initial push establishes ownership so the subsequent rewrite
				// runs incrementally without an active write claim or full-push
				// run marker, allowing newer.Push to perform a metadata-only
				// update or append that keeps s's newly written messages.
				_, err := s.Push(ctx, false, nil)
				require.NoError(t, err)
				msgs, err := local.GetMessages(ctx, fixtureAlphaID, 0, 10, true)
				require.NoError(t, err)
				require.Len(t, msgs, 2)
				msgs[0].Content = "rewritten first message"
				sess, err := local.GetSessionFull(ctx, fixtureAlphaID)
				require.NoError(t, err)
				_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
					Session:         *sess,
					Messages:        msgs,
					ReplaceMessages: true,
				}})
				require.NoError(t, err)

				triggered := false
				s.hooks = &pushHooks{
					afterSessionInsert: func(batch []db.Session) error {
						if triggered {
							return nil
						}
						triggered = true
						switch mode {
						case "metadataOnly":
							name := "renamed during overlap"
							require.NoError(t, local.RenameSession(ctx, fixtureAlphaID, &name))
						case "append":
							appendMessage(t, local, fixtureAlphaID, "appended during overlap", "2026-01-12T00:00:00.000Z")
						}
						newer := newTestSync(t, local, target, storage.PusherOptions{})
						res2, err2 := newer.Push(ctx, false, nil)
						require.NoError(t, err2)
						require.Zero(t, res2.Errors)
						if mode == "metadataOnly" {
							require.Equal(t, 1, res2.SessionRowsOnly)
						} else {
							require.Equal(t, 1, res2.SessionsAppended)
						}
						return nil
					},
				}
				_, err = s.Push(ctx, false, nil)
				require.NoError(t, err)

				wantMsgs := 2
				if mode == "append" {
					wantMsgs = 3
				}
				rows, err := conn.QueryContext(ctx,
					"SELECT ordinal, content FROM messages FINAL WHERE session_id = ? ORDER BY ordinal", fixtureAlphaID)
				require.NoError(t, err)
				defer rows.Close()
				var contents []string
				for rows.Next() {
					var ord int64
					var content string
					require.NoError(t, rows.Scan(&ord, &content))
					assert.Equal(t, int64(len(contents)), ord)
					contents = append(contents, content)
				}
				require.NoError(t, rows.Err())
				require.Len(t, contents, wantMsgs,
					"superseded older push must not delete messages retained by newer same-archive %s publication", mode)
				assert.Equal(t, "rewritten first message", contents[0],
					"rewritten first message must not revert to older text after %s overlap", mode)
				if mode == "append" {
					assert.Equal(t, "appended during overlap", contents[2])
				}
			})
		}
	})

	t.Run("superseded rewrite with append between mirror read and message-count check preserves rewritten text", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		msgs, err := local.GetMessages(ctx, fixtureAlphaID, 0, 10, true)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		msgs[0].Content = "rewritten first message"
		sess, err := local.GetSessionFull(ctx, fixtureAlphaID)
		require.NoError(t, err)
		_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session:         *sess,
			Messages:        msgs,
			ReplaceMessages: true,
		}})
		require.NoError(t, err)

		triggered := false
		s.hooks = &pushHooks{
			beforePostPubMessageCount: func(batch []db.Session) error {
				if triggered {
					return nil
				}
				triggered = true
				appendMessage(t, local, fixtureAlphaID, "appended before msg count", "2026-01-12T00:00:00.000Z")
				newer := newTestSync(t, local, target, storage.PusherOptions{})
				res2, err2 := newer.Push(ctx, false, nil)
				require.NoError(t, err2)
				require.Zero(t, res2.Errors)
				require.Equal(t, 1, res2.SessionsAppended)
				return nil
			},
		}
		_, err = s.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, triggered)

		rows, err := conn.QueryContext(ctx,
			"SELECT ordinal, content FROM messages FINAL WHERE session_id = ? ORDER BY ordinal", fixtureAlphaID)
		require.NoError(t, err)
		defer rows.Close()
		var contents []string
		for rows.Next() {
			var ord int64
			var content string
			require.NoError(t, rows.Scan(&ord, &content))
			contents = append(contents, content)
		}
		require.NoError(t, rows.Err())
		require.Len(t, contents, 3)
		assert.Equal(t, "rewritten first message", contents[0])
		assert.Equal(t, "appended before msg count", contents[2])
	})

	t.Run("superseded filtered full push paused before batch write does not delete restored sessions", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		restored := false
		narrowed := newTestSync(t, local, target, storage.PusherOptions{
			Projects: []string{"beta"},
		})
		narrowed.hooks = &pushHooks{
			beforeBatchWrite: func(batch []db.Session) error {
				if restored {
					return nil
				}
				restored = true
				unfiltered := newTestSync(t, local, target, storage.PusherOptions{})
				rres, rerr := unfiltered.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
				require.NoError(t, rerr)
				require.Zero(t, rres.Errors)
				return nil
			},
		}
		_, err = narrowed.PushWithOptions(ctx, storage.PushOptions{Full: true, RewriteUnchanged: true}, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, "superseded")
		require.True(t, restored)
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureChildID))
		assert.Equal(t, 2, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
	})

	t.Run("paused incremental push does not overwrite completed filtered full push scope", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		appendMessage(t, local, fixtureBetaID, "trigger incremental push", "2026-01-12T00:00:00.000Z")
		narrowedRan := false
		inc := newTestSync(t, local, target, storage.PusherOptions{})
		inc.hooks = &pushHooks{
			beforeCuration: func() error {
				narrowedRan = true
				narrowed := newTestSync(t, local, target, storage.PusherOptions{
					Projects: []string{"beta"},
				})
				nres, nerr := narrowed.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
				require.NoError(t, nerr)
				require.Zero(t, nres.Errors)
				return nil
			},
		}
		_, err = inc.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, narrowedRan)

		scopeMeta, err := readMetadata(ctx, conn, s.archiveKey(pushScopeKeyBase))
		require.NoError(t, err)
		assert.Equal(t, newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}}).scopeString(),
			scopeMeta[s.archiveKey(pushScopeKeyBase)],
			"superseded incremental push must preserve completed filtered full push scope")
		assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))

		// Next unfiltered push must see the beta-only scope, run a full push, and restore alpha.
		restore := newTestSync(t, local, target, storage.PusherOptions{})
		rres, err := restore.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
		require.NoError(t, err)
		assert.True(t, rres.Full)
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
	})

	t.Run("clock rollback future-dated star or messages blocks deletion instead of leaving orphans", func(t *testing.T) {
		t.Parallel()
		t.Run("future-dated star on scope narrowing", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, target := seedFixture(t)
			conn := chtest.Open(t, target.URL, target.Database)
			s := newTestSync(t, local, target, storage.PusherOptions{})
			_, err := s.Push(ctx, false, nil)
			require.NoError(t, err)

			futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
			_, err = conn.ExecContext(ctx,
				"INSERT INTO starred_sessions (session_id, created_at, push_version) VALUES (?, now64(6), ?)",
				fixtureAlphaID, futureVer)
			require.NoError(t, err)

			narrowed := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
			_, err = narrowed.Push(ctx, false, nil)
			require.Error(t, err, "deletion must fail rather than removing ownership while future-dated star survives")
			assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
			assert.Equal(t, 1, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureAlphaID))
		})

		t.Run("future-dated messages on hard delete under clock rollback", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, target := seedFixture(t)
			conn := chtest.Open(t, target.URL, target.Database)
			s := newTestSync(t, local, target, storage.PusherOptions{})
			_, err := s.Push(ctx, false, nil)
			require.NoError(t, err)

			beforeDelRev, err := readMetadata(ctx, conn, s.archiveKey(deletionRevisionKeyBase))
			require.NoError(t, err)

			futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
			_, err = conn.ExecContext(ctx,
				"INSERT INTO messages (session_id, ordinal, role, content, timestamp, push_version) VALUES (?, 99, 'assistant', 'interrupted future msg', now64(6), ?)",
				fixtureAlphaID, futureVer)
			require.NoError(t, err)

			require.NoError(t, local.SoftDeleteSession(ctx, fixtureAlphaID))
			_, err = local.DeleteSessionIfTrashed(ctx, fixtureAlphaID)
			require.NoError(t, err)

			_, err = s.Push(ctx, false, nil)
			require.Error(t, err, "permanent deletion must fail while newer messages remain")
			assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
				"ownership record must remain intact when dependent cleanup is incomplete")
			afterDelRev, err := readMetadata(ctx, conn, s.archiveKey(deletionRevisionKeyBase))
			require.NoError(t, err)
			assert.Equal(t, beforeDelRev[s.archiveKey(deletionRevisionKeyBase)],
				afterDelRev[s.archiveKey(deletionRevisionKeyBase)],
				"deletion tracking revision must not advance when cleanup failed")
		})
	})

	t.Run("clock rollback unstar on beta does not advance unchanged pin on alpha", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		s := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := s.Push(ctx, false, nil)
		require.NoError(t, err)

		msgs, err := local.GetMessages(ctx, fixtureAlphaID, 0, 10, true)
		require.NoError(t, err)
		require.NotEmpty(t, msgs)
		note := "unchanged pin"
		_, err = local.PinMessage(ctx, fixtureAlphaID, msgs[0].ID, &note)
		require.NoError(t, err)
		_, err = local.StarSession(ctx, fixtureBetaID)
		require.NoError(t, err)
		_, err = s.Push(ctx, false, nil)
		require.NoError(t, err)

		futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
		_, err = conn.ExecContext(ctx,
			"INSERT INTO starred_sessions (session_id, created_at, push_version) VALUES (?, now64(6), ?)",
			fixtureBetaID, futureVer)
		require.NoError(t, err)

		require.NoError(t, local.UnstarSession(ctx, fixtureBetaID))
		_, err = s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID))

		appendMessage(t, local, fixtureAlphaID, "append after beta unstar", "2026-01-12T00:00:00.000Z")
		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res.Errors, "unstarring future-dated beta star must not block appending to pinned alpha")
		assert.Equal(t, 3, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
	})

	t.Run("foreign archive ahead-of-clock star does not advance this archive pin version", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		localA, target := seedFixture(t)
		localB := seedFixtureArchive(t)
		_, err := localB.RawWriter().ExecContext(ctx,
			"UPDATE archive_metadata SET value = ? WHERE key = ?",
			"archive-b-clock-skew-test", db.ArchiveMetadataArchiveIDKey)
		require.NoError(t, err)
		conn := chtest.Open(t, target.URL, target.Database)

		// Publish alpha from archive A and beta from archive B (different archives).
		syncA := newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"alpha"}})
		syncB := newTestSync(t, localB, target, storage.PusherOptions{Projects: []string{"beta"}})
		require.NotEqual(t, syncA.archiveID, syncB.archiveID)
		_, err = syncA.Push(ctx, false, nil)
		require.NoError(t, err)
		_, err = syncB.Push(ctx, false, nil)
		require.NoError(t, err)

		// Simulate archive B starring its own session with a clock 1 hour ahead.
		futureVer := uint64(time.Now().Add(time.Hour).UnixNano())
		_, err = conn.ExecContext(ctx,
			"INSERT INTO starred_sessions (session_id, created_at, push_version) VALUES (?, now64(6), ?)",
			fixtureBetaID, futureVer)
		require.NoError(t, err)

		// Archive A pins its session and refreshes curation.
		msgs, err := localA.GetMessages(ctx, fixtureAlphaID, 0, 10, true)
		require.NoError(t, err)
		require.NotEmpty(t, msgs)
		note := "pin A"
		_, err = localA.PinMessage(ctx, fixtureAlphaID, msgs[0].ID, &note)
		require.NoError(t, err)
		res, err := syncA.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res.Errors)

		// Archive A appends a message to its pinned session: must succeed
		// immediately instead of hitting the newer-dependent clock-skew error.
		appendMessage(t, localA, fixtureAlphaID, "follow-up after pin", "2026-01-12T00:00:00.000Z")
		res, err = syncA.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res.Errors, "foreign ahead-of-clock star must not block archive A transcript append")
		assert.Equal(t, 3, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
	})
}

func TestOverlappingNarrowedFullPushSupersessionGuards(t *testing.T) {
	t.Parallel()

	t.Run("paused unfiltered incremental batch cannot publish excluded session after narrowed full push", func(t *testing.T) {
		t.Parallel()
		for _, stage := range []string{"beforeBatchWrite", "afterSessionInsert"} {
			t.Run(stage, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				local, target := seedFixture(t)
				conn := chtest.Open(t, target.URL, target.Database)

				// Initial unfiltered push establishes beta (and alpha), then seed a
				// brand-new unmirrored alpha session so the next unfiltered push
				// runs incrementally and tries to publish it.
				base := newTestSync(t, local, target, storage.PusherOptions{})
				_, err := base.Push(ctx, false, nil)
				require.NoError(t, err)

				const newAlphaID = "alpha-unmirrored-excluded"
				require.NoError(t, local.UpsertSession(ctx, db.Session{
					ID: newAlphaID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
					MessageCount: 1, UserMessageCount: 1,
				}))
				require.NoError(t, local.InsertMessages(ctx, []db.Message{{
					SessionID: newAlphaID, Ordinal: 0, Role: "user",
					Content: "excluded prompt", Timestamp: "2026-01-13T00:00:00.000Z", ContentLength: 15,
				}}))

				triggered := false
				runNarrowed := func(batch []db.Session) error {
					if triggered {
						return nil
					}
					triggered = true
					narrowed := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
					_, err := narrowed.Push(ctx, false, nil)
					return err
				}
				stale := newTestSync(t, local, target, storage.PusherOptions{})
				stale.hooks = &pushHooks{}
				if stage == "beforeBatchWrite" {
					stale.hooks.beforeBatchWrite = runNarrowed
				} else {
					stale.hooks.afterSessionInsert = runNarrowed
				}

				res, err := stale.Push(ctx, false, nil)
				require.NoError(t, err)
				require.True(t, triggered)
				assert.Greater(t, res.Errors, 0, "superseded batch must fail rather than publish excluded session")
				assert.True(t, res.Vectors.Skipped, "superseded push must report vector phase skipped")
				assert.Contains(t, res.Vectors.SkippedReason, "superseded")

				assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", newAlphaID),
					"excluded session must not be left readable in sessions")
				assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", newAlphaID),
					"excluded session must not leave readable messages behind")
				assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
					"alpha excluded by narrowed full push must remain absent")
				assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID),
					"beta included by narrowed full push must stay intact")

				meta, err := readMetadata(ctx, conn, stale.archiveKey(pushScopeKeyBase))
				require.NoError(t, err)
				assert.Equal(t, `{"projects":["beta"]}`, meta[stale.archiveKey(pushScopeKeyBase)])
			})
		}
	})

	t.Run("startup metadata reload detects intervening narrowed full push and restores full scope", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		base := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := base.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))

		triggered := false
		unfiltered := newTestSync(t, local, target, storage.PusherOptions{})
		unfiltered.hooks = &pushHooks{
			afterStartupMetaRead: func() error {
				if triggered {
					return nil
				}
				triggered = true
				narrowed := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
				_, err := narrowed.Push(ctx, false, nil)
				return err
			},
		}

		res, err := unfiltered.PushWithOptions(ctx, storage.PushOptions{SkipIfUnchanged: true}, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.Zero(t, res.Errors)
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
			"startup metadata reload must observe the narrowed scope and reconcile alpha back into the mirror")
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))

		meta, err := readMetadata(ctx, conn, unfiltered.archiveKey(pushScopeKeyBase))
		require.NoError(t, err)
		assert.Equal(t, "", meta[unfiltered.archiveKey(pushScopeKeyBase)])
	})

	t.Run("intervening narrowed full push before completion metadata prevents stale scope overwrite", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		base := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := base.Push(ctx, false, nil)
		require.NoError(t, err)

		appendMessage(t, local, fixtureBetaID, "beta update before race", "2026-01-13T00:00:00.000Z")

		triggered := false
		stale := newTestSync(t, local, target, storage.PusherOptions{})
		stale.hooks = &pushHooks{
			beforeCompletionMetadata: func() error {
				if triggered {
					return nil
				}
				triggered = true
				narrowed := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
				_, err := narrowed.Push(ctx, false, nil)
				return err
			},
		}

		res, err := stale.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.Zero(t, res.Errors)

		meta, err := readMetadata(ctx, conn, stale.archiveKey(pushScopeKeyBase))
		require.NoError(t, err)
		assert.Equal(t, `{"projects":["beta"]}`, meta[stale.archiveKey(pushScopeKeyBase)],
			"guarded completion metadata write must not overwrite newer narrowed push_scope")
		assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))
	})
}

func TestPushHardeningRegressions(t *testing.T) {
	t.Parallel()

	t.Run("stale full push beforeFullRunRecord cannot clobber newer interrupted narrowed full push", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		base := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := base.Push(ctx, false, nil)
		require.NoError(t, err)

		triggered := false
		staleFull := newTestSync(t, local, target, storage.PusherOptions{})
		staleFull.hooks = &pushHooks{
			beforeFullRunRecord: func() error {
				if triggered {
					return nil
				}
				triggered = true
				narrowed := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alpha"}})
				narrowed.hooks = &pushHooks{
					beforeDeleteSessionRows: func(ids []string) error {
						return errors.New("interrupted narrowed full push")
					},
				}
				_, err := narrowed.Push(ctx, false, nil)
				require.Error(t, err)
				return nil
			},
		}

		_, err = staleFull.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
		require.Error(t, err, "stale full push must abort when another full push started before full_push_run was recorded")
		require.True(t, triggered)

		// The interrupted narrowed run marker must survive so the next narrowed
		// push still forces a full sweep and finishes removing beta.
		meta, err := readMetadata(ctx, conn, staleFull.archiveKey(fullPushRunKeyBase))
		require.NoError(t, err)
		assert.NotEmpty(t, meta[staleFull.archiveKey(fullPushRunKeyBase)])

		resFinish, err := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alpha"}}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, resFinish.Errors)
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
		assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))
	})

	for _, stage := range []string{"beforeCurationInsert", "afterCurationInsert"} {
		t.Run("superseded curation refresh "+stage+" does not leave stale star", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, target := seedFixture(t)
			conn := chtest.Open(t, target.URL, target.Database)

			base := newTestSync(t, local, target, storage.PusherOptions{})
			_, err := base.Push(ctx, false, nil)
			require.NoError(t, err)
			// seedFixture already stars fixtureAlphaID; star fixtureBetaID so
			// stale.Push has a real curation change to reconcile.
			_, err = local.StarSession(ctx, fixtureBetaID)
			require.NoError(t, err)

			triggered := false
			unstarAndPush := func() error {
				if triggered {
					return nil
				}
				triggered = true
				if err := local.UnstarSession(ctx, fixtureBetaID); err != nil {
					return err
				}
				newer := newTestSync(t, local, target, storage.PusherOptions{})
				_, err := newer.Push(ctx, false, nil)
				return err
			}

			stale := newTestSync(t, local, target, storage.PusherOptions{})
			stale.hooks = &pushHooks{}
			if stage == "beforeCurationInsert" {
				stale.hooks.beforeCurationInsert = unstarAndPush
			} else {
				stale.hooks.afterCurationInsert = unstarAndPush
			}

			_, err = stale.Push(ctx, false, nil)
			require.NoError(t, err)
			require.True(t, triggered)
			assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID),
				"intervening unstar+push must not leave a stale star behind")

			// A follow-up push must also converge cleanly with zero stars on beta.
			_, err = newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureBetaID))
		})
	}

	t.Run("superseded incremental beforePostPubMessageCount preserves messages retained by newer metadata-only rename", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		base := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := base.Push(ctx, false, nil)
		require.NoError(t, err)
		appendMessage(t, local, fixtureAlphaID, "new message before rename", "2026-01-13T00:00:00.000Z")
		msgs, err := local.GetMessages(ctx, fixtureAlphaID, 0, 50, true)
		require.NoError(t, err)
		wantMsgCount := len(msgs)

		triggered := false
		stale := newTestSync(t, local, target, storage.PusherOptions{})
		stale.hooks = &pushHooks{
			beforePostPubMessageCount: func(batch []db.Session) error {
				if triggered {
					return nil
				}
				triggered = true
				name := "Renamed Alpha"
				if err := local.RenameSession(ctx, fixtureAlphaID, &name); err != nil {
					return err
				}
				newer := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alpha"}})
				_, err := newer.Push(ctx, false, nil)
				return err
			},
		}

		_, err = stale.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))
		assert.Equal(t, wantMsgCount, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"retraction of superseded push must not delete messages retained by newer metadata-only push")
	})

	t.Run("superseded incremental afterSessionInsert preserves valid in-scope session accepted unchanged by newer full push", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		base := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := base.Push(ctx, false, nil)
		require.NoError(t, err)
		appendMessage(t, local, fixtureAlphaID, "in-scope alpha update", "2026-01-13T00:00:00.000Z")
		msgs, err := local.GetMessages(ctx, fixtureAlphaID, 0, 50, true)
		require.NoError(t, err)
		wantMsgCount := len(msgs)

		triggered := false
		stale := newTestSync(t, local, target, storage.PusherOptions{})
		stale.hooks = &pushHooks{
			afterSessionInsert: func(batch []db.Session) error {
				if triggered {
					return nil
				}
				triggered = true
				newer := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alpha"}})
				_, err := newer.Push(ctx, false, nil)
				return err
			},
		}

		_, err = stale.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
			"in-scope session accepted unchanged by newer full push must not be retracted")
		assert.Equal(t, wantMsgCount, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
		assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))
	})

	t.Run("overlapping incrementals beforeCompletionMetadata do not regress deletion_revision", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		base := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := base.Push(ctx, false, nil)
		require.NoError(t, err)
		appendMessage(t, local, fixtureAlphaID, "alpha edit", "2026-01-13T00:00:00.000Z")

		var newerDelRev string
		triggered := false
		stale := newTestSync(t, local, target, storage.PusherOptions{})
		stale.hooks = &pushHooks{
			beforeCompletionMetadata: func() error {
				if triggered {
					return nil
				}
				triggered = true
				if err := local.SoftDeleteSession(ctx, fixtureBetaID); err != nil {
					return err
				}
				if _, err := local.DeleteSessionIfTrashed(ctx, fixtureBetaID); err != nil {
					return err
				}
				newer := newTestSync(t, local, target, storage.PusherOptions{})
				if _, err := newer.Push(ctx, false, nil); err != nil {
					return err
				}
				meta, err := readMetadata(ctx, conn, newer.archiveKey(deletionRevisionKeyBase))
				if err != nil {
					return err
				}
				newerDelRev = meta[newer.archiveKey(deletionRevisionKeyBase)]
				return nil
			},
		}

		_, err = stale.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		require.NotEmpty(t, newerDelRev)

		meta, err := readMetadata(ctx, conn, stale.archiveKey(deletionRevisionKeyBase))
		require.NoError(t, err)
		assert.Equal(t, newerDelRev, meta[stale.archiveKey(deletionRevisionKeyBase)],
			"older incremental completion must not regress deletion_revision written by newer incremental")
		assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureBetaID))
	})

	t.Run("future-dated version floor survives pusher restart and isolates unrelated archives", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		localA, target := seedFixture(t)
		localB := seedFixtureArchive(t)
		_, err := localB.RawWriter().ExecContext(ctx,
			"UPDATE archive_metadata SET value = ? WHERE key = ?",
			"archive-b-isolated-clock", db.ArchiveMetadataArchiveIDKey)
		require.NoError(t, err)
		conn := chtest.Open(t, target.URL, target.Database)

		syncA := newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"alpha"}})
		_, err = syncA.Push(ctx, false, nil)
		require.NoError(t, err)

		// Seed a future-dated metadata row for archive A only (+10 minutes).
		futureA := uint64(time.Now().Add(10 * time.Minute).UnixNano())
		require.NoError(t, insertRows(ctx, conn, "sync_metadata", [][]any{
			{syncA.archiveKey(lastPushCutoffKeyBase), "2026-01-10T00:00:00.000Z", futureA},
		}))

		// Simulate process restart by clearing the in-memory floor map.
		archiveVersionFloors.Delete(syncA.versionFloorMapKey())

		// Consecutive edits and deletion on archive A must succeed using the
		// persisted version floor above futureA.
		appendMessage(t, localA, fixtureAlphaID, "post-skew edit 1", "2026-01-13T00:00:00.000Z")
		res1, err := newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"alpha"}}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res1.Errors)
		assert.Equal(t, 1, res1.SessionsPushed)

		archiveVersionFloors.Delete(syncA.versionFloorMapKey())
		appendMessage(t, localA, fixtureAlphaID, "post-skew edit 2", "2026-01-13T00:01:00.000Z")
		res2, err := newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"alpha"}}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res2.Errors)
		assert.Equal(t, 1, res2.SessionsPushed)

		archiveVersionFloors.Delete(syncA.versionFloorMapKey())
		require.NoError(t, localA.SoftDeleteSession(ctx, fixtureAlphaID))
		_, err = localA.DeleteSessionIfTrashed(ctx, fixtureAlphaID)
		require.NoError(t, err)
		res3, err := newTestSync(t, localA, target, storage.PusherOptions{Projects: []string{"alpha"}}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, res3.Errors)
		assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))

		// Unrelated archive B pushing beta must NOT inherit archive A's future
		// clock skew onto its own metadata or session versions.
		syncB := newTestSync(t, localB, target, storage.PusherOptions{Projects: []string{"beta"}})
		resB, err := syncB.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, resB.Errors)
		var betaVer uint64
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT push_version FROM sessions FINAL WHERE id = ?", fixtureBetaID,
		).Scan(&betaVer))
		assert.Less(t, betaVer, futureA, "unrelated archive push_version must not be inflated by another archive's future clock")
	})

	t.Run("superseded retained commit links afterRetainedCommitLinksInsert retracts excluded project links", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)
		seedRetained := func(id, project, sha string) {
			dbtest.SeedSession(t, local, id, project)
			require.NoError(t, local.ReplaceSessionMessages(ctx, id, []db.Message{
				{SessionID: id, Ordinal: 0, Role: "user", Content: "Commit message", Timestamp: "2026-01-01T00:00:00Z"},
			}))
			_, err := local.StoreTrailerCommitLinks(ctx, "/work/"+project, "https://github.com/example/"+project+".git", []gitlog.TrailerCommit{{
				SHA:         sha,
				Branch:      "main",
				Subject:     "Save " + project,
				CommittedAt: "2026-01-01T00:01:00Z",
				Sessions:    []string{"claude:" + id},
			}})
			require.NoError(t, err)
			require.NoError(t, local.DeleteSession(ctx, id))
		}
		seedRetained("alpha-retained", "alpha", "1111111111111111111111111111111111111111")
		seedRetained("beta-retained", "beta", "2222222222222222222222222222222222222222")

		triggered := false
		stale := newTestSync(t, local, target, storage.PusherOptions{})
		stale.hooks = &pushHooks{
			beforeRetainedCommitLinksInsert: func() error {
				if triggered {
					return nil
				}
				triggered = true
				narrowed := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
				_, err := narrowed.Push(ctx, false, nil)
				return err
			},
		}

		_, err := stale.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.Zero(t, chtest.Count(t, conn, "retained_commit_links", "source_archive_id = ? AND sha = ?",
			stale.archiveID, "1111111111111111111111111111111111111111"),
			"superseded push must retract retained_commit_links for projects excluded by newer narrowed full push")
		assert.Equal(t, 1, chtest.Count(t, conn, "retained_commit_links", "source_archive_id = ? AND sha = ?",
			stale.archiveID, "2222222222222222222222222222222222222222"))
	})

	t.Run("superseded full rewrite after OPTIMIZE TABLE messages FINAL preserves kept session messages", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		_, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
		require.NoError(t, err)
		betaMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureBetaID)
		require.Positive(t, betaMsgs)

		triggered := false
		staleRewrite := newTestSync(t, local, target, storage.PusherOptions{})
		staleRewrite.hooks = &pushHooks{
			beforeSnapshotInsert: func(batch []db.Session) error {
				if triggered {
					return nil
				}
				triggered = true
				if _, err := conn.ExecContext(ctx, "OPTIMIZE TABLE messages FINAL"); err != nil {
					return err
				}
				narrower := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
				_, err := narrower.Push(ctx, false, nil)
				return err
			},
		}

		_, err = staleRewrite.PushWithOptions(ctx, storage.PushOptions{Full: true, RewriteUnchanged: true}, nil)
		require.NoError(t, err)
		require.True(t, triggered)

		assert.Equal(t, betaMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureBetaID),
			"retraction on supersession must not delete messages of a session kept unchanged after OPTIMIZE TABLE messages FINAL")
		resNext, err := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, resNext.Errors)
		assert.Equal(t, betaMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureBetaID))
	})

	t.Run("overlapping incremental deletion blocks stale transcript rewrite from resurrecting deleted session", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		_, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
		require.NoError(t, err)

		// Modify fixtureAlphaID so an incremental push plans a rewrite (already
		// owned in sessions, so it skips claimSessions).
		require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, []db.Message{
			fixtureMessage(fixtureAlphaID, 0, "user", "rewritten before delete", "2026-01-15T00:00:00Z"),
		}))

		triggered := false
		staleRewrite := newTestSync(t, local, target, storage.PusherOptions{})
		staleRewrite.hooks = &pushHooks{
			beforeSessionRows: func(batch []db.Session) error {
				if triggered {
					return nil
				}
				triggered = true
				if err := local.SoftDeleteSession(ctx, fixtureAlphaID); err != nil {
					return err
				}
				if _, err := local.DeleteSessionIfTrashed(ctx, fixtureAlphaID); err != nil {
					return err
				}
				deleter := newTestSync(t, local, target, storage.PusherOptions{})
				_, err := deleter.Push(ctx, false, nil)
				return err
			},
		}

		res, err := staleRewrite.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.Greater(t, res.Errors, 0, "stale rewrite superseded by concurrent deletion must fail retryably instead of publishing")
		assert.Zero(t, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
			"permanently deleted session must not be resurrected by overlapping rewrite")
		assert.Zero(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
	})

	t.Run("overlapping incremental project filter leave and rejoin preserves restored session", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		alphaSync := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alpha"}})
		_, err := alphaSync.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID))

		// Move fixtureAlphaID temporarily out of scope (to beta) with a
		// timestamp strictly after the saved last_push_cutoff.
		tLeave := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
		tRejoin := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339Nano)
		_, err = local.RawWriter().ExecContext(ctx,
			`UPDATE sessions SET project = 'beta', local_modified_at = ? WHERE id = ?`,
			tLeave, fixtureAlphaID)
		require.NoError(t, err)

		triggered := false
		olderDelete := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alpha"}})
		olderDelete.hooks = &pushHooks{
			beforeDeleteMirrorSessions: func(ids []string) error {
				if triggered {
					return nil
				}
				triggered = true
				// Move fixtureAlphaID back into alpha and finish a newer
				// incremental push (which sees unchanged fingerprint and
				// advances last_push_cutoff).
				if _, err := local.RawWriter().ExecContext(ctx,
					`UPDATE sessions SET project = 'alpha', local_modified_at = ? WHERE id = ?`,
					tRejoin, fixtureAlphaID); err != nil {
					return err
				}
				newerRestore := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"alpha"}})
				_, err := newerRestore.Push(ctx, false, nil)
				return err
			},
		}

		_, err = olderDelete.Push(ctx, false, nil)
		require.Error(t, err, "stale incremental deletion must fail after newer push advanced last_push_cutoff")
		require.True(t, triggered)
		assert.Equal(t, 1, chtest.Count(t, conn, "sessions", "id = ?", fixtureAlphaID),
			"restored session must survive stale incremental deletion")
		assert.Positive(t, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))
	})

	t.Run("restoring full push starting between dependent and session deletion reconstructs messages", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		_, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
		require.NoError(t, err)
		initialMsgs := chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID)
		require.Positive(t, initialMsgs)

		// Pause filtered deletion after dependent DELETEs and before sessions
		// DELETE. Start a restoring full push that records full_push_run,
		// superseding the deletion, then finish the restoring push.
		triggered := false
		var restorerErr error
		filtered := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
		filtered.hooks = &pushHooks{
			beforeDeleteSessionRows: func(ids []string) error {
				if triggered {
					return nil
				}
				triggered = true
				restorer := newTestSync(t, local, target, storage.PusherOptions{})
				// Record full_push_run, then let filtered finish its claim
				// handling before restorer plans writes; run restorer right
				// after filtered returns.
				runKey := filtered.archiveKey(fullPushRunKeyBase)
				curVal, curVer, _, readErr := readMetadataKey(ctx, conn, runKey)
				if readErr != nil {
					return readErr
				}
				dbID, dbErr := local.GetDatabaseID(ctx)
				if dbErr != nil {
					return dbErr
				}
				newRun := restorer.newFullPushRun(restorer.nextPushVersion(), dbID, "push scope changed")
				newRun.MustFinish = true
				enc, encErr := newRun.encode()
				if encErr != nil {
					return encErr
				}
				_, _, restorerErr = replaceMetadataIfMatch(ctx, conn, runKey, curVal, curVer, enc)
				return restorerErr
			},
		}

		_, err = filtered.Push(ctx, false, nil)
		require.Error(t, err)
		require.True(t, triggered)
		require.NoError(t, restorerErr)

		// Active write claim must still be present so the restoring full push
		// forces transcript reconstruction despite matching session fingerprint.
		claims, err := filtered.readSessionClaims(ctx, []string{fixtureAlphaID})
		require.NoError(t, err)
		assert.Contains(t, claims, fixtureAlphaID, "partially deleted session must retain its active write claim")

		_, err = newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, initialMsgs, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID),
			"restoring full push must reconstruct messages wiped by superseded deletion")
	})

	t.Run("superseded unfiltered push does not republish excluded project identity or worktree mappings", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		_, err := local.RawWriter().ExecContext(ctx,
			`INSERT INTO worktree_project_mappings (machine, path_prefix, project, updated_at) VALUES (?, '/work/alpha', 'alpha', '2026-01-01T00:00:00Z'), (?, '/work/beta', 'beta', '2026-01-01T00:00:00Z')`,
			fixtureMachine, fixtureMachine)
		require.NoError(t, err)

		triggered := false
		staleUnfiltered := newTestSync(t, local, target, storage.PusherOptions{})
		staleUnfiltered.hooks = &pushHooks{
			beforeMetadataPublish: func() error {
				if triggered {
					return nil
				}
				triggered = true
				narrowed := newTestSync(t, local, target, storage.PusherOptions{Projects: []string{"beta"}})
				_, err := narrowed.Push(ctx, false, nil)
				return err
			},
		}

		_, err = staleUnfiltered.PushWithOptions(ctx, storage.PushOptions{Full: true}, nil)
		require.NoError(t, err)
		require.True(t, triggered)
		assert.Zero(t, chtest.Count(t, conn, "source_worktree_project_mappings", "source_archive_id = ? AND project = 'alpha'", staleUnfiltered.archiveID),
			"superseded unfiltered push must not republish excluded worktree mappings")
		assert.Equal(t, 1, chtest.Count(t, conn, "source_worktree_project_mappings", "source_archive_id = ? AND project = 'beta'", staleUnfiltered.archiveID))
	})

	t.Run("future-dated dependent and curation versions persist version floor across restarts", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		local, target := seedFixture(t)
		conn := chtest.Open(t, target.URL, target.Database)

		base := newTestSync(t, local, target, storage.PusherOptions{})
		_, err := base.Push(ctx, false, nil)
		require.NoError(t, err)

		// Part 1: future-dated dependent message row persists version floor and
		// recovers after restart.
		futureDepVer := uint64(time.Now().Add(time.Hour).UnixNano())
		_, err = conn.ExecContext(ctx,
			"INSERT INTO messages (session_id, ordinal, role, content, timestamp, push_version) VALUES (?, 99, 'user', 'future dep', now64(6), ?)",
			fixtureAlphaID, futureDepVer)
		require.NoError(t, err)
		require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, []db.Message{
			fixtureMessage(fixtureAlphaID, 0, "user", "updated after clock skew", "2026-01-16T00:00:00Z"),
		}))

		resFail, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Greater(t, resFail.Errors, 0)

		archiveVersionFloors.Delete(base.versionFloorMapKey())
		resRecover, err := newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, resRecover.Errors)
		assert.Equal(t, 1, chtest.Count(t, conn, "messages", "session_id = ?", fixtureAlphaID))

		// Part 2: future-dated star row persists curation bumped version floor
		// across restart so subsequent unstar deletes it cleanly.
		futureStarVer := futureDepVer + uint64(time.Hour)
		_, err = conn.ExecContext(ctx,
			"INSERT INTO starred_sessions (session_id, created_at, push_version) VALUES (?, now64(6), ?)",
			fixtureAlphaID, futureStarVer)
		require.NoError(t, err)
		_, err = local.StarSession(ctx, fixtureAlphaID)
		require.NoError(t, err)
		_, err = newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
		require.NoError(t, err)

		archiveVersionFloors.Delete(base.versionFloorMapKey())
		require.NoError(t, local.UnstarSession(ctx, fixtureAlphaID))
		_, err = newTestSync(t, local, target, storage.PusherOptions{}).Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Zero(t, chtest.Count(t, conn, "starred_sessions", "session_id = ?", fixtureAlphaID),
			"persisted curation version floor must allow unstar after restart to supersede future-dated star row")
	})
}
