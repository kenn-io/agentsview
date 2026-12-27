//go:build chtest

package clickhouse

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

// A session that only grew keeps its stored message rows; the push writes the
// new message alone and keeps the content version of the rows it kept.
func TestPushAppendsMessagesToGrownSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	store := newTestStore(t, conn, s.target)
	usageCarryPublished := func() bool {
		snapshotCtx, err := store.withPartsSnapshot(ctx)
		require.NoError(t, err)
		return store.usageCarryPublished(snapshotCtx)
	}
	require.True(t, usageCarryPublished())
	before := readPushVersions(t, conn, fixtureBetaID)
	msgs, err := local.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)

	growSession(t, local, fixtureBetaID, "beta second", "2026-01-11T00:10:00.000Z")
	grown, err := local.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.Len(t, grown, 2)
	require.Equal(t, msgs[0].ID, grown[0].ID, "the archive keeps the earlier message's row")

	start := mirrorClock(t, conn)
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsPushed)
	assert.Equal(t, 1, res.SessionsAppended)
	assert.Equal(t, 1, res.MessagesPushed, "only the new message is written")
	// Each DELETE rewrites every part of its table even when it matches
	// nothing, and an append leaves no rows behind.
	dependents := make([]string, 0, len(dependentTables)+1)
	for _, table := range append(slices.Clone(dependentTables), "usage_messages") {
		dependents = append(dependents, "currentDatabase() || '."+table+"'")
	}
	assert.Zero(t, mirrorQueriesSince(t, conn, start,
		"query_kind = 'Delete' AND hasAny(tables, ["+strings.Join(dependents, ", ")+"])"),
		"an append deletes nothing from the dependent tables")

	after := readPushVersions(t, conn, fixtureBetaID)
	assert.Greater(t, after.published, before.published)
	assert.Equal(t, before.content, after.content, "the session keeps the version of its oldest rows")
	assert.Equal(t, []uint64{before.messages[0], after.published}, after.messages)

	var usageRows int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT count() FROM usage_messages m JOIN sessions s ON s.id = m.session_id WHERE s.id = ? AND "+
			chUsageMessageCurrent, fixtureBetaID).Scan(&usageRows))
	assert.Equal(t, 2, usageRows, "usage reads see the kept and the appended message")
	assert.True(t, usageCarryPublished(), "an appended session counts as fully published")

	binding, err := store.SessionSourceBinding(ctx, fixtureBetaID)
	require.NoError(t, err, "kept and appended rows both belong to the published session")
	assert.NotEmpty(t, binding)
	stored, err := store.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	assert.Equal(t, "beta second", stored[1].Content)

	again, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, again.SessionsPushed, "the appended session row records the current fingerprints")
}

// A reread saves the whole transcript but leaves the earlier messages' rows
// alone, so its push writes the new message alone too.
func TestPushAppendsMessagesToRereadSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, _ := changedOnlyFixture(t)
	appendMessage(t, local, fixtureBetaID, "beta second", "2026-01-11T00:10:00.000Z")
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsAppended)
	assert.Equal(t, 1, res.MessagesPushed)
}

