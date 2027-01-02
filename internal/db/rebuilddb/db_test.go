package rebuilddb

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func TestCopySessionMetadataFrom_PreservesCursorUsageEvents(t *testing.T) {
	t.Run("old source without account columns", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "source.db")
		src := coretest.OpenUnmanaged(t, path, "source")
		event := db.CursorUsageEvent{OccurredAt: "2026-07-28T10:00:00Z", Model: "a"}
		require.NoError(t, usagedb.New(src).InsertCursorUsageEvents(ctx, []db.CursorUsageEvent{event}))
		require.NoError(t, src.Close())
		raw, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		_, err = raw.ExecContext(ctx, `DROP INDEX idx_cursor_usage_events_account_time; ALTER TABLE cursor_usage_events DROP COLUMN account_user_id; ALTER TABLE cursor_usage_events DROP COLUMN account_polled_at; ALTER TABLE cursor_usage_events DROP COLUMN conversation_id; DROP TABLE cursor_account_polls`)
		require.NoError(t, err)
		require.NoError(t, raw.Close())
		dst := testDB(t)
		require.NoError(t, dst.CopySessionMetadataFrom(ctx, path))
		var account, polled, conversation string
		require.NoError(t, dst.Reader().QueryRowContext(ctx, `SELECT account_user_id, account_polled_at, conversation_id FROM cursor_usage_events WHERE dedup_key=?`, db.CursorUsageEventDedupKey(event)).Scan(&account, &polled, &conversation))
		assert.Empty(t, account)
		assert.Empty(t, polled)
		assert.Empty(t, conversation)
	})

	dir := t.TempDir()
	ctx := t.Context()

	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	events := []db.CursorUsageEvent{
		{
			ConversationID:   "conversation-a",
			OccurredAt:       "2026-05-14T10:05:00Z",
			Model:            "claude-4.6-opus-high-thinking",
			Kind:             "USAGE_EVENT_KIND_USAGE_BASED",
			InputTokens:      1234,
			OutputTokens:     567,
			CacheWriteTokens: 12,
			CacheReadTokens:  34,
			Charged:          money.MustParseDollars("0.1566"),
			CursorTokenFee:   money.MustParseDollars("0.0332"),
			UserID:           "152683922",
			UserEmail:        "member@example.com",
		},
		{
			OccurredAt:     "2026-05-15T11:15:00Z",
			Model:          "gpt-5",
			Kind:           "USAGE_EVENT_KIND_USAGE_BASED",
			InputTokens:    80,
			OutputTokens:   20,
			Charged:        money.MustParseDollars("0.0125"),
			CursorTokenFee: money.MustParseDollars("0.005"),
			UserID:         "777",
			UserEmail:      "next@example.com",
			IsHeadless:     true,
		},
		{
			Agent: "grok", OccurredAt: "2026-11-04T13:00:00Z",
			InputTokens: 12, DedupKey: "xai:item-a",
		},
	}
	srcDBUsage := usagedb.New(srcDB)
	require.NoError(t, srcDBUsage.InsertCursorUsageEvents(ctx, events), "InsertCursorUsageEvents src")
	stamp := time.Date(2026, 5, 16, 0, 0, 0, 0, time.UTC)
	require.NoError(t, srcDBUsage.RecordCursorAccountPoll(ctx, map[string][]string{"12": {db.CursorUsageEventDedupKey(events[0])}}, stamp, []usagedb.CursorAccountHour{{UserID: "12", Start: time.Date(2026, 5, 14, 10, 0, 0, 0, time.UTC)}}))
	wantFingerprint, err := srcDBUsage.CursorUsageEventFingerprint(ctx)
	require.NoError(t, err, "CursorUsageEventFingerprint src")
	require.NoError(t, srcDB.CloseConnections(ctx), "CloseConnections src")
	defer srcDB.Close()

	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	dstDBUsage := usagedb.New(dstDB.DB)
	require.NoError(t, dstDBUsage.InsertCursorUsageEvents(ctx, []db.CursorUsageEvent{{
		OccurredAt: "2026-01-01T00:00:00Z",
		Model:      "stale-model",
		Kind:       "USAGE_EVENT_KIND_USAGE_BASED",
		Charged:    money.MustParseDollars("0.99"),
	}}), "InsertCursorUsageEvents dst")

	require.NoError(t, dstDB.CopySessionMetadataFrom(t.Context(), srcPath), "CopySessionMetadataFrom")

	gotEvents, err := dstDBUsage.GetCursorUsageEvents(ctx, 0)
	require.NoError(t, err, "GetCursorUsageEvents")
	require.Len(t, gotEvents, 3, "account usage events")
	gotFingerprint, err := dstDBUsage.CursorUsageEventFingerprint(ctx)
	require.NoError(t, err, "CursorUsageEventFingerprint dst")
	assert.Equal(t, wantFingerprint, gotFingerprint,
		"final metadata copy should preserve cursor usage rows verbatim")
	var account, polled string
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx, `SELECT account_user_id, account_polled_at FROM cursor_usage_events WHERE dedup_key=?`, db.CursorUsageEventDedupKey(events[0])).Scan(&account, &polled))
	var conversation string
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx, `SELECT conversation_id FROM cursor_usage_events WHERE dedup_key=?`, db.CursorUsageEventDedupKey(events[0])).Scan(&conversation))
	assert.Equal(t, "conversation-a", conversation)
	assert.Equal(t, "12", account)
	assert.Equal(t, "2026-05-16T00:00:00.000000Z", polled)
	require.NoError(t, dstDB.Reader().QueryRowContext(ctx, `SELECT account_user_id, polled_at FROM cursor_account_polls`).Scan(&account, &polled))
	assert.Equal(t, "12", account)
	assert.Equal(t, "2026-05-16T00:00:00.000000Z", polled)
}

func TestCopyOrphanedDataFrom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Source (old) DB with two sessions: s1 and s2.
	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj", func(s *db.Session) {
		s.Agent = "claude"
	})
	coretest.InsertSession(t, srcDB, "s2", "proj", func(s *db.Session) {
		s.Agent = "codex"
	})
	coretest.InsertMessages(t, srcDB,
		coretest.UserMsg("s1", 0, "hello from s1"),
		coretest.AsstMsg("s1", 1, "reply from s1"),
		coretest.UserMsg("s2", 0, "hello from s2"),
	)
	_, err := srcDB.Writer().Exec(t.Context(),
		`UPDATE sessions SET transcript_revision = '7' WHERE id = 's2'`,
	)
	coretest.RequireNoError(t, err, "set orphan transcript revision")
	// Insert tool_calls for s1 via raw SQL since
	// insertToolCallsTx is unexported.
	_, err = srcDB.Writer().Exec(t.Context(), `
		INSERT INTO tool_calls
			(message_id, session_id, tool_name, category)
		SELECT id, session_id, 'Read', 'file'
		FROM messages
		WHERE session_id = 's1' AND ordinal = 1`,
	)
	coretest.RequireNoError(t, err, "insert tool_call")
	srcDB.Close()

	// Destination (new) DB: only has s1 (re-synced from
	// file). s2 is orphaned (file gone).
	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	coretest.InsertSession(t, dstDB.DB, "s1", "proj", func(s *db.Session) {
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, dstDB.DB,
		coretest.UserMsg("s1", 0, "hello from s1"),
		coretest.AsstMsg("s1", 1, "reply from s1"),
	)

	// Copy orphaned data from source.
	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	coretest.RequireNoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 1, count, "expected 1 orphaned session, got")

	// s2 should now exist in dst.
	s, err := dstDB.GetSession(
		t.Context(), "s2",
	)
	coretest.RequireNoError(t, err, "GetSession s2")
	require.NotNil(t, s, "orphaned session s2 not found in dst")
	assert.Equal(t, "codex", s.Agent, "s2 agent")
	require.NotNil(t, s.TranscriptRevision)
	assert.Equal(t, "7", *s.TranscriptRevision)

	// s2 messages should be copied.
	ctx := t.Context()
	msgs, err := dstDB.GetMessages(ctx, "s2", 0, 100, true)
	coretest.RequireNoError(t, err, "GetMessages s2")
	require.Len(t, msgs, 1, "expected 1 message for s2, got")
	assert.Equal(t, "hello from s2", msgs[0].Content, "s2 message content")

	// s1 should still exist and not be duplicated.
	s1msgs, err := dstDB.GetMessages(ctx, "s1", 0, 100, true)
	coretest.RequireNoError(t, err, "GetMessages s1")
	require.Len(t, s1msgs, 2, "expected 2 messages for s1, got")

	// Tool calls for s1 should NOT be copied (s1 exists in
	// dst, so it's not orphaned). Only verify s2's tool_calls
	// aren't present (s2 had no tool_calls on ordinal 0).
	var tcCount int
	err = dstDB.Reader().QueryRow(ctx,
		"SELECT count(*) FROM tool_calls "+
			"WHERE session_id = 's2'",
	).Scan(&tcCount)
	coretest.RequireNoError(t, err, "count s2 tool_calls")
	assert.Equal(t, 0, tcCount,
		"expected 0 tool_calls for s2, got %d", tcCount)
}

func TestCopyOrphanedDataFrom_DuplicateSourceUUIDKeepsOnePin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "orphan", "proj")
	coretest.InsertMessages(t, srcDB,
		db.Message{
			SessionID: "orphan", Ordinal: 0, Role: "user",
			Content: "pinned", ContentLength: 6,
			SourceUUID: "duplicate",
		},
		db.Message{
			SessionID: "orphan", Ordinal: 1, Role: "assistant",
			Content: "not pinned", ContentLength: 10,
			SourceUUID: "duplicate",
		},
	)
	var pinnedMessageID int64
	require.NoError(t, srcDB.Reader().QueryRow(ctx, `
		SELECT id FROM messages
		WHERE session_id = 'orphan' AND ordinal = 0`,
	).Scan(&pinnedMessageID), "resolve pinned source message")
	_, err := annotationdb.New(srcDB).PinMessage(ctx, "orphan", pinnedMessageID, nil)
	require.NoError(t, err, "pin source message")
	require.NoError(t, srcDB.Close(), "close source database")

	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	copied, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 1, copied, "copied orphaned sessions")

	pins, err := annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "orphan", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1,
		"a duplicated source UUID must not duplicate the source pin")
	assert.Equal(t, 0, pins[0].Ordinal, "pin stays on its copied ordinal")
}

// TestCopyOrphanedDataFrom_SkipsStaleCodexForkRows covers the
// DataVersion 40 upgrade path (#643): a pre-fix DB stored a forked
// Codex rollout under the replayed parent's id with double-counted
// totals. After the fresh sync reparses the same file under the
// fork's own id, the stale parent-ID row must not be resurrected as
// an orphan — but genuine Codex orphans (file gone) and SQLite-backed
// agents that share a file_path across sessions must still be copied.
func TestCopyOrphanedDataFrom_SkipsStaleCodexForkRows(t *testing.T) {
	t.Parallel()
	const forkID = "codex:22222222-2222-4222-8222-222222222222"
	dir := t.TempDir()
	forkFile := filepath.Join(dir, "rollout-2026-06-12T10-00-00-"+forkID[len("codex:"):]+".jsonl")
	goneFile := filepath.Join(dir, "gone.jsonl")
	sharedDB := filepath.Join(dir, "chats.db")

	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	// Stale pre-fix row: the fork file stored under the parent's id.
	coretest.InsertSession(t, srcDB, "codex:parent-1", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.FilePath = &forkFile
	})
	// Genuine Codex orphan: its file no longer exists.
	coretest.InsertSession(t, srcDB, "codex:gone-1", "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.FilePath = &goneFile
	})
	// SQLite-backed agent: many sessions share one file_path. An id
	// missing from the fresh parse is an evicted chat, not a stale
	// duplicate, and must survive as an orphan.
	coretest.InsertSession(t, srcDB, "piebald:old-chat", "proj", func(s *db.Session) {
		s.Agent = "piebald"
		s.FilePath = &sharedDB
	})
	srcDB.Close()

	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	// The fork file reparsed under the fork's own id.
	coretest.InsertSession(t, dstDB.DB, forkID, "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.FilePath = &forkFile
	})
	coretest.InsertSession(t, dstDB.DB, "piebald:new-chat", "proj", func(s *db.Session) {
		s.Agent = "piebald"
		s.FilePath = &sharedDB
	})

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyOrphanedDataFrom")
	assert.Equal(t, 2, count, "gone-1 and old-chat are the only orphans")

	ctx := t.Context()
	stale, err := dstDB.GetSession(ctx, "codex:parent-1")
	require.NoError(t, err, "GetSession codex:parent-1")
	assert.Nil(t, stale,
		"stale parent-ID row for a reparsed fork file must not be copied")

	gone, err := dstDB.GetSession(ctx, "codex:gone-1")
	require.NoError(t, err, "GetSession codex:gone-1")
	assert.NotNil(t, gone, "genuine codex orphan must be copied")

	evicted, err := dstDB.GetSession(ctx, "piebald:old-chat")
	require.NoError(t, err, "GetSession piebald:old-chat")
	assert.NotNil(t, evicted,
		"evicted chat sharing a file_path must be copied")
}

