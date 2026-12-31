//go:build chtest

package clickhouse

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/storage"
)

const longSessionMessages = 60

func longSessionTime(i int) string {
	return time.Date(2026, 1, 11, 0, i, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
}

// longSessionMessage is an assistant message whose tool call finished.
func longSessionMessage(i int) db.Message {
	useID := fmt.Sprintf("call-%d", i)
	output := fmt.Sprintf("output %d", i)
	return fixtureMessage(fixtureBetaID, i, "assistant", fmt.Sprintf("message %d", i), longSessionTime(i), db.ToolCall{
		ToolName: "Bash", Category: "Bash", ToolUseID: useID, InputJSON: `{"command":"make"}`,
		ResultEvents: []db.ToolResultEvent{{
			ToolUseID: useID, Source: "tool_execution", Status: "completed",
			Content: output, ContentLength: len(output), Timestamp: longSessionTime(i),
		}},
	})
}

// saveLongSession saves msgs as the beta session's whole transcript, as a
// reread of its file does.
func saveLongSession(t *testing.T, local *archivedb.DB, msgs []db.Message) {
	t.Helper()
	sess, err := local.GetSessionFull(t.Context(), fixtureBetaID)
	require.NoError(t, err)
	for i := range msgs {
		msgs[i].Ordinal = i
	}
	modified := longSessionTime(len(msgs))
	sess.MessageCount, sess.EndedAt, sess.LocalModifiedAt = len(msgs), &modified, &modified
	_, err = local.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session: *sess, Messages: msgs, DataVersion: 1, ReplaceMessages: true,
	}})
	require.NoError(t, err)
}

// longSessionFixture pushes a session of longSessionMessages messages.
func longSessionFixture(t *testing.T) (*archivedb.DB, *Sync, *sql.DB) {
	t.Helper()
	local, s, conn := changedOnlyFixture(t)
	msgs := make([]db.Message, longSessionMessages)
	for i := range msgs {
		msgs[i] = longSessionMessage(i)
	}
	saveLongSession(t, local, msgs)
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	return local, s, conn
}

// lateHookRecord is a hook record that sorts before the message at ordinal at.
func lateHookRecord(at int) db.Message {
	hook := fixtureMessage(fixtureBetaID, at, "user", "Hook event: PreToolUse", longSessionTime(at))
	hook.IsSystem, hook.SourceType, hook.Model, hook.TokenUsage = true, "attachment", "", nil
	return hook
}

func insertLateHookRecord(t *testing.T, local *archivedb.DB, at int) {
	t.Helper()
	msgs, err := local.GetAllMessages(t.Context(), fixtureBetaID)
	require.NoError(t, err)
	saveLongSession(t, local, slices.Insert(msgs, at, lateHookRecord(at)))
}

// mirrorSessionRows returns every row the mirror returns for the beta session,
// by table, without the push versions.
func mirrorSessionRows(t *testing.T, conn *sql.DB) map[string][]map[string]any {
	t.Helper()
	out := map[string][]map[string]any{}
	read := func(table, id, except string) {
		rows, err := conn.QueryContext(t.Context(), "SELECT formatRow('JSONEachRow', * EXCEPT ("+except+
			")) AS row FROM "+table+" WHERE "+id+" = ? ORDER BY row", fixtureBetaID)
		require.NoError(t, err, table)
		defer rows.Close()
		for rows.Next() {
			var row string
			require.NoError(t, rows.Scan(&row))
			var values map[string]any
			require.NoError(t, json.Unmarshal([]byte(row), &values))
			out[table] = append(out[table], values)
		}
		require.NoError(t, rows.Err())
	}
	for _, table := range dependentTables {
		read(table, "session_id", "push_version")
	}
	read("usage_messages", "session_id", "push_version, revision")
	read("terminal_event_snapshots", "session_id", "push_version, revision")
	read("sessions", "id", "push_version, content_version, rows_version")
	read(usageSessionSnapshotTable, "id", "push_version, content_version, rows_version, revision, usage_events")
	return out
}

