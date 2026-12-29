package sync_test

import (
	"os"
	"path/filepath"
	stdsync "sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

// Timestamp constants for test data.
const (
	tsZeroS5 = "2024-01-01T00:00:05Z"
)

// --- Assertion Helpers ---

func assertSessionProject(t *testing.T, database *archivedb.DB, sessionID string, want string) {
	t.Helper()
	syncenv.AssertSessionState(t, database, sessionID, func(sess *db.Session) {
		assert.Equal(t, want, sess.Project, "session %q project", sessionID)
	})
}

func assertSessionProjectAndCwd(
	t *testing.T, database *archivedb.DB, sessionID, wantProject, wantCwd string,
) {
	t.Helper()
	syncenv.AssertSessionState(t, database, sessionID, func(sess *db.Session) {
		assert.Equal(t, wantProject, sess.Project, "session %q project", sessionID)
		assert.Equal(t, wantCwd, sess.Cwd, "session %q cwd", sessionID)
	})
}

// assertMessageRoles verifies that a session's messages have
// the expected roles in order.
func assertMessageRoles(
	t *testing.T, database *archivedb.DB,
	sessionID string, wantRoles ...string,
) {
	t.Helper()
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, len(wantRoles))
	for i, want := range wantRoles {
		assert.Equal(t, want, msgs[i].Role, "msgs[%d].Role", i)
	}
}

// assertMessageContent verifies that a session's messages
// have the expected content strings in ordinal order.
func assertMessageContent(
	t *testing.T, database *archivedb.DB,
	sessionID string, wantContent ...string,
) {
	t.Helper()
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, len(wantContent))
	for i, want := range wantContent {
		assert.Equal(t, want, msgs[i].Content, "msgs[%d].Content", i)
	}
}

// assertToolCallCount verifies that the total number of
// tool_calls rows for a session matches the expected count.
func assertToolCallCount(
	t *testing.T, database *archivedb.DB,
	sessionID string, want int,
) {
	t.Helper()
	var got int
	err := database.Reader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM tool_calls"+
			" WHERE session_id = ?",
		sessionID,
	).Scan(&got)
	require.NoError(t, err, "count tool_calls for %q", sessionID)
	assert.Equal(t, want, got, "tool_calls count for %q", sessionID)
}

var (
	antigravityCLISchemaOnce  stdsync.Once
	antigravityCLISchemaBytes []byte
	errAntigravityCLISchema   error

	zedSchemaOnce  stdsync.Once
	zedSchemaBytes []byte
	errZedSchema   error
)

func writeLegacyKiroSession(
	t *testing.T, dir, id, prompt string,
) {
	t.Helper()
	jsonlPath := filepath.Join(dir, id+".jsonl")
	metaPath := filepath.Join(dir, id+".json")
	require.NoError(t, os.WriteFile(
		jsonlPath,
		[]byte(`{"kind":"Prompt","data":{"content":[{"kind":"text","data":"`+
			prompt+`"}]}}`+"\n"+
			`{"kind":"AssistantMessage","data":{"content":[{"kind":"text","data":"legacy assistant"}]}}`+
			"\n"),
		0o644,
	), "write legacy kiro jsonl")
	require.NoError(t, os.WriteFile(
		metaPath,
		[]byte(`{"session_id":"`+id+`","cwd":"/home/user/code/legacy-kiro","created_at":"2026-05-17T09:00:00Z","updated_at":"2026-05-17T09:01:00Z"}`),
		0o644,
	), "write legacy kiro metadata")
}

// createMiMoCodeStorageFixture builds a fixture for MiMoCode, which
// stores session JSON under storage/session_diff instead of
// storage/session while sharing the message/part layout.
func createMiMoCodeStorageFixture(
	t *testing.T, root string,
) *syncenv.OpenCodeStorageFixture {
	t.Helper()
	return &syncenv.OpenCodeStorageFixture{Root: root, SessionSubdir: "session_diff"}
}
