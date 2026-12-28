package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedEdit inserts a session (project, deleted_at NULL), a message (ordinal,
// timestamp), and one Edit tool_call (filePath, callIndex) using the real
// insert paths.
func seedEdit(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	// UpsertSession is idempotent; call for every seedEdit so the same
	// sessionID can accumulate multiple messages across calls.
	s := Session{
		ID:           sessionID,
		Project:      project,
		Machine:      defaultMachine,
		Agent:        defaultAgent,
		MessageCount: 1,
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "seedEdit upsertSession %s", sessionID)

	msg := Message{
		SessionID:     sessionID,
		Ordinal:       ordinal,
		Role:          "assistant",
		Content:       "[Edit: " + filePath + "]",
		ContentLength: 10,
		Timestamp:     ts,
		HasToolUse:    true,
		ToolCalls: []ToolCall{
			{
				SessionID: sessionID,
				ToolName:  "Edit",
				Category:  "Edit",
				FilePath:  filePath,
				CallIndex: callIndex,
			},
		},
	}
	require.NoError(t, d.InsertMessages(t.Context(), []Message{msg}), "seedEdit insertMessages %s/%d", sessionID, ordinal)
}

// seedEditTrashed is like seedEdit but marks the session as deleted.
func seedEditTrashed(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	seedEdit(t, d, project, sessionID, ordinal, callIndex, filePath, ts)
	_, err := d.Writer().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = ? WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339), sessionID,
	)
	require.NoError(t, err, "seedEditTrashed mark deleted %s", sessionID)
}

const legacyMessagesAndToolCallsSchema = `
CREATE TABLE messages (
    id             INTEGER PRIMARY KEY,
    session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ordinal        INTEGER NOT NULL,
    role           TEXT NOT NULL,
    content        TEXT NOT NULL,
    timestamp      TEXT,
    has_thinking   INTEGER NOT NULL DEFAULT 0,
    has_tool_use   INTEGER NOT NULL DEFAULT 0,
    content_length INTEGER NOT NULL DEFAULT 0,
    UNIQUE(session_id, ordinal)
);
CREATE TABLE tool_calls (
    id         INTEGER PRIMARY KEY,
    message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    tool_name  TEXT NOT NULL,
    category   TEXT NOT NULL
);`

const preParentLegacySchema = `
CREATE TABLE sessions (
    id          TEXT PRIMARY KEY,
    project     TEXT NOT NULL,
    machine     TEXT NOT NULL DEFAULT 'local',
    agent       TEXT NOT NULL DEFAULT 'claude',
    first_message TEXT,
    started_at  TEXT,
    ended_at    TEXT,
    message_count INTEGER NOT NULL DEFAULT 0,
    file_path   TEXT,
    file_size   INTEGER,
    file_mtime  INTEGER,
    file_hash   TEXT,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);` + legacyMessagesAndToolCallsSchema

const legacyArchiveRows = `
INSERT INTO sessions (
    id, project, machine, agent, first_message, message_count,
    file_path, file_size, file_mtime, file_hash
) VALUES (
    'legacy-session', 'project-a', 'local', 'claude',
    'archived prompt', 1, '/archive/session.jsonl', 128, 42, 'legacy-hash'
);
INSERT INTO messages (
    id, session_id, ordinal, role, content, has_tool_use, content_length
) VALUES (
    1, 'legacy-session', 0, 'assistant', 'archived answer', 1, 15
);
INSERT INTO tool_calls (
    id, message_id, session_id, tool_name, category
) VALUES (
    1, 1, 'legacy-session', 'Read', 'Read'
);`

func requireIndexColumns(
	t *testing.T, d *DB, index string, want []string,
) {
	t.Helper()

	rows, err := d.Reader().Query(t.Context(), `
		SELECT name FROM pragma_index_info(?) WHERE name IS NOT NULL ORDER BY seqno
	`, index)
	require.NoError(t, err)
	defer rows.Close()

	var got []string
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		got = append(got, column)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, want, got)
}

func diffTestMsg(
	sessionID string, ord int, role, content string,
	mut ...func(*Message),
) Message {
	m := Message{
		SessionID:     sessionID,
		Ordinal:       ord,
		Role:          role,
		Content:       content,
		Timestamp:     "2026-06-20T10:00:00Z",
		ContentLength: len(content),
	}
	for _, f := range mut {
		f(&m)
	}
	return m
}

// explainQueryPlan returns the flattened EXPLAIN QUERY PLAN detail lines for
// query.
func explainQueryPlan(t *testing.T, d *DB, query string, args ...any) []string {
	t.Helper()

	rows, err := d.Reader().QueryContext(
		t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, details)
	return details
}

func testInlineImageContent() string {
	return `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
}