func TestCopyOrphanedDataFrom_NoOrphans(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	srcDB.Close()

	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	coretest.InsertSession(t, dstDB.DB, "s1", "proj")

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	coretest.RequireNoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 0, count,
		"expected 0 orphaned sessions, got %d", count)
}

func TestCopyOrphanedDataFromReconcilesTranscriptRevisions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	ids := []string{
		"unchanged", "changed", "tool-changed",
		"compact-changed", "subtype-changed",
		"usage-changed", "claude-identity-changed", "source-identity-changed",
	}
	for _, id := range ids {
		coretest.InsertSession(t, srcDB, id, "proj")
	}
	coretest.InsertMessages(t, srcDB,
		coretest.UserMsg("unchanged", 0, "same"),
		coretest.UserMsg("changed", 0, "old content"),
		coretest.AsstMsg("tool-changed", 0, "tool"),
		coretest.UserMsg("compact-changed", 0, "boundary"),
		coretest.UserMsg("subtype-changed", 0, "system event"),
		coretest.AsstMsg("usage-changed", 0, "same response"),
		coretest.AsstMsg("claude-identity-changed", 0, "same response"),
		coretest.AsstMsg("source-identity-changed", 0, "same response"),
	)
	_, err := srcDB.Writer().Exec(t.Context(), `
		UPDATE messages SET is_system = 1
		WHERE session_id = 'subtype-changed'`)
	coretest.RequireNoError(t, err, "mark source system message")
	_, err = srcDB.Writer().Exec(t.Context(), `
		UPDATE messages SET token_usage = '{"input_tokens":10}'
		WHERE session_id = 'usage-changed';
		UPDATE messages
		SET claude_message_id = 'msg-old', claude_request_id = 'req-old'
		WHERE session_id = 'claude-identity-changed';
		UPDATE messages SET source_uuid = 'source-old'
		WHERE session_id = 'source-identity-changed'`)
	coretest.RequireNoError(t, err, "seed source usage identities")
	_, err = srcDB.Writer().Exec(t.Context(), `
		INSERT INTO tool_calls
			(message_id, session_id, tool_name, category, input_json, call_index)
		SELECT id, session_id, 'Read', 'file', '{"path":"old"}', 0
		FROM messages WHERE session_id = 'tool-changed'`)
	coretest.RequireNoError(t, err, "insert source tool call")
	_, err = srcDB.Writer().Exec(t.Context(),
		`UPDATE sessions SET transcript_revision = '7'`,
	)
	coretest.RequireNoError(t, err, "set source transcript revisions")
	coretest.RequireNoError(t, srcDB.Close(), "close source")

	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	for _, id := range ids {
		coretest.InsertSession(t, dstDB.DB, id, "proj")
	}
	coretest.InsertMessages(t, dstDB.DB,
		coretest.UserMsg("unchanged", 0, "same"),
		coretest.UserMsg("changed", 0, "new content"),
		coretest.AsstMsg("tool-changed", 0, "tool"),
		coretest.UserMsg("compact-changed", 0, "boundary"),
		coretest.UserMsg("subtype-changed", 0, "system event"),
		coretest.AsstMsg("usage-changed", 0, "same response"),
		coretest.AsstMsg("claude-identity-changed", 0, "same response"),
		coretest.AsstMsg("source-identity-changed", 0, "same response"),
	)
	_, err = dstDB.Writer().Exec(t.Context(), `
		UPDATE messages
		SET is_compact_boundary = 1
		WHERE session_id = 'compact-changed';
		UPDATE messages
		SET is_system = 1, source_subtype = 'resume'
		WHERE session_id = 'subtype-changed';
		UPDATE messages SET token_usage = '{"input_tokens":20}'
		WHERE session_id = 'usage-changed';
		UPDATE messages
		SET claude_message_id = 'msg-new', claude_request_id = 'req-new'
		WHERE session_id = 'claude-identity-changed';
		UPDATE messages SET source_uuid = 'source-new'
		WHERE session_id = 'source-identity-changed'`)
	coretest.RequireNoError(t, err, "change destination display fields")
	_, err = dstDB.Writer().Exec(t.Context(), `
		INSERT INTO tool_calls
			(message_id, session_id, tool_name, category, input_json, call_index)
		SELECT id, session_id, 'Read', 'file', '{"path":"new"}', 0
		FROM messages WHERE session_id = 'tool-changed'`)
	coretest.RequireNoError(t, err, "insert destination tool call")
	name := "metadata-only rename"
	coretest.RequireNoError(t, dstDB.RenameSession(t.Context(), "unchanged", &name), "rename session")

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	coretest.RequireNoError(t, err, "CopyOrphanedDataFrom")
	assert.Zero(t, count)

	unchanged, err := dstDB.GetSession(t.Context(), "unchanged")
	coretest.RequireNoError(t, err, "GetSession unchanged")
	require.NotNil(t, unchanged)
	require.NotNil(t, unchanged.TranscriptRevision)
	assert.Equal(t, "7", *unchanged.TranscriptRevision)

	changed, err := dstDB.GetSession(t.Context(), "changed")
	coretest.RequireNoError(t, err, "GetSession changed")
	require.NotNil(t, changed)
	require.NotNil(t, changed.TranscriptRevision)
	assert.Equal(t, "8", *changed.TranscriptRevision)

	toolChanged, err := dstDB.GetSession(t.Context(), "tool-changed")
	coretest.RequireNoError(t, err, "GetSession tool-changed")
	require.NotNil(t, toolChanged)
	require.NotNil(t, toolChanged.TranscriptRevision)
	assert.Equal(t, "8", *toolChanged.TranscriptRevision)

	for _, id := range []string{
		"compact-changed", "subtype-changed", "usage-changed",
		"claude-identity-changed", "source-identity-changed",
	} {
		session, err := dstDB.GetSession(t.Context(), id)
		coretest.RequireNoError(t, err, "GetSession "+id)
		require.NotNil(t, session)
		require.NotNil(t, session.TranscriptRevision)
		assert.Equal(t, "8", *session.TranscriptRevision, id)
	}
}

func TestCopyOrphanedDataFrom_PreservesCopiedDetails(t *testing.T) {
	dir := t.TempDir()

	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")

	coretest.InsertSession(t, srcDB, "tool-call", "proj")
	coretest.InsertMessages(t, srcDB,
		coretest.UserMsg("tool-call", 0, "hello"),
		coretest.AsstMsg("tool-call", 1, "used a tool"),
	)
	_, err := srcDB.Writer().Exec(t.Context(), `
		INSERT INTO tool_calls
			(message_id, session_id, tool_name, category,
			 tool_use_id)
		SELECT id, session_id, 'Bash', 'command',
			'tu_123'
		FROM messages
		WHERE session_id = 'tool-call' AND ordinal = 1`,
	)
	coretest.RequireNoError(t, err, "insert tool_call")

	coretest.InsertSession(t, srcDB, "tool-result", "proj")
	coretest.InsertMessages(t, srcDB,
		coretest.UserMsg("tool-result", 0, "hello"),
		coretest.AsstMsg("tool-result", 1, "waited on child"),
	)
	_, err = srcDB.Writer().Exec(t.Context(), `
		INSERT INTO tool_calls
			(message_id, session_id, tool_name, category,
			 tool_use_id, result_content_length, result_content)
		SELECT id, session_id, 'wait', 'Other',
			'call_wait', 23, 'Finished successfully'
		FROM messages
		WHERE session_id = 'tool-result' AND ordinal = 1`,
	)
	coretest.RequireNoError(t, err, "insert tool_call")
	_, err = srcDB.Writer().Exec(t.Context(), `
		INSERT INTO tool_result_events
			(session_id, tool_call_message_ordinal, call_index,
			 tool_use_id, agent_id, subagent_session_id,
			 source, status, content, content_length,
			 timestamp, event_index)
		VALUES
			('tool-result', 1, 0, 'call_wait', 'agent-1', 'codex:agent-1',
			 'wait_output', 'completed', 'Finished successfully',
			 23, '2026-03-27T18:00:00Z', 0)`,
	)
	coretest.RequireNoError(t, err, "insert tool_result_event")

	coretest.InsertSession(t, srcDB, "system", "proj")
	systemMsg := coretest.UserMsg("system", 0, "system init")
	systemMsg.IsSystem = true
	coretest.InsertMessages(t, srcDB, systemMsg, coretest.AsstMsg("system", 1, "reply"))

	coretest.InsertSession(t, srcDB, "token", "proj", func(s *db.Session) {
		s.TotalOutputTokens = 5000
		s.PeakContextTokens = 120000
		s.HasTotalOutputTokens = true
		s.HasPeakContextTokens = true
	})
	tokenMsg := coretest.AsstMsg("token", 0, "response")
	tokenMsg.Model = "claude-opus-4-20250514"
	tokenMsg.TokenUsage = jsontext.Value(`{"output_tokens":500}`)
	tokenMsg.ContextTokens = 80000
	tokenMsg.OutputTokens = 500
	tokenMsg.HasContextTokens = true
	tokenMsg.HasOutputTokens = true
	coretest.InsertMessages(t, srcDB, tokenMsg)

	coretest.InsertSession(t, srcDB, "named", "proj", func(s *db.Session) {
		s.SessionName = coretest.Ptr("Agent Generated Name")
		s.AgentLabel = "Claude Triage"
		s.Entrypoint = "sdk-cli"
	})
	coretest.InsertMessages(t, srcDB, coretest.UserMsg("named", 0, "hello"))

	coretest.InsertSession(t, srcDB, "file-call", "proj")
	coretest.InsertMessages(t, srcDB,
		coretest.UserMsg("file-call", 0, "hello"),
		coretest.AsstMsg("file-call", 1, "used a tool"),
	)
	_, err = srcDB.Writer().Exec(t.Context(), `
		INSERT INTO tool_calls
			(message_id, session_id, tool_name, category,
			 tool_use_id, input_json, file_path, call_index)
		SELECT id, session_id, 'Edit', 'Edit',
			'tu_fp1', '{"file_path":"/repo/main.go"}', '/repo/main.go', 0
		FROM messages
		WHERE session_id = 'file-call' AND ordinal = 1
		UNION ALL
		SELECT id, session_id, 'list_directory', 'Read',
			'tu_fp2', '{"dir_path":"src"}', NULL, NULL
		FROM messages
		WHERE session_id = 'file-call' AND ordinal = 1`)
	require.NoError(t, err, "insert file path tool_call")
	require.NoError(t, srcDB.Close(), "Close src")

	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	coretest.RequireNoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 6, count, "expected orphaned session count")

	ctx := t.Context()

	t.Run("tool call message mapping", func(t *testing.T) {
		var toolName, toolUseID string
		var msgID int
		err := dstDB.Reader().QueryRow(ctx, `
			SELECT tc.message_id, tc.tool_name, tc.tool_use_id
			FROM tool_calls tc
			WHERE tc.session_id = 'tool-call'`,
		).Scan(&msgID, &toolName, &toolUseID)
		coretest.RequireNoError(t, err, "query tool_call")
		assert.Equal(t, "Bash", toolName, "tool_name")
		assert.Equal(t, "tu_123", toolUseID, "tool_use_id")

		var ordinal int
		err = dstDB.Reader().QueryRow(ctx,
			"SELECT ordinal FROM messages WHERE id = ?", msgID,
		).Scan(&ordinal)
		coretest.RequireNoError(t, err, "verify FK")
		assert.Equal(t, 1, ordinal, "tool_call message ordinal")
	})

	t.Run("tool result events", func(t *testing.T) {
		msgs, err := dstDB.GetAllMessages(ctx, "tool-result")
		coretest.RequireNoError(t, err, "GetAllMessages")
		require.Len(t, msgs, 2, "messages len =")
		require.Len(t, msgs[1].ToolCalls, 1, "tool calls len =")
		tc := msgs[1].ToolCalls[0]
		require.Equal(t, "Finished successfully", tc.ResultContent,
			"result_content")
		require.Len(t, tc.ResultEvents, 1, "result events len =")
		require.Equal(t, "wait_output", tc.ResultEvents[0].Source,
			"event source")
		require.Equal(t, "codex:agent-1",
			tc.ResultEvents[0].SubagentSessionID, "subagent_session_id")
	})

	t.Run("system flags", func(t *testing.T) {
		msgs, err := dstDB.GetMessages(ctx, "system", 0, 100, true)
		coretest.RequireNoError(t, err, "GetMessages")
		require.Len(t, msgs, 2, "expected 2 messages")
		assert.True(t, msgs[0].IsSystem, "ordinal 0: is_system should be true")
		assert.False(t, msgs[1].IsSystem, "ordinal 1: is_system should be false")
	})

	t.Run("token metadata", func(t *testing.T) {
		s, err := dstDB.GetSession(ctx, "token")
		coretest.RequireNoError(t, err, "GetSession token")
		require.NotNil(t, s, "orphaned session token not found")
		assert.Equal(t, 5000, s.TotalOutputTokens, "TotalOutputTokens")
		assert.Equal(t, 120000, s.PeakContextTokens, "PeakContextTokens")
		assert.True(t, s.HasTotalOutputTokens, "HasTotalOutputTokens should be true")
		assert.True(t, s.HasPeakContextTokens, "HasPeakContextTokens should be true")

		msgs, err := dstDB.GetMessages(ctx, "token", 0, 100, true)
		coretest.RequireNoError(t, err, "GetMessages token")
		require.Len(t, msgs, 1, "expected 1 message")
		m := msgs[0]
		assert.Equal(t, "claude-opus-4-20250514", m.Model, "Model")
		assert.Equal(t, 80000, m.ContextTokens, "ContextTokens")
		assert.Equal(t, 500, m.OutputTokens, "OutputTokens")
		assert.True(t, m.HasContextTokens, "HasContextTokens should be true")
		assert.True(t, m.HasOutputTokens, "HasOutputTokens should be true")
		assert.NotEmpty(t, m.TokenUsage, "TokenUsage should be preserved")
	})

	t.Run("session identity metadata", func(t *testing.T) {
		s, err := dstDB.GetSession(ctx, "named")
		coretest.RequireNoError(t, err, "GetSession named")
		require.NotNil(t, s, "orphaned session named not found")
		assert.Equal(t, "Claude Triage", s.AgentLabel, "AgentLabel")
		assert.Equal(t, "sdk-cli", s.Entrypoint, "Entrypoint")
	})

	t.Run("session name", func(t *testing.T) {
		s, err := dstDB.GetSession(ctx, "named")
		coretest.RequireNoError(t, err, "GetSession named")
		require.NotNil(t, s, "orphaned session named not found in dst")
		require.NotNil(t, s.DisplayName,
			"DisplayName should be populated via COALESCE")
		assert.Equal(t, "Agent Generated Name", *s.DisplayName,
			"DisplayName via COALESCE(display_name, session_name)")
	})

	t.Run("tool call file path and call index", func(t *testing.T) {
		var fp sql.NullString
		var ci int
		require.NoError(t, dstDB.Reader().QueryRow(ctx, `
			SELECT file_path, call_index FROM tool_calls
			WHERE session_id = 'file-call' AND tool_use_id = 'tu_fp1'`,
		).Scan(&fp, &ci))
		assert.True(t, fp.Valid, "file_path should be non-NULL after copy")
		assert.Equal(t, "/repo/main.go", fp.String, "file_path value")
		assert.Equal(t, 0, ci, "call_index value")

		require.NoError(t, dstDB.Reader().QueryRow(ctx, `
			SELECT file_path, call_index FROM tool_calls
			WHERE session_id = 'file-call' AND tool_use_id = 'tu_fp2'`,
		).Scan(&fp, &ci))
		assert.Equal(t, "src", fp.String)
		assert.Equal(t, 1, ci, "missing index follows the first call in the message")
	})
}