// Tool calls, result events, and terminal event snapshots stay readable when
// pushes append to a session whose earlier messages carry them.
func TestPushAppendKeepsToolRowsOfEarlierMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	const finishedAt = "2026-01-10T00:06:00.000Z"
	sess, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	call := db.ToolCall{
		ToolName: "Bash", Category: "Bash", ToolUseID: "finished", InputJSON: `{"command":"make"}`,
		ResultEvents: []db.ToolResultEvent{{
			ToolUseID: "finished", Source: "tool_execution", Status: "completed",
			Content: "build ok", ContentLength: len("build ok"), Timestamp: finishedAt,
		}},
	}
	ran := fixtureMessage(fixtureAlphaID, 2, "assistant", "ran make", "2026-01-10T00:05:00.000Z", call)
	sess.MessageCount, sess.EndedAt, sess.LocalModifiedAt = 3, new(finishedAt), new(finishedAt)
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: *sess, Messages: []db.Message{ran}, DataVersion: 1,
	}})
	require.NoError(t, err)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	before := readPushVersions(t, conn, fixtureAlphaID)

	for i, grown := range []struct{ content, ts string }{
		{"alpha fourth", "2026-01-10T00:10:00.000Z"},
		{"alpha fifth", "2026-01-10T00:20:00.000Z"},
	} {
		growSession(t, local, fixtureAlphaID, grown.content, grown.ts)
		res, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, res.SessionsAppended)
		assert.Equal(t, 1, res.MessagesPushed)

		after := readPushVersions(t, conn, fixtureAlphaID)
		assert.Equal(t, before.content, after.content, "append %d keeps the oldest rows", i+1)
		assert.Equal(t, slices.Concat(before.messages, []uint64{after.published}), after.messages)
		var toolCalls, results int
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT count() FROM tool_calls WHERE session_id = ?", fixtureAlphaID).Scan(&toolCalls))
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT count() FROM tool_result_events WHERE session_id = ?", fixtureAlphaID).Scan(&results))
		assert.Equal(t, 3, toolCalls)
		assert.Equal(t, 2, results)

		var terminalVersion uint64
		var lastTerminal sql.NullTime
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT push_version, last_terminal_at FROM terminal_event_snapshots WHERE session_id = ?", fixtureAlphaID,
		).Scan(&terminalVersion, &lastTerminal))
		assert.Equal(t, after.published, terminalVersion)
		require.True(t, lastTerminal.Valid, "append %d keeps the finished tool call's completion time", i+1)
		assert.Equal(t, time.Date(2026, 1, 10, 0, 6, 0, 0, time.UTC), lastTerminal.Time.UTC())

		store := newTestStore(t, conn, s.target)
		_, err = store.SessionSourceBinding(ctx, fixtureAlphaID)
		require.NoError(t, err)
		before = after
	}
}

// A change to an earlier message rewrites the whole session even when the
// session also grew.
func TestPushRewritesSessionWhenEarlierMessageChanged(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	sess, err := local.GetSessionFull(ctx, fixtureBetaID)
	require.NoError(t, err)
	msgs, err := local.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	msgs[0].Content = "beta first, edited"
	msgs[0].ContentLength = len(msgs[0].Content)
	msgs = append(msgs, fixtureMessage(fixtureBetaID, 1, "assistant", "beta second", "2026-01-11T00:10:00.000Z"))
	sess.MessageCount = len(msgs)
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: *sess, Messages: msgs, DataVersion: 1, ReplaceMessages: true,
	}})
	require.NoError(t, err)

	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, res.SessionsAppended)
	assert.Equal(t, 2, res.MessagesPushed)
	after := readPushVersions(t, conn, fixtureBetaID)
	assert.Equal(t, after.published, after.content)
	assert.Equal(t, []uint64{after.content, after.content}, after.messages)
	var content string
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT content FROM messages WHERE session_id = ? AND ordinal = 0", fixtureBetaID).Scan(&content))
	assert.Equal(t, "beta first, edited", content)
}

// Rows an interrupted push left after the stored messages are not part of the
// session; the next append removes the ones it does not replace.
func TestPushAppendRemovesRowsLeftAfterStoredMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	before := readPushVersions(t, conn, fixtureBetaID)
	// An unpublished push wrote ordinals 1 and 5 before it stopped.
	for _, ordinal := range []int{1, 5} {
		_, err := conn.ExecContext(ctx, `INSERT INTO messages SELECT * REPLACE (
				? AS ordinal, 'left behind' AS content, push_version + 1 AS push_version)
			FROM (SELECT * FROM messages WHERE session_id = ? AND ordinal = 0)`, ordinal, fixtureBetaID)
		require.NoError(t, err)
	}

	growSession(t, local, fixtureBetaID, "beta second", "2026-01-11T00:10:00.000Z")
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsAppended)

	after := readPushVersions(t, conn, fixtureBetaID)
	assert.Equal(t, before.content, after.content)
	rows, err := conn.QueryContext(ctx,
		"SELECT ordinal, content FROM messages WHERE session_id = ? ORDER BY ordinal", fixtureBetaID)
	require.NoError(t, err)
	defer rows.Close()
	var got []string
	for rows.Next() {
		var ordinal int
		var content string
		require.NoError(t, rows.Scan(&ordinal, &content))
		got = append(got, content)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"beta first", "beta second"}, got)
}

