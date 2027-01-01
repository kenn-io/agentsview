package kiro

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

const kiroSQLiteSchema = `
CREATE TABLE conversations_v2 (
	key TEXT NOT NULL,
	conversation_id TEXT NOT NULL,
	value TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (key, conversation_id)
);
`

func newKiroSQLiteTestDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), kiroSQLiteDBName)
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open kiro sqlite test db")
	t.Cleanup(func() { db.Close() })
	_, err = db.ExecContext(t.Context(), kiroSQLiteSchema)
	require.NoError(t, err, "create kiro sqlite schema")
	return path, db
}

func readKiroFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(
		"..", "testdata", "kiro_sqlite", name,
	))
	require.NoError(t, err, "read fixture %s", name)
	return string(data)
}

func seedKiroSQLiteSession(
	t *testing.T, db *sql.DB, key, id, payload string,
	createdAt, updatedAt int64,
) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO conversations_v2
			(key, conversation_id, value, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)`,
		key, id, payload, createdAt, updatedAt,
	)
	require.NoError(t, err, "seed kiro sqlite session")
}

func TestParseKiroSQLiteSession(t *testing.T) {
	t.Parallel()
	dbPath, db := newKiroSQLiteTestDB(t)
	seedKiroSQLiteSession(
		t, db, "/home/user/code/kiro-app", "sqlite-session",
		readKiroFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)

	sess, msgs, err := parseKiroSQLiteSession(
		t.Context(), dbPath, "sqlite-session", "test-machine",
	)
	require.NoError(t, err, "parseKiroSQLiteSession")
	require.NotNil(t, sess, "expected session")
	assert.Equal(t, "kiro:sqlite-session", sess.ID, "ID")
	assert.Equal(t, parser.AgentKiro, sess.Agent, "Agent")
	assert.Equal(t, "test-machine", sess.Machine, "Machine")
	assert.Equal(t, "kiro_app", sess.Project, "Project")
	assert.Equal(t, "/home/user/code/kiro-app", sess.Cwd, "Cwd")
	assert.Equal(t, "Build the Kiro parser", sess.FirstMessage, "FirstMessage")
	assert.Equal(t, 4, sess.MessageCount, "MessageCount")
	assert.Equal(t, 2, sess.UserMessageCount, "UserMessageCount")
	assert.Equal(t, dbPath+"#sqlite-session", sess.File.Path, "File.Path")
	assert.Equal(t, int64(1779012030000)*1_000_000, sess.File.Mtime, "File.Mtime")

	require.Len(t, msgs, 4, "messages len")
	assert.Equal(t, parser.RoleUser, msgs[0].Role, "msg[0].Role")
	assert.Equal(t, "Build the Kiro parser", msgs[0].Content, "msg[0].Content")
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role, "msg[1].Role")
	assert.Equal(t, "I can do that.", msgs[1].Content, "msg[1].Content")
	assert.True(t, msgs[3].HasToolUse, "msg[3].HasToolUse")
	require.Len(t, msgs[3].ToolCalls, 1, "msg[3].ToolCalls len")
	assert.Equal(t, "execute_bash", msgs[3].ToolCalls[0].ToolName, "msg[3].ToolName")
}

func TestListKiroSQLiteSessionMetaUsesNewestLogicalRow(t *testing.T) {
	t.Parallel()
	dbPath, db := newKiroSQLiteTestDB(t)
	payload := readKiroFixture(t, "standard_payload.json")
	seedKiroSQLiteSession(
		t, db, "/tmp/old", "dupe-session", payload,
		1, 2,
	)
	seedKiroSQLiteSession(
		t, db, "/tmp/new", "dupe-session", payload,
		1, 9,
	)

	metas, err := ListKiroSQLiteSessionMeta(t.Context(), dbPath)
	require.NoError(t, err, "ListKiroSQLiteSessionMeta")
	require.Len(t, metas, 1, "metas len")
	assert.Equal(t, int64(9_000_000), metas[0].FileMtime, "meta mtime")
}

func TestKiroSQLiteSourceMtime(t *testing.T) {
	t.Parallel()
	dbPath, db := newKiroSQLiteTestDB(t)
	seedKiroSQLiteSession(
		t, db, "/tmp/project", "sqlite-session",
		readKiroFixture(t, "standard_payload.json"),
		1, 7,
	)
	mtime, err := KiroSQLiteSourceMtime(t.Context(),
		KiroSQLiteVirtualPath(dbPath, "sqlite-session"),
	)
	require.NoError(t, err, "KiroSQLiteSourceMtime")
	assert.Equal(t, int64(7_000_000), mtime, "mtime")
}

func TestKiroSQLiteVirtualPathParts(t *testing.T) {
	tests := []struct {
		name      string
		dbPath    string
		sessionID string
	}{
		{
			name:      "ordinary path",
			dbPath:    "/tmp/kiro/data.sqlite3",
			sessionID: "sqlite-session",
		},
		{
			name:      "path containing hash",
			dbPath:    "/tmp/work#1/kiro/data.sqlite3",
			sessionID: "sqlite-session",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotDB, gotID, ok := kiroSQLiteVirtualPathParts(
				KiroSQLiteVirtualPath(tt.dbPath, tt.sessionID),
			)
			require.True(t, ok, "expected virtual path to parse")
			assert.Equal(t, tt.dbPath, gotDB, "dbPath")
			assert.Equal(t, tt.sessionID, gotID, "sessionID")
		})
	}
}

func TestParseKiroSQLiteSessionRejectsMalformedPayload(t *testing.T) {
	t.Parallel()
	dbPath, db := newKiroSQLiteTestDB(t)
	seedKiroSQLiteSession(
		t, db, "/tmp/project", "broken-session",
		readKiroFixture(t, "malformed_payload.txt"),
		1, 2,
	)
	_, _, err := parseKiroSQLiteSession(
		t.Context(), dbPath, "broken-session", "test-machine",
	)
	require.Error(t, err, "expected malformed payload error")
}

func TestParseKiroSQLiteToolResults(t *testing.T) {
	path, db := newKiroSQLiteTestDB(t)
	seedKiroSQLiteSession(t, db, "/workspace/project", "tools", `{"history":[
		{"user":{"content":{"Prompt":{"prompt":"Run it"}}},
		 "assistant":{"ToolUse":{"tool_uses":[{"id":"a","name":"execute_bash"},{"id":"c","name":"execute_cmd"}]}}},
		{"user":{"content":{"ToolUseResults":{"tool_use_results":[
			{"tool_use_id":"a","status":"Success","content":[{"Json":{"exit_status":"0","stdout":"first\nsecond\n","stderr":""}}]},
			{"tool_use_id":"c","status":"Success","content":[{"Json":{"exit_status":"1","stdout":"partial","stderr":"failed\ntry again"}}]}
		]}}},"assistant":{"ToolUse":{"tool_uses":[{"id":"b","name":"execute_bash"}]}}},
		{"user":{"content":{"CancelledToolUses":{"prompt":"Stop here","tool_use_results":[
			{"tool_use_id":"b","status":"Error","content":[{"Text":"Cancelled"}]},
			{"tool_use_id":"","content":[{"Text":"Unmatched"}]}
		]}}}}
	]}`, 1000, 2000)

	sess, msgs, err := parseKiroSQLiteSession(t.Context(), path, "tools", "test")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 2, sess.UserMessageCount)
	require.Len(t, msgs, 5)
	require.Len(t, msgs[1].ToolCalls, 2)
	assert.Equal(t, "Bash", msgs[1].ToolCalls[0].Category)
	assert.Equal(t, "Bash", msgs[1].ToolCalls[1].Category)
	assert.Empty(t, msgs[2].Content)
	require.Len(t, msgs[2].ToolResults, 2)
	result := msgs[2].ToolResults[0]
	assert.Equal(t, "a", result.ToolUseID)
	assert.Equal(t, "completed", result.Status)
	assert.Equal(t, "first\nsecond\n", result.DecodedContent())
	nonzero := msgs[2].ToolResults[1]
	assert.Equal(t, "errored", nonzero.Status)
	assert.Equal(t, "partial\nfailed\ntry again", nonzero.DecodedContent())
	assert.Equal(t, "Stop here", msgs[4].Content)
	require.Len(t, msgs[4].ToolResults, 2)
	assert.Empty(t, msgs[4].ToolResults[1].ToolUseID)
	cancelled := msgs[4].ToolResults[0]
	assert.Equal(t, "b", cancelled.ToolUseID)
	assert.Equal(t, "errored", cancelled.Status)
	assert.Equal(t, "Cancelled", cancelled.DecodedContent())
}

func TestParseKiroSQLiteSessionWithLatestSummary(t *testing.T) {
	t.Parallel()
	t.Run("summary before retained history", func(t *testing.T) {
		t.Parallel()
		path, db := newKiroSQLiteTestDB(t)
		seedKiroSQLiteSession(t, db, "/workspace/app", "compacted-1", `{
			"latest_summary": [
				"Summary of earlier refactoring steps.",
				{"request_id": "req-sum-1", "stream_end_timestamp_ms": 1779012050000}
			],
			"history": [
				{
					"user": {"content": {"Prompt": {"prompt": "Continue with tests"}}, "timestamp": "2026-05-17T10:01:00Z"},
					"assistant": {"Response": {"content": "Running tests now."}},
					"request_metadata": {"stream_end_timestamp_ms": 1779012070000}
				}
			]
		}`, 1779012000000, 1779012070000)

		sess, msgs, err := parseKiroSQLiteSession(t.Context(), path, "compacted-1", "test")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, "Continue with tests", sess.FirstMessage)
		assert.Equal(t, 1, sess.UserMessageCount)
		assert.Equal(t, 3, sess.MessageCount)
		require.Len(t, msgs, 3)

		assert.True(t, msgs[0].IsCompactBoundary)
		assert.True(t, msgs[0].IsSystem)
		assert.Equal(t, "Summary of earlier refactoring steps.", msgs[0].Content)
		assert.Equal(t, int64(1779012050000), msgs[0].Timestamp.UnixMilli())
		assert.Equal(t, 0, msgs[0].Ordinal)

		assert.Equal(t, parser.RoleUser, msgs[1].Role)
		assert.Equal(t, "Continue with tests", msgs[1].Content)
		assert.Equal(t, 1, msgs[1].Ordinal)

		assert.Equal(t, parser.RoleAssistant, msgs[2].Role)
		assert.Equal(t, "Running tests now.", msgs[2].Content)
		assert.Equal(t, 2, msgs[2].Ordinal)
	})

	t.Run("summary with empty drained history", func(t *testing.T) {
		t.Parallel()
		path, db := newKiroSQLiteTestDB(t)
		seedKiroSQLiteSession(t, db, "/workspace/app", "compacted-empty", `{
			"latest_summary": [
				"Summary after full drain.",
				{"stream_end_timestamp_ms": 1779012090000}
			],
			"history": []
		}`, 1779012000000, 1779012090000)

		sess, msgs, err := parseKiroSQLiteSession(t.Context(), path, "compacted-empty", "test")
		require.NoError(t, err)
		require.NotNil(t, sess, "a compacted session with latest_summary and empty history must still parse")
		assert.Equal(t, 0, sess.UserMessageCount)
		assert.Equal(t, 1, sess.MessageCount)
		require.Len(t, msgs, 1)
		assert.True(t, msgs[0].IsCompactBoundary)
		assert.Equal(t, "Summary after full drain.", msgs[0].Content)
	})
}