func TestCopyTrashedDataFromPreservesPins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	coretest.InsertMessages(t, srcDB,
		coretest.UserMsg("s1", 0, "keep this pinned"),
		coretest.AsstMsg("s1", 1, "reply"),
	)
	srcMsgs, err := srcDB.GetAllMessages(ctx, "s1")
	coretest.RequireNoError(t, err, "GetAllMessages src")
	note := "important"
	pinID, err := annotationdb.New(srcDB).PinMessage(ctx, "s1", srcMsgs[0].ID, &note)
	require.NoError(t, err, "PinMessage src: id=%d", pinID)
	require.NotZero(t, pinID, "PinMessage src returned id=0")
	coretest.RequireNoError(t, srcDB.SoftDeleteSession(ctx, "s1"), "SoftDelete src")
	srcDB.Close()

	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	count, err := dstDB.CopyTrashedDataFrom(t.Context(), srcPath)
	coretest.RequireNoError(t, err, "CopyTrashedDataFrom")
	require.Len(t, count, 1, "copied trashed sessions")

	pins, err := annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s1", "")
	coretest.RequireNoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "pins copied =")
	require.Equal(t, 0, pins[0].Ordinal, "pin ordinal")
	require.NotNil(t, pins[0].Note, "pin note nil")
	require.Equal(t, note, *pins[0].Note, "pin note")

	var messageContent string
	coretest.RequireNoError(t, dstDB.Reader().QueryRow(ctx,
		"SELECT content FROM messages WHERE id = ?",
		pins[0].MessageID,
	).Scan(&messageContent), "query pinned message")
	require.Equal(t, "keep this pinned", messageContent, "pinned content")
}

func TestCopyOrphanedDataFrom_AtomicOnFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create source DB with a session and messages.
	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	coretest.InsertMessages(t, srcDB, coretest.UserMsg("s1", 0, "hello"))
	srcDB.Close()

	// Corrupt source: drop the messages table so the
	// message-copy step fails.
	raw, err := sql.Open("sqlite3", srcPath)
	coretest.RequireNoError(t, err, "raw open")
	_, err = raw.ExecContext(t.Context(), "PRAGMA foreign_keys = OFF")
	coretest.RequireNoError(t, err, "disable fk")
	_, err = raw.ExecContext(t.Context(), "DROP TABLE messages")
	coretest.RequireNoError(t, err, "drop messages")
	raw.Close()

	// Empty destination.
	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	// CopyOrphanedDataFrom should fail on the message
	// copy step.
	_, err = dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.Error(t, err, "expected error from corrupted source")

	// The session insert must have been rolled back — no
	// partial data in the destination.
	page, err := listingdb.New(dstDB.DB).ListSessions(
		t.Context(),
		db.SessionFilter{Limit: 100},
	)
	coretest.RequireNoError(t, err, "list sessions")
	require.Empty(t, page.Sessions,
		"expected 0 sessions after failed copy, got %d",
		len(page.Sessions))
}