// A session pushed while its last message waits on a tool result keeps the
// rows of its earlier messages when the result arrives: the push writes that
// message again with the new ones.
func TestPushAppendRewritesLastStoredMessageWhenItsToolResultArrives(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	original := readPushVersions(t, conn, fixtureBetaID)
	sess, err := local.GetSessionFull(ctx, fixtureBetaID)
	require.NoError(t, err)
	const askedAt, answeredAt = "2026-01-11T00:10:00.000Z", "2026-01-11T00:11:00.000Z"
	call := db.ToolCall{ToolName: "Bash", Category: "Bash", ToolUseID: "late-result", InputJSON: `{"command":"make"}`}
	asked := fixtureMessage(fixtureBetaID, 1, "assistant", "running make", askedAt, call)
	sess.MessageCount, sess.EndedAt, sess.LocalModifiedAt = 2, new(askedAt), new(askedAt)
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: *sess, Messages: []db.Message{asked}, DataVersion: 1}})
	require.NoError(t, err)
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, res.SessionsAppended)
	waiting := readPushVersions(t, conn, fixtureBetaID)

	call.ResultContent, call.ResultContentLength = "build ok", len("build ok")
	answered := fixtureMessage(fixtureBetaID, 1, "assistant", "running make", askedAt, call)
	next := fixtureMessage(fixtureBetaID, 2, "assistant", "make passed", answeredAt)
	sess.MessageCount, sess.EndedAt, sess.LocalModifiedAt = 3, new(answeredAt), new(answeredAt)
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: *sess, Messages: []db.Message{answered, next}, DataVersion: 1, CompleteStoredRows: true,
	}})
	require.NoError(t, err)
	res, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.SessionsAppended)
	assert.Equal(t, 2, res.MessagesPushed, "the waiting message is written again with the new one")

	after := readPushVersions(t, conn, fixtureBetaID)
	assert.Equal(t, original.content, after.content)
	assert.Equal(t, []uint64{waiting.messages[0], after.published, after.published}, after.messages)
	var resultLength int
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT result_content_length FROM tool_calls WHERE session_id = ? AND message_ordinal = 1",
		fixtureBetaID).Scan(&resultLength))
	assert.Equal(t, len("build ok"), resultLength)

	again, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, again.SessionsPushed)
}

// Rows another archive's push of the same session left among the rows an
// append would keep, without publishing a session row, make the push rewrite
// the session, so the transcript holds only this archive's messages and all
// of its tool rows. A rename pushed in between republishes only the session
// row and must not make those rows look published.
func TestPushRewritesSessionWhenKeptRowsAreUnpublished(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		setup  string
		rename bool
	}{
		{
			name: "newer row from another push",
			setup: `INSERT INTO messages SELECT * REPLACE ('other archive' AS content, push_version + 1 AS push_version)
				FROM (SELECT * FROM messages WHERE session_id = ? AND ordinal = 0)`,
		},
		{
			name:  "kept row deleted by another push",
			setup: "DELETE FROM messages WHERE session_id = ? AND ordinal = 0",
		},
		{
			name: "older row exposed after the kept row was deleted",
			setup: `INSERT INTO messages SELECT * REPLACE ('older push' AS content, push_version - 1 AS push_version)
				FROM (SELECT * FROM messages WHERE session_id = ? AND ordinal = 0);
				DELETE FROM messages WHERE session_id = ? AND ordinal = 0 AND content = 'alpha first'`,
		},
		{
			name: "newer row from another push, then a rename",
			setup: `INSERT INTO messages SELECT * REPLACE ('other archive' AS content, push_version + 1 AS push_version)
				FROM (SELECT * FROM messages WHERE session_id = ? AND ordinal = 0)`,
			rename: true,
		},
		{
			name: "tool rows removed by another archive's interrupted session delete",
			setup: `DELETE FROM tool_result_events WHERE session_id = ?;
				DELETE FROM tool_calls WHERE session_id = ?`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, s, conn := changedOnlyFixture(t)
			for stmt := range strings.SplitSeq(tc.setup, ";") {
				_, err := conn.ExecContext(ctx, stmt, fixtureAlphaID)
				require.NoError(t, err)
			}
			if tc.rename {
				title := "Renamed Alpha"
				require.NoError(t, local.RenameSession(ctx, fixtureAlphaID, &title))
				res, err := s.Push(ctx, false, nil)
				require.NoError(t, err)
				require.Equal(t, 1, res.SessionRowsOnly)
			}

			growSession(t, local, fixtureAlphaID, "alpha third", "2026-01-10T00:10:00.000Z")
			res, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Zero(t, res.SessionsAppended)
			assert.Equal(t, 3, res.MessagesPushed)

			store := newTestStore(t, conn, s.target)
			stored, err := store.GetAllMessages(ctx, fixtureAlphaID)
			require.NoError(t, err)
			require.Len(t, stored, 3)
			assert.Equal(t, "alpha first", stored[0].Content)
			assert.Equal(t, "alpha third", stored[2].Content)
			var toolCalls, results int
			require.NoError(t, conn.QueryRowContext(ctx,
				"SELECT count() FROM tool_calls WHERE session_id = ?", fixtureAlphaID).Scan(&toolCalls))
			require.NoError(t, conn.QueryRowContext(ctx,
				"SELECT count() FROM tool_result_events WHERE session_id = ?", fixtureAlphaID).Scan(&results))
			assert.Equal(t, 2, toolCalls)
			assert.Equal(t, 1, results)
		})
	}
}

