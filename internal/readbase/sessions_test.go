package readbase

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
)

type findingPageBackend struct {
	SessionsBackend
	database *sql.DB
}

func (b findingPageBackend) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return b.database.QueryContext(ctx, query, args...)
}

func (findingPageBackend) ListSecretFindingsSQL(f annotationdb.SecretFindingFilter) (string, []any) {
	return `SELECT 'session-' || column1, 'rule', 'high', 'message',
  0, 0, 0, 0, 1, 0, 'redacted', 'v1', 'project', 'agent'
  FROM (VALUES (1), (2), (3)) LIMIT ? OFFSET ?`, []any{f.Limit + 1, f.Cursor}
}

func TestSessionsFindingPagination(t *testing.T) {
	database, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	defer database.Close()
	sessions := NewSessions(findingPageBackend{database: database})
	first, err := sessions.ListSecretFindings(t.Context(), annotationdb.SecretFindingFilter{Limit: 2})
	require.NoError(t, err)
	require.Len(t, first.Findings, 2)
	assert.Equal(t, "session-1", first.Findings[0].SessionID)
	assert.Equal(t, "session-2", first.Findings[1].SessionID)
	assert.Equal(t, 2, first.NextCursor)
	second, err := sessions.ListSecretFindings(t.Context(), annotationdb.SecretFindingFilter{Limit: 2, Cursor: first.NextCursor})
	require.NoError(t, err)
	require.Len(t, second.Findings, 1)
	assert.Equal(t, "session-3", second.Findings[0].SessionID)
	assert.Zero(t, second.NextCursor)
	empty, err := sessions.ListSecretFindings(t.Context(), annotationdb.SecretFindingFilter{Limit: 2, Cursor: 3})
	require.NoError(t, err)
	assert.Nil(t, empty.Findings)
	assert.Zero(t, empty.NextCursor)
}

type skippedCallsBackend struct {
	SessionsBackend
	database *sql.DB
}

func (b skippedCallsBackend) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return b.database.QueryContext(ctx, query, args...)
}

func (skippedCallsBackend) AllMessagesSQL() string {
	return `SELECT session_id, ordinal, role, content FROM messages WHERE session_id = ? ORDER BY ordinal`
}

func (skippedCallsBackend) ScanMessages(rows db.MessageRows) ([]db.Message, error) {
	var msgs []db.Message
	for rows.Next() {
		var m db.Message
		if err := rows.Scan(&m.SessionID, &m.Ordinal, &m.Role, &m.Content); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

func (skippedCallsBackend) ToolCallsSQL(int) string {
	return `SELECT message_ordinal, call_index, tool_name, category, tool_use_id, input_json,
		skill_name, result_content_length, result_content, subagent_session_id, file_path,
		observed_outcome, observed_repeat, sequence_ending
		FROM tool_calls WHERE session_id = ? ORDER BY message_ordinal, call_index`
}

func (skippedCallsBackend) ToolResultEventsSQL(int) string {
	return `SELECT tool_call_message_ordinal, call_index, tool_use_id, agent_id, subagent_session_id,
		source, status, content, content_length, timestamp, event_index
		FROM tool_result_events WHERE session_id = ? ORDER BY tool_call_message_ordinal, call_index, event_index`
}

func (skippedCallsBackend) FormatTime(any) string { return "" }

func TestSessionsSkippedToolCallIndexesAndSecretFindingSource(t *testing.T) {
	database, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	defer database.Close()

	_, err = database.ExecContext(t.Context(), `
		CREATE TABLE messages (session_id TEXT, ordinal INT, role TEXT, content TEXT);
		CREATE TABLE tool_calls (
			session_id TEXT, message_ordinal INT, call_index INT, tool_name TEXT, category TEXT,
			tool_use_id TEXT, input_json TEXT, skill_name TEXT, result_content_length INT,
			result_content TEXT, subagent_session_id TEXT, file_path TEXT,
			observed_outcome TEXT, observed_repeat TEXT, sequence_ending TEXT
		);
		CREATE TABLE tool_result_events (
			session_id TEXT, tool_call_message_ordinal INT, call_index INT, tool_use_id TEXT,
			agent_id TEXT, subagent_session_id TEXT, source TEXT, status TEXT, content TEXT,
			content_length INT, timestamp TEXT, event_index INT
		);
		INSERT INTO messages VALUES ('s1', 0, 'assistant', 'work');
		INSERT INTO tool_calls VALUES
			('s1', 0, 1, 'Read', 'Read', 'tu-1', '{"key":"secret-one"}', '', 12, '', '', '', NULL, NULL, NULL),
			('s1', 0, 3, 'Read', 'Read', 'tu-3', '{"key":"secret-three"}', '', 14, '', '', '', NULL, NULL, NULL);
		INSERT INTO tool_result_events VALUES
			('s1', 0, 0, 'gap-0', '', '', 'tool_execution', 'completed', 'gap zero', 8, '', 0),
			('s1', 0, 1, 'tu-1', '', '', 'tool_execution', 'errored', 'first failed', 12, '', 0),
			('s1', 0, 3, 'tu-3', '', '', 'tool_execution', 'completed', 'third output!!', 14, '', 0);
	`)
	require.NoError(t, err)

	sessions := NewSessions(skippedCallsBackend{database: database})
	msgs, err := sessions.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 2)
	assert.Equal(t, 1, msgs[0].ToolCalls[0].CallIndex)
	assert.Equal(t, "first failed", msgs[0].ToolCalls[0].ResultContent)
	require.Len(t, msgs[0].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "first failed", msgs[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, 3, msgs[0].ToolCalls[1].CallIndex)
	assert.Equal(t, "third output!!", msgs[0].ToolCalls[1].ResultContent)
	require.Len(t, msgs[0].ToolCalls[1].ResultEvents, 1)
	assert.Equal(t, "third output!!", msgs[0].ToolCalls[1].ResultEvents[0].Content)

	call1, call3, gap0, ev0 := 1, 3, 0, 0
	src, ok, err := sessions.SecretFindingSource(t.Context(), db.SecretFinding{
		SessionID: "s1", LocationKind: "tool_input", MessageOrdinal: 0, CallIndex: &call1,
	})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, `{"key":"secret-one"}`, src)

	src, ok, err = sessions.SecretFindingSource(t.Context(), db.SecretFinding{
		SessionID: "s1", LocationKind: "tool_result_event", MessageOrdinal: 0, CallIndex: &call3, EventIndex: &ev0,
	})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "third output!!", src)

	_, ok, err = sessions.SecretFindingSource(t.Context(), db.SecretFinding{
		SessionID: "s1", LocationKind: "tool_input", MessageOrdinal: 0, CallIndex: &gap0,
	})
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestChildSessionsSameStart(t *testing.T) {
	database, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	_, err = database.ExecContext(t.Context(), `CREATE TABLE sessions(id TEXT, parent_session_id TEXT, started_at TEXT, created_at TEXT, deleted_at TEXT);
 INSERT INTO sessions VALUES ('b','parent','2024-06-01',NULL,NULL),('a','parent','2024-06-01',NULL,NULL)`)
	require.NoError(t, err)
	query, args := (SessionQueries{}).ChildSessionsSQL("id", "parent")
	var first string
	require.NoError(t, database.QueryRowContext(t.Context(), query, args...).Scan(&first))
	require.Equal(t, "a", first)
}