func TestCopyOrphanedDataFrom_LegacyNoIsSystem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Source DB with is_system column removed to simulate
	// a legacy database.
	srcPath := filepath.Join(dir, "old.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	coretest.InsertMessages(t, srcDB, coretest.UserMsg("s1", 0, "hello"))
	srcDB.Close()

	// Drop is_system via raw SQL to simulate legacy schema.
	raw, err := sql.Open("sqlite3", srcPath)
	coretest.RequireNoError(t, err, "raw open")
	// SQLite doesn't support DROP COLUMN before 3.35;
	// recreate the table without is_system.
	_, err = raw.ExecContext(t.Context(), `
		DROP TABLE IF EXISTS session_frustration_markers;
		DROP VIEW IF EXISTS message_search_content;
		DROP VIEW IF EXISTS message_trigram_source;
		DROP TRIGGER IF EXISTS conversation_usage_key_insert;
		DROP TRIGGER IF EXISTS conversation_usage_key_move;
		DROP TRIGGER IF EXISTS tool_call_files_insert;
		DROP TRIGGER IF EXISTS tool_call_files_update;
		CREATE TABLE messages_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			ordinal INTEGER NOT NULL,
			role TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			timestamp TEXT NOT NULL DEFAULT '',
			has_thinking INTEGER NOT NULL DEFAULT 0,
			has_tool_use INTEGER NOT NULL DEFAULT 0,
			content_length INTEGER NOT NULL DEFAULT 0
		)`)
	coretest.RequireNoError(t, err, "create messages_new")
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO messages_new
			(id, session_id, ordinal, role, content,
			 timestamp, has_thinking, has_tool_use,
			 content_length)
		SELECT id, session_id, ordinal, role, content,
			timestamp, has_thinking, has_tool_use,
			content_length
		FROM messages`)
	coretest.RequireNoError(t, err, "copy to messages_new")
	_, err = raw.ExecContext(t.Context(), "DROP TABLE messages")
	coretest.RequireNoError(t, err, "drop messages")
	_, err = raw.ExecContext(t.Context(),
		"ALTER TABLE messages_new RENAME TO messages",
	)
	coretest.RequireNoError(t, err, "rename messages_new")
	raw.Close()

	// Empty destination (has is_system column).
	dstPath := filepath.Join(dir, "new.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	coretest.RequireNoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 1, count, "expected 1 orphaned, got")

	// Message should be copied with is_system defaulting to
	// false.
	msgs, err := dstDB.GetMessages(
		t.Context(), "s1", 0, 100, true,
	)
	coretest.RequireNoError(t, err, "GetMessages")
	require.Len(t, msgs, 1, "expected 1 message")
	assert.False(t, msgs[0].IsSystem, "is_system should default to false")
}

func TestCopyExcludedSessionsFrom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Source DB with excluded sessions.
	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")

	coretest.InsertSession(t, srcDB, "s1", "p")
	coretest.RequireNoError(t, srcDB.DeleteSession(t.Context(), "s1"), "DeleteSession")
	require.True(t, srcDB.IsSessionExcluded(t.Context(), "s1"),
		"s1 should be excluded in src")
	srcDB.Close()

	// Destination DB (empty, simulates fresh resync DB).
	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	// Copy excluded sessions.
	err := dstDB.CopyExcludedSessionsFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyExcludedSessionsFrom")

	// s1 should be excluded in destination.
	assert.True(t, dstDB.IsSessionExcluded(t.Context(), "s1"),
		"s1 should be excluded in dst after copy")

	// Upserting s1 should be rejected.
	err = dstDB.UpsertSession(t.Context(), db.Session{
		ID: "s1", Project: "p", Machine: "m", Agent: "claude",
	})
	assert.ErrorIs(t, err, db.ErrSessionExcluded,
		"UpsertSession = %v, want ErrSessionExcluded", err)
}

// TestCopyOrphanedDataFromClearsCopiedSelfParent covers an archive rebuild
// whose source predates the self-edge guard: the fresh archive has already
// run its one-time self-parent repair, so the copy itself must clear the
// self-parented rows it brings over.
func TestCopyOrphanedDataFromClearsCopiedSelfParent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "child", "p")
	coretest.InsertMessages(t, srcDB, coretest.SpawnEdgeTo("child", "child", "legacy self spawn"))
	coretest.InsertSession(t, srcDB, "path-derived", "p", func(s *db.Session) {
		s.ParentSessionID = coretest.Ptr("main")
		s.RelationshipType = "subagent"
	})
	coretest.InsertSession(t, srcDB, "kept", "p", func(s *db.Session) {
		s.ParentSessionID = coretest.Ptr("real")
		s.RelationshipType = "subagent"
	})
	coretest.ForceSelfParent(t, srcDB, "child")
	coretest.ForceSelfParent(t, srcDB, "path-derived")
	require.NoError(t, srcDB.Close(), "Close src")

	dstDB := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "dst.db"), "dst"))
	defer dstDB.Close()
	require.NoError(t, dstDB.LinkSubagentSessions(),
		"fresh archive linking pass runs before orphans are copied")
	copied, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyOrphanedDataFrom")
	assert.Equal(t, 3, copied)
	require.NoError(t, dstDB.LinkSubagentSessions(), "post-copy relink")

	child, err := dstDB.GetSession(t.Context(), "child")
	coretest.RequireNoError(t, err, "GetSession child")
	assert.Nil(t, child.ParentSessionID,
		"copied self-parent must be cleared even after the one-time repair ran")
	assert.Equal(t, "subagent", child.RelationshipType)
	assert.Equal(t, "main", coretest.ParentOfSession(t, dstDB.DB, "path-derived"),
		"copied self-parent must fall back to the parser parent")
	assert.Equal(t, "real", coretest.ParentOfSession(t, dstDB.DB, "kept"),
		"copied real parents must survive")
}

func TestCopySyncStateFrom_NoSourceTable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Source DB with no tables (legacy DB shape missing pg_sync_state).
	srcPath := filepath.Join(dir, "src.db")
	srcConn, err := sql.Open("sqlite3", srcPath)
	require.NoError(t, err, "open src")
	require.NoError(t, srcConn.Close(), "close src")

	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	// Seed a marker that should be preserved when source has none.
	require.NoError(t, dstDB.SetSyncState(t.Context(),
		"pg_push_marker_id", "marker-123",
	), "seed destination sync state")

	// Copy should be a no-op for legacy source and return nil.
	err = dstDB.CopySyncStateFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopySyncStateFrom")

	got, err := dstDB.GetSyncState(t.Context(), "pg_push_marker_id")
	require.NoError(t, err, "GetSyncState")
	assert.Equal(t, "marker-123", got)
}

func TestCopySyncStateFrom_OnlyCopiesDurableKeys(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	require.NoError(t, srcDB.SetSyncState(t.Context(), usagedb.CursorAttributionPendingPrefix+"since=,until=", "2026-10-31T00:00:00Z,2026-11-30T22:59:59.999Z,2026-11-30T23:00:00Z"))
	require.NoError(t, srcDB.SetSyncState(t.Context(), "pg_push_marker_id", "marker-123"),
		"seed source marker")
	require.NoError(t, srcDB.SetSyncState(t.Context(), "artifact_origin_id", "laptop-a1b2c3"),
		"seed source artifact origin")
	require.NoError(t, srcDB.SetSyncState(t.Context(), "pg_push_state_saved_v1:scope", "1"),
		"seed source scoped push-state mark")
	require.NoError(t, srcDB.SetSyncState(t.Context(), "last_push_at:scope", "old-push"),
		"seed source scoped push watermark")
	require.NoError(t, srcDB.SetSyncState(t.Context(), "last_sync_started_at", "old-start"),
		"seed source started")
	require.NoError(t, srcDB.SetSyncState(t.Context(), "last_sync_finished_at", "old-finish"),
		"seed source finished")
	require.NoError(t, srcDB.QueueSubagentParentRepairs(t.Context(), []string{"queued-child"}),
		"seed durable hierarchy repair")
	require.NoError(t, srcDB.QueueSubagentParentCleanupRepairs(t.Context(),
		[]string{"queued-former-child"},
	), "seed durable hierarchy cleanup")
	require.NoError(t, srcDB.UpsertSession(t.Context(), db.Session{
		ID: "queued-session", Project: "p", Machine: "local", Agent: "claude",
	}), "seed source queued session")
	require.NoError(t, srcDB.Close(), "Close src")

	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	require.NoError(t, dstDB.SetSyncState(t.Context(), "last_sync_started_at", "new-start"),
		"seed destination started")
	require.NoError(t, dstDB.SetSyncState(t.Context(), "last_sync_finished_at", "new-finish"),
		"seed destination finished")

	err := dstDB.CopySyncStateFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopySyncStateFrom")

	gotPending, err := dstDB.GetSyncState(t.Context(), usagedb.CursorAttributionPendingPrefix+"since=,until=")
	require.NoError(t, err)
	assert.Equal(t, "2026-10-31T00:00:00Z,2026-11-30T22:59:59.999Z,2026-11-30T23:00:00Z", gotPending)

	gotMarker, err := dstDB.GetSyncState(t.Context(), "pg_push_marker_id")
	require.NoError(t, err, "GetSyncState pg_push_marker_id")
	assert.Equal(t, "marker-123", gotMarker)

	// The mark survives and the watermark does not, so the next push of
	// that scope knows it lost its push state.
	gotSaved, err := dstDB.GetSyncState(t.Context(), "pg_push_state_saved_v1:scope")
	require.NoError(t, err, "GetSyncState pg_push_state_saved_v1:scope")
	assert.Equal(t, "1", gotSaved)
	gotPush, err := dstDB.GetSyncState(t.Context(), "last_push_at:scope")
	require.NoError(t, err, "GetSyncState last_push_at:scope")
	assert.Empty(t, gotPush)

	gotOrigin, err := dstDB.GetSyncState(t.Context(), "artifact_origin_id")
	require.NoError(t, err, "GetSyncState artifact_origin_id")
	assert.Equal(t, "laptop-a1b2c3", gotOrigin,
		"artifact_% sync-state keys must survive the copy")

	assert.Contains(t, coretest.ArtifactExportQueueIDs(t, dstDB.DB), "queued-session",
		"artifact export queue rows must survive the copy")

	var queuedRepairs int
	require.NoError(t, dstDB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM subagent_parent_repair_queue
		WHERE session_id = 'queued-child'`,
	).Scan(&queuedRepairs), "query copied subagent repair queue")
	assert.Equal(t, 1, queuedRepairs,
		"pending hierarchy repairs must survive an archive rebuild")
	var queuedCleanups int
	require.NoError(t, dstDB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM subagent_parent_cleanup_queue
		WHERE session_id = 'queued-former-child'`,
	).Scan(&queuedCleanups), "query copied subagent cleanup queue")
	assert.Equal(t, 1, queuedCleanups,
		"pending destructive cleanup intent must survive an archive rebuild")

	gotStarted, err := dstDB.GetSyncState(t.Context(), "last_sync_started_at")
	require.NoError(t, err, "GetSyncState last_sync_started_at")
	assert.Equal(t, "new-start", gotStarted)

	gotFinished, err := dstDB.GetSyncState(t.Context(), "last_sync_finished_at")
	require.NoError(t, err, "GetSyncState last_sync_finished_at")
	assert.Equal(t, "new-finish", gotFinished)
}

func TestCopySyncStateFrom_PropagatesErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Source is not a valid SQLite database, so probing state fails.
	srcPath := filepath.Join(dir, "src.db")
	require.NoError(t, os.WriteFile(srcPath, []byte("not sqlite"), 0o600),
		"write invalid source")

	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	require.NoError(t, dstDB.SetSyncState(t.Context(), "pg_push_marker_id", "safe"),
		"seed destination sync state")

	err := dstDB.CopySyncStateFrom(t.Context(), srcPath)
	require.Error(t, err, "CopySyncStateFrom")
	require.ErrorContains(t, err, "attaching source db")

	got, err := dstDB.GetSyncState(t.Context(), "pg_push_marker_id")
	require.NoError(t, err, "GetSyncState")
	assert.Equal(t, "safe", got)
}

func TestCopySessionMetadataFrom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	// Source DB: session with display_name, deleted_at, and a pin.
	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	coretest.InsertMessages(t, srcDB, db.Message{
		SessionID: "s1", Ordinal: 1, Role: "user",
		Content: "hello", ContentLength: 5,
	})
	dn := "my-custom-name"
	coretest.RequireNoError(t, srcDB.RenameSession(ctx, "s1", &dn), "Rename")
	coretest.RequireNoError(t, srcDB.SoftDeleteSession(ctx, "s1"), "SoftDelete")
	// Pin message ordinal 1.
	pinID, err := annotationdb.New(srcDB).PinMessage(ctx, "s1", 1, nil)
	require.NoError(t, err, "PinMessage in src: id=%d", pinID)
	require.NotZero(t, pinID, "PinMessage in src returned id=0")
	// Star the session.
	_, err = srcDB.Writer().Exec(ctx,
		"INSERT INTO starred_sessions (session_id) VALUES (?)", "s1",
	)
	require.NoError(t, err, "star session in src")
	srcDB.Close()

	// Destination DB: same session re-synced (no user metadata).
	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	coretest.InsertSession(t, dstDB.DB, "s1", "proj")
	coretest.InsertMessages(t, dstDB.DB, db.Message{
		SessionID: "s1", Ordinal: 1, Role: "user",
		Content: "hello", ContentLength: 5,
	})

	// Before copy: no metadata, no pins.
	s, err := dstDB.GetSession(ctx, "s1")
	coretest.RequireNoError(t, err, "GetSession before")
	assert.Nil(t, s.DisplayName, "display_name before")
	assert.Nil(t, s.DeletedAt, "deleted_at before")
	pins, err := annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s1", "")
	coretest.RequireNoError(t, err, "ListPins before")
	assert.Empty(t, pins, "pins before")
	var starCount int
	coretest.RequireNoError(t, dstDB.Reader().QueryRow(ctx,
		"SELECT count(*) FROM starred_sessions WHERE session_id = ?", "s1",
	).Scan(&starCount), "count stars before")
	assert.Equal(t, 0, starCount, "stars before")

	// Copy metadata.
	err = dstDB.CopySessionMetadataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopySessionMetadataFrom")

	// After copy: metadata, pin, and star should be merged.
	// Use GetSessionFull because deleted_at was copied, so
	// GetSession (which filters deleted_at IS NULL) returns nil.
	sf, err := dstDB.GetSessionFull(ctx, "s1")
	coretest.RequireNoError(t, err, "GetSessionFull after")
	require.NotNil(t, sf, "session should exist after metadata copy")
	require.NotNil(t, sf.DisplayName, "display_name nil")
	assert.Equal(t, dn, *sf.DisplayName, "display_name")
	assert.NotNil(t, sf.DeletedAt, "deleted_at should be set after copy")
	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s1", "")
	coretest.RequireNoError(t, err, "ListPins after")
	require.Len(t, pins, 1, "pins after =")
	assert.Equal(t, 1, pins[0].Ordinal, "pin ordinal")
	coretest.RequireNoError(t, dstDB.Reader().QueryRow(ctx,
		"SELECT count(*) FROM starred_sessions WHERE session_id = ?", "s1",
	).Scan(&starCount), "count stars after")
	assert.Equal(t, 1, starCount, "stars after")
}

// A stale thread row can hold page messages even when the original head
// survives. Pins follow the page's identity and occurrence rank, not the head.
func TestCopySessionMetadataFrom_CodexPagePins(t *testing.T) {
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	for _, tt := range []struct {
		name        string
		version     int
		duplicate   bool
		shrink      bool
		wantID      string
		wantOrdinal int
	}{
		{"unique_uuid", 130, false, false, page, 11},
		{"duplicate_uuid", 130, true, false, page, 11},
		{"ambiguous_duplicate", 130, true, true, "", 0},
		{"already_upgraded", 131, false, false, thread, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			srcPath := filepath.Join(dir, "src.db")
			src := coretest.OpenUnmanaged(t, srcPath, "src")
			coretest.InsertSession(t, src, thread, "proj", func(s *db.Session) {
				s.Agent = "codex"
				s.FilePath = new("rollout-2026-01-01T00-00-00-" + page[len("codex:"):] + ".jsonl")
			})
			firstUUID := "first"
			if tt.duplicate {
				firstUUID = "reply"
			}
			messages := []db.Message{
				{SessionID: thread, Ordinal: 0, Role: "assistant", Content: "Reply", SourceUUID: firstUUID},
				{SessionID: thread, Ordinal: 1, Role: "assistant", Content: "Reply", SourceUUID: "reply"},
			}
			coretest.InsertMessages(t, src, messages...)
			oldMessages, err := src.GetAllMessages(ctx, thread)
			require.NoError(t, err)
			require.Len(t, oldMessages, 2)
			note := "Saved reply"
			pinID, err := annotationdb.New(src).PinMessage(ctx, thread, oldMessages[1].ID, &note)
			require.NoError(t, err)
			require.NotZero(t, pinID)
			_, err = src.Writer().Exec(ctx, fmt.Sprintf("PRAGMA user_version = %d", tt.version))
			require.NoError(t, err)
			require.NoError(t, src.Close())

			dst := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "dst.db"), "dst"))
			defer dst.Close()
			coretest.InsertSession(t, dst.DB, thread, "proj")
			coretest.InsertSession(t, dst.DB, page, "proj")
			coretest.InsertMessages(t, dst.DB, messages...)
			for i := range messages {
				messages[i].SessionID = page
				messages[i].Ordinal += 10
			}
			if tt.shrink {
				messages = messages[:1]
			}
			coretest.InsertMessages(t, dst.DB, messages...)
			// Repeated copies must not duplicate pins or retain a temporary map.
			for range 2 {
				require.NoError(t, dst.CopySessionMetadataFrom(t.Context(), srcPath))
			}
			pins, err := annotationdb.New(dst.DB).ListPinnedMessages(ctx, "", "")
			require.NoError(t, err)
			trashed := coretest.TrashedSessionIDs(t, listingdb.New(dst.DB))
			if tt.wantID == "" {
				assert.Empty(t, pins)
				require.Len(t, trashed, 1, "lost pin on rebuild must preserve a single Trash copy")
				assert.True(t, strings.HasPrefix(trashed[0], thread+":replaced:"), trashed[0])
				copyPins, err := annotationdb.New(dst.DB).ListPinnedMessages(ctx, trashed[0], "")
				require.NoError(t, err)
				require.Len(t, copyPins, 1, "trashed Codex copy must retain the original pin after repeated metadata copies")
				assert.Equal(t, 1, copyPins[0].Ordinal)
				assert.Equal(t, &note, copyPins[0].Note)
				return
			}
			assert.Empty(t, trashed, "cleanly remapped Codex page pin must not create a spurious Trash copy")
			require.Len(t, pins, 1)
			assert.Equal(t, tt.wantID, pins[0].SessionID)
			assert.Equal(t, tt.wantOrdinal, pins[0].Ordinal)
			assert.Equal(t, &note, pins[0].Note)
		})
	}
}

func TestCopySessionMetadataFrom_CodexPageLostPinCopyDeduplicatesAgainstTargetPage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		thread = "codex:11111111-1111-4111-8111-111111111111"
		page   = thread + "_22222222-2222-4222-8222-222222222222"
	)
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	src := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, src, thread, "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.FilePath = new("rollout-2026-01-01T00-00-00-" + page[len("codex:"):] + ".jsonl")
		s.TotalOutputTokens = 300
		s.HasTotalOutputTokens = true
	})
	srcMsgs := []db.Message{
		{SessionID: thread, Ordinal: 0, Role: "assistant", Content: "Reply", SourceUUID: "reply"},
		{SessionID: thread, Ordinal: 1, Role: "assistant", Content: "Reply", SourceUUID: "reply"},
	}
	coretest.InsertMessages(t, src, srcMsgs...)
	evShared := db.UsageEvent{
		Source: "codex", Model: "gpt-5", DedupKey: "ev-shared",
		InputTokens: 100, OutputTokens: 100, OccurredAt: "2026-10-08T10:00:00Z",
	}
	evOnlyOldPage := db.UsageEvent{
		Source: "codex", Model: "gpt-5", DedupKey: "ev-only-old-page",
		InputTokens: 200, OutputTokens: 200, OccurredAt: "2026-10-08T10:01:00Z",
	}
	require.NoError(t, usagedb.New(src).ReplaceSessionUsageEvents(ctx, thread, []db.UsageEvent{evShared, evOnlyOldPage}))
	oldMessages, err := src.GetAllMessages(ctx, thread)
	require.NoError(t, err)
	note := "Saved page reply"
	_, err = annotationdb.New(src).PinMessage(ctx, thread, oldMessages[1].ID, &note)
	require.NoError(t, err)
	_, err = src.Writer().Exec(ctx, "PRAGMA user_version = 130")
	require.NoError(t, err)
	require.NoError(t, src.Close())

	dst := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "dst.db"), "dst"))
	defer dst.Close()
	// Live thread is an unrelated head holding evOnlyOldPage's key; live target
	// page holds only evShared and dropped the second duplicate reply so the pin
	// moves to a Trash copy associated with target `page` (not `thread`).
	coretest.InsertSession(t, dst.DB, thread, "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.TotalOutputTokens = 200
		s.HasTotalOutputTokens = true
	})
	coretest.InsertSession(t, dst.DB, page, "proj", func(s *db.Session) {
		s.Agent = "codex"
		s.TotalOutputTokens = 100
		s.HasTotalOutputTokens = true
	})
	coretest.InsertMessages(t, dst.DB, srcMsgs...)
	coretest.InsertMessages(t, dst.DB, db.Message{
		SessionID: page, Ordinal: 10, Role: "assistant", Content: "Reply", SourceUUID: "reply",
	})
	require.NoError(t, usagedb.New(dst.DB).ReplaceSessionUsageEvents(ctx, thread, []db.UsageEvent{evOnlyOldPage}))
	require.NoError(t, usagedb.New(dst.DB).ReplaceSessionUsageEvents(ctx, page, []db.UsageEvent{evShared}))

	require.NoError(t, dst.CopySessionMetadataFrom(ctx, srcPath))
	trashed := coretest.TrashedSessionIDs(t, listingdb.New(dst.DB))
	require.Len(t, trashed, 1)
	copyID := trashed[0]

	_, err = dst.RestoreSession(ctx, copyID)
	require.NoError(t, err)

	copyEvents, err := usagedb.New(dst.DB).GetUsageEvents(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, copyEvents, 1, "restored remapped page copy must deduplicate against target page, not unrelated thread head")
	assert.Equal(t, "ev-only-old-page", copyEvents[0].DedupKey)
}

func TestCopySessionMetadataFrom_SystemPins(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "old.db")
	src := coretest.OpenUnmanaged(t, path, "src")
	dst := testDB(t)
	for _, d := range []*Rebuild{New(src), dst} {
		coretest.InsertSession(t, d.DB, "cards", "p")
		coretest.InsertSession(t, d.DB, "images", "p")
		card := func(i int, text string) db.Message {
			return coretest.AsSystem(coretest.UserMsg("cards", i, text))
		}
		imageCard := coretest.AsSystem(coretest.UserMsg("images", 1, "notification"))
		coretest.InsertMessages(t, d.DB, coretest.UserMsg("images", 0, "[image unavailable]\n\nquestion"), imageCard)
		if d.DB == src {
			coretest.InsertMessages(t, d.DB, card(0, "summary"), card(1, "same"), coretest.UserMsg("cards", 2, "same"), card(3, "same"))
		} else {
			coretest.InsertMessages(t, d.DB, coretest.UserMsg("cards", 0, "context"), card(1, "summary"), card(2, "same"), card(3, "same"), coretest.UserMsg("cards", 4, "same"))
		}
	}
	for id, notes := range map[string]map[int]string{
		"cards":  {0: "summary", 2: "prompt", 3: "second"},
		"images": {1: "notification"},
	} {
		msgs, err := src.GetAllMessages(ctx, id)
		require.NoError(t, err)
		for i, note := range notes {
			_, err = annotationdb.New(src).PinMessage(ctx, id, msgs[i].ID, &note)
			require.NoError(t, err)
		}
	}
	require.NoError(t, src.Close())
	require.NoError(t, dst.CopySessionMetadataFrom(ctx, path))
	for id, want := range map[string]map[int]string{
		"cards":  {1: "summary", 3: "second", 4: "prompt"},
		"images": {1: "notification"},
	} {
		pins, err := annotationdb.New(dst.DB).ListPinnedMessages(ctx, id, "")
		require.NoError(t, err)
		got := map[int]string{}
		for _, pin := range pins {
			require.NotNil(t, pin.Note)
			got[pin.Ordinal] = *pin.Note
		}
		assert.Equal(t, want, got, id)
	}
}

func TestCopySessionMetadataFrom_IdenticalDuplicatePins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	identical := func(sessionID string, ordinals ...int) []db.Message {
		msgs := make([]db.Message, 0, len(ordinals))
		for _, ordinal := range ordinals {
			msgs = append(msgs, db.Message{
				SessionID: sessionID, Ordinal: ordinal, Role: "user",
				Content: "same", ContentLength: 4,
				SourceUUID: "duplicate",
			})
		}
		return msgs
	}

	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	const rewind = "gemini:demo"
	insertRewind := func(d *Rebuild) {
		coretest.InsertSessionWithSourcePath(t, d.DB, rewind, "gemini", "/demo/session.jsonl")
		first := coretest.UserMsg(rewind, 0, "same")
		first.IsSystem, first.SourceSubtype = true, "withdrawn"
		coretest.InsertMessages(t, d.DB, first, coretest.UserMsg(rewind, 1, "same"))
	}
	insertRewind(New(srcDB))
	msgs, err := srcDB.GetAllMessages(ctx, rewind)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	for i, note := range []string{"withdrawn", "visible"} {
		_, err = annotationdb.New(srcDB).PinMessage(ctx, rewind, msgs[i].ID, &note)
		require.NoError(t, err)
	}

	// Unchanged duplicate set: the fresh DB has the same two
	// identical rows, so the pin keeps its ordinal.
	coretest.InsertSession(t, srcDB, "dup-keep", "proj")
	coretest.InsertMessages(t, srcDB, identical("dup-keep", 0, 1)...)
	// Changed duplicate set: the fresh DB gained a third identical
	// row, so the old ordinal no longer proves which duplicate was
	// pinned and the pin is dropped.
	coretest.InsertSession(t, srcDB, "dup-changed", "proj")
	coretest.InsertMessages(t, srcDB, identical("dup-changed", 0, 1)...)
	// Shifted duplicate set: the fresh DB inserted a context row
	// before the duplicates, so the pin must follow its occurrence
	// rank to the shifted ordinal.
	coretest.InsertSession(t, srcDB, "dup-shifted", "proj")
	coretest.InsertMessages(t, srcDB, identical("dup-shifted", 0, 1)...)
	for _, sessionID := range []string{
		"dup-keep", "dup-changed", "dup-shifted",
	} {
		var msgID int64
		require.NoError(t, srcDB.Reader().QueryRow(ctx,
			"SELECT id FROM messages WHERE session_id = ? AND ordinal = 1",
			sessionID,
		).Scan(&msgID), "resolve %s ordinal 1", sessionID)
		pinID, err := annotationdb.New(srcDB).PinMessage(ctx, sessionID, msgID, nil)
		require.NoError(t, err, "pin %s", sessionID)
		require.NotZero(t, pinID, "pin %s not created", sessionID)
	}
	require.NoError(t, srcDB.Close(), "close source database")

	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	insertRewind(New(dstDB.DB))
	coretest.InsertSession(t, dstDB.DB, "dup-keep", "proj")
	coretest.InsertMessages(t, dstDB.DB, identical("dup-keep", 0, 1)...)
	coretest.InsertSession(t, dstDB.DB, "dup-changed", "proj")
	coretest.InsertMessages(t, dstDB.DB, identical("dup-changed", 0, 1, 2)...)
	coretest.InsertSession(t, dstDB.DB, "dup-shifted", "proj")
	coretest.InsertMessages(t, dstDB.DB, append([]db.Message{{
		SessionID: "dup-shifted", Ordinal: 0, Role: "user",
		Content: "context", ContentLength: 7, SourceUUID: "env",
	}}, identical("dup-shifted", 1, 2)...)...)

	require.NoError(t, dstDB.CopySessionMetadataFrom(t.Context(), srcPath),
		"CopySessionMetadataFrom")

	pins, err := annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "dup-keep", "")
	require.NoError(t, err, "ListPinnedMessages dup-keep")
	require.Len(t, pins, 1,
		"unchanged identical duplicates must keep the pin")
	assert.Equal(t, 1, pins[0].Ordinal, "pin stays at its saved ordinal")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "dup-changed", "")
	require.NoError(t, err, "ListPinnedMessages dup-changed")
	assert.Empty(t, pins,
		"changed duplicate multiplicity must drop the ambiguous pin")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "dup-shifted", "")
	require.NoError(t, err, "ListPinnedMessages dup-shifted")
	require.Len(t, pins, 1,
		"shifted duplicates must keep the pin")
	assert.Equal(t, 2, pins[0].Ordinal,
		"pin follows the second occurrence, not the saved ordinal")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, rewind, "")
	require.NoError(t, err)
	require.Len(t, pins, 2)
	for _, pin := range pins {
		assert.Equal(t, new([]string{"withdrawn", "visible"}[pin.Ordinal]), pin.Note)
	}
}

// TestCopySessionMetadataFrom_LegacyPinFollowsShiftedReply models a
// full resync of a pre-uuid session across the IDE-envelope split: the
// re-parse inserts a hidden envelope row, shifting the unchanged
// pinned reply by one ordinal. The pin must follow its visible
// (role, content) occurrence rank to the shifted row instead of being
// dropped at the stale ordinal.
func TestCopySessionMetadataFrom_LegacyPinFollowsShiftedReply(
	t *testing.T,
) {
	dir := t.TempDir()
	ctx := t.Context()

	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	coretest.InsertMessages(t, srcDB,
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content:       "<ide_opened_file>f</ide_opened_file> explain",
			ContentLength: 44,
		},
		db.Message{
			SessionID: "s1", Ordinal: 2, Role: "assistant",
			Content: "Legacy reply", ContentLength: 12,
		},
	)
	var msgID int64
	require.NoError(t, srcDB.Reader().QueryRow(ctx,
		"SELECT id FROM messages WHERE session_id = 's1' AND ordinal = 2",
	).Scan(&msgID), "resolve pinned reply")
	pinID, err := annotationdb.New(srcDB).PinMessage(ctx, "s1", msgID, nil)
	require.NoError(t, err, "pin legacy reply")
	require.NotZero(t, pinID, "pin not created")
	require.NoError(t, srcDB.Close(), "close source database")

	// Fresh DB: the re-parse split the combined prompt and stamped
	// provider uuids, shifting the unchanged reply to ordinal 3.
	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	coretest.InsertSession(t, dstDB.DB, "s1", "proj")
	coretest.InsertMessages(t, dstDB.DB,
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content:       "<ide_opened_file>f</ide_opened_file>",
			ContentLength: 36, IsSystem: true,
			SourceType: "system", SourceSubtype: "ide_opened_file",
			SourceUUID: "u1:ide-context",
		},
		db.Message{
			SessionID: "s1", Ordinal: 2, Role: "user",
			Content: "explain", ContentLength: 7, SourceUUID: "u1",
		},
		db.Message{
			SessionID: "s1", Ordinal: 3, Role: "assistant",
			Content: "Legacy reply", ContentLength: 12, SourceUUID: "u2",
		},
	)

	require.NoError(t, dstDB.CopySessionMetadataFrom(t.Context(), srcPath),
		"CopySessionMetadataFrom")

	pins, err := annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1,
		"shifted legacy reply must keep the pin")
	assert.Equal(t, 3, pins[0].Ordinal,
		"pin follows the reply to its shifted ordinal")
}

func TestCopySessionMetadataFrom_AiderMergedReplyKeepsPinnedNoteInTrash(t *testing.T) {
	t.Parallel()
	checkLostPinInTrash(t, "aider", 240, "Intro\n#### Details\nExplanation")
}

func TestCopySessionMetadataFrom_RewindKeepsPinnedNoteInTrash(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"vscode-copilot", "positron"} {
		t.Run(agent+"/upgrade", func(t *testing.T) {
			t.Parallel()
			checkLostPinInTrash(t, agent, 267, "Intro")
		})
		t.Run(agent+"/resync", func(t *testing.T) {
			t.Parallel()
			checkLostPinInTrash(t, agent, db.CurrentDataVersion(), "Intro")
		})
	}
}

func checkLostPinInTrash(t *testing.T, agent string, version int, replacement string) {
	t.Helper()
	ctx := t.Context()
	id := agent + ":demo"
	src, dst := testDB(t), testDB(t)
	for _, d := range []*Rebuild{src, dst} {
		coretest.InsertSessionWithSourcePath(t, d.DB, id, agent, "/demo/chat")
	}
	coretest.InsertMessages(t, src.DB,
		db.Message{SessionID: id, Ordinal: 0, Role: "assistant", Content: "Intro"},
		db.Message{SessionID: id, Ordinal: 1, Role: "user", Content: "Details"},
		db.Message{SessionID: id, Ordinal: 2, Role: "assistant", Content: "Explanation"},
	)
	msgs, err := src.GetMessages(ctx, id, 0, 3, true)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	note := "Check this explanation"
	_, err = annotationdb.New(src.DB).PinMessage(ctx, id, msgs[2].ID, &note)
	require.NoError(t, err)
	_, err = src.Writer().Exec(ctx, fmt.Sprintf("PRAGMA user_version = %d", version))
	require.NoError(t, err)
	err = src.SetSessionDataVersion(ctx, id, version)
	require.NoError(t, err)
	coretest.InsertMessages(t, dst.DB, db.Message{SessionID: id, Ordinal: 0, Role: "assistant", Content: replacement})
	require.NoError(t, dst.CopySessionMetadataFrom(ctx, src.Path()))

	var content, savedNote string
	require.NoError(t, dst.Reader().QueryRow(ctx, `
		SELECT m.content, p.note FROM sessions s
		JOIN pinned_messages p ON p.session_id = s.id
		JOIN messages m ON m.id = p.message_id AND m.session_id = s.id
		WHERE s.deleted_at IS NOT NULL AND s.id != ?`, id).Scan(&content, &savedNote))
	assert.Equal(t, "Explanation", content)
	assert.Equal(t, note, savedNote)
}

func TestCopySessionMetadataFrom_PinsFollowSourceUUID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	// Source DB: pre-reparse shape where one entry held the IDE
	// envelope and the prompt combined at ordinal 1.
	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	coretest.InsertMessages(t, srcDB,
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content:       "<ide_opened_file>f</ide_opened_file> explain",
			ContentLength: 44, SourceUUID: "u1",
		},
		db.Message{
			SessionID: "s1", Ordinal: 2, Role: "assistant",
			Content: "sure", ContentLength: 4, SourceUUID: "u2",
		},
	)
	for _, ordinal := range []int{1, 2} {
		var msgID int64
		require.NoError(t, srcDB.Reader().QueryRow(ctx,
			"SELECT id FROM messages WHERE session_id = 's1' AND ordinal = ?",
			ordinal,
		).Scan(&msgID), "resolve s1 message id")
		pinID, err := annotationdb.New(srcDB).PinMessage(ctx, "s1", msgID, nil)
		require.NoError(t, err, "pin s1 ordinal %d", ordinal)
		require.NotZero(t, pinID, "pin s1 ordinal %d not created", ordinal)
	}

	// Legacy session without source uuids still restores by ordinal.
	coretest.InsertSession(t, srcDB, "s2", "proj")
	coretest.InsertMessages(t, srcDB, db.Message{
		SessionID: "s2", Ordinal: 1, Role: "user",
		Content: "legacy", ContentLength: 6,
	})
	pinByOrdinal := func(d *Rebuild, sessionID string, ordinal int) {
		t.Helper()
		var msgID int64
		require.NoError(t, d.Reader().QueryRow(ctx,
			"SELECT id FROM messages WHERE session_id = ? AND ordinal = ?",
			sessionID, ordinal,
		).Scan(&msgID), "resolve %s ordinal %d", sessionID, ordinal)
		pinID, err := annotationdb.New(d.DB).PinMessage(ctx, sessionID, msgID, nil)
		require.NoError(t, err, "pin %s ordinal %d", sessionID, ordinal)
		require.NotZero(t, pinID, "pin %s ordinal %d not created",
			sessionID, ordinal)
	}
	pinByOrdinal(New(srcDB), "s2", 1)

	// Session whose pinned message vanished in the re-parse while an
	// unrelated message took over its ordinal.
	coretest.InsertSession(t, srcDB, "s3", "proj")
	coretest.InsertMessages(t, srcDB, db.Message{
		SessionID: "s3", Ordinal: 1, Role: "user",
		Content: "gone soon", ContentLength: 9, SourceUUID: "u-gone",
	})
	pinByOrdinal(New(srcDB), "s3", 1)

	// Session whose pinned message's uuid is duplicated in the fresh
	// DB; the old ordinal still identifies which duplicate was meant.
	coretest.InsertSession(t, srcDB, "s4", "proj")
	coretest.InsertMessages(t, srcDB,
		db.Message{
			SessionID: "s4", Ordinal: 1, Role: "user",
			Content: "dup a", ContentLength: 5, SourceUUID: "u-dup",
		},
		db.Message{
			SessionID: "s4", Ordinal: 2, Role: "user",
			Content: "dup b", ContentLength: 5, SourceUUID: "u-dup",
		},
	)
	pinByOrdinal(New(srcDB), "s4", 2)

	// Session where the OLD DB itself holds duplicate uuids and only
	// one row survives the re-parse. The uuid cannot identify which
	// duplicate the pin was on, so a pin on the removed duplicate
	// must not transfer to the survivor.
	coretest.InsertSession(t, srcDB, "s5", "proj")
	coretest.InsertMessages(t, srcDB,
		db.Message{
			SessionID: "s5", Ordinal: 1, Role: "user",
			Content: "removed dup", ContentLength: 11,
			SourceUUID: "u-old-dup",
		},
		db.Message{
			SessionID: "s5", Ordinal: 2, Role: "user",
			Content: "surviving dup", ContentLength: 13,
			SourceUUID: "u-old-dup",
		},
	)
	pinByOrdinal(New(srcDB), "s5", 1)

	// Same old-side duplication, but the pin sits on the duplicate
	// that survives at its ordinal: the guarded ordinal fallback
	// still restores it.
	coretest.InsertSession(t, srcDB, "s6", "proj")
	coretest.InsertMessages(t, srcDB,
		db.Message{
			SessionID: "s6", Ordinal: 1, Role: "user",
			Content: "removed dup", ContentLength: 11,
			SourceUUID: "u-old-dup6",
		},
		db.Message{
			SessionID: "s6", Ordinal: 2, Role: "user",
			Content: "surviving dup", ContentLength: 13,
			SourceUUID: "u-old-dup6",
		},
	)
	pinByOrdinal(New(srcDB), "s6", 2)

	// Matching role/content cannot disambiguate identical old-side
	// duplicates when only one survives at the pinned ordinal.
	coretest.InsertSession(t, srcDB, "s7", "proj")
	coretest.InsertMessages(t, srcDB,
		db.Message{
			SessionID: "s7", Ordinal: 1, Role: "user",
			Content: "same dup", ContentLength: 8,
			SourceUUID: "u-identical-dup",
		},
		db.Message{
			SessionID: "s7", Ordinal: 2, Role: "user",
			Content: "same dup", ContentLength: 8,
			SourceUUID: "u-identical-dup",
		},
	)
	pinByOrdinal(New(srcDB), "s7", 1)

	// Legacy session (no source uuids) whose pinned combined prompt
	// is split by the re-parse: the hidden envelope row takes over
	// the pinned ordinal.
	coretest.InsertSession(t, srcDB, "s8", "proj")
	coretest.InsertMessages(t, srcDB, db.Message{
		SessionID: "s8", Ordinal: 1, Role: "user",
		Content:       "<ide_opened_file>f</ide_opened_file> explain",
		ContentLength: 44,
	})
	pinByOrdinal(New(srcDB), "s8", 1)
	srcDB.Close()

	// Destination DB: the re-parse split the envelope into its own
	// hidden row, shifting the prompt and reply down by one ordinal.
	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	coretest.InsertSession(t, dstDB.DB, "s1", "proj")
	coretest.InsertMessages(t, dstDB.DB,
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content:       "<ide_opened_file>f</ide_opened_file>",
			ContentLength: 36, IsSystem: true,
			SourceUUID: "u1:ide-context",
		},
		db.Message{
			SessionID: "s1", Ordinal: 2, Role: "user",
			Content: "explain", ContentLength: 7, SourceUUID: "u1",
		},
		db.Message{
			SessionID: "s1", Ordinal: 3, Role: "assistant",
			Content: "sure", ContentLength: 4, SourceUUID: "u2",
		},
	)
	coretest.InsertSession(t, dstDB.DB, "s7", "proj")
	coretest.InsertMessages(t, dstDB.DB, db.Message{
		SessionID: "s7", Ordinal: 1, Role: "user",
		Content: "same dup", ContentLength: 8,
		SourceUUID: "u-identical-dup",
	})
	coretest.InsertSession(t, dstDB.DB, "s8", "proj")
	coretest.InsertMessages(t, dstDB.DB,
		db.Message{
			SessionID: "s8", Ordinal: 1, Role: "user",
			Content:       "<ide_opened_file>f</ide_opened_file>",
			ContentLength: 36, IsSystem: true,
			SourceUUID: "u8:ide-context",
		},
		db.Message{
			SessionID: "s8", Ordinal: 2, Role: "user",
			Content: "explain", ContentLength: 7, SourceUUID: "u8",
		},
	)
	coretest.InsertSession(t, dstDB.DB, "s2", "proj")
	coretest.InsertMessages(t, dstDB.DB, db.Message{
		SessionID: "s2", Ordinal: 1, Role: "user",
		Content: "legacy", ContentLength: 6,
	})
	coretest.InsertSession(t, dstDB.DB, "s3", "proj")
	coretest.InsertMessages(t, dstDB.DB, db.Message{
		SessionID: "s3", Ordinal: 1, Role: "user",
		Content: "unrelated", ContentLength: 9, SourceUUID: "u-other",
	})
	coretest.InsertSession(t, dstDB.DB, "s4", "proj")
	coretest.InsertMessages(t, dstDB.DB,
		db.Message{
			SessionID: "s4", Ordinal: 1, Role: "user",
			Content: "dup a", ContentLength: 5, SourceUUID: "u-dup",
		},
		db.Message{
			SessionID: "s4", Ordinal: 2, Role: "user",
			Content: "dup b", ContentLength: 5, SourceUUID: "u-dup",
		},
	)

	coretest.InsertSession(t, dstDB.DB, "s5", "proj")
	coretest.InsertMessages(t, dstDB.DB, db.Message{
		SessionID: "s5", Ordinal: 1, Role: "user",
		Content: "surviving dup", ContentLength: 13,
		SourceUUID: "u-old-dup",
	})
	coretest.InsertSession(t, dstDB.DB, "s6", "proj")
	coretest.InsertMessages(t, dstDB.DB,
		db.Message{
			SessionID: "s6", Ordinal: 1, Role: "user",
			Content: "unrelated", ContentLength: 9,
			SourceUUID: "u-fresh6",
		},
		db.Message{
			SessionID: "s6", Ordinal: 2, Role: "user",
			Content: "surviving dup", ContentLength: 13,
			SourceUUID: "u-old-dup6",
		},
	)

	require.NoError(t, dstDB.CopySessionMetadataFrom(t.Context(), srcPath),
		"CopySessionMetadataFrom")

	// Pins follow source_uuid across the ordinal shift instead of
	// landing on the hidden envelope row at their old ordinals, and
	// no duplicate pin is created by the ordinal fallback.
	pins, err := annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPins s1")
	require.Len(t, pins, 2, "pins s1")
	gotOrdinals := []int{pins[0].Ordinal, pins[1].Ordinal}
	slices.Sort(gotOrdinals)
	assert.Equal(t, []int{2, 3}, gotOrdinals,
		"pins should follow source_uuid to the shifted ordinals")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s2", "")
	require.NoError(t, err, "ListPins s2")
	require.Len(t, pins, 1, "pins s2")
	assert.Equal(t, 1, pins[0].Ordinal,
		"legacy pin without source_uuid falls back to ordinal")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s3", "")
	require.NoError(t, err, "ListPins s3")
	assert.Empty(t, pins,
		"pin whose uuid vanished must be dropped, not attached to the "+
			"unrelated message now at its ordinal")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s4", "")
	require.NoError(t, err, "ListPins s4")
	require.Len(t, pins, 1, "pins s4")
	assert.Equal(t, 2, pins[0].Ordinal,
		"duplicated uuid resolves by old ordinal to the same-uuid row")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s5", "")
	require.NoError(t, err, "ListPins s5")
	assert.Empty(t, pins,
		"pin on a removed old-side duplicate must not transfer to the "+
			"same-uuid survivor that shifted into its ordinal")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s6", "")
	require.NoError(t, err, "ListPins s6")
	require.Len(t, pins, 1, "pins s6")
	assert.Equal(t, 2, pins[0].Ordinal,
		"pin on the surviving old-side duplicate restores at its ordinal")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s7", "")
	require.NoError(t, err, "ListPins s7")
	assert.Empty(t, pins,
		"pin on indistinguishable old duplicates must be dropped when "+
			"their multiplicity changes")

	pins, err = annotationdb.New(dstDB.DB).ListPinnedMessages(ctx, "s8", "")
	require.NoError(t, err, "ListPins s8")
	assert.Empty(t, pins,
		"uuid-less pin on a split combined prompt must not attach to "+
			"the hidden envelope row at its old ordinal")
}

func TestCopySessionMetadataCopiesFromSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	// Source DB: session with display_name and deleted_at set.
	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	name := "my-name"
	coretest.RequireNoError(t, srcDB.RenameSession(ctx, "s1", &name), "Rename src")
	coretest.RequireNoError(t, srcDB.SoftDeleteSession(ctx, "s1"), "SoftDelete src")
	srcDB.Close()

	// Destination DB: same session, freshly synced (NULL metadata).
	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	coretest.InsertSession(t, dstDB.DB, "s1", "proj")

	coretest.RequireNoError(t, dstDB.CopySessionMetadataFrom(t.Context(), srcPath), "CopySessionMetadataFrom")

	sf, err := dstDB.GetSessionFull(ctx, "s1")
	coretest.RequireNoError(t, err, "GetSessionFull")
	require.NotNil(t, sf, "session should exist")
	require.NotNil(t, sf.DisplayName, "display_name nil")
	assert.Equal(t, name, *sf.DisplayName, "display_name")
	assert.NotNil(t, sf.DeletedAt, "deleted_at should be set from source")
}

func TestCopySessionMetadataPreservesWorktreeProjectMappings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	srcPath := filepath.Join(dir, "src.db")
	srcPrefix := filepath.Join(dir, "src.worktrees")
	dstPrefix := filepath.Join(dir, "dst.worktrees")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	_, err := projectdb.New(srcDB).CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "laptop", PathPrefix: srcPrefix, Project: "src-repo", Enabled: true,
	})
	coretest.RequireNoError(t, err, "CreateWorktreeProjectMapping src")
	_, err = projectdb.New(srcDB).CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "laptop", PathPrefix: dstPrefix, Project: "src-conflict", Enabled: true,
	})
	coretest.RequireNoError(t, err, "CreateWorktreeProjectMapping conflict")
	srcDB.Close()

	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	_, err = projectdb.New(dstDB.DB).CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "laptop", PathPrefix: dstPrefix, Project: "dst-repo", Enabled: true,
	})
	coretest.RequireNoError(t, err, "CreateWorktreeProjectMapping dst")

	coretest.RequireNoError(t, dstDB.CopySessionMetadataFrom(t.Context(), srcPath), "CopySessionMetadataFrom")
	coretest.RequireNoError(t, dstDB.CopySessionMetadataFrom(t.Context(), srcPath), "CopySessionMetadataFrom again")

	got, err := projectdb.New(dstDB.DB).ListWorktreeProjectMappings(ctx, "laptop")
	coretest.RequireNoError(t, err, "ListWorktreeProjectMappings")
	require.Len(t, got, 2, "mapping count = %d, want 2: %+v", len(got), got)
	projects := map[string]string{}
	for _, m := range got {
		projects[m.PathPrefix] = m.Project
	}
	require.Equal(t, "src_repo", projects[filepath.ToSlash(srcPrefix)],
		"source mapping project")
	require.Equal(t, "src_conflict", projects[filepath.ToSlash(dstPrefix)],
		"destination mapping project")
}

func TestCopySessionMetadataPreservesClears(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	// Source DB: session was renamed and trashed, then user
	// cleared the name and restored (both columns now NULL).
	srcPath := filepath.Join(dir, "src.db")
	srcDB := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	srcDB.Close()
	// Session has NULL display_name and NULL deleted_at.

	// Destination DB: freshly synced — also NULL.
	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	coretest.InsertSession(t, dstDB.DB, "s1", "proj")

	coretest.RequireNoError(t, dstDB.CopySessionMetadataFrom(t.Context(), srcPath), "CopySessionMetadataFrom")

	sf, err := dstDB.GetSessionFull(ctx, "s1")
	coretest.RequireNoError(t, err, "GetSessionFull")
	require.NotNil(t, sf, "session should exist")
	assert.Nil(t, sf.DisplayName,
		"display_name = %v, want nil (clear preserved)",
		sf.DisplayName)
	assert.Nil(t, sf.DeletedAt,
		"deleted_at = %v, want nil (restore preserved)",
		sf.DeletedAt)
}

func TestCopySessionMetadataPreservesUserNotAgent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old.db")

	// Old DB: one user-renamed session, one agent-named session.
	oldDB, err := db.Open(t.Context(), oldPath)
	coretest.RequireNoError(t, err, "open old")
	coretest.RequireNoError(t, oldDB.UpsertSession(t.Context(), db.Session{
		ID: "u", Project: "p", Machine: "local", Agent: "claude",
	}), "upsert u")
	coretest.RequireNoError(t, oldDB.RenameSession(t.Context(), "u", coretest.Ptr("User Name")), "rename u")
	coretest.RequireNoError(t, oldDB.UpsertSession(t.Context(), db.Session{
		ID: "a", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("Old Agent"),
	}), "upsert a")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	// Fresh DB: both re-parsed with new agent names.
	fresh := testDB(t)
	coretest.RequireNoError(t, fresh.UpsertSession(t.Context(), db.Session{
		ID: "u", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("Fresh Agent U"),
	}), "fresh u")
	coretest.RequireNoError(t, fresh.UpsertSession(t.Context(), db.Session{
		ID: "a", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("Fresh Agent A"),
	}), "fresh a")

	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")

	u := coretest.GetSessionRow(t, fresh.DB, "u")
	require.NotNil(t, u.DisplayName, "user rename overlaid")
	assert.Equal(t, "User Name", *u.DisplayName, "user rename overlaid")

	a := coretest.GetSessionRow(t, fresh.DB, "a")
	assert.Nil(t, a.DisplayName, "agent session has no user display_name")
	require.NotNil(t, a.SessionName, "fresh session_name preserved")
	assert.Equal(t, "Fresh Agent A", *a.SessionName, "agent keeps fresh session_name")
}

// A name the user cleared in the old DB (display_name NULL) must NOT be
// re-applied on resync; the fresh re-parsed session_name wins.
func TestCopySessionMetadataClearedNameYieldsToAgent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old.db")

	oldDB, err := db.Open(t.Context(), oldPath)
	coretest.RequireNoError(t, err, "open old")
	coretest.RequireNoError(t, oldDB.UpsertSession(t.Context(), db.Session{
		ID: "c", Project: "p", Machine: "local", Agent: "claude",
	}), "upsert c")
	coretest.RequireNoError(t, oldDB.RenameSession(t.Context(), "c", coretest.Ptr("Once Named")), "rename")
	coretest.RequireNoError(t, oldDB.RenameSession(t.Context(), "c", nil), "clear")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	coretest.RequireNoError(t, fresh.UpsertSession(t.Context(), db.Session{
		ID: "c", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("Fresh Agent C"),
	}), "fresh c")

	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")

	c := coretest.GetSessionRow(t, fresh.DB, "c")
	assert.Nil(t, c.DisplayName,
		"cleared old display_name must not be re-applied")
	require.NotNil(t, c.SessionName, "fresh session_name preserved")
	assert.Equal(t, "Fresh Agent C", *c.SessionName,
		"cleared old name must yield to fresh session_name")
}

func TestCopySessionMetadataPreservesArchiveIdentityMetadata(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")

	oldDB, err := db.Open(ctx, oldPath)
	coretest.RequireNoError(t, err, "open old")
	coretest.RequireNoError(t, oldDB.SetDatabaseIDForTest(ctx, "old-db-id"),
		"set old database id")
	coretest.RequireNoError(t, oldDB.SetArchiveIdentityForTest(
		ctx, "old-archive-id", strings.Repeat("a", 64)),
		"set old archive identity")
	coretest.RequireNoError(t, oldDB.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:    "alpha",
			Machine:    "laptop",
			RootPath:   filepath.Join(dir, "alpha"),
			GitRemote:  "https://github.com/acme/alpha.git",
			ObservedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert old project identity")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	coretest.RequireNoError(t, fresh.SetDatabaseIDForTest(ctx, "fresh-db-id"),
		"set fresh database id")
	coretest.RequireNoError(t, fresh.SetArchiveIdentityForTest(
		ctx, "fresh-archive-id", strings.Repeat("b", 64)),
		"set fresh archive identity")
	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")

	gotID, err := fresh.GetOrCreateDatabaseID(ctx)
	coretest.RequireNoError(t, err, "GetOrCreateDatabaseID")
	assert.Equal(t, "fresh-db-id", gotID)
	archiveID, err := fresh.GetArchiveID(ctx)
	coretest.RequireNoError(t, err, "GetArchiveID")
	assert.Equal(t, "old-archive-id", archiveID)
	archiveSalt, err := fresh.GetArchiveSalt(ctx)
	coretest.RequireNoError(t, err, "GetArchiveSalt")
	assert.Equal(t, strings.Repeat("a", 64), archiveSalt)
	observations, err := fresh.ListProjectIdentityObservations(
		ctx, []string{"alpha"})
	coretest.RequireNoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "alpha", observations[0].Project)
	assert.Equal(t, "https://github.com/acme/alpha.git",
		observations[0].GitRemote)
}

func TestCopySessionMetadataScrubsProjectIdentityGitRemoteCredentials(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	root := filepath.Join(dir, "alpha")

	oldDB, err := db.Open(ctx, oldPath)
	coretest.RequireNoError(t, err, "open old")
	_, err = oldDB.RawWriter().ExecContext(ctx, `
		INSERT INTO project_identity_observations (
			project, machine, root_path, git_remote, git_remote_name,
			worktree_name, worktree_root_path, observed_at,
			normalized_remote, key_source, key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"alpha", "laptop", root,
		"https://"+"user:token@"+"github.com/acme/alpha.git", "origin",
		"", "", "2026-05-01T00:00:00Z",
		"github.com/acme/alpha", "git_remote",
		coretest.ProjectIdentitySHA("git_remote\n"+"github.com/acme/alpha"),
	)
	coretest.RequireNoError(t, err, "insert raw old project identity")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")

	observations, err := fresh.ListProjectIdentityObservations(
		ctx, []string{"alpha"})
	coretest.RequireNoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/alpha.git",
		observations[0].GitRemote)
	assert.Equal(t, "github.com/acme/alpha",
		observations[0].NormalizedRemote)
}