// requireMatchesFullPush checks that the mirror returns the session a push to
// an empty mirror would.
func requireMatchesFullPush(t *testing.T, local *archivedb.DB, s *Sync, conn *sql.DB) {
	t.Helper()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	full := newTestSync(t, local, Target{URL: dsn, Database: database}, storage.PusherOptions{})
	_, err := full.Push(ctx, false, nil)
	require.NoError(t, err)
	fullConn := chtest.Open(t, dsn, database)
	want := mirrorSessionRows(t, fullConn)
	require.NotEmpty(t, want["messages"])
	require.NotEmpty(t, want["tool_result_events"])
	assert.Equal(t, want, mirrorSessionRows(t, conn))

	store, fullStore := newTestStore(t, conn, s.target), newTestStore(t, fullConn, full.target)
	gotMessages, err := store.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	wantMessages, err := fullStore.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	assert.Equal(t, wantMessages, gotMessages)
	filter := usagedb.UsageFilter{Project: "beta", Timezone: "UTC", Breakdowns: true}
	gotUsage, err := store.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	wantUsage, err := fullStore.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, wantUsage, gotUsage)
	_, err = store.SessionSourceBinding(ctx, fixtureBetaID)
	require.NoError(t, err)
}

// A hook record that sorts before messages the mirror already holds sends only
// the rows from that record on, and the mirror returns what a full push would.
func TestPushKeepsRowsBeforeLateHookRecord(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := longSessionFixture(t)
	before := readPushVersions(t, conn, fixtureBetaID)
	const at = longSessionMessages - 3
	insertLateHookRecord(t, local, at)

	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsAppended)
	assert.Equal(t, 4, res.MessagesPushed, "the hook record and the three messages after it")
	after := readPushVersions(t, conn, fixtureBetaID)
	assert.Equal(t, before.content, after.content)
	assert.Equal(t, before.messages[:at], after.messages[:at])
	for table, want := range map[string]int{
		"messages": 4, "tool_calls": 3, "tool_result_events": 3, "usage_messages": 4,
	} {
		var written int
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT count() FROM "+table+
			" WHERE session_id = ? AND push_version = ?", fixtureBetaID, after.published).Scan(&written))
		assert.Equal(t, want, written, table)
	}
	requireMatchesFullPush(t, local, s, conn)

	again, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, again.SessionsPushed)

	// The kept and rewritten rows vouch for the next change too.
	insertLateHookRecord(t, local, at-2)
	res, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 7, res.MessagesPushed)
	requireMatchesFullPush(t, local, s, conn)
}

// Removing messages near the end of a session keeps the rows before them, and
// removes the rows and the tool completion time of those that are gone.
func TestPushKeepsRowsBeforeRemovedMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := longSessionFixture(t)
	msgs, err := local.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	saveLongSession(t, local, slices.Delete(msgs, longSessionMessages-4, longSessionMessages-1))

	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsAppended)
	assert.Equal(t, 1, res.MessagesPushed)
	requireMatchesFullPush(t, local, s, conn)
}

// A corrected message near the end replaces its stored rows, including a tool
// completion time later than the corrected one.
func TestPushReplacesCorrectedToolResultNearEnd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := longSessionFixture(t)
	// Keep the replaced rows stored, so reads have to pass over them.
	_, err := conn.ExecContext(ctx, "SYSTEM STOP MERGES tool_result_events")
	require.NoError(t, err)
	for _, finished := range []int{longSessionMessages + 30, longSessionMessages} {
		msgs, err := local.GetAllMessages(ctx, fixtureBetaID)
		require.NoError(t, err)
		msgs[longSessionMessages-3].ToolCalls[0].ResultEvents[0].Timestamp = longSessionTime(finished)
		saveLongSession(t, local, msgs)
		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 3, res.MessagesPushed)
		requireMatchesFullPush(t, local, s, conn)
	}
}

// A mirror whose session rows predate checkpoints gets no session again and
// still appends to one that grew, which records checkpoints for later changes.
func TestPushUpgradesMirrorWithoutCheckpoints(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, old, conn := longSessionFixture(t)
	for _, table := range []string{"sessions", usageSessionSnapshotTable} {
		_, err := conn.ExecContext(ctx, "ALTER TABLE "+table+" DROP COLUMN agentsview_message_rows_checkpoints")
		require.NoError(t, err)
	}
	s := newTestSync(t, local, old.target, storage.PusherOptions{})
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, res.SessionsPushed, "upgrading sends nothing again")

	growSession(t, local, fixtureBetaID, "after the upgrade", longSessionTime(longSessionMessages))
	res, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.MessagesPushed)

	insertLateHookRecord(t, local, longSessionMessages-2)
	res, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 4, res.MessagesPushed)
	requireMatchesFullPush(t, local, s, conn)
}