// Rows another archive's interrupted push left with the same counts stay
// unpublished after this archive renames the session: the rename moves the
// session row's push_version past them but keeps its rows_version.
func TestRenameDoesNotPublishRowsAnotherPushLeft(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	store := newTestStore(t, conn, s.target)
	usageCarryPublished := func() bool {
		snapshotCtx, err := store.withPartsSnapshot(ctx)
		require.NoError(t, err)
		return store.usageCarryPublished(snapshotCtx)
	}
	require.True(t, usageCarryPublished())
	for _, stmt := range []string{
		`INSERT INTO messages SELECT * REPLACE (push_version + 1 AS push_version)
			FROM (SELECT * FROM messages WHERE session_id = ?)`,
		`INSERT INTO tool_calls SELECT * REPLACE (push_version + 1 AS push_version)
			FROM (SELECT * FROM tool_calls WHERE session_id = ?)`,
		`INSERT INTO tool_result_events SELECT * REPLACE (
				'tool_execution' AS source, 'completed' AS status, push_version + 1 AS push_version)
			FROM (SELECT * FROM tool_result_events WHERE session_id = ?)`,
	} {
		_, err := conn.ExecContext(ctx, stmt, fixtureAlphaID)
		require.NoError(t, err)
	}

	title := "Renamed Alpha"
	require.NoError(t, local.RenameSession(ctx, fixtureAlphaID, &title))
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, res.SessionRowsOnly)

	_, err = store.SessionSourceBinding(ctx, fixtureAlphaID)
	require.Error(t, err)
	assert.True(t, store.SessionSourceChanged(err), "the other push's rows are not this session row's evidence")
	assert.False(t, usageCarryPublished(), "the other push's usage rows are not published")
	var lastTerminal sql.NullTime
	require.NoError(t, conn.QueryRowContext(ctx,
		"SELECT last_terminal_at FROM terminal_event_snapshots WHERE session_id = ?", fixtureAlphaID,
	).Scan(&lastTerminal))
	assert.False(t, lastTerminal.Valid, "the other push's finished event does not count")
}

// markSnapshotMessages sets the source_uuid of every usage message in the
// session's stored snapshot to "from mirror", so a later snapshot shows which
// messages it took from the mirror. stale also changes the message rows
// fingerprint the snapshot copies from its session row.
func markSnapshotMessages(t *testing.T, conn *sql.DB, id string, stale bool) {
	t.Helper()
	set := `usage_messages = CAST(arrayMap(m -> tuple(tupleElement(m, 'ordinal'), tupleElement(m, 'role'),
		tupleElement(m, 'timestamp'), tupleElement(m, 'model'), tupleElement(m, 'provider_id'),
		tupleElement(m, 'token_usage'), tupleElement(m, 'claude_message_id'),
		tupleElement(m, 'claude_request_id'), 'from mirror'), usage_messages) AS ` + usageSnapshotMessageType + `)`
	if stale {
		set += ", agentsview_message_rows_fingerprint = 'stale'"
	}
	_, err := conn.ExecContext(t.Context(), "ALTER TABLE "+usageSessionSnapshotTable+" UPDATE "+set+
		" WHERE id = ? SETTINGS mutations_sync = 2", id)
	require.NoError(t, err)
}