func TestCopySessionMetadataKeepsFreshProjectIdentityObservationOnConflict(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	root := filepath.Join(dir, "repo")

	oldDB, err := db.Open(ctx, oldPath)
	coretest.RequireNoError(t, err, "open old")
	coretest.RequireNoError(t, oldDB.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:          "alpha",
			Machine:          "laptop",
			RootPath:         root,
			WorktreeName:     "pkg",
			WorktreeRootPath: filepath.Join(root, "pkg"),
			ObservedAt:       time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert old project identity")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	coretest.RequireNoError(t, fresh.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:          "alpha",
			Machine:          "laptop",
			RootPath:         root,
			WorktreeName:     filepath.Base(root),
			WorktreeRootPath: root,
			ObservedAt:       time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert fresh project identity")

	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")

	observations, err := fresh.ListProjectIdentityObservations(
		ctx, []string{"alpha"})
	coretest.RequireNoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, root, observations[0].WorktreeRootPath)
	assert.Equal(t, filepath.Base(root), observations[0].WorktreeName)
}

func TestCopySessionMetadataKeepsIdentityRevisionMonotonic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := db.Open(ctx, oldPath)
	coretest.RequireNoError(t, err, "open old")
	_, err = oldDB.RawWriter().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		projectdb.ArchiveMetadataProjectIdentityRevisionKey,
	)
	coretest.RequireNoError(t, err, "set old revision")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	for _, id := range []string{"session-a", "session-b", "session-c"} {
		coretest.RequireNoError(t, fresh.UpsertSession(ctx, db.Session{
			ID: id, Project: "app", Machine: "host", Agent: "codex",
		}), "insert fresh session")
	}
	before, err := projectdb.New(fresh.DB).ProjectIdentityPublicationRevision(ctx)
	coretest.RequireNoError(t, err, "revision before copy")
	require.Greater(t, before, int64(1))

	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")
	after, err := projectdb.New(fresh.DB).ProjectIdentityPublicationRevision(ctx)
	coretest.RequireNoError(t, err, "revision after copy")
	assert.GreaterOrEqual(t, after, before)
}

func TestCopySessionMetadataKeepsWorktreeMappingRevisionMonotonic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := db.Open(ctx, oldPath)
	coretest.RequireNoError(t, err, "open old")
	_, err = oldDB.RawWriter().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		projectdb.ArchiveMetadataWorktreeMappingRevisionKey,
	)
	coretest.RequireNoError(t, err, "set old revision")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	_, err = fresh.RawWriter().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, '5')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		projectdb.ArchiveMetadataWorktreeMappingRevisionKey,
	)
	coretest.RequireNoError(t, err, "set fresh revision")
	before, err := projectdb.New(fresh.DB).WorktreeMappingPublicationRevision(ctx)
	coretest.RequireNoError(t, err, "revision before copy")
	require.Equal(t, int64(5), before)

	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")
	after, err := projectdb.New(fresh.DB).WorktreeMappingPublicationRevision(ctx)
	coretest.RequireNoError(t, err, "revision after copy")
	assert.GreaterOrEqual(t, after, before,
		"resync copy must not regress the worktree mapping publication revision")
}

func TestCopySessionMetadataPreservesFirstConclusiveSessionSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := db.Open(ctx, oldPath)
	coretest.RequireNoError(t, err, "open old")
	coretest.RequireNoError(t, oldDB.UpsertSession(ctx, db.Session{
		ID: "session-a", Project: "app", Machine: "host", Agent: "codex",
	}), "insert old session")
	coretest.RequireNoError(t, oldDB.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "session-a", Project: "app", Machine: "host",
			RootPath: "/old/app", GitRemote: "https://github.com/acme/app.git",
			ObservedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "insert old snapshot")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	coretest.RequireNoError(t, fresh.UpsertSession(ctx, db.Session{
		ID: "session-a", Project: "app", Machine: "host", Agent: "codex",
	}), "insert fresh session")
	coretest.RequireNoError(t, fresh.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "session-a", Project: "app", Machine: "host",
			RootPath: "/new/app", GitRemote: "https://gitlab.com/acme/app.git",
			ObservedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		}), "insert fresh snapshot")

	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")
	snapshots, err := projectdb.New(fresh.DB).ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{"session-a"},
	)
	coretest.RequireNoError(t, err, "list snapshots")
	assert.Equal(t, "https://github.com/acme/app.git",
		snapshots["session-a"].GitRemote)
}