// snapshotMessages reads the source_uuid of each usage message in the
// session's current snapshot, by ordinal.
func snapshotMessages(t *testing.T, conn *sql.DB, id string) map[int64]string {
	t.Helper()
	var ordinals []int64
	var uuids []string
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT
			arrayMap(m -> tupleElement(m, 'ordinal'), usage_messages),
			arrayMap(m -> tupleElement(m, 'source_uuid'), usage_messages)
		FROM `+usageSessionSnapshotTable+` WHERE id = ?`, id).Scan(&ordinals, &uuids))
	require.Len(t, uuids, len(ordinals))
	out := make(map[int64]string, len(ordinals))
	for i, ordinal := range ordinals {
		out[ordinal] = uuids[i]
	}
	return out
}

// An appended session's new snapshot takes the usage messages of its kept
// messages from the mirror's snapshot, and the push sends only the rest. A
// stored snapshot that no longer records the kept rows' fingerprint cannot
// vouch for them, so the push sends the whole snapshot.
func TestPushAppendKeepsEarlierUsageInSnapshot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stale bool
		want  map[int64]string
	}{
		{name: "matching snapshot", want: map[int64]string{0: "from mirror", 1: ""}},
		{name: "stale snapshot", stale: true, want: map[int64]string{0: "", 1: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			local, s, conn := changedOnlyFixture(t)
			markSnapshotMessages(t, conn, fixtureBetaID, tc.stale)

			growSession(t, local, fixtureBetaID, "beta second", "2026-01-11T00:10:00.000Z")
			res, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			require.Equal(t, 1, res.SessionsAppended)

			assert.Equal(t, tc.want, snapshotMessages(t, conn, fixtureBetaID))
			var revision, published uint64
			var stored int64
			require.NoError(t, conn.QueryRowContext(ctx, `SELECT s.push_version, s.stored_message_count, p.push_version
				FROM `+usageSessionSnapshotTable+` s JOIN sessions p ON p.id = s.id WHERE s.id = ?`,
				fixtureBetaID).Scan(&revision, &stored, &published))
			assert.Equal(t, published, revision, "the snapshot belongs to the published session row")
			assert.Equal(t, int64(2), stored)
		})
	}
}

// A push that rewrites only the session row keeps every usage message of the
// stored snapshot and takes the session fields from the archive.
func TestPushRowOnlyWriteKeepsSnapshotUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	markSnapshotMessages(t, conn, fixtureAlphaID, false)

	title := "Renamed Alpha"
	require.NoError(t, local.RenameSession(ctx, fixtureAlphaID, &title))
	res, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, res.SessionRowsOnly)

	assert.Equal(t, map[int64]string{0: "from mirror", 1: "from mirror"}, snapshotMessages(t, conn, fixtureAlphaID))
	var name string
	var events int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT display_name, length(usage_events) FROM "+
		usageSessionSnapshotTable+" WHERE id = ?", fixtureAlphaID).Scan(&name, &events))
	assert.Equal(t, title, name)
	assert.Equal(t, 1, events, "the push sends the session's usage events")
}

// A full batch of session IDs checks and deletes rows left behind within
// ClickHouse's default max_query_size, and removes only the rows of the
// sessions it names.
func TestDeleteVanishedRowsFullBatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	conn := s.conn
	messages := func(id string) int {
		t.Helper()
		var n int
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT count() FROM messages WHERE session_id = ? SETTINGS final = 0", id).Scan(&n))
		return n
	}
	require.NotZero(t, messages(fixtureBetaID))
	require.NotZero(t, messages(fixtureAlphaID))

	ids := make([]string, 0, idBatchSize)
	ids = append(ids, fixtureBetaID)
	kept := map[string]int{}
	for i := 1; i < idBatchSize; i++ {
		id := fmt.Sprintf("codex:%08x-1111-4222-8333-%012x", i, i)
		ids = append(ids, id)
		kept[id] = i
	}
	// A version above every stored row leaves no row of the beta session
	// current, so all of its rows count as left behind.
	tables := slices.Concat(dependentTables, []string{"usage_messages"})
	require.NoError(t, s.deleteVanishedRows(ctx, ids, tables, kept, newPushVersion()))
	assert.Zero(t, messages(fixtureBetaID), "the named session's leftover rows are deleted")
	assert.NotZero(t, messages(fixtureAlphaID), "a session the batch does not name keeps its rows")
}