func TestCopySessionMetadataPreservesHistoricalUnknownSessionSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := db.Open(ctx, oldPath)
	coretest.RequireNoError(t, err, "open old")
	coretest.RequireNoError(t, oldDB.UpsertSession(ctx, db.Session{
		ID: "session-a", Project: "app", Machine: "host", Agent: "codex",
		Cwd: "/historical/app",
	}), "insert old session")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	coretest.RequireNoError(t, fresh.UpsertSession(ctx, db.Session{
		ID: "session-a", Project: "app", Machine: "host", Agent: "codex",
		Cwd: "/rediscovered/app",
	}), "insert fresh session")
	coretest.RequireNoError(t, fresh.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "session-a", Project: "app", Machine: "host",
			RootPath:   "/rediscovered/app",
			GitRemote:  "https://example.com/acme/app.git",
			ObservedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		}), "insert fresh resolved snapshot")

	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")
	snapshots, err := projectdb.New(fresh.DB).ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{"session-a"},
	)
	coretest.RequireNoError(t, err, "list snapshots")
	require.Contains(t, snapshots, "session-a")
	assert.Equal(t, export.ProjectResolutionUnknown,
		snapshots["session-a"].RemoteResolution)
	assert.Equal(t, "/historical/app", snapshots["session-a"].RootPath)
	assert.Empty(t, snapshots["session-a"].GitRemote)
}

func TestCopySessionMetadataSuppressesOldRootFallbackWhenFreshRemoteExists(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	root := filepath.Join(dir, "repo")

	oldDB, err := db.Open(ctx, oldPath)
	coretest.RequireNoError(t, err, "open old")
	coretest.RequireNoError(t, oldDB.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:    "alpha",
			Machine:    "laptop",
			RootPath:   root,
			ObservedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert old fallback project identity")
	coretest.RequireNoError(t, oldDB.Close(), "close old")

	fresh := testDB(t)
	coretest.RequireNoError(t, fresh.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:       "alpha",
			Machine:       "laptop",
			RootPath:      root,
			GitRemote:     "https://github.com/acme/alpha.git",
			GitRemoteName: "origin",
			ObservedAt:    time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert fresh remote project identity")

	coretest.RequireNoError(t, fresh.CopySessionMetadataFrom(t.Context(), oldPath), "copy")

	observations, err := fresh.ListProjectIdentityObservations(
		ctx, []string{"alpha"})
	coretest.RequireNoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "https://github.com/acme/alpha.git", observations[0].GitRemote)
	assert.Equal(t, "git_remote", observations[0].KeySource)
}

func TestLegacyFilePromptPinUpgrade(t *testing.T) {
	for _, tc := range []struct {
		agent, old        string
		rebuild, repeated bool
	}{
		{"gemini", "expanded text\n\nfile contents", true, false},
		{"qwen", "review @notes\nfile contents", false, false},
		{"qwen", "review @notes\nfile contents", false, true},
		{"codex", "<user_shell_command><command>git status</command><result>clean</result></user_shell_command>", true, false},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			path := d.Path()
			setAgent := func(s *db.Session) { s.Agent = tc.agent }
			coretest.InsertSession(t, d.DB, "s", "project", setAgent)
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s", Role: "user", Content: tc.old, Timestamp: "2026-01-01T10:00:00Z"})
			if tc.repeated {
				coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s", Ordinal: 1, Role: "user", Content: tc.old, Timestamp: "2026-01-01T10:01:00Z"})
			}
			msgs, err := d.GetAllMessages(ctx, "s")
			require.NoError(t, err)
			require.NotEmpty(t, msgs)
			_, err = annotationdb.New(d.DB).PinMessage(ctx, "s", msgs[len(msgs)-1].ID, new("check this"))
			require.NoError(t, err)

			rows := []db.Message{
				{SessionID: "s", Role: "user", Content: "other @notes"},
				{SessionID: "s", Ordinal: 1, Role: "tool", SourceSubtype: "tool_result", Content: "other contents"},
				{SessionID: "s", Ordinal: 2, Role: "user", Content: "review @notes", Timestamp: "2026-01-01T10:00:00Z"},
				{SessionID: "s", Ordinal: 3, Role: "tool", SourceSubtype: "tool_result", Content: "file contents"},
			}
			if tc.repeated {
				rows[0].Content = rows[2].Content
				rows[0].Timestamp, rows[2].Timestamp = rows[2].Timestamp, "2026-01-01T10:01:00Z"
			}
			if tc.agent == "codex" {
				rows[2].Content, rows[3].Content = "!git status", tc.old
			}
			if tc.rebuild {
				require.NoError(t, d.Close())
				d = testDB(t)
				coretest.InsertSession(t, d.DB, "s", "project", setAgent)
				coretest.InsertMessages(t, d.DB, rows...)
				require.NoError(t, d.CopySessionMetadataFrom(ctx, path))
			} else {
				rows[1].Content = "file contents"
				require.NoError(t, d.ReplaceSessionMessages(ctx, "s", rows))
			}
			pins, err := annotationdb.New(d.DB).ListPinnedMessages(ctx, "s", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, 2, pins[0].Ordinal)
			assert.Equal(t, new("check this"), pins[0].Note)
		})
	}
}
